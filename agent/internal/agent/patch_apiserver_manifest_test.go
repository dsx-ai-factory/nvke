// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	pb "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"
)

// baselinePatchManifest matches real kubeadm output: all flags live under
// container.command, with container.args absent.
const baselinePatchManifest = `apiVersion: v1
kind: Pod
metadata:
  name: kube-apiserver
  namespace: kube-system
spec:
  containers:
  - name: kube-apiserver
    image: registry.k8s.io/kube-apiserver:v1.30.0
    command:
    - kube-apiserver
    - --advertise-address=10.0.0.1
    - --allow-privileged=true
    volumeMounts:
    - mountPath: /etc/kubernetes/pki
      name: k8s-certs
      readOnly: true
  volumes:
  - hostPath:
      path: /etc/kubernetes/pki
      type: DirectoryOrCreate
    name: k8s-certs
`

// ── applySetFlag ─────────────────────────────────────────────────────────────

// Every fixture below carries flags on command, so applySetFlag reconciles in
// place there and never reaches its args fallback. That keeps the table focused
// on the token/split/bare-boolean forms, which is where the care is needed.
func TestApplySetFlagOnCommand(t *testing.T) {
	tests := []struct {
		name  string
		cmd   []string
		flag  string
		value string
		want  []string
	}{
		{
			name:  "add when absent",
			cmd:   []string{"kube-apiserver", "--allow-privileged=true"},
			flag:  "authentication-config",
			value: "/etc/kubernetes/oidc/auth.yaml",
			want:  []string{"kube-apiserver", "--allow-privileged=true", "--authentication-config=/etc/kubernetes/oidc/auth.yaml"},
		},
		{
			name:  "no-op when identical",
			cmd:   []string{"kube-apiserver", "--authentication-config=/x"},
			flag:  "authentication-config",
			value: "/x",
			want:  []string{"kube-apiserver", "--authentication-config=/x"},
		},
		{
			name:  "replace when value differs (token form)",
			cmd:   []string{"kube-apiserver", "--authentication-config=/old"},
			flag:  "authentication-config",
			value: "/new",
			want:  []string{"kube-apiserver", "--authentication-config=/new"},
		},
		{
			name:  "split form sets following value token",
			cmd:   []string{"kube-apiserver", "--authentication-config", "/old"},
			flag:  "authentication-config",
			value: "/new",
			want:  []string{"kube-apiserver", "--authentication-config", "/new"},
		},
		{
			name:  "bare boolean flag elsewhere is untouched",
			cmd:   []string{"kube-apiserver", "--profiling", "--allow-privileged=true"},
			flag:  "authentication-config",
			value: "/x",
			want:  []string{"kube-apiserver", "--profiling", "--allow-privileged=true", "--authentication-config=/x"},
		},
		{
			// Setting a bare boolean flag that is followed by another flag must
			// normalize the bare flag to token form, NOT overwrite the next flag.
			name:  "set bare boolean flag followed by another flag",
			cmd:   []string{"kube-apiserver", "--profiling", "--allow-privileged=true"},
			flag:  "profiling",
			value: "false",
			want:  []string{"kube-apiserver", "--profiling=false", "--allow-privileged=true"},
		},
		{
			name:  "set bare boolean flag at end normalizes to token form",
			cmd:   []string{"kube-apiserver", "--allow-privileged=true", "--profiling"},
			flag:  "profiling",
			value: "false",
			want:  []string{"kube-apiserver", "--allow-privileged=true", "--profiling=false"},
		},
		{
			name:  "idempotent re-run after add",
			cmd:   []string{"kube-apiserver", "--authentication-config=/x"},
			flag:  "authentication-config",
			value: "/x",
			want:  []string{"kube-apiserver", "--authentication-config=/x"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, args := applySetFlag(tc.cmd, nil, tc.flag, tc.value)
			assert.Equal(t, tc.want, got)
			assert.Empty(t, args, "command already carries flags, so nothing belongs in args")
			// Idempotency: applying again yields the same result.
			again, _ := applySetFlag(got, nil, tc.flag, tc.value)
			assert.Equal(t, tc.want, again)
		})
	}
}

// ── removeFlag ───────────────────────────────────────────────────────────────

func TestRemoveFlag(t *testing.T) {
	tests := []struct {
		name string
		cmd  []string
		flag string
		want []string
	}{
		{
			name: "token form",
			cmd:  []string{"kube-apiserver", "--authentication-config=/x", "--allow-privileged=true"},
			flag: "authentication-config",
			want: []string{"kube-apiserver", "--allow-privileged=true"},
		},
		{
			name: "split form drops flag and value token",
			cmd:  []string{"kube-apiserver", "--authentication-config", "/x", "--allow-privileged=true"},
			flag: "authentication-config",
			want: []string{"kube-apiserver", "--allow-privileged=true"},
		},
		{
			name: "absent is a no-op",
			cmd:  []string{"kube-apiserver", "--allow-privileged=true"},
			flag: "authentication-config",
			want: []string{"kube-apiserver", "--allow-privileged=true"},
		},
		{
			name: "multiple occurrences all removed",
			cmd:  []string{"kube-apiserver", "--foo=1", "--foo=2", "--foo", "3", "--bar=9"},
			flag: "foo",
			want: []string{"kube-apiserver", "--bar=9"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := removeFlag(tc.cmd, tc.flag)
			assert.Equal(t, tc.want, got)
			// Idempotency.
			assert.Equal(t, tc.want, removeFlag(got, tc.flag))
		})
	}
}

// ── applyFlagOps ─────────────────────────────────────────────────────────────

func apiserverCommand(t *testing.T, manifestJSON []byte) []string {
	t.Helper()
	var doc map[string]interface{}
	require.NoError(t, json.Unmarshal(manifestJSON, &doc))
	container, err := findContainerMap(doc, kubeAPIServerContainerName)
	require.NoError(t, err)
	cmd, err := toStringSlice(container["command"])
	require.NoError(t, err)
	return cmd
}

func TestApplyFlagOps_MultiOpOrdering(t *testing.T) {
	manifest := []byte(`{"apiVersion":"v1","kind":"Pod","spec":{"containers":[{"name":"kube-apiserver","command":["kube-apiserver","--foo=1"]}]}}`)
	ops := []*pb.FlagOp{
		{Op: &pb.FlagOp_Set{Set: &pb.SetFlag{Name: "foo", Value: "2"}}},
		{Op: &pb.FlagOp_Set{Set: &pb.SetFlag{Name: "bar", Value: "3"}}},
	}
	out, err := applyFlagOps(manifest, kubeAPIServerContainerName, ops)
	require.NoError(t, err)
	assert.Equal(t, []string{"kube-apiserver", "--foo=2", "--bar=3"}, apiserverCommand(t, out))
}

func TestApplyFlagOps_SetThenRemove(t *testing.T) {
	manifest := []byte(`{"apiVersion":"v1","kind":"Pod","spec":{"containers":[{"name":"kube-apiserver","command":["kube-apiserver"]}]}}`)
	ops := []*pb.FlagOp{
		{Op: &pb.FlagOp_Set{Set: &pb.SetFlag{Name: "baz", Value: "1"}}},
		{Op: &pb.FlagOp_Remove{Remove: &pb.RemoveFlag{Name: "baz"}}},
	}
	out, err := applyFlagOps(manifest, kubeAPIServerContainerName, ops)
	require.NoError(t, err)
	assert.Equal(t, []string{"kube-apiserver"}, apiserverCommand(t, out))
}

func TestApplyFlagOps_PrefersExistingLocationInArgs(t *testing.T) {
	// The flag already lives in args (split-shape manifest); ensure the Set
	// reconciles it there rather than duplicating into command.
	manifest := []byte(`{"apiVersion":"v1","kind":"Pod","spec":{"containers":[{"name":"kube-apiserver","command":["kube-apiserver"],"args":["--foo=1"]}]}}`)
	ops := []*pb.FlagOp{{Op: &pb.FlagOp_Set{Set: &pb.SetFlag{Name: "foo", Value: "2"}}}}
	out, err := applyFlagOps(manifest, kubeAPIServerContainerName, ops)
	require.NoError(t, err)

	var doc map[string]interface{}
	require.NoError(t, json.Unmarshal(out, &doc))
	container, err := findContainerMap(doc, kubeAPIServerContainerName)
	require.NoError(t, err)
	args, err := toStringSlice(container["args"])
	require.NoError(t, err)
	assert.Equal(t, []string{"--foo=2"}, args)
	assert.Equal(t, []string{"kube-apiserver"}, apiserverCommand(t, out))
}

func TestApplyFlagOps_PreservesUnknownFields(t *testing.T) {
	// A field the vendored corev1 types do not model must survive the map
	// round-trip untouched.
	manifest := []byte(`{"apiVersion":"v1","kind":"Pod","spec":{"customUnknownField":"keepme","containers":[{"name":"kube-apiserver","command":["kube-apiserver"]}]}}`)
	ops := []*pb.FlagOp{{Op: &pb.FlagOp_Set{Set: &pb.SetFlag{Name: "foo", Value: "1"}}}}
	out, err := applyFlagOps(manifest, kubeAPIServerContainerName, ops)
	require.NoError(t, err)

	var doc map[string]interface{}
	require.NoError(t, json.Unmarshal(out, &doc))
	spec := doc["spec"].(map[string]interface{})
	assert.Equal(t, "keepme", spec["customUnknownField"])
}

// ── strategic merge patch behaviors ──────────────────────────────────────────

func smpMerge(t *testing.T, manifestYAML, patchYAML string) []byte {
	t.Helper()
	origJSON, err := yaml.YAMLToJSON([]byte(manifestYAML))
	require.NoError(t, err)
	patchJSON, err := yaml.YAMLToJSON([]byte(patchYAML))
	require.NoError(t, err)
	out, err := strategicMergeForTest(origJSON, patchJSON)
	require.NoError(t, err)
	return out
}

func TestSMP_AddVolumeAndMountIdempotent(t *testing.T) {
	patch := `spec:
  volumes:
  - name: oidc-auth-config
    hostPath:
      path: /etc/kubernetes/oidc
      type: DirectoryOrCreate
  containers:
  - name: kube-apiserver
    volumeMounts:
    - name: oidc-auth-config
      mountPath: /etc/kubernetes/oidc
      readOnly: true
`
	merged1 := smpMerge(t, baselinePatchManifest, patch)
	assert.Contains(t, string(merged1), "oidc-auth-config")

	// Re-applying the same keyed patch is a no-op (merge keys reconcile).
	origJSON, err := yaml.YAMLToJSON([]byte(patch))
	require.NoError(t, err)
	merged2, err := strategicMergeForTest(merged1, origJSON)
	require.NoError(t, err)
	assert.True(t, jsonSemanticEqual(merged1, merged2), "adding the same volume/mount twice must be idempotent")

	// The pre-existing k8s-certs volume is still present.
	var doc map[string]interface{}
	require.NoError(t, json.Unmarshal(merged1, &doc))
	assert.Contains(t, volumeNames(doc), "k8s-certs")
	assert.Contains(t, volumeNames(doc), "oidc-auth-config")
}

func TestSMP_PatchDeleteRemovesVolume(t *testing.T) {
	patch := `spec:
  volumes:
  - name: k8s-certs
    $patch: delete
`
	merged := smpMerge(t, baselinePatchManifest, patch)
	var doc map[string]interface{}
	require.NoError(t, json.Unmarshal(merged, &doc))
	assert.NotContains(t, volumeNames(doc), "k8s-certs")
}

// strategicMergeForTest mirrors the handler's strategic-merge call.
func strategicMergeForTest(original, patch []byte) ([]byte, error) {
	return strategicpatch.StrategicMergePatch(original, patch, corev1.Pod{})
}

// ── handler ──────────────────────────────────────────────────────────────────

func TestPatchAPIServerManifest_NotControlPlane(t *testing.T) {
	srv := newPatchTestServer(t, okReadyzHandler(http.StatusOK))
	srv.NodeStatus = &NodeStatus{Role: WorkerRole}

	_, err := srv.PatchAPIServerManifest(context.Background(), &pb.PatchAPIServerManifestRequest{
		FlagOps: []*pb.FlagOp{{Op: &pb.FlagOp_Set{Set: &pb.SetFlag{Name: "foo", Value: "1"}}}},
	})
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Contains(t, err.Error(), "control-plane node required")
}

func TestPatchAPIServerManifest_RequestValidation(t *testing.T) {
	tests := []struct {
		name string
		req  *pb.PatchAPIServerManifestRequest
		want string
	}{
		{"empty request", &pb.PatchAPIServerManifestRequest{}, "at least one"},
		{
			"non-absolute path",
			&pb.PatchAPIServerManifestRequest{Files: []*pb.File{{Path: "etc/kubernetes/x", Content: []byte("x"), Mode: 0o600, Owner: "root:root"}}},
			"must be absolute",
		},
		{
			// validateKubeadmFilePath (shared with init/join) dedups by cleaned
			// path, so two files resolving to the same path are rejected.
			"duplicate file path",
			&pb.PatchAPIServerManifestRequest{Files: []*pb.File{
				{Path: "/etc/kubernetes/oidc/a.yaml", Content: []byte("x"), Mode: 0o600, Owner: "root:root"},
				{Path: "/etc/kubernetes/oidc/../oidc/a.yaml", Content: []byte("y"), Mode: 0o600, Owner: "root:root"},
			}},
			"duplicate path",
		},
		{
			"flag name with leading dashes",
			&pb.PatchAPIServerManifestRequest{FlagOps: []*pb.FlagOp{{Op: &pb.FlagOp_Set{Set: &pb.SetFlag{Name: "--foo", Value: "1"}}}}},
			"leading dashes",
		},
		{
			"flag name with equals",
			&pb.PatchAPIServerManifestRequest{FlagOps: []*pb.FlagOp{{Op: &pb.FlagOp_Set{Set: &pb.SetFlag{Name: "foo=bar", Value: "1"}}}}},
			"must not contain '='",
		},
		{
			"flag op with neither set nor remove",
			&pb.PatchAPIServerManifestRequest{FlagOps: []*pb.FlagOp{{}}},
			"neither set nor remove",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := newPatchTestServer(t, okReadyzHandler(http.StatusOK))
			_, err := srv.PatchAPIServerManifest(context.Background(), tc.req)
			require.Error(t, err)
			assert.Equal(t, codes.InvalidArgument, status.Code(err))
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestPatchAPIServerManifest_Unchanged(t *testing.T) {
	srv := newPatchTestServer(t, okReadyzHandler(http.StatusOK))
	seedPatchManifest(t, srv, baselinePatchManifest)

	// Set a flag to a value it already has: a semantic no-op.
	req := &pb.PatchAPIServerManifestRequest{
		FlagOps: []*pb.FlagOp{{Op: &pb.FlagOp_Set{Set: &pb.SetFlag{Name: "allow-privileged", Value: "true"}}}},
	}
	resp, err := srv.PatchAPIServerManifest(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, pb.PatchAPIServerManifestResponse_OUTCOME_UNCHANGED, resp.GetOutcome())
	assert.Empty(t, resp.GetBackupManifestPath())
	assert.Empty(t, listPatchBackups(t, srv), "UNCHANGED must not snapshot the manifest")
}

func TestPatchAPIServerManifest_AppliedFlagAndVolume(t *testing.T) {
	srv := newPatchTestServer(t, okReadyzHandler(http.StatusOK))
	seedPatchManifest(t, srv, baselinePatchManifest)
	seedPatchMirrorPodSequence(t, srv, "uid-OLD", "uid-NEW")

	req := &pb.PatchAPIServerManifestRequest{
		StrategicMergePatches: [][]byte{[]byte(`spec:
  volumes:
  - name: oidc-auth-config
    hostPath:
      path: /etc/kubernetes/oidc
      type: DirectoryOrCreate
  containers:
  - name: kube-apiserver
    volumeMounts:
    - name: oidc-auth-config
      mountPath: /etc/kubernetes/oidc
      readOnly: true
`)},
		FlagOps: []*pb.FlagOp{{Op: &pb.FlagOp_Set{Set: &pb.SetFlag{Name: "authentication-config", Value: "/etc/kubernetes/oidc/auth-config.yaml"}}}},
		Files: []*pb.File{{
			Path:    "/etc/kubernetes/oidc/auth-config.yaml",
			Content: []byte("apiVersion: apiserver.config.k8s.io/v1beta1\nkind: AuthenticationConfiguration\n"),
			Mode:    0o600,
			Owner:   "root:root",
		}},
	}
	resp, err := srv.PatchAPIServerManifest(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, pb.PatchAPIServerManifestResponse_OUTCOME_APPLIED, resp.GetOutcome())
	assert.NotEmpty(t, resp.GetBackupManifestPath())

	// Manifest carries the flag and the volume.
	manifestPath := filepath.Join(srv.RootPath, kubeAPIServerManifestPath)
	raw, err := os.ReadFile(manifestPath)
	require.NoError(t, err)
	cmdJSON, err := yaml.YAMLToJSON(raw)
	require.NoError(t, err)
	assert.Contains(t, apiserverCommand(t, cmdJSON), "--authentication-config=/etc/kubernetes/oidc/auth-config.yaml")
	var doc map[string]interface{}
	require.NoError(t, json.Unmarshal(cmdJSON, &doc))
	assert.Contains(t, volumeNames(doc), "oidc-auth-config")

	// The staged file exists.
	staged, err := os.ReadFile(filepath.Join(srv.RootPath, "/etc/kubernetes/oidc/auth-config.yaml"))
	require.NoError(t, err)
	assert.Contains(t, string(staged), "AuthenticationConfiguration")
}

func TestPatchAPIServerManifest_FilesOnlyChangeUsesBareReadiness(t *testing.T) {
	srv := newPatchTestServer(t, okReadyzHandler(http.StatusOK))
	seedPatchManifest(t, srv, baselinePatchManifest)
	srv.apiServerReadyMaxAttempts = 2
	srv.apiServerReadyPollInterval = 5 * time.Millisecond

	req := &pb.PatchAPIServerManifestRequest{
		Files: []*pb.File{{
			Path:    "/etc/kubernetes/extra/data.txt",
			Content: []byte("hello"),
			Mode:    0o600,
			Owner:   "root:root",
		}},
	}
	manifestPath := filepath.Join(srv.RootPath, kubeAPIServerManifestPath)
	before, err := os.ReadFile(manifestPath)
	require.NoError(t, err)

	resp, err := srv.PatchAPIServerManifest(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, pb.PatchAPIServerManifestResponse_OUTCOME_APPLIED, resp.GetOutcome())
	assert.Empty(t, resp.GetBackupManifestPath(), "a files-only change never snapshots the manifest")
	assert.Empty(t, listPatchBackups(t, srv))

	after, err := os.ReadFile(manifestPath)
	require.NoError(t, err)
	assert.Equal(t, before, after, "manifest is untouched on a files-only change")

	staged, err := os.ReadFile(filepath.Join(srv.RootPath, "/etc/kubernetes/extra/data.txt"))
	require.NoError(t, err)
	assert.Equal(t, "hello", string(staged))
}

func TestPatchAPIServerManifest_MultipleStrategicMergePatches(t *testing.T) {
	srv := newPatchTestServer(t, okReadyzHandler(http.StatusOK))
	seedPatchManifest(t, srv, baselinePatchManifest)
	seedPatchMirrorPodSequence(t, srv, "uid-OLD", "uid-NEW")

	// Two separate patches applied in order; both must land. An empty entry in
	// the list is ignored.
	req := &pb.PatchAPIServerManifestRequest{
		StrategicMergePatches: [][]byte{
			[]byte(`spec:
  volumes:
  - name: vol-a
    hostPath:
      path: /etc/kubernetes/a
      type: DirectoryOrCreate
`),
			nil,
			[]byte(`spec:
  volumes:
  - name: vol-b
    hostPath:
      path: /etc/kubernetes/b
      type: DirectoryOrCreate
`),
		},
	}
	resp, err := srv.PatchAPIServerManifest(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, pb.PatchAPIServerManifestResponse_OUTCOME_APPLIED, resp.GetOutcome())

	manifestPath := filepath.Join(srv.RootPath, kubeAPIServerManifestPath)
	raw, err := os.ReadFile(manifestPath)
	require.NoError(t, err)
	mergedJSON, err := yaml.YAMLToJSON(raw)
	require.NoError(t, err)
	var doc map[string]interface{}
	require.NoError(t, json.Unmarshal(mergedJSON, &doc))
	names := volumeNames(doc)
	assert.Contains(t, names, "vol-a")
	assert.Contains(t, names, "vol-b")
}

func TestPatchAPIServerManifest_RestoreLaneFailedRestored(t *testing.T) {
	// Forward mutation lands but the apiserver never returns Ready, so the
	// restore runs, rewrites the original bytes, and the apiserver comes back.
	// The node is confirmed restored, so FAILED_RESTORED.
	seq := newReadinessSequence(
		http.StatusServiceUnavailable, // forward probe 1
		http.StatusServiceUnavailable, // forward probe 2
		http.StatusServiceUnavailable, // forward probe 3 -> forward fails
		http.StatusOK,                 // restore -> succeeds
	)
	srv := newPatchTestServer(t, seq.handler())
	seedPatchManifest(t, srv, baselinePatchManifest)
	srv.apiServerReadyMaxAttempts = 2
	srv.apiServerReadyPollInterval = 5 * time.Millisecond

	manifestPath := filepath.Join(srv.RootPath, kubeAPIServerManifestPath)
	before, err := os.ReadFile(manifestPath)
	require.NoError(t, err)

	req := &pb.PatchAPIServerManifestRequest{
		FlagOps: []*pb.FlagOp{{Op: &pb.FlagOp_Set{Set: &pb.SetFlag{Name: "authentication-config", Value: "/etc/kubernetes/oidc/auth-config.yaml"}}}},
	}
	resp, err := srv.PatchAPIServerManifest(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, pb.PatchAPIServerManifestResponse_OUTCOME_FAILED_RESTORED, resp.GetOutcome())
	assert.NotEmpty(t, resp.GetBackupManifestPath())

	after, err := os.ReadFile(manifestPath)
	require.NoError(t, err)
	assert.Equal(t, before, after, "manifest restored to pre-call bytes")
}

func TestPatchAPIServerManifest_RestoreLaneFailedNotRestored(t *testing.T) {
	// The apiserver never returns Ready: the forward mutation fails, the restore
	// rewrites the bytes but readiness still cannot be confirmed, so the outcome
	// is FAILED_NOT_RESTORED even though the manifest is byte-restored.
	srv := newPatchTestServer(t, okReadyzHandler(http.StatusServiceUnavailable))
	seedPatchManifest(t, srv, baselinePatchManifest)
	srv.apiServerReadyMaxAttempts = 2
	srv.apiServerReadyPollInterval = 5 * time.Millisecond

	manifestPath := filepath.Join(srv.RootPath, kubeAPIServerManifestPath)
	before, err := os.ReadFile(manifestPath)
	require.NoError(t, err)

	req := &pb.PatchAPIServerManifestRequest{
		FlagOps: []*pb.FlagOp{{Op: &pb.FlagOp_Set{Set: &pb.SetFlag{Name: "authentication-config", Value: "/etc/kubernetes/oidc/auth-config.yaml"}}}},
	}
	resp, err := srv.PatchAPIServerManifest(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, pb.PatchAPIServerManifestResponse_OUTCOME_FAILED_NOT_RESTORED, resp.GetOutcome())
	assert.Contains(t, resp.GetErrorMessage(), "not confirmed restored")

	after, err := os.ReadFile(manifestPath)
	require.NoError(t, err)
	assert.Equal(t, before, after, "restore still rewrites the original bytes even when readiness is unconfirmed")
	assert.NotEmpty(t, resp.GetBackupManifestPath())
}

func TestPatchAPIServerManifest_OverwriteRollbackRestoresPriorFile(t *testing.T) {
	// A manifest change plus an in-place overwrite of an existing file. The
	// forward mutation lands but readiness fails, so the restore runs. Both the
	// manifest and the overwritten file must return to their pre-call state.
	seq := newReadinessSequence(
		http.StatusServiceUnavailable, // forward probe 1
		http.StatusServiceUnavailable, // forward probe 2
		http.StatusServiceUnavailable, // forward probe 3 -> forward fails
		http.StatusOK,                 // restore -> succeeds
	)
	srv := newPatchTestServer(t, seq.handler())
	seedPatchManifest(t, srv, baselinePatchManifest)
	srv.apiServerReadyMaxAttempts = 2
	srv.apiServerReadyPollInterval = 5 * time.Millisecond

	authPath := filepath.Join(srv.RootPath, "/etc/kubernetes/oidc/auth-config.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(authPath), 0o755))
	require.NoError(t, os.WriteFile(authPath, []byte("OLD"), 0o600))

	req := &pb.PatchAPIServerManifestRequest{
		FlagOps: []*pb.FlagOp{{Op: &pb.FlagOp_Set{Set: &pb.SetFlag{Name: "authentication-config", Value: "/etc/kubernetes/oidc/auth-config.yaml"}}}},
		Files: []*pb.File{{
			Path:    "/etc/kubernetes/oidc/auth-config.yaml",
			Content: []byte("NEW"),
			Mode:    0o600,
			Owner:   "root:root",
		}},
	}
	resp, err := srv.PatchAPIServerManifest(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, pb.PatchAPIServerManifestResponse_OUTCOME_FAILED_RESTORED, resp.GetOutcome())

	restored, err := os.ReadFile(authPath)
	require.NoError(t, err)
	assert.Equal(t, "OLD", string(restored), "an overwritten file must be restored to its prior content on rollback")
}

func TestPatchAPIServerManifest_FilesOnlyFailureRollsBackAndRestores(t *testing.T) {
	// A files-only change (no manifest edit) to a file the apiserver watches. The
	// staged content makes readiness fail; rolling the file back to its prior
	// content lets the apiserver recover, so the outcome is FAILED_RESTORED — not
	// the FAILED_NOT_RESTORED the old code returned by treating a files-only
	// change as unrecoverable.
	var authPath string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/readyz" {
			http.NotFound(w, r)
			return
		}
		// The apiserver is unhealthy while the staged (bad) content is on disk,
		// and healthy once the file is rolled back.
		content, _ := os.ReadFile(authPath)
		if string(content) == "NEW" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	srv := newPatchTestServer(t, handler)
	seedPatchManifest(t, srv, baselinePatchManifest)
	srv.apiServerReadyMaxAttempts = 2
	srv.apiServerReadyPollInterval = 5 * time.Millisecond

	authPath = filepath.Join(srv.RootPath, "/etc/kubernetes/oidc/auth-config.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(authPath), 0o755))
	require.NoError(t, os.WriteFile(authPath, []byte("OLD"), 0o600))

	manifestPath := filepath.Join(srv.RootPath, kubeAPIServerManifestPath)
	manifestBefore, err := os.ReadFile(manifestPath)
	require.NoError(t, err)

	req := &pb.PatchAPIServerManifestRequest{
		Files: []*pb.File{{
			Path:    "/etc/kubernetes/oidc/auth-config.yaml",
			Content: []byte("NEW"),
			Mode:    0o600,
			Owner:   "root:root",
		}},
	}
	resp, err := srv.PatchAPIServerManifest(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, pb.PatchAPIServerManifestResponse_OUTCOME_FAILED_RESTORED, resp.GetOutcome())
	assert.Empty(t, resp.GetBackupManifestPath(), "a files-only change never snapshots the manifest")
	assert.Empty(t, listPatchBackups(t, srv))

	restored, err := os.ReadFile(authPath)
	require.NoError(t, err)
	assert.Equal(t, "OLD", string(restored), "files-only failure must roll the file back to its prior content")

	manifestAfter, err := os.ReadFile(manifestPath)
	require.NoError(t, err)
	assert.Equal(t, manifestBefore, manifestAfter, "a files-only change never touches the manifest")
}

func TestPatchAPIServerManifest_FilesOnlyAuthenticationConfigReload(t *testing.T) {
	// A files-only change leaves kube-apiserver running. It reloads its
	// authentication config by itself while /readyz answers 200, so the handler
	// must wait until kube-apiserver reports the staged content as loaded.
	oldHash := authenticationConfigHash([]byte(authnTestOldConfig))
	newHash := authenticationConfigHash([]byte(authnTestNewConfig))
	// notOnNodeHash is the hash of a config that kube-apiserver has loaded
	// and that is in no file on the node.
	notOnNodeHash := authenticationConfigHash([]byte("authentication config that is in no file on the node"))
	const (
		otherStagedPath = "/etc/kubernetes/oidc/issuer-ca.pem"
		// shortLimit lets the cases that never see the staged content end soon.
		shortLimit = 100 * time.Millisecond
	)

	tests := []struct {
		name string
		// manifest is the kube-apiserver manifest of the node.
		manifest string
		// noFileBefore means that the node has no authentication config file
		// before the call. Otherwise the file holds authnTestOldConfig.
		noFileBefore bool
		// stagedPath is the file that the request writes authnTestNewConfig to.
		stagedPath string
		// respond answers the /metrics requests of the fake kube-apiserver.
		respond func(request int) (int, string)
		// notReadyWhileStaged makes /readyz fail for as long as the staged
		// content is in the authentication config file.
		notReadyWhileStaged bool
		// limit is the limit of the reload wait, and of the wait after a
		// rollback.
		limit       time.Duration
		wantOutcome pb.PatchAPIServerManifestResponse_Outcome
		wantError   string
		// wantAuthnConfig is the content of the authentication config after the
		// call. Empty means that the file must not exist.
		wantAuthnConfig string
		// The handler reads /metrics once before the write. Each later request
		// is one poll of the reload wait or of the wait after a rollback.
		minMetricsRequests int
		maxMetricsRequests int
	}{
		{
			name:       "waits until kube-apiserver has loaded the staged authentication config",
			manifest:   authnTestManifest(),
			stagedPath: authnTestConfigPath,
			respond: func(request int) (int, string) {
				if request < 4 {
					return http.StatusOK, authnTestMetrics(oldHash, 0)
				}
				return http.StatusOK, authnTestMetrics(newHash, 0)
			},
			limit:              time.Minute,
			wantOutcome:        pb.PatchAPIServerManifestResponse_OUTCOME_APPLIED,
			wantAuthnConfig:    authnTestNewConfig,
			minMetricsRequests: 4,
			maxMetricsRequests: 4,
		},
		// kube-apiserver never loads the staged content in the next two cases.
		// It still reports its previous config after the rollback, so the node
		// is confirmed as restored with the first read.
		{
			name:       "restores the file when kube-apiserver rejects it",
			manifest:   authnTestManifest(),
			stagedPath: authnTestConfigPath,
			respond: func(request int) (int, string) {
				if request == 1 {
					return http.StatusOK, authnTestMetrics(oldHash, 0)
				}
				return http.StatusOK, authnTestMetrics(oldHash, 1)
			},
			limit:              shortLimit,
			wantOutcome:        pb.PatchAPIServerManifestResponse_OUTCOME_FAILED_RESTORED,
			wantError:          "kube-apiserver rejected the authentication config " + authnTestConfigPath,
			wantAuthnConfig:    authnTestOldConfig,
			minMetricsRequests: 2,
			maxMetricsRequests: 1000,
		},
		{
			name:               "restores the file when kube-apiserver does not load it within the limit",
			manifest:           authnTestManifest(),
			stagedPath:         authnTestConfigPath,
			respond:            func(int) (int, string) { return http.StatusOK, authnTestMetrics(oldHash, 0) },
			limit:              shortLimit,
			wantOutcome:        pb.PatchAPIServerManifestResponse_OUTCOME_FAILED_RESTORED,
			wantError:          "kube-apiserver did not load the authentication config " + authnTestConfigPath,
			wantAuthnConfig:    authnTestOldConfig,
			minMetricsRequests: 2,
			maxMetricsRequests: 1000,
		},
		// kube-apiserver loads the staged content in the next two cases, and
		// /readyz fails then. After the rollback kube-apiserver must load its
		// previous config again before the node counts as restored.
		{
			name:       "after a rollback waits until kube-apiserver reports its previous config again",
			manifest:   authnTestManifest(),
			stagedPath: authnTestConfigPath,
			respond: func(request int) (int, string) {
				// Read 1 is before the write and read 2 sees the staged content.
				// Reads 3 and 4 come after the rollback and still see it.
				if request == 1 || request > 4 {
					return http.StatusOK, authnTestMetrics(oldHash, 0)
				}
				return http.StatusOK, authnTestMetrics(newHash, 0)
			},
			notReadyWhileStaged: true,
			limit:               time.Minute,
			wantOutcome:         pb.PatchAPIServerManifestResponse_OUTCOME_FAILED_RESTORED,
			wantError:           "apiserver readiness wait failed after files-only change",
			wantAuthnConfig:     authnTestOldConfig,
			minMetricsRequests:  5,
			maxMetricsRequests:  5,
		},
		{
			name:       "reports the node as not restored when kube-apiserver keeps the staged config after a rollback",
			manifest:   authnTestManifest(),
			stagedPath: authnTestConfigPath,
			respond: func(request int) (int, string) {
				if request == 1 {
					return http.StatusOK, authnTestMetrics(oldHash, 0)
				}
				return http.StatusOK, authnTestMetrics(newHash, 0)
			},
			notReadyWhileStaged: true,
			limit:               shortLimit,
			wantOutcome:         pb.PatchAPIServerManifestResponse_OUTCOME_FAILED_NOT_RESTORED,
			wantError:           "node not confirmed restored: node rolled back but apiserver did not return to its previous authentication config",
			wantAuthnConfig:     authnTestOldConfig,
			minMetricsRequests:  3,
			maxMetricsRequests:  1000,
		},
		// In the next three cases kube-apiserver has a config loaded before the
		// call that is in no file on the node. It loads the staged content, and
		// /readyz fails then. A rollback cannot bring back what kube-apiserver
		// had loaded. It can only put the file of the node back.
		{
			name:       "after a rollback accepts the restored file when kube-apiserver had loaded another config before the call",
			manifest:   authnTestManifest(),
			stagedPath: authnTestConfigPath,
			respond: func(request int) (int, string) {
				switch {
				case request == 1:
					// Before the write.
					return http.StatusOK, authnTestMetrics(notOnNodeHash, 0)
				case request < 4:
					// Read 2 sees the staged content. Read 3 comes after the
					// rollback and still sees it.
					return http.StatusOK, authnTestMetrics(newHash, 0)
				default:
					// kube-apiserver has loaded the file that the rollback
					// wrote back.
					return http.StatusOK, authnTestMetrics(oldHash, 0)
				}
			},
			notReadyWhileStaged: true,
			limit:               time.Minute,
			wantOutcome:         pb.PatchAPIServerManifestResponse_OUTCOME_FAILED_RESTORED,
			wantError:           "apiserver readiness wait failed after files-only change",
			wantAuthnConfig:     authnTestOldConfig,
			minMetricsRequests:  4,
			maxMetricsRequests:  4,
		},
		{
			name:       "reports the node as not restored when kube-apiserver rejects the restored file and keeps the staged config",
			manifest:   authnTestManifest(),
			stagedPath: authnTestConfigPath,
			respond: func(request int) (int, string) {
				switch {
				case request == 1:
					return http.StatusOK, authnTestMetrics(notOnNodeHash, 0)
				case request == 2:
					return http.StatusOK, authnTestMetrics(newHash, 0)
				default:
					// After the rollback the reload of the restored file has
					// failed, and kube-apiserver keeps the staged content.
					return http.StatusOK, authnTestMetrics(newHash, 1)
				}
			},
			notReadyWhileStaged: true,
			limit:               shortLimit,
			wantOutcome:         pb.PatchAPIServerManifestResponse_OUTCOME_FAILED_NOT_RESTORED,
			wantError:           "node not confirmed restored: node rolled back but apiserver did not return to its previous authentication config",
			wantAuthnConfig:     authnTestOldConfig,
			minMetricsRequests:  3,
			maxMetricsRequests:  1000,
		},
		{
			// The rollback removes a file that the call created. No file is
			// written back, so only the config from before the call counts.
			name:         "reports the node as not restored when the call created the file and kube-apiserver keeps the staged config",
			manifest:     authnTestManifest(),
			noFileBefore: true,
			stagedPath:   authnTestConfigPath,
			respond: func(request int) (int, string) {
				if request == 1 {
					return http.StatusOK, authnTestMetrics(notOnNodeHash, 0)
				}
				return http.StatusOK, authnTestMetrics(newHash, 0)
			},
			notReadyWhileStaged: true,
			limit:               shortLimit,
			wantOutcome:         pb.PatchAPIServerManifestResponse_OUTCOME_FAILED_NOT_RESTORED,
			wantError:           "node not confirmed restored: node rolled back but apiserver did not return to its previous authentication config",
			minMetricsRequests:  3,
			maxMetricsRequests:  1000,
		},
		{
			name:       "after a rollback does not wait when kube-apiserver does not publish the hash of its config",
			manifest:   authnTestManifest(),
			stagedPath: authnTestConfigPath,
			respond: func(int) (int, string) {
				return http.StatusOK, authenticationConfigReloadsMetric + `{status="success"} 1` + "\n"
			},
			notReadyWhileStaged: true,
			limit:               shortLimit,
			wantOutcome:         pb.PatchAPIServerManifestResponse_OUTCOME_FAILED_RESTORED,
			wantError:           "apiserver readiness wait failed after files-only change",
			wantAuthnConfig:     authnTestOldConfig,
			minMetricsRequests:  1,
			maxMetricsRequests:  1,
		},
		{
			name:       "does not wait when kube-apiserver does not publish the hash of its config",
			manifest:   authnTestManifest(),
			stagedPath: authnTestConfigPath,
			respond: func(int) (int, string) {
				return http.StatusOK, authenticationConfigReloadsMetric + `{status="success"} 1` + "\n"
			},
			limit:              shortLimit,
			wantOutcome:        pb.PatchAPIServerManifestResponse_OUTCOME_APPLIED,
			wantAuthnConfig:    authnTestNewConfig,
			minMetricsRequests: 1,
			maxMetricsRequests: 1,
		},
		{
			name:               "does not wait when the agent is not allowed to read the metrics",
			manifest:           authnTestManifest(),
			stagedPath:         authnTestConfigPath,
			respond:            func(int) (int, string) { return http.StatusForbidden, "" },
			limit:              shortLimit,
			wantOutcome:        pb.PatchAPIServerManifestResponse_OUTCOME_APPLIED,
			wantAuthnConfig:    authnTestNewConfig,
			minMetricsRequests: 1,
			maxMetricsRequests: 1,
		},
		{
			name:            "does not wait when the staged file is not the authentication config",
			manifest:        authnTestManifest(),
			stagedPath:      otherStagedPath,
			respond:         func(int) (int, string) { return http.StatusOK, authnTestMetrics(oldHash, 0) },
			limit:           shortLimit,
			wantOutcome:     pb.PatchAPIServerManifestResponse_OUTCOME_APPLIED,
			wantAuthnConfig: authnTestOldConfig,
		},
		{
			name:            "does not wait when the manifest does not name an authentication config",
			manifest:        baselinePatchManifest,
			stagedPath:      authnTestConfigPath,
			respond:         func(int) (int, string) { return http.StatusOK, authnTestMetrics(oldHash, 0) },
			limit:           shortLimit,
			wantOutcome:     pb.PatchAPIServerManifestResponse_OUTCOME_APPLIED,
			wantAuthnConfig: authnTestNewConfig,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			apiServer := &fakeAuthnAPIServer{respond: tc.respond}
			srv := newPatchTestServer(t, apiServer)
			seedPatchManifest(t, srv, tc.manifest)
			srv.apiServerReadyMaxAttempts = 2
			srv.apiServerReadyPollInterval = 5 * time.Millisecond
			srv.reloadPollInterval = time.Millisecond
			srv.authenticationConfigReloadTimeout = tc.limit

			authnPath := filepath.Join(srv.RootPath, authnTestConfigPath)
			require.NoError(t, os.MkdirAll(filepath.Dir(authnPath), 0o755))
			if !tc.noFileBefore {
				require.NoError(t, os.WriteFile(authnPath, []byte(authnTestOldConfig), 0o600))
			}
			if tc.notReadyWhileStaged {
				apiServer.notReadyWhile(func() bool {
					content, _ := os.ReadFile(authnPath)
					return string(content) == authnTestNewConfig
				})
			}
			manifestPath := filepath.Join(srv.RootPath, kubeAPIServerManifestPath)
			manifestBefore, err := os.ReadFile(manifestPath)
			require.NoError(t, err)

			resp, err := srv.PatchAPIServerManifest(context.Background(), &pb.PatchAPIServerManifestRequest{
				Files: []*pb.File{{
					Path:    tc.stagedPath,
					Content: []byte(authnTestNewConfig),
					Mode:    0o600,
					Owner:   "root:root",
				}},
			})
			require.NoError(t, err)
			assert.Equal(t, tc.wantOutcome, resp.GetOutcome())
			if tc.wantError == "" {
				assert.Empty(t, resp.GetErrorMessage())
			} else {
				assert.Contains(t, resp.GetErrorMessage(), tc.wantError)
			}

			if tc.wantAuthnConfig == "" {
				assert.NoFileExists(t, authnPath)
			} else {
				authnConfig, err := os.ReadFile(authnPath)
				require.NoError(t, err)
				assert.Equal(t, tc.wantAuthnConfig, string(authnConfig))
			}
			assert.GreaterOrEqual(t, apiServer.metricsRequests(), tc.minMetricsRequests)
			assert.LessOrEqual(t, apiServer.metricsRequests(), tc.maxMetricsRequests)

			manifestAfter, err := os.ReadFile(manifestPath)
			require.NoError(t, err)
			assert.Equal(t, manifestBefore, manifestAfter, "a files-only change never touches the manifest")
			assert.Empty(t, listPatchBackups(t, srv), "a files-only change never snapshots the manifest")
		})
	}
}

func TestPatchAPIServerManifest_ManifestChangeDoesNotWaitForAuthenticationConfigReload(t *testing.T) {
	// A manifest change restarts kube-apiserver, which reads the authentication
	// config at its start. That branch keeps its own wait for the new pod and
	// never asks the old kube-apiserver which config it has loaded.
	apiServer := &fakeAuthnAPIServer{respond: func(int) (int, string) {
		return http.StatusOK, authnTestMetrics(authenticationConfigHash([]byte(authnTestOldConfig)), 0)
	}}
	srv := newPatchTestServer(t, apiServer)
	seedPatchManifest(t, srv, authnTestManifest())
	seedPatchMirrorPodSequence(t, srv, "uid-OLD", "uid-NEW")
	srv.authenticationConfigReloadTimeout = 100 * time.Millisecond
	srv.reloadPollInterval = time.Millisecond

	authnPath := filepath.Join(srv.RootPath, authnTestConfigPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(authnPath), 0o755))
	require.NoError(t, os.WriteFile(authnPath, []byte(authnTestOldConfig), 0o600))

	resp, err := srv.PatchAPIServerManifest(context.Background(), &pb.PatchAPIServerManifestRequest{
		FlagOps: []*pb.FlagOp{{Op: &pb.FlagOp_Set{Set: &pb.SetFlag{Name: "profiling", Value: "false"}}}},
		Files: []*pb.File{{
			Path:    authnTestConfigPath,
			Content: []byte(authnTestNewConfig),
			Mode:    0o600,
			Owner:   "root:root",
		}},
	})
	require.NoError(t, err)
	assert.Equal(t, pb.PatchAPIServerManifestResponse_OUTCOME_APPLIED, resp.GetOutcome())
	assert.NotEmpty(t, resp.GetBackupManifestPath(), "a manifest change snapshots the manifest")
	assert.Zero(t, apiServer.metricsRequests(), "a manifest change must not read the reload state of kube-apiserver")

	authnConfig, err := os.ReadFile(authnPath)
	require.NoError(t, err)
	assert.Equal(t, authnTestNewConfig, string(authnConfig))
}

func TestPatchAPIServerManifest_FilesNotStagedWhenComputeFails(t *testing.T) {
	// Staging happens only after the in-memory manifest computation succeeds, so a
	// compute failure — here an unparseable strategic-merge patch — stages no file.
	srv := newPatchTestServer(t, okReadyzHandler(http.StatusOK))
	seedPatchManifest(t, srv, baselinePatchManifest)

	newFile := filepath.Join(srv.RootPath, "/etc/kubernetes/extra/new.txt")

	req := &pb.PatchAPIServerManifestRequest{
		StrategicMergePatches: [][]byte{[]byte("spec: [this is not a valid patch")},
		Files: []*pb.File{{
			Path:    "/etc/kubernetes/extra/new.txt",
			Content: []byte("data"),
			Mode:    0o600,
			Owner:   "root:root",
		}},
	}
	_, err := srv.PatchAPIServerManifest(context.Background(), req)
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))

	_, statErr := os.Stat(newFile)
	assert.True(t, os.IsNotExist(statErr), "no file should be staged when the in-memory computation fails")
	assert.Empty(t, listPatchBackups(t, srv))
}

func TestPatchAPIServerManifest_PrunesOldBackups(t *testing.T) {
	// Each call makes a distinct manifest change, so each writes a new snapshot.
	// After more calls than the retention bound, the backup directory holds only
	// the newest maxAPIServerManifestBackups snapshots.
	srv := newPatchTestServer(t, okReadyzHandler(http.StatusOK))
	seedPatchManifest(t, srv, baselinePatchManifest)
	srv.apiServerReadyMaxAttempts = 2
	srv.apiServerReadyPollInterval = 5 * time.Millisecond

	for i := range maxAPIServerManifestBackups + 3 {
		req := &pb.PatchAPIServerManifestRequest{
			FlagOps: []*pb.FlagOp{{Op: &pb.FlagOp_Set{Set: &pb.SetFlag{
				Name:  "authentication-config",
				Value: fmt.Sprintf("/etc/kubernetes/oidc/auth-%d.yaml", i),
			}}}},
		}
		resp, err := srv.PatchAPIServerManifest(context.Background(), req)
		require.NoError(t, err)
		require.Equal(t, pb.PatchAPIServerManifestResponse_OUTCOME_APPLIED, resp.GetOutcome())
	}

	assert.Len(t, listPatchBackups(t, srv), maxAPIServerManifestBackups)
}

func TestPatchAPIServerManifest_RemovesFilesWhenManifestUnchanged(t *testing.T) {
	// Retry scenario: the manifest and staged files already match, but a
	// remove_files entry still exists on disk. Deleting a file the manifest no
	// longer references cannot affect the apiserver, so the removal must happen
	// and must NOT be gated on readiness — assert it even with /readyz failing.
	srv := newPatchTestServer(t, okReadyzHandler(http.StatusServiceUnavailable))
	seedPatchManifest(t, srv, baselinePatchManifest)
	srv.apiServerReadyMaxAttempts = 2
	srv.apiServerReadyPollInterval = 5 * time.Millisecond

	stale := filepath.Join(srv.RootPath, "/etc/kubernetes/oidc/old.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(stale), 0o755))
	require.NoError(t, os.WriteFile(stale, []byte("stale"), 0o600))

	req := &pb.PatchAPIServerManifestRequest{RemoveFiles: []string{"/etc/kubernetes/oidc/old.yaml"}}

	resp, err := srv.PatchAPIServerManifest(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, pb.PatchAPIServerManifestResponse_OUTCOME_APPLIED, resp.GetOutcome())
	_, statErr := os.Stat(stale)
	assert.True(t, os.IsNotExist(statErr), "remove_files must be deleted even when the manifest is unchanged and /readyz is failing")

	// A genuine no-op (nothing left to remove) still returns UNCHANGED.
	resp2, err := srv.PatchAPIServerManifest(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, pb.PatchAPIServerManifestResponse_OUTCOME_UNCHANGED, resp2.GetOutcome())
}

func TestPatchAPIServerManifest_FileAttributeChangesWithUnchangedContent(t *testing.T) {
	// A staged file whose content already matches but whose requested mode or
	// owner differs from what is on disk is drift, not a no-op: it must be
	// applied. A file that matches on content, mode and owner stays UNCHANGED.
	const filePath = "/etc/kubernetes/oidc/config.yaml"
	callerUID, callerGID := os.Getuid(), os.Getgid()

	tests := []struct {
		name         string
		priorMode    os.FileMode
		reqMode      uint32
		reqOwner     string
		wantOutcome  pb.PatchAPIServerManifestResponse_Outcome
		wantMode     os.FileMode
		wantChownUID int
		wantChowned  bool
		wantChownGID int
	}{
		{
			name:         "mode 0600 to 0644 is applied",
			priorMode:    0o600,
			reqMode:      0o644,
			reqOwner:     "root:root",
			wantOutcome:  pb.PatchAPIServerManifestResponse_OUTCOME_APPLIED,
			wantMode:     0o644,
			wantChownUID: callerUID,
			wantChowned:  true,
			wantChownGID: callerGID,
		},
		{
			name:         "mode 0644 to 0600 is applied",
			priorMode:    0o644,
			reqMode:      0o600,
			reqOwner:     "root:root",
			wantOutcome:  pb.PatchAPIServerManifestResponse_OUTCOME_APPLIED,
			wantMode:     0o600,
			wantChownUID: callerUID,
			wantChowned:  true,
			wantChownGID: callerGID,
		},
		{
			name:         "owner change alone is applied",
			priorMode:    0o600,
			reqMode:      0o600,
			reqOwner:     "other:root",
			wantOutcome:  pb.PatchAPIServerManifestResponse_OUTCOME_APPLIED,
			wantMode:     0o600,
			wantChownUID: callerUID + 1,
			wantChowned:  true,
			wantChownGID: callerGID,
		},
		{
			name:         "group change alone is applied",
			priorMode:    0o600,
			reqMode:      0o600,
			reqOwner:     "root:othergrp",
			wantOutcome:  pb.PatchAPIServerManifestResponse_OUTCOME_APPLIED,
			wantMode:     0o600,
			wantChownUID: callerUID,
			wantChowned:  true,
			wantChownGID: callerGID + 1,
		},
		{
			name:        "content, mode and owner all match is unchanged",
			priorMode:   0o600,
			reqMode:     0o600,
			reqOwner:    "root:root",
			wantOutcome: pb.PatchAPIServerManifestResponse_OUTCOME_UNCHANGED,
			wantMode:    0o600,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := newPatchTestServer(t, okReadyzHandler(http.StatusOK))
			seedPatchManifest(t, srv, baselinePatchManifest)
			srv.apiServerReadyMaxAttempts = 2
			srv.apiServerReadyPollInterval = 5 * time.Millisecond

			// "root" resolves to the test caller so the seeded file's real owner
			// matches it; "other" and "othergrp" resolve to a different uid and gid.
			var chowned [][2]int
			srv.kubeadmFileOps = fileOps{
				lookupUser: func(name string) (*user.User, error) {
					switch name {
					case "root":
						return &user.User{Username: name, Uid: strconv.Itoa(callerUID)}, nil
					case "other":
						return &user.User{Username: name, Uid: strconv.Itoa(callerUID + 1)}, nil
					}
					return nil, user.UnknownUserError(name)
				},
				lookupGroup: func(name string) (*user.Group, error) {
					switch name {
					case "root":
						return &user.Group{Name: name, Gid: strconv.Itoa(callerGID)}, nil
					case "othergrp":
						return &user.Group{Name: name, Gid: strconv.Itoa(callerGID + 1)}, nil
					}
					return nil, user.UnknownGroupError(name)
				},
				chown: func(_ string, uid, gid int) error {
					chowned = append(chowned, [2]int{uid, gid})
					return nil
				},
			}

			path := filepath.Join(srv.RootPath, filePath)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, []byte("same"), tc.priorMode))
			require.NoError(t, os.Chmod(path, tc.priorMode))

			req := &pb.PatchAPIServerManifestRequest{
				Files: []*pb.File{{Path: filePath, Content: []byte("same"), Mode: tc.reqMode, Owner: tc.reqOwner}},
			}
			resp, err := srv.PatchAPIServerManifest(context.Background(), req)
			require.NoError(t, err)
			assert.Equal(t, tc.wantOutcome, resp.GetOutcome())

			info, err := os.Stat(path)
			require.NoError(t, err)
			assert.Equal(t, tc.wantMode, info.Mode().Perm())
			content, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, "same", string(content))

			if tc.wantChowned {
				assert.Equal(t, [][2]int{{tc.wantChownUID, tc.wantChownGID}}, chowned, "the file is rewritten with the requested owner")
			} else {
				assert.Empty(t, chowned, "an UNCHANGED call must not rewrite the file")
			}
			assert.Empty(t, listPatchBackups(t, srv), "a files-only change never snapshots the manifest")
		})
	}
}

func TestPatchAPIServerManifest_ModeOnlyChangeRollsBackOnReadinessFailure(t *testing.T) {
	// A mode-only change takes the same staging, rollback and readiness path as a
	// content change: when readiness fails, the file returns to its prior mode.
	seq := newReadinessSequence(
		http.StatusServiceUnavailable, // forward probe 1
		http.StatusServiceUnavailable, // forward probe 2
		http.StatusServiceUnavailable, // forward probe 3 -> forward fails
		http.StatusOK,                 // restore -> succeeds
	)
	srv := newPatchTestServer(t, seq.handler())
	seedPatchManifest(t, srv, baselinePatchManifest)
	srv.apiServerReadyMaxAttempts = 2
	srv.apiServerReadyPollInterval = 5 * time.Millisecond
	srv.kubeadmFileOps.lookupUser = func(name string) (*user.User, error) {
		return &user.User{Username: name, Uid: strconv.Itoa(os.Getuid())}, nil
	}
	srv.kubeadmFileOps.lookupGroup = func(name string) (*user.Group, error) {
		return &user.Group{Name: name, Gid: strconv.Itoa(os.Getgid())}, nil
	}

	path := filepath.Join(srv.RootPath, "/etc/kubernetes/oidc/config.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte("same"), 0o600))
	require.NoError(t, os.Chmod(path, 0o600))

	req := &pb.PatchAPIServerManifestRequest{
		Files: []*pb.File{{Path: "/etc/kubernetes/oidc/config.yaml", Content: []byte("same"), Mode: 0o644, Owner: "root:root"}},
	}
	resp, err := srv.PatchAPIServerManifest(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, pb.PatchAPIServerManifestResponse_OUTCOME_FAILED_RESTORED, resp.GetOutcome())

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "a rolled-back mode change must restore the prior mode")
}

func TestPatchAPIServerManifest_SymlinkDestinationIsNotReplacedOnRollback(t *testing.T) {
	// A staged path that is a symlink to a file with identical content but a
	// different mode is refused at planning time, before anything is written, so
	// neither the apiserver restore nor the file rollback can replace the link
	// with a regular file.
	srv := newPatchTestServer(t, okReadyzHandler(http.StatusOK))
	seedPatchManifest(t, srv, baselinePatchManifest)
	srv.kubeadmFileOps.lookupUser = func(name string) (*user.User, error) {
		return &user.User{Username: name, Uid: strconv.Itoa(os.Getuid())}, nil
	}
	srv.kubeadmFileOps.lookupGroup = func(name string) (*user.Group, error) {
		return &user.Group{Name: name, Gid: strconv.Itoa(os.Getgid())}, nil
	}

	dir := filepath.Join(srv.RootPath, "/etc/kubernetes/oidc")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	target := filepath.Join(dir, "real.yaml")
	link := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(target, []byte("same"), 0o600))
	require.NoError(t, os.Chmod(target, 0o600))
	require.NoError(t, os.Symlink(target, link))

	req := &pb.PatchAPIServerManifestRequest{
		Files: []*pb.File{{Path: "/etc/kubernetes/oidc/config.yaml", Content: []byte("same"), Mode: 0o644, Owner: "root:root"}},
	}
	_, err := srv.PatchAPIServerManifest(context.Background(), req)
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Contains(t, err.Error(), "destination is a symlink")

	info, err := os.Lstat(link)
	require.NoError(t, err)
	assert.NotZero(t, info.Mode()&os.ModeSymlink, "the symlink must survive a refused request")
	targetInfo, err := os.Stat(target)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), targetInfo.Mode().Perm())
}

// ── test helpers ─────────────────────────────────────────────────────────────

// volumeNames returns the set of .spec.volumes[*].name in the manifest doc.
func volumeNames(doc map[string]interface{}) []string {
	spec, ok := doc["spec"].(map[string]interface{})
	if !ok {
		return nil
	}
	raw, ok := spec["volumes"].([]interface{})
	if !ok {
		return nil
	}
	names := make([]string, 0, len(raw))
	for _, rv := range raw {
		vm, ok := rv.(map[string]interface{})
		if !ok {
			continue
		}
		if name, ok := vm["name"].(string); ok {
			names = append(names, name)
		}
	}
	return names
}

func okReadyzHandler(statusCode int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/readyz" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(statusCode)
	})
}

func newPatchTestServer(t *testing.T, handler http.Handler) *NodeAgentServer {
	t.Helper()
	httpServer := httptest.NewServer(handler)
	t.Cleanup(httpServer.Close)

	rootPath, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	return &NodeAgentServer{
		NodeStatus:     &NodeStatus{Role: ControlPlaneRole},
		clientRegistry: &fakeLocalClientRegistry{localClient: newTestClientset(t, httpServer.URL)},
		Persister:      &MockPersister{},
		FileWriter:     &MockFileWriter{},
		RootPath:       rootPath,
		kubeadmFileOps: fileOps{
			lookupUser: func(name string) (*user.User, error) {
				if name == "root" {
					return &user.User{Username: "root", Uid: "0"}, nil
				}
				return nil, user.UnknownUserError(name)
			},
			lookupGroup: func(name string) (*user.Group, error) {
				if name == "root" {
					return &user.Group{Name: "root", Gid: "0"}, nil
				}
				return nil, user.UnknownGroupError(name)
			},
			chown: func(string, int, int) error { return nil },
		},
	}
}

func seedPatchManifest(t *testing.T, srv *NodeAgentServer, manifest string) {
	t.Helper()
	manifestPath := filepath.Join(srv.RootPath, kubeAPIServerManifestPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(manifestPath), 0o755))
	require.NoError(t, os.WriteFile(manifestPath, []byte(manifest), 0o600))
}

func listPatchBackups(t *testing.T, srv *NodeAgentServer) []string {
	t.Helper()
	backupDir := filepath.Join(srv.RootPath, apiServerManifestBackupDir)
	entries, err := os.ReadDir(backupDir)
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func seedPatchMirrorPodSequence(t *testing.T, srv *NodeAgentServer, uids ...string) {
	t.Helper()
	require.NotEmpty(t, uids)

	hostname, err := os.Hostname()
	require.NoError(t, err)
	require.NotEmpty(t, hostname)
	podName := "kube-apiserver-" + hostname

	reg, ok := srv.clientRegistry.(*fakeLocalClientRegistry)
	require.True(t, ok)
	fc := kubernetesfake.NewSimpleClientset()
	idx := atomic.Int32{}
	fc.PrependReactor("get", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		i := int(idx.Add(1) - 1)
		if i >= len(uids) {
			i = len(uids) - 1
		}
		uid := uids[i]
		if uid == "" {
			return true, nil, apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, podName)
		}
		return true, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: "kube-system", UID: types.UID(uid)},
		}, nil
	})
	reg.client = fc

	srv.apiServerReadyMaxAttempts = 10
	srv.apiServerReadyPollInterval = 5 * time.Millisecond
}
