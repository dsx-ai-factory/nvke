// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/hex"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	capdv1 "sigs.k8s.io/cluster-api/test/infrastructure/docker/api/v1beta2"
)

// newEKCert returns a DER certificate shaped like swtpm's EK certificate: a
// critical subjectAltName holding only a directoryName, which Go's x509
// verifier rejects as an unhandled critical extension.
func newEKCert(t *testing.T) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	dirName, err := asn1.Marshal(pkix.Name{CommonName: "swtpm"}.ToRDNSequence())
	if err != nil {
		t.Fatal(err)
	}
	san, err := asn1.Marshal([]asn1.RawValue{{Class: asn1.ClassContextSpecific, Tag: 4, IsCompound: true, Bytes: dirName}})
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:    big.NewInt(1),
		Subject:         pkix.Name{CommonName: "unknown"},
		NotBefore:       time.Now().Add(-time.Hour),
		NotAfter:        time.Now().Add(time.Hour),
		ExtraExtensions: []pkix.Extension{{Id: asn1.ObjectIdentifier{2, 5, 29, 17}, Critical: true, Value: san}},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

func TestEKPubHash(t *testing.T) {
	der := newEKCert(t)
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	if len(cert.UnhandledCriticalExtensions) == 0 {
		t.Fatal("the fixture should carry the critical subjectAltName swtpm writes")
	}
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)

	got, err := ekPubHash(der)
	if err != nil {
		t.Fatal(err)
	}
	if want := hex.EncodeToString(sum[:]); got != want {
		t.Fatalf("ekPubHash = %s, want the SHA-256 of the certificate's public key, %s", got, want)
	}

	if _, err := ekPubHash([]byte("not a certificate")); err == nil {
		t.Fatal("ekPubHash accepted bytes that are not a certificate")
	}
}

func TestMachineContainerName(t *testing.T) {
	tests := map[string]struct {
		cluster, machine, want string
	}{
		"machine named after its cluster": {cluster: "tenant", machine: "tenant-cp-abcde", want: "tenant-cp-abcde"},
		"machine with its own name":       {cluster: "tenant", machine: "cp-abcde", want: "tenant-cp-abcde"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := machineContainerName(tt.cluster, tt.machine); got != tt.want {
				t.Fatalf("machineContainerName(%q, %q) = %q, want %q", tt.cluster, tt.machine, got, tt.want)
			}
		})
	}
}

func TestDockerFileReader(t *testing.T) {
	content := []byte("certificate bytes")
	var archive bytes.Buffer
	writer := tar.NewWriter(&archive)
	if err := writer.WriteHeader(&tar.Header{Name: "ek.cert", Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/containers/node-a/archive" && r.URL.Query().Get("path") == ekCertPath:
			_, _ = w.Write(archive.Bytes())
		case r.URL.Path == "/containers/broken/archive":
			http.Error(w, "daemon error", http.StatusInternalServerError)
		default:
			http.Error(w, "no such container or path", http.StatusNotFound)
		}
	}))
	defer server.Close()
	reader := &dockerFileReader{client: server.Client(), baseURL: server.URL}

	got, err := reader.readEKCert(context.Background(), "node-a")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("readEKCert = %q, want %q", got, content)
	}
	if _, err := reader.readEKCert(context.Background(), "node-b"); !errors.Is(err, errEKCertNotFound) {
		t.Fatalf("readEKCert for a missing container = %v, want errEKCertNotFound", err)
	}
	if _, err := reader.readEKCert(context.Background(), "broken"); err == nil || errors.Is(err, errEKCertNotFound) {
		t.Fatalf("readEKCert for a daemon error = %v, want a different error", err)
	}
}

func TestTPMIdentityReconcile(t *testing.T) {
	der := newEKCert(t)
	hash, err := ekPubHash(der)
	if err != nil {
		t.Fatal(err)
	}
	tpmPath := tpmSpireAgentPath + hash

	tests := map[string]struct {
		annotations map[string]string
		readErr     error
		wantPath    string
		wantRead    bool
		wantRequeue bool
	}{
		"TPM machine gets its agent path": {
			annotations: map[string]string{annotationSpireAttestationMethod: "tpm"},
			wantPath:    tpmPath,
			wantRead:    true,
		},
		"join-token machine is left alone": {
			annotations: map[string]string{annotationSpireAttestationMethod: "joinToken"},
		},
		"TPM machine with an agent path is left alone": {
			annotations: map[string]string{annotationSpireAttestationMethod: "tpm", annotationSpireAgentIDPath: tpmSpireAgentPath + "existing"},
			wantPath:    tpmSpireAgentPath + "existing",
		},
		"TPM machine whose certificate is not written yet waits": {
			annotations: map[string]string{annotationSpireAttestationMethod: "tpm"},
			readErr:     errEKCertNotFound,
			wantRead:    true,
			wantRequeue: true,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := clusterv1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			if err := capdv1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			machine := &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{Namespace: "nvke", Name: "cp-abcde", UID: "machine-uid", Annotations: tt.annotations},
				Spec:       clusterv1.MachineSpec{ClusterName: "tenant"},
			}
			dockerMachine := &capdv1.DockerMachine{ //nolint:staticcheck // CAPD v1.13.6 still creates DockerMachine; migrate with #88.
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "nvke",
					Name:      "cp-abcde",
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: clusterv1.GroupVersion.String(), Kind: "Machine", Name: machine.Name, UID: machine.UID,
					}},
				},
			}
			k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(machine, dockerMachine).Build()

			var readContainer string
			reconciler := &tpmIdentityReconciler{
				Client: k8sClient,
				readEKCert: func(_ context.Context, container string) ([]byte, error) {
					readContainer = container
					return der, tt.readErr
				},
			}
			result, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "nvke", Name: "cp-abcde"}})
			if err != nil {
				t.Fatal(err)
			}

			if tt.wantRead && readContainer != "tenant-cp-abcde" {
				t.Fatalf("read the EK certificate from %q, want tenant-cp-abcde", readContainer)
			}
			if !tt.wantRead && readContainer != "" {
				t.Fatalf("read the EK certificate from %q, want no read", readContainer)
			}
			if gotRequeue := result.RequeueAfter > 0; gotRequeue != tt.wantRequeue {
				t.Fatalf("RequeueAfter = %s, want requeue %t", result.RequeueAfter, tt.wantRequeue)
			}
			got := &clusterv1.Machine{}
			if err := k8sClient.Get(context.Background(), types.NamespacedName{Namespace: "nvke", Name: "cp-abcde"}, got); err != nil {
				t.Fatal(err)
			}
			if path := got.Annotations[annotationSpireAgentIDPath]; path != tt.wantPath {
				t.Fatalf("agent path annotation = %q, want %q", path, tt.wantPath)
			}
		})
	}
}
