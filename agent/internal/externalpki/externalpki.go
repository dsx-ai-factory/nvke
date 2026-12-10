// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package externalpki gets a cluster's Kubernetes, etcd and front-proxy CAs signed by an operator's Vault before
// kubeadm init, and leaves them where kubeadm looks for them. For each CA it generates a key on the node, has Vault
// sign the key's CSR as an intermediate under the NVKE root, checks the result against the pinned root, and stores
// the key and the intermediate. kubeadm then uses those CAs instead of self-signing its own.
//
// Provision retries while Vault cannot be reached, is sealed or is rate limiting, until its context ends. Each step
// is stored before the next one starts, so a retry, or a later Provision, reuses the key and Vault's answer instead
// of signing a second intermediate. A CA whose certificate is stored is never signed again, but it is checked again
// against each request.
package externalpki

import (
	"context"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"github.com/dsx-ai-factory/nvke/agent/internal/castore"
	"github.com/dsx-ai-factory/nvke/agent/internal/clusterpki"
	"github.com/dsx-ai-factory/nvke/agent/internal/vault"
	"github.com/dsx-ai-factory/nvke/agent/internal/vaultjwt"
	pb "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"
)

// cas are the CAs kubeadm reads, with the name each one's common name carries.
var cas = []struct{ store, label string }{
	{castore.KubernetesCA, "kubernetes"},
	{castore.EtcdCA, "etcd"},
	{castore.FrontProxyCA, "front-proxy"},
}

var clusterUUID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// CommonName is the common name of the cluster's CA with this label, such as <cluster-uuid>-kubernetes-ca. The
// cluster's Vault policy allows only these names.
func CommonName(clusterUUID, label string) string { return clusterUUID + "-" + label + "-ca" }

// requestTimeout bounds each request to Vault.
const requestTimeout = 30 * time.Second

// Tests replace these.
var (
	now = time.Now
	// retryWait is the first wait between attempts. It doubles after each one, up to maxRetryWait.
	retryWait    = time.Second
	maxRetryWait = 30 * time.Second
)

// transientError is a failure that can pass without anyone changing anything: Vault being unreachable, sealed or
// rate limiting, or the JWT source not being ready yet. A denied login, a rejected certificate or a wrong clock is
// not one: it repeats until someone reconfigures something.
type transientError struct{ err error }

func (e *transientError) Error() string { return e.err.Error() }

func (e *transientError) Unwrap() error { return e.err }

// Validate checks the option before anything runs, so a request that cannot succeed is refused up front.
func Validate(opt *pb.ExternalPKI) error {
	switch {
	case opt == nil:
		return errors.New("external PKI option is missing")
	case !clusterUUID.MatchString(opt.GetClusterUuid()):
		return fmt.Errorf("cluster UUID %q is not a UUID", opt.GetClusterUuid())
	case opt.GetVaultNamespace() == "":
		return errors.New("vault namespace is empty")
	case opt.GetJwtAuthMount() == "" || opt.GetJwtRole() == "" || opt.GetJwtAudience() == "":
		return errors.New("vault JWT auth mount, role and audience are required")
	case opt.GetPkiMount() == "" || opt.GetRootIssuerId() == "":
		return errors.New("vault PKI mount and root issuer ID are required")
	case opt.GetCaTtlSeconds() <= 0:
		return fmt.Errorf("CA TTL %ds is not positive", opt.GetCaTtlSeconds())
	}
	if err := vaultjwt.CheckAudience(opt.GetJwtAudience()); err != nil {
		return err
	}
	if err := vault.CheckNames(opt.GetJwtAuthMount(), opt.GetJwtRole(), opt.GetPkiMount(), opt.GetRootIssuerId()); err != nil {
		return err
	}
	if pin, err := hex.DecodeString(opt.GetRootCertSha384()); err != nil || len(pin) != 48 {
		return errors.New("root certificate SHA-384 must be 96 hex characters")
	}
	_, err := newClient(opt, time.Second)
	return err
}

func newClient(opt *pb.ExternalPKI, timeout time.Duration) (*vault.Client, error) {
	return vault.New(vault.Config{
		Address: opt.GetVaultAddress(), Namespace: opt.GetVaultNamespace(), CAPEM: []byte(opt.GetVaultCaPem()), Timeout: timeout,
	})
}

// Provision leaves the cluster's three CAs, signed by Vault, in pkiDir, which is kubeadm's certificates directory.
// jwt fetches the token the agent logs in to Vault with. Provision retries transient failures until ctx ends, and
// then returns the last one.
func Provision(ctx context.Context, opt *pb.ExternalPKI, pkiDir string, jwt vaultjwt.FetchFunc) error {
	if err := Validate(opt); err != nil {
		return err
	}
	if jwt == nil {
		return errors.New("this agent has no Vault JWT source")
	}
	client, err := newClient(opt, requestTimeout)
	if err != nil {
		return err
	}
	store, err := castore.Open(pkiDir, opt.GetClusterUuid())
	if err != nil {
		return err
	}
	p := &provisioner{opt: opt, jwt: jwt, client: client, store: store}
	wait := retryWait
	var last error
	for {
		err := p.provisionAll(ctx)
		var transient *transientError
		if !errors.As(err, &transient) {
			return err
		}
		// An attempt cut short by ctx says nothing about Vault, so report the failure before it.
		if ctx.Err() == nil || last == nil {
			last = transient.err
		}
		slog.Warn("vault is not ready, retrying", "cluster_uuid", opt.GetClusterUuid(), "wait", wait, "err", err)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("%w (stopped retrying: %w)", last, ctx.Err())
		case <-timer.C:
		}
		wait = min(2*wait, maxRetryWait)
	}
}

type provisioner struct {
	opt    *pb.ExternalPKI
	jwt    vaultjwt.FetchFunc
	client *vault.Client
	store  *castore.Store
	token  string // the Vault token, after the first login
}

func (p *provisioner) provisionAll(ctx context.Context) error {
	for _, ca := range cas {
		if err := p.provision(ctx, ca.store, CommonName(p.opt.GetClusterUuid(), ca.label)); err != nil {
			return err
		}
	}
	return nil
}

// provision gets one CA signed by Vault and stored where kubeadm finds it: a key, a CSR for it, Vault's signature,
// and the certificate. Each step resumes from what an earlier attempt stored, so a retry never signs twice.
func (p *provisioner) provision(ctx context.Context, name, commonName string) error {
	if done, err := p.finished(name, commonName); done || err != nil {
		return err
	}
	key, err := p.key(name) // the stored key, or a new one, stored
	if err != nil {
		return err
	}
	csr, err := clusterpki.CreateCSR(key, commonName)
	if err != nil {
		return err
	}
	signed, err := p.sign(ctx, name, csr, commonName) // Vault's stored answer, or a new signing, stored
	if err != nil {
		return err
	}
	if err := p.verify(name, signed, key, commonName); err != nil {
		return err
	}
	return p.store.WriteCert(name, []byte(signed.CertificatePEM))
}

// finished reports whether an earlier run stored the CA's certificate. It checks a stored certificate against this
// request, and writes it again to finish the directory sync, in case an earlier attempt failed it.
func (p *provisioner) finished(name, commonName string) (bool, error) {
	stored, err := p.store.Cert(name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	if err := p.checkStored(name, stored, commonName); err != nil {
		return true, err
	}
	return true, p.store.WriteCert(name, stored)
}

// checkStored checks a CA an earlier run stored against this request, as Vault's answer was checked when it arrived,
// without asking Vault again. A later request can pin another root, or a run can have stopped between CAs, and kubeadm
// must not start on a CA this request would refuse.
func (p *provisioner) checkStored(name string, certPEM []byte, commonName string) error {
	keyPEM, err := p.store.Key(name)
	if err != nil {
		return fmt.Errorf("reading the stored key for %s: %w", commonName, err)
	}
	key, err := parseKey(keyPEM)
	if err != nil {
		return err
	}
	response, err := p.store.VaultResponse(name)
	if err != nil {
		return fmt.Errorf("reading Vault's stored answer for %s: %w", commonName, err)
	}
	signed, err := vault.ParseSignResponse(response)
	if err != nil {
		return fmt.Errorf("reading Vault's stored answer for %s: %w", commonName, err)
	}
	if signed.CertificatePEM != string(certPEM) {
		return fmt.Errorf("the stored CA for %s is not the certificate Vault issued", commonName)
	}
	root := []byte(signed.IssuingCAPEM)
	if _, err := clusterpki.VerifyIntermediate(certPEM, root, p.opt.GetRootCertSha384(), key.Public(), commonName); err != nil {
		return fmt.Errorf("the stored CA for %s does not verify against this request: %w", commonName, err)
	}
	return nil
}

// key returns the CA's stored key, or generates and stores one.
func (p *provisioner) key(name string) (crypto.Signer, error) {
	keyPEM, err := p.store.Key(name)
	if errors.Is(err, fs.ErrNotExist) {
		key, newKeyPEM, err := clusterpki.GenerateCAKey()
		if err != nil {
			return nil, err
		}
		if err := p.store.WriteKey(name, newKeyPEM); err != nil {
			return nil, err
		}
		return key, nil
	}
	if err != nil {
		return nil, err
	}
	return parseKey(keyPEM)
}

func parseKey(keyPEM []byte) (crypto.Signer, error) {
	block, _ := pem.Decode(keyPEM)
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, errors.New("stored CA key is not a PKCS#8 PEM block")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parsing stored CA key: %w", err)
	}
	key, ok := parsed.(crypto.Signer)
	if !ok {
		return nil, fmt.Errorf("stored CA key of type %T cannot sign", parsed)
	}
	return key, nil
}

// sign returns Vault's answer for the CSR: the one an earlier attempt stored, or a new one, stored before it is
// checked. An answer that does not parse is discarded, so the next attempt signs again.
func (p *provisioner) sign(ctx context.Context, name string, csr []byte, commonName string) (vault.Signed, error) {
	response, err := p.store.VaultResponse(name)
	if errors.Is(err, fs.ErrNotExist) {
		response, err = p.requestSignature(ctx, name, csr, commonName)
	}
	if err != nil {
		return vault.Signed{}, err
	}
	signed, err := vault.ParseSignResponse(response)
	if err != nil {
		return vault.Signed{}, p.reject(name, commonName, err)
	}
	return signed, nil
}

// verify checks Vault's certificate against the pinned root and the CA's key. A certificate not yet valid keeps
// Vault's answer: it is fine once the node's clock is, and signing again would not help. Any other rejection
// discards it.
func (p *provisioner) verify(name string, signed vault.Signed, key crypto.Signer, commonName string) error {
	if err := p.checkClock(signed.CertificatePEM, commonName); err != nil {
		return err
	}
	cert, root := []byte(signed.CertificatePEM), []byte(signed.IssuingCAPEM)
	if _, err := clusterpki.VerifyIntermediate(cert, root, p.opt.GetRootCertSha384(), key.Public(), commonName); err != nil {
		return p.reject(name, commonName, err)
	}
	return nil
}

// reject discards Vault's stored answer for the CA, so the next attempt signs again, and returns why it was rejected.
func (p *provisioner) reject(name, commonName string, err error) error {
	if discardErr := p.store.DiscardVaultResponse(name); discardErr != nil {
		return fmt.Errorf("discarding the rejected certificate for %s: %w", commonName, discardErr)
	}
	return fmt.Errorf("vault's certificate for %s was rejected: %w", commonName, err)
}

// requestSignature has Vault sign the CSR and stores Vault's response before it is checked.
func (p *provisioner) requestSignature(ctx context.Context, name string, csr []byte, commonName string) ([]byte, error) {
	request := vault.SignRequest{
		PKIMount:   p.opt.GetPkiMount(),
		IssuerRef:  p.opt.GetRootIssuerId(),
		CSRPEM:     string(csr),
		CommonName: commonName,
		TTL:        time.Duration(p.opt.GetCaTtlSeconds()) * time.Second,
	}
	reused := p.token != ""
	if !reused {
		if err := p.login(ctx); err != nil {
			return nil, err
		}
	}
	response, err := p.client.SignIntermediate(ctx, p.token, request)
	var vaultErr *vault.Error
	if reused && errors.As(err, &vaultErr) && vaultErr.Status == http.StatusForbidden {
		// The token from an earlier attempt may have expired while Vault was unavailable. Log in again once: a
		// second 403 is a real denial.
		if err := p.login(ctx); err != nil {
			return nil, err
		}
		response, err = p.client.SignIntermediate(ctx, p.token, request)
	}
	if err != nil {
		return nil, vaultError(err)
	}
	if err := p.store.WriteVaultResponse(name, response); err != nil {
		return nil, err
	}
	return response, nil
}

// login fetches the agent's JWT and logs in to Vault with it, keeping the token.
func (p *provisioner) login(ctx context.Context) error {
	// The JWT source has its own bound, so a hung SPIRE socket cannot use up the whole run.
	fetchCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	jwt, err := vaultjwt.Token(fetchCtx, p.jwt, p.opt.GetJwtAudience())
	cancel()
	if err != nil {
		// The JWT source may not be ready yet, such as SPIRE still attesting the node.
		return &transientError{err: err}
	}
	p.token, err = p.client.Login(ctx, p.opt.GetJwtAuthMount(), p.opt.GetJwtRole(), jwt)
	if err != nil {
		p.token = ""
		return vaultError(err)
	}
	return nil
}

// vaultError marks a failed Vault call transient when it can succeed later: when Vault said so, or when it was not
// reached. A TLS certificate that does not verify is not transient: the Vault CA or address is wrong.
func vaultError(err error) error {
	var vaultErr *vault.Error
	if errors.As(err, &vaultErr) {
		if vaultErr.Retryable() {
			return &transientError{err: err}
		}
		return err
	}
	var verifyErr *tls.CertificateVerificationError
	var authorityErr x509.UnknownAuthorityError
	var hostnameErr x509.HostnameError
	if errors.As(err, &verifyErr) || errors.As(err, &authorityErr) || errors.As(err, &hostnameErr) {
		return err
	}
	// Not reaching Vault, or losing the connection while reading its answer, can pass.
	var urlErr *url.Error
	var netErr net.Error
	if errors.As(err, &urlErr) || errors.As(err, &netErr) || errors.Is(err, io.ErrUnexpectedEOF) {
		return &transientError{err: err}
	}
	return err
}

// checkClock refuses a certificate that is not yet valid on this node, which means the node's clock is behind
// Vault's. Verification would reject it, and signing again would give the same answer.
func (p *provisioner) checkClock(certPEM, commonName string) error {
	block, _ := pem.Decode([]byte(certPEM))
	if block == nil {
		return nil
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil //nolint:nilerr // verification reports an unparseable certificate
	}
	if clock := now(); clock.Before(cert.NotBefore) {
		return fmt.Errorf("the certificate for %s is valid from %s but this node's clock reads %s: fix the node's clock",
			commonName, cert.NotBefore.UTC().Format(time.RFC3339), clock.UTC().Format(time.RFC3339))
	}
	return nil
}
