// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kube

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/dsx-ai-factory/nvke/controller/internal/constants"
)

// Concurrent teardown GET/PATCH sequences must fit within the hook release's
// five-second activity deadline, including after the initial burst is consumed.
func TestNewRuntimeClient_ConcurrentHookReleases(t *testing.T) {
	var patches atomic.Int32
	groupVersion := clusterv1.GroupVersion.String()
	group := metav1.APIGroup{
		Name: clusterv1.GroupVersion.Group,
		Versions: []metav1.GroupVersionForDiscovery{{
			GroupVersion: groupVersion, Version: clusterv1.GroupVersion.Version,
		}},
		PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: groupVersion, Version: clusterv1.GroupVersion.Version},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var response any
		switch r.URL.Path {
		case "/api":
			response = metav1.APIVersions{Versions: []string{"v1"}}
		case "/api/v1":
			response = metav1.APIResourceList{GroupVersion: "v1"}
		case "/apis":
			response = metav1.APIGroupList{Groups: []metav1.APIGroup{group}}
		case "/apis/" + group.Name:
			response = group
		case "/apis/" + groupVersion:
			response = metav1.APIResourceList{
				GroupVersion: groupVersion,
				APIResources: []metav1.APIResource{{Name: "machines", Kind: "Machine", Namespaced: true}},
			}
		default:
			if r.Method == http.MethodPatch {
				patches.Add(1)
			}
			response = &clusterv1.Machine{
				TypeMeta: metav1.TypeMeta{APIVersion: groupVersion, Kind: "Machine"},
				ObjectMeta: metav1.ObjectMeta{
					Name: path.Base(r.URL.Path), Namespace: "default", ResourceVersion: "1",
					Annotations: map[string]string{constants.NVKEPreTerminateHook: ""},
				},
			}
		}
		if err := json.NewEncoder(w).Encode(response); err != nil {
			t.Errorf("encode API response: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	kubeconfigPath := filepath.Join(t.TempDir(), "config")
	require.NoError(t, clientcmd.WriteToFile(clientcmdapi.Config{
		Clusters:       map[string]*clientcmdapi.Cluster{"test": {Server: server.URL}},
		Contexts:       map[string]*clientcmdapi.Context{"test": {Cluster: "test"}},
		CurrentContext: "test",
	}, kubeconfigPath))
	t.Setenv("KUBECONFIG", kubeconfigPath)
	k8sClient, err := NewRuntimeClient()
	require.NoError(t, err)

	// Resolve discovery before measuring the operation's deadline.
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "warmup"}, &clusterv1.Machine{}))
	const machines = 55
	for range 2 {
		results := make(chan error, machines)
		for i := range machines {
			go func() {
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				machine := &clusterv1.Machine{}
				if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: fmt.Sprintf("worker-%d", i)}, machine); err != nil {
					results <- err
					return
				}
				patch := client.MergeFromWithOptions(machine.DeepCopy(), client.MergeFromWithOptimisticLock{})
				delete(machine.Annotations, constants.NVKEPreTerminateHook)
				results <- k8sClient.Patch(ctx, machine, patch)
			}()
		}
		var releaseError error
		for range machines {
			if err := <-results; err != nil {
				releaseError = err
			}
		}
		require.NoError(t, releaseError)
	}
	require.EqualValues(t, 2*machines, patches.Load())
}
