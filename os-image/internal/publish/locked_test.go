// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package publish_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/os-image/internal/aptrepo"
	"github.com/dsx-ai-factory/nvke/os-image/internal/aptrepo/aptrepotest"
	"github.com/dsx-ai-factory/nvke/os-image/internal/publish"
	"github.com/dsx-ai-factory/nvke/os-image/internal/release"
)

const snapshotID = "20260101T000000Z"

// archive serves made-up Ubuntu debs under /<snapshot>/pool/, counting
// requests per path. fail, when set, answers instead for a path.
type archive struct {
	*httptest.Server
	debs map[string][]byte
	mu   sync.Mutex
	hits map[string]int
	fail func(path string, hit int) int
	// hang, when it returns "headers" or "body", stalls that part of a reply;
	// "endless" sends the body and then never stops.
	hang func(path string, hit int) string
}

func newArchive(t *testing.T, names ...string) *archive {
	t.Helper()
	a := &archive{debs: map[string][]byte{}, hits: map[string]int{}}
	for _, n := range names {
		a.debs["/"+snapshotID+"/pool/"+n+".deb"] = []byte("deb of " + n)
	}
	a.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		a.hits[r.URL.Path]++
		hit := a.hits[r.URL.Path]
		a.mu.Unlock()
		if a.fail != nil {
			if code := a.fail(r.URL.Path, hit); code != 0 {
				w.WriteHeader(code)
				return
			}
		}
		body, ok := a.debs[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if a.hang != nil {
			switch a.hang(r.URL.Path, hit) {
			case "headers":
				<-r.Context().Done()
				return
			case "slow":
				// Headers just inside the interval, then the body just inside a
				// second one: neither phase stalls.
				time.Sleep(200 * time.Millisecond)
				w.Header().Set("Content-Length", strconv.Itoa(len(body)))
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				time.Sleep(200 * time.Millisecond)
				_, _ = w.Write(body)
				return
			case "endless":
				for {
					if _, err := w.Write(body); err != nil {
						return
					}
				}
			case "body":
				w.Header().Set("Content-Length", strconv.Itoa(len(body)))
				_, _ = w.Write(body[:1])
				w.(http.Flusher).Flush()
				<-r.Context().Done()
				return
			}
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(a.Close)
	return a
}

func (a *archive) hitsOf(name string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.hits["/"+snapshotID+"/pool/"+name+".deb"]
}

// ubuntu is the lock entry for a made-up Ubuntu deb the archive serves.
func (a *archive) ubuntu(name string) release.LockedPackage {
	body := a.debs["/"+snapshotID+"/pool/"+name+".deb"]
	sum := sha256.Sum256(body)
	return release.LockedPackage{
		Name: name, Arch: "amd64", Version: "1", Origin: "ubuntu",
		Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:]), Filename: "pool/" + name + ".deb",
	}
}

// ours are the debs layout writes besides the catalog's, as the lock names them.
var ours = []release.LockedPackage{
	{Name: "nvke-agent", Arch: "amd64", Origin: "local/nvke"},
	{Name: "nvke-node-base", Arch: "all", Origin: "render"},
	{Name: "spire-agent", Arch: "amd64", Version: "1.0-test", Origin: "lock/spire-agent"},
	{Name: "nvke-cni-calico-manifests-0.81.1", Arch: "amd64", Version: "1.0-test", Origin: "lock/cni-calico"},
	{Name: "nvke-kubeadm-distro-0.91.1", Arch: "amd64", Version: "1.0-test", Origin: "lock/kubeadm-distro", Component: "kubernetes"},
}

func lockOf(a *archive, entries ...release.LockedPackage) *release.Lock {
	return &release.Lock{
		Inputs:   release.LockInputs{Ubuntu: release.LockedSnapshot{Archive: a.URL + "/", Snapshot: snapshotID}},
		Packages: map[string][]release.LockedPackage{"amd64": entries},
	}
}

// lockedRun publishes layout's debs plus extra with l, and returns the engine.
func lockedRun(t *testing.T, l *release.Lock, cache string, extra ...string) (*aptrepotest.Engine, string, error) {
	t.Helper()
	pkgs := slices.Concat([]string{"nvke-agent", "nvke-node-base", "spire-agent"}, catalogPackages, extra)
	debs, packagesDir, run := layout(t, pkgs...)
	out := filepath.Join(t.TempDir(), "repo")
	var engine *aptrepotest.Engine
	deps := publish.Deps{
		Run: run,
		NewEngine: func(_ string, suite aptrepo.Suite) (aptrepo.Engine, error) {
			engine = aptrepotest.NewEngine(suite)
			return engine, nil
		},
		NewSigner: func(context.Context) (aptrepo.Signer, error) { return &aptrepotest.Signer{Key: []byte("marker")}, nil },
		Log:       slog.New(slog.DiscardHandler),
		RetryWait: time.Millisecond,
		Stall:     300 * time.Millisecond,
	}
	_, err := publish.Publish(context.Background(), deps, publish.Options{
		Debs: debs, Out: out, Version: "v1.2.3", Arch: "amd64", PackagesDir: packagesDir, Lock: l, Cache: cache,
	})
	return engine, out, err
}

func names(debs []aptrepo.Deb) []string {
	var out []string
	for _, d := range debs {
		out = append(out, d.Package)
	}
	return out
}

// Main holds exactly the lock's set: our debs it names, and its Ubuntu
// packages, each fetched once. The archive's other debs and our unlisted
// ones stay out, and the catalog is untouched.
func TestPublishLockedSet(t *testing.T) {
	a := newArchive(t, "bash", "grub-efi-amd64-signed", "not-locked")
	l := lockOf(a, slices.Concat(ours, []release.LockedPackage{a.ubuntu("bash"), a.ubuntu("grub-efi-amd64-signed")})...)

	engine, out, err := lockedRun(t, l, "", "nvke-not-locked")

	require.NoError(t, err)
	assert.Equal(t, []string{"bash", "grub-efi-amd64-signed", "nvke-agent", "nvke-cni-calico-manifests-0.81.1", "nvke-node-base", "spire-agent"},
		names(engine.Added["main"]))
	assert.ElementsMatch(t, catalogPackages, names(engine.Added["kubernetes"]))
	assert.Equal(t, 1, a.hitsOf("bash"))
	assert.Zero(t, a.hitsOf("not-locked"))
	assert.DirExists(t, out)
	for _, d := range engine.Added["main"] {
		if d.Package == "bash" {
			assert.Equal(t, release.LockedPackage{Name: "bash", Arch: "amd64", Version: "1"}, release.LockedPackage{Name: d.Package, Arch: d.Architecture, Version: d.Version})
		}
	}
}

func TestPublishLockedOncePerArch(t *testing.T) {
	a := newArchive(t, "bash")
	bash := a.ubuntu("bash")
	l := lockOf(a, append(slices.Clone(ours), bash)...)
	other := bash
	other.Arch = "arm64"
	l.Packages["arm64"] = []release.LockedPackage{other}

	_, _, err := lockedRun(t, l, "")

	require.NoError(t, err, "a name locked once for each architecture is not a repeat")
}

func TestPublishLockedFailures(t *testing.T) {
	tests := []struct {
		name    string
		edit    func(a *archive, bash *release.LockedPackage, entries []release.LockedPackage) []release.LockedPackage
		fail    func(path string, hit int) int
		extra   []string
		wantErr error
		// hits is how often bash is requested.
		hits int
	}{
		{
			name: "sha256 mismatch",
			edit: func(_ *archive, bash *release.LockedPackage, e []release.LockedPackage) []release.LockedPackage {
				bash.SHA256 = strings.Repeat("0", 64)
				return e
			},
			wantErr: publish.ErrChecksum, hits: 4,
		},
		{
			name: "size mismatch",
			edit: func(_ *archive, bash *release.LockedPackage, e []release.LockedPackage) []release.LockedPackage {
				bash.Size++
				return e
			},
			wantErr: publish.ErrChecksum, hits: 4,
		},
		{
			name: "missing from the snapshot",
			edit: func(_ *archive, bash *release.LockedPackage, e []release.LockedPackage) []release.LockedPackage {
				bash.Filename = "pool/gone.deb"
				return e
			},
			wantErr: aptrepo.ErrInvalidInput,
		},
		{
			name:    "archive down",
			fail:    func(string, int) int { return http.StatusServiceUnavailable },
			wantErr: publish.ErrUnavailable, hits: 4,
		},
		{
			name: "our locked deb missing",
			edit: func(_ *archive, _ *release.LockedPackage, e []release.LockedPackage) []release.LockedPackage {
				return append(e, release.LockedPackage{Name: "nvke-node-identity", Arch: "all", Origin: "local/nvke"})
			},
			wantErr: aptrepo.ErrInvalidInput,
		},
		{
			name: "our deb at another version",
			edit: func(_ *archive, _ *release.LockedPackage, e []release.LockedPackage) []release.LockedPackage {
				e[slices.IndexFunc(e, func(p release.LockedPackage) bool { return p.Name == "spire-agent" })].Version = "2.0"
				return e
			},
			wantErr: publish.ErrChecksum,
		},
		{
			// lock refuses that collision, so the lock is stale.
			name: "our deb with a locked Ubuntu name",
			edit: func(_ *archive, _ *release.LockedPackage, e []release.LockedPackage) []release.LockedPackage {
				e[slices.IndexFunc(e, func(p release.LockedPackage) bool { return p.Name == "spire-agent" })] = release.LockedPackage{
					Name: "spire-agent", Arch: "amd64", Version: "1", Origin: "ubuntu",
					Size: 1, SHA256: strings.Repeat("0", 64), Filename: "pool/spire-agent.deb",
				}
				return e
			},
			wantErr: publish.ErrStaleLock,
		},
		{
			name: "one Ubuntu package locked twice",
			edit: func(_ *archive, bash *release.LockedPackage, e []release.LockedPackage) []release.LockedPackage {
				again := *bash
				again.Arch = "all"
				return append(e, again)
			},
			wantErr: aptrepo.ErrInvalidInput,
		},
		{
			name:    "archive refuses access for a while",
			fail:    func(string, int) int { return http.StatusForbidden },
			wantErr: publish.ErrUnavailable, hits: 4,
		},
		{
			name:    "archive rate-limits",
			fail:    func(string, int) int { return http.StatusTooManyRequests },
			wantErr: publish.ErrUnavailable, hits: 4,
		},
		{
			name:    "two debs of one package",
			extra:   []string{"spire-agent-again=spire-agent"},
			wantErr: aptrepo.ErrInvalidInput,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := newArchive(t, "bash")
			a.fail = tc.fail
			bash := a.ubuntu("bash")
			entries := slices.Clone(ours)
			if tc.edit != nil {
				entries = tc.edit(a, &bash, entries)
			}

			_, out, err := lockedRun(t, lockOf(a, append(entries, bash)...), "", tc.extra...)

			require.ErrorIs(t, err, tc.wantErr)
			if tc.hits != 0 {
				assert.Equal(t, tc.hits, a.hitsOf("bash"), "requests for bash")
			}
			requireNothingAt(t, out)
		})
	}
}

// A transient failure is retried, and a cached deb is not fetched again.
func TestPublishLockedRetryAndCache(t *testing.T) {
	a := newArchive(t, "bash")
	a.fail = func(_ string, hit int) int {
		if hit == 1 {
			return http.StatusBadGateway
		}
		return 0
	}
	l := lockOf(a, append(slices.Clone(ours), a.ubuntu("bash"))...)
	cache := t.TempDir()

	_, _, err := lockedRun(t, l, cache)
	require.NoError(t, err)
	require.Equal(t, 2, a.hitsOf("bash"), "one failure, one retry")
	assert.FileExists(t, filepath.Join(cache, a.ubuntu("bash").SHA256+".deb"))

	_, _, err = lockedRun(t, l, cache)
	require.NoError(t, err)
	assert.Equal(t, 2, a.hitsOf("bash"), "the second run reads the cache")
}

// A snapshot that stops answering, before its headers or partway through a
// body, is retried rather than waited on.
func TestPublishLockedStall(t *testing.T) {
	for _, part := range []string{"headers", "body"} {
		t.Run(part, func(t *testing.T) {
			a := newArchive(t, "bash")
			a.hang = func(_ string, hit int) string {
				if hit == 1 {
					return part
				}
				return ""
			}
			l := lockOf(a, append(slices.Clone(ours), a.ubuntu("bash"))...)
			_, _, err := lockedRun(t, l, t.TempDir())
			require.NoError(t, err)
			assert.Equal(t, 2, a.hitsOf("bash"), "the stalled attempt is retried")
		})
	}
}

// Slow headers and a slow body are each within the interval, so one attempt
// is enough.
func TestPublishLockedSlowNotStalled(t *testing.T) {
	a := newArchive(t, "bash")
	a.hang = func(string, int) string { return "slow" }
	l := lockOf(a, append(slices.Clone(ours), a.ubuntu("bash"))...)
	_, _, err := lockedRun(t, l, t.TempDir())
	require.NoError(t, err)
	assert.Equal(t, 1, a.hitsOf("bash"))
}

// A body that runs past the lock's size fails once one byte too many arrives,
// rather than being read to its end.
func TestPublishLockedLongBody(t *testing.T) {
	a := newArchive(t, "bash")
	a.hang = func(string, int) string { return "endless" }
	l := lockOf(a, append(slices.Clone(ours), a.ubuntu("bash"))...)
	done := make(chan error, 1)
	go func() {
		_, _, err := lockedRun(t, l, "")
		done <- err
	}()
	select {
	case err := <-done:
		require.ErrorIs(t, err, publish.ErrChecksum)
	case <-time.After(10 * time.Second):
		t.Fatal("the fetch read past the lock's size")
	}
}

func TestValidateLock(t *testing.T) {
	a := newArchive(t, "bash")
	good := a.ubuntu("bash")
	require.NoError(t, publish.ValidateLock(lockOf(a, good)))

	for name, edit := range map[string]func(*release.LockedPackage){
		"no sha256":   func(p *release.LockedPackage) { p.SHA256 = "" },
		"no size":     func(p *release.LockedPackage) { p.Size = 0 },
		"no version":  func(p *release.LockedPackage) { p.Version = "" },
		"no filename": func(p *release.LockedPackage) { p.Filename = "" },
	} {
		t.Run(name, func(t *testing.T) {
			p := good
			edit(&p)
			assert.ErrorIs(t, publish.ValidateLock(lockOf(a, p)), release.ErrInvalidLock)
		})
	}
}
