// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	pb "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"
)

const (
	defaultCloudInitStatusCheckName = "cloud-init-status"
	dsxCIDATAConsumedPath           = "/var/lib/dsxos/.cidata-consumed"
	cloudInitStatusJSONPath         = "/run/cloud-init/status.json"
	cloudInitResultJSONPath         = "/run/cloud-init/result.json"
	cloudInitStageInitLocal         = "init-local"
	cloudInitStageInit              = "init"
	cloudInitStageModulesConfig     = "modules-config"
	cloudInitStageModulesFinal      = "modules-final"
)

// cloudInitStatusRecoverableExitCode is the exit code `cloud-init status` uses
// to report recoverable errors, which it reports as a "degraded" status. It
// says nothing about how far cloud-init got: "degraded done" means cloud-init
// completed its work and recorded warnings on the way, so it still satisfies a
// completion check. Exit code 1 means cloud-init hit an unrecoverable error.
// See https://docs.cloud-init.io/en/latest/explanation/failure_states.html.
const cloudInitStatusRecoverableExitCode = 2

func (s *NodeAgentServer) ExecuteNodePreflight(
	ctx context.Context,
	req *pb.ExecuteNodePreflightRequest,
) (*pb.ExecuteNodePreflightResponse, error) {
	defer logRPCSpan(ctx, "ExecuteNodePreflight")()

	if req == nil || !hasExecuteNodePreflightWork(req) {
		return nodePreflightErrorResponse(
			"at least one node check, check_cloud_init_status, or kubeadm_preflight is required",
		), nil
	}

	resp := &pb.ExecuteNodePreflightResponse{
		Status: ReadyStatus,
	}

	if req.GetCheckCloudInitStatus() != nil {
		result, err := s.runCloudInitStatusPreflightCheck()
		if err != nil {
			return nodePreflightErrorResponse(err.Error()), nil
		}
		if !result.GetPassed() {
			resp.Status = NotReadyStatus
		}
		resp.Results = append(resp.Results, result)
	}

	for i, check := range req.GetChecks() {
		result, err := s.runNodePreflightCheck(check, i)
		if err != nil {
			return nodePreflightErrorResponse(err.Error()), nil
		}
		if !result.GetPassed() {
			resp.Status = NotReadyStatus
		}
		resp.Results = append(resp.Results, result)
	}

	if k := req.GetKubeadmPreflight(); k != nil {
		kubeadmResp, err := s.runKubeadmPreflight(ctx, k.GetConfig(), k.GetRole())
		if err != nil {
			return nodePreflightErrorResponse(err.Error()), nil
		}
		resp.KubeadmPreflight = kubeadmResp
		if strings.EqualFold(kubeadmResp.GetStatus(), ErrorStatus) {
			resp.Status = ErrorStatus
		} else if resp.Status == ReadyStatus && !strings.EqualFold(kubeadmResp.GetStatus(), ReadyStatus) {
			resp.Status = NotReadyStatus
		}
	}

	if !strings.EqualFold(resp.GetStatus(), ReadyStatus) {
		resp.ErrorMessage = executeNodePreflightErrorMessage(resp)
	}

	return resp, nil
}

func hasExecuteNodePreflightWork(req *pb.ExecuteNodePreflightRequest) bool {
	if req == nil {
		return false
	}
	return len(req.GetChecks()) > 0 ||
		req.GetCheckCloudInitStatus() != nil ||
		req.GetKubeadmPreflight() != nil
}

func (s *NodeAgentServer) runCloudInitStatusPreflightCheck() (*pb.NodePreflightResult, error) {
	markerPath, err := s.resolveNodeAbsolutePath(dsxCIDATAConsumedPath)
	if err != nil {
		return nil, fmt.Errorf("check_cloud_init_status: resolve DSX CIDATA completion marker: %w", err)
	}
	if info, err := os.Lstat(markerPath); err == nil && info.Mode().IsRegular() {
		return &pb.NodePreflightResult{
			Name:    defaultCloudInitStatusCheckName,
			Passed:  true,
			Message: fmt.Sprintf("DSX CIDATA configuration complete: %s", dsxCIDATAConsumedPath),
		}, nil
	} else if !os.IsNotExist(err) {
		if err == nil {
			return nil, fmt.Errorf("check_cloud_init_status: DSX CIDATA completion marker is not a regular file: %s", dsxCIDATAConsumedPath)
		}
		return nil, fmt.Errorf("check_cloud_init_status: stat DSX CIDATA completion marker: %w", err)
	}

	if s.Runner == nil {
		return nil, fmt.Errorf("check_cloud_init_status: command runner not configured")
	}

	// --long because the bare status is one word. Run 37745107586 retried
	// this check 44 times over 90 minutes and reported "status: error" every
	// time, which says a node failed cloud-init and not which part of it, and
	// the node was released before anyone could ask. --long adds the failing
	// stage and its message, so the report that reaches the controller names
	// the cause. The status line it already parsed is still the first line.
	output, runErr := s.Runner.Run("cloud-init", []string{"status", "--long"}, nil)
	report := strings.TrimSpace(string(output))

	// A non-zero exit only tells us cloud-init recorded errors, not that it
	// failed to report a status, so the report on stdout still decides this
	// check. Anything other than a degraded exit is treated as fatal.
	if runErr != nil {
		var exitErr *exec.ExitError
		if !errors.As(runErr, &exitErr) {
			return nil, fmt.Errorf("check_cloud_init_status: cloud-init status: %w", runErr)
		}

		if exitCode := exitErr.ExitCode(); exitCode != cloudInitStatusRecoverableExitCode {
			return nil, fmt.Errorf(
				"check_cloud_init_status: cloud-init status exited %d: %s", exitCode, report,
			)
		}
	}

	passed, message, permanentErr := s.evaluateCloudInitStatusWithFallback(report)
	if permanentErr != nil {
		return nil, fmt.Errorf("check_cloud_init_status: %w", permanentErr)
	}

	return &pb.NodePreflightResult{
		Name:    defaultCloudInitStatusCheckName,
		Passed:  passed,
		Message: message,
	}, nil
}

// cloudInitState is the value of the first line of report that starts with
// "status:". --long follows that line with free text -- detail, errors --
// that can say anything, including another status phrase, so only the
// status line decides. extended_status does not match: the prefix is
// checked at the start of the line.
func cloudInitState(report string) string {
	for _, line := range strings.Split(report, "\n") {
		line = strings.ToLower(strings.TrimSpace(line))
		if value, ok := strings.CutPrefix(line, "status:"); ok {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func evaluateCloudInitStatus(output string) (bool, string, error) {
	outputTrimmed := strings.TrimSpace(output)

	switch cloudInitState(outputTrimmed) {
	case "done":
		return true, fmt.Sprintf("cloud-init done: %s", outputTrimmed), nil
	case "error":
		return false, "", fmt.Errorf("cloud-init error status: %s", outputTrimmed)
	}
	if outputTrimmed == "" {
		return false, "cloud-init status returned empty output", nil
	}
	return false, fmt.Sprintf("cloud-init not done: %s", outputTrimmed), nil
}

type cloudInitStageStatus struct {
	Errors   json.RawMessage `json:"errors"`
	Finished json.RawMessage `json:"finished"`
}

type cloudInitStatusV1 struct {
	Stage         json.RawMessage `json:"stage"`
	InitLocal     json.RawMessage `json:"init-local"`
	Init          json.RawMessage `json:"init"`
	ModulesConfig json.RawMessage `json:"modules-config"`
	ModulesFinal  json.RawMessage `json:"modules-final"`
}

type cloudInitStatusFile struct {
	V1 *cloudInitStatusV1 `json:"v1"`
}

type cloudInitResultV1 struct {
	Errors *[]any `json:"errors"`
}

type cloudInitResultFile struct {
	V1 *cloudInitResultV1 `json:"v1"`
}

// evaluateCloudInitStatusWithFallback disambiguates `status: disabled`.
// On autoinstall hosts, a `systemctl daemon-reload` during or after runcmd can
// cause cloud-init-generator to write /run/cloud-init/disabled, masking an
// already-completed (or failed) run on this boot. Because /run/cloud-init is on
// boot-scoped tmpfs, status.json and result.json only exist when cloud-init ran
// on the current boot.
func (s *NodeAgentServer) evaluateCloudInitStatusWithFallback(output string) (bool, string, error) {
	outputTrimmed := strings.TrimSpace(output)
	if cloudInitState(outputTrimmed) != "disabled" {
		return evaluateCloudInitStatus(outputTrimmed)
	}
	return s.evaluateDisabledCloudInitStatus(outputTrimmed)
}

func inspectCloudInitStages(v1 *cloudInitStatusV1) ([]any, string, bool) {
	stages := []struct {
		name string
		raw  json.RawMessage
	}{
		{name: cloudInitStageInitLocal, raw: v1.InitLocal},
		{name: cloudInitStageInit, raw: v1.Init},
		{name: cloudInitStageModulesConfig, raw: v1.ModulesConfig},
		{name: cloudInitStageModulesFinal, raw: v1.ModulesFinal},
	}

	var (
		stageErrors          []any
		stageInvalid         string
		modulesFinalFinished bool
	)
	for _, entry := range stages {
		trimmed := bytes.TrimSpace(entry.raw)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			continue
		}
		var stage cloudInitStageStatus
		if err := json.Unmarshal(trimmed, &stage); err != nil {
			stageInvalid = fmt.Sprintf("invalid stage %s in %s", entry.name, cloudInitStatusJSONPath)
			continue
		}
		if rawErrs := bytes.TrimSpace(stage.Errors); len(rawErrs) > 0 {
			var errs *[]any
			if err := json.Unmarshal(rawErrs, &errs); err != nil || errs == nil {
				stageInvalid = fmt.Sprintf("invalid stage %s errors in %s", entry.name, cloudInitStatusJSONPath)
			} else {
				stageErrors = append(stageErrors, *errs...)
			}
		}
		if rawFin := bytes.TrimSpace(stage.Finished); len(rawFin) > 0 && !bytes.Equal(rawFin, []byte("null")) {
			var finished float64
			if err := json.Unmarshal(rawFin, &finished); err != nil {
				stageInvalid = fmt.Sprintf("invalid stage %s finished in %s", entry.name, cloudInitStatusJSONPath)
			} else if entry.name == cloudInitStageModulesFinal {
				modulesFinalFinished = true
			}
		}
	}

	return stageErrors, stageInvalid, modulesFinalFinished
}

func (s *NodeAgentServer) evaluateDisabledCloudInitStatus(report string) (bool, string, error) {
	statusPath, err := s.resolveNodeAbsolutePath(cloudInitStatusJSONPath)
	if err != nil {
		return false, "", fmt.Errorf("resolve %s: %w", cloudInitStatusJSONPath, err)
	}
	var (
		statusDoc            cloudInitStatusFile
		statusReason         string
		stageErrors          []any
		stageInvalid         string
		modulesFinalFinished bool
	)
	statusBytes, err := os.ReadFile(statusPath)
	switch {
	case err == nil:
		if unmarshalErr := json.Unmarshal(statusBytes, &statusDoc); unmarshalErr != nil {
			statusReason = fmt.Sprintf("invalid %s: %v", cloudInitStatusJSONPath, unmarshalErr)
		} else if statusDoc.V1 == nil {
			statusReason = fmt.Sprintf("incomplete %s", cloudInitStatusJSONPath)
		} else {
			trimmedStage := bytes.TrimSpace(statusDoc.V1.Stage)
			switch {
			case len(trimmedStage) == 0:
				statusReason = fmt.Sprintf("incomplete %s", cloudInitStatusJSONPath)
			case !bytes.Equal(trimmedStage, []byte("null")):
				return false, fmt.Sprintf("cloud-init not done (stage %s running): %s", trimmedStage, report), nil
			}
			stageErrors, stageInvalid, modulesFinalFinished = inspectCloudInitStages(statusDoc.V1)
		}
	case os.IsNotExist(err):
		statusReason = fmt.Sprintf("missing %s", cloudInitStatusJSONPath)
	default:
		return false, "", fmt.Errorf("read %s: %w", cloudInitStatusJSONPath, err)
	}

	resultPath, err := s.resolveNodeAbsolutePath(cloudInitResultJSONPath)
	if err != nil {
		return false, "", fmt.Errorf("resolve %s: %w", cloudInitResultJSONPath, err)
	}
	var (
		resultDoc    cloudInitResultFile
		resultReason string
		resultErrors []any
	)
	resultBytes, err := os.ReadFile(resultPath)
	switch {
	case err == nil:
		if unmarshalErr := json.Unmarshal(resultBytes, &resultDoc); unmarshalErr != nil {
			resultReason = fmt.Sprintf("invalid %s: %v", cloudInitResultJSONPath, unmarshalErr)
		} else if resultDoc.V1 == nil || resultDoc.V1.Errors == nil {
			resultReason = fmt.Sprintf("incomplete %s", cloudInitResultJSONPath)
		} else {
			resultErrors = *resultDoc.V1.Errors
		}
	case os.IsNotExist(err):
		resultReason = fmt.Sprintf("missing %s", cloudInitResultJSONPath)
	default:
		return false, "", fmt.Errorf("read %s: %w", cloudInitResultJSONPath, err)
	}

	allErrors := make([]any, 0, len(resultErrors)+len(stageErrors))
	allErrors = append(allErrors, resultErrors...)
	allErrors = append(allErrors, stageErrors...)
	if len(allErrors) > 0 {
		return false, "", fmt.Errorf("cloud-init error status (disabled after run): errors=%v: %s", allErrors, report)
	}

	if statusReason != "" {
		return false, fmt.Sprintf("cloud-init not done (%s): %s", statusReason, report), nil
	}
	if stageInvalid != "" {
		return false, fmt.Sprintf("cloud-init not done (%s): %s", stageInvalid, report), nil
	}
	if resultReason != "" {
		return false, fmt.Sprintf("cloud-init not done (%s): %s", resultReason, report), nil
	}
	if !modulesFinalFinished {
		return false, fmt.Sprintf("cloud-init not done (modules-final not finished): %s", report), nil
	}

	return true, fmt.Sprintf("cloud-init done (completed before disabled): %s", report), nil
}

func nodePreflightErrorResponse(message string) *pb.ExecuteNodePreflightResponse {
	return &pb.ExecuteNodePreflightResponse{
		Status:       ErrorStatus,
		ErrorMessage: message,
	}
}

func executeNodePreflightErrorMessage(resp *pb.ExecuteNodePreflightResponse) string {
	if resp == nil {
		return ""
	}

	if msg := strings.TrimSpace(resp.GetErrorMessage()); msg != "" {
		return msg
	}

	if k := resp.GetKubeadmPreflight(); k != nil {
		if msg := strings.TrimSpace(k.GetErrorMessage()); msg != "" {
			return msg
		}
	}

	var parts []string
	for _, r := range resp.GetResults() {
		if r.GetPassed() {
			continue
		}
		name := strings.TrimSpace(r.GetName())
		msg := strings.TrimSpace(r.GetMessage())
		switch {
		case name != "" && msg != "":
			parts = append(parts, fmt.Sprintf("%s: %s", name, msg))
		case name != "":
			parts = append(parts, name)
		case msg != "":
			parts = append(parts, msg)
		}
	}
	if len(parts) > 0 {
		return strings.Join(parts, "; ")
	}

	return fmt.Sprintf("preflight status: %s", resp.GetStatus())
}

func (s *NodeAgentServer) runNodePreflightCheck(
	check *pb.NodePreflightCheck,
	index int,
) (*pb.NodePreflightResult, error) {
	switch c := check.GetCheck().(type) {
	case *pb.NodePreflightCheck_FileExists:
		return s.runFileExistsPreflightCheck(check.GetName(), c.FileExists, index)
	default:
		return nil, fmt.Errorf("check %d: unsupported or missing check type", index)
	}
}

func (s *NodeAgentServer) runFileExistsPreflightCheck(
	name string,
	check *pb.FileExistsPreflightCheck,
	index int,
) (*pb.NodePreflightResult, error) {
	path := strings.TrimSpace(check.GetPath())
	if path == "" {
		return nil, fmt.Errorf("check %d: file_exists.path is required", index)
	}

	fullPath, err := s.resolveNodeAbsolutePath(path)
	if err != nil {
		return nil, fmt.Errorf("check %d: %w", index, err)
	}

	checkName := strings.TrimSpace(name)
	if checkName == "" {
		checkName = defaultFileExistsPreflightName(path)
	}

	if _, err := os.Stat(fullPath); err == nil {
		return &pb.NodePreflightResult{
			Name:    checkName,
			Passed:  true,
			Message: fmt.Sprintf("file exists: %s", path),
		}, nil
	} else if os.IsNotExist(err) {
		return &pb.NodePreflightResult{
			Name:    checkName,
			Passed:  false,
			Message: fmt.Sprintf("file does not exist: %s", path),
		}, nil
	}
	return nil, fmt.Errorf("check %d: stat %q: %v", index, path, err)
}

func defaultFileExistsPreflightName(path string) string {
	base := filepath.Base(path)
	if base == "" || base == string(filepath.Separator) {
		return "file_exists"
	}
	return "file_exists:" + base
}

func (s *NodeAgentServer) resolveNodeAbsolutePath(absPath string) (string, error) {
	cleaned := filepath.Clean(strings.TrimSpace(absPath))
	if !filepath.IsAbs(cleaned) {
		return "", fmt.Errorf("path must be absolute: %q", absPath)
	}

	root := s.RootPath
	if root == "" {
		return cleaned, nil
	}

	fullPath := filepath.Join(root, strings.TrimPrefix(cleaned, string(filepath.Separator)))
	rel, err := filepath.Rel(root, fullPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path outside root: %q", absPath)
	}
	return fullPath, nil
}
