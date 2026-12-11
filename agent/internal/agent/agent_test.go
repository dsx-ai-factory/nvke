// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	yaml "gopkg.in/yaml.v2"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	pb "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"
	nvkeutils "github.com/dsx-ai-factory/nvke/agent/pkg/utils"
)

var initOutput = `Your Kubernetes control-plane has initialized successfully!

To start using your cluster, you need to run the following as a regular user:

  mkdir -p $HOME/.kube
  sudo cp -i /etc/kubernetes/admin.conf $HOME/.kube/config
  sudo chown $(id -u):$(id -g) $HOME/.kube/config

You should now deploy a pod network to the cluster.
Run "kubectl apply -f [podnetwork].yaml" with one of the options listed at:
  https://kubernetes.io/docs/concepts/cluster-administration/networking/

Then you can join any number of worker nodes by running the following on each as root:

  kubeadm join 10.128.0.1:6443 --token abcdef.0123456789abcdef \
    --discovery-token-ca-cert-hash sha256:11223344556677889900aabbccddeeff...

To add another control plane node, run the following on the new control plane node:

  kubeadm join 10.128.0.1:6443 --token abcdef.0123456789abcdef \
    --discovery-token-ca-cert-hash sha256:11223344556677889900aabbccddeeff... \
    --control-plane --certificate-key a1b2c3d4e5f6a7b8c9d0a1b2c3d4e5f6
`

type MockRunner struct {
	Output   []byte
	Stderr   []byte
	Err      error
	Runners  []runner
	RunCalls int

	// mu guards RunCalls, which concurrent commands update.
	mu sync.Mutex
}

type concurrentScriptRunner struct {
	started chan struct{}
	release <-chan struct{}

	mu    sync.Mutex
	paths []string
}

func (r *concurrentScriptRunner) Run(
	name string,
	args []string,
	opts *nvkeutils.CommandOptions,
) ([]byte, error) {
	r.mu.Lock()
	r.paths = append(r.paths, name)
	r.mu.Unlock()

	r.started <- struct{}{}
	<-r.release

	return (&nvkeutils.ExecRunner{}).Run(name, args, opts)
}

func (r *concurrentScriptRunner) RunSplitOutput(
	name string,
	args []string,
	opts *nvkeutils.CommandOptions,
) (nvkeutils.CommandOutput, error) {
	output, err := r.Run(name, args, opts)
	return nvkeutils.CommandOutput{Stdout: output}, err
}

func (r *concurrentScriptRunner) RunDetached(
	string,
	[]string,
	*nvkeutils.CommandOptions,
) error {
	return errors.New("detached execution is not supported")
}

func (r *concurrentScriptRunner) Paths() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.paths...)
}

type (
	runner  func(string, []string, *nvkeutils.CommandOptions) (match bool, output []byte, err error)
	runFunc func(string, []string, *nvkeutils.CommandOptions) ([]byte, error)
)

func (m *MockRunner) Run(
	name string,
	args []string,
	opts *nvkeutils.CommandOptions,
) ([]byte, error) { //nolint:ireturntring
	m.mu.Lock()
	m.RunCalls++
	m.mu.Unlock()
	for _, runner := range m.Runners {
		match, output, err := runner(name, args, opts)
		if match {
			return output, err
		}
	}
	return m.Output, m.Err
}

func (m *MockRunner) RunSplitOutput(
	name string,
	args []string,
	opts *nvkeutils.CommandOptions,
) (nvkeutils.CommandOutput, error) {
	output, err := m.Run(name, args, opts)
	return nvkeutils.CommandOutput{Stdout: output, Stderr: m.Stderr}, err
}

func (m *MockRunner) RunDetached(
	name string,
	args []string,
	opts *nvkeutils.CommandOptions,
) error { //nolint:ireturntring
	return m.Err
}

func runForCommand(wantName string, wantArgs []string, run runFunc) runner {
	return func(name string, args []string, opts *nvkeutils.CommandOptions) (bool, []byte, error) {
		if name != wantName {
			return false, nil, nil
		}

		if slices.Equal(args, wantArgs) {
			output, err := run(name, args, opts)
			return true, output, err
		}
		return false, nil, nil
	}
}

type MockFileWriter struct {
	Err          error
	WrittenPath  string
	WrittenData  []byte
	WrittenPerms os.FileMode
}

func (m *MockFileWriter) WriteFile(filename string, data []byte, perm os.FileMode) error {
	m.WrittenPath = filename
	m.WrittenData = data
	m.WrittenPerms = perm
	return m.Err
}

type MockPersister struct {
	mu      sync.Mutex
	Called  bool
	Errored bool
}

func (m *MockPersister) Persist(status *NodeStatus) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Called = true
	if m.Errored {
		return errors.New("persist failed")
	}
	return nil
}

func (m *MockPersister) WasCalled() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.Called
}

func (m *MockPersister) LoadFromStateFile() (*NodeStatus, error) {
	return &NodeStatus{}, nil
}

func TestExecuteKubeadmJoin(t *testing.T) {
	tests := []struct {
		name                   string
		nodeStatus             *NodeStatus
		kubeadmRequest         *pb.KubeadmJoinRequest
		mockRunner             *MockRunner
		mockWriter             *MockFileWriter
		mockPersister          *MockPersister
		expectedStatus         string
		expectedResponseStatus string
		expectedPhase          string
		persisterCalled        bool
	}{
		{
			name:       "Error - Node join pending",
			nodeStatus: &NodeStatus{Status: PendingStatus},
			kubeadmRequest: &pb.KubeadmJoinRequest{
				KubeadmJoinString: "kubeadm join 1.2.3.4:6443 --token abcdef",
			},
			mockRunner:             &MockRunner{Output: []byte("joined"), Err: nil},
			mockWriter:             &MockFileWriter{},
			mockPersister:          &MockPersister{},
			expectedResponseStatus: "pending",
			expectedPhase:          JoinPhase,
			persisterCalled:        true,
		},
		{
			name:       "Already joined - Error join ready",
			nodeStatus: &NodeStatus{Phase: JoinPhase, Status: ReadyStatus},
			kubeadmRequest: &pb.KubeadmJoinRequest{
				KubeadmJoinString: "kubeadm join 1.2.3.4:6443 --token abcdef",
			},
			mockRunner:             &MockRunner{Output: []byte("joined"), Err: nil},
			mockWriter:             &MockFileWriter{},
			mockPersister:          &MockPersister{},
			expectedStatus:         ReadyStatus,
			expectedPhase:          JoinPhase,
			expectedResponseStatus: "error",
			persisterCalled:        true, // We've moved persist into the defer so it should ALWAYS be called
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := &NodeAgentServer{
				Runner:     tt.mockRunner,
				FileWriter: tt.mockWriter,
				Persister:  tt.mockPersister,
				NodeStatus: tt.nodeStatus,
			}

			resp, _ := server.ExecuteKubeadmJoin(context.Background(), tt.kubeadmRequest)
			fmt.Printf("DEBUG: resp: %+v\n", resp)
			assert.Equal(t, tt.expectedResponseStatus, resp.Status)
		})
	}
}

func TestExecuteKubeadmInit(t *testing.T) {
	tests := []struct {
		name                 string
		nodeStatus           *NodeStatus
		req                  *pb.KubeadmInitRequest
		writerErr            error
		expectResponseStatus string
		mockRunner           *MockRunner
	}{
		{
			name:                 "success with standard args",
			expectResponseStatus: "pending",
			nodeStatus: &NodeStatus{
				Status: NotReadyStatus,
				Phase:  "",
			},
			req: &pb.KubeadmInitRequest{
				PodNetworkCidr:       "10.244.0.0/16",
				ControlPlaneEndpoint: "192.168.0.1:6443",
				NoCniInstall:         true,
			},
			mockRunner: &MockRunner{Output: []byte(initOutput), Err: nil},
		},
		{
			name:                 "missing pod network CIDR",
			expectResponseStatus: "error",
			nodeStatus: &NodeStatus{
				Status: NotReadyStatus,
				Phase:  "",
			},
			req: &pb.KubeadmInitRequest{
				ControlPlaneEndpoint: "192.168.0.1:6443",
				PodNetworkCidr:       "",
			},
			mockRunner: &MockRunner{Output: []byte(initOutput), Err: nil},
		},
		{
			name:                 "missing control plane endpoint",
			expectResponseStatus: "error",
			nodeStatus: &NodeStatus{
				Status: NotReadyStatus,
				Phase:  "",
			},
			req: &pb.KubeadmInitRequest{
				PodNetworkCidr:       "10.244.0.0/16",
				ControlPlaneEndpoint: "",
			},
			mockRunner: &MockRunner{Output: []byte("joined"), Err: nil},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mockWriter := &MockFileWriter{Err: tc.writerErr}
			mockPersister := &MockPersister{}

			server := &NodeAgentServer{
				Runner:     tc.mockRunner,
				FileWriter: mockWriter,
				Persister:  mockPersister,
				NodeStatus: tc.nodeStatus,
			}

			resp, _ := server.ExecuteKubeadmInit(context.Background(), tc.req)
			assert.Equal(t, tc.expectResponseStatus, resp.Status)
			// assert.True(t, mockPersister.Called)
		})
	}
}

// TestExecuteKubeadmInitRefusesExternalPKI checks that an agent without external PKI support fails closed: it refuses
// the request and never runs kubeadm, so the cluster's CAs are never self-signed in its place.
func TestExecuteKubeadmInitRefusesExternalPKI(t *testing.T) {
	runner := &MockRunner{Output: []byte(initOutput)}
	server := &NodeAgentServer{
		Runner:     runner,
		FileWriter: &MockFileWriter{},
		Persister:  &MockPersister{},
		NodeStatus: &NodeStatus{Status: NotReadyStatus},
	}

	resp, err := server.ExecuteKubeadmInit(context.Background(), &pb.KubeadmInitRequest{
		PodNetworkCidr:       "10.244.0.0/16",
		ControlPlaneEndpoint: "192.168.0.1:6443",
		NoCniInstall:         true,
		ExternalPki:          &pb.ExternalPKI{ClusterUuid: "11111111-2222-3333-4444-555555555555"},
	})

	require.NoError(t, err)
	assert.Equal(t, ErrorStatus, resp.Status)
	assert.Equal(t, "external PKI is not supported by this agent yet", resp.ErrorMessage)
	assert.Equal(t, 0, runner.RunCalls)
	assert.Equal(t, NotReadyStatus, server.NodeStatus.Status)
}

func TestCanonicalKubernetesVersion(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"  ", ""},
		{"v1.31.9", "v1.31.9"},
		{"1.31.9", "v1.31.9"},
		{" v1.28.0 ", "v1.28.0"},
	}
	for i, tc := range tests {
		t.Run(fmt.Sprintf("%d_%q", i, tc.in), func(t *testing.T) {
			assert.Equal(t, tc.want, canonicalKubernetesVersion(tc.in))
		})
	}
}

func TestExtraArgsContainKubernetesVersion(t *testing.T) {
	assert.False(t, extraArgsContainKubernetesVersion(nil))
	assert.False(t, extraArgsContainKubernetesVersion([]string{"--foo=bar"}))
	assert.True(t, extraArgsContainKubernetesVersion([]string{"  --kubernetes-version=v1.2.3  "}))
}

func TestProcessKubeadmInit(t *testing.T) {
	tests := []struct {
		name             string
		initConfig       string
		writeErr         error
		cmdOutput        string
		cmdErr           error
		expectStatus     string
		expectJoinParsed bool
	}{
		{
			name:             "successful init with parsed join strings",
			cmdOutput:        initOutput,
			cmdErr:           nil,
			expectStatus:     ReadyStatus,
			expectJoinParsed: true,
		},
		{
			name:         "init already initialized - error detected in output",
			cmdOutput:    "error execution phase preflight: [preflight] Some files are available: /etc/kubernetes/admin.conf is in use",
			cmdErr:       errors.New("already initialized"),
			expectStatus: ErrorStatus,
		},
		{
			name:         "failure to write config file",
			initConfig:   "invalid",
			writeErr:     errors.New("write failed"),
			expectStatus: ErrorStatus,
		},
		{
			name:         "output parse failure",
			cmdOutput:    "random output without join string",
			cmdErr:       nil,
			expectStatus: ErrorStatus,
		},
		{
			name:         "generic kubeadm failure",
			cmdOutput:    "some error occurred",
			cmdErr:       errors.New("failure"),
			expectStatus: ErrorStatus,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mockWriter := &MockFileWriter{Err: tc.writeErr}
			mockPersister := &MockPersister{}
			mockRunner := &MockRunner{Output: []byte(tc.cmdOutput), Err: tc.cmdErr}

			server := &NodeAgentServer{
				Runner:     mockRunner,
				FileWriter: mockWriter,
				Persister:  mockPersister,
				NodeStatus: &NodeStatus{
					Status: PendingStatus,
					Phase:  InitPhase,
				},
			}

			server.processKubeadmInit([]string{}, &pb.KubeadmInitRequest{
				InitConfig:   tc.initConfig,
				NoCniInstall: true,
			})

			assert.Equal(t, tc.expectStatus, server.NodeStatus.Status)

			if tc.expectJoinParsed {
				assert.NotEmpty(t, server.NodeStatus.JoinInfo.ControlPlaneJoinString)
				assert.NotEmpty(t, server.NodeStatus.JoinInfo.WorkerJoinString)
			}
		})
	}
}

func TestInstallCNIPluginRequestFromKubeadmInit(t *testing.T) {
	t.Run("ovn defaults to the default version", func(t *testing.T) {
		out := installCNIPluginRequestFromKubeadmInit(&pb.KubeadmInitRequest{
			CniPluginName:  "ovn",
			PodNetworkCidr: "10.0.0.0/16",
			ServiceCidr:    "10.96.0.0/12",
		})
		assert.Equal(t, "ovn", out.GetPluginName())
		assert.Equal(t, defaultOvnCniChartStream, out.GetPluginVersion())
		assert.Equal(t, "10.0.0.0/16", out.GetPodNetworkCidr())
		assert.Equal(t, "10.96.0.0/12", out.GetServiceCidr())
	})
	t.Run("ovn uses ovn_version", func(t *testing.T) {
		out := installCNIPluginRequestFromKubeadmInit(&pb.KubeadmInitRequest{
			CniPluginName: "ovn",
			OvnVersion:    "1.2.3",
		})
		assert.Equal(t, "ovn", out.GetPluginName())
		assert.Equal(t, "1.2.3", out.GetPluginVersion())
	})
	t.Run("an empty plugin is not defaulted to ovn", func(t *testing.T) {
		out := installCNIPluginRequestFromKubeadmInit(&pb.KubeadmInitRequest{
			OvnVersion: "1.2.3",
		})
		assert.Empty(t, out.GetPluginName())
		assert.Empty(t, out.GetPluginVersion())
	})
	t.Run("tigera uses tigera_version", func(t *testing.T) {
		out := installCNIPluginRequestFromKubeadmInit(&pb.KubeadmInitRequest{
			CniPluginName: "tigera",
			TigeraVersion: "3.29.0",
		})
		assert.Equal(t, "3.29.0", out.GetPluginVersion())
	})
}

func TestProcessKubeadmInit_FilesWrittenBeforeKubeadm(t *testing.T) {
	server := newKubeadmFileTestServer(t)
	server.NodeStatus = &NodeStatus{
		Status: PendingStatus,
		Phase:  InitPhase,
		Role:   ControlPlaneRole,
	}

	expectedPath := filepath.Join(server.RootPath, "etc", "kubernetes", "prereq.yaml")
	expectedContent := "apiVersion: v1\nkind: ConfigMap\n"
	secondExpectedPath := filepath.Join(server.RootPath, "etc", "kubernetes", "oidc", "auth-config.yaml")
	secondExpectedContent := "issuer: https://issuer.example.com\n"
	server.Runner = &MockRunner{
		Runners: []runner{
			runForCommand("kubeadm", []string{"init", "--upload-certs"}, func(string, []string, *nvkeutils.CommandOptions) ([]byte, error) {
				data, err := os.ReadFile(expectedPath)
				require.NoError(t, err)
				require.Equal(t, expectedContent, string(data))

				data, err = os.ReadFile(secondExpectedPath)
				require.NoError(t, err)
				require.Equal(t, secondExpectedContent, string(data))

				return []byte(initOutput), nil
			}),
		},
	}

	server.processKubeadmInit([]string{"init", "--upload-certs"}, &pb.KubeadmInitRequest{
		NoCniInstall: true,
		Files: []*pb.File{
			{
				Path:    "/etc/kubernetes/prereq.yaml",
				Content: []byte(expectedContent),
				Mode:    0o644,
				Owner:   "root:root",
			},
			{
				Path:    "/etc/kubernetes/oidc/auth-config.yaml",
				Content: []byte(secondExpectedContent),
				Mode:    0o644,
				Owner:   "root:root",
			},
		},
	})

	assert.Equal(t, ReadyStatus, server.NodeStatus.Status)
	assert.Equal(t, "init succeeded", server.NodeStatus.KubeadmStatus)
}

func TestProcessKubeadmJoin_FilesWrittenBeforeKubeadm(t *testing.T) {
	server := newKubeadmFileTestServer(t)
	server.NodeStatus = &NodeStatus{
		Status: PendingStatus,
		Phase:  JoinPhase,
		Role:   WorkerRole,
	}

	expectedPath := filepath.Join(server.RootPath, "etc", "kubernetes", "join-prereq.yaml")
	expectedContent := "discovery: enabled\n"
	server.Runner = &MockRunner{
		Runners: []runner{
			runForCommand("kubeadm", []string{"join", "10.0.0.1:6443"}, func(string, []string, *nvkeutils.CommandOptions) ([]byte, error) {
				data, err := os.ReadFile(expectedPath)
				require.NoError(t, err)
				require.Equal(t, expectedContent, string(data))

				return []byte("joined"), nil
			}),
		},
	}

	server.processKubeadmJoin(context.Background(), []string{"join", "10.0.0.1:6443"}, &pb.KubeadmJoinRequest{
		Files: []*pb.File{{
			Path:    "/etc/kubernetes/join-prereq.yaml",
			Content: []byte(expectedContent),
			Mode:    0o644,
			Owner:   "root:root",
		}},
	})

	assert.Equal(t, ReadyStatus, server.NodeStatus.Status)
	assert.Equal(t, "join succeeded", server.NodeStatus.KubeadmStatus)
}

func TestProcessKubeadmJoin_ResetsBeforeRetry(t *testing.T) {
	tests := []struct {
		name          string
		kubeadmStatus string
		wantCommands  []string
	}{
		{name: "retry after a failed join resets first", kubeadmStatus: joinFailedStatus, wantCommands: []string{"reset", "join"}},
		{name: "first join does not reset", kubeadmStatus: "", wantCommands: []string{"join"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := newKubeadmFileTestServer(t)
			server.NodeStatus = &NodeStatus{
				Status:        PendingStatus,
				Phase:         JoinPhase,
				Role:          WorkerRole,
				KubeadmStatus: tc.kubeadmStatus,
			}

			var commands []string
			record := func(_ string, args []string, _ *nvkeutils.CommandOptions) ([]byte, error) {
				commands = append(commands, args[0])
				return []byte("ok"), nil
			}
			server.Runner = &MockRunner{
				Runners: []runner{
					runForCommand("kubeadm", []string{"reset", "-f"}, record),
					runForCommand("kubeadm", []string{"join", "10.0.0.1:6443"}, record),
				},
			}

			server.processKubeadmJoin(context.Background(), []string{"join", "10.0.0.1:6443"}, &pb.KubeadmJoinRequest{})

			assert.Equal(t, tc.wantCommands, commands)
			assert.Equal(t, ReadyStatus, server.NodeStatus.Status)
			assert.Equal(t, "join succeeded", server.NodeStatus.KubeadmStatus)
		})
	}
}

// joinCommandLog records, in order, the kubeadm commands a blockingJoinRunner ran.
type joinCommandLog struct {
	mu       sync.Mutex
	commands []string
}

func (l *joinCommandLog) add(command string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.commands = append(l.commands, command)
}

func (l *joinCommandLog) list() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.commands)
}

// blockingJoinRunner runs a kubeadm join that signals started and then blocks
// until its context is canceled, as a killed kubeadm would, and a kubeadm reset
// that succeeds at once.
func blockingJoinRunner(started chan<- struct{}, commands *joinCommandLog) *MockRunner {
	return &MockRunner{Runners: []runner{
		func(name string, args []string, opts *nvkeutils.CommandOptions) (bool, []byte, error) {
			switch {
			case name == "kubeadm" && slices.Contains(args, "join"):
				if opts == nil || opts.Context == nil {
					return true, nil, errors.New("kubeadm join ran without a context")
				}
				commands.add("join started")
				started <- struct{}{}
				<-opts.Context.Done()
				commands.add("join exited")
				return true, nil, errors.New("signal: killed")
			case name == "kubeadm" && slices.Contains(args, "reset"):
				commands.add("reset")
				return true, []byte("ok"), nil
			}
			return false, nil, nil
		},
	}}
}

// startBlockingJoin starts a join on server through ExecuteKubeadmJoin and
// returns once kubeadm join is running.
func startBlockingJoin(t *testing.T, server *NodeAgentServer, started <-chan struct{}) {
	t.Helper()
	resp, err := server.ExecuteKubeadmJoin(context.Background(), &pb.KubeadmJoinRequest{
		KubeadmJoinString: "kubeadm join 1.2.3.4:6443 --token abcdef",
	})
	require.NoError(t, err)
	require.Equal(t, PendingStatus, resp.Status)
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("kubeadm join did not start")
	}
}

func TestCancelKubeadmJoin(t *testing.T) {
	tests := []struct {
		name         string
		startJoin    bool
		wantCanceled bool
		wantCommands []string
	}{
		{
			name:         "a running join is stopped, and the call returns after kubeadm exits",
			startJoin:    true,
			wantCanceled: true,
			wantCommands: []string{"join started", "join exited"},
		},
		{
			name:         "no join running",
			startJoin:    false,
			wantCanceled: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			started := make(chan struct{}, 1)
			commands := &joinCommandLog{}
			server := newKubeadmFileTestServer(t)
			server.NodeStatus = &NodeStatus{}
			server.Runner = blockingJoinRunner(started, commands)
			if tc.startJoin {
				startBlockingJoin(t, server, started)
			}

			resp, err := server.CancelKubeadmJoin(context.Background(), &pb.CancelKubeadmJoinRequest{})

			require.NoError(t, err)
			assert.Equal(t, tc.wantCanceled, resp.GetCanceled())
			assert.Equal(t, tc.wantCommands, commands.list(), "the cancel never resets the node")
			if tc.startJoin {
				assert.Equal(t, ErrorStatus, server.NodeStatus.Status)
				assert.Equal(t, joinFailedStatus, server.NodeStatus.KubeadmStatus)
				assert.Equal(t, "kubeadm join canceled", server.NodeStatus.CurrentMessage)
			}
		})
	}
}

// A reset first stops a running join, so the join can't go on beside the
// reset or overwrite the reset's status when it ends.
func TestExecuteKubeadmResetStopsARunningJoin(t *testing.T) {
	started := make(chan struct{}, 1)
	commands := &joinCommandLog{}
	server := newKubeadmFileTestServer(t)
	server.NodeStatus = &NodeStatus{}
	server.Runner = blockingJoinRunner(started, commands)
	startBlockingJoin(t, server, started)

	_, err := server.ExecuteKubeadmReset(context.Background(), &pb.KubeadmResetRequest{})

	require.NoError(t, err)
	assert.Equal(t, []string{"join started", "join exited", "reset"}, commands.list())
	assert.Equal(t, ResetPhase, server.NodeStatus.Phase)
	assert.Equal(t, "reset", server.NodeStatus.Status)
}

// A running join refuses a second one even when the status no longer says the
// node is joining, so two joins never run at once.
func TestExecuteKubeadmJoinRefusesWhileAJoinRuns(t *testing.T) {
	started := make(chan struct{}, 1)
	commands := &joinCommandLog{}
	server := newKubeadmFileTestServer(t)
	server.NodeStatus = &NodeStatus{}
	server.Runner = blockingJoinRunner(started, commands)
	startBlockingJoin(t, server, started)
	t.Cleanup(func() {
		_, err := server.CancelKubeadmJoin(context.Background(), &pb.CancelKubeadmJoinRequest{})
		assert.NoError(t, err)
	})
	server.mu.Lock()
	server.NodeStatus.Phase, server.NodeStatus.Status = ResetPhase, "reset"
	server.mu.Unlock()

	resp, err := server.ExecuteKubeadmJoin(context.Background(), &pb.KubeadmJoinRequest{
		KubeadmJoinString: "kubeadm join 1.2.3.4:6443 --token abcdef",
	})

	require.NoError(t, err)
	assert.Equal(t, ErrorStatus, resp.Status)
	assert.Equal(t, "node is already joined or pending join", resp.ErrorMessage)
	assert.Equal(t, []string{"join started"}, commands.list())
}

// TestKubeadmJoinCancelResetAndStatusRunConcurrently runs joins, cancels,
// resets and status reads against one server at once. Its checks are the race
// detector's and the deadline: the join lock and the status lock must keep
// them apart without deadlocking.
func TestKubeadmJoinCancelResetAndStatusRunConcurrently(t *testing.T) {
	server := newKubeadmFileTestServer(t)
	server.NodeStatus = &NodeStatus{}
	server.Runner = &MockRunner{Runners: []runner{
		func(name string, args []string, opts *nvkeutils.CommandOptions) (bool, []byte, error) {
			switch {
			case name == "kubeadm" && slices.Contains(args, "join"):
				select {
				case <-opts.Context.Done():
				case <-time.After(100 * time.Microsecond):
				}
				// A failed join lets the next request start another.
				return true, nil, errors.New("join failed")
			case name == "kubeadm" && slices.Contains(args, "reset"):
				return true, []byte("ok"), nil
			}
			return false, nil, nil
		},
	}}
	ctx := context.Background()
	joinRequest := &pb.KubeadmJoinRequest{KubeadmJoinString: "kubeadm join 1.2.3.4:6443 --token abcdef"}

	var wg sync.WaitGroup
	repeat := func(call func()) {
		wg.Go(func() {
			for range 100 {
				call()
			}
		})
	}
	for range 3 {
		repeat(func() { _, _ = server.ExecuteKubeadmJoin(ctx, joinRequest) })
	}
	repeat(func() { _, _ = server.CancelKubeadmJoin(ctx, &pb.CancelKubeadmJoinRequest{}) })
	repeat(func() { _, _ = server.ExecuteKubeadmReset(ctx, &pb.KubeadmResetRequest{}) })
	repeat(func() { _, _ = server.GetKubeadmStatus(ctx, &pb.KubeadmStatusRequest{}) })

	finished := make(chan struct{})
	go func() {
		wg.Wait()
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(30 * time.Second):
		t.Fatal("concurrent join, cancel, reset and status calls did not finish")
	}
	_, err := server.CancelKubeadmJoin(ctx, &pb.CancelKubeadmJoinRequest{})
	require.NoError(t, err)
}

// A join or reset whose caller gave up while it waited for joinMu does nothing.
func TestExpiredJoinAndResetRequestsDoNothing(t *testing.T) {
	tests := []struct {
		name string
		call func(*NodeAgentServer, context.Context) error
	}{
		{
			name: "join",
			call: func(s *NodeAgentServer, ctx context.Context) error {
				_, err := s.ExecuteKubeadmJoin(ctx, &pb.KubeadmJoinRequest{KubeadmJoinString: "kubeadm join 1.2.3.4:6443 --token abcdef"})
				return err
			},
		},
		{
			name: "reset",
			call: func(s *NodeAgentServer, ctx context.Context) error {
				_, err := s.ExecuteKubeadmReset(ctx, &pb.KubeadmResetRequest{})
				return err
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			commands := &joinCommandLog{}
			server := newKubeadmFileTestServer(t)
			server.NodeStatus = &NodeStatus{Phase: JoinPhase, Status: ErrorStatus, KubeadmStatus: joinFailedStatus}
			server.Runner = blockingJoinRunner(make(chan struct{}, 1), commands)
			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			err := tt.call(server, ctx)

			assert.Equal(t, codes.Canceled, status.Code(err))
			assert.Empty(t, commands.list(), "no kubeadm command runs")
			assert.Equal(t, NodeStatus{Phase: JoinPhase, Status: ErrorStatus, KubeadmStatus: joinFailedStatus}, *server.NodeStatus)
		})
	}
}

// A join canceled during the reset before its retry stops there: it writes no
// files and never runs kubeadm join.
func TestCanceledJoinRetryStopsAfterItsReset(t *testing.T) {
	commands := &joinCommandLog{}
	resetStarted := make(chan struct{}, 1)
	server := newKubeadmFileTestServer(t)
	server.NodeStatus = &NodeStatus{Phase: JoinPhase, Status: ErrorStatus, KubeadmStatus: joinFailedStatus}
	server.Runner = &MockRunner{Runners: []runner{
		func(name string, args []string, opts *nvkeutils.CommandOptions) (bool, []byte, error) {
			switch {
			case name == "kubeadm" && slices.Contains(args, "reset"):
				commands.add("reset started")
				resetStarted <- struct{}{}
				<-opts.Context.Done()
				return true, nil, errors.New("signal: killed")
			case name == "kubeadm" && slices.Contains(args, "join"):
				commands.add("join")
				return true, nil, nil
			}
			return false, nil, nil
		},
	}}
	prerequisite := filepath.Join(server.RootPath, "etc", "kubernetes", "join-prereq.yaml")

	_, err := server.ExecuteKubeadmJoin(context.Background(), &pb.KubeadmJoinRequest{
		KubeadmJoinString: "kubeadm join 1.2.3.4:6443 --token abcdef",
		Files:             []*pb.File{{Path: "/etc/kubernetes/join-prereq.yaml", Content: []byte("x"), Mode: 0o644, Owner: "root:root"}},
	})
	require.NoError(t, err)
	select {
	case <-resetStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("the reset before the retry did not start")
	}
	resp, err := server.CancelKubeadmJoin(context.Background(), &pb.CancelKubeadmJoinRequest{})

	require.NoError(t, err)
	assert.True(t, resp.GetCanceled())
	assert.Equal(t, []string{"reset started"}, commands.list(), "kubeadm join never runs")
	assert.NoFileExists(t, prerequisite)
	assert.Equal(t, ErrorStatus, server.NodeStatus.Status)
	assert.Equal(t, joinFailedStatus, server.NodeStatus.KubeadmStatus)
	assert.Equal(t, "kubeadm join canceled", server.NodeStatus.CurrentMessage)
}

// cleanupCNIFiles stays under the server's root, so tests never touch the host.
func TestCleanupCNIFilesStaysUnderRoot(t *testing.T) {
	tests := []struct {
		name        string
		withOVS     bool
		wantRemoved bool
	}{
		{name: "removes OVN databases and CNI configuration under the root", withOVS: true, wantRemoved: true},
		{name: "does nothing without Open vSwitch under the root", withOVS: false, wantRemoved: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			cniConfig := filepath.Join(root, "etc", "cni", "net.d", "10-ovn.conflist")
			require.NoError(t, os.MkdirAll(filepath.Dir(cniConfig), 0o755))
			require.NoError(t, os.WriteFile(cniConfig, []byte("{}"), 0o600))
			ovnDB := filepath.Join(root, "var", "lib", "openvswitch", "ovnnb_db.db")
			if tt.withOVS {
				require.NoError(t, os.MkdirAll(filepath.Dir(ovnDB), 0o755))
				require.NoError(t, os.WriteFile(ovnDB, []byte("db"), 0o600))
			}

			require.NoError(t, cleanupCNIFiles(root))

			if tt.wantRemoved {
				assert.NoFileExists(t, cniConfig)
				assert.NoFileExists(t, ovnDB)
			} else {
				assert.FileExists(t, cniConfig)
			}
		})
	}
}

func TestMarkInterruptedJoin(t *testing.T) {
	tests := []struct {
		name   string
		status NodeStatus
		want   NodeStatus
	}{
		{
			name:   "a pending join is reported as failed",
			status: NodeStatus{Phase: JoinPhase, Status: PendingStatus, CurrentMessage: "Joining node"},
			want: NodeStatus{
				Phase:          JoinPhase,
				Status:         ErrorStatus,
				KubeadmStatus:  joinFailedStatus,
				CurrentMessage: "kubeadm join was interrupted by an agent restart",
			},
		},
		{
			name:   "a finished join is left alone",
			status: NodeStatus{Phase: JoinPhase, Status: ReadyStatus, KubeadmStatus: "join succeeded"},
			want:   NodeStatus{Phase: JoinPhase, Status: ReadyStatus, KubeadmStatus: "join succeeded"},
		},
		{
			name:   "a pending init is left alone",
			status: NodeStatus{Phase: InitPhase, Status: PendingStatus},
			want:   NodeStatus{Phase: InitPhase, Status: PendingStatus},
		},
		{
			name:   "a reset node is left alone",
			status: NodeStatus{Phase: ResetPhase, Status: "reset"},
			want:   NodeStatus{Phase: ResetPhase, Status: "reset"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			status := tc.status
			markInterruptedJoin(&status)
			assert.Equal(t, tc.want, status)
		})
	}
}

func TestProcessKubeadmInit_FilesWriteFailurePreventsKubeadm(t *testing.T) {
	server := newKubeadmFileTestServer(t)
	server.NodeStatus = &NodeStatus{
		Status: PendingStatus,
		Phase:  InitPhase,
		Role:   ControlPlaneRole,
	}

	runner := &MockRunner{
		Runners: []runner{
			runForCommand("kubeadm", []string{"init", "--upload-certs"}, func(string, []string, *nvkeutils.CommandOptions) ([]byte, error) {
				t.Fatalf("kubeadm should not run when prerequisite files fail")
				return nil, nil
			}),
		},
	}
	server.Runner = runner

	server.processKubeadmInit([]string{"init", "--upload-certs"}, &pb.KubeadmInitRequest{
		NoCniInstall: true,
		Files: []*pb.File{{
			Path: "etc/kubernetes/prereq.yaml", // invalid path, not absolute, it should fail validation
		}},
	})

	assert.Equal(t, ErrorStatus, server.NodeStatus.Status)
	assert.Contains(t, server.NodeStatus.ErrorMessage, "failed to write kubeadm prerequisite files")
	assert.Equal(t, 0, runner.RunCalls)

	entries, err := os.ReadDir(server.RootPath)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestProcessKubeadmJoin_FileWriteFailsBeforeKubeadm(t *testing.T) {
	server := newKubeadmFileTestServer(t)
	server.NodeStatus = &NodeStatus{
		Status: PendingStatus,
		Phase:  JoinPhase,
		Role:   WorkerRole,
	}

	runner := &MockRunner{
		Runners: []runner{
			func(name string, args []string, opts *nvkeutils.CommandOptions) (bool, []byte, error) {
				t.Fatalf("kubeadm should not run when prerequisite files fail")
				return true, nil, nil
			},
		},
	}
	server.Runner = runner

	server.processKubeadmJoin(context.Background(), []string{"join", "10.0.0.1:6443"}, &pb.KubeadmJoinRequest{
		Files: []*pb.File{{
			Path: "etc/kubernetes/prereq.yaml", // invalid path, not absolute, it should fail validation
		}},
	})

	assert.Equal(t, ErrorStatus, server.NodeStatus.Status)
	assert.Contains(t, server.NodeStatus.ErrorMessage, "Failed to write kubeadm prerequisite files")
	assert.Equal(t, 0, runner.RunCalls)
}

func TestGetBundleStatus(t *testing.T) {
	server := &NodeAgentServer{
		NodeStatus: &NodeStatus{
			Bundles: []Bundle{
				{
					RequestID:   "req-123",
					Name:        "bundle-a",
					Version:     semver.MustParse("1.0.0"),
					Status:      "success",
					Error:       "",
					Output:      "installation complete",
					ExitCode:    0,
					InstallTime: "2024-01-01T10:00:00Z",
					Source:      "https://example.com/bundle-a",
				},
				{
					RequestID:   "req-456",
					Name:        "bundle-b",
					Version:     semver.MustParse("2.0.0"),
					Status:      "error",
					Error:       "installation failed",
					Output:      "error output",
					ExitCode:    1,
					InstallTime: "2024-01-01T11:00:00Z",
					Source:      "https://example.com/bundle-b",
				},
			},
		},
	}

	resp, err := server.GetBundleStatus(context.Background(), &pb.GetBundleStatusRequest{
		RequestId: "req-123",
	})

	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.Equal(t, 1, len(resp.Statuses))

	status := resp.Statuses[0]
	assert.Equal(t, "req-123", status.RequestId)
	assert.Equal(t, "bundle-a", status.Name)
	assert.Equal(t, "1.0.0", status.Version)
	assert.Equal(t, "success", status.Status)
	assert.Equal(t, "", status.Error)
	assert.Equal(t, "installation complete", status.Output)
	assert.Equal(t, "0", status.ExitCode)
}

func TestExecuteKubeadmPreflight(t *testing.T) {
	sampleConfig := "apiVersion: kubeadm.k8s.io/v1beta4\nkind: InitConfiguration\n"

	tests := []struct {
		name           string
		req            *pb.KubeadmPreflightRequest
		mockRunner     *MockRunner
		mockWriter     *MockFileWriter
		expectedStatus string
		expectedErr    string
		expectResults  int
	}{
		{
			name: "missing config",
			req: &pb.KubeadmPreflightRequest{
				Config: "",
				Role:   pb.KubeadmPreflightRole_KUBEADM_PREFLIGHT_ROLE_INIT,
			},
			mockRunner:     &MockRunner{},
			mockWriter:     &MockFileWriter{},
			expectedStatus: ErrorStatus,
			expectedErr:    "config is required",
		},
		{
			name: "config file write failure",
			req: &pb.KubeadmPreflightRequest{
				Config: sampleConfig,
				Role:   pb.KubeadmPreflightRole_KUBEADM_PREFLIGHT_ROLE_INIT,
			},
			mockRunner:     &MockRunner{},
			mockWriter:     &MockFileWriter{Err: errors.New("disk full")},
			expectedStatus: ErrorStatus,
			expectedErr:    "failed to write preflight config file",
		},
		{
			name: "successful init preflight",
			req: &pb.KubeadmPreflightRequest{
				Config: sampleConfig,
				Role:   pb.KubeadmPreflightRole_KUBEADM_PREFLIGHT_ROLE_INIT,
			},
			mockRunner:     &MockRunner{Output: []byte("[preflight] Running pre-flight checks\n[preflight] Pulling images...\n"), Err: nil},
			mockWriter:     &MockFileWriter{},
			expectedStatus: ReadyStatus,
		},
		{
			name: "successful join preflight",
			req: &pb.KubeadmPreflightRequest{
				Config: sampleConfig,
				Role:   pb.KubeadmPreflightRole_KUBEADM_PREFLIGHT_ROLE_JOIN,
			},
			mockRunner:     &MockRunner{Output: []byte("[preflight] Running pre-flight checks\n"), Err: nil},
			mockWriter:     &MockFileWriter{},
			expectedStatus: ReadyStatus,
		},
		{
			name: "preflight with warnings",
			req: &pb.KubeadmPreflightRequest{
				Config: sampleConfig,
				Role:   pb.KubeadmPreflightRole_KUBEADM_PREFLIGHT_ROLE_INIT,
			},
			mockRunner: &MockRunner{
				Output: []byte("[preflight] Running pre-flight checks\n[WARNING Firewalld]: firewalld is active\n"),
				Err:    nil,
			},
			mockWriter:     &MockFileWriter{},
			expectedStatus: ReadyStatus,
			expectResults:  1,
		},
		{
			name: "preflight with errors",
			req: &pb.KubeadmPreflightRequest{
				Config: sampleConfig,
				Role:   pb.KubeadmPreflightRole_KUBEADM_PREFLIGHT_ROLE_INIT,
			},
			mockRunner: &MockRunner{
				Output: []byte("[preflight] Running pre-flight checks\n[ERROR FileAvailable--etc-kubernetes-manifests-kube-apiserver.yaml]: /etc/kubernetes/manifests/kube-apiserver.yaml already exists\n[ERROR Port-6443]: Port 6443 is in use\n"),
				Err:    errors.New("exit status 1"),
			},
			mockWriter:     &MockFileWriter{},
			expectedStatus: ErrorStatus,
			expectedErr:    "kubeadm init phase preflight failed",
			expectResults:  2,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := &NodeAgentServer{
				Runner:     tc.mockRunner,
				FileWriter: tc.mockWriter,
				Persister:  &MockPersister{},
				NodeStatus: &NodeStatus{},
			}

			resp, err := server.ExecuteKubeadmPreflight(context.Background(), tc.req)
			assert.NoError(t, err)
			assert.Equal(t, tc.expectedStatus, resp.Status)

			if tc.expectedErr != "" {
				assert.Contains(t, resp.ErrorMessage, tc.expectedErr)
			}

			if tc.expectResults > 0 {
				assert.Len(t, resp.Results, tc.expectResults)
			}
		})
	}
}

func TestParsePreflightOutput(t *testing.T) {
	t.Run("bracketed warnings and errors", func(t *testing.T) {
		// Matches actual kubeadm v1.34 output format: tab-prefixed [WARNING]/[ERROR]
		// lines, with errors inside the "Some fatal errors occurred" block.
		output := "[preflight] Running pre-flight checks\n" +
			"\t[WARNING Firewalld]: firewalld is active, please ensure ports are open\n" +
			"\t[WARNING Service-Docker]: docker service is not enabled\n" +
			"[preflight] Some fatal errors occurred:\n" +
			"\t[ERROR FileAvailable--etc-kubernetes-manifests-kube-apiserver.yaml]: /etc/kubernetes/manifests/kube-apiserver.yaml already exists\n" +
			"\t[ERROR Port-6443]: Port 6443 is in use\n" +
			"[preflight] If you know what you are doing, you can make a check non-fatal with `--ignore-preflight-errors=...`\n"

		results := parsePreflightOutput(output)
		assert.Len(t, results, 4)

		assert.Equal(t, "Firewalld", results[0].Name)
		assert.Equal(t, "warning", results[0].Severity)
		assert.Contains(t, results[0].Message, "firewalld is active")

		assert.Equal(t, "Service-Docker", results[1].Name)
		assert.Equal(t, "warning", results[1].Severity)

		assert.Equal(t, "FileAvailable--etc-kubernetes-manifests-kube-apiserver.yaml", results[2].Name)
		assert.Equal(t, "error", results[2].Severity)

		assert.Equal(t, "Port-6443", results[3].Name)
		assert.Equal(t, "error", results[3].Severity)
		assert.Contains(t, results[3].Message, "Port 6443 is in use")
	})

	t.Run("klog CRI connection warning", func(t *testing.T) {
		// When the CRI socket can't connect, kubeadm emits a klog.Warningf
		// with the format: [preflight] WARNING: Couldn't create the interface ...
		// This happens before checks run, so the check is never registered.
		output := "[preflight] Running pre-flight checks\n" +
			"[preflight] WARNING: Couldn't create the interface used for talking to the container runtime: " +
			"validate service connection: validate CRI v1 runtime API for endpoint " +
			"\"unix:///var/run/containerd/containerd.sock\": rpc error: code = Unimplemented\n" +
			"[preflight] Some fatal errors occurred:\n" +
			"\t[ERROR CRI]: container runtime is not running\n" +
			"[preflight] If you know what you are doing, you can make a check non-fatal with `--ignore-preflight-errors=...`\n"

		results := parsePreflightOutput(output)
		assert.Len(t, results, 2)

		assert.Equal(t, "Preflight", results[0].Name)
		assert.Equal(t, "warning", results[0].Severity)
		assert.Contains(t, results[0].Message, "Couldn't create the interface")

		assert.Equal(t, "CRI", results[1].Name)
		assert.Equal(t, "error", results[1].Severity)
	})

	t.Run("multiple errors in fatal block", func(t *testing.T) {
		output := "[preflight] Running pre-flight checks\n" +
			"\t[WARNING Swap]: swap is enabled\n" +
			"[preflight] Some fatal errors occurred:\n" +
			"\t[ERROR Port-6443]: Port 6443 is in use\n" +
			"\t[ERROR Port-10259]: Port 10259 is in use\n" +
			"\t[ERROR FileAvailable--etc-kubernetes-manifests-kube-apiserver.yaml]: /etc/kubernetes/manifests/kube-apiserver.yaml already exists\n" +
			"[preflight] If you know what you are doing, you can make a check non-fatal with `--ignore-preflight-errors=...`\n"

		results := parsePreflightOutput(output)
		assert.Len(t, results, 4)
		assert.Equal(t, "warning", results[0].Severity)
		assert.Equal(t, "Swap", results[0].Name)
		assert.Equal(t, "Port-6443", results[1].Name)
		assert.Equal(t, "Port-10259", results[2].Name)
		assert.Equal(t, "FileAvailable--etc-kubernetes-manifests-kube-apiserver.yaml", results[3].Name)
	})

	t.Run("clean output produces no results", func(t *testing.T) {
		output := "[preflight] Running pre-flight checks\n" +
			"[preflight] Pulling images required for setting up a Kubernetes cluster\n" +
			"[preflight] This might take a minute or two, depending on the speed of your internet connection\n"

		results := parsePreflightOutput(output)
		assert.Len(t, results, 0)
	})

	t.Run("suggestion in warning", func(t *testing.T) {
		// InPathCheck appends "\nSuggestion: ..." to the warning message.
		// Since it's part of the %v format arg, the newline is inside the message.
		output := "\t[WARNING FileExisting-foobar]: foobar not found in system path\n" +
			"Suggestion: install foobar\n"

		results := parsePreflightOutput(output)
		assert.Len(t, results, 1)
		assert.Equal(t, "FileExisting-foobar", results[0].Name)
		assert.Equal(t, "warning", results[0].Severity)
		assert.Equal(t, "foobar not found in system path", results[0].Message)
	})
}

// mockStreamServer collects chunks sent via StreamExecuteScript so we can
// inspect them in tests.
type mockStreamServer struct {
	chunks  []*pb.ScriptOutputChunk
	ctxFunc func() context.Context
}

func (m *mockStreamServer) Send(chunk *pb.ScriptOutputChunk) error {
	m.chunks = append(m.chunks, chunk)
	return nil
}

func (m *mockStreamServer) Context() context.Context     { return m.ctxFunc() }
func (m *mockStreamServer) SetHeader(metadata.MD) error  { return nil }
func (m *mockStreamServer) SendHeader(metadata.MD) error { return nil }
func (m *mockStreamServer) SetTrailer(metadata.MD)       {}
func (m *mockStreamServer) SendMsg(interface{}) error    { return nil }
func (m *mockStreamServer) RecvMsg(interface{}) error    { return nil }

func TestScriptResolution(t *testing.T) {
	tests := []struct {
		name string
		run  func(*testing.T)
	}{
		{
			name: "isolates concurrent inline script contents",
			run: func(t *testing.T) {
				tmpDir := t.TempDir()
				started := make(chan struct{}, 2)
				release := make(chan struct{})
				released := false
				defer func() {
					if !released {
						close(release)
					}
				}()

				runner := &concurrentScriptRunner{
					started: started,
					release: release,
				}
				server := &NodeAgentServer{
					Runner:     runner,
					Persister:  &MockPersister{},
					NodeStatus: &NodeStatus{},
				}

				type executionResult struct {
					want     string
					response *pb.ExecuteScriptResponse
					err      error
				}
				results := make(chan executionResult, 2)
				for _, nodeName := range []string{"node-a", "node-b"} {
					nodeName := nodeName
					go func() {
						response, err := server.ExecuteScript(context.Background(), &pb.ExecuteScriptRequest{
							ScriptName: "configure-node",
							ScriptPath: tmpDir,
							ScriptContents: fmt.Sprintf(
								"#!/bin/sh\nNODE_NAME=%s\nprintf '%%s\\n' \"$NODE_NAME\"\n",
								nodeName,
							),
						})
						results <- executionResult{want: nodeName, response: response, err: err}
					}()
				}

				for range 2 {
					select {
					case <-started:
					case <-time.After(5 * time.Second):
						t.Fatal("timed out waiting for concurrent scripts to start")
					}
				}
				close(release)
				released = true

				for range 2 {
					result := <-results
					require.NoError(t, result.err)
					require.NotNil(t, result.response)
					assert.Equal(t, result.want+"\n", result.response.GetOutput())
					assert.Equal(t, SuccessStatus, result.response.GetStatus())
				}

				paths := runner.Paths()
				require.Len(t, paths, 2)
				assert.NotEqual(t, paths[0], paths[1])
				for _, path := range paths {
					assert.NoFileExists(t, path)
				}

				require.Len(t, server.NodeStatus.Scripts, 2)
				for _, script := range server.NodeStatus.Scripts {
					assert.Equal(t, "configure-node", script.Name)
				}
			},
		},
		{
			name: "preserves named on-host script path",
			run: func(t *testing.T) {
				tmpDir := t.TempDir()
				scriptPath := filepath.Join(tmpDir, "existing-script")
				require.NoError(t, os.WriteFile(scriptPath, []byte("#!/bin/sh\n"), 0o755))

				resolvedPath, cleanup, err := resolveScript(&pb.ExecuteScriptRequest{
					ScriptName: filepath.Base(scriptPath),
					ScriptPath: tmpDir,
				}, "request-id")
				require.NoError(t, err)
				assert.Equal(t, scriptPath, resolvedPath)

				cleanup()
				assert.FileExists(t, scriptPath)
			},
		},
		{
			name: "records inline script resolution failure in history",
			run: func(t *testing.T) {
				scriptDir := filepath.Join(t.TempDir(), "not-a-directory")
				require.NoError(t, os.WriteFile(scriptDir, []byte("contents"), 0o600))

				runner := &MockRunner{}
				server := &NodeAgentServer{
					Runner:     runner,
					Persister:  &MockPersister{},
					NodeStatus: &NodeStatus{},
				}
				response, err := server.ExecuteScript(context.Background(), &pb.ExecuteScriptRequest{
					ScriptName:     "inline-script",
					ScriptPath:     scriptDir,
					ScriptContents: "#!/bin/sh\n",
				})
				require.NoError(t, err)
				require.NotNil(t, response)
				assert.Equal(t, ErrorStatus, response.GetStatus())
				assert.Contains(t, response.GetErrorMessage(), "failed to create script directory")
				assert.Zero(t, runner.RunCalls)

				require.Len(t, server.NodeStatus.Scripts, 1)
				assert.Equal(t, "inline-script", server.NodeStatus.Scripts[0].Name)
				assert.Equal(t, "Error", server.NodeStatus.Scripts[0].Status)
				assert.Equal(t, response.GetErrorMessage(), server.NodeStatus.Scripts[0].Error)
			},
		},
		{
			name: "streams inline contents and removes temporary script",
			run: func(t *testing.T) {
				tmpDir := t.TempDir()
				server := &NodeAgentServer{}
				stream := &mockStreamServer{ctxFunc: context.Background}
				err := server.StreamExecuteScript(&pb.ExecuteScriptRequest{
					ScriptName:     "stream-inline",
					ScriptPath:     tmpDir,
					ScriptContents: "#!/bin/sh\nprintf 'streamed\\n'\n",
				}, stream)
				require.NoError(t, err)

				var output string
				for _, chunk := range stream.chunks {
					output += chunk.GetOutput()
				}
				assert.Contains(t, output, "streamed")

				entries, err := os.ReadDir(tmpDir)
				require.NoError(t, err)
				assert.Empty(t, entries)
			},
		},
		{
			name: "returns internal status for streaming resolution failure",
			run: func(t *testing.T) {
				scriptDir := filepath.Join(t.TempDir(), "not-a-directory")
				require.NoError(t, os.WriteFile(scriptDir, []byte("contents"), 0o600))

				server := &NodeAgentServer{}
				stream := &mockStreamServer{ctxFunc: context.Background}
				err := server.StreamExecuteScript(&pb.ExecuteScriptRequest{
					ScriptName:     "inline-script",
					ScriptPath:     scriptDir,
					ScriptContents: "#!/bin/sh\n",
				}, stream)
				require.Error(t, err)
				assert.Equal(t, codes.Internal, status.Code(err))
				assert.Contains(t, err.Error(), "failed to resolve script")
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, test.run)
	}
}

// TestStreamExecuteScript_ExitCodeRace verifies that StreamExecuteScript
// returns the correct non-zero exit code. The bug: cmd.Wait() is called
// concurrently with pipe reads (violating Go's StdoutPipe contract), so
// Wait can close the pipes before the scanners finish. The resulting
// channel-close events race with doneChan in the select loop, and the
// exit code can be swallowed as 0.
//
// We run multiple iterations with varying output volumes because the race
// is timing-dependent.
func TestStreamExecuteScript_ExitCodeRace(t *testing.T) {
	tmpDir := t.TempDir()

	subtests := []struct {
		name   string
		script string
		iters  int
	}{
		{
			name:   "no output",
			script: "#!/bin/bash\nexit 7\n",
			iters:  30,
		},
		{
			name:   "small output",
			script: "#!/bin/bash\nfor i in $(seq 1 50); do echo \"line $i\"; done\nexit 7\n",
			iters:  30,
		},
		{
			name:   "large output with stderr",
			script: "#!/bin/bash\nfor i in $(seq 1 5000); do echo \"line $i\"; done\necho FINAL >&2\nexit 7\n",
			iters:  20,
		},
	}

	for _, st := range subtests {
		t.Run(st.name, func(t *testing.T) {
			for i := range st.iters {
				scriptPath := filepath.Join(tmpDir, fmt.Sprintf("race-%s-%d.sh", st.name, i))
				require.NoError(t, os.WriteFile(scriptPath, []byte(st.script), 0o755))

				server := &NodeAgentServer{
					Runner:                &MockRunner{},
					FileWriter:            &MockFileWriter{},
					Persister:             &MockPersister{},
					NodeStatus:            &NodeStatus{},
					ScriptExecutionLogger: slog.Default(),
				}

				stream := &mockStreamServer{ctxFunc: context.Background}
				err := server.StreamExecuteScript(
					&pb.ExecuteScriptRequest{
						ScriptName: filepath.Base(scriptPath),
						ScriptPath: tmpDir,
					},
					stream,
				)
				require.NoError(t, err, "iteration %d", i)

				// Find the final chunk
				var final *pb.ScriptOutputChunk
				for _, c := range stream.chunks {
					if c.IsComplete {
						final = c
						break
					}
				}
				require.NotNil(t, final, "iteration %d: no final chunk sent", i)
				assert.Equal(t, int32(7), final.ExitCode,
					"iteration %d: exit code was swallowed (got %d, want 7)", i, final.ExitCode)
			}
		})
	}
}

func TestWriteNodeAgentConfig_AtomicReplace(t *testing.T) {
	tmp := t.TempDir()
	srv := &NodeAgentServer{RootPath: tmp}

	body := []byte("labels:\n  role: worker\n")
	resp, err := srv.WriteNodeAgentConfig(context.Background(), &pb.WriteNodeAgentConfigRequest{
		ConfigYaml: body,
	})
	assert.NoError(t, err)
	assert.Equal(t, int32(200), resp.GetCode())

	path := filepath.Join(tmp, "etc", "agent", "config.yaml")
	got, err := os.ReadFile(path)
	assert.NoError(t, err)
	assert.Equal(t, body, got)

	next := []byte("kubeadm:\n  version: v1.29.0\n")
	_, err = srv.WriteNodeAgentConfig(context.Background(), &pb.WriteNodeAgentConfigRequest{ConfigYaml: next})
	assert.NoError(t, err)
	got, err = os.ReadFile(path)
	assert.NoError(t, err)
	assert.Equal(t, next, got)
}

func TestWriteNodeAgentConfig_Validation(t *testing.T) {
	srv := &NodeAgentServer{RootPath: t.TempDir()}
	_, err := srv.WriteNodeAgentConfig(context.Background(), &pb.WriteNodeAgentConfigRequest{})
	assert.Error(t, err)
	_, err = srv.WriteNodeAgentConfig(context.Background(), &pb.WriteNodeAgentConfigRequest{
		ConfigYaml: make([]byte, maxNodeAgentConfigBytes+1),
	})
	assert.Error(t, err)
}

func TestDisableKubeletSelfRegistration(t *testing.T) {
	sampleKubeletConfig := `apiVersion: kubelet.config.k8s.io/v1beta1
kind: KubeletConfiguration
registerNode: true
clusterDNS:
- 10.96.0.10
clusterDomain: cluster.local
`

	t.Run("sets registerNode to false", func(t *testing.T) {
		tmp := t.TempDir()
		configDir := filepath.Join(tmp, "var", "lib", "kubelet")
		require.NoError(t, os.MkdirAll(configDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte(sampleKubeletConfig), 0o644))

		writer := &MockFileWriter{}
		server := &NodeAgentServer{
			RootPath:   tmp,
			FileWriter: writer,
		}

		err := server.disableKubeletSelfRegistration()
		require.NoError(t, err)

		var written map[string]interface{}
		require.NoError(t, yaml.Unmarshal(writer.WrittenData, &written))
		assert.Equal(t, false, written["registerNode"])
		assert.Equal(t, "kubelet.config.k8s.io/v1beta1", written["apiVersion"])
		assert.Equal(t, "KubeletConfiguration", written["kind"])
	})

	t.Run("idempotent when already false", func(t *testing.T) {
		tmp := t.TempDir()
		configDir := filepath.Join(tmp, "var", "lib", "kubelet")
		require.NoError(t, os.MkdirAll(configDir, 0o755))

		alreadyDisabled := `apiVersion: kubelet.config.k8s.io/v1beta1
kind: KubeletConfiguration
registerNode: false
`
		require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte(alreadyDisabled), 0o644))

		writer := &MockFileWriter{}
		server := &NodeAgentServer{
			RootPath:   tmp,
			FileWriter: writer,
		}

		err := server.disableKubeletSelfRegistration()
		require.NoError(t, err)

		var written map[string]interface{}
		require.NoError(t, yaml.Unmarshal(writer.WrittenData, &written))
		assert.Equal(t, false, written["registerNode"])
	})

	t.Run("adds registerNode when not present", func(t *testing.T) {
		tmp := t.TempDir()
		configDir := filepath.Join(tmp, "var", "lib", "kubelet")
		require.NoError(t, os.MkdirAll(configDir, 0o755))

		noRegisterField := `apiVersion: kubelet.config.k8s.io/v1beta1
kind: KubeletConfiguration
clusterDNS:
- 10.96.0.10
`
		require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte(noRegisterField), 0o644))

		writer := &MockFileWriter{}
		server := &NodeAgentServer{
			RootPath:   tmp,
			FileWriter: writer,
		}

		err := server.disableKubeletSelfRegistration()
		require.NoError(t, err)

		var written map[string]interface{}
		require.NoError(t, yaml.Unmarshal(writer.WrittenData, &written))
		assert.Equal(t, false, written["registerNode"])
	})

	t.Run("returns error when config file missing", func(t *testing.T) {
		server := &NodeAgentServer{
			RootPath:   t.TempDir(),
			FileWriter: &MockFileWriter{},
		}

		err := server.disableKubeletSelfRegistration()
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "read kubelet config")
	})

	t.Run("returns error when write fails", func(t *testing.T) {
		tmp := t.TempDir()
		configDir := filepath.Join(tmp, "var", "lib", "kubelet")
		require.NoError(t, os.MkdirAll(configDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte(sampleKubeletConfig), 0o644))

		server := &NodeAgentServer{
			RootPath:   tmp,
			FileWriter: &MockFileWriter{Err: errors.New("disk full")},
		}

		err := server.disableKubeletSelfRegistration()
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "write kubelet config")
	})

	t.Run("returns error on invalid yaml", func(t *testing.T) {
		tmp := t.TempDir()
		configDir := filepath.Join(tmp, "var", "lib", "kubelet")
		require.NoError(t, os.MkdirAll(configDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte("{{invalid yaml"), 0o644))

		server := &NodeAgentServer{
			RootPath:   tmp,
			FileWriter: &MockFileWriter{},
		}

		err := server.disableKubeletSelfRegistration()
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "parse kubelet config")
	})
}

func TestProcessKubeadmJoin_DisablesRegistration(t *testing.T) {
	tmp := t.TempDir()
	configDir := filepath.Join(tmp, "var", "lib", "kubelet")
	require.NoError(t, os.MkdirAll(configDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(configDir, "config.yaml"),
		[]byte("apiVersion: kubelet.config.k8s.io/v1beta1\nkind: KubeletConfiguration\n"),
		0o644,
	))

	writer := &MockFileWriter{}
	server := &NodeAgentServer{
		Runner:     &MockRunner{Output: []byte("joined"), Err: nil},
		FileWriter: writer,
		Persister:  &MockPersister{},
		RootPath:   tmp,
		NodeStatus: &NodeStatus{
			Status: PendingStatus,
			Phase:  JoinPhase,
		},
	}

	server.processKubeadmJoin(
		context.Background(),
		[]string{"join", "1.2.3.4:6443", "--token", "abcdef"},
		&pb.KubeadmJoinRequest{KubeadmJoinString: "kubeadm join 1.2.3.4:6443 --token abcdef"},
	)

	assert.Equal(t, ReadyStatus, server.NodeStatus.Status)
	require.NotEmpty(t, writer.WrittenData, "expected kubelet config to be written")

	var written map[string]interface{}
	require.NoError(t, yaml.Unmarshal(writer.WrittenData, &written))
	assert.Equal(t, false, written["registerNode"])
}

func TestProcessKubeadmInit_DisablesRegistration(t *testing.T) {
	tmp := t.TempDir()
	configDir := filepath.Join(tmp, "var", "lib", "kubelet")
	require.NoError(t, os.MkdirAll(configDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(configDir, "config.yaml"),
		[]byte("apiVersion: kubelet.config.k8s.io/v1beta1\nkind: KubeletConfiguration\n"),
		0o644,
	))

	writer := &MockFileWriter{}
	server := &NodeAgentServer{
		Runner:     &MockRunner{Output: []byte(initOutput), Err: nil},
		FileWriter: writer,
		Persister:  &MockPersister{},
		RootPath:   tmp,
		NodeStatus: &NodeStatus{
			Status: NotReadyStatus,
			Phase:  "",
		},
	}

	server.processKubeadmInit(
		[]string{"init", "--pod-network-cidr=10.244.0.0/16", "--control-plane-endpoint=192.168.0.1:6443"},
		&pb.KubeadmInitRequest{
			PodNetworkCidr:       "10.244.0.0/16",
			ControlPlaneEndpoint: "192.168.0.1:6443",
			NoCniInstall:         true,
		},
	)

	assert.Equal(t, ReadyStatus, server.NodeStatus.Status)
	require.NotEmpty(t, writer.WrittenData, "expected kubelet config to be written")

	var written map[string]interface{}
	require.NoError(t, yaml.Unmarshal(writer.WrittenData, &written))
	assert.Equal(t, false, written["registerNode"])
}

func TestProcessKubeadmInit_CNIInstall(t *testing.T) {
	tests := []struct {
		name              string
		req               *pb.KubeadmInitRequest
		wantCNIStatus     string
		wantInstallCalled bool
	}{
		{
			name:          "no_cni_install installs nothing and reports no CNI status",
			req:           &pb.KubeadmInitRequest{NoCniInstall: true},
			wantCNIStatus: "",
		},
		{
			name:          "skip_cni_plugin_install installs nothing and reports no CNI status",
			req:           &pb.KubeadmInitRequest{SkipCniPluginInstall: true},
			wantCNIStatus: "",
		},
		{
			name:              "neither flag attempts the legacy in-init install",
			req:               &pb.KubeadmInitRequest{CniPluginName: "unsupported"},
			wantCNIStatus:     ErrorStatus,
			wantInstallCalled: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmp := t.TempDir()
			configDir := filepath.Join(tmp, "var", "lib", "kubelet")
			require.NoError(t, os.MkdirAll(configDir, 0o755))
			require.NoError(t, os.WriteFile(
				filepath.Join(configDir, "config.yaml"),
				[]byte("apiVersion: kubelet.config.k8s.io/v1beta1\nkind: KubeletConfiguration\n"),
				0o644,
			))

			runner := &MockRunner{Output: []byte(initOutput)}
			server := &NodeAgentServer{
				Runner:         runner,
				FileWriter:     &MockFileWriter{},
				Persister:      &MockPersister{},
				RootPath:       tmp,
				initConfigPath: filepath.Join(tmp, "kubeadm-init-config.yaml"),
				NodeStatus:     &NodeStatus{Status: NotReadyStatus},
			}

			tt.req.PodNetworkCidr = "10.244.0.0/16"
			tt.req.ControlPlaneEndpoint = "192.168.0.1:6443"
			server.processKubeadmInit([]string{"init", "--control-plane-endpoint=192.168.0.1:6443"}, tt.req)

			assert.Equal(t, ReadyStatus, server.NodeStatus.Status, "kubeadm init itself succeeded")
			assert.Equal(t, InitPhase, server.NodeStatus.Phase)
			assert.Equal(t, tt.wantCNIStatus, server.NodeStatus.CNIPluginStatus)
			assert.Empty(t, server.NodeStatus.CNIPlugin)
			assert.NotEmpty(t, server.NodeStatus.JoinInfo.ControlPlaneJoinString, "join info is recorded without a CNI")
			if !tt.wantInstallCalled {
				assert.Equal(t, 1, runner.RunCalls, "only kubeadm init runs; no helm, apt or kubectl for a CNI")
			}
		})
	}
}

func TestSetIndexURLOptionalBundleServer(t *testing.T) {
	t.Run("empty bundle server and empty index leaves index unset", func(t *testing.T) {
		server := &NodeAgentServer{}
		err := server.setIndexURL("")
		assert.NoError(t, err)
		assert.Empty(t, server.BundleIndexFile)
	})

	t.Run("explicit index url is kept without bundle server", func(t *testing.T) {
		server := &NodeAgentServer{}
		err := server.setIndexURL("https://example.com/custom_index.json")
		assert.NoError(t, err)
		assert.Equal(t, "https://example.com/custom_index.json", server.BundleIndexFile)
	})
}

func TestInstallBundleRequiresIndex(t *testing.T) {
	server := &NodeAgentServer{
		NodeStatus: &NodeStatus{Architecture: "amd64"},
	}

	resp, err := server.InstallBundle(context.Background(), &pb.InstallBundleRequest{
		Name:        "kubeadm",
		Version:     "1.30.0",
		InstallArgs: []string{"./install.sh"},
	})

	assert.Nil(t, resp)
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Contains(t, err.Error(), "bundle index not configured")
}

func TestInstallCollectionJSONRequiresIndex(t *testing.T) {
	server := &NodeAgentServer{
		NodeStatus: &NodeStatus{Architecture: "amd64"},
	}

	resp, err := server.InstallCollection(context.Background(), &pb.InstallCollectionRequest{
		CollectionURL: "https://example.com/collection.json",
	})

	assert.Nil(t, resp)
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Contains(t, err.Error(), "bundle index not configured")
}

func TestExecuteKubeadmInitRefusesWithoutBundleSource(t *testing.T) {
	newServer := func(bundleServerURL, bundleIndexFile string) *NodeAgentServer {
		tmp := t.TempDir()
		return &NodeAgentServer{
			Runner:          &MockRunner{Output: []byte(initOutput)},
			FileWriter:      &MockFileWriter{},
			Persister:       &MockPersister{},
			RootPath:        tmp,
			initConfigPath:  filepath.Join(tmp, "kubeadm-init-config.yaml"),
			NodeStatus:      &NodeStatus{Status: NotReadyStatus},
			BundleServerURL: bundleServerURL,
			BundleIndexFile: bundleIndexFile,
		}
	}
	validReq := func() *pb.KubeadmInitRequest {
		return &pb.KubeadmInitRequest{
			CniPluginName:        "ovn",
			PodNetworkCidr:       "10.244.0.0/16",
			ControlPlaneEndpoint: "192.168.0.1:6443",
		}
	}

	// A gRPC error, not an ErrorStatus response: the caller discards the
	// response, so a response would be invisible.
	t.Run("no bundle source at all names both flags", func(t *testing.T) {
		_, err := newServer("", "").ExecuteKubeadmInit(context.Background(), validReq())
		assert.Equal(t, codes.FailedPrecondition, status.Code(err))
		assert.Contains(t, err.Error(), "--bundle-server-url")
		assert.Contains(t, err.Error(), "--index-file-url")
	})

	t.Run("a bundle server whose index did not derive says so", func(t *testing.T) {
		_, err := newServer("https://example.test/", "").ExecuteKubeadmInit(context.Background(), validReq())
		assert.Equal(t, codes.FailedPrecondition, status.Code(err))
		assert.Contains(t, err.Error(), "/etc/os-release",
			"telling an operator to set a flag they already set sends them in a circle")
		assert.Contains(t, err.Error(), "--index-file-url")
	})

	t.Run("no_cni_install does not need a bundle source", func(t *testing.T) {
		req := validReq()
		req.NoCniInstall = true
		resp, err := newServer("", "").ExecuteKubeadmInit(context.Background(), req)
		assert.NoError(t, err)
		assert.Equal(t, PendingStatus, resp.Status)
	})

	t.Run("a configured index proceeds", func(t *testing.T) {
		resp, err := newServer("https://example.test/", "https://example.test/index.json").
			ExecuteKubeadmInit(context.Background(), validReq())
		assert.NoError(t, err)
		assert.Equal(t, PendingStatus, resp.Status)
	})

	t.Run("argument validation still takes precedence", func(t *testing.T) {
		req := validReq()
		req.PodNetworkCidr = ""
		resp, err := newServer("", "").ExecuteKubeadmInit(context.Background(), req)
		assert.NoError(t, err)
		assert.Equal(t, ErrorStatus, resp.Status)
		assert.Contains(t, resp.ErrorMessage, "PodNetworkCidr")
	})
}

func TestExecuteKubeadmInitRequiresCNIPluginName(t *testing.T) {
	newServer := func() *NodeAgentServer {
		tmp := t.TempDir()
		return &NodeAgentServer{
			Runner:          &MockRunner{Output: []byte(initOutput)},
			FileWriter:      &MockFileWriter{},
			Persister:       &MockPersister{},
			RootPath:        tmp,
			initConfigPath:  filepath.Join(tmp, "kubeadm-init-config.yaml"),
			NodeStatus:      &NodeStatus{Status: NotReadyStatus},
			BundleIndexFile: "https://example.test/index.json",
		}
	}
	tests := []struct {
		name       string
		req        *pb.KubeadmInitRequest
		wantCode   codes.Code
		wantSubstr string
	}{
		{
			name:       "an empty plugin is refused, not defaulted to ovn",
			req:        &pb.KubeadmInitRequest{},
			wantCode:   codes.InvalidArgument,
			wantSubstr: `unsupported CNI plugin ""`,
		},
		{
			name:       "an unknown plugin is refused",
			req:        &pb.KubeadmInitRequest{CniPluginName: "flannel"},
			wantCode:   codes.InvalidArgument,
			wantSubstr: `unsupported CNI plugin "flannel"`,
		},
		{
			name:     "ovn is accepted",
			req:      &pb.KubeadmInitRequest{CniPluginName: "ovn"},
			wantCode: codes.OK,
		},
		{
			name:     "calico is accepted",
			req:      &pb.KubeadmInitRequest{CniPluginName: "calico"},
			wantCode: codes.OK,
		},
		{
			name:     "tigera is accepted",
			req:      &pb.KubeadmInitRequest{CniPluginName: "tigera"},
			wantCode: codes.OK,
		},
		{
			name:     "no_cni_install needs no plugin name",
			req:      &pb.KubeadmInitRequest{NoCniInstall: true},
			wantCode: codes.OK,
		},
		{
			name:     "skip_cni_plugin_install needs no plugin name",
			req:      &pb.KubeadmInitRequest{SkipCniPluginInstall: true},
			wantCode: codes.OK,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.req.PodNetworkCidr = "10.244.0.0/16"
			tt.req.ControlPlaneEndpoint = "192.168.0.1:6443"
			resp, err := newServer().ExecuteKubeadmInit(context.Background(), tt.req)
			assert.Equal(t, tt.wantCode, status.Code(err))
			if tt.wantCode == codes.OK {
				require.NotNil(t, resp)
				assert.Equal(t, PendingStatus, resp.Status)
			}
			if tt.wantSubstr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantSubstr)
			}
		})
	}
}

// The status RPC returns CurrentMessage and nothing else about a failure, so a
// failed init that leaves it at "Node is initializing" reports the failure as
// progress. The orchestrator then prints "kubeadm init failed: Node is
// initializing", which names neither the phase nor the reason.
func TestKubeadmFailureMessage(t *testing.T) {
	realOutput := `[init] Using Kubernetes version: v1.34.2
[preflight] Running pre-flight checks
[kubelet-start] Starting the kubelet
error: error execution phase wait-control-plane: cannot obtain client without bootstrap: could not bootstrap the admin user in file admin.conf
To see the stack trace of this error execute with --v=5 or higher
`
	tests := []struct {
		name   string
		err    error
		output string
		want   string
	}{
		{
			name:   "names the phase kubeadm failed in",
			err:    errors.New("exit status 1"),
			output: realOutput,
			want:   "kubeadm init failed: error: error execution phase wait-control-plane: cannot obtain client without bootstrap: could not bootstrap the admin user in file admin.conf",
		},
		{
			name:   "falls back to the process error when kubeadm said nothing",
			err:    errors.New("exit status 1"),
			output: "[init] Using Kubernetes version: v1.34.2\n",
			want:   "kubeadm init failed: exit status 1",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := kubeadmFailureMessage(tc.err, []byte(tc.output), nil)
			if got != tc.want {
				t.Errorf("kubeadmFailureMessage() = %q, want %q", got, tc.want)
			}
			if strings.Contains(got, "Node is initializing") {
				t.Error("a failure must not read as progress")
			}
		})
	}

	t.Run("bounded", func(t *testing.T) {
		long := "error: " + strings.Repeat("x", 1000)
		if got := kubeadmFailureMessage(errors.New("boom"), []byte(long), nil); len(got) > 350 {
			t.Errorf("message is %d bytes; status fields should stay bounded", len(got))
		}
	})
}

func TestUpdateAndFetchKubeAdmJoinStrings(t *testing.T) {
	const key = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	const joinCmd = "kubeadm join 172.31.255.200:6443 --token abcdef.0123456789abcdef --discovery-token-ca-cert-hash sha256:deadbeef"
	uploaded := "[upload-certs] Storing the certificates in Secret \"kubeadm-certs\" in the \"kube-system\" Namespace\n" +
		"[upload-certs] Using certificate key:\n" + key + "\n"
	// What kubeadm 1.36 prints when the phase runs without a local API endpoint on a
	// node whose default-route address is not in the apiserver certificate.
	refused := "I0915 02:06:22.985721   10297 version.go:260] remote version is much newer: v1.37.0; falling back to: stable-1.36\n" +
		"error: error execution phase upload-certs: could not bootstrap the admin user in file admin.conf: " +
		"tls: failed to verify certificate: x509: certificate is valid for 172.31.1.11, not 192.168.200.3\n"

	// The node address 172.31.1.11 is on a second interface and the default route is
	// on another one. kubeadm init and kubeadm join both record the node address in
	// the API server manifest.
	const manifest = `apiVersion: v1
kind: Pod
metadata:
  annotations:
    kubeadm.kubernetes.io/kube-apiserver.advertise-address.endpoint: 172.31.1.11:6443
  name: kube-apiserver
  namespace: kube-system
spec:
  containers:
  - name: kube-apiserver
    command:
    - kube-apiserver
    - --advertise-address=172.31.1.11
`
	const clusterConfiguration = `apiVersion: kubeadm.k8s.io/v1beta4
certificatesDir: /etc/kubernetes/pki
controlPlaneEndpoint: 172.31.255.200:6443
etcd:
  local:
    dataDir: /var/lib/etcd
kind: ClusterConfiguration
kubernetesVersion: v1.36.4
`
	const wantConfig = `apiVersion: kubeadm.k8s.io/v1beta4
kind: InitConfiguration
localAPIEndpoint:
  advertiseAddress: 172.31.1.11
  bindPort: 6443
---
` + clusterConfiguration
	// A config in the place where kubeadm init leaves the one it ran with. It names
	// another address, so the call fails if the step still reads that file.
	const initConfig = "apiVersion: kubeadm.k8s.io/v1beta4\nkind: InitConfiguration\nlocalAPIEndpoint:\n  advertiseAddress: 192.168.200.3\n"

	kubectlArgs := []string{
		"--kubeconfig", KubeConfig, "--request-timeout=30s", "--namespace", "kube-system",
		"get", "configmap", "kubeadm-config", "--output", "jsonpath={.data.ClusterConfiguration}",
	}
	tokenArgs := []string{"token", "create", "--print-join-command"}
	reply := func(out string, err error) runFunc {
		return func(string, []string, *nvkeutils.CommandOptions) ([]byte, error) { return []byte(out), err }
	}

	tests := []struct {
		name         string
		initConfig   bool   // a config from kubeadm init is still on disk
		manifest     string // empty: this node has no API server manifest
		kubectl      runFunc
		writeErr     error
		upload       runFunc
		wantErr      string
		wantCode     codes.Code
		wantRunCalls int
	}{
		{
			name:         "init node: the config comes from the node and the cluster, not from the init config on disk",
			initConfig:   true,
			manifest:     manifest,
			kubectl:      reply(clusterConfiguration, nil),
			upload:       reply(uploaded, nil),
			wantRunCalls: 3,
		},
		{
			name:         "a failed upload-certs is an error, never a join string",
			manifest:     manifest,
			kubectl:      reply(clusterConfiguration, nil),
			upload:       reply(refused, errors.New("exit status 1")),
			wantErr:      "exit status 1",
			wantCode:     codes.Unknown,
			wantRunCalls: 2,
		},
		{
			name:         "output without a certificate key is an error",
			manifest:     manifest,
			kubectl:      reply(clusterConfiguration, nil),
			upload:       reply(refused, nil),
			wantErr:      "no certificate key",
			wantCode:     codes.Unknown,
			wantRunCalls: 2,
		},
		{
			name:         "no API server manifest: kubeadm does not run with a guessed address",
			kubectl:      reply(clusterConfiguration, nil),
			upload:       reply(uploaded, nil),
			wantErr:      "reading the API server manifest",
			wantCode:     codes.FailedPrecondition,
			wantRunCalls: 0,
		},
		{
			name:         "the ClusterConfiguration cannot be read: kubeadm does not run",
			manifest:     manifest,
			kubectl:      reply("", errors.New("exit status 1")),
			upload:       reply(uploaded, nil),
			wantErr:      "reading the kubeadm-config ConfigMap: exit status 1: Unable to connect to the server",
			wantCode:     codes.FailedPrecondition,
			wantRunCalls: 1,
		},
		{
			name:         "the config cannot be written: kubeadm does not run",
			manifest:     manifest,
			kubectl:      reply(clusterConfiguration, nil),
			writeErr:     errors.New("disk full"),
			upload:       reply(uploaded, nil),
			wantErr:      "disk full",
			wantCode:     codes.FailedPrecondition,
			wantRunCalls: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Log("Doing: laying out the node: the API server manifest, and the init config when the node still has it")
			root := t.TempDir()
			if tt.manifest != "" {
				manifestPath := filepath.Join(root, kubeAPIServerManifestPath)
				require.NoError(t, os.MkdirAll(filepath.Dir(manifestPath), 0o755))
				require.NoError(t, os.WriteFile(manifestPath, []byte(tt.manifest), 0o600))
			}
			initConfigPath := filepath.Join(t.TempDir(), "kubeadm-init-config.yaml")
			if tt.initConfig {
				require.NoError(t, os.WriteFile(initConfigPath, []byte(initConfig), 0o600))
			}

			// Only these three commands are answered. kubeadm with no config, or with
			// the init config, is an unexpected command and fails the call. What kubectl
			// prints on stderr belongs in an error and never in the config.
			configPath := filepath.Join(root, uploadCertsConfigPath)
			uploadArgs := []string{kubeadmCmdInit, kubeadmCmdPhase, "upload-certs", "--upload-certs", "--config", configPath}
			commands := &MockRunner{
				Runners: []runner{
					runForCommand("kubectl", kubectlArgs, tt.kubectl),
					runForCommand("kubeadm", uploadArgs, tt.upload),
					runForCommand("kubeadm", tokenArgs, reply(joinCmd+"\n", nil)),
				},
				Stderr: []byte("Unable to connect to the server\n"),
				Err:    errors.New("unexpected command"),
			}
			files := &MockFileWriter{Err: tt.writeErr}
			server := &NodeAgentServer{
				Runner:         commands,
				FileWriter:     files,
				Persister:      &MockPersister{},
				NodeStatus:     &NodeStatus{Role: ControlPlaneRole},
				RootPath:       root,
				initConfigPath: initConfigPath,
			}

			t.Log("Doing: asking for fresh join strings")
			resp, err := server.UpdateAndFetchKubeAdmJoinStrings(context.Background(), &pb.KubeadmJoinStringRequest{})

			require.Equal(t, tt.wantRunCalls, commands.RunCalls)
			if tt.wantErr != "" {
				t.Log("Testing: the RPC fails and no join string is recorded")
				require.ErrorContains(t, err, tt.wantErr)
				require.Equal(t, tt.wantCode, status.Code(err))
				require.Nil(t, resp)
				require.Empty(t, server.NodeStatus.JoinInfo.ControlPlaneJoinString)
				return
			}

			t.Log("Testing: kubeadm ran with a config that carries the advertise address of this node")
			require.NoError(t, err)
			require.Equal(t, configPath, files.WrittenPath)
			require.Equal(t, wantConfig, string(files.WrittenData))
			require.Equal(t, os.FileMode(0o600), files.WrittenPerms)

			t.Log("Testing: the control-plane join string carries the real key and the worker string the plain command")
			require.Equal(t, joinCmd+" --control-plane --certificate-key "+key, resp.GetControlplaneJoinString())
			require.Equal(t, joinCmd, resp.GetWorkerJoinString())
			require.Equal(t, resp.GetControlplaneJoinString(), server.NodeStatus.JoinInfo.ControlPlaneJoinString)
		})
	}
}

func TestUploadCertsConfig(t *testing.T) {
	manifestWith := func(annotations string) string {
		return "apiVersion: v1\nkind: Pod\nmetadata:\n  annotations:" + annotations + "\n  name: kube-apiserver\n"
	}
	const endpointAnnotation = "\n    kubeadm.kubernetes.io/kube-apiserver.advertise-address.endpoint: "
	const v1beta4 = "apiVersion: kubeadm.k8s.io/v1beta4\ncertificatesDir: /srv/pki\nkind: ClusterConfiguration\nkubernetesVersion: v1.36.4\n"
	const v1beta3 = "apiVersion: kubeadm.k8s.io/v1beta3\nkind: ClusterConfiguration\nkubernetesVersion: v1.30.14\n"

	tests := []struct {
		name                 string
		manifest             string
		clusterConfiguration string
		want                 string
		wantErr              string
	}{
		{
			name:                 "the advertise address and the bind port come from the manifest, the rest from the cluster",
			manifest:             manifestWith(endpointAnnotation + "10.0.0.2:6443"),
			clusterConfiguration: v1beta4,
			want: "apiVersion: kubeadm.k8s.io/v1beta4\nkind: InitConfiguration\n" +
				"localAPIEndpoint:\n  advertiseAddress: 10.0.0.2\n  bindPort: 6443\n---\n" + v1beta4,
		},
		{
			name:                 "the InitConfiguration takes the API version that the cluster stores",
			manifest:             manifestWith(endpointAnnotation + "10.0.0.2:6443"),
			clusterConfiguration: v1beta3,
			want: "apiVersion: kubeadm.k8s.io/v1beta3\nkind: InitConfiguration\n" +
				"localAPIEndpoint:\n  advertiseAddress: 10.0.0.2\n  bindPort: 6443\n---\n" + v1beta3,
		},
		{
			name:                 "IPv6 address and another bind port",
			manifest:             manifestWith(endpointAnnotation + `"[fd00:10::2]:8443"`),
			clusterConfiguration: v1beta4,
			want: "apiVersion: kubeadm.k8s.io/v1beta4\nkind: InitConfiguration\n" +
				"localAPIEndpoint:\n  advertiseAddress: fd00:10::2\n  bindPort: 8443\n---\n" + v1beta4,
		},
		{
			name:                 "manifest without the annotation",
			manifest:             manifestWith("\n    kubernetes.io/config.source: file"),
			clusterConfiguration: v1beta4,
			wantErr:              "advertise-address.endpoint is not set",
		},
		{
			name:                 "annotation that is not an address and a port",
			manifest:             manifestWith(endpointAnnotation + "10.0.0.2"),
			clusterConfiguration: v1beta4,
			wantErr:              "advertise-address.endpoint: ",
		},
		{
			name:                 "manifest that is not YAML",
			manifest:             "{",
			clusterConfiguration: v1beta4,
			wantErr:              "parsing the manifest",
		},
		{
			name:     "ConfigMap without a ClusterConfiguration",
			manifest: manifestWith(endpointAnnotation + "10.0.0.2:6443"),
			wantErr:  "no ClusterConfiguration with an apiVersion",
		},
		{
			name:                 "ClusterConfiguration that is not a YAML mapping",
			manifest:             manifestWith(endpointAnnotation + "10.0.0.2:6443"),
			clusterConfiguration: "- kubeadm.k8s.io/v1beta4\n",
			wantErr:              "parsing the ClusterConfiguration",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			endpoint, err := apiServerAdvertiseEndpoint([]byte(tt.manifest))
			var got []byte
			if err == nil {
				got, err = uploadCertsConfig(endpoint, tt.clusterConfiguration)
			}

			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, string(got))
		})
	}
}

func TestHardenKubeletFileModes(t *testing.T) {
	// writeAt creates rel under root with mode, making parents as needed.
	writeAt := func(t *testing.T, root, rel string, mode os.FileMode) string {
		t.Helper()
		path := filepath.Join(root, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte("x"), mode))
		// WriteFile is subject to umask, so set the mode explicitly.
		require.NoError(t, os.Chmod(path, mode))
		return path
	}

	const (
		etcDropIn    = "/etc/systemd/system/kubelet.service.d/10-kubeadm.conf"
		libUnit      = "/lib/systemd/system/kubelet.service"
		libDropIn    = "/lib/systemd/system/kubelet.service.d/10-kubeadm.conf"
		usrLibUnit   = "/usr/lib/systemd/system/kubelet.service"
		usrLibDropIn = "/usr/lib/systemd/system/kubelet.service.d/10-kubeadm.conf"
	)

	tests := []struct {
		name  string
		files map[string]os.FileMode
	}{
		{
			name:  "tightens the vendor unit kube-bench checks on a kubeadm-distro node",
			files: map[string]os.FileMode{libUnit: 0o644, libDropIn: 0o644, kubeletConfigPath: 0o644},
		},
		{
			name:  "tightens the vendor unit on an upstream pkgs.k8s.io layout under /usr/lib",
			files: map[string]os.FileMode{usrLibUnit: 0o644, usrLibDropIn: 0o644, kubeletConfigPath: 0o644},
		},
		{
			name:  "tightens a drop-in under /etc when a node carries one",
			files: map[string]os.FileMode{etcDropIn: 0o644, libUnit: 0o644, kubeletConfigPath: 0o644},
		},
		{
			name:  "idempotent when everything is already 0600",
			files: map[string]os.FileMode{libUnit: 0o600, libDropIn: 0o600, kubeletConfigPath: 0o600},
		},
		{
			name:  "tightens the config alone when no unit is present",
			files: map[string]os.FileMode{kubeletConfigPath: 0o644},
		},
		{name: "no files yet, before init or join, is not an error"},
		{
			name:  "tightens a mode looser than 0644",
			files: map[string]os.FileMode{libUnit: 0o666, kubeletConfigPath: 0o640},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmp := t.TempDir()
			paths := make([]string, 0, len(tt.files))
			for rel, mode := range tt.files {
				paths = append(paths, writeAt(t, tmp, rel, mode))
			}

			server := &NodeAgentServer{RootPath: tmp}

			require.NoError(t, server.hardenKubeletFileModes())

			for _, p := range paths {
				info, err := os.Stat(p)
				require.NoError(t, err)
				assert.Equal(t, os.FileMode(kubeletHardenedFileMode), info.Mode().Perm(), "mode of %s", p)
			}

			// Re-running must not change anything or fail: the startup call
			// site invokes this on every agent restart.
			require.NoError(t, server.hardenKubeletFileModes())
			for _, p := range paths {
				info, err := os.Stat(p)
				require.NoError(t, err)
				assert.Equal(t, os.FileMode(kubeletHardenedFileMode), info.Mode().Perm(), "mode of %s after re-run", p)
			}
		})
	}

	// Every path kube-bench can resolve "the kubelet service file" to must be
	// one this hardens, or CIS 4.1.1 can land on a file nothing tightens.
	t.Run("covers every kube-bench candidate for the kubelet service file", func(t *testing.T) {
		for _, candidate := range []string{
			"/etc/systemd/system/kubelet.service.d/10-kubeadm.conf",
			"/etc/systemd/system/kubelet.service",
			"/lib/systemd/system/kubelet.service",
		} {
			assert.Contains(t, kubeletServiceFilePaths, candidate)
		}
	})

	t.Run("reports the error when a file cannot be chmodded", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses the directory permissions this case relies on")
		}
		tmp := t.TempDir()
		writeAt(t, tmp, kubeletConfigPath, 0o644)

		// Make the parent directory non-writable and non-executable so the
		// chmod inside it fails.
		dir := filepath.Dir(filepath.Join(tmp, kubeletConfigPath))
		require.NoError(t, os.Chmod(dir, 0o000))
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

		err := (&NodeAgentServer{RootPath: tmp}).hardenKubeletFileModes()
		require.Error(t, err)
	})
}

// TestHardenKubeletFileModesAfterConfigRewrite pins the ordering requirement
// between disableKubeletSelfRegistration and hardenKubeletFileModes.
//
// disableKubeletSelfRegistration rewrites /var/lib/kubelet/config.yaml with
// mode 0644. If hardening ran before it, the rewrite would immediately undo the
// mode and the node would sit at 0644 with nothing reporting it. This asserts
// the recovery direction: whatever leaves the file 0644, a subsequent harden
// brings it back to 0600.
func TestHardenKubeletFileModesAfterConfigRewrite(t *testing.T) {
	const kubeletConfigYAML = `apiVersion: kubelet.config.k8s.io/v1beta1
kind: KubeletConfiguration
registerNode: false
`

	tmp := t.TempDir()
	configPath := filepath.Join(tmp, kubeletConfigPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(configPath), 0o755))
	require.NoError(t, os.WriteFile(configPath, []byte(kubeletConfigYAML), 0o600))
	require.NoError(t, os.Chmod(configPath, 0o600))

	server := &NodeAgentServer{RootPath: tmp}

	// Stand in for the 0644 rewrite disableKubeletSelfRegistration performs.
	require.NoError(t, os.WriteFile(configPath, []byte(kubeletConfigYAML), 0o644))
	require.NoError(t, os.Chmod(configPath, 0o644))

	info, err := os.Stat(configPath)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o644), info.Mode().Perm(), "precondition: the rewrite loosened the mode")

	require.NoError(t, server.hardenKubeletFileModes())

	info, err = os.Stat(configPath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(kubeletHardenedFileMode), info.Mode().Perm(),
		"hardening must run after the config rewrite, not before")
}
