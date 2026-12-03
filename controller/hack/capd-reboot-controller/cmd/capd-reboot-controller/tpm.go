// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	capiutil "sigs.k8s.io/cluster-api/util"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	capdv1 "sigs.k8s.io/cluster-api/test/infrastructure/docker/api/v1beta2"
)

// A TPM node's SPIRE agent attests as spiffe://<trust domain>/spire/agent/tpm/<EK hash>,
// and the SPIRE server admits it only when the tpm-pubhashes allowlist holds that
// hash. The controller builds the allowlist from the agent path annotation on
// each Machine, which an infrastructure provider fills from the machine's EK
// certificate: CAPNICo does it on a site. CAPD has no TPM and reports nothing,
// so this reconciler reads the EK certificate swtpm writes inside the node
// container and annotates the Machine itself.
const (
	annotationSpireAttestationMethod = "nvke.nvidia.com/spire-attestation-method"
	annotationSpireAgentIDPath       = "nvke.nvidia.com/spire-agent-spiffe-id-path"
	spireAttestationMethodTPM        = "tpm"
	tpmSpireAgentPath                = "/spire/agent/tpm/"
	fieldOwnerCapdTPMIdentity        = "capd-tpm-identity"

	// ekCertPath is where the node image's local-init-tpm-state leaves the
	// DER-encoded EK certificate of the key the SPIRE TPM attestor uses.
	ekCertPath = "/var/lib/swtpm/ek.cert"
	// ekCertRetryInterval is how long to wait for a node container that has
	// not started, or has not yet run local-init-tpm-state.
	ekCertRetryInterval = 5 * time.Second
	// dockerSocket is the host Docker daemon, mounted into the pod the same way
	// the kind node mounts it for the CAPD controller.
	dockerSocket = "/var/run/docker.sock"
	// maxEKCertBytes bounds the read. An EK certificate is about 1 KiB.
	maxEKCertBytes = 64 << 10
)

// errEKCertNotFound means the container or its EK certificate does not exist yet.
var errEKCertNotFound = errors.New("EK certificate not found")

// ekCertReader returns the DER EK certificate from a node container.
type ekCertReader func(ctx context.Context, container string) ([]byte, error)

type tpmIdentityReconciler struct {
	client.Client
	readEKCert ekCertReader
}

func (r *tpmIdentityReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := ctrllog.FromContext(ctx)

	dockerMachine := &capdv1.DockerMachine{} //nolint:staticcheck // CAPD v1.13.6 still creates DockerMachine; migrate with #88.
	if err := r.Get(ctx, req.NamespacedName, dockerMachine); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	machine, err := capiutil.GetOwnerMachine(ctx, r.Client, dockerMachine.ObjectMeta)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get owner machine: %w", err)
	}
	if machine == nil || machine.Annotations[annotationSpireAttestationMethod] != spireAttestationMethodTPM {
		return ctrl.Result{}, nil
	}
	if path := machine.Annotations[annotationSpireAgentIDPath]; strings.HasPrefix(path, tpmSpireAgentPath) && path != tpmSpireAgentPath {
		return ctrl.Result{}, nil
	}

	container := machineContainerName(machine.Spec.ClusterName, machine.Name)
	der, err := r.readEKCert(ctx, container)
	if errors.Is(err, errEKCertNotFound) {
		log.V(1).Info("waiting for the node's EK certificate", "container", container)
		return ctrl.Result{RequeueAfter: ekCertRetryInterval}, nil
	}
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("read EK certificate from %s: %w", container, err)
	}
	hash, err := ekPubHash(der)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("EK certificate from %s: %w", container, err)
	}

	applyMachine := &clusterv1.Machine{
		TypeMeta: metav1.TypeMeta{APIVersion: clusterv1.GroupVersion.String(), Kind: "Machine"},
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   machine.Namespace,
			Name:        machine.Name,
			Annotations: map[string]string{annotationSpireAgentIDPath: tpmSpireAgentPath + hash},
		},
	}
	if err := r.Patch(ctx, applyMachine, client.Apply, client.FieldOwner(fieldOwnerCapdTPMIdentity), client.ForceOwnership); err != nil {
		return ctrl.Result{}, fmt.Errorf("apply machine annotation: %w", err)
	}
	log.Info("annotated machine with its TPM agent path", "machine", machine.Name, "container", container, "ekPubHash", hash)
	return ctrl.Result{}, nil
}

// ekPubHash returns the hash the SPIRE TPM attestor names an agent by: the
// hex SHA-256 of the EK public key in PKIX form.
func ekPubHash(der []byte) (string, error) {
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return "", fmt.Errorf("parse certificate: %w", err)
	}
	spki, err := x509.MarshalPKIXPublicKey(cert.PublicKey)
	if err != nil {
		return "", fmt.Errorf("marshal public key: %w", err)
	}
	sum := sha256.Sum256(spki)
	return hex.EncodeToString(sum[:]), nil
}

// machineContainerName is CAPD's name for a Machine's node container.
func machineContainerName(cluster, machine string) string {
	if strings.HasPrefix(machine, cluster) {
		return machine
	}
	return cluster + "-" + machine
}

// dockerFileReader reads one file from a container through the Docker Engine
// API's archive endpoint, which needs no exec and no Docker client library.
type dockerFileReader struct {
	client  *http.Client
	baseURL string
}

func newDockerFileReader(socket string) *dockerFileReader {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "unix", socket)
		},
	}
	return &dockerFileReader{client: &http.Client{Transport: transport, Timeout: 30 * time.Second}, baseURL: "http://docker"}
}

func (d *dockerFileReader) readFile(ctx context.Context, container, path string) ([]byte, error) {
	endpoint := d.baseURL + "/containers/" + url.PathEscape(container) + "/archive?" + url.Values{"path": {path}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("docker archive request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, errEKCertNotFound
	default:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("docker archive request: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}

	archive := tar.NewReader(resp.Body)
	header, err := archive.Next()
	if err != nil {
		return nil, fmt.Errorf("read archive: %w", err)
	}
	if header.Typeflag != tar.TypeReg {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	content, err := io.ReadAll(io.LimitReader(archive, maxEKCertBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if len(content) > maxEKCertBytes {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, maxEKCertBytes)
	}
	return content, nil
}

func (d *dockerFileReader) readEKCert(ctx context.Context, container string) ([]byte, error) {
	return d.readFile(ctx, container, ekCertPath)
}
