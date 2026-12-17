//go:build openbao_integration

// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package openbao tests deploy/setup-vault-pki.sh against a throwaway OpenBao dev server.
package openbao

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// server is a running OpenBao dev server.
type server struct {
	addr      string
	rootToken string
	// scheme is http, or https for a server startTLSServer started.
	scheme string
	// caPEM and caFile are the dev CA that signs an https server's certificate; empty for http.
	caPEM  []byte
	caFile string
	http   *http.Client
}

// response is one reply from the server.
type response struct {
	status int
	data   map[string]any
	errors []string
	raw    []byte
}

var client = &http.Client{Timeout: 30 * time.Second}

// startServer runs `bao server -dev` from NVKE_TEST_OPENBAO_BIN on a free loopback port with a random root token,
// creates the namespace nvke, and stops the server when the test ends.
func startServer(t *testing.T) *server {
	t.Helper()
	return startServerWith(t, false)
}

// startTLSServer is startServer serving https with a dev CA, for clients that refuse plain http.
func startTLSServer(t *testing.T) *server {
	t.Helper()
	return startServerWith(t, true)
}

func startServerWith(t *testing.T, useTLS bool) *server {
	t.Helper()
	bin := os.Getenv("NVKE_TEST_OPENBAO_BIN")
	require.NotEmpty(t, bin, "NVKE_TEST_OPENBAO_BIN is not set; run `make -C controller test-vault-pki`")
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := &server{addr: ln.Addr().String(), rootToken: rand.Text(), scheme: "http", http: client}
	require.NoError(t, ln.Close())

	logFile, err := os.Create(filepath.Join(t.TempDir(), "openbao.log"))
	require.NoError(t, err)
	args := []string{"server", "-dev", "-dev-no-store-token", "-dev-root-token-id=" + s.rootToken, "-dev-listen-address=" + s.addr}
	certDir := t.TempDir()
	if useTLS {
		args = append(args, "-dev-tls", "-dev-tls-cert-dir="+certDir)
	}
	cmd := exec.CommandContext(context.Background(), bin, args...) //nolint:gosec // the binary comes from the test environment
	cmd.Stdout, cmd.Stderr = logFile, logFile
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = logFile.Close()
	})

	if useTLS {
		s.caFile = filepath.Join(certDir, "vault-ca.pem")
		require.Eventually(t, func() bool {
			s.caPEM, err = os.ReadFile(s.caFile)
			return err == nil && len(s.caPEM) > 0
		}, 30*time.Second, 100*time.Millisecond, "OpenBao did not write its dev CA; see %s", logFile.Name())
		roots := x509.NewCertPool()
		require.True(t, roots.AppendCertsFromPEM(s.caPEM))
		s.scheme = "https"
		s.http = &http.Client{
			Timeout:   client.Timeout,
			Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}},
		}
	}

	require.Eventually(t, func() bool {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, s.url()+"/v1/sys/health", http.NoBody)
		if err != nil {
			return false
		}
		resp, err := s.http.Do(req)
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 30*time.Second, 150*time.Millisecond, "OpenBao did not become healthy; see %s", logFile.Name())

	// The operator creates the NVKE namespace before running the script.
	created := s.do(t, s.rootToken, "", http.MethodPost, "sys/namespaces/nvke", map[string]any{})
	require.Equal(t, http.StatusOK, created.status, string(created.raw))
	return s
}

// url is the server's base URL.
func (s *server) url() string {
	return s.scheme + "://" + s.addr
}

// do sends one request to /v1/<path>. An empty token or namespace sends no such header, and a nil body no body.
func (s *server) do(t *testing.T, token, namespace, method, path string, body any) response {
	t.Helper()
	var rd io.Reader = http.NoBody
	if body != nil {
		b, err := json.Marshal(body)
		require.NoError(t, err)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, s.url()+"/v1/"+path, rd)
	require.NoError(t, err)
	if token != "" {
		req.Header.Set("X-Vault-Token", token)
	}
	if namespace != "" {
		req.Header.Set("X-Vault-Namespace", namespace)
	}
	resp, err := s.http.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	out := response{status: resp.StatusCode, raw: raw}
	var parsed struct {
		Data   map[string]any `json:"data"`
		Errors []string       `json:"errors"`
	}
	if json.Unmarshal(raw, &parsed) == nil {
		out.data, out.errors = parsed.Data, parsed.Errors
	}
	return out
}

// login posts a JWT to auth/<mount>/login and returns the client token, or "" when the login fails.
func (s *server) login(t *testing.T, namespace, mount, role, jwt string) (string, response) {
	t.Helper()
	resp := s.do(t, "", namespace, http.MethodPost, "auth/"+mount+"/login", map[string]string{"role": role, "jwt": jwt})
	if resp.status != http.StatusOK {
		return "", resp
	}
	var parsed struct {
		Auth struct {
			ClientToken string `json:"client_token"`
		} `json:"auth"`
	}
	require.NoError(t, json.Unmarshal(resp.raw, &parsed))
	return parsed.Auth.ClientToken, resp
}

// runScript runs deploy/setup-vault-pki.sh with the OpenBao binary as its vault CLI and requires it to succeed.
func runScript(t *testing.T, env map[string]string, args ...string) {
	t.Helper()
	output, err := execScript(t, env, args...)
	require.NoError(t, err, "output:\n%s", output)
}

// execScript runs deploy/setup-vault-pki.sh with the OpenBao binary as its vault CLI and returns its output.
func execScript(t *testing.T, env map[string]string, args ...string) ([]byte, error) {
	t.Helper()
	// go test runs in the package directory, three levels below the repository root.
	script, err := filepath.Abs(filepath.Join("..", "..", "..", "deploy", "setup-vault-pki.sh"))
	require.NoError(t, err)
	binDir := t.TempDir()
	require.NoError(t, os.Symlink(os.Getenv("NVKE_TEST_OPENBAO_BIN"), filepath.Join(binDir, "vault")))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", append([]string{script}, args...)...) //nolint:gosec // this repository's script, with test-authored args
	cmd.Env = []string{"PATH=" + binDir + ":" + os.Getenv("PATH"), "HOME=" + t.TempDir()}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	return cmd.CombinedOutput()
}
