// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"
	nvkeutils "github.com/dsx-ai-factory/nvke/agent/pkg/utils"
)

// The addresses are from the documentation ranges, so no listing can match an
// address of the machine that runs the test: the production code skips a peer
// that is local.
const (
	testGateFile       = "/var/lib/nvke/control-plane-endpoint.gate"
	testBackendAddress = "198.51.100.10"
	testBackendOutput  = "2: eth0    inet " + testBackendAddress + "/24 brd 198.51.100.255 scope global eth0\\       valid_lft forever preferred_lft forever\n"
	testBackendPeer    = "0 0 " + testBackendAddress + ":6443 203.0.113.7:41000\n"
	testVipPeer        = "0 0 " + testKubeVipAddress + ":6443 203.0.113.9:42000\n"

	// The owner of a closed gate, as gateState reports it. The first two are also
	// the park directories.
	callerGate  = defaultStaticPodBackupDir
	defragGate  = defaultEtcdDefragParkDir
	upgradeGate = kubeadmUpgradeApplyGateOwner
	byHandGate  = "no owner" // a gate file that the agent did not write

	// The event of a closed socket. The owner of the gate at that moment follows.
	closedBackendPeer = "close " + testBackendAddress + ":6443 -> 203.0.113.7:41000 gate="
	closedVipPeer     = "close " + testKubeVipAddress + ":6443 -> 203.0.113.9:42000 gate="
)

var (
	gateWithdrawalSteps = []string{
		stepResolvingEndpointBackendAddress,
		stepClosingEndpointGate,
		stepWaitingEndpointGateSettle,
		stepClosingEndpointBackendSockets,
		stepWaitingEndpointBackendSocketQuietWindow,
	}
	kubeVipWithdrawalSteps = []string{
		stepResolvingKubeVip,
		stepStoppingKubeVip,
		stepWaitingKubeVipExit,
		stepClosingVipSockets,
		stepRemovingLoopbackVip,
		stepWaitingVipSocketQuietWindow,
	}
)

// endpointGateNode adds to controlPlaneNodeFake what a node behind a load
// balancer has: a backend interface, and sockets that are told apart by the
// local address they arrived on. It records the owner of the gate when a socket
// is closed, when etcd stops and when kubeadm runs, because the property under
// test is an order.
type endpointGateNode struct {
	*controlPlaneNodeFake
	gatePath string

	backendOutput  string // what `ip` answers for the backend interface
	backendQueries int
	// peers is what `ss` lists for a local address, one answer for each listing.
	// The last answer repeats.
	peers    map[string][]string
	listings map[string]int
	closeErr error // fails `ss -K`
	events   []string

	kubeadmErr  map[string]error // fails `kubeadm upgrade <subcommand>`
	duringApply func()           // runs while `kubeadm upgrade apply` runs
}

// gateState is the owner of the closed gate, or nothing when the gate is open.
func (n *endpointGateNode) gateState() string {
	data, err := os.ReadFile(n.gatePath)
	if err != nil {
		return ""
	}
	return cmp.Or(strings.TrimSpace(string(data)), byHandGate)
}

func (n *endpointGateNode) Run(name string, args []string, opts *nvkeutils.CommandOptions) ([]byte, error) {
	switch {
	case name == "ip" && slices.Equal(args, []string{"-o", "-4", "addr", "show", "dev", "eth0", "scope", "global"}):
		n.backendQueries++
		return []byte(n.backendOutput), nil
	case name == "ss" && len(args) == 8 && args[0] == "-Htan":
		// ss -Htan state established src <local> sport = :6443
		answers, call := n.peers[args[4]], n.listings[args[4]]
		n.listings[args[4]]++
		if len(answers) == 0 {
			return nil, nil
		}
		return []byte(answers[min(call, len(answers)-1)]), nil
	case name == "ss" && len(args) == 13 && args[0] == "-Ktan":
		// ss -Ktan state established src <local> sport = :6443 dst <peer> dport = :<port>
		n.events = append(n.events, fmt.Sprintf("close %s%s -> %s%s gate=%s", args[4], args[7], args[9], args[12], n.gateState()))
		return nil, n.closeErr
	case name == "crictl" && len(args) > 0 && args[0] == "stop":
		n.events = append(n.events, "stop-etcd gate="+n.gateState())
	case name == "kubeadm" && len(args) > 1 && args[0] == kubeadmUpgradeCommand:
		// kubeadm upgrade plan, and kubeadm upgrade apply <version> <flags>
		n.events = append(n.events, "kubeadm "+args[1]+" gate="+n.gateState())
		if args[1] == kubeadmApplyCommand && n.duringApply != nil {
			n.duringApply()
		}
		return []byte(args[1] + " output"), n.kubeadmErr[args[1]]
	}
	return n.controlPlaneNodeFake.Run(name, args, opts)
}

// gateSetup changes the node that a case starts from.
type gateSetup func(*testing.T, *NodeAgentServer, *endpointGateNode)

// endpointGateTestServer builds a control-plane node with or without kube-vip
// and with or without a gate. The defragmentation of its etcd member succeeds
// and reclaims space unless a setup changes the etcd client.
func endpointGateTestServer(t *testing.T, kubeVip, gate bool, setup ...gateSetup) (*NodeAgentServer, *endpointGateNode) {
	t.Helper()
	const mib = int64(1024 * 1024)
	s, fake := etcdRestartTestServer(t, &fakeEtcdMemberClient{
		members:  testEtcdMembersThree(),
		localID:  2,
		leaderID: 1,
		statusFn: etcdSizingStatus(500*mib, 100*mib, 120*mib, 3),
	})
	if !kubeVip {
		require.NoError(t, os.Remove(filepath.Join(s.RootPath, defaultStaticPodManifestDir, defaultKubeVipManifestName)))
		fake.pods[kubeVipContainerName].runningID = ""
		fake.loopbackVIPs = nil
	}
	if gate {
		s.ControlPlaneEndpointGate = ControlPlaneEndpointGate{File: testGateFile, BackendInterface: "eth0", Settle: time.Millisecond}
	}
	node := &endpointGateNode{
		controlPlaneNodeFake: fake,
		gatePath:             filepath.Join(s.RootPath, testGateFile),
		backendOutput:        testBackendOutput,
		peers:                map[string][]string{},
		listings:             map[string]int{},
	}
	s.Runner = node
	for _, apply := range setup {
		apply(t, s, node)
	}
	return s, node
}

// peersOn sets what `ss` lists for a local address, one answer for each listing.
func peersOn(address string, listings ...string) gateSetup {
	return func(_ *testing.T, _ *NodeAgentServer, n *endpointGateNode) { n.peers[address] = listings }
}

// gateClosedBy leaves the gate the way an earlier flow would have.
func gateClosedBy(owner string) gateSetup {
	return func(t *testing.T, _ *NodeAgentServer, n *endpointGateNode) {
		t.Helper()
		content := owner + "\n"
		if owner == byHandGate {
			content = ""
		}
		require.NoError(t, os.MkdirAll(filepath.Dir(n.gatePath), 0o755))
		require.NoError(t, os.WriteFile(n.gatePath, []byte(content), 0o644))
	}
}

// parkedIn leaves manifests the way the flow that owns parkDir leaves them. A
// parked kube-vip has no container and no address on lo.
func parkedIn(parkDir string, manifestNames ...string) gateSetup {
	return func(t *testing.T, s *NodeAgentServer, n *endpointGateNode) {
		t.Helper()
		for _, manifestName := range manifestNames {
			parkManifestIn(t, s, parkDir, manifestName)
		}
		if slices.Contains(manifestNames, defaultKubeVipManifestName) {
			n.pods[kubeVipContainerName].runningID = ""
			n.loopbackVIPs = nil
		}
	}
}

// gateWriteFails makes each write of the gate file fail the way a full disk
// does: nothing reaches the gate path, so the gate stays as it was.
func gateWriteFails(_ *testing.T, s *NodeAgentServer, _ *endpointGateNode) {
	s.controlPlaneEndpointGateAtomicWrite = func(string, []byte, os.FileMode) error { return errors.New("disk full") }
}

// gateCase is a node, and what a flow must leave of it.
type gateCase struct {
	name    string
	kubeVip bool
	noGate  bool // the agent runs with no gate flag
	setup   []gateSetup
	timeout time.Duration // bounds the call, for the case that cancels it

	wantErr    []string
	wantSteps  []string
	wantEvents []string
	wantGate   string   // the owner of the closed gate, or nothing when the gate must be open
	wantParked []string // the manifests left in the shared park directory, for a caller to restore
}

// runGateCases runs flow on the node of each case and checks what it left. A
// manifest of the node that is not parked for a caller must be active.
func runGateCases(t *testing.T, tests []gateCase, flow func(context.Context, *NodeAgentServer, nodeAgentOperationProgress) error) {
	t.Helper()
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, node := endpointGateTestServer(t, tc.kubeVip, !tc.noGate, tc.setup...)
			ctx, cancel := context.WithTimeout(context.Background(), cmp.Or(tc.timeout, time.Minute))
			defer cancel()
			progress := &fakeOperationProgress{}

			err := flow(ctx, s, progress)

			if len(tc.wantErr) == 0 {
				require.NoError(t, err)
			}
			for _, want := range tc.wantErr {
				require.ErrorContains(t, err, want)
			}
			assert.Equal(t, tc.wantSteps, progress.steps)
			assert.Equal(t, tc.wantEvents, node.events)
			assert.Equal(t, tc.wantGate, node.gateState())
			for manifestName, onNode := range map[string]bool{defaultKubeAPIServerManifestName: true, defaultKubeVipManifestName: tc.kubeVip} {
				parked := slices.Contains(tc.wantParked, manifestName)
				assert.Equal(t, parked, manifestIsParkedIn(t, s, defaultStaticPodBackupDir, manifestName), manifestName)
				assert.Equal(t, onNode && !parked, staticPodManifestIsActive(t, s, manifestName), manifestName)
			}
			if tc.noGate {
				assert.Zero(t, node.backendQueries, "with no gate flag the backend interface is never read")
			}
		})
	}
}

// The withdrawal behind StartK8SControlPlaneNodeGracefulShutdown, for each
// combination of kube-vip and the gate. The caller owns the restore here, so a
// gate that closes names the shared park directory.
func TestGracefulShutdownWithdrawsThroughTheControlPlaneEndpointGate(t *testing.T) {
	// Nothing to close, and then a new socket in the quiet window.
	loadBalancerStillSends := peersOn(testBackendAddress, "", testBackendPeer)

	runGateCases(t, []gateCase{
		{
			name: "gate only: the gate closes, the settle time passes, the backend sockets close and the quiet window passes",
			setup: []gateSetup{peersOn(testBackendAddress,
				testBackendPeer+"0 0 [::ffff:"+testBackendAddress+"]:6443 [::ffff:203.0.113.8]:41001\n", "")},
			wantSteps: append(slices.Clone(gateWithdrawalSteps), stepResolvingKubeVip),
			wantEvents: []string{
				closedBackendPeer + callerGate,
				"close " + testBackendAddress + ":6443 -> 203.0.113.8:41001 gate=" + callerGate,
			},
			wantGate: callerGate,
		},
		{
			name:       "kube-vip only: with no gate flag the withdrawal is the kube-vip withdrawal and nothing else",
			kubeVip:    true,
			noGate:     true,
			setup:      []gateSetup{peersOn(testKubeVipAddress, testVipPeer, "")},
			wantSteps:  kubeVipWithdrawalSteps,
			wantEvents: []string{closedVipPeer},
			wantParked: []string{defaultKubeVipManifestName},
		},
		{name: "neither: with no gate flag and no kube-vip the withdrawal does nothing", noGate: true, wantSteps: []string{stepResolvingKubeVip}},
		{
			name:       "both: the node leaves the load balancer first and the VIP second",
			kubeVip:    true,
			setup:      []gateSetup{peersOn(testBackendAddress, testBackendPeer, ""), peersOn(testKubeVipAddress, testVipPeer, "")},
			wantSteps:  slices.Concat(gateWithdrawalSteps, kubeVipWithdrawalSteps),
			wantEvents: []string{closedBackendPeer + callerGate, closedVipPeer + callerGate},
			wantGate:   callerGate,
			wantParked: []string{defaultKubeVipManifestName},
		},
		{
			name:  "gate only: a load balancer that still sends connections fails the withdrawal and leaves the gate closed",
			setup: []gateSetup{loadBalancerStillSends},
			wantErr: []string{
				"control plane endpoint backend socket quiet window failed on " + testBackendAddress,
				testBackendAddress + ":6443 -> 203.0.113.7:41000",
			},
			wantSteps: gateWithdrawalSteps,
			wantGate:  callerGate,
		},
		{
			name:      "both: a failed quiet window on the backend address stops before kube-vip is touched",
			kubeVip:   true,
			setup:     []gateSetup{loadBalancerStillSends},
			wantErr:   []string{"control plane endpoint backend socket quiet window failed"},
			wantSteps: gateWithdrawalSteps,
			wantGate:  callerGate,
		},
		{
			name:      "gate only: a failed gate write fails the withdrawal with the gate open and no socket closed",
			setup:     []gateSetup{gateWriteFails, peersOn(testBackendAddress, testBackendPeer)},
			wantErr:   []string{"close control plane endpoint gate", "disk full"},
			wantSteps: gateWithdrawalSteps[:2],
		},
		{
			name:      "gate only: a backend interface with no IPv4 address, such as one with IPv6 only, fails before the gate closes",
			setup:     []gateSetup{func(_ *testing.T, _ *NodeAgentServer, n *endpointGateNode) { n.backendOutput = "" }},
			wantErr:   []string{"resolve control plane endpoint backend address", "no global IPv4 address on eth0"},
			wantSteps: gateWithdrawalSteps[:1],
		},
		{
			name: "gate only: a socket that cannot be closed fails the withdrawal and leaves the gate closed",
			setup: []gateSetup{peersOn(testBackendAddress, testBackendPeer), func(_ *testing.T, _ *NodeAgentServer, n *endpointGateNode) {
				n.closeErr = errors.New("ss failed")
			}},
			wantErr:    []string{"close remote sockets on control plane endpoint backend address " + testBackendAddress, "ss failed"},
			wantSteps:  gateWithdrawalSteps[:4],
			wantEvents: []string{closedBackendPeer + callerGate},
			wantGate:   callerGate,
		},
		{
			name: "gate only: a call that is canceled in the settle time fails the withdrawal and leaves the gate closed",
			setup: []gateSetup{func(_ *testing.T, s *NodeAgentServer, _ *endpointGateNode) {
				s.ControlPlaneEndpointGate.Settle = time.Hour
			}},
			timeout:   20 * time.Millisecond,
			wantErr:   []string{"wait for control plane endpoint gate settle", "context deadline exceeded"},
			wantSteps: gateWithdrawalSteps[:3],
			wantGate:  callerGate,
		},
	}, func(ctx context.Context, s *NodeAgentServer, progress nodeAgentOperationProgress) error {
		return s.runK8sControlPlaneNodeGracefulShutdown(ctx, progress, false)
	})
}

// The restore behind StartKubeVipRestore. A caller that asks for the node back
// gets the gate opened whoever closed it.
func TestKubeVipRestoreOpensTheControlPlaneEndpointGate(t *testing.T) {
	noKubeVip := []string{stepWaitingKubeAPIServerReady, stepResolvingKubeVip}
	kubeVipBack := append(slices.Clone(noKubeVip), stepRestoringKubeVip, stepWaitingKubeVipStart, stepWaitingLoopbackVip)
	andOpened := func(steps []string) []string { return append(slices.Clone(steps), stepOpeningEndpointGate) }
	kubeVipWithdrawn := parkedIn(callerGate, defaultKubeVipManifestName)

	runGateCases(t, []gateCase{
		{
			name:      "gate only: restore opens a gate that a graceful shutdown closed",
			setup:     []gateSetup{gateClosedBy(callerGate)},
			wantSteps: andOpened(noKubeVip),
		},
		{name: "gate only: restore with no gate file succeeds and opens nothing", wantSteps: noKubeVip},
		{
			name:      "both: restore puts kube-vip back and then opens the gate",
			kubeVip:   true,
			setup:     []gateSetup{kubeVipWithdrawn, gateClosedBy(callerGate)},
			wantSteps: andOpened(kubeVipBack),
		},
		{
			name:    "both: restore opens the gate even when kube-vip does not come back",
			kubeVip: true,
			setup: []gateSetup{kubeVipWithdrawn, gateClosedBy(callerGate), func(_ *testing.T, _ *NodeAgentServer, n *endpointGateNode) {
				n.pods[kubeVipContainerName].startDelay = 1_000_000
			}},
			wantErr:   []string{"wait for kube-vip start"},
			wantSteps: andOpened(kubeVipBack[:4]),
		},
		{
			name:      "gate only: restore opens a gate that the etcd defragmentation left closed",
			setup:     []gateSetup{gateClosedBy(defragGate)},
			wantSteps: andOpened(noKubeVip),
		},
		{
			name:      "gate only: restore opens a gate that an operator closed by hand",
			setup:     []gateSetup{gateClosedBy(byHandGate)},
			wantSteps: andOpened(noKubeVip),
		},
		{
			// A directory is not a gate file, and gateState reads it as an open gate.
			name: "gate only: restore reports a gate file that cannot be read",
			setup: []gateSetup{func(t *testing.T, _ *NodeAgentServer, n *endpointGateNode) {
				require.NoError(t, os.MkdirAll(n.gatePath, 0o755))
			}},
			wantErr:   []string{"open control plane endpoint gate"},
			wantSteps: noKubeVip,
		},
		{
			name:      "kube-vip only: with no gate flag restore leaves a file at the gate path alone",
			kubeVip:   true,
			noGate:    true,
			setup:     []gateSetup{kubeVipWithdrawn, gateClosedBy(callerGate)},
			wantSteps: kubeVipBack,
			wantGate:  callerGate,
		},
	}, func(ctx context.Context, s *NodeAgentServer, progress nodeAgentOperationProgress) error {
		return s.runKubeVipRestore(ctx, progress)
	})
}

// The etcd defragmentation withdraws and restores in one call, so it gets the
// gate through the calls it already makes. A gate it closes names its own park
// directory, which is what lets the agent open it again without a caller.
func TestRunEtcdDefragUsesTheControlPlaneEndpointGate(t *testing.T) {
	const (
		reclaimed   = pb.GetEtcdDefragStatusResponse_OUTCOME_RECLAIMED
		restored    = pb.GetEtcdDefragStatusResponse_OUTCOME_FAILED_RESTORED
		notRestored = pb.GetEtcdDefragStatusResponse_OUTCOME_FAILED_NOT_RESTORED
	)

	tests := []struct {
		name    string
		kubeVip bool
		setup   []gateSetup

		wantErr             bool
		wantOutcome         pb.GetEtcdDefragStatusResponse_Outcome
		wantMessage         []string
		wantSteps           []string // the whole sequence, when it is set
		wantStepsContain    []string
		wantStepsNotContain []string
		wantEvents          []string
		wantGate            string
	}{
		{
			name:        "gate only: the gate is closed while etcd restarts and open when the node is back",
			setup:       []gateSetup{peersOn(testBackendAddress, testBackendPeer, "")},
			wantOutcome: reclaimed,
			wantSteps: slices.Concat(
				[]string{stepEtcdDefragPreflight, stepEtcdDefragTransferLeader},
				gateWithdrawalSteps,
				[]string{
					stepResolvingKubeVip, stepStoppingKubeAPIServer, stepWaitingKubeAPIServerExit,
					stepEtcdDefragStoppingEtcd, stepEtcdDefragWaitingRestart, stepEtcdDefragWaitingHealthy,
					stepEtcdDefragReturningToService, stepRestoringKubeAPIServer, stepWaitingKubeAPIServerStart,
					// The gate opens last, after the apiserver is ready.
					stepWaitingKubeAPIServerReady, stepResolvingKubeVip, stepOpeningEndpointGate,
					stepEtcdDefragMeasuring,
				},
			),
			wantEvents: []string{closedBackendPeer + defragGate, "stop-etcd gate=" + defragGate},
		},
		{
			name:             "both: kube-vip and the gate are withdrawn for the restart and both are returned",
			kubeVip:          true,
			setup:            []gateSetup{peersOn(testBackendAddress, testBackendPeer, "")},
			wantOutcome:      reclaimed,
			wantStepsContain: []string{stepClosingEndpointGate, stepStoppingKubeVip, stepRestoringKubeVip, stepOpeningEndpointGate},
			wantEvents:       []string{closedBackendPeer + defragGate, "stop-etcd gate=" + defragGate},
		},
		{
			name:                "gate only: a load balancer that still sends connections returns the node to service and opens the gate",
			setup:               []gateSetup{peersOn(testBackendAddress, "", testBackendPeer)},
			wantOutcome:         restored,
			wantMessage:         []string{"control plane endpoint backend socket quiet window failed"},
			wantStepsContain:    []string{stepOpeningEndpointGate},
			wantStepsNotContain: []string{stepStoppingKubeAPIServer, stepEtcdDefragStoppingEtcd},
		},
		{
			name:                "gate only: a failed gate write returns the node to service with the gate open",
			setup:               []gateSetup{gateWriteFails},
			wantOutcome:         restored,
			wantMessage:         []string{"close control plane endpoint gate", "disk full"},
			wantStepsNotContain: []string{stepStoppingKubeAPIServer, stepEtcdDefragStoppingEtcd, stepOpeningEndpointGate},
		},
		{
			name:                "gate only: a member that never returns healthy leaves the gate closed and hands it to the caller",
			setup:               []gateSetup{etcdNeverHealthyAfterRestart},
			wantErr:             true,
			wantOutcome:         notRestored,
			wantMessage:         []string{"did not return healthy", "left out of service"},
			wantStepsNotContain: []string{stepOpeningEndpointGate},
			wantEvents:          []string{"stop-etcd gate=" + defragGate},
			wantGate:            callerGate,
		},
		{
			name:                "gate only: a gate that a caller closed stays closed and stays the caller's",
			setup:               []gateSetup{gateClosedBy(callerGate), peersOn(testBackendAddress, testBackendPeer)},
			wantOutcome:         reclaimed,
			wantStepsNotContain: []string{stepWaitingEndpointGateSettle, stepClosingEndpointBackendSockets, stepOpeningEndpointGate},
			wantEvents:          []string{"stop-etcd gate=" + callerGate},
			wantGate:            callerGate,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, node := endpointGateTestServer(t, tc.kubeVip, true, tc.setup...)
			progress := &fakeOperationProgress{}

			err := s.runEtcdDefrag(context.Background(), progress)

			assert.Equal(t, tc.wantErr, err != nil, "error: %v", err)
			result := decodeDefragResult(t, progress)
			assert.Equal(t, int32(tc.wantOutcome), result.Outcome)
			for _, want := range tc.wantMessage {
				assert.Contains(t, result.ErrorMessage, want)
			}
			if tc.wantSteps != nil {
				assert.Equal(t, tc.wantSteps, progress.steps)
			}
			assert.Subset(t, progress.steps, tc.wantStepsContain)
			for _, unwanted := range tc.wantStepsNotContain {
				assert.NotContains(t, progress.steps, unwanted)
			}
			assert.Equal(t, tc.wantEvents, node.events)
			assert.Equal(t, tc.wantGate, node.gateState())
			if tc.kubeVip {
				assert.True(t, staticPodManifestIsActive(t, s, defaultKubeVipManifestName), "kube-vip must be restored")
				assert.Contains(t, node.loopbackVIPs, testKubeVipAddress)
			}

			// A restart of the agent leaves the gate as the defragmentation left it.
			require.NoError(t, s.ReconcileInterruptedStaticPodParks(context.Background()))
			assert.Equal(t, tc.wantGate, node.gateState())
		})
	}
}

// etcdNeverHealthyAfterRestart fails each etcd status call after the first two,
// which are the preflight and the leadership check of a defragmentation.
func etcdNeverHealthyAfterRestart(_ *testing.T, s *NodeAgentServer, _ *endpointGateNode) {
	client := s.etcdClient.(*fakeEtcdMemberClient)
	healthy := client.statusFn
	client.statusFn = func(ctx context.Context, call int) (*clientv3.StatusResponse, error) {
		if call >= 3 {
			return nil, errors.New("connection refused")
		}
		return healthy(ctx, call)
	}
}

// KubeadmUpgradeApply restarts etcd and kube-apiserver of the node inside one
// command. It closes the gate for that command only and opens it itself, so a
// gate it closes names the RPC and not a park directory.
func TestKubeadmUpgradeApplyClosesTheControlPlaneEndpointGate(t *testing.T) {
	const (
		plan  = "kubeadm plan gate="
		apply = "kubeadm apply gate="
	)
	kubeadmFails := func(subcommand string) gateSetup {
		return func(_ *testing.T, _ *NodeAgentServer, n *endpointGateNode) {
			n.kubeadmErr = map[string]error{subcommand: errors.New(subcommand + " command failed")}
		}
	}
	etcdMembers := func(change func(*fakeEtcdMemberClient)) gateSetup {
		return func(_ *testing.T, s *NodeAgentServer, _ *endpointGateNode) {
			change(s.etcdClient.(*fakeEtcdMemberClient))
		}
	}
	// The local member is the second of the three.
	oneControlPlaneNode := etcdMembers(func(c *fakeEtcdMemberClient) { c.members = c.members[1:2] })
	// The apply runs under staticPodMutationMu when the agent has a gate, also on
	// the paths that leave the gate open.
	applyHoldsTheLock := func(want bool) gateSetup {
		return func(t *testing.T, s *NodeAgentServer, n *endpointGateNode) {
			n.duringApply = func() {
				held := !s.staticPodMutationMu.TryLock()
				if !held {
					s.staticPodMutationMu.Unlock()
				}
				assert.Equal(t, want, held, "staticPodMutationMu is held while kubeadm upgrade apply runs")
			}
		}
	}

	tests := []struct {
		name   string
		noGate bool
		setup  []gateSetup

		wantErr        []string // the call fails with codes.Internal when it is set
		wantEvents     []string
		wantGate       string
		wantNoGateWork bool // the backend interface and the etcd members are never read
	}{
		{
			name:       "the gate is open for the plan, closed with the backend sockets for the apply, and open when kubeadm returns",
			setup:      []gateSetup{peersOn(testBackendAddress, testBackendPeer, ""), applyHoldsTheLock(true)},
			wantEvents: []string{plan, closedBackendPeer + upgradeGate, apply + upgradeGate},
		},
		{
			name:       "an apply that fails opens the gate again",
			setup:      []gateSetup{kubeadmFails(kubeadmApplyCommand)},
			wantErr:    []string{"kubeadm upgrade apply v1.34.2 failed", "apply command failed"},
			wantEvents: []string{plan, apply + upgradeGate},
		},
		{
			name:           "a plan that fails closes no gate",
			setup:          []gateSetup{kubeadmFails(kubeadmPlanCommand)},
			wantErr:        []string{"kubeadm upgrade plan failed", "plan command failed"},
			wantEvents:     []string{plan},
			wantNoGateWork: true,
		},
		{
			name:  "a load balancer that still sends connections stops the call before the apply and the gate opens again",
			setup: []gateSetup{peersOn(testBackendAddress, "", testBackendPeer)},
			wantErr: []string{
				"kubeadm upgrade apply v1.34.2 failed: not started",
				"control plane endpoint backend socket quiet window failed on " + testBackendAddress,
			},
			wantEvents: []string{plan},
		},
		{
			name:       "a failed gate write stops the call before the apply with the gate open",
			setup:      []gateSetup{gateWriteFails},
			wantErr:    []string{"not started", "close control plane endpoint gate", "disk full"},
			wantEvents: []string{plan},
		},
		{
			name:       "a cluster with one control plane node keeps the gate open, because kubeadm reaches the cluster through the load balancer",
			setup:      []gateSetup{oneControlPlaneNode, applyHoldsTheLock(true)},
			wantEvents: []string{plan, apply},
		},
		{
			name:       "etcd members that cannot be listed keep the gate open",
			setup:      []gateSetup{etcdMembers(func(c *fakeEtcdMemberClient) { c.listErr = errors.New("context deadline exceeded") }), applyHoldsTheLock(true)},
			wantEvents: []string{plan, apply},
		},
		{
			name:       "a gate that a caller closed stays closed and stays the caller's, and no socket is closed again",
			setup:      []gateSetup{gateClosedBy(callerGate), peersOn(testBackendAddress, testBackendPeer)},
			wantEvents: []string{plan + callerGate, apply + callerGate},
			wantGate:   callerGate,
		},
		{
			name:       "a second call takes over a gate that the first call left closed, and opens it",
			setup:      []gateSetup{gateClosedBy(upgradeGate), peersOn(testBackendAddress, testBackendPeer, "")},
			wantEvents: []string{plan + upgradeGate, closedBackendPeer + upgradeGate, apply + upgradeGate},
		},
		{
			// A directory is not a gate file, and gateState reads it as an open gate.
			name: "a gate that cannot be opened fails the call after the apply",
			setup: []gateSetup{func(t *testing.T, _ *NodeAgentServer, n *endpointGateNode) {
				n.duringApply = func() {
					assert.NoError(t, os.Remove(n.gatePath))
					assert.NoError(t, os.MkdirAll(n.gatePath, 0o755))
				}
			}},
			wantErr:    []string{"this node did not return to the control plane endpoint", "open control plane endpoint gate"},
			wantEvents: []string{plan, apply + upgradeGate},
		},
		{
			name:           "with no gate flag the call is the plan and the apply, and a file at the gate path is left alone",
			noGate:         true,
			setup:          []gateSetup{gateClosedBy(callerGate), applyHoldsTheLock(false)},
			wantEvents:     []string{plan + callerGate, apply + callerGate},
			wantGate:       callerGate,
			wantNoGateWork: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, node := endpointGateTestServer(t, false, !tc.noGate, tc.setup...)
			etcd := &memberListCounter{etcdMemberClient: s.etcdClient}
			s.etcdClient = etcd

			response, err := s.KubeadmUpgradeApply(context.Background(), &pb.KubeadmUpgradeApplyRequest{TargetVersion: "1.34.2"})

			if len(tc.wantErr) == 0 {
				require.NoError(t, err)
				assert.Equal(t, pb.KubeadmUpgradeApplyResponse_OUTCOME_APPLIED, response.GetOutcome())
				assert.Equal(t, "plan output", response.GetPlanOutput())
				assert.Equal(t, "apply output", response.GetApplyOutput())
			} else {
				assert.Nil(t, response)
				assert.Equal(t, codes.Internal, status.Code(err))
			}
			for _, want := range tc.wantErr {
				require.ErrorContains(t, err, want)
			}
			assert.Equal(t, tc.wantEvents, node.events)
			assert.Equal(t, tc.wantGate, node.gateState())
			if tc.wantNoGateWork {
				assert.Zero(t, node.backendQueries, "the backend interface is never read")
				assert.Zero(t, etcd.calls, "the etcd members are never listed")
			}
			if assert.True(t, s.staticPodMutationMu.TryLock(), "staticPodMutationMu is free when the call returns") {
				s.staticPodMutationMu.Unlock()
			}
		})
	}
}

// A caller sends a second call when the first one outlives its deadline. The
// apply of the first call restarts the local etcd, so the second call cannot
// list the members while the first one runs. It must wait for the first call,
// and not start a second kubeadm upgrade apply next to it.
func TestKubeadmUpgradeApplyWaitsForACallThatIsRunning(t *testing.T) {
	s, node := endpointGateTestServer(t, false, true)
	etcd := s.etcdClient.(*fakeEtcdMemberClient)

	var applies, overlaps atomic.Int32
	var firstIsRunning atomic.Bool
	firstIsInApply, firstMayReturn := make(chan struct{}), make(chan struct{})
	node.duringApply = func() {
		if applies.Add(1) > 1 {
			if firstIsRunning.Load() {
				overlaps.Add(1)
			}
			return
		}
		firstIsRunning.Store(true)
		etcd.listErr = errors.New("connection refused")
		close(firstIsInApply)
		<-firstMayReturn
		etcd.listErr = nil
		firstIsRunning.Store(false)
	}
	results := make(chan error, 2)
	call := func() {
		_, err := s.KubeadmUpgradeApply(context.Background(), &pb.KubeadmUpgradeApplyRequest{TargetVersion: "1.34.2"})
		results <- err
	}

	go call()
	<-firstIsInApply
	go call()
	// The second call waits here for the first one. A call that does not wait
	// has run its own apply and returned by now.
	returned := 0
	select {
	case err := <-results:
		require.NoError(t, err)
		returned++
	case <-time.After(200 * time.Millisecond):
	}
	close(firstMayReturn)
	for ; returned < 2; returned++ {
		require.NoError(t, <-results)
	}

	assert.Zero(t, overlaps.Load(), "a second kubeadm upgrade apply started while the first one was running")
	assert.Equal(t, int32(2), applies.Load(), "each call runs its own apply")
	assert.Empty(t, node.gateState())
}

// memberListCounter counts the calls that list the etcd members.
type memberListCounter struct {
	etcdMemberClient
	calls int
}

func (c *memberListCounter) MemberList(ctx context.Context, opts ...clientv3.OpOption) (*clientv3.MemberListResponse, error) {
	c.calls++
	return c.etcdMemberClient.MemberList(ctx, opts...)
}

// The repair of stale state at startup. It opens a gate under the rule that
// decides which parked manifests it puts back: only what the defragmentation
// owes. It closes no socket, so no case expects an event.
func TestReconcileInterruptedStaticPodParksOpensAStaleControlPlaneEndpointGate(t *testing.T) {
	runGateCases(t, []gateCase{
		{
			name: "a gate closed by an interrupted defragmentation is opened and kube-apiserver is put back",
			setup: []gateSetup{parkedIn(defragGate, defaultKubeAPIServerManifestName), gateClosedBy(defragGate), func(_ *testing.T, s *NodeAgentServer, _ *endpointGateNode) {
				s.NodeStatus.NodeAgentOperations = runningEtcdDefragRecord()
			}},
		},
		{name: "a gate closed by an interrupted defragmentation is opened when no manifest is parked", setup: []gateSetup{gateClosedBy(defragGate)}},
		{
			name:    "both: kube-vip parked by an interrupted defragmentation is put back and the gate is opened",
			kubeVip: true,
			setup:   []gateSetup{parkedIn(defragGate, defaultKubeAPIServerManifestName, defaultKubeVipManifestName), gateClosedBy(defragGate)},
		},
		{name: "a gate closed by an interrupted kubeadm upgrade apply is opened", setup: []gateSetup{gateClosedBy(upgradeGate)}},
		{name: "a gate closed by a graceful shutdown stays closed", setup: []gateSetup{gateClosedBy(callerGate)}, wantGate: callerGate},
		{
			name: "a gate handed to the caller by a defragmentation that gave up on the member stays closed",
			setup: []gateSetup{parkedIn(defragGate, defaultKubeAPIServerManifestName), gateClosedBy(defragGate), func(t *testing.T, s *NodeAgentServer, _ *endpointGateNode) {
				require.NoError(t, s.handOffParkedManifestsToCaller())
			}},
			wantGate:   callerGate,
			wantParked: []string{defaultKubeAPIServerManifestName},
		},
		{name: "a gate that an operator closed by hand stays closed", setup: []gateSetup{gateClosedBy(byHandGate)}, wantGate: byHandGate},
		{name: "no gate file is a clean start"},
		{
			name:     "kube-vip only: with no gate flag a file at the gate path is left alone",
			kubeVip:  true,
			noGate:   true,
			setup:    []gateSetup{parkedIn(defragGate, defaultKubeVipManifestName), gateClosedBy(defragGate)},
			wantGate: defragGate,
		},
	}, func(ctx context.Context, s *NodeAgentServer, _ nodeAgentOperationProgress) error {
		return s.ReconcileInterruptedStaticPodParks(ctx)
	})
}

// A defragmentation that gives up on the member hands the gate and the parked
// manifests to the caller together. When the gate cannot name the caller, the
// manifests stay with the defragmentation too. The next start of the agent then
// settles both, and it does not open the gate over manifests that a caller holds.
func TestRunEtcdDefragKeepsTheGateAndTheManifestsWithOneOwner(t *testing.T) {
	// The gate closes for the defragmentation, and its file cannot be written
	// again from the moment the member is down.
	gateWriteFailsOnceTheMemberIsDown := func(t *testing.T, s *NodeAgentServer, n *endpointGateNode) {
		etcdNeverHealthyAfterRestart(t, s, n)
		client := s.etcdClient.(*fakeEtcdMemberClient)
		unhealthy := client.statusFn
		client.statusFn = func(ctx context.Context, call int) (*clientv3.StatusResponse, error) {
			if call >= 3 {
				gateWriteFails(t, s, n)
			}
			return unhealthy(ctx, call)
		}
	}
	s, node := endpointGateTestServer(t, false, true, gateWriteFailsOnceTheMemberIsDown)
	progress := &fakeOperationProgress{}

	err := s.runEtcdDefrag(context.Background(), progress)

	require.Error(t, err)
	result := decodeDefragResult(t, progress)
	assert.Equal(t, int32(pb.GetEtcdDefragStatusResponse_OUTCOME_FAILED_NOT_RESTORED), result.Outcome)
	assert.Contains(t, result.ErrorMessage, "hand the control plane endpoint gate to the caller")
	assert.Contains(t, result.ErrorMessage, "disk full")
	assert.Equal(t, []string{"stop-etcd gate=" + defragGate}, node.events)
	assert.Equal(t, defragGate, node.gateState(), "the gate stays with the defragmentation")
	assert.True(t, manifestIsParkedIn(t, s, defaultEtcdDefragParkDir, defaultKubeAPIServerManifestName), "kube-apiserver stays with the defragmentation")
	assert.False(t, manifestIsParkedIn(t, s, defaultStaticPodBackupDir, defaultKubeAPIServerManifestName), "kube-apiserver must not move to the caller")

	require.NoError(t, s.ReconcileInterruptedStaticPodParks(context.Background()))
	assert.Empty(t, node.gateState(), "the next start opens the gate that the defragmentation owes")
	assert.True(t, staticPodManifestIsActive(t, s, defaultKubeAPIServerManifestName), "the next start puts kube-apiserver back before it opens the gate")
	assert.False(t, manifestIsParkedIn(t, s, defaultStaticPodBackupDir, defaultKubeAPIServerManifestName), "no caller holds kube-apiserver behind an open gate")
}

// Who may take a closed gate over. The caller's hold is the stronger one: it
// keeps the node out of service until a caller asks for it back.
func TestCloseControlPlaneEndpointGateOwnership(t *testing.T) {
	tests := []struct {
		name       string
		existing   string // the owner of a gate that is closed already
		parkDir    string
		wantClosed bool
		wantGate   string
	}{
		{name: "a caller closes an open gate", parkDir: callerGate, wantClosed: true, wantGate: callerGate},
		{name: "a caller closes its own gate again", existing: callerGate, parkDir: callerGate, wantClosed: true, wantGate: callerGate},
		{name: "a caller takes over a gate that the defragmentation left closed", existing: defragGate, parkDir: callerGate, wantClosed: true, wantGate: callerGate},
		{name: "the defragmentation closes an open gate", parkDir: defragGate, wantClosed: true, wantGate: defragGate},
		{name: "the defragmentation closes its own gate again", existing: defragGate, parkDir: defragGate, wantClosed: true, wantGate: defragGate},
		{name: "the defragmentation leaves a gate that a caller closed", existing: callerGate, parkDir: defragGate, wantGate: callerGate},
		{name: "the defragmentation leaves a gate that an operator closed by hand", existing: byHandGate, parkDir: defragGate, wantGate: byHandGate},
		{name: "the upgrade closes an open gate", parkDir: upgradeGate, wantClosed: true, wantGate: upgradeGate},
		{name: "the upgrade closes its own gate again", existing: upgradeGate, parkDir: upgradeGate, wantClosed: true, wantGate: upgradeGate},
		{name: "the upgrade leaves a gate that a caller closed", existing: callerGate, parkDir: upgradeGate, wantGate: callerGate},
		{name: "the upgrade leaves a gate that an operator closed by hand", existing: byHandGate, parkDir: upgradeGate, wantGate: byHandGate},
		{name: "the upgrade takes over a gate that an interrupted defragmentation left closed", existing: defragGate, parkDir: upgradeGate, wantClosed: true, wantGate: upgradeGate},
		{name: "the defragmentation takes over a gate that an interrupted upgrade left closed", existing: upgradeGate, parkDir: defragGate, wantClosed: true, wantGate: defragGate},
		{name: "a caller takes over a gate that the upgrade left closed", existing: upgradeGate, parkDir: callerGate, wantClosed: true, wantGate: callerGate},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, node := endpointGateTestServer(t, false, true)
			if tc.existing != "" {
				gateClosedBy(tc.existing)(t, s, node)
			}

			closed, err := s.closeControlPlaneEndpointGate(tc.parkDir)

			require.NoError(t, err)
			assert.Equal(t, tc.wantClosed, closed)
			assert.Equal(t, tc.wantGate, node.gateState())
			if entries, err := os.ReadDir(filepath.Dir(node.gatePath)); err == nil {
				for _, entry := range entries {
					assert.Equal(t, filepath.Base(node.gatePath), entry.Name(), "the staged file must not stay behind")
				}
			}
			if tc.wantClosed {
				assertPathMode(t, node.gatePath, 0o644)
			}
		})
	}
}

// The agent writes the gate file as root. A name in the folder of the gate that
// another user could have put there must not decide where that write lands.
func TestCloseControlPlaneEndpointGateDoesNotWriteThroughALink(t *testing.T) {
	tests := []struct {
		name string
		link string // where the link is, as a suffix of the gate path
	}{
		{name: "a link at the name the gate file was once staged under", link: ".tmp"},
		{name: "a link at the gate path"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, node := endpointGateTestServer(t, false, true)
			target := filepath.Join(t.TempDir(), "file-of-root")
			require.NoError(t, os.WriteFile(target, []byte("untouched\n"), 0o600))
			require.NoError(t, os.MkdirAll(filepath.Dir(node.gatePath), 0o755))
			require.NoError(t, os.Symlink(target, node.gatePath+tc.link))

			closed, err := s.closeControlPlaneEndpointGate(callerGate)

			require.NoError(t, err)
			assert.True(t, closed)
			content, err := os.ReadFile(target)
			require.NoError(t, err)
			assert.Equal(t, "untouched\n", string(content), "the write must not go through the link")
			info, err := os.Lstat(node.gatePath)
			require.NoError(t, err)
			assert.True(t, info.Mode().IsRegular(), "the gate file must be a file of the agent, not the link: %s", info.Mode())
			assert.Equal(t, callerGate, node.gateState())
			assertPathMode(t, node.gatePath, 0o644)
		})
	}
}

func TestResolveEndpointBackendAddress(t *testing.T) {
	tests := []struct {
		name      string
		output    string
		runErr    error
		want      string
		wantError string
	}{
		{name: "one address with a prefix length", output: testBackendOutput, want: testBackendAddress},
		{
			name:   "one address of a point-to-point interface, printed with no prefix length",
			output: "3: eth0    inet 198.51.100.10 peer 198.51.100.1/32 scope global eth0\n",
			want:   testBackendAddress,
		},
		{name: "no address", output: "\n", wantError: "no global IPv4 address on eth0"},
		{
			name:      "two addresses",
			output:    testBackendOutput + "2: eth0    inet 198.51.100.11/24 scope global secondary eth0\n",
			wantError: "multiple global IPv4 addresses on eth0: 198.51.100.10, 198.51.100.11",
		},
		{
			name:      "an IPv6 address is not a backend address",
			output:    "2: eth0    inet6 2001:db8::10/64 scope global \n",
			wantError: "no global IPv4 address on eth0",
		},
		{
			name:      "a command that fails",
			output:    `Device "eth0" does not exist.`,
			runErr:    errors.New("exit status 1"),
			wantError: `ip addr show dev eth0: exit status 1: Device "eth0" does not exist.`,
		},
		{
			name:      "an address that does not parse",
			output:    "2: eth0    inet not-an-address scope global eth0\n",
			wantError: `parse interface address "not-an-address"`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveEndpointBackendAddress(&MockRunner{Output: []byte(tc.output), Err: tc.runErr}, "eth0")

			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
