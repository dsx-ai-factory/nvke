// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package bootstrap_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
	coordv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"

	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap"
	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/engine"
	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/seedinstall"
	"github.com/dsx-ai-factory/nvke/cli/internal/installmanifest"
	"github.com/dsx-ai-factory/nvke/cli/internal/nvkedeploy"
)

type runnerFunc func(context.Context, map[string]string, string, ...string) (string, error)

func (r runnerFunc) Run(ctx context.Context, env map[string]string, name string, args ...string) (string, error) {
	return r(ctx, env, name, args...)
}

func bundleFiles(chart string) fstest.MapFS {
	return fstest.MapFS{
		"helmfile.yaml":       {Data: []byte("releases: [{name: postgres, namespace: postgres, chart: ./charts/postgres.tgz}]")},
		"charts/postgres.tgz": {Data: []byte(chart)},
		"charts.sha256":       {Data: []byte(digest.FromString(chart).Encoded() + "  charts/postgres.tgz\n")},
	}
}

func localBundle(t *testing.T, files fstest.MapFS) installmanifest.Descriptor {
	t.Helper()
	var raw bytes.Buffer
	gz := gzip.NewWriter(&raw)
	w := tar.NewWriter(gz)
	require.NoError(t, w.AddFS(files))
	require.NoError(t, w.Close())
	require.NoError(t, gz.Close())
	path := filepath.Join(t.TempDir(), "bundle.tar.gz")
	require.NoError(t, os.WriteFile(path, raw.Bytes(), 0o600))
	return installmanifest.Descriptor{LocalArchive: path, Digest: digest.FromBytes(raw.Bytes()).String()}
}

func TestBadManagementPlaneStopsBeforeKind(t *testing.T) {
	seed := localBundle(t, bundleFiles("chart"))
	for _, tc := range []struct {
		name   string
		change func(fstest.MapFS)
		want   string
	}{
		{"mismatched chart", func(files fstest.MapFS) { files["charts/postgres.tgz"].Data = []byte("different chart") }, "chart digest mismatch"},
		{"symlink in archive", func(files fstest.MapFS) {
			files["other"] = &fstest.MapFile{Mode: fs.ModeSymlink, Data: []byte("helmfile.yaml")}
		}, "unsupported type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := bundleFiles("chart")
			tc.change(files)
			site := localBundle(t, files)
			source := installmanifest.BundleSource{StagingParent: t.TempDir(), Policy: installmanifest.SignerPolicy{AllowUnsignedLocal: true}}
			runner := runnerFunc(func(context.Context, map[string]string, string, ...string) (string, error) {
				t.Fatal("unexpected Kind operation before verification")
				return "", nil
			})
			cfg := seedinstall.Config{Engine: engine.New(runner, nil), Kind: engine.Config{ClusterName: "preflight-test"}}
			err := bootstrap.Install(t.Context(), installmanifest.Selection{Seed: &seed, ManagementPlane: &site}, source, cfg, io.Discard, func(context.Context, nvkedeploy.Installer) (string, error) {
				t.Fatal("unexpected provisioning callback")
				return "", nil
			})
			require.ErrorContains(t, err, "stage management plane")
			require.ErrorContains(t, err, tc.want)
			entries, err := os.ReadDir(source.StagingParent)
			require.NoError(t, err)
			require.Empty(t, entries)
		})
	}
}

// Each target has an existing set of database credentials. Any attempted
// credential write signals that the installer failed to reuse them.
func stackAPI(t *testing.T, onRequest func()) string {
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

func TestInstallRefusesOverlapBeforeCredentialsOrHelmfile(t *testing.T) {
	var requests atomic.Int32
	server := stackAPI(t, func() { requests.Add(1) })
	dir := t.TempDir()
	target := filepath.Join(dir, "kubeconfig")
	require.NoError(t, writeKubeconfig(target, server))
	t.Setenv("PATH", dir)
	logPath := filepath.Join(dir, "syncs")
	t.Setenv("SYNC_LOG", logPath)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "helmfile"), []byte("#!/bin/sh\necho sync >> \"$SYNC_LOG\"\necho running\n"), 0o700))

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	output, writer := io.Pipe()
	defer output.Close()
	first := nvkedeploy.Installer{Bundle: installmanifest.StagedBundle{Directory: dir, Entrypoint: "helmfile.yaml"}, Kubeconfig: target, Diagnostics: writer}
	done := make(chan error, 1)
	go func() {
		err := first.Install(ctx)
		_ = writer.CloseWithError(err)
		done <- err
	}()
	// Read one byte, leaving Helmfile's output blocked until after the contender returns.
	_, err := io.ReadFull(output, make([]byte, 1))
	require.NoError(t, err)
	contender := first
	contender.Diagnostics = io.Discard
	before := requests.Load()
	require.ErrorContains(t, contender.Install(ctx), "an NVKE install is already running on this cluster")
	require.EqualValues(t, 1, requests.Load()-before, "contender should only read the Lease")
	syncs, err := os.ReadFile(logPath)
	require.NoError(t, err)
	require.Equal(t, "sync\n", string(syncs))

	_, err = io.Copy(io.Discard, output)
	require.NoError(t, err)
	require.NoError(t, <-done)
	require.NoError(t, contender.Install(ctx))
	syncs, err = os.ReadFile(logPath)
	require.NoError(t, err)
	require.Equal(t, "sync\nsync\n", string(syncs))
}

func writeKubeconfig(path, server string) error {
	config := fmt.Sprintf("apiVersion: v1\nkind: Config\nclusters:\n- name: target\n  cluster:\n    server: %s\ncontexts:\n- name: target\n  context:\n    cluster: target\ncurrent-context: target\n", server)
	return os.WriteFile(path, []byte(config), 0o600)
}

type installFixture struct {
	ctx          context.Context
	cancel       context.CancelFunc
	selection    installmanifest.Selection
	source       installmanifest.BundleSource
	config       seedinstall.Config
	seedConfig   string
	siteConfig   string
	syncLog      string
	deleteErr    error
	deleted      atomic.Bool
	siteRequests atomic.Int32
}

func newInstallFixture(t *testing.T, withSite bool) *installFixture {
	t.Helper()
	dir := t.TempDir()
	seed := localBundle(t, bundleFiles("seed\n"))
	f := &installFixture{
		selection:  installmanifest.Selection{Seed: &seed},
		source:     installmanifest.BundleSource{StagingParent: t.TempDir(), Policy: installmanifest.SignerPolicy{AllowUnsignedLocal: true}},
		siteConfig: filepath.Join(dir, "site-kubeconfig"),
		syncLog:    filepath.Join(dir, "syncs"),
	}
	f.ctx, f.cancel = context.WithCancel(t.Context())
	t.Cleanup(f.cancel)
	if withSite {
		site := localBundle(t, bundleFiles("site\n"))
		f.selection.ManagementPlane = &site
	}
	seedAPI := stackAPI(t, func() {})
	siteAPI := stackAPI(t, func() {
		if !f.deleted.Load() {
			t.Error("contacted management plane before seed teardown")
		}
		f.siteRequests.Add(1)
	})
	require.NoError(t, writeKubeconfig(f.siteConfig, siteAPI))
	f.config = seedinstall.Config{Kind: engine.Config{ClusterName: "seed-test-" + rand.Text()}}
	f.config.Engine = engine.New(runnerFunc(func(ctx context.Context, _ map[string]string, name string, args ...string) (string, error) {
		require.Equal(t, "kind", name)
		switch args[0] {
		case "get":
			return "", nil
		case "create":
			index := slices.Index(args, "--kubeconfig")
			require.NotEqual(t, -1, index)
			f.seedConfig = args[index+1]
			return "", writeKubeconfig(f.seedConfig, seedAPI)
		case "delete":
			require.NoError(t, ctx.Err())
			require.Contains(t, args, f.seedConfig)
			f.deleted.Store(true)
			return "", f.deleteErr
		default:
			t.Fatalf("unexpected Kind command %v", args)
			return "", nil
		}
	}), nil)

	t.Setenv("SYNC_LOG", f.syncLog)
	t.Setenv("FAIL_TARGET", "")
	t.Setenv("PATH", dir)
	const helmfile = `#!/bin/sh
set -eu
read -r chart < charts/postgres.tgz
printf '%s|%s|%s|%s\n' "$chart" "$PWD" "$KUBECONFIG" "$*" >> "$SYNC_LOG"
[ "$KUBECONFIG" != "$FAIL_TARGET" ]
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "helmfile"), []byte(helmfile), 0o700))
	return f
}

// Run the actual entry point, checking the shared cleanup contract on every exit.
func (f *installFixture) run(t *testing.T, provision func(context.Context, nvkedeploy.Installer) (string, error)) error {
	t.Helper()
	err := bootstrap.Install(f.ctx, f.selection, f.source, f.config, io.Discard, provision)
	entries, readErr := os.ReadDir(f.source.StagingParent)
	require.NoError(t, readErr)
	require.Empty(t, entries)
	require.Equal(t, f.seedConfig != "", f.deleted.Load())
	return err
}

func (f *installFixture) checkSyncs(t *testing.T, targets ...string) {
	t.Helper()
	records, err := os.ReadFile(f.syncLog)
	if len(targets) == 0 {
		require.ErrorIs(t, err, os.ErrNotExist)
		return
	}
	require.NoError(t, err)
	syncs := strings.Split(strings.TrimSpace(string(records)), "\n")
	require.Len(t, syncs, len(targets))
	require.Equal(t, slices.Contains(targets, "site"), f.siteRequests.Load() > 0)
	for i, role := range targets {
		kubeconfig := f.seedConfig
		if role == "site" {
			kubeconfig = f.siteConfig
		}
		require.True(t, strings.HasPrefix(syncs[i], role+"|"))
		require.Contains(t, syncs[i], "|"+kubeconfig+"|--kubeconfig "+kubeconfig+" --file helmfile.yaml sync --skip-deps")
		if i > 0 && role == targets[i-1] {
			require.Equal(t, syncs[i-1], syncs[i], "retry must reuse the staged directory")
		}
	}
}

func TestInstallTargets(t *testing.T) {
	for _, tc := range []struct {
		name     string
		withSite bool
		targets  []string
	}{
		{"seed only", false, []string{"seed", "seed"}},
		{"distinct targets", true, []string{"seed", "seed", "site"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newInstallFixture(t, tc.withSite)
			err := f.run(t, func(ctx context.Context, seed nvkedeploy.Installer) (string, error) {
				require.False(t, f.deleted.Load())
				require.Equal(t, f.seedConfig, seed.Kubeconfig)
				require.NoError(t, os.Remove(f.selection.Seed.LocalArchive))
				if site := f.selection.ManagementPlane; site != nil {
					require.NoError(t, os.Remove(site.LocalArchive))
				}
				require.NoError(t, seed.Install(ctx))
				if !tc.withSite {
					return "", nil
				}
				return f.siteConfig, nil
			})
			require.NoError(t, err)
			f.checkSyncs(t, tc.targets...)
		})
	}
}

func TestInstallFailures(t *testing.T) {
	t.Run("management plane without seed", func(t *testing.T) {
		f := newInstallFixture(t, true)
		f.selection.Seed = nil
		err := f.run(t, func(context.Context, nvkedeploy.Installer) (string, error) {
			t.Fatal("unexpected provisioning without a seed")
			return "", nil
		})
		require.ErrorContains(t, err, "bootstrap requires a seed bundle")
		require.Empty(t, f.seedConfig)
		f.checkSyncs(t)
	})

	t.Run("missing provisioner", func(t *testing.T) {
		f := newInstallFixture(t, false)
		require.ErrorContains(t, f.run(t, nil), "provisioning callback")
		require.Empty(t, f.seedConfig)
		f.checkSyncs(t)
	})

	t.Run("provisioning failure", func(t *testing.T) {
		f := newInstallFixture(t, true)
		failure := errors.New("provisioner unavailable")
		err := f.run(t, func(context.Context, nvkedeploy.Installer) (string, error) { return "", failure })
		require.ErrorIs(t, err, failure)
		f.checkSyncs(t, "seed")
	})

	t.Run("cancellation", func(t *testing.T) {
		f := newInstallFixture(t, true)
		err := f.run(t, func(ctx context.Context, _ nvkedeploy.Installer) (string, error) {
			f.cancel()
			return "", ctx.Err()
		})
		require.ErrorIs(t, err, context.Canceled)
		f.checkSyncs(t, "seed")
	})

	for _, tc := range []struct {
		name      string
		target    func(*testing.T, string) string
		wantError string
	}{
		{"empty target", func(*testing.T, string) string { return "" }, "kubeconfig"},
		{"seed kubeconfig", func(_ *testing.T, path string) string { return path }, "seed kubeconfig"},
		{"seed kubeconfig alias", func(t *testing.T, path string) string {
			alias := filepath.Join(t.TempDir(), "alias")
			require.NoError(t, os.Symlink(path, alias))
			return alias
		}, "seed kubeconfig"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newInstallFixture(t, true)
			err := f.run(t, func(_ context.Context, seed nvkedeploy.Installer) (string, error) {
				return tc.target(t, seed.Kubeconfig), nil
			})
			require.ErrorContains(t, err, tc.wantError)
			f.checkSyncs(t, "seed")
		})
	}

	t.Run("seed teardown failure", func(t *testing.T) {
		f := newInstallFixture(t, true)
		f.deleteErr = errors.New("seed teardown failed")
		err := f.run(t, func(context.Context, nvkedeploy.Installer) (string, error) { return f.siteConfig, nil })
		require.ErrorIs(t, err, f.deleteErr)
		f.checkSyncs(t, "seed")
	})

	t.Run("site Helmfile failure", func(t *testing.T) {
		f := newInstallFixture(t, true)
		t.Setenv("FAIL_TARGET", f.siteConfig)
		err := f.run(t, func(context.Context, nvkedeploy.Installer) (string, error) { return f.siteConfig, nil })
		require.ErrorContains(t, err, "install management-plane stack")
		f.checkSyncs(t, "seed", "site")
	})
}
