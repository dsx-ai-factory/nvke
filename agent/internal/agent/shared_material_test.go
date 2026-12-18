// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/dsx-ai-factory/nvke/agent/internal/material"
	"github.com/dsx-ai-factory/nvke/agent/internal/material/materialtest"
	"github.com/dsx-ai-factory/nvke/agent/internal/pkidir"
	"github.com/dsx-ai-factory/nvke/agent/internal/sealing"
	pb "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"
	nvkeutils "github.com/dsx-ai-factory/nvke/agent/pkg/utils"
)

// commandRecorder is a CommandRunner and a ContextCommandRunner that records
// each command and runs none. Its context runner prints joinCommand for
// "kubeadm token create --print-join-command", or fails with fail.
type commandRecorder struct {
	joinCommand string
	fail        string

	mu    sync.Mutex
	calls [][]string
}

func (r *commandRecorder) record(name string, args []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, append([]string{name}, args...))
}

func (r *commandRecorder) Run(name string, args []string, _ *nvkeutils.CommandOptions) ([]byte, error) {
	r.record(name, args)
	return nil, nil
}

func (r *commandRecorder) RunSplitOutput(name string, args []string, _ *nvkeutils.CommandOptions) (nvkeutils.CommandOutput, error) {
	r.record(name, args)
	return nvkeutils.CommandOutput{}, nil
}

func (r *commandRecorder) RunDetached(name string, args []string, _ *nvkeutils.CommandOptions) error {
	r.record(name, args)
	return nil
}

func (r *commandRecorder) RunContext(_ context.Context, name string, args []string, _ *nvkeutils.CommandOptions) (nvkeutils.CommandOutput, error) {
	r.record(name, args)
	if r.fail != "" {
		return nvkeutils.CommandOutput{Stderr: []byte(r.fail)}, errors.New("exit status 1")
	}
	return nvkeutils.CommandOutput{Stdout: []byte(r.joinCommand + "\n")}, nil
}

// Calls returns each command run, name first.
func (r *commandRecorder) Calls() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

// newRelayTestServer returns an unclaimed node with empty PKI and a command recorder.
func newRelayTestServer(t *testing.T) (*NodeAgentServer, *commandRecorder) {
	t.Helper()
	commands := &commandRecorder{}
	server := newKubeadmFileTestServer(t)
	server.Runner = commands
	server.contextRunner = commands
	server.NodeStatus = &NodeStatus{}
	return server, commands
}

// newSourceServer returns a node whose PKI directory clusterID claimed and
// that holds bundle, as init leaves the first control-plane node.
func newSourceServer(t *testing.T, bundle material.Bundle, clusterID string) *NodeAgentServer {
	t.Helper()
	server, _ := newRelayTestServer(t)
	claim(t, server, clusterID)
	require.NoError(t, server.sharedMaterialStore().Write(&bundle))
	return server
}

// claim claims s's PKI directory for clusterID, as init or an install does.
// An empty clusterID leaves the directory unclaimed.
func claim(t *testing.T, s *NodeAgentServer, clusterID string) {
	t.Helper()
	if clusterID != "" {
		require.NoError(t, pkidir.Claim(s.pkiDir(), clusterID))
	}
}

// owner returns the cluster that claimed s's PKI directory, or "".
func owner(t *testing.T, s *NodeAgentServer) string {
	t.Helper()
	got, err := pkidir.Owner(s.pkiDir())
	require.NoError(t, err)
	return got
}

// blockClaim makes every claim of s's PKI directory fail with an I/O error,
// by putting a directory where the marker goes. It returns the undo.
func blockClaim(t *testing.T, s *NodeAgentServer) func() {
	t.Helper()
	marker := filepath.Join(s.pkiDir(), pkidir.MarkerFile)
	require.NoError(t, os.MkdirAll(marker, 0o755))
	return func() { require.NoError(t, os.Remove(marker)) }
}

// relayTo runs BeginSharedMaterialReceive on joiner, ExportSharedMaterial on
// source and returns the install request, as the controller builds it.
func relayTo(
	t *testing.T,
	source, joiner *NodeAgentServer,
	clusterID string,
) *pb.InstallSharedMaterialRequest {
	t.Helper()
	ctx := context.Background()
	begin, err := joiner.BeginSharedMaterialReceive(ctx, &pb.BeginSharedMaterialReceiveRequest{ClusterId: clusterID})
	require.NoError(t, err)
	export, err := source.ExportSharedMaterial(ctx, &pb.ExportSharedMaterialRequest{
		Recipient: begin.GetRecipient(), ClusterId: clusterID,
	})
	require.NoError(t, err)
	return &pb.InstallSharedMaterialRequest{Sealed: export.GetSealed(), ClusterId: clusterID}
}

// relayInstall relays source's material to joiner for clusterID and installs
// it.
func relayInstall(t *testing.T, source, joiner *NodeAgentServer, clusterID string) error {
	t.Helper()
	install := relayTo(t, source, joiner, clusterID)
	_, err := joiner.InstallSharedMaterial(context.Background(), install)
	return err
}

func readPKIDir(t *testing.T, s *NodeAgentServer) material.Bundle {
	t.Helper()
	bundle, err := s.sharedMaterialStore().Read()
	require.NoError(t, err)
	return bundle
}

func TestSharedMaterialRelayEndToEnd(t *testing.T) {
	clusterID := uuid.NewString()
	bundle := materialtest.NewBundle(t, "")
	source := newSourceServer(t, bundle, clusterID)
	joiner, joinerCommands := newRelayTestServer(t)
	sourceCommands, ok := source.Runner.(*commandRecorder)
	require.True(t, ok)

	require.NoError(t, relayInstall(t, source, joiner, clusterID))

	assert.Equal(t, bundle, readPKIDir(t, joiner))
	assert.Equal(t, clusterID, owner(t, joiner), "a successful install claims the PKI directory")
	assert.Empty(t, sourceCommands.Calls(), "no relay request runs a command, kubeadm included")
	assert.Empty(t, joinerCommands.Calls(), "no relay request runs a command, kubeadm included")
}

// An external PKI's intermediate CA reaches the joiner with its chain.
func TestSharedMaterialRelayCarriesACertificateChain(t *testing.T) {
	clusterID := uuid.NewString()
	bundle := materialtest.NewBundle(t, "")
	materialtest.WithIntermediateCA(t, &bundle)
	source := newSourceServer(t, bundle, clusterID)
	joiner, _ := newRelayTestServer(t)

	require.NoError(t, relayInstall(t, source, joiner, clusterID))

	assert.Equal(t, bundle.CACert, readPKIDir(t, joiner).CACert)
}

// A retry after a lost response is a new relay attempt that finds the
// material on disk: the same material succeeds, and different material fails
// and changes nothing.
func TestInstallSharedMaterialRetryAfterLostResponse(t *testing.T) {
	clusterID := uuid.NewString()
	bundle := materialtest.NewBundle(t, "")
	source := newSourceServer(t, bundle, clusterID)
	diverged := newSourceServer(t, materialtest.NewBundle(t, ""), clusterID)
	joiner, _ := newRelayTestServer(t)
	require.NoError(t, relayInstall(t, source, joiner, clusterID))

	require.NoError(t, relayInstall(t, source, joiner, clusterID), "the material on disk is the same")

	err := relayInstall(t, diverged, joiner, clusterID)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "the material on disk differs: %v", err)
	assert.Equal(t, bundle, readPKIDir(t, joiner))
}

func TestInstallSharedMaterialDuringIsolatedJoin(t *testing.T) {
	clusterID := uuid.NewString()
	bundle := materialtest.NewBundle(t, "")
	source := newSourceServer(t, bundle, clusterID)
	diverged := newSourceServer(t, materialtest.NewBundle(t, ""), clusterID)
	joiner, _ := newRelayTestServer(t)
	joiner.NodeStatus.NodeAgentOperations = map[string]NodeAgentOperation{
		"join": {Type: joinControlPlaneOperation},
	}
	joiner.activeOperations = map[string]struct{}{"join": {}}
	assert.Equal(t, codes.FailedPrecondition, status.Code(relayInstall(t, source, joiner, clusterID)))
	assert.Empty(t, owner(t, joiner))

	delete(joiner.activeOperations, "join")
	require.NoError(t, relayInstall(t, source, joiner, clusterID))
	joiner.activeOperations["join"] = struct{}{}
	require.NoError(t, relayInstall(t, source, joiner, clusterID))
	assert.Equal(t, codes.FailedPrecondition, status.Code(relayInstall(t, diverged, joiner, clusterID)))
	assert.Equal(t, bundle, readPKIDir(t, joiner))
}

// Export serves only the cluster that claimed this node's PKI directory.
func TestExportSharedMaterialChecksTheClaim(t *testing.T) {
	tests := []struct {
		name    string
		claimed string
		want    codes.Code
	}{
		{name: "the claiming cluster", claimed: "requestCluster", want: codes.OK},
		{name: "another cluster", claimed: "other", want: codes.FailedPrecondition},
		{name: "no claim", want: codes.FailedPrecondition},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			requestCluster := uuid.NewString()
			claimed := map[string]string{"requestCluster": requestCluster, "other": uuid.NewString()}[tc.claimed]
			source := newSourceServer(t, materialtest.NewBundle(t, ""), claimed)
			joiner, _ := newRelayTestServer(t)
			begin, err := joiner.BeginSharedMaterialReceive(ctx, &pb.BeginSharedMaterialReceiveRequest{ClusterId: requestCluster})
			require.NoError(t, err)

			resp, err := source.ExportSharedMaterial(ctx, &pb.ExportSharedMaterialRequest{
				Recipient: begin.GetRecipient(), ClusterId: requestCluster,
			})

			assert.Equal(t, tc.want, status.Code(err), "error: %v", err)
			if tc.want != codes.OK {
				assert.Nil(t, resp)
			}
		})
	}
}

// claimTestInit runs an init whose kubeadm fails at once, so the goroutine it
// starts ends quickly.
func claimTestInit(t *testing.T, server *NodeAgentServer, relay bool, clusterID string) error {
	t.Helper()
	server.Runner = &failingInitRunner{}
	_, err := server.ExecuteKubeadmInit(context.Background(), &pb.KubeadmInitRequest{
		PodNetworkCidr:       "10.244.0.0/16",
		ControlPlaneEndpoint: "192.168.0.1:6443",
		NoCniInstall:         true,
		RelaySharedMaterial:  relay,
		ClusterId:            clusterID,
	})
	if err != nil {
		return err
	}
	require.Eventually(t, func() bool {
		server.mu.Lock()
		defer server.mu.Unlock()
		return server.NodeStatus.Status == ErrorStatus
	}, 10*time.Second, 10*time.Millisecond)
	return nil
}

func TestKubeadmInitClaimsThePKIDirectory(t *testing.T) {
	clusterID, otherID := uuid.NewString(), uuid.NewString()
	tests := []struct {
		name      string
		relay     bool
		clusterID string
		claimed   string
		noPersist bool
		noClaim   bool
		material  bool
		caOnly    bool
		wantCode  codes.Code
		wantOwner string
	}{
		{name: "relay init", relay: true, clusterID: clusterID, wantOwner: clusterID},
		{name: "relay init again", relay: true, clusterID: clusterID, claimed: clusterID, material: true, wantOwner: clusterID},
		{name: "legacy init", clusterID: clusterID},
		{name: "legacy init when the status isn't saved", clusterID: clusterID, noPersist: true},
		{name: "relay init when the status isn't saved", relay: true, clusterID: clusterID, noPersist: true, wantOwner: clusterID},
		{name: "relay init when the claim can't be saved", relay: true, clusterID: clusterID, noClaim: true, wantCode: codes.Internal},
		{name: "relay init without a cluster ID", relay: true, wantCode: codes.InvalidArgument},
		{name: "relay init with a cluster ID that isn't a UUID", relay: true, clusterID: "cluster-1", wantCode: codes.InvalidArgument},
		{
			name: "relay init on a node that another cluster claimed", relay: true, clusterID: clusterID, claimed: otherID,
			wantCode: codes.FailedPrecondition, wantOwner: otherID,
		},
		{
			name: "relay init on an unclaimed node that holds shared material", relay: true, clusterID: clusterID, material: true,
			wantCode: codes.FailedPrecondition,
		},
		{
			name: "relay init on an unclaimed node that holds only a CA pair", relay: true, clusterID: clusterID, caOnly: true,
			wantCode: codes.FailedPrecondition,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server, _ := newRelayTestServer(t)
			claim(t, server, tc.claimed)
			if tc.material || tc.caOnly {
				bundle := materialtest.NewBundle(t, "")
				require.NoError(t, server.sharedMaterialStore().Write(&bundle))
			}
			if tc.caOnly {
				store := server.sharedMaterialStore()
				for _, name := range material.FileNames() {
					if name != material.CACertFile && name != material.CAKeyFile {
						require.NoError(t, os.Remove(store.path(name)))
					}
				}
			}
			if tc.noPersist {
				server.Persister = &MockPersister{Errored: true}
			}
			if tc.noClaim {
				blockClaim(t, server)
			}
			phase := server.NodeStatus.Phase

			err := claimTestInit(t, server, tc.relay, tc.clusterID)

			assert.Equal(t, tc.wantCode, status.Code(err), "error: %v", err)
			if !tc.noClaim {
				assert.Equal(t, tc.wantOwner, owner(t, server))
			}
			server.mu.Lock()
			defer server.mu.Unlock()
			if tc.wantCode == codes.Internal {
				assert.Equal(t, phase, server.NodeStatus.Phase, "a failed init leaves the node status as it was")
			}
		})
	}
}

// Reset cleans the CNI files under RootPath, so these tests never touch the
// host's.
func TestKubeadmResetCleansCNIFilesUnderRootPath(t *testing.T) {
	server, _ := newRelayTestServer(t)
	server.Runner = &MockRunner{Runners: []runner{
		runForCommand("kubeadm", []string{"reset", "-f"}, func(string, []string, *nvkeutils.CommandOptions) ([]byte, error) {
			return nil, nil
		}),
	}}
	ovn := filepath.Join(server.RootPath, "/var/lib/openvswitch/ovnnb_db.db")
	cni := filepath.Join(server.RootPath, "/etc/cni/net.d/10-ovn.conflist")
	for _, f := range []string{ovn, cni} {
		require.NoError(t, os.MkdirAll(filepath.Dir(f), 0o755))
		require.NoError(t, os.WriteFile(f, nil, 0o600))
	}

	_, err := server.ExecuteKubeadmReset(context.Background(), &pb.KubeadmResetRequest{})

	require.NoError(t, err)
	assert.NoFileExists(t, ovn)
	assert.NoFileExists(t, cni)
}

// The claim lives in the PKI directory, so a restarted agent keeps serving
// its cluster, and only its cluster, whatever state.json holds.
func TestClaimSurvivesAnAgentRestart(t *testing.T) {
	tests := []struct {
		name string
		// rewrite changes state.json after the install.
		rewrite func(t *testing.T, s *NodeAgentServer, before NodeStatus)
	}{
		{name: "a restart", rewrite: func(*testing.T, *NodeAgentServer, NodeStatus) {}},
		{
			name: "a status snapshot from before the install persisted after it",
			rewrite: func(_ *testing.T, s *NodeAgentServer, before NodeStatus) {
				s.flushStatus(&before)
			},
		},
		{
			name: "an older agent rewrote state.json",
			rewrite: func(t *testing.T, s *NodeAgentServer, _ NodeStatus) {
				persister, ok := s.Persister.(*JSONFilePersister)
				require.True(t, ok)
				require.NoError(t, os.WriteFile(persister.Path, []byte(`{"role":"controlplane"}`), 0o644))
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clusterID := uuid.NewString()
			source := newSourceServer(t, materialtest.NewBundle(t, ""), clusterID)
			joiner, _ := newRelayTestServer(t)
			persister := &JSONFilePersister{Path: filepath.Join(t.TempDir(), "state.json")}
			joiner.Persister = persister
			require.NoError(t, persister.Persist(joiner.NodeStatus))
			before := cloneNodeStatus(joiner.NodeStatus)
			require.NoError(t, relayInstall(t, source, joiner, clusterID))
			tc.rewrite(t, joiner, before)

			restarted, _ := newRelayTestServer(t)
			restarted.RootPath = joiner.RootPath
			state, err := persister.LoadFromStateFile()
			require.NoError(t, err)
			restarted.NodeStatus = state

			assert.Equal(t, clusterID, owner(t, restarted))
			next, _ := newRelayTestServer(t)
			require.NoError(t, relayInstall(t, restarted, next, clusterID), "the restarted node exports for its cluster")
			requestCluster := uuid.NewString()
			_, err = restarted.ExportSharedMaterial(context.Background(), &pb.ExportSharedMaterialRequest{ClusterId: requestCluster})
			assert.Equal(t, codes.FailedPrecondition, status.Code(err), "and for no other: %v", err)
		})
	}
}

// A node that one cluster claimed refuses another cluster's material and
// keeps its own.
func TestInstallSharedMaterialForAnotherClusterOnAClaimedNodeFails(t *testing.T) {
	clusterID, otherID := uuid.NewString(), uuid.NewString()
	bundle := materialtest.NewBundle(t, "")
	joiner, _ := newRelayTestServer(t)
	require.NoError(t, relayInstall(t, newSourceServer(t, bundle, clusterID), joiner, clusterID))
	other := newSourceServer(t, materialtest.NewBundle(t, ""), otherID)

	err := relayInstall(t, other, joiner, otherID)

	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "error: %v", err)
	assert.Equal(t, clusterID, owner(t, joiner))
	assert.Equal(t, bundle, readPKIDir(t, joiner))
}

// The claim alone refuses another cluster's material on a node that holds
// none.
func TestInstallSharedMaterialOnANodeClaimedByAnotherClusterWritesNothing(t *testing.T) {
	claimed, otherID := uuid.NewString(), uuid.NewString()
	joiner, _ := newRelayTestServer(t)
	claim(t, joiner, claimed)
	other := newSourceServer(t, materialtest.NewBundle(t, ""), otherID)

	err := relayInstall(t, other, joiner, otherID)

	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "error: %v", err)
	assert.Equal(t, claimed, owner(t, joiner))
	assertNoSharedMaterial(t, joiner)
}

// assertNoSharedMaterial checks that none of the shared-material files is on disk.
func assertNoSharedMaterial(t *testing.T, s *NodeAgentServer) {
	t.Helper()
	store := s.sharedMaterialStore()
	for _, name := range material.FileNames() {
		_, err := os.Lstat(store.path(name))
		assert.ErrorIs(t, err, os.ErrNotExist, "%s is written", name)
	}
}

// An install that names a cluster other than the one BeginSharedMaterialReceive
// recorded fails and claims nothing, so the right cluster's install still
// succeeds.
func TestMisroutedInstallClaimsNothing(t *testing.T) {
	ctx := context.Background()
	clusterID, otherID := uuid.NewString(), uuid.NewString()
	bundle := materialtest.NewBundle(t, "")
	other := newSourceServer(t, materialtest.NewBundle(t, ""), otherID)
	joiner, _ := newRelayTestServer(t)
	_, err := joiner.BeginSharedMaterialReceive(ctx, &pb.BeginSharedMaterialReceiveRequest{ClusterId: clusterID})
	require.NoError(t, err)
	begin, err := joiner.BeginSharedMaterialReceive(ctx, &pb.BeginSharedMaterialReceiveRequest{ClusterId: clusterID})
	require.NoError(t, err)
	export, err := other.ExportSharedMaterial(ctx, &pb.ExportSharedMaterialRequest{Recipient: begin.GetRecipient(), ClusterId: otherID})
	require.NoError(t, err)

	_, err = joiner.InstallSharedMaterial(ctx, &pb.InstallSharedMaterialRequest{Sealed: export.GetSealed(), ClusterId: otherID})

	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "error: %v", err)
	assert.Empty(t, owner(t, joiner))
	assertNoSharedMaterial(t, joiner)
	require.NoError(t, relayInstall(t, newSourceServer(t, bundle, clusterID), joiner, clusterID))
	assert.Equal(t, clusterID, owner(t, joiner))
}

// An install whose claim can't be saved fails before it writes anything, and
// the controller's next relay attempt claims the node and installs.
func TestInstallSharedMaterialFailsWhenTheClaimIsNotSaved(t *testing.T) {
	clusterID := uuid.NewString()
	bundle := materialtest.NewBundle(t, "")
	source := newSourceServer(t, bundle, clusterID)
	joiner, _ := newRelayTestServer(t)
	unblock := blockClaim(t, joiner)

	err := relayInstall(t, source, joiner, clusterID)

	assert.Equal(t, codes.Internal, status.Code(err), "error: %v", err)
	assertNoSharedMaterial(t, joiner)

	unblock()
	require.NoError(t, relayInstall(t, source, joiner, clusterID))
	assert.Equal(t, clusterID, owner(t, joiner))
	assert.Equal(t, bundle, readPKIDir(t, joiner))
}

func TestSharedMaterialStatusCodes(t *testing.T) {
	ctx := context.Background()
	clusterID := uuid.NewString()
	bundle := materialtest.NewBundle(t, "")
	mismatched := bundle
	mismatched.CAKey = materialtest.NewBundle(t, "").CAKey

	tests := []struct {
		name string
		call func(t *testing.T) error
		want codes.Code
	}{
		{
			name: "begin without a cluster ID",
			call: func(t *testing.T) error {
				s, _ := newRelayTestServer(t)
				_, err := s.BeginSharedMaterialReceive(ctx, &pb.BeginSharedMaterialReceiveRequest{})
				return err
			},
			want: codes.InvalidArgument,
		},
		{
			name: "begin with the nil UUID as cluster ID",
			call: func(t *testing.T) error {
				s, _ := newRelayTestServer(t)
				_, err := s.BeginSharedMaterialReceive(ctx, &pb.BeginSharedMaterialReceiveRequest{ClusterId: uuid.Nil.String()})
				return err
			},
			want: codes.InvalidArgument,
		},
		{
			name: "export to a recipient with an attestation",
			call: func(t *testing.T) error {
				return exportWith(t, bundle, func(r *pb.SharedMaterialRecipient) { r.Attestation = []byte("quote") })
			},
			want: codes.InvalidArgument,
		},
		{
			name: "export to a recipient whose key isn't an MLKEM1024-P384 key",
			call: func(t *testing.T) error {
				return exportWith(t, bundle, func(r *pb.SharedMaterialRecipient) { r.PublicKey = []byte("not a key") })
			},
			want: codes.InvalidArgument,
		},
		{
			name: "export from a source whose key doesn't match its certificate",
			call: func(t *testing.T) error {
				return exportWith(t, mismatched, func(*pb.SharedMaterialRecipient) {})
			},
			want: codes.FailedPrecondition,
		},
		{
			name: "export from a claimed node without the material",
			call: func(t *testing.T) error {
				source, _ := newRelayTestServer(t)
				claim(t, source, clusterID)
				_, err := source.ExportSharedMaterial(ctx, &pb.ExportSharedMaterialRequest{ClusterId: clusterID})
				return err
			},
			want: codes.FailedPrecondition,
		},
		{
			name: "install with no pending key",
			call: func(t *testing.T) error {
				s, _ := newRelayTestServer(t)
				_, err := s.InstallSharedMaterial(ctx, &pb.InstallSharedMaterialRequest{
					Sealed: &pb.SealedSharedMaterial{Payload: []byte{1}}, ClusterId: clusterID,
				})
				return err
			},
			want: codes.Aborted,
		},
		{
			name: "install of a copy sealed to a replaced one-time key",
			call: func(t *testing.T) error {
				source := newSourceServer(t, bundle, clusterID)
				joiner, _ := newRelayTestServer(t)
				install := relayTo(t, source, joiner, clusterID)
				_, err := joiner.BeginSharedMaterialReceive(ctx, &pb.BeginSharedMaterialReceiveRequest{ClusterId: clusterID})
				require.NoError(t, err)
				_, err = joiner.InstallSharedMaterial(ctx, install)
				return err
			},
			want: codes.Aborted,
		},
		{
			name: "install of a corrupted sealed copy",
			call: func(t *testing.T) error {
				source := newSourceServer(t, bundle, clusterID)
				joiner, _ := newRelayTestServer(t)
				install := relayTo(t, source, joiner, clusterID)
				payload := install.GetSealed().GetPayload()
				payload[len(payload)/2] ^= 0x01
				_, err := joiner.InstallSharedMaterial(ctx, install)
				assert.Empty(t, owner(t, joiner), "a failed install claims nothing")
				assertNoSharedMaterial(t, joiner)
				return err
			},
			want: codes.Aborted,
		},
		{
			name: "install of a key that doesn't match its certificate",
			call: func(t *testing.T) error {
				return installSealed(t, mismatched)
			},
			want: codes.FailedPrecondition,
		},
		{
			name: "install of a chain whose first certificate doesn't match the key",
			call: func(t *testing.T) error {
				chain := materialtest.NewBundle(t, "")
				materialtest.WithIntermediateCA(t, &chain)
				chain.CAKey = bundle.CAKey
				return installSealed(t, chain)
			},
			want: codes.FailedPrecondition,
		},
		{
			name: "install of a malformed copy",
			call: func(t *testing.T) error {
				s, _ := newRelayTestServer(t)
				return installSealedPayload(t, s, []byte("{}"))
			},
			want: codes.FailedPrecondition,
		},
		{
			name: "install over part of the material",
			call: func(t *testing.T) error {
				s, _ := newRelayTestServer(t)
				path := filepath.Join(s.RootPath, kubeadmPKIDir, material.CACertFile)
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, bundle.CACert, 0o644))
				return installSealedOn(t, s, bundle)
			},
			want: codes.FailedPrecondition,
		},
		{
			name: "install without the sealed copy",
			call: func(t *testing.T) error {
				s, _ := newRelayTestServer(t)
				_, err := s.InstallSharedMaterial(ctx, &pb.InstallSharedMaterialRequest{ClusterId: clusterID})
				return err
			},
			want: codes.InvalidArgument,
		},
		{
			name: "join command from a worker",
			call: func(t *testing.T) error {
				s, _ := newRelayTestServer(t)
				s.NodeStatus.Role = WorkerRole
				_, err := s.GetKubeadmJoinCommand(ctx, &pb.GetKubeadmJoinCommandRequest{})
				return err
			},
			want: codes.FailedPrecondition,
		},
		{
			name: "join command when kubeadm fails",
			call: func(t *testing.T) error {
				s, kubeadm := newRelayTestServer(t)
				s.NodeStatus.Role = ControlPlaneRole
				kubeadm.fail = "failed to create token"
				_, err := s.GetKubeadmJoinCommand(ctx, &pb.GetKubeadmJoinCommandRequest{})
				return err
			},
			want: codes.Internal,
		},
		{
			name: "join command when kubeadm prints no join command",
			call: func(t *testing.T) error {
				s, _ := newRelayTestServer(t)
				s.NodeStatus.Role = ControlPlaneRole
				_, err := s.GetKubeadmJoinCommand(ctx, &pb.GetKubeadmJoinCommandRequest{})
				return err
			},
			want: codes.Internal,
		},
		{
			name: "export without a cluster ID",
			call: func(t *testing.T) error {
				source := newSourceServer(t, bundle, clusterID)
				_, err := source.ExportSharedMaterial(ctx, &pb.ExportSharedMaterialRequest{})
				return err
			},
			want: codes.InvalidArgument,
		},
		{
			name: "install when the PKI directory is a file",
			call: func(t *testing.T) error {
				s, _ := newRelayTestServer(t)
				pkiDir := filepath.Join(s.RootPath, kubeadmPKIDir)
				require.NoError(t, os.MkdirAll(filepath.Dir(pkiDir), 0o755))
				require.NoError(t, os.WriteFile(pkiDir, []byte("x"), 0o600))
				return installSealedOn(t, s, bundle)
			},
			want: codes.Internal,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.call(t)
			require.Error(t, err)
			assert.Equal(t, tc.want, status.Code(err), "error: %v", err)
		})
	}
}

// The controller sends an empty BeginSharedMaterialReceive to learn whether a
// node serves the relay. It fails with InvalidArgument, logged at info level,
// and changes nothing.
func TestBeginSharedMaterialReceiveWithAnEmptyRequest(t *testing.T) {
	ctx := context.Background()
	t.Run("on a fresh node", func(t *testing.T) {
		s, _ := newRelayTestServer(t)
		before := cloneNodeStatus(s.NodeStatus)
		var logs lockedBuffer
		previous := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
		t.Cleanup(func() { slog.SetDefault(previous) })

		_, err := s.BeginSharedMaterialReceive(ctx, &pb.BeginSharedMaterialReceiveRequest{})

		assert.Equal(t, codes.InvalidArgument, status.Code(err), "error: %v", err)
		assert.Contains(t, logs.String(), `level=INFO msg="BeginSharedMaterialReceive failed"`)
		assert.Equal(t, before, *s.NodeStatus)
		assert.Nil(t, s.relayInstaller, "no one-time key store is built")
		entries, err := os.ReadDir(s.RootPath)
		require.NoError(t, err)
		assert.Empty(t, entries, "no file is written")
	})
	t.Run("with a key pending for a join", func(t *testing.T) {
		clusterID := uuid.NewString()
		source := newSourceServer(t, materialtest.NewBundle(t, ""), clusterID)
		joiner, _ := newRelayTestServer(t)
		install := relayTo(t, source, joiner, clusterID)

		_, err := joiner.BeginSharedMaterialReceive(ctx, &pb.BeginSharedMaterialReceiveRequest{})

		assert.Equal(t, codes.InvalidArgument, status.Code(err), "error: %v", err)
		_, err = joiner.InstallSharedMaterial(ctx, install)
		assert.NoError(t, err, "the pending key still opens the copy")
	})
}

// exportWith makes a source node that holds bundle, begins a receive on a
// joiner, edits the recipient and exports to it.
func exportWith(t *testing.T, bundle material.Bundle, edit func(*pb.SharedMaterialRecipient)) error {
	t.Helper()
	ctx := context.Background()
	requestCluster := uuid.NewString()
	source := newSourceServer(t, bundle, requestCluster)
	joiner, _ := newRelayTestServer(t)
	begin, err := joiner.BeginSharedMaterialReceive(ctx, &pb.BeginSharedMaterialReceiveRequest{ClusterId: requestCluster})
	require.NoError(t, err)
	recipient := &pb.SharedMaterialRecipient{PublicKey: begin.GetRecipient().GetPublicKey()}
	edit(recipient)
	_, err = source.ExportSharedMaterial(ctx, &pb.ExportSharedMaterialRequest{Recipient: recipient, ClusterId: requestCluster})
	return err
}

// installSealed installs bundle on a new node.
func installSealed(t *testing.T, bundle material.Bundle) error {
	t.Helper()
	joiner, _ := newRelayTestServer(t)
	return installSealedOn(t, joiner, bundle)
}

// installSealedOn installs bundle on joiner, sealed for a new cluster.
func installSealedOn(t *testing.T, joiner *NodeAgentServer, bundle material.Bundle) error {
	t.Helper()
	payload, err := bundle.Marshal()
	require.NoError(t, err)
	return installSealedPayload(t, joiner, payload)
}

// installSealedPayload seals payload to a new one-time key on joiner and
// installs it, so a test can install bytes no source node would export.
func installSealedPayload(t *testing.T, joiner *NodeAgentServer, payload []byte) error {
	t.Helper()
	ctx := context.Background()
	requestCluster := uuid.NewString()
	begin, err := joiner.BeginSharedMaterialReceive(ctx, &pb.BeginSharedMaterialReceiveRequest{ClusterId: requestCluster})
	require.NoError(t, err)
	copied, err := sealing.NewHPKE().Seal(ctx, payload, sealing.Recipient{PublicKey: begin.GetRecipient().GetPublicKey()}, uuid.MustParse(requestCluster))
	require.NoError(t, err)
	_, err = joiner.InstallSharedMaterial(ctx, &pb.InstallSharedMaterialRequest{
		Sealed: &pb.SealedSharedMaterial{Payload: copied.Payload}, ClusterId: requestCluster,
	})
	return err
}

func TestGetKubeadmJoinCommand(t *testing.T) {
	const join = "kubeadm join 10.0.0.1:6443 --token abcdef.0123456789abcdef --discovery-token-ca-cert-hash sha256:00"
	s, kubeadm := newRelayTestServer(t)
	kubeadm.joinCommand = join
	s.NodeStatus.Role = ControlPlaneRole

	resp, err := s.GetKubeadmJoinCommand(context.Background(), &pb.GetKubeadmJoinCommandRequest{})

	require.NoError(t, err)
	assert.Equal(t, join, resp.GetJoinCommand())
	assert.Equal(t, [][]string{{"kubeadm", "token", "create", "--print-join-command"}}, kubeadm.Calls(),
		"only token create runs: no upload-certs")
}

// failingInitRunner records each kubeadm command and fails it, so a
// processKubeadmInit started by ExecuteKubeadmInit ends right after kubeadm.
type failingInitRunner struct {
	MockRunner
	mu    sync.Mutex
	calls [][]string
}

func (r *failingInitRunner) Run(name string, args []string, _ *nvkeutils.CommandOptions) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, append([]string{name}, args...))
	return nil, errors.New("exit status 1")
}

func (r *failingInitRunner) Calls() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

func TestExecuteKubeadmInitUploadCerts(t *testing.T) {
	tests := []struct {
		name       string
		initConfig string
		relay      bool
		wantUpload bool
	}{
		{name: "flags, legacy", wantUpload: true},
		{name: "flags, relay", relay: true},
		{name: "config, legacy", initConfig: "kind: InitConfiguration\n", wantUpload: true},
		{name: "config, relay", initConfig: "kind: InitConfiguration\n", relay: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runner := &failingInitRunner{}
			server := newKubeadmFileTestServer(t)
			server.Runner = runner
			server.initConfigPath = filepath.Join(server.RootPath, "kubeadm-init-config.yaml")
			server.NodeStatus = &NodeStatus{Status: NotReadyStatus}

			_, err := server.ExecuteKubeadmInit(context.Background(), &pb.KubeadmInitRequest{
				PodNetworkCidr:       "10.244.0.0/16",
				ControlPlaneEndpoint: "192.168.0.1:6443",
				InitConfig:           tc.initConfig,
				NoCniInstall:         true,
				RelaySharedMaterial:  tc.relay,
				ClusterId:            uuid.NewString(),
			})
			require.NoError(t, err)
			require.Eventually(t, func() bool {
				server.mu.Lock()
				defer server.mu.Unlock()
				return server.NodeStatus.Status == ErrorStatus
			}, 10*time.Second, 10*time.Millisecond)

			calls := runner.Calls()
			require.Len(t, calls, 1)
			require.Equal(t, []string{"kubeadm", "init"}, calls[0][:2])
			assert.Equal(t, tc.initConfig != "", slices.Contains(calls[0], "--config"))
			assert.Equal(t, tc.wantUpload, slices.Contains(calls[0], "--upload-certs"), "args: %v", calls[0])
		})
	}
}

func TestJoinAfterControllerResetDoesNotResetAgain(t *testing.T) {
	tests := []struct {
		name            string
		controllerReset bool
		wantCommands    []string
	}{
		{name: "the controller reset the node", controllerReset: true, wantCommands: []string{"join"}},
		{name: "the controller did not reset the node", wantCommands: []string{"reset", "join"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := newKubeadmFileTestServer(t)
			server.NodeStatus = &NodeStatus{Phase: JoinPhase, Role: ControlPlaneRole}
			joinFails := true
			var commands []string
			record := func(_ string, args []string, _ *nvkeutils.CommandOptions) ([]byte, error) {
				commands = append(commands, args[0])
				if args[0] == "join" && joinFails {
					return []byte("error execution phase preflight"), errors.New("exit status 1")
				}
				return []byte("ok"), nil
			}
			server.Runner = &MockRunner{Runners: []runner{
				runForCommand("kubeadm", []string{"reset", "-f"}, record),
				runForCommand("kubeadm", []string{"join", "10.0.0.1:6443"}, record),
			}}

			server.processKubeadmJoin([]string{"join", "10.0.0.1:6443"}, &pb.KubeadmJoinRequest{})
			require.Equal(t, joinFailedStatus, server.NodeStatus.KubeadmStatus)
			if tc.controllerReset {
				_, err := server.ExecuteKubeadmReset(context.Background(), &pb.KubeadmResetRequest{})
				require.NoError(t, err)
			}
			commands = nil
			joinFails = false

			server.processKubeadmJoin([]string{"join", "10.0.0.1:6443"}, &pb.KubeadmJoinRequest{})

			assert.Equal(t, tc.wantCommands, commands)
			assert.Equal(t, "join succeeded", server.NodeStatus.KubeadmStatus)
		})
	}
}

// lockedBuffer is a bytes.Buffer safe for concurrent writers.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestSharedMaterialNeverLogged runs the relay requests, failing ones included, with private keys that carry a sentinel. It captures slog in
// text and JSON, and logs each returned error the way the agent's gRPC audit
// interceptor does. No line may contain the sentinel or a key, raw or encoded.
func TestSharedMaterialNeverLogged(t *testing.T) {
	const sentinel = "SENTINEL-c0ffee-relay-key-material-7f3a9b"
	var logs lockedBuffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewMultiHandler(
		slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}),
		slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}),
	)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	ctx := context.Background()
	clusterID := uuid.NewString()
	bundle := materialtest.NewBundle(t, sentinel)
	other := materialtest.NewBundle(t, sentinel)
	var errs []error
	audit := func(method string, err error, wantFail bool) {
		t.Helper()
		if wantFail {
			require.Error(t, err, method)
		} else {
			require.NoError(t, err, method)
		}
		errs = append(errs, err)
		if err != nil {
			slog.Info("grpc request received", "method", method, "error", err.Error())
		}
	}

	source := newSourceServer(t, bundle, clusterID)
	diverged := newSourceServer(t, other, clusterID)
	joiner, _ := newRelayTestServer(t)

	// A successful relay, then a retry that finds different material.
	audit("InstallSharedMaterial", relayInstall(t, source, joiner, clusterID), false)
	audit("InstallSharedMaterial", relayInstall(t, diverged, joiner, clusterID), true)

	// A key that doesn't match its certificate, on a source and in a copy.
	mismatched := bundle
	mismatched.CAKey = other.CAKey
	fresh, _ := newRelayTestServer(t)
	audit("ExportSharedMaterial", exportWith(t, mismatched, func(*pb.SharedMaterialRecipient) {}), true)
	audit("InstallSharedMaterial", installSealedOn(t, fresh, mismatched), true)

	// A copy sealed to a key that a newer Begin replaced opens under no
	// pending key.
	fresh, _ = newRelayTestServer(t)
	install := relayTo(t, source, fresh, clusterID)
	_, err := fresh.BeginSharedMaterialReceive(ctx, &pb.BeginSharedMaterialReceiveRequest{ClusterId: clusterID})
	require.NoError(t, err)
	_, err = fresh.InstallSharedMaterial(ctx, install)
	audit("InstallSharedMaterial", err, true)

	// An export to a recipient that carries a sentinel.
	_, err = source.ExportSharedMaterial(ctx, &pb.ExportSharedMaterialRequest{
		Recipient: &pb.SharedMaterialRecipient{PublicKey: []byte(sentinel), Attestation: []byte(sentinel)},
		ClusterId: clusterID,
	})
	audit("ExportSharedMaterial", err, true)

	// A copy that opens but whose files are out of place.
	payload := []byte(`{"version":1,"files":[{"name":"ca.key","data":"` + strings.Repeat("A", 8) + `"}]}`)
	whole, err := bundle.Marshal()
	require.NoError(t, err)
	for _, p := range [][]byte{payload, whole[:len(whole)/2], append(whole, whole...)} {
		joiner, _ := newRelayTestServer(t)
		audit("InstallSharedMaterial", installSealedPayload(t, joiner, p), true)
	}

	output := logs.String()
	require.Contains(t, output, "InstallSharedMaterial failed", "slog was captured")
	for _, needle := range slices.Concat(materialtest.Needles(t, &bundle, sentinel), materialtest.Needles(t, &other, sentinel)) {
		assert.NotContains(t, output, needle)
		for _, err := range errs {
			if err != nil {
				assert.NotContains(t, err.Error(), needle)
			}
		}
	}
}

func TestContextCommandRunnerDefaultsToExec(t *testing.T) {
	assert.IsType(t, &nvkeutils.ExecRunner{}, (&NodeAgentServer{}).contextCommandRunner())
}
