// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package nvkedeploytest serves the Kubernetes API requests of an NVKE bundle deploy for tests.
package nvkedeploytest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"

	coordv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
)

// NewKubernetesAPI serves the Kubernetes API of a cluster that already holds its database
// credentials and returns the server URL. It calls onRequest for every request.
// The API rejects a credential write, so a deploy passes only when it reuses them.
func NewKubernetesAPI(t testing.TB, onRequest func()) string {
	t.Helper()
	secrets := map[string]map[string][]byte{
		"postgres":        {"username": []byte("postgres"), "password": []byte("test")},
		"temporal":        {"postgres-password": []byte("test")},
		"nvke-controller": {"database-connection-string": []byte("postgres://postgres:test@postgres-postgresql.postgres.svc.cluster.local:5432/nvke-controller?sslmode=disable")},
	}
	mux := http.NewServeMux()
	var lease *coordv1.Lease
	var leaseMu sync.Mutex
	const leases = "/apis/coordination.k8s.io/v1/namespaces/kube-system/leases"
	mux.HandleFunc(leases+"/", func(w http.ResponseWriter, r *http.Request) {
		leaseMu.Lock()
		defer leaseMu.Unlock()
		if lease == nil {
			http.NotFound(w, r)
			return
		}
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(lease)
		case http.MethodDelete:
			lease = nil
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected Lease method %s", r.Method)
		}
	})
	mux.HandleFunc("POST "+leases, func(w http.ResponseWriter, r *http.Request) {
		leaseMu.Lock()
		defer leaseMu.Unlock()
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read Lease: %v", err)
			http.Error(w, "read Lease", http.StatusBadRequest)
			return
		}
		lease = &coordv1.Lease{}
		_, _, err = scheme.Codecs.UniversalDeserializer().Decode(body, nil, lease)
		if err != nil {
			t.Errorf("decode Lease: %v", err)
			http.Error(w, "decode Lease", http.StatusBadRequest)
			return
		}
		lease.TypeMeta = metav1.TypeMeta{APIVersion: "coordination.k8s.io/v1", Kind: "Lease"}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(lease)
	})
	mux.HandleFunc("POST /api/v1/namespaces", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"AlreadyExists","code":409}`)
	})
	mux.HandleFunc("GET /api/v1/namespaces/{namespace}/secrets/nvke-database", func(w http.ResponseWriter, r *http.Request) {
		ns := r.PathValue("namespace")
		data, ok := secrets[ns]
		if !ok {
			t.Errorf("unexpected Secret namespace %s", ns)
			http.NotFound(w, r)
			return
		}
		secret := corev1.Secret{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
			ObjectMeta: metav1.ObjectMeta{Name: "nvke-database", Namespace: ns}, Data: data,
		}
		if err := json.NewEncoder(w).Encode(secret); err != nil {
			t.Errorf("write Secret: %v", err)
		}
	})
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		onRequest()
		w.Header().Set("Content-Type", "application/json")
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(api.Close)
	return api.URL
}

// WriteKubeconfig writes a kubeconfig at path that selects the API at server.
func WriteKubeconfig(path, server string) error {
	config := fmt.Sprintf("apiVersion: v1\nkind: Config\nclusters:\n- name: target\n  cluster:\n    server: %s\ncontexts:\n- name: target\n  context:\n    cluster: target\ncurrent-context: target\n", server)
	return os.WriteFile(path, []byte(config), 0o600)
}
