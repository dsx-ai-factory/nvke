// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package sitespec

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	pathHostCustomization = "cluster.hostCustomization"
	pathPreBootstrap      = pathHostCustomization + ".preBootstrap"

	// These limits match the HostCustomization schema in controller/api/openapi.yaml
	maxHostCustomizationFiles    = 32
	maxHostCustomizationCommands = 32
	maxHostCustomizationPath     = 512
	maxHostCustomizationContent  = 10240
	maxHostCustomizationOwner    = 256
	maxHostCustomizationCommand  = 4096

	// The files NVKE writes when it configures kube-vip.
	kubeVIPManifestPath = "/etc/kubernetes/manifests/kube-vip.yaml"
	kubeVIPConfigPath   = "/etc/kubernetes/kube-vip.conf"
)

var (
	// The files NVKE writes itself, which hostCustomization must not provide. The
	// SPIRE, kubeadm request, and etcd encryption paths are always reserved. The
	// kube-vip paths are reserved while NVKE configures kube-vip, which is when
	// cluster.loadBalancer.kubeVIP is set or the deprecated cluster.controlPlaneVIP
	// is set without a loadBalancer.
	alwaysReservedHostCustomizationPaths = []string{
		"/etc/spire-agent/agent.conf",
		"/etc/spire-agent/initial-trust-bundle.pem",
		"/etc/kubernetes/patches/kubeletconfiguration0+merge.yaml",
		"/etc/kubernetes/patches/kube-apiserver-base-graceful-shutdown+merge.yaml",
		"/etc/kubernetes/policies/audit-policy.yaml",
		"/etc/kubernetes/oidc/auth-config.yaml",
		"/etc/kubernetes/kube-api-encryption/encryption-config.yaml",
	}
	kubeVIPHostCustomizationPaths = []string{kubeVIPManifestPath, kubeVIPConfigPath}

	// hostCustomizationPermissionsRE matches an octal file mode
	hostCustomizationPermissionsRE = regexp.MustCompile(`^0?[0-7]{3}$`)
)

// HostCustomization allows writing files and executing commands during
// control-plane node provisioning. It is copied unchanged into the request's
// controlPlaneConfig.hostCustomization.
type HostCustomization struct {
	// PreBootstrap is the files written and commands run on a control-plane node
	// before kubeadm starts.
	PreBootstrap *HostCustomizationStep `yaml:"preBootstrap,omitempty"`
}

// HostCustomizationStep is the files and commands applied in one step. Files are
// written first, then the commands run as root, in order. A file that cannot be
// written or a command that exits non-zero fails the node's bootstrap.
type HostCustomizationStep struct {
	// Files are written to the control-plane node's filesystem.
	Files []HostCustomizationFile `yaml:"files,omitempty"`
	// Commands are shell commands to run in order. A failed bootstrap attempt is
	// retried, which reruns the commands, so they must be idempotent and safe to
	// run concurrently.
	Commands []string `yaml:"commands,omitempty"`
}

// HostCustomizationFile is a file written to the control-plane node's filesystem.
type HostCustomizationFile struct {
	// Path is the absolute path on disk.
	Path string `yaml:"path"`
	// Content is the content of the file. It is required, and may be empty.
	Content *string `yaml:"content"`
	// Owner is the file ownership as user:group.
	Owner string `yaml:"owner"`
	// Permissions is the file permissions as octal.
	Permissions string `yaml:"permissions"`
}

// kubeVIPManaged reports whether NVKE configures kube-vip on the control-plane
// nodes. That is the case for a loadBalancer in kubeVIP mode and for the
// deprecated controlPlaneVIP when no loadBalancer is set.
func (c Cluster) kubeVIPManaged() bool {
	if c.LoadBalancer != nil {
		return c.LoadBalancer.KubeVIP != nil
	}
	return c.ControlPlaneVIP != ""
}

// checkHostCustomization records the problems of hostCustomization that the
// controller API would also reject related to the structure of each file and command
// and the paths NVKE manages.
func (v *validator) checkHostCustomization(c Cluster) {
	if c.HostCustomization == nil || c.HostCustomization.PreBootstrap == nil {
		return
	}
	step := c.HostCustomization.PreBootstrap
	reserved := alwaysReservedHostCustomizationPaths
	if c.kubeVIPManaged() {
		reserved = append(slices.Clone(reserved), kubeVIPHostCustomizationPaths...)
	}

	if len(step.Files) > maxHostCustomizationFiles {
		v.addf("%s.files has %d entries, more than the %d-entry cap", pathPreBootstrap, len(step.Files),
			maxHostCustomizationFiles)
	}
	seen := make(map[string]int, len(step.Files))
	for i, file := range step.Files {
		path := fmt.Sprintf("%s.files[%d]", pathPreBootstrap, i)
		v.checkHostCustomizationFile(path, file)
		if file.Path == "" {
			continue
		}
		cleaned := filepath.Clean(file.Path)
		if slices.Contains(reserved, cleaned) {
			v.addf("%s.path %q is managed by NVKE and must not be provided", path, file.Path)
			continue
		}
		if prev, dup := seen[cleaned]; dup {
			v.addf("%s.path %q is already used by %s.files[%d]", path, cleaned, pathPreBootstrap, prev)
			continue
		}
		seen[cleaned] = i
	}

	if len(step.Commands) > maxHostCustomizationCommands {
		v.addf("%s.commands has %d entries, more than the %d-entry cap", pathPreBootstrap, len(step.Commands),
			maxHostCustomizationCommands)
	}
	for i, command := range step.Commands {
		path := fmt.Sprintf("%s.commands[%d]", pathPreBootstrap, i)
		switch {
		case strings.TrimSpace(command) == "":
			v.addf("%s must not be blank", path)
		case strings.ContainsRune(command, 0):
			v.addf("%s must not contain a NUL character", path)
		case utf8.RuneCountInString(command) > maxHostCustomizationCommand:
			v.addf("%s is longer than %d characters", path, maxHostCustomizationCommand)
		}
	}
}

func (v *validator) checkHostCustomizationFile(path string, file HostCustomizationFile) {
	content := ""
	if file.Content == nil {
		v.addf("%s.content is required", path)
	} else {
		content = *file.Content
	}
	for _, field := range []struct{ name, value string }{
		{"path", file.Path},
		{"content", content},
		{"owner", file.Owner},
	} {
		if strings.ContainsRune(field.value, 0) {
			v.addf("%s.%s must not contain a NUL character", path, field.name)
		}
	}
	switch {
	case file.Path == "":
		v.addf("%s.path is required", path)
	case utf8.RuneCountInString(file.Path) > maxHostCustomizationPath:
		v.addf("%s.path is longer than %d characters", path, maxHostCustomizationPath)
	case !filepath.IsAbs(filepath.Clean(file.Path)):
		v.addf("%s.path %q must be absolute", path, file.Path)
	}
	if utf8.RuneCountInString(content) > maxHostCustomizationContent {
		v.addf("%s.content is longer than %d characters", path, maxHostCustomizationContent)
	}
	user, group, ok := strings.Cut(file.Owner, ":")
	if !ok || user == "" || group == "" || strings.Contains(group, ":") ||
		utf8.RuneCountInString(file.Owner) > maxHostCustomizationOwner {
		v.addf("%s.owner must use user:group format, for example %q", path, "root:root")
	}
	// The API also refuses mode 000, which the pattern allows.
	if !hostCustomizationPermissionsRE.MatchString(file.Permissions) || strings.Trim(file.Permissions, "0") == "" {
		v.addf("%s.permissions %q must be octal permission bits, for example %q", path, file.Permissions, "0644")
	}
}
