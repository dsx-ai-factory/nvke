// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	_ "embed"
	"fmt"
	"strings"

	nvkeproto "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"
)

//go:embed scripts/node-preflight-cloud-init.sh
var cloudInitCompletionScript string

const (
	// Minimum agent version whose native ExecuteNodePreflight RPC handles
	// cloud-init status: disabled after a completed boot run.
	minNativeCloudInitPreflightAgentVersion = "0.25.0"
	preflightStatusReady                    = "ready"
	preflightStatusNotReady                 = "notready"
)

func executeNodePreflight(ctx context.Context, client nvkeproto.NodeAgentClient, version string, req *nvkeproto.ExecuteNodePreflightRequest) (*nvkeproto.ExecuteNodePreflightResponse, error) {
	cloudInitCompletionCheckOnly := req.GetCheckCloudInitStatus() != nil && len(req.GetChecks()) == 0 && req.GetKubeadmPreflight() == nil
	if !cloudInitCompletionCheckOnly || VersionAtLeast(version, minNativeCloudInitPreflightAgentVersion, true) {
		return client.ExecuteNodePreflight(ctx, req)
	}
	return executeCloudInitCompletionScript(ctx, client)
}

func executeCloudInitCompletionScript(ctx context.Context, client nvkeproto.NodeAgentClient) (*nvkeproto.ExecuteNodePreflightResponse, error) {
	req := &nvkeproto.ExecuteScriptRequest{ScriptName: "node-preflight-cloud-init", ScriptContents: cloudInitCompletionScript}
	resp, err := client.ExecuteScript(ctx, req)
	if err != nil {
		return nil, err
	}
	if resp.GetStatus() != "success" || resp.GetExitCode() != 0 || resp.GetErrorMessage() != "" {
		return nil, fmt.Errorf("preflight script %s failed: status=%q exit=%d error=%s output=%s", req.GetScriptName(), resp.GetStatus(), resp.GetExitCode(), resp.GetErrorMessage(), resp.GetOutput())
	}
	state, detail, ok := parseCloudInitCompletionScriptOutput(strings.TrimSpace(resp.GetOutput()))
	if !ok {
		return nil, fmt.Errorf("preflight script %s returned invalid readiness: %q", req.GetScriptName(), resp.GetOutput())
	}
	result := &nvkeproto.ExecuteNodePreflightResponse{
		Status: state,
		Results: []*nvkeproto.NodePreflightResult{{
			Name:    "cloud-init-status",
			Passed:  state == preflightStatusReady,
			Message: detail,
		}},
	}
	if state == preflightStatusNotReady {
		result.ErrorMessage = detail
	}
	return result, nil
}

func parseCloudInitCompletionScriptOutput(output string) (string, string, bool) {
	if strings.ContainsAny(output, "\r\n") {
		return "", "", false
	}
	switch {
	case output == preflightStatusReady:
		return preflightStatusReady, "", true
	case output == preflightStatusNotReady:
		return preflightStatusNotReady, "bootstrap completion check pending", true
	case strings.HasPrefix(output, preflightStatusNotReady+":"):
		detail := strings.TrimSpace(strings.TrimPrefix(output, preflightStatusNotReady+":"))
		if detail == "" {
			return "", "", false
		}
		return preflightStatusNotReady, detail, true
	default:
		return "", "", false
	}
}
