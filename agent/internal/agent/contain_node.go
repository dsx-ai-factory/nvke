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

	var enabledState, activeState string
	for attempt := 1; attempt <= containAttempts; attempt++ {
		// Every attempt, so a mask that failed or went missing is put back.
		bestEffort(ctx, runner, "systemctl", "mask", kubeletServiceName)
		bestEffort(ctx, runner, "systemctl", "kill", "--kill-whom=all", "--signal=SIGKILL", kubeletServiceName)

		enabledState = systemctlState(runner, "is-enabled", kubeletServiceName)
		activeState = systemctlState(runner, "is-active", kubeletServiceName)
		if strings.HasPrefix(enabledState, "masked") && kubeletUnitStopped(activeState) {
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

// parkKubeletUnit saves a regular kubelet unit, which systemctl mask will not
// replace; mask --force would destroy the only copy, which recovery needs. A hard
// link fails if the backup exists, so an overlapping run cannot overwrite it where
// a rename would.
func (s *NodeAgentServer) parkKubeletUnit(ctx context.Context) {
	path := s.resolveFilePath(kubeletUnitPath)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return
	}
	backup := path + containedUnitSuffix
	if err := os.Link(path, backup); err != nil {
		// A run that stopped between the link and the remove left both names on one
		// file: finish its removal. A backup that is a different file stays untouched.
		saved, statErr := os.Lstat(backup)
		if statErr != nil || !os.SameFile(info, saved) {
			slog.WarnContext(ctx, "could not save the kubelet unit before masking it", "path", path, "err", err)
			return
		}
		// An overlapping call may have parked and masked the unit since the first look:
		// never remove a mask.
		if now, nowErr := os.Lstat(path); nowErr != nil || !now.Mode().IsRegular() || !os.SameFile(now, saved) {
			return
		}
	}
	if err := os.Remove(path); err != nil {
		slog.WarnContext(ctx, "could not remove the kubelet unit after saving it", "path", path, "err", err)
	}
}

// kubeletUnitStopped accepts only states that prove the unit stopped. Empty or
// unknown output, such as a failed systemctl, must not verify.
func kubeletUnitStopped(state string) bool {
	return state == "inactive" || state == "failed"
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
		if ids, err = listControlPlaneContainerIDs(runner, containerName); err == nil {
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
	if ids, err = listControlPlaneContainerIDs(runner, containerName); err == nil && len(ids) == 0 {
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

// listControlPlaneContainerIDs lists the running containers of a kubeadm
// control-plane static pod. kubeadm labels those pods component=<name> and
// tier=control-plane in kube-system. A customer pod, or another kube-system pod that
// merely shares the container's name or the pod name's prefix, does not carry both,
// and containment must not kill it. Matching on the labels avoids needing the node
// name, which can differ from the hostname.
func listControlPlaneContainerIDs(runner nvkeutils.CommandRunner, containerName string) ([]string, error) {
	pods, err := runner.RunSplitOutput("crictl", []string{
		"pods", "--namespace=kube-system", "--label=component=" + containerName, "--label=tier=control-plane", "-q",
	}, nil)
	if err != nil {
		return nil, fmt.Errorf("crictl pods %s: %w: %s", containerName, err, strings.TrimSpace(string(pods.Stderr)))
	}
	var ids []string
	for _, pod := range strings.Fields(string(pods.Stdout)) {
		out, err := runner.RunSplitOutput("crictl", []string{"ps", "--pod", pod, "--name", "^" + containerName + "$", "-q"}, nil)
		if err != nil {
			return nil, fmt.Errorf("crictl ps %s: %w: %s", containerName, err, strings.TrimSpace(string(out.Stderr)))
		}
		ids = append(ids, strings.Fields(string(out.Stdout))...)
	}
	return ids, nil
}
