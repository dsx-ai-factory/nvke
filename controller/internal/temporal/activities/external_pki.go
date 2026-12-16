// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package activities

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/client-go/tools/clientcmd"

	nvkeproto "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"

	"github.com/dsx-ai-factory/nvke/controller/internal/agent"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

const (
	// externalPKIErrorType is the Temporal error type of every non-retryable external-PKI failure.
	externalPKIErrorType = "ExternalPKIFailed"

	// externalPKILifetimeTolerance is how far a cluster CA's lifetime, or its expiry, may stray from what caTTL
	// predicts. It covers Vault backdating NotBefore (not_before_duration, 30s by default), the seconds between
	// signing and kubeadm init, and clock skew between Vault, the node and the controller. A CA kubeadm self-signed
	// lives ten years, far outside it unless caTTL is itself about ten years.
	externalPKILifetimeTolerance = 5 * time.Minute
)

// externalPKICAs returns the credentials InspectKubernetesCertificates reports for the CAs Vault signs, with the
// label their common names carry (agent/internal/externalpki.CommonName).
func externalPKICAs() []struct{ credential, label string } {
	return []struct{ credential, label string }{
		{"kubernetes-ca", "kubernetes"},
		{"etcd-ca", "etcd"},
		{"front-proxy-ca", "front-proxy"},
	}
}

// externalPKICommonName is the common name the agent gives the cluster's CA with this label, and the only one the
// cluster's Vault policy lets it sign.
func externalPKICommonName(clusterID uuid.UUID, label string) string {
	return clusterID.String() + "-" + label + "-ca"
}

func externalPKIError(format string, args ...any) error {
	return temporal.NewNonRetryableApplicationError(fmt.Sprintf(format, args...), externalPKIErrorType, nil)
}

// kubeadmInitExternalPKI returns the external-PKI option for the cluster's kubeadm init, or nil when the cluster
// has none pinned. Everything that decides which root the CAs chain to comes from the value pinned on the cluster;
// only how to reach Vault, its address and CA bundle, comes from the live pki configuration, whether or not pki is
// still enabled, which only decides whether new clusters may ask for external PKI. It fails, without retry, when the
// configuration has no Vault address or the node's agent would ignore the option: kubeadm would then self-sign the
// CAs, which an external-PKI cluster must never get.
func (a *Activities) kubeadmInitExternalPKI(ctx context.Context, cluster db.Cluster, node db.Node) (*nvkeproto.ExternalPKI, error) {
	pinned := cluster.ExternalPKI
	if pinned == nil {
		return nil, nil //nolint:nilnil // no external PKI is not an error, and there is no option to send.
	}
	if a.pki.Vault.Address == "" {
		return nil, externalPKIError("cluster %s was created with its CAs signed by Vault, but pki.vault.address is empty in "+
			"nvke-controller-config, so the controller does not know how to reach Vault; set it to initialize the cluster", cluster.ID)
	}
	supported, err := a.nodeAgentClient.SupportsKubeadmInitExternalPKI(ctx, node)
	if err != nil {
		return nil, fmt.Errorf("failed to check whether node %s can have the cluster CAs signed by Vault: %w", node.Name, err)
	}
	if !supported {
		return nil, externalPKIError("node %s %s", node.Name, agent.ErrExternalPKIUnsupported)
	}
	return &nvkeproto.ExternalPKI{
		VaultAddress:   a.pki.Vault.Address,
		VaultNamespace: pinned.VaultNamespace,
		VaultCaPem:     a.pki.Vault.CABundle,
		JwtAuthMount:   pinned.JWTAuthMount,
		JwtRole:        pinned.VaultRole,
		JwtAudience:    pinned.AgentAudience,
		PkiMount:       pinned.PKIMount,
		RootIssuerId:   pinned.RootIssuerID,
		RootCertSha384: pinned.RootCertSHA384,
		ClusterUuid:    cluster.ID.String(),
		CaTtlSeconds:   pinned.CATTLSeconds,
	}, nil
}

// kubeadmInitError wraps an ExecuteKubeadmInit failure. With external PKI, an agent that refuses the option
// (InvalidArgument, FailedPrecondition) or cannot take it refuses it again on every retry, so the failure is not
// retried.
func kubeadmInitError(node db.Node, req *nvkeproto.KubeadmInitRequest, err error) error {
	if req.GetExternalPki() != nil {
		if errors.Is(err, agent.ErrExternalPKIUnsupported) {
			return temporal.NewNonRetryableApplicationError(err.Error(), externalPKIErrorType, err)
		}
		switch status.Code(err) { //nolint:exhaustive // the default keeps every other code retryable
		case codes.InvalidArgument, codes.FailedPrecondition:
			return temporal.NewNonRetryableApplicationError(
				fmt.Sprintf("node %s refused kubeadm init with external PKI: %v", node.Name, err), externalPKIErrorType, err,
			)
		}
	}
	return fmt.Errorf("failed to execute kubeadm init on node %s: %w", node.Name, err)
}

// VerifyExternalPKIInput names the cluster and the node it was initialized on.
type VerifyExternalPKIInput struct {
	ClusterID     uuid.UUID
	InitialNodeID uuid.UUID
}

// VerifyExternalPKI checks, after kubeadm init, that a cluster with external PKI got the CAs Vault signed rather
// than ones kubeadm self-signed. It does nothing for a cluster without external PKI. A check that fails is not
// retried: the CAs are on disk and served, and only someone looking at the cluster can decide what to do. It sets
// no provisioning condition message, so a cluster without external PKI never shows one about Vault.
func (a *Activities) VerifyExternalPKI(ctx context.Context, input VerifyExternalPKIInput) error {
	cluster, err := a.db.GetCluster(ctx, input.ClusterID)
	if err != nil {
		return fmt.Errorf("failed to get cluster: %w", err)
	}
	if cluster.ExternalPKI == nil {
		return nil
	}
	node, err := a.db.GetNode(ctx, input.InitialNodeID)
	if err != nil {
		return fmt.Errorf("failed to get initial control plane node: %w", err)
	}

	kubeconfig, err := a.nodeAgentClient.GetKubeconfig(ctx, node)
	if err != nil {
		return fmt.Errorf("failed to get the admin kubeconfig from node %s: %w", node.Name, err)
	}
	inspection, err := a.nodeAgentClient.InspectKubernetesCertificates(ctx, node)
	if status.Code(err) == codes.Unimplemented {
		return externalPKIError("node %s runs an agent that cannot report its certificates, so the cluster CAs "+
			"cannot be checked: %v", node.Name, err)
	}
	if err != nil {
		return fmt.Errorf("failed to inspect the certificates on node %s: %w", node.Name, err)
	}

	if err := checkExternalPKICAs(*cluster.ExternalPKI, cluster.ID, []byte(kubeconfig), inspection, time.Now()); err != nil {
		return externalPKIError("cluster %s on node %s: %v", cluster.ID, node.Name, err)
	}
	activity.GetLogger(ctx).Info("cluster CAs are signed by vault", "clusterID", cluster.ID, "nodeName", node.Name)
	return nil
}

// checkExternalPKICAs checks the CAs kubeadm init left against what the cluster pinned.
//
// The admin kubeconfig carries the kubernetes CA itself, so it is checked in full: a CA, not self-signed, with the
// cluster's common name, unable to sign further CAs, living caTTL, and valid now. The inspection reports only the
// expiry and fingerprint of each CA file, so the etcd and front-proxy CAs are checked by expiry alone: signed no
// earlier than the kubernetes CA and no later than now, each must expire caTTL after that, and not have expired.
// The kubernetes CA file must also be the certificate the kubeconfig carries.
func checkExternalPKICAs(
	pinned db.ClusterExternalPKI,
	clusterID uuid.UUID,
	kubeconfig []byte,
	inspection *nvkeproto.InspectKubernetesCertificatesResponse,
	now time.Time,
) error {
	ttl := time.Duration(pinned.CATTLSeconds) * time.Second
	if ttl <= 0 {
		return fmt.Errorf("the pinned CA TTL %ds is not positive", pinned.CATTLSeconds)
	}
	kubernetesCA, err := kubeconfigCA(kubeconfig)
	if err != nil {
		return fmt.Errorf("kubernetes CA: %w", err)
	}
	if err := checkSignedCA(kubernetesCA, externalPKICommonName(clusterID, "kubernetes"), ttl); err != nil {
		return fmt.Errorf("kubernetes CA: %w", err)
	}
	if now.Before(kubernetesCA.NotBefore.Add(-externalPKILifetimeTolerance)) || !now.Before(kubernetesCA.NotAfter) {
		return fmt.Errorf("kubernetes CA: is not valid at %s, only from %s to %s",
			rfc3339(now), rfc3339(kubernetesCA.NotBefore), rfc3339(kubernetesCA.NotAfter))
	}

	observed := make(map[string]*nvkeproto.KubernetesCertificateObservation, len(inspection.GetCertificates()))
	for _, observation := range inspection.GetCertificates() {
		observed[observation.GetCredential()] = observation
	}
	earliest := kubernetesCA.NotBefore.Add(ttl - externalPKILifetimeTolerance)
	latest := now.Add(ttl + externalPKILifetimeTolerance)
	for _, ca := range externalPKICAs() {
		observation := observed[ca.credential]
		if observation == nil || observation.GetState() != nvkeproto.KubernetesCertificateObservation_STATE_AVAILABLE {
			return fmt.Errorf("%s CA: the node reports no readable %s certificate", ca.label, ca.credential)
		}
		notAfter := time.Unix(observation.GetNotAfterUnixSeconds(), 0)
		if !now.Before(notAfter) {
			return fmt.Errorf("%s CA: expired at %s", ca.label, rfc3339(notAfter))
		}
		if notAfter.Before(earliest) || notAfter.After(latest) {
			return fmt.Errorf("%s CA: expires %s, but a CA Vault signed with caTTL %s between %s and %s expires between %s and %s",
				ca.label, rfc3339(notAfter), ttl, rfc3339(kubernetesCA.NotBefore), rfc3339(now), rfc3339(earliest), rfc3339(latest))
		}
	}
	sum := sha256.Sum256(kubernetesCA.Raw)
	if got, want := observed["kubernetes-ca"].GetCertificateSha256(), hex.EncodeToString(sum[:]); got != want {
		return fmt.Errorf("kubernetes CA: the node's ca.crt has SHA-256 %s, but the admin kubeconfig trusts %s", got, want)
	}
	return nil
}

// checkSignedCA checks that cert is a CA someone else signed, with commonName, a path length of 0 and a lifetime of
// ttl.
func checkSignedCA(cert *x509.Certificate, commonName string, ttl time.Duration) error {
	switch {
	case !cert.BasicConstraintsValid || !cert.IsCA:
		return errors.New("is not a CA")
	case bytes.Equal(cert.RawIssuer, cert.RawSubject):
		return fmt.Errorf("is self-signed: its issuer is its own subject %q, so kubeadm made it instead of Vault", cert.Subject)
	case cert.CheckSignature(cert.SignatureAlgorithm, cert.RawTBSCertificate, cert.Signature) == nil:
		return errors.New("is self-signed: its own key verifies its signature, so kubeadm made it instead of Vault")
	case cert.Subject.CommonName != commonName:
		return fmt.Errorf("common name is %q, want %q", cert.Subject.CommonName, commonName)
	case cert.MaxPathLen != 0 || !cert.MaxPathLenZero:
		return errors.New("may sign further CAs: want a path length of 0")
	}
	lifetime := cert.NotAfter.Sub(cert.NotBefore)
	if lifetime < ttl-externalPKILifetimeTolerance || lifetime > ttl+externalPKILifetimeTolerance {
		return fmt.Errorf("lives %s (%s to %s), want caTTL %s within %s",
			lifetime, rfc3339(cert.NotBefore), rfc3339(cert.NotAfter), ttl, externalPKILifetimeTolerance)
	}
	return nil
}

// kubeconfigCA returns the first certificate in the CA data of the kubeconfig's current cluster.
func kubeconfigCA(kubeconfig []byte) (*x509.Certificate, error) {
	cfg, err := clientcmd.Load(kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("parsing the admin kubeconfig: %w", err)
	}
	kubeContext := cfg.Contexts[cfg.CurrentContext]
	if kubeContext == nil {
		return nil, fmt.Errorf("the admin kubeconfig has no current context %q", cfg.CurrentContext)
	}
	cluster := cfg.Clusters[kubeContext.Cluster]
	if cluster == nil || len(cluster.CertificateAuthorityData) == 0 {
		return nil, fmt.Errorf("the admin kubeconfig's cluster %q carries no CA data", kubeContext.Cluster)
	}
	block, _ := pem.Decode(cluster.CertificateAuthorityData)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("the admin kubeconfig's CA data holds no PEM certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parsing the admin kubeconfig's CA: %w", err)
	}
	return cert, nil
}

func rfc3339(t time.Time) string { return t.UTC().Format(time.RFC3339) }
