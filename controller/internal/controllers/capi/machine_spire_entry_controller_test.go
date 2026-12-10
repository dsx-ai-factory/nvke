// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package capi

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	spirev1alpha1 "github.com/spiffe/spire-controller-manager/api/v1alpha1"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/dsx-ai-factory/nvke/controller/internal/clients/shared"
	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/constants"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/keys"
)

func TestMachineSpireEntryControllerReconcileCreatesClusterStaticEntry(t *testing.T) {
	t.Parallel()
	const nodeID = "45f59791-87df-4e85-9430-e565166ad020"

	tests := map[string]struct {
		agentConnection string
		wantSpiffeID    string
	}{
		"legacy SPIFFE node keeps host path": {
			agentConnection: "spiffe",
			wantSpiffeID:    "spiffe://example.org/host/" + nodeID,
		},
		"TLS JWT node uses canonical DSX exchange path": {
			agentConnection: "spiffe-jwt",
			wantSpiffeID:    "spiffe://example.org/tenant/nke/service/node-agent/bm/" + nodeID,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			scheme := runtime.NewScheme()
			require.NoError(t, clusterv1.AddToScheme(scheme))
			require.NoError(t, spirev1alpha1.AddToScheme(scheme))

			machine := &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "worker-0",
					Namespace: "cluster-test",
					Annotations: map[string]string{
						keys.MachineHostID.String():                 nodeID,
						keys.MachineSpireAgentSpiffeIDPath.String(): "/spire/agent/tpm/test-hash",
						keys.MachineAgentConnection.String():        test.agentConnection,
					},
				},
			}
			controller := &MachineSpireEntryController{
				cfg: config.Config{
					SpireClassName: "spire",
					NodeAgent: config.NodeAgentConfig{TLSJWT: config.TLSJWTConfig{
						SubjectTenant:  "nke",
						SubjectService: "node-agent",
					}},
				},
				k8sClient:   fake.NewClientBuilder().WithScheme(scheme).WithObjects(machine).Build(),
				logger:      slog.New(slog.DiscardHandler),
				trustDomain: "example.org",
				nodes:       fakeNodeLister{},
			}

			_, err := controller.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{
				Namespace: "cluster-test",
				Name:      "worker-0",
			}})
			require.NoError(t, err)

			cse := &spirev1alpha1.ClusterStaticEntry{}
			err = controller.k8sClient.Get(t.Context(), types.NamespacedName{
				Name: machineSpireEntryName(nodeID),
			}, cse)
			require.NoError(t, err)
			require.Equal(t, test.wantSpiffeID, cse.Spec.SPIFFEID)
			require.Equal(t, "spiffe://example.org/spire/agent/tpm/test-hash", cse.Spec.ParentID)
		})
	}
}

func TestMachineSpireEntryControllerReconcileDeletesClusterStaticEntryWhenMachineDeleting(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clusterv1.AddToScheme(scheme))
	require.NoError(t, spirev1alpha1.AddToScheme(scheme))

	machine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "worker-0",
			Namespace: "cluster-test",
			Annotations: map[string]string{
				keys.MachineHostID.String(): "host-123",
			},
			Finalizers:        []string{"test.finalizer"},
			DeletionTimestamp: &metav1.Time{Time: metav1.Now().Time},
		},
	}

	cse := &spirev1alpha1.ClusterStaticEntry{
		ObjectMeta: metav1.ObjectMeta{
			Name: machineSpireEntryName("host-123"),
		},
	}

	controller := &MachineSpireEntryController{
		k8sClient: fake.NewClientBuilder().WithScheme(scheme).WithObjects(machine, cse).Build(),
		logger:    slog.New(slog.DiscardHandler),
	}

	_, err := controller.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{
		Namespace: "cluster-test",
		Name:      "worker-0",
	}})
	require.NoError(t, err)

	err = controller.k8sClient.Get(context.Background(), types.NamespacedName{Name: cse.Name}, &spirev1alpha1.ClusterStaticEntry{})
	require.Error(t, err)
	require.True(t, apierrors.IsNotFound(err))
}

func TestUnit_MachineSpireEntrySurvivesNVKEPreTerminateHook(t *testing.T) {
	t.Parallel()
	machine := testSpireMachine(true)
	machine.Annotations[constants.NVKEPreTerminateHook] = ""
	machine.Annotations[clusterv1.PreTerminateDeleteHookAnnotationPrefix+"/peer"] = ""
	entry := testSpireEntry(testTPMParent, true, time.Now())
	controller := newTestSpireEntryController(t, machine, entry)
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(machine)}

	_, err := controller.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.True(t, entryExists(t, controller.k8sClient, entry.Name))

	require.NoError(t, controller.k8sClient.Get(t.Context(), req.NamespacedName, machine))
	delete(machine.Annotations, constants.NVKEPreTerminateHook)
	require.NoError(t, controller.k8sClient.Update(t.Context(), machine))

	_, err = controller.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.False(t, entryExists(t, controller.k8sClient, entry.Name))
}

const (
	scopedNodeID    = "45f59791-87df-4e85-9430-e565166ad020"
	scopedClusterID = "4f6c1c1e-0000-4000-8000-000000000001"
)

// newScopedEntryController returns a controller holding a Machine whose node pinned a cluster-scoped identity, with
// the given extra annotations, and any other objects.
func newScopedEntryController(t *testing.T, annotations map[string]string, objects ...client.Object) *MachineSpireEntryController {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clusterv1.AddToScheme(scheme))
	require.NoError(t, spirev1alpha1.AddToScheme(scheme))
	machine := &clusterv1.Machine{ObjectMeta: metav1.ObjectMeta{
		Name:      "cp-0",
		Namespace: "cluster-test",
		Annotations: map[string]string{
			keys.MachineHostID.String():                 scopedNodeID,
			keys.MachineSpireAgentSpiffeIDPath.String(): "/spire/agent/tpm/test-hash",
			keys.MachineAgentIdentityCluster.String():   scopedClusterID,
		},
	}}
	for key, value := range annotations {
		machine.Annotations[key] = value
	}
	return &MachineSpireEntryController{
		cfg: config.Config{
			SpireClassName: "spire",
			NodeAgent: config.NodeAgentConfig{TLSJWT: config.TLSJWTConfig{
				SubjectTenant:  "nke",
				SubjectService: "node-agent",
			}},
		},
		k8sClient:   fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(objects, machine)...).Build(),
		logger:      slog.New(slog.DiscardHandler),
		trustDomain: "example.org",
		nodes:       fakeNodeLister{},
		registeredPaths: func(_ context.Context, parentID string) ([]string, error) {
			require.Equal(t, "spiffe://example.org/spire/agent/tpm/test-hash", parentID)
			return nil, nil // SPIRE has removed the entry
		},
	}
}

func reconcileScopedMachine(t *testing.T, controller *MachineSpireEntryController) {
	t.Helper()
	_, err := controller.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "cluster-test", Name: "cp-0"}})
	require.NoError(t, err)
}

func TestMachineSpireEntryControllerRegistersTheClusterScopedIdentity(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		agentConnection string
		wantSpiffeID    string
	}{
		"SPIFFE mTLS node: no tenant": {
			agentConnection: "spiffe",
			wantSpiffeID:    "spiffe://example.org/cp-node-agent/cluster/" + scopedClusterID + "/bm/" + scopedNodeID,
		},
		"TLS-JWT node: the DSX exchange path": {
			agentConnection: "spiffe-jwt",
			wantSpiffeID:    "spiffe://example.org/tenant/nke/service/cp-node-agent/cluster/" + scopedClusterID + "/bm/" + scopedNodeID,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			controller := newScopedEntryController(t, map[string]string{
				keys.MachineAgentConnection.String(): test.agentConnection,
				shared.ClusterScopedSpireEntryHook:   "nvke",
			})

			reconcileScopedMachine(t, controller)

			cse := &spirev1alpha1.ClusterStaticEntry{}
			require.NoError(t, controller.k8sClient.Get(t.Context(), types.NamespacedName{Name: machineSpireEntryName(scopedNodeID)}, cse))
			require.Equal(t, test.wantSpiffeID, cse.Spec.SPIFFEID)
			require.Equal(t, scopedNodeID, entryNodeID(cse), "the orphan sweep still finds the node")
		})
	}
}

func TestMachineSpireEntryControllerWaitsForTheHookBeforeAClusterScopedIdentity(t *testing.T) {
	t.Parallel()
	controller := newScopedEntryController(t, map[string]string{keys.MachineAgentConnection.String(): "spiffe"})

	reconcileScopedMachine(t, controller)

	err := controller.k8sClient.Get(t.Context(), types.NamespacedName{Name: machineSpireEntryName(scopedNodeID)}, &spirev1alpha1.ClusterStaticEntry{})
	require.True(t, apierrors.IsNotFound(err), "without the hook, the host could be released while the entry lives")
}

func TestMachineSpireEntryControllerReleasesTheHostOnlyAfterDeletingTheEntry(t *testing.T) {
	t.Parallel()
	entry := &spirev1alpha1.ClusterStaticEntry{ObjectMeta: metav1.ObjectMeta{Name: machineSpireEntryName(scopedNodeID)}}

	t.Run("entry deleted, then hook released", func(t *testing.T) {
		t.Parallel()
		controller := newScopedEntryController(t, map[string]string{shared.ClusterScopedSpireEntryHook: "nvke"}, entry.DeepCopy())
		deleteScopedMachine(t, controller)

		reconcileScopedMachine(t, controller)

		err := controller.k8sClient.Get(t.Context(), types.NamespacedName{Name: entry.Name}, &spirev1alpha1.ClusterStaticEntry{})
		require.True(t, apierrors.IsNotFound(err))
		require.NotContains(t, getScopedMachine(t, controller).Annotations, shared.ClusterScopedSpireEntryHook)
	})

	t.Run("hook kept when the entry cannot be deleted", func(t *testing.T) {
		t.Parallel()
		controller := newScopedEntryController(t, map[string]string{shared.ClusterScopedSpireEntryHook: "nvke"}, entry.DeepCopy())
		deleteScopedMachine(t, controller)
		controller.k8sClient = interceptor.NewClient(controller.k8sClient.(client.WithWatch), interceptor.Funcs{
			Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
				return errors.New("apiserver unavailable")
			},
		})

		_, err := controller.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "cluster-test", Name: "cp-0"}})

		require.ErrorContains(t, err, "apiserver unavailable")
		require.Contains(t, getScopedMachine(t, controller).Annotations, shared.ClusterScopedSpireEntryHook)
	})

	t.Run("hook kept while SPIRE still serves the entry", func(t *testing.T) {
		t.Parallel()
		controller := newScopedEntryController(t, map[string]string{shared.ClusterScopedSpireEntryHook: "nvke"}, entry.DeepCopy())
		deleteScopedMachine(t, controller)
		controller.registeredPaths = func(context.Context, string) ([]string, error) {
			return []string{"/spire/agent/other", "/tenant/nke/service/cp-node-agent/cluster/" + scopedClusterID + "/bm/" + scopedNodeID}, nil
		}

		result, err := controller.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "cluster-test", Name: "cp-0"}})

		require.NoError(t, err)
		require.Equal(t, spireEntryRemovalPoll, result.RequeueAfter)
		require.Contains(t, getScopedMachine(t, controller).Annotations, shared.ClusterScopedSpireEntryHook)
	})

	t.Run("hook released when the Machine never had a SPIRE parent", func(t *testing.T) {
		t.Parallel()
		controller := newScopedEntryController(t, map[string]string{shared.ClusterScopedSpireEntryHook: "nvke"})
		machine := getScopedMachine(t, controller)
		delete(machine.Annotations, keys.MachineSpireAgentSpiffeIDPath.String())
		require.NoError(t, controller.k8sClient.Update(t.Context(), machine))
		deleteScopedMachine(t, controller)
		controller.registeredPaths = func(context.Context, string) ([]string, error) {
			return nil, errors.New("no parent to ask SPIRE about")
		}

		reconcileScopedMachine(t, controller)

		require.NotContains(t, getScopedMachine(t, controller).Annotations, shared.ClusterScopedSpireEntryHook)
	})

	t.Run("hook kept when SPIRE cannot be read", func(t *testing.T) {
		t.Parallel()
		controller := newScopedEntryController(t, map[string]string{shared.ClusterScopedSpireEntryHook: "nvke"}, entry.DeepCopy())
		deleteScopedMachine(t, controller)
		controller.registeredPaths = func(context.Context, string) ([]string, error) {
			return nil, errors.New("spire server unavailable")
		}

		_, err := controller.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "cluster-test", Name: "cp-0"}})

		require.ErrorContains(t, err, "spire server unavailable")
		require.Contains(t, getScopedMachine(t, controller).Annotations, shared.ClusterScopedSpireEntryHook)
	})

	t.Run("hook kept when the host-id is gone", func(t *testing.T) {
		t.Parallel()
		controller := newScopedEntryController(t, map[string]string{shared.ClusterScopedSpireEntryHook: "nvke"}, entry.DeepCopy())
		machine := getScopedMachine(t, controller)
		delete(machine.Annotations, keys.MachineHostID.String())
		require.NoError(t, controller.k8sClient.Update(t.Context(), machine))
		deleteScopedMachine(t, controller)

		reconcileScopedMachine(t, controller)

		require.Contains(t, getScopedMachine(t, controller).Annotations, shared.ClusterScopedSpireEntryHook)
	})
}

func deleteScopedMachine(t *testing.T, controller *MachineSpireEntryController) {
	t.Helper()
	machine := getScopedMachine(t, controller)
	machine.Finalizers = []string{"machine.cluster.x-k8s.io"} // what Cluster API holds while the hook blocks it
	require.NoError(t, controller.k8sClient.Update(t.Context(), machine))
	require.NoError(t, controller.k8sClient.Delete(t.Context(), machine))
}

func getScopedMachine(t *testing.T, controller *MachineSpireEntryController) *clusterv1.Machine {
	t.Helper()
	machine := &clusterv1.Machine{}
	require.NoError(t, controller.k8sClient.Get(t.Context(), types.NamespacedName{Namespace: "cluster-test", Name: "cp-0"}, machine))
	return machine
}

// TestMachineSpireEntryControllerReconcileWaitsForAgentConnection covers a
// Machine created before the controller wrote agent-connection: it gets no
// entry until the backfill sets the annotation, whose update reconciles it.
func TestMachineSpireEntryControllerReconcileWaitsForAgentConnection(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clusterv1.AddToScheme(scheme))
	require.NoError(t, spirev1alpha1.AddToScheme(scheme))

	const nodeID = "45f59791-87df-4e85-9430-e565166ad020"
	machine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "worker-0",
			Namespace: "cluster-test",
			Annotations: map[string]string{
				keys.MachineHostID.String():                 nodeID,
				keys.MachineSpireAgentSpiffeIDPath.String(): "/spire/agent/tpm/test-hash",
			},
		},
	}
	controller := &MachineSpireEntryController{
		k8sClient:   fake.NewClientBuilder().WithScheme(scheme).WithObjects(machine).Build(),
		logger:      slog.New(slog.DiscardHandler),
		trustDomain: "example.org",
	}

	result, err := controller.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{
		Namespace: "cluster-test",
		Name:      "worker-0",
	}})
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, result)

	err = controller.k8sClient.Get(t.Context(), types.NamespacedName{Name: machineSpireEntryName(nodeID)}, &spirev1alpha1.ClusterStaticEntry{})
	require.True(t, apierrors.IsNotFound(err))
}

const (
	testTPMParent      = "spiffe://example.org/spire/agent/tpm/test-hash"
	testOtherTPMParent = "spiffe://example.org/spire/agent/tpm/other-hash"
	testNewHostID      = "45f59791-87df-4e85-9430-e565166ad020"
	testOldHostID      = "0b9c1f0e-3a5d-4c55-9a51-0d6a3d2f8e11"
)

func testSpireEntry(parentID string, managed bool, created time.Time) *spirev1alpha1.ClusterStaticEntry {
	const hostID = testOldHostID
	entry := &spirev1alpha1.ClusterStaticEntry{
		ObjectMeta: metav1.ObjectMeta{
			Name:              machineSpireEntryName(hostID),
			CreationTimestamp: metav1.NewTime(created),
		},
		Spec: spirev1alpha1.ClusterStaticEntrySpec{
			ParentID:  parentID,
			Selectors: []string{"unix:uid:0"},
			SPIFFEID:  "spiffe://example.org/host/" + hostID,
		},
	}
	if managed {
		entry.Labels = map[string]string{keys.ManagedBy.String(): constants.FieldManagerMachineSpireEntry}
	}
	return entry
}

func testRenamedSpireEntry(entry *spirev1alpha1.ClusterStaticEntry, name string) *spirev1alpha1.ClusterStaticEntry {
	entry.Name = name
	return entry
}

func testSpiffeIDSpireEntry(entry *spirev1alpha1.ClusterStaticEntry, spiffeID string) *spirev1alpha1.ClusterStaticEntry {
	entry.Spec.SPIFFEID = spiffeID
	return entry
}

func testNode(id string, deleting bool) db.Node {
	node := db.Node{ID: uuid.MustParse(id)}
	node.Conditions.Deleting = db.NewCondition(deleting, "")
	return node
}

type fakeNodeLister struct {
	nodes []db.Node
	err   error
}

func (f fakeNodeLister) ListNodes(context.Context, db.NodeFilters) ([]db.Node, error) {
	return f.nodes, f.err
}

func testLegacyCWESpireEntry(entry *spirev1alpha1.ClusterStaticEntry) *spirev1alpha1.ClusterStaticEntry {
	entry.Labels = map[string]string{keys.ManagedBy.Legacy(): legacyCWEManagedBy}
	return entry
}

func testSpireMachine(deleting bool) *clusterv1.Machine {
	machine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "worker-old",
			Namespace:   "cluster-old",
			Annotations: map[string]string{keys.MachineHostID.String(): testOldHostID},
		},
	}
	if deleting {
		machine.Finalizers = []string{"test.finalizer"}
		machine.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	}
	return machine
}

func newTestSpireEntryController(t *testing.T, objs ...client.Object) *MachineSpireEntryController {
	t.Helper()
	return newTestSpireEntryControllerWithInterceptor(t, interceptor.Funcs{}, objs...)
}

func newTestSpireEntryControllerWithInterceptor(t *testing.T, funcs interceptor.Funcs, objs ...client.Object) *MachineSpireEntryController {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clusterv1.AddToScheme(scheme))
	require.NoError(t, spirev1alpha1.AddToScheme(scheme))
	return &MachineSpireEntryController{
		cfg:         config.Config{SpireClassName: "spire"},
		k8sClient:   fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithInterceptorFuncs(funcs).Build(),
		logger:      slog.New(slog.DiscardHandler),
		trustDomain: "example.org",
		nodes:       fakeNodeLister{},
	}
}

func entryExists(t *testing.T, c client.Client, name string) bool {
	t.Helper()
	err := c.Get(t.Context(), types.NamespacedName{Name: name}, &spirev1alpha1.ClusterStaticEntry{})
	if apierrors.IsNotFound(err) {
		return false
	}
	require.NoError(t, err)
	return true
}

func TestMachineSpireEntryControllerReconcileCleansUpSiblingEntries(t *testing.T) {
	t.Parallel()
	old := time.Now().Add(-48 * time.Hour)

	tests := map[string]struct {
		objs        []client.Object
		nodes       []db.Node
		wantRemoved []string
		wantKept    []string
	}{
		"sibling of an adopted node with a record and no Machine is kept": {
			objs:     []client.Object{testSpireEntry(testTPMParent, true, old)},
			nodes:    []db.Node{testNode(testOldHostID, false)},
			wantKept: []string{machineSpireEntryName(testOldHostID)},
		},
		"sibling whose node record is deleting is kept": {
			objs:     []client.Object{testSpireEntry(testTPMParent, true, old)},
			nodes:    []db.Node{testNode(testOldHostID, true)},
			wantKept: []string{machineSpireEntryName(testOldHostID)},
		},
		"orphan sibling with same parent is deleted": {
			objs:        []client.Object{testSpireEntry(testTPMParent, true, old)},
			wantRemoved: []string{machineSpireEntryName(testOldHostID)},
		},
		"sibling whose Machine exists without a node record is deleted": {
			objs:        []client.Object{testSpireEntry(testTPMParent, true, old), testSpireMachine(false)},
			wantRemoved: []string{machineSpireEntryName(testOldHostID)},
		},
		"unmanaged entry with same parent is kept": {
			objs:     []client.Object{testSpireEntry(testTPMParent, false, old)},
			wantKept: []string{machineSpireEntryName(testOldHostID)},
		},
		"orphan sibling labeled by the pre-import CWE is deleted": {
			objs:        []client.Object{testLegacyCWESpireEntry(testSpireEntry(testTPMParent, false, old))},
			wantRemoved: []string{machineSpireEntryName(testOldHostID)},
		},
		"managed entry with a different parent is untouched": {
			objs:     []client.Object{testSpireEntry(testOtherTPMParent, true, old)},
			wantKept: []string{machineSpireEntryName(testOldHostID)},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			machine := &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "worker-0",
					Namespace: "cluster-test",
					Annotations: map[string]string{
						keys.MachineHostID.String():                 testNewHostID,
						keys.MachineSpireAgentSpiffeIDPath.String(): "/spire/agent/tpm/test-hash",
						keys.MachineAgentConnection.String():        "spiffe",
					},
				},
			}
			controller := newTestSpireEntryController(t, append(test.objs, machine)...)
			controller.nodes = fakeNodeLister{nodes: test.nodes}

			_, err := controller.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{
				Namespace: "cluster-test",
				Name:      "worker-0",
			}})
			require.NoError(t, err)

			require.True(t, entryExists(t, controller.k8sClient, machineSpireEntryName(testNewHostID)))
			for _, name := range test.wantRemoved {
				require.False(t, entryExists(t, controller.k8sClient, name), "entry %s should be deleted", name)
			}
			for _, name := range test.wantKept {
				require.True(t, entryExists(t, controller.k8sClient, name), "entry %s should be kept", name)
			}
		})
	}
}

func TestMachineSpireEntryControllerSweepOrphanedEntries(t *testing.T) {
	t.Parallel()
	now := time.Now()
	old := now.Add(-2 * orphanEntryGracePeriod)
	fresh := now.Add(-orphanEntryGracePeriod / 2)

	tests := map[string]struct {
		objs        []client.Object
		nodes       []db.Node
		noLiveNodes bool
		wantRemoved bool
	}{
		"old entry is kept when there is no node record": {
			objs:        []client.Object{testSpireEntry(testTPMParent, true, old), testSpireMachine(false)},
			noLiveNodes: true,
		},
		"old managed entry without a node record is deleted": {
			objs:        []client.Object{testSpireEntry(testTPMParent, true, old)},
			wantRemoved: true,
		},
		"old entry whose Machine exists without a node record is deleted": {
			objs:        []client.Object{testSpireEntry(testTPMParent, true, old), testSpireMachine(false)},
			wantRemoved: true,
		},
		"entry inside the grace period is kept": {
			objs: []client.Object{testSpireEntry(testTPMParent, true, fresh)},
		},
		"old entry of an adopted node with a record and no Machine is kept": {
			objs:  []client.Object{testSpireEntry(testTPMParent, true, old)},
			nodes: []db.Node{testNode(testOldHostID, false)},
		},
		"old entry whose node record is deleting is kept": {
			objs:  []client.Object{testSpireEntry(testTPMParent, true, old)},
			nodes: []db.Node{testNode(testOldHostID, true)},
		},
		"operator entry under any name is kept by the node its SPIFFE ID names": {
			objs:  []client.Object{testRenamedSpireEntry(testSpireEntry(testTPMParent, true, old), "adopted-cp-0")},
			nodes: []db.Node{testNode(testOldHostID, false)},
		},
		"TLS JWT entry of a recorded node is kept": {
			objs: []client.Object{testSpiffeIDSpireEntry(testSpireEntry(testTPMParent, true, old),
				"spiffe://example.org/tenant/nke/service/node-agent/bm/"+testOldHostID)},
			nodes: []db.Node{testNode(testOldHostID, false)},
		},
		"entry named for a live node whose SPIFFE ID names no node is deleted": {
			objs:        []client.Object{testSpiffeIDSpireEntry(testSpireEntry(testTPMParent, true, old), "spiffe://example.org/host/not-a-node")},
			nodes:       []db.Node{testNode(testOldHostID, false)},
			wantRemoved: true,
		},
		"unmanaged entry is kept": {
			objs: []client.Object{testSpireEntry(testTPMParent, false, old)},
		},
		"old entry labeled by the pre-import CWE without a node record is deleted": {
			objs:        []client.Object{testLegacyCWESpireEntry(testSpireEntry(testTPMParent, false, old))},
			wantRemoved: true,
		},
		"entry labeled by the pre-import CWE with a node record is kept": {
			objs:  []client.Object{testLegacyCWESpireEntry(testSpireEntry(testTPMParent, false, old))},
			nodes: []db.Node{testNode(testOldHostID, false)},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			nodes := test.nodes
			if !test.noLiveNodes {
				nodes = append(nodes, testNode(testNewHostID, false))
			}
			controller := newTestSpireEntryController(t, test.objs...)
			controller.nodes = fakeNodeLister{nodes: nodes}

			require.NoError(t, controller.sweepOrphanedEntries(t.Context(), now))

			name := machineSpireEntryName(testOldHostID)
			for _, obj := range test.objs {
				if entry, ok := obj.(*spirev1alpha1.ClusterStaticEntry); ok {
					name = entry.Name
				}
			}
			require.Equal(t, !test.wantRemoved, entryExists(t, controller.k8sClient, name))
		})
	}
}

func TestMachineSpireEntryControllerSweepContinuesPastDeleteErrors(t *testing.T) {
	t.Parallel()
	old := time.Now().Add(-2 * orphanEntryGracePeriod)
	failing := testSpireEntry(testTPMParent, true, old)
	failing.Name = "host-failing"
	orphan := testSpireEntry(testTPMParent, true, old)
	errDenied := errors.New("denied")
	controller := newTestSpireEntryControllerWithInterceptor(t, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if obj.GetName() == failing.Name {
				return errDenied
			}
			return c.Delete(ctx, obj, opts...)
		},
	}, failing, orphan)
	controller.nodes = fakeNodeLister{nodes: []db.Node{testNode(testNewHostID, false)}}

	err := controller.sweepOrphanedEntries(t.Context(), time.Now())

	require.ErrorIs(t, err, errDenied)
	require.True(t, entryExists(t, controller.k8sClient, failing.Name))
	require.False(t, entryExists(t, controller.k8sClient, orphan.Name))
}

func TestIsManagedHostEntry(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		name   string
		labels map[string]string
		want   bool
	}{
		"current label":                          {name: "host-a", labels: map[string]string{keys.ManagedBy.String(): constants.FieldManagerMachineSpireEntry}, want: true},
		"current value under legacy key":         {name: "host-a", labels: map[string]string{keys.ManagedBy.Legacy(): constants.FieldManagerMachineSpireEntry}, want: true},
		"pre-import CWE host entry":              {name: "host-a", labels: map[string]string{keys.ManagedBy.Legacy(): legacyCWEManagedBy}, want: true},
		"pre-import CWE label on non-host name":  {name: "bootstrap-a", labels: map[string]string{keys.ManagedBy.Legacy(): legacyCWEManagedBy}},
		"pre-import CWE value under current key": {name: "host-a", labels: map[string]string{keys.ManagedBy.String(): legacyCWEManagedBy}},
		"other manager":                          {name: "host-a", labels: map[string]string{keys.ManagedBy.String(): "someone-else"}},
		"no labels":                              {name: "host-a"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			entry := &spirev1alpha1.ClusterStaticEntry{ObjectMeta: metav1.ObjectMeta{Name: test.name, Labels: test.labels}}
			require.Equal(t, test.want, isManagedHostEntry(entry))
		})
	}
}

func TestMachineSpireEntryControllerNodeListErrors(t *testing.T) {
	t.Parallel()
	old := time.Now().Add(-2 * orphanEntryGracePeriod)
	errDB := errors.New("database unavailable")

	t.Run("sweep deletes nothing", func(t *testing.T) {
		t.Parallel()
		controller := newTestSpireEntryController(t, testSpireEntry(testTPMParent, true, old))
		controller.nodes = fakeNodeLister{err: errDB}

		require.ErrorIs(t, controller.sweepOrphanedEntries(t.Context(), time.Now()), errDB)
		require.True(t, entryExists(t, controller.k8sClient, machineSpireEntryName(testOldHostID)))
	})

	t.Run("sibling cleanup deletes nothing", func(t *testing.T) {
		t.Parallel()
		machine := &clusterv1.Machine{ObjectMeta: metav1.ObjectMeta{
			Name:      "worker-0",
			Namespace: "cluster-test",
			Annotations: map[string]string{
				keys.MachineHostID.String():                 testNewHostID,
				keys.MachineSpireAgentSpiffeIDPath.String(): "/spire/agent/tpm/test-hash",
				keys.MachineAgentConnection.String():        "spiffe",
			},
		}}
		controller := newTestSpireEntryController(t, testSpireEntry(testTPMParent, true, old), machine)
		controller.nodes = fakeNodeLister{err: errDB}

		_, err := controller.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "cluster-test", Name: "worker-0"}})

		require.ErrorIs(t, err, errDB)
		require.True(t, entryExists(t, controller.k8sClient, machineSpireEntryName(testOldHostID)))
	})
}

func TestEntryNodeID(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		spiffeID string
		want     string
	}{
		"host path":                {spiffeID: "spiffe://example.org/host/" + testOldHostID, want: testOldHostID},
		"TLS JWT path":             {spiffeID: "spiffe://example.org/tenant/nke/service/node-agent/bm/" + testOldHostID, want: testOldHostID},
		"upper-case ID normalized": {spiffeID: "spiffe://example.org/host/0B9C1F0E-3A5D-4C55-9A51-0D6A3D2F8E11", want: testOldHostID},
		"no node ID":               {spiffeID: "spiffe://example.org/host/worker-0"},
		"not a SPIFFE ID":          {spiffeID: "host/" + testOldHostID},
		"empty":                    {},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			entry := &spirev1alpha1.ClusterStaticEntry{Spec: spirev1alpha1.ClusterStaticEntrySpec{SPIFFEID: test.spiffeID}}
			require.Equal(t, test.want, entryNodeID(entry))
		})
	}
}
