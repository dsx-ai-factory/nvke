// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package vault is the agent's client for the two Vault (or OpenBao) calls external PKI needs: a JWT login and
// signing a cluster CA's CSR as an intermediate. It uses net/http directly: the Vault and OpenBao Go clients are
// MPL-2.0, which the repository's license check rejects.
//
// The client only speaks HTTPS, trusts only the given CA when one is given, never follows redirects (they would
// carry the token to another host), bounds every response, and never puts a token or a JWT in an error.
package vault

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// maxResponseSize bounds a response body; a signing response holds a few certificates.
const maxResponseSize = 1 << 20

// pathSegment matches a mount, role or issuer name: names separated by single slashes, no dot segments.
var pathSegment = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]*(/[A-Za-z0-9_-][A-Za-z0-9._-]*)*$`)

// Config says where Vault is and how to reach it.
type Config struct {
	// Address is Vault's https URL, such as https://vault.example.com:8200.
	Address string
	// Namespace is sent as X-Vault-Namespace on every request; empty sends none.
	Namespace string
	// CAPEM, when set, is the only CA trusted for Vault's certificate. Empty uses the system roots.
	CAPEM []byte
	// Timeout bounds each request.
	Timeout time.Duration
}

// Client calls one Vault server.
type Client struct {
	base      *url.URL
	namespace string
	http      *http.Client
}

// New returns a client for cfg.
func New(cfg Config) (*Client, error) {
	base, err := url.Parse(cfg.Address)
	if err != nil {
		return nil, fmt.Errorf("parsing vault address: %w", err)
	}
	if base.Scheme != "https" || base.Host == "" || base.User != nil || (base.Path != "" && base.Path != "/") || base.RawQuery != "" {
		return nil, fmt.Errorf("vault address must be https://host[:port], got %q", cfg.Address)
	}
	if cfg.Timeout <= 0 {
		return nil, fmt.Errorf("vault timeout must be positive, got %s", cfg.Timeout)
	}
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, errors.New("default http transport has an unexpected type")
	}
	transport = transport.Clone()
	// Go negotiates TLS 1.3, with hybrid post-quantum key exchange, whenever Vault offers it.
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	if len(cfg.CAPEM) > 0 {
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(cfg.CAPEM) {
			return nil, errors.New("vault CA PEM holds no certificate")
		}
		transport.TLSClientConfig.RootCAs = roots
	}
	return &Client{
		base:      &url.URL{Scheme: base.Scheme, Host: base.Host},
		namespace: cfg.Namespace,
		http: &http.Client{
			Timeout:       cfg.Timeout,
			Transport:     transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// Error is Vault's answer to a request that failed.
type Error struct {
	Status int
	// Errors are Vault's own messages, from its {"errors": [...]} body.
	Errors []string
}

func (e *Error) Error() string {
	if len(e.Errors) == 0 {
		return fmt.Sprintf("vault returned http %d", e.Status)
	}
	return fmt.Sprintf("vault returned http %d: %s", e.Status, strings.Join(e.Errors, "; "))
}

// Retryable reports whether the same request may succeed later: a server error or rate limiting. Any other
// failure, such as a denied login or a refused CSR, repeats until something is reconfigured.
func (e *Error) Retryable() bool {
	return e.Status >= 500 || e.Status == http.StatusTooManyRequests
}

// Login logs in to the JWT auth mount as role with jwt and returns the Vault token.
func (c *Client) Login(ctx context.Context, mount, role, jwt string) (string, error) {
	if err := CheckNames(mount, role); err != nil {
		return "", err
	}
	if jwt == "" {
		return "", errors.New("vault login jwt is empty")
	}
	raw, err := c.do(ctx, "", "auth/"+mount+"/login", map[string]any{"role": role, "jwt": jwt})
	if err != nil {
		return "", fmt.Errorf("logging in to vault as %s/%s: %w", mount, role, err)
	}
	var resp struct {
		Auth *struct {
			ClientToken string `json:"client_token"`
		} `json:"auth"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", fmt.Errorf("decoding vault login response: %w", err)
	}
	if resp.Auth == nil || resp.Auth.ClientToken == "" {
		return "", errors.New("vault login response holds no token")
	}
	return resp.Auth.ClientToken, nil
}

// SignRequest asks an issuer to sign a cluster CA's CSR.
type SignRequest struct {
	PKIMount   string
	IssuerRef  string
	CSRPEM     string
	CommonName string
	TTL        time.Duration
}

// SignIntermediate asks Vault to sign req's CSR as an intermediate CA that cannot sign further CAs, and returns
// Vault's response as it came: the caller stores it before checking it, then reads it with ParseSignResponse.
func (c *Client) SignIntermediate(ctx context.Context, token string, req SignRequest) ([]byte, error) {
	if err := CheckNames(req.PKIMount, req.IssuerRef); err != nil {
		return nil, err
	}
	switch {
	case token == "":
		return nil, errors.New("vault token is empty")
	case req.CSRPEM == "" || req.CommonName == "":
		return nil, errors.New("sign request needs a CSR and a common name")
	case req.TTL < time.Second:
		return nil, fmt.Errorf("sign request TTL %s is under a second", req.TTL)
	}
	raw, err := c.do(ctx, token, req.PKIMount+"/issuer/"+req.IssuerRef+"/sign-intermediate", map[string]any{
		"csr":             req.CSRPEM,
		"common_name":     req.CommonName,
		"ttl":             fmt.Sprintf("%ds", int64(req.TTL/time.Second)),
		"format":          "pem",
		"max_path_length": 0,
		"use_csr_values":  false,
	})
	if err != nil {
		return nil, fmt.Errorf("signing %q through %s/%s: %w", req.CommonName, req.PKIMount, req.IssuerRef, err)
	}
	return raw, nil
}

// Signed is what Vault returned for a CSR.
type Signed struct {
	// CertificatePEM is the new intermediate.
	CertificatePEM string
	// IssuingCAPEM is the certificate of the issuer that signed it.
	IssuingCAPEM string
}

// ParseSignResponse reads a response SignIntermediate returned.
func ParseSignResponse(raw []byte) (Signed, error) {
	var resp struct {
		Data *struct {
			Certificate string `json:"certificate"`
			IssuingCA   string `json:"issuing_ca"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return Signed{}, fmt.Errorf("decoding vault sign response: %w", err)
	}
	if resp.Data == nil || resp.Data.Certificate == "" || resp.Data.IssuingCA == "" {
		return Signed{}, errors.New("vault sign response lacks the certificate or its issuer")
	}
	return Signed{CertificatePEM: resp.Data.Certificate, IssuingCAPEM: resp.Data.IssuingCA}, nil
}

// do POSTs body to /v1/path and returns the response body of a 200.
func (c *Client) do(ctx context.Context, token, path string, body any) ([]byte, error) {
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encoding request: %w", err)
	}
	target := c.base.JoinPath("v1", path)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), bytes.NewReader(encoded))
	if err != nil {
		return nil, fmt.Errorf("building request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Vault-Request", "true")
	if token != "" {
		req.Header.Set("X-Vault-Token", token)
	}
	if c.namespace != "" {
		req.Header.Set("X-Vault-Namespace", c.namespace)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("calling vault: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize+1))
	tooLarge := len(raw) > maxResponseSize
	if resp.StatusCode != http.StatusOK {
		// The status decides whether a retry can help, so keep it even when the body is unreadable or too large.
		vaultErr := &Error{Status: resp.StatusCode}
		var decoded struct {
			Errors []string `json:"errors"`
		}
		if readErr == nil && !tooLarge && json.Unmarshal(raw, &decoded) == nil {
			vaultErr.Errors = decoded.Errors
		}
		return nil, vaultErr
	}
	if readErr != nil {
		return nil, fmt.Errorf("reading vault response: %w", readErr)
	}
	if tooLarge {
		return nil, fmt.Errorf("vault response exceeds %d bytes", maxResponseSize)
	}
	return raw, nil
}

// CheckNames refuses a Vault mount, role or issuer name the client would refuse, so a caller can check them up front.
func CheckNames(names ...string) error {
	for _, name := range names {
		if !pathSegment.MatchString(name) {
			return fmt.Errorf("invalid vault mount, role or issuer name %q", name)
		}
	}
	return nil
}
