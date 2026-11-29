// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package container

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"go.yaml.in/yaml/v4"

	"github.com/dsx-ai-factory/nvke/controller/nico-sim/internal/apierr"
)

const (
	mockCloudInitStatusPath = "/var/lib/nico-containers/cloud-init/status"
	mockCloudInitScriptPath = "/var/lib/nico-containers/cloud-init/runcmd.sh"
	statusUpdateTimeout     = 5 * time.Second

	// systemctl run as root reaches systemd through this socket. systemd makes
	// it while it starts, some time after docker start has returned.
	systemdControlSocketPath = "/run/systemd/private"
	systemdReadyProbe        = "if [ -S " + systemdControlSocketPath + " ]; then echo ready; else echo waiting; fi"
	// A healthy node opens the socket within about a second of docker start.
	// The limit only ends the wait for a node whose systemd never comes up, and
	// it stays far inside the time the API handler allows a create.
	defaultSystemdReadyTimeout  = 60 * time.Second
	defaultSystemdReadyInterval = 100 * time.Millisecond
)

type cloudConfig struct {
	WriteFiles []cloudConfigWriteFile `yaml:"write_files"`
	RunCmd     []string               `yaml:"runcmd"`
}

type cloudConfigWriteFile struct {
	Path        string `yaml:"path"`
	Owner       string `yaml:"owner"`
	Permissions string `yaml:"permissions"`
	Encoding    string `yaml:"encoding"`
	Content     string `yaml:"content"`
}

type dockerInspect struct {
	Created string `json:"Created"`
	Config  struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	State struct {
		Running bool `json:"Running"`
	} `json:"State"`
	NetworkSettings struct {
		Networks map[string]struct {
			IPAddress string `json:"IPAddress"`
		} `json:"Networks"`
	} `json:"NetworkSettings"`
}

func (s *Service) findManagedContainerIDByInstanceID(ctx context.Context, instanceID string) (string, error) {
	containerIDs, err := s.listManagedContainerIDs(ctx, map[string]string{labelInstanceID: instanceID})
	if err != nil {
		return "", err
	}
	if len(containerIDs) == 0 {
		return "", nil
	}
	return containerIDs[0], nil
}

func (s *Service) listManagedContainerIDs(ctx context.Context, labels map[string]string) ([]string, error) {
	args := []string{"ps", "-aq", "--filter", "label=" + labelManaged + "=true"}
	for key, value := range labels {
		if value = strings.TrimSpace(value); value != "" {
			args = append(args, "--filter", "label="+key+"="+value)
		}
	}
	out, err := s.runDocker(ctx, args...)
	if err != nil {
		return nil, fmt.Errorf("%w: list managed containers: %w", apierr.ErrUnavailable, err)
	}
	return strings.Fields(out), nil
}

func (s *Service) inspectContainer(ctx context.Context, containerID string) (*dockerInspect, error) {
	out, err := s.runDocker(ctx, "inspect", containerID)
	if err != nil {
		return nil, fmt.Errorf("inspect container %s: %w", containerID, err)
	}
	var results []dockerInspect
	if err := json.Unmarshal([]byte(out), &results); err != nil {
		return nil, fmt.Errorf("decode docker inspect output: %w", err)
	}
	if len(results) == 0 {
		return nil, apierr.ErrNotFound
	}
	return &results[0], nil
}

func (s *Service) firstContainerIPAddress(inspectResult *dockerInspect) string {
	if inspectResult == nil {
		return ""
	}
	if network, ok := inspectResult.NetworkSettings.Networks[s.cfg.NodeNetwork]; ok && network.IPAddress != "" {
		return network.IPAddress
	}
	for _, network := range inspectResult.NetworkSettings.Networks {
		if network.IPAddress != "" {
			return network.IPAddress
		}
	}
	return ""
}

func (s *Service) removeNodeContainer(ctx context.Context, containerID string) error {
	_, _ = s.runDocker(ctx, "stop", "--time", "10", containerID)
	if _, err := s.runDocker(ctx, "rm", "--force", "--volumes", containerID); err != nil {
		return fmt.Errorf("remove node container: %w", err)
	}
	return nil
}

func (s *Service) tpmEKCertificate(ctx context.Context, containerID string) (string, error) {
	out, err := s.execInContainerOutput(
		ctx,
		containerID,
		"sh", "-lc",
		fmt.Sprintf(
			"if [ -s %q ]; then python3 -c 'import base64, pathlib; print(base64.b64encode(pathlib.Path(%q).read_bytes()).decode(), end=\"\")'; fi",
			tpmEKCertPath,
			tpmEKCertPath,
		),
	)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

func (s *Service) applyCloudConfig(ctx context.Context, containerID, userData string) (retErr error) {
	// Publish running before returning the instance so bootstrap checks cannot
	// mistake a newly allocated node for one whose cloud-init has finished.
	if err := s.writeMockCloudInitStatus(ctx, containerID, "running"); err != nil {
		return fmt.Errorf("set mock cloud-init status to running: %w", err)
	}
	defer func() {
		if retErr == nil {
			return
		}
		statusCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), statusUpdateTimeout)
		defer cancel()
		if err := s.writeMockCloudInitStatus(statusCtx, containerID, "error"); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("set mock cloud-init status to error: %w", err))
		}
	}()

	var cfg cloudConfig
	userData = strings.TrimSpace(userData)
	if userData != "" {
		userData = strings.TrimPrefix(userData, "#cloud-config\n")
		userData = strings.TrimPrefix(userData, "#cloud-config\r\n")

		if err := yaml.Unmarshal([]byte(userData), &cfg); err != nil {
			return fmt.Errorf("parse cloud-config userData: %w", err)
		}
		for _, file := range cfg.WriteFiles {
			if strings.TrimSpace(file.Path) == "" {
				continue
			}
			content, err := decodeCloudConfigContent(file)
			if err != nil {
				return fmt.Errorf("decode %s: %w", file.Path, err)
			}
			if err := s.execInContainer(ctx, containerID, "mkdir", "-p", filepath.Dir(file.Path)); err != nil {
				return fmt.Errorf("create directory for %s: %w", file.Path, err)
			}
			if err := s.copyFileToContainer(ctx, containerID, file.Path, content); err != nil {
				return fmt.Errorf("write %s: %w", file.Path, err)
			}
			if permissions := strings.TrimSpace(file.Permissions); permissions != "" {
				if err := s.execInContainer(ctx, containerID, "chmod", permissions, file.Path); err != nil {
					return fmt.Errorf("chmod %s: %w", file.Path, err)
				}
			}
			if owner := strings.TrimSpace(file.Owner); owner != "" {
				if err := s.execInContainer(ctx, containerID, "chown", owner, file.Path); err != nil {
					return fmt.Errorf("chown %s: %w", file.Path, err)
				}
			}
		}
	}

	if err := s.copyFileToContainer(ctx, containerID, mockCloudInitScriptPath, cloudConfigScript(cfg.RunCmd)); err != nil {
		return fmt.Errorf("write cloud-init runner: %w", err)
	}
	// On a real node cloud-init runs runcmd from a systemd unit, so a command
	// never finds systemd unreachable. Here docker start returns before systemd
	// is up, and a systemctl call that loses that race leaves the status at
	// error for the life of the container.
	if err := s.waitForSystemd(ctx, containerID); err != nil {
		return err
	}
	// The node owns cloud-init, just as it does on NICo. A blocking runcmd must
	// not hold the create response; removing the container stops it naturally.
	if _, err := s.runDocker(ctx, "exec", "--detach", containerID, "sh", mockCloudInitScriptPath, mockCloudInitStatusPath); err != nil {
		return fmt.Errorf("start cloud-init runner: %w", err)
	}
	return nil
}

// waitForSystemd blocks until systemd in the container has opened its control
// socket, which is what a systemctl call in runcmd needs. It gives up after
// s.systemdReadyTimeout, and the caller then fails the create instead of
// running commands that cannot reach systemd.
func (s *Service) waitForSystemd(ctx context.Context, containerID string) error {
	waitCtx, cancel := context.WithTimeout(ctx, s.systemdReadyTimeout)
	defer cancel()

	started := time.Now()
	for checks := 1; ; checks++ {
		// Only stdout is the answer of the probe. A warning that Docker or the
		// exec writes to stderr must not turn "ready" into another text.
		out, err := s.runDockerStdout(waitCtx, "exec", containerID, "sh", "-c", systemdReadyProbe)
		switch {
		case err == nil && out == "ready":
			s.logger.Info("systemd is ready for cloud-init commands",
				"container_id", containerID, "checks", checks, "waited", time.Since(started).Round(time.Millisecond))
			return nil
		case err != nil && waitCtx.Err() == nil:
			// The probe always exits 0, so this is Docker or the container failing.
			return fmt.Errorf("check systemd in container %s: %w", containerID, err)
		}

		select {
		case <-waitCtx.Done():
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("wait for systemd in container %s: %w", containerID, err)
			}
			return fmt.Errorf("systemd in container %s did not open its control socket %s within %s",
				containerID, systemdControlSocketPath, s.systemdReadyTimeout)
		case <-time.After(s.systemdReadyInterval):
		}
	}
}

func cloudConfigScript(commands []string) string {
	var script strings.Builder
	script.WriteString(`#!/bin/sh
set -eu
status_file="$1"
write_status() {
    status_tmp="${status_file}.tmp.$$"
    printf '%s\n' "$1" > "$status_tmp"
    chmod 0644 "$status_tmp"
    mv -f "$status_tmp" "$status_file"
}
trap 'write_status error' EXIT
exec >"${status_file%/*}/output.log" 2>&1
`)
	for _, command := range commands {
		if strings.TrimSpace(command) != "" {
			script.WriteString("sh -lc " + singleQuote(command) + "\n")
		}
	}
	script.WriteString("write_status done\ntrap - EXIT\n")
	return script.String()
}

func decodeCloudConfigContent(file cloudConfigWriteFile) (string, error) {
	switch file.Encoding {
	case "":
		return file.Content, nil
	case "b64", "base64":
		decoded, err := base64.StdEncoding.DecodeString(file.Content)
		if err != nil {
			return "", fmt.Errorf("decode base64 content: %w", err)
		}
		return string(decoded), nil
	default:
		return "", fmt.Errorf("unsupported cloud-config encoding %q", file.Encoding)
	}
}

// writeMockCloudInitStatus atomically updates the status read by the
// cloud-init shim in mock NICo node containers.
func (s *Service) writeMockCloudInitStatus(ctx context.Context, containerID, status string) error {
	const writeStatus = `set -eu
status_dir=/var/lib/nico-containers/cloud-init
mkdir -p "$status_dir"
status_tmp="$status_dir/status.tmp.$$"
trap 'rm -f "$status_tmp"' EXIT
printf '%s\n' "$1" > "$status_tmp"
chmod 0644 "$status_tmp"
mv -f "$status_tmp" ` + mockCloudInitStatusPath + `
trap - EXIT`

	if err := s.execInContainer(ctx, containerID, "sh", "-c", writeStatus, "cloud-init-status", status); err != nil {
		return fmt.Errorf("write %s: %w", mockCloudInitStatusPath, err)
	}
	return nil
}

func (s *Service) copyFileToContainer(ctx context.Context, containerID, targetPath, content string) error {
	cmd := exec.CommandContext(ctx, s.cfg.DockerBinary, "exec", "-i", containerID, "sh", "-c", "cat > "+singleQuote(targetPath))
	cmd.Stdin = strings.NewReader(content)
	output, err := cmd.CombinedOutput()
	if err != nil {
		message := strings.TrimSpace(string(output))
		if message == "" {
			message = err.Error()
		}
		return fmt.Errorf("write file into container: %s", message)
	}
	return nil
}

func singleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func (s *Service) execInContainer(ctx context.Context, containerID string, args ...string) error {
	_, err := s.execInContainerOutput(ctx, containerID, args...)
	return err
}

func (s *Service) execInContainerOutput(ctx context.Context, containerID string, args ...string) (string, error) {
	command := append([]string{"exec", containerID}, args...)
	out, err := s.runDocker(ctx, command...)
	if err != nil {
		return "", fmt.Errorf("exec in container: %w", err)
	}
	return out, nil
}

func (s *Service) runDocker(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, s.cfg.DockerBinary, args...)
	output, err := cmd.CombinedOutput()
	trimmed := strings.TrimSpace(string(output))
	if err != nil {
		return "", s.dockerError(args, trimmed, err)
	}
	return trimmed, nil
}

// runDockerStdout runs Docker as runDocker does, but returns only what the
// command wrote to stdout. It is for a caller that compares the output with a
// fixed text. When the command fails, the error holds what it wrote to stderr.
func (s *Service) runDockerStdout(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, s.cfg.DockerBinary, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", s.dockerError(args, strings.TrimSpace(stderr.String()), err)
	}
	return strings.TrimSpace(stdout.String()), nil
}

// dockerError makes the error of a failed Docker command from the text the
// command printed, or from err when it printed nothing.
func (s *Service) dockerError(args []string, printed string, err error) error {
	if printed == "" {
		printed = err.Error()
	}
	if errors.Is(err, exec.ErrNotFound) {
		return fmt.Errorf("%w: %s", apierr.ErrUnavailable, printed)
	}
	return fmt.Errorf("%s %s: %s", s.cfg.DockerBinary, strings.Join(args, " "), printed)
}
