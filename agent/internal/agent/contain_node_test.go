// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"
	nvkeutils "github.com/dsx-ai-factory/nvke/agent/pkg/utils"
)

// containRunner fakes systemctl and crictl with state: killing the kubelet changes
// what is-active reports, and stopping a container removes it from the listing.
type containRunner struct {
	mu    sync.Mutex
	calls []string

	kubeletEnabled      string
	kubeletActive       string
	kubeletSurvivesKill bool
	killErr             error
	// unitFile is where the kubelet unit lives; like systemd, mask fails while a
	// regular file is there.
	unitFile string
	// maskFailures is how many systemctl mask calls fail before one succeeds.
	maskFailures int

	containers map[string][]string
	survivors  map[string]bool
	listErr    error
	// customerContainers are other tenants' containers that share a static pod's name.
	customerContainers map[string][]string
}

func newContainRunner() *containRunner {
	return &containRunner{
		kubeletEnabled: "enabled",
		kubeletActive:  "active",
		containers: map[string][]string{
			"kube-apiserver": {"api-1"},
			"etcd":           {"etcd-1"},
		},
	}
}

func (r *containRunner) record(name string, args []string) string {
	call := strings.Join(append([]string{name}, args...), " ")
	r.calls = append(r.calls, call)
	return call
}

func (r *containRunner) Run(name string, args []string, _ *nvkeutils.CommandOptions) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.record(name, args)
	switch {
	case name == "systemctl" && len(args) > 0 && args[0] == "mask":
		if r.maskFailures > 0 {
			r.maskFailures--
			return nil, errors.New("Failed to mask unit")
		}
		if info, err := os.Lstat(r.unitFile); r.unitFile != "" && err == nil && info.Mode().IsRegular() {
			return nil, errors.New("Failed to mask unit: File '" + r.unitFile + "' already exists")
		}
		r.kubeletEnabled = "masked"
	case name == "systemctl" && len(args) > 0 && args[0] == "kill":
		if r.killErr != nil {
			return nil, r.killErr
		}
		if !r.kubeletSurvivesKill {
			r.kubeletActive = "inactive"
		}
	case name == "crictl" && len(args) >= 4 && args[0] == "stop":
		id := args[len(args)-1]
		for containerName, ids := range r.containers {
			if r.survivors[containerName] {
				continue
			}
			kept := ids[:0:0]
			for _, existing := range ids {
				if existing != id {
					kept = append(kept, existing)
				}
			}
			r.containers[containerName] = kept
		}
	}
	return nil, nil
}

func (r *containRunner) RunSplitOutput(name string, args []string, _ *nvkeutils.CommandOptions) (nvkeutils.CommandOutput, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.record(name, args)
	if name == "systemctl" && len(args) == 2 {
		switch args[0] {
		case "is-enabled":
			// Real systemctl prints "masked" and exits 1.
			return nvkeutils.CommandOutput{Stdout: []byte(r.kubeletEnabled + "\n")}, errors.New("exit status 1")
		case "is-active":
			return nvkeutils.CommandOutput{Stdout: []byte(r.kubeletActive + "\n")}, errors.New("exit status 3")
		}
	}
	if name == "crictl" && len(args) > 0 && args[0] == "ps" {
		if r.listErr != nil {
			return nvkeutils.CommandOutput{Stderr: []byte("cannot connect to containerd")}, r.listErr
		}
		var containerName string
		for i, arg := range args {
			if arg == "--label" && i+1 < len(args) {
				containerName = strings.TrimPrefix(args[i+1], "io.kubernetes.container.name=")
			}
		}
		type container struct {
			ID     string            `json:"id"`
			Labels map[string]string `json:"labels"`
		}
		var out struct {
			Containers []container `json:"containers"`
		}
		for _, id := range r.containers[containerName] {
			out.Containers = append(out.Containers, container{ID: id, Labels: map[string]string{
				"io.kubernetes.pod.namespace": "kube-system", "io.kubernetes.pod.name": containerName + "-node-1",
			}})
		}
		// The listing is by container name only, so it also returns a customer's.
		for _, id := range r.customerContainers[containerName] {
			out.Containers = append(out.Containers, container{ID: id, Labels: map[string]string{
				"io.kubernetes.pod.namespace": "customer", "io.kubernetes.pod.name": containerName + "-0",
			}})
		}
		body, err := json.Marshal(out)
		return nvkeutils.CommandOutput{Stdout: body}, err
	}
	return nvkeutils.CommandOutput{}, nil
}

func (r *containRunner) RunDetached(name string, args []string, _ *nvkeutils.CommandOptions) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.record(name, args)
	return nil
}

func (r *containRunner) callIndex(prefix string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, call := range r.calls {
		if strings.HasPrefix(call, prefix) {
			return i
		}
	}
	return -1
}

func (r *containRunner) hasCall(prefix string) bool {
	return r.callIndex(prefix) >= 0
}

func fastContain(t *testing.T) {
	t.Helper()
	previous := containPollInterval
	containPollInterval = time.Millisecond
	t.Cleanup(func() { containPollInterval = previous })
}

// containTestServer roots the server in a temporary directory, so parking the kubelet
// unit can never touch the host's real unit file.
func containTestServer(t *testing.T, role string, runner nvkeutils.CommandRunner) *NodeAgentServer {
	t.Helper()
	return &NodeAgentServer{Runner: runner, NodeStatus: &NodeStatus{Role: role}, RootPath: t.TempDir()}
}

func stepsByName(response *pb.ContainNodeResponse) map[string]*pb.ContainNodeStep {
	out := map[string]*pb.ContainNodeStep{}
	for _, step := range response.GetSteps() {
		out[step.GetName()] = step
	}
	return out
}

func stepNames(response *pb.ContainNodeResponse) []string {
	names := []string{}
	for _, step := range response.GetSteps() {
		names = append(names, step.GetName())
	}
	return names
}

func TestContainNodeControlPlane(t *testing.T) {
	fastContain(t)
	runner := newContainRunner()
	server := containTestServer(t, ControlPlaneRole, runner)

	response, err := server.ContainNode(context.Background(), &pb.ContainNodeRequest{RequestedBy: "admin", Reason: "key leaked"})

	require.NoError(t, err)
	assert.True(t, response.GetContained())
	assert.Equal(t, []string{"kubelet", "kube-apiserver", "etcd"}, stepNames(response))
	for _, step := range response.GetSteps() {
		assert.True(t, step.GetVerified(), "step %s: %s", step.GetName(), step.GetDetail())
		assert.Empty(t, step.GetDetail())
	}

	// Mask, then kill the kubelet, then the containers: nothing can restart them.
	mask := runner.callIndex("systemctl mask kubelet")
	kill := runner.callIndex("systemctl kill")
	crictlStop := runner.callIndex("crictl stop")
	require.GreaterOrEqual(t, mask, 0)
	assert.Less(t, mask, kill)
	assert.Less(t, kill, crictlStop)

	assert.True(t, runner.hasCall("crictl stop --timeout 0 api-1"))
	assert.True(t, runner.hasCall("crictl stop --timeout 0 etcd-1"))
	assert.True(t, runner.hasCall("systemctl kill --kill-whom=all --signal=SIGKILL kubelet"))
}

func TestContainNodeWorkerStopsOnlyTheKubelet(t *testing.T) {
	fastContain(t)
	runner := newContainRunner()
	server := containTestServer(t, WorkerRole, runner)

	response, err := server.ContainNode(context.Background(), &pb.ContainNodeRequest{})

	require.NoError(t, err)
	assert.True(t, response.GetContained())
	assert.Equal(t, []string{"kubelet"}, stepNames(response))
	assert.False(t, runner.hasCall("crictl"), "a worker must not touch the CRI")
}

func TestContainNodeWithoutARecordedRoleGetsTheSuperset(t *testing.T) {
	fastContain(t)
	for name, build := range map[string]func(*testing.T) *NodeAgentServer{
		"empty role": func(t *testing.T) *NodeAgentServer { return containTestServer(t, "", newContainRunner()) },
		"no node state": func(t *testing.T) *NodeAgentServer {
			server := containTestServer(t, "", newContainRunner())
			server.NodeStatus = nil
			return server
		},
	} {
		t.Run(name, func(t *testing.T) {
			response, err := build(t).ContainNode(context.Background(), &pb.ContainNodeRequest{})

			require.NoError(t, err)
			assert.True(t, response.GetContained())
			assert.Equal(t, []string{"kubelet", "kube-apiserver", "etcd"}, stepNames(response))
		})
	}
}

func TestContainNodeIsIdempotent(t *testing.T) {
	fastContain(t)
	runner := newContainRunner()
	server := containTestServer(t, ControlPlaneRole, runner)

	first, err := server.ContainNode(context.Background(), &pb.ContainNodeRequest{})
	require.NoError(t, err)
	require.True(t, first.GetContained())

	// systemctl kill on a stopped unit fails; the state is what counts.
	runner.killErr = errors.New("Unit kubelet.service is not loaded")
	second, err := server.ContainNode(context.Background(), &pb.ContainNodeRequest{})

	require.NoError(t, err)
	assert.True(t, second.GetContained())
}

func TestContainNodeReportsAKubeletThatWillNotDieAndStillKillsTheRest(t *testing.T) {
	fastContain(t)
	runner := newContainRunner()
	runner.kubeletSurvivesKill = true
	server := containTestServer(t, ControlPlaneRole, runner)

	response, err := server.ContainNode(context.Background(), &pb.ContainNodeRequest{})

	require.NoError(t, err)
	assert.False(t, response.GetContained())
	steps := stepsByName(response)
	assert.False(t, steps["kubelet"].GetVerified())
	assert.Contains(t, steps["kubelet"].GetDetail(), "active")
	assert.True(t, steps["kube-apiserver"].GetVerified())
	assert.True(t, steps["etcd"].GetVerified())
}

func TestContainNodeReportsAContainerThatSurvives(t *testing.T) {
	fastContain(t)
	runner := newContainRunner()
	runner.survivors = map[string]bool{"etcd": true}
	server := containTestServer(t, ControlPlaneRole, runner)

	response, err := server.ContainNode(context.Background(), &pb.ContainNodeRequest{})

	require.NoError(t, err)
	assert.False(t, response.GetContained())
	steps := stepsByName(response)
	assert.True(t, steps["kube-apiserver"].GetVerified())
	assert.False(t, steps["etcd"].GetVerified())
	assert.Contains(t, steps["etcd"].GetDetail(), "still running")
}

func TestContainNodeReportsAnUnreachableRuntime(t *testing.T) {
	fastContain(t)
	runner := newContainRunner()
	runner.listErr = errors.New("exit status 1")
	server := containTestServer(t, ControlPlaneRole, runner)

	response, err := server.ContainNode(context.Background(), &pb.ContainNodeRequest{})

	require.NoError(t, err)
	assert.False(t, response.GetContained())
	steps := stepsByName(response)
	assert.True(t, steps["kubelet"].GetVerified())
	assert.False(t, steps["kube-apiserver"].GetVerified())
	assert.Contains(t, steps["kube-apiserver"].GetDetail(), "could not list")
}

func TestContainNodeRejectsANilRequest(t *testing.T) {
	_, err := containTestServer(t, ControlPlaneRole, newContainRunner()).ContainNode(context.Background(), nil)

	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

// Containment must not queue behind operations that hold this lock for minutes.
func TestContainNodeDoesNotWaitForTheStaticPodMutationLock(t *testing.T) {
	fastContain(t)
	server := containTestServer(t, ControlPlaneRole, newContainRunner())
	server.staticPodMutationMu.Lock()
	defer server.staticPodMutationMu.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = server.ContainNode(context.Background(), &pb.ContainNodeRequest{})
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("ContainNode blocked on staticPodMutationMu")
	}
}

// Without parking a regular unit file, mask fails and a reboot brings the kubelet,
// etcd and the apiserver back.
func TestContainNodeParksAKubeletUnitThatIsARegularFile(t *testing.T) {
	fastContain(t)
	root := t.TempDir()
	unit := filepath.Join(root, kubeletUnitPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(unit), 0o755))
	require.NoError(t, os.WriteFile(unit, []byte("[Unit]\nDescription=kubelet\n"), 0o644))
	runner := newContainRunner()
	runner.unitFile = unit
	server := containTestServer(t, ControlPlaneRole, runner)
	server.RootPath = root

	response, err := server.ContainNode(context.Background(), &pb.ContainNodeRequest{})

	require.NoError(t, err)
	assert.True(t, response.GetContained(), "%v", response.GetSteps())
	_, statErr := os.Lstat(unit)
	assert.True(t, errors.Is(statErr, os.ErrNotExist), "the unit file is moved out of the way")
	parked, err := os.ReadFile(unit + containedUnitSuffix)
	require.NoError(t, err, "the unit is kept for recovery, not destroyed")
	assert.Equal(t, "[Unit]\nDescription=kubelet\n", string(parked))

	again, err := server.ContainNode(context.Background(), &pb.ContainNodeRequest{})
	require.NoError(t, err)
	assert.True(t, again.GetContained())
}

// A customer pod can have a container named etcd; containment must not kill it.
func TestContainNodeLeavesACustomerContainerNamedLikeAControlPlaneOneAlone(t *testing.T) {
	fastContain(t)
	runner := newContainRunner()
	runner.customerContainers = map[string][]string{"etcd": {"customer-etcd-1"}, "kube-apiserver": {"customer-api-1"}}
	server := containTestServer(t, ControlPlaneRole, runner)

	response, err := server.ContainNode(context.Background(), &pb.ContainNodeRequest{})

	require.NoError(t, err)
	assert.True(t, response.GetContained(), "%v", response.GetSteps())
	assert.True(t, runner.hasCall("crictl stop --timeout 0 etcd-1"))
	assert.False(t, runner.hasCall("crictl stop --timeout 0 customer-"), "a customer container was stopped")
}

// Empty or unknown is-active output, such as a failed systemctl, must not verify.
func TestContainNodeDoesNotVerifyAnUnknownKubeletState(t *testing.T) {
	fastContain(t)
	runner := newContainRunner()
	runner.kubeletActive = ""
	runner.kubeletSurvivesKill = true
	server := containTestServer(t, WorkerRole, runner)

	response, err := server.ContainNode(context.Background(), &pb.ContainNodeRequest{})

	require.NoError(t, err)
	assert.False(t, response.GetContained())
}

// A second run must never replace the saved unit, which recovery needs.
func TestContainNodeDoesNotOverwriteASavedKubeletUnit(t *testing.T) {
	fastContain(t)
	root := t.TempDir()
	unit := filepath.Join(root, kubeletUnitPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(unit), 0o755))
	require.NoError(t, os.WriteFile(unit, []byte("new"), 0o644))
	require.NoError(t, os.WriteFile(unit+containedUnitSuffix, []byte("original"), 0o644))
	runner := newContainRunner()
	runner.unitFile = unit
	server := containTestServer(t, WorkerRole, runner)
	server.RootPath = root

	_, err := server.ContainNode(context.Background(), &pb.ContainNodeRequest{})

	require.NoError(t, err)
	saved, err := os.ReadFile(unit + containedUnitSuffix)
	require.NoError(t, err)
	assert.Equal(t, "original", string(saved))
}

// A run that stopped between the link and the remove leaves both names on one
// file. The next run must finish the removal, or mask can never succeed.
func TestContainNodeFinishesAnInterruptedParking(t *testing.T) {
	fastContain(t)
	root := t.TempDir()
	unit := filepath.Join(root, kubeletUnitPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(unit), 0o755))
	require.NoError(t, os.WriteFile(unit, []byte("[Unit]\n"), 0o644))
	require.NoError(t, os.Link(unit, unit+containedUnitSuffix))
	runner := newContainRunner()
	runner.unitFile = unit
	server := containTestServer(t, WorkerRole, runner)
	server.RootPath = root

	response, err := server.ContainNode(context.Background(), &pb.ContainNodeRequest{})

	require.NoError(t, err)
	assert.True(t, response.GetContained(), "%v", response.GetSteps())
	_, statErr := os.Lstat(unit)
	assert.True(t, errors.Is(statErr, os.ErrNotExist), "the regular unit is removed so mask can proceed")
	saved, err := os.ReadFile(unit + containedUnitSuffix)
	require.NoError(t, err)
	assert.Equal(t, "[Unit]\n", string(saved), "the saved copy survives")
}

// A mask that failed, or that an overlapping call removed, is put back by the next
// attempt, so the node ends masked instead of reporting a stale result.
func TestContainNodePutsBackAMaskThatFailed(t *testing.T) {
	fastContain(t)
	runner := newContainRunner()
	runner.maskFailures = 1
	server := containTestServer(t, WorkerRole, runner)

	response, err := server.ContainNode(context.Background(), &pb.ContainNodeRequest{})

	require.NoError(t, err)
	assert.True(t, response.GetContained(), "%v", response.GetSteps())
}
