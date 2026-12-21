// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"
	nvkeutils "github.com/dsx-ai-factory/nvke/agent/pkg/utils"
)

const (
	containStepKubelet       = "kubelet"
	containStepKubeAPIServer = "kube-apiserver"
	containStepEtcd          = "etcd"

	// Recovery unmasks the kubelet, renames the unit back and enables it again,
	// because masking removes the boot enablement.
	kubeletUnitPath     = "/etc/systemd/system/kubelet.service"
	containedUnitSuffix = ".nvke-contained"

	containAttempts = 5
)

var containPollInterval = time.Second

// ContainNode does not take staticPodMutationMu, which graceful shutdown,
// defragmentation and renewal hold for minutes. Every step runs even when an earlier
// one failed: a kubelet that will not die is no reason to leave the apiserver alive.
func (s *NodeAgentServer) ContainNode(ctx context.Context, req *pb.ContainNodeRequest) (*pb.ContainNodeResponse, error) {
	defer logRPCSpan(ctx, "ContainNode")()
	if req == nil {
		err := status.Error(codes.InvalidArgument, "request is nil")
		slog.Error("failed to contain node", "err", err)
		return nil, err
	}

	role := ""
	if s.NodeStatus != nil {
		role = s.NodeStatus.Role
	}
	// Before anything is touched, so the record exists whatever happens next.
	slog.Warn("containing node", "requestedBy", req.GetRequestedBy(), "reason", req.GetReason(), "role", role)

	runner := s.Runner
	if runner == nil {
		runner = &nvkeutils.ExecRunner{}
	}

	steps := []*pb.ContainNodeStep{s.containKubelet(ctx, runner)}
	// A node with no recorded role gets the control-plane steps too: killing a
	// container that is not there is harmless, leaving one alive is not.
	if !strings.EqualFold(role, WorkerRole) {
		steps = append(steps,
			containStaticPod(ctx, runner, containStepKubeAPIServer),
			containStaticPod(ctx, runner, containStepEtcd),
		)
	}

	contained := true
	for _, step := range steps {
		if !step.GetVerified() {
			contained = false
		}
	}
	if !contained {
		slog.Error("node not fully contained", "role", role)
	}
	return &pb.ContainNodeResponse{Contained: contained, Steps: steps}, nil
}

// containKubelet masks the unit before killing it, so nothing can start it again.
// Exit statuses are ignored: the unit may already be masked or stopped, and the
// state it ends in is what counts.
func (s *NodeAgentServer) containKubelet(ctx context.Context, runner nvkeutils.CommandRunner) *pb.ContainNodeStep {
	step := &pb.ContainNodeStep{Name: containStepKubelet}

	s.parkKubeletUnit(ctx)
	bestEffort(ctx, runner, "systemctl", "mask", kubeletServiceName)

	var enabledState, activeState string
	for attempt := 1; attempt <= containAttempts; attempt++ {
		bestEffort(ctx, runner, "systemctl", "kill", "--kill-whom=all", "--signal=SIGKILL", kubeletServiceName)

		enabledState = systemctlState(runner, "is-enabled", kubeletServiceName)
		activeState = systemctlState(runner, "is-active", kubeletServiceName)
		if strings.HasPrefix(enabledState, "masked") && !kubeletUnitRunning(activeState) {
			step.Verified = true
			return step
		}
		if !waitContainInterval(ctx) {
			break
		}
	}
	step.Detail = fmt.Sprintf("kubelet unit is %q and %q, want masked and not running", enabledState, activeState)
	return step
}

func bestEffort(ctx context.Context, runner nvkeutils.CommandRunner, name string, args ...string) {
	if out, err := runner.Run(name, args, nil); err != nil {
		slog.WarnContext(ctx, "containment command failed", "command", name, "args", args,
			"err", err, "output", strings.TrimSpace(string(out)))
	}
}

// parkKubeletUnit renames a regular kubelet unit, which systemctl mask will not
// replace. mask --force would destroy the only copy, which recovery needs.
func (s *NodeAgentServer) parkKubeletUnit(ctx context.Context) {
	path := s.resolveFilePath(kubeletUnitPath)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return
	}
	if err := os.Rename(path, path+containedUnitSuffix); err != nil {
		slog.WarnContext(ctx, "could not park the kubelet unit before masking it", "path", path, "err", err)
	}
}

func kubeletUnitRunning(state string) bool {
	switch state {
	case "active", "activating", "reloading", "deactivating":
		return true
	default:
		return false
	}
}

// systemctlState reads only the output: these queries exit non-zero for the very
// states looked for (masked, inactive).
func systemctlState(runner nvkeutils.CommandRunner, verb, unit string) string {
	out, _ := runner.RunSplitOutput("systemctl", []string{verb, unit}, nil)
	return strings.TrimSpace(string(out.Stdout))
}

// containStaticPod kills the named static pod's containers with a zero timeout, so
// the runtime sends SIGKILL at once. A failed listing is not an empty one.
func containStaticPod(ctx context.Context, runner nvkeutils.CommandRunner, containerName string) *pb.ContainNodeStep {
	step := &pb.ContainNodeStep{Name: containerName}

	var ids []string
	var err error
	for attempt := 1; attempt <= containAttempts; attempt++ {
		if ids, err = listStaticPodContainerIDs(runner, containerName); err == nil {
			if len(ids) == 0 {
				step.Verified = true
				return step
			}
			for _, id := range ids {
				bestEffort(ctx, runner, "crictl", "stop", "--timeout", "0", id)
			}
		}
		if !waitContainInterval(ctx) {
			break
		}
	}

	// The last attempt ends in a kill, so look once more.
	if ids, err = listStaticPodContainerIDs(runner, containerName); err == nil && len(ids) == 0 {
		step.Verified = true
		return step
	}
	if err != nil {
		step.Detail = fmt.Sprintf("could not list %s containers: %v", containerName, err)
	} else {
		step.Detail = fmt.Sprintf("%d %s container(s) still running after %d attempts", len(ids), containerName, containAttempts)
	}
	return step
}

func waitContainInterval(ctx context.Context) bool {
	timer := time.NewTimer(containPollInterval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
