// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authenticationconfigmetrics "k8s.io/apiserver/pkg/server/options/authenticationconfig/metrics"
	"k8s.io/component-base/metrics/legacyregistry"

	pb "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"
)

const (
	// authnTestConfigPath is where NVKE keeps the authentication configuration
	// of kube-apiserver.
	authnTestConfigPath = "/etc/kubernetes/oidc/auth-config.yaml"

	// authnTestAPIServerID stands in for the hash of the kube-apiserver
	// identity, which is a label of both metrics.
	authnTestAPIServerID = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	authnTestOldConfig = "old authentication config"
	authnTestNewConfig = "new authentication config"
)

// authnTestManifest returns the kubeadm manifest of the other patch tests with
// the --authentication-config flag that a cluster of NVKE has.
func authnTestManifest() string {
	const lastFlag = "    - --allow-privileged=true\n"
	return strings.Replace(baselinePatchManifest, lastFlag, lastFlag+"    - --authentication-config="+authnTestConfigPath+"\n", 1)
}

// authnTestMetrics writes the metrics that the reload wait reads, in the text
// form of kube-apiserver. With failedReloads at zero it leaves the failure
// series out, as kube-apiserver does until a reload fails.
func authnTestMetrics(loadedHash string, failedReloads int) string {
	var text strings.Builder
	fmt.Fprintf(&text, "# TYPE %s gauge\n", authenticationConfigLoadedMetric)
	fmt.Fprintf(&text, "%s{apiserver_id_hash=%q,hash=%q} 1\n", authenticationConfigLoadedMetric, authnTestAPIServerID, loadedHash)
	fmt.Fprintf(&text, "# TYPE %s counter\n", authenticationConfigReloadsMetric)
	fmt.Fprintf(&text, "%s{apiserver_id_hash=%q,status=\"success\"} 7\n", authenticationConfigReloadsMetric, authnTestAPIServerID)
	if failedReloads > 0 {
		fmt.Fprintf(&text, "%s{apiserver_id_hash=%q,status=\"failure\"} %d\n", authenticationConfigReloadsMetric, authnTestAPIServerID, failedReloads)
	}
	return text.String()
}

// fakeAuthnAPIServer stands in for the local kube-apiserver. It answers /readyz
// with 200, or with 503 for as long as the function given to notReadyWhile
// returns true. It passes each /metrics request to respond with the number of
// that request, which starts at 1.
type fakeAuthnAPIServer struct {
	mu       sync.Mutex
	requests int
	respond  func(request int) (int, string)
	notReady func() bool
}

func (f *fakeAuthnAPIServer) notReadyWhile(notReady func() bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.notReady = notReady
}

func (f *fakeAuthnAPIServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/readyz":
		f.mu.Lock()
		notReady := f.notReady
		f.mu.Unlock()
		if notReady != nil && notReady() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	case "/metrics":
		f.mu.Lock()
		f.requests++
		request := f.requests
		f.mu.Unlock()
		statusCode, body := f.respond(request)
		w.WriteHeader(statusCode)
		_, _ = io.WriteString(w, body)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeAuthnAPIServer) metricsRequests() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests
}

func TestStagedAuthenticationConfig(t *testing.T) {
	manifest := func(container string) []byte {
		return []byte(`{"spec":{"containers":[` + container + `]}}`)
	}
	staged := []*pb.File{
		{Path: "/etc/kubernetes/oidc/issuer-ca.pem"},
		{Path: authnTestConfigPath},
	}

	tests := []struct {
		name     string
		manifest []byte
		files    []*pb.File
		wantPath string
		wantErr  string
	}{
		{
			name:     "flag and value in one token",
			manifest: manifest(`{"name":"kube-apiserver","command":["kube-apiserver","--authentication-config=` + authnTestConfigPath + `"]}`),
			files:    staged,
			wantPath: authnTestConfigPath,
		},
		{
			name:     "flag and value in two tokens",
			manifest: manifest(`{"name":"kube-apiserver","command":["kube-apiserver","--authentication-config","` + authnTestConfigPath + `"]}`),
			files:    staged,
			wantPath: authnTestConfigPath,
		},
		{
			name:     "flag in args",
			manifest: manifest(`{"name":"kube-apiserver","command":["kube-apiserver"],"args":["--authentication-config=` + authnTestConfigPath + `"]}`),
			files:    staged,
			wantPath: authnTestConfigPath,
		},
		{
			name:     "staged path that is not clean",
			manifest: manifest(`{"name":"kube-apiserver","command":["kube-apiserver","--authentication-config=` + authnTestConfigPath + `"]}`),
			files:    []*pb.File{{Path: "/etc/kubernetes/oidc/../oidc/auth-config.yaml"}},
			wantPath: "/etc/kubernetes/oidc/../oidc/auth-config.yaml",
		},
		{
			name:     "no staged file is the authentication config",
			manifest: manifest(`{"name":"kube-apiserver","command":["kube-apiserver","--authentication-config=` + authnTestConfigPath + `"]}`),
			files:    []*pb.File{{Path: "/etc/kubernetes/oidc/issuer-ca.pem"}},
		},
		{
			name:     "manifest without the flag",
			manifest: manifest(`{"name":"kube-apiserver","command":["kube-apiserver","--v=2"]}`),
			files:    staged,
		},
		{
			name:     "flag without a value",
			manifest: manifest(`{"name":"kube-apiserver","command":["kube-apiserver","--authentication-config"]}`),
			files:    staged,
		},
		{
			name:     "manifest where kube-apiserver cannot be found",
			manifest: manifest(`{"name":"one"},{"name":"two"}`),
			files:    staged,
			wantErr:  "reading --authentication-config from the kube-apiserver manifest",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			file, err := stagedAuthenticationConfig(tc.manifest, tc.files)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			if tc.wantPath == "" {
				assert.Nil(t, file)
				return
			}
			require.NotNil(t, file)
			assert.Equal(t, tc.wantPath, file.GetPath())
		})
	}
}

func TestParseAuthenticationConfigState(t *testing.T) {
	loadedHash := authenticationConfigHash([]byte(authnTestOldConfig))
	reloads := func(status string, count int) string {
		return fmt.Sprintf("%s{apiserver_id_hash=%q,status=%q} %d\n", authenticationConfigReloadsMetric, authnTestAPIServerID, status, count)
	}

	tests := []struct {
		name    string
		metrics string
		want    authenticationConfigState
		// wantNotExposed means that the hash of the loaded configuration is
		// missing. wantErr is the text of any other error.
		wantNotExposed bool
		wantErr        string
	}{
		{
			name:    "loaded hash and failed reloads",
			metrics: authnTestMetrics(loadedHash, 3),
			want:    authenticationConfigState{loadedHash: loadedHash, failedReloads: 3},
		},
		{
			name:    "no reload has failed",
			metrics: authnTestMetrics(loadedHash, 0),
			want:    authenticationConfigState{loadedHash: loadedHash},
		},
		{
			name:    "no reload has run",
			metrics: fmt.Sprintf("%s{apiserver_id_hash=%q,hash=%q} 1\n", authenticationConfigLoadedMetric, authnTestAPIServerID, loadedHash),
			want:    authenticationConfigState{loadedHash: loadedHash},
		},
		{
			name:           "kube-apiserver before 1.34 has only the counters",
			metrics:        reloads("success", 2) + reloads("failure", 1),
			wantNotExposed: true,
		},
		{
			name:           "hash label is empty",
			metrics:        fmt.Sprintf("%s{apiserver_id_hash=%q,hash=\"\"} 1\n", authenticationConfigLoadedMetric, authnTestAPIServerID),
			wantNotExposed: true,
		},
		{
			name:    "text is not in the Prometheus format",
			metrics: "<html>not metrics</html>\n",
			wantErr: "not valid Prometheus text",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseAuthenticationConfigState([]byte(tc.metrics))
			switch {
			case tc.wantNotExposed:
				require.ErrorIs(t, err, errAuthenticationConfigHashNotExposed)
			case tc.wantErr != "":
				require.ErrorContains(t, err, tc.wantErr)
				require.NotErrorIs(t, err, errAuthenticationConfigHashNotExposed)
			default:
				require.NoError(t, err)
				assert.Equal(t, tc.want, got)
			}
		})
	}
}

// authnWaitCase is one case of a wait on the fake kube-apiserver.
type authnWaitCase struct {
	name string
	// reload is what the wait is for. Nil means that no wait is needed.
	reload *authenticationConfigReload
	// respond answers the /metrics requests of the fake kube-apiserver.
	respond func(request int) (int, string)
	// limit is the limit of the wait.
	limit time.Duration
	// cancel ends the context of the caller before the wait starts.
	cancel       bool
	wantErr      string
	wantRequests int
}

// runAuthnWaitCases runs wait against a fake kube-apiserver for each case.
func runAuthnWaitCases(t *testing.T, tests []authnWaitCase, wait func(*NodeAgentServer, context.Context, *authenticationConfigReload) error) {
	t.Helper()
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			apiServer := &fakeAuthnAPIServer{respond: tc.respond}
			srv := newReadinessTestServer(t, apiServer)
			srv.reloadPollInterval = time.Millisecond
			srv.authenticationConfigReloadTimeout = tc.limit

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.cancel {
				cancel()
			}

			err := wait(srv, ctx, tc.reload)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantRequests, apiServer.metricsRequests())
		})
	}
}

func TestWaitForAuthenticationConfigReload(t *testing.T) {
	oldHash := authenticationConfigHash([]byte(authnTestOldConfig))
	newHash := authenticationConfigHash([]byte(authnTestNewConfig))
	staged := &authenticationConfigReload{path: authnTestConfigPath, hash: newHash}

	tests := []authnWaitCase{
		{
			name:    "returns at once when there is nothing to wait for",
			respond: func(int) (int, string) { return http.StatusOK, authnTestMetrics(oldHash, 0) },
			limit:   time.Minute,
		},
		{
			name:   "returns when kube-apiserver reports the staged content",
			reload: staged,
			respond: func(request int) (int, string) {
				if request < 3 {
					return http.StatusOK, authnTestMetrics(oldHash, 0)
				}
				return http.StatusOK, authnTestMetrics(newHash, 0)
			},
			limit:        time.Minute,
			wantRequests: 3,
		},
		{
			name:   "reads again when the metrics cannot be read",
			reload: staged,
			respond: func(request int) (int, string) {
				if request < 3 {
					return http.StatusInternalServerError, "not now"
				}
				return http.StatusOK, authnTestMetrics(newHash, 0)
			},
			limit:        time.Minute,
			wantRequests: 3,
		},
		{
			// kube-apiserver can still be busy with the content that was in the
			// file before. A reload of that content can fail before the staged
			// content is loaded.
			name:   "goes on after a failed reload and returns when the staged content is loaded",
			reload: staged,
			respond: func(request int) (int, string) {
				if request < 3 {
					return http.StatusOK, authnTestMetrics(oldHash, 1)
				}
				return http.StatusOK, authnTestMetrics(newHash, 1)
			},
			limit:        time.Minute,
			wantRequests: 3,
		},
		{
			name:    "names the failed reloads when the limit passes",
			reload:  staged,
			respond: func(int) (int, string) { return http.StatusOK, authnTestMetrics(oldHash, 2) },
			limit:   50 * time.Millisecond,
			wantErr: "kube-apiserver rejected the authentication config " + authnTestConfigPath + ": its count of failed reloads rose by 2 after the write",
		},
		{
			name:    "does not blame the staged content for reloads that failed before the write",
			reload:  &authenticationConfigReload{path: authnTestConfigPath, hash: newHash, failedReloadsBefore: 2},
			respond: func(int) (int, string) { return http.StatusOK, authnTestMetrics(oldHash, 2) },
			limit:   50 * time.Millisecond,
			wantErr: "kube-apiserver did not load the authentication config " + authnTestConfigPath + " within 50ms",
		},
		{
			name:    "says that it could not confirm when the metrics stay unreadable",
			reload:  staged,
			respond: func(int) (int, string) { return http.StatusInternalServerError, "not now" },
			limit:   50 * time.Millisecond,
			wantErr: "cannot confirm that kube-apiserver loaded the authentication config " + authnTestConfigPath + " within 50ms",
		},
		{
			name:    "stops when the caller gives up",
			reload:  staged,
			respond: func(int) (int, string) { return http.StatusOK, authnTestMetrics(oldHash, 0) },
			limit:   time.Minute,
			cancel:  true,
			wantErr: context.Canceled.Error(),
		},
	}
	runAuthnWaitCases(t, tests, (*NodeAgentServer).waitForAuthenticationConfigReload)
}

func TestWaitForAuthenticationConfigRestore(t *testing.T) {
	oldHash := authenticationConfigHash([]byte(authnTestOldConfig))
	newHash := authenticationConfigHash([]byte(authnTestNewConfig))
	// kube-apiserver had the old content loaded before the agent staged the new
	// content. The agent has rolled the file back.
	rolledBack := &authenticationConfigReload{path: authnTestConfigPath, hash: newHash, hashBefore: oldHash}

	tests := []authnWaitCase{
		{
			name:    "returns at once when there is nothing to confirm",
			respond: func(int) (int, string) { return http.StatusOK, authnTestMetrics(newHash, 0) },
			limit:   time.Minute,
		},
		{
			name:         "returns with the first read when kube-apiserver never loaded the staged content",
			reload:       rolledBack,
			respond:      func(int) (int, string) { return http.StatusOK, authnTestMetrics(oldHash, 1) },
			limit:        time.Minute,
			wantRequests: 1,
		},
		{
			name:   "waits until kube-apiserver has loaded its previous content again",
			reload: rolledBack,
			respond: func(request int) (int, string) {
				if request < 3 {
					return http.StatusOK, authnTestMetrics(newHash, 0)
				}
				return http.StatusOK, authnTestMetrics(oldHash, 0)
			},
			limit:        time.Minute,
			wantRequests: 3,
		},
		{
			name:   "reads again when the metrics cannot be read",
			reload: rolledBack,
			respond: func(request int) (int, string) {
				if request < 3 {
					return http.StatusInternalServerError, "not now"
				}
				return http.StatusOK, authnTestMetrics(oldHash, 0)
			},
			limit:        time.Minute,
			wantRequests: 3,
		},
		{
			name:    "fails when kube-apiserver keeps the staged content until the limit",
			reload:  rolledBack,
			respond: func(int) (int, string) { return http.StatusOK, authnTestMetrics(newHash, 0) },
			limit:   50 * time.Millisecond,
			wantErr: "kube-apiserver did not report its previous authentication config within 50ms",
		},
		{
			name:    "says that it could not read when the metrics stay unreadable",
			reload:  rolledBack,
			respond: func(int) (int, string) { return http.StatusInternalServerError, "not now" },
			limit:   50 * time.Millisecond,
			wantErr: "cannot read which authentication config kube-apiserver has loaded within 50ms",
		},
		{
			name:    "stops when the caller gives up",
			reload:  rolledBack,
			respond: func(int) (int, string) { return http.StatusOK, authnTestMetrics(newHash, 0) },
			limit:   time.Minute,
			cancel:  true,
			wantErr: context.Canceled.Error(),
		},
	}
	runAuthnWaitCases(t, tests, (*NodeAgentServer).waitForAuthenticationConfigRestore)
}

// The other tests write the metrics by hand. This test takes them from the
// code that kube-apiserver runs, so that a later Kubernetes that renames a
// metric or a label, or that hashes the file in another way, fails here.
func TestWaitForAuthenticationConfigReload_KubernetesMetrics(t *testing.T) {
	const apiServerID = "kube-apiserver-under-test"

	// These metrics live in the registry of the process, as in kube-apiserver.
	authenticationconfigmetrics.RegisterMetrics()
	authenticationconfigmetrics.ResetMetricsForTest()
	t.Cleanup(authenticationconfigmetrics.ResetMetricsForTest)
	// kube-apiserver records the content that it reads at its start.
	authenticationconfigmetrics.RecordAuthenticationConfigLastConfigInfo(apiServerID, authnTestOldConfig)

	var requests atomic.Int32
	metrics := legacyregistry.Handler()
	srv := newReadinessTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			http.NotFound(w, r)
			return
		}
		switch requests.Add(1) {
		case 2:
			authenticationconfigmetrics.RecordAuthenticationConfigAutomaticReloadFailure(apiServerID)
		case 4:
			authenticationconfigmetrics.RecordAuthenticationConfigAutomaticReloadSuccess(apiServerID, authnTestNewConfig)
		case 7:
			// kube-apiserver has loaded the file again that the agent rolled back.
			authenticationconfigmetrics.RecordAuthenticationConfigAutomaticReloadSuccess(apiServerID, authnTestOldConfig)
		}
		metrics.ServeHTTP(w, r)
	}))
	srv.reloadPollInterval = time.Millisecond
	srv.authenticationConfigReloadTimeout = time.Minute

	before, err := srv.readAuthenticationConfigState(t.Context())
	require.NoError(t, err)
	assert.Equal(t, authenticationConfigState{loadedHash: authenticationConfigHash([]byte(authnTestOldConfig))}, before)

	reload := &authenticationConfigReload{
		path:                authnTestConfigPath,
		hash:                authenticationConfigHash([]byte(authnTestNewConfig)),
		failedReloadsBefore: before.failedReloads,
		hashBefore:          before.loadedHash,
	}
	require.NoError(t, srv.waitForAuthenticationConfigReload(t.Context(), reload))
	assert.EqualValues(t, 4, requests.Load(), "the wait ends with the read that sees the hash of the staged content")

	after, err := srv.readAuthenticationConfigState(t.Context())
	require.NoError(t, err)
	assert.Equal(t, authenticationConfigState{loadedHash: reload.hash, failedReloads: 1}, after)

	// After a rollback kube-apiserver loads the old content again, and
	// publishes the hash that it had before the write.
	require.NoError(t, srv.waitForAuthenticationConfigRestore(t.Context(), reload))
	assert.EqualValues(t, 7, requests.Load(), "the wait ends with the read that sees the hash from before the write")
}
