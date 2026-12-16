// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package containertest

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestToolTag(t *testing.T) {
	in := toolInputs{
		Base:        "docker.io/library/ubuntu:24.04",
		SnapshotURL: "https://snapshot.example.com/ubuntu",
		SnapshotID:  "20260101T000000Z",
		Packages:    []string{"reprepro", "gnupg"},
		GOARCH:      "amd64",
		Recipe:      1,
	}
	base := toolTag(in)
	assert.Regexp(t, `^localhost/nvke-os-test-tools:[0-9a-f]{16}$`, base)
	assert.Equal(t, base, toolTag(in), "the same inputs give the same tag")

	tests := []struct {
		name   string
		change func(in *toolInputs)
	}{
		{"base", func(in *toolInputs) { in.Base = "docker.io/library/ubuntu:26.04" }},
		{"snapshot base URL", func(in *toolInputs) { in.SnapshotURL = "https://mirror.example.com/ubuntu" }},
		{"snapshot ID", func(in *toolInputs) { in.SnapshotID = "20260102T000000Z" }},
		{"an added package", func(in *toolInputs) { in.Packages = append(in.Packages, "python3-apt") }},
		{"package order", func(in *toolInputs) { in.Packages = []string{"gnupg", "reprepro"} }},
		{"packages merged into one name", func(in *toolInputs) { in.Packages = []string{"reprepro gnupg"} }},
		{"GOARCH", func(in *toolInputs) { in.GOARCH = "arm64" }},
		{"recipe version", func(in *toolInputs) { in.Recipe = 2 }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			changed := in
			changed.Packages = append([]string(nil), in.Packages...)
			tt.change(&changed)
			assert.NotEqual(t, base, toolTag(changed))
		})
	}
}

func TestReadSnapshot(t *testing.T) {
	t.Run("the real file", func(t *testing.T) {
		root, err := moduleRoot()
		require.NoError(t, err)
		baseURL, id, err := readSnapshot(filepath.Join(root, snapshotVars))
		require.NoError(t, err)
		assert.Regexp(t, `^[0-9]{8}T[0-9]{6}Z$`, id)
		assert.True(t, strings.HasPrefix(baseURL, "https://"), "base URL %q is https", baseURL)
		assert.False(t, strings.HasSuffix(baseURL, "/"), "base URL %q has no trailing slash", baseURL)
	})

	const urlVar = `variable "ubuntu_snapshot_base_url" {
  type        = string
  default     = "https://snapshot.example.com/ubuntu"
  description = "Base URL."

  validation {
    condition     = true
    error_message = "x"
  }
}
`
	idVar := func(id string) string {
		return `variable "ubuntu_snapshot" {
  type        = string
  default     = "` + id + `"

  validation {
    condition     = true
    error_message = "x"
  }
}
`
	}
	tests := []struct {
		name    string
		content string
		wantURL string
		wantID  string
		wantErr string
	}{
		{
			name:    "both variables",
			content: idVar("20260101T120000Z") + "\n" + urlVar,
			wantURL: "https://snapshot.example.com/ubuntu",
			wantID:  "20260101T120000Z",
		},
		{
			name:    "no ubuntu_snapshot",
			content: urlVar,
			wantErr: `no variable "ubuntu_snapshot"`,
		},
		{
			name:    "no ubuntu_snapshot_base_url",
			content: idVar("20260101T120000Z"),
			wantErr: `no variable "ubuntu_snapshot_base_url"`,
		},
		{
			name:    "an ID that is not a snapshot ID",
			content: idVar("2026-01-01") + urlVar,
			wantErr: `"2026-01-01" is not a snapshot ID`,
		},
		{
			name:    "an ID with trailing text",
			content: idVar("20260101T120000Zx") + urlVar,
			wantErr: "is not a snapshot ID",
		},
		{
			name: "a variable without a default",
			content: `variable "ubuntu_snapshot" {
  type = string
}
` + urlVar,
			wantErr: `variable "ubuntu_snapshot" has no string default`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "variables.pkr.hcl")
			require.NoError(t, os.WriteFile(file, []byte(tt.content), 0o644))
			baseURL, id, err := readSnapshot(file)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), file, "the error names the file")
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantURL, baseURL)
			assert.Equal(t, tt.wantID, id)
		})
	}

	t.Run("a missing file", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "variables.pkr.hcl")
		_, _, err := readSnapshot(file)
		require.Error(t, err)
		assert.Contains(t, err.Error(), file)
	})
}

func TestCABundle(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "first.pem")
	second := filepath.Join(dir, "second.pem")
	env := filepath.Join(dir, "env.pem")
	missing := filepath.Join(dir, "missing.pem")
	for _, f := range []string{first, second, env} {
		require.NoError(t, os.WriteFile(f, []byte("pem"), 0o644))
	}
	tests := []struct {
		name       string
		env        string
		candidates []string
		want       string
		wantErr    bool
	}{
		{name: "SSL_CERT_FILE wins", env: env, candidates: []string{first, second}, want: env},
		{name: "the first existing candidate", candidates: []string{missing, first, second}, want: first},
		{name: "none exists", candidates: []string{missing, filepath.Join(dir, "other.pem")}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("SSL_CERT_FILE", tt.env)
			if tt.env == "" {
				require.NoError(t, os.Unsetenv("SSL_CERT_FILE"))
			}
			got, err := caBundle(tt.candidates)
			if tt.wantErr {
				require.Error(t, err)
				for _, c := range tt.candidates {
					assert.Contains(t, err.Error(), c, "the error lists every candidate")
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestReadableCopy is not parallel: the umask belongs to the whole process.
func TestReadableCopy(t *testing.T) {
	src := t.TempDir()
	bundle := filepath.Join(src, "bundle.pem")
	require.NoError(t, os.WriteFile(bundle, []byte("pem"), 0o600))
	link := filepath.Join(src, "link.pem")
	require.NoError(t, os.Symlink(bundle, link))

	tests := []struct {
		name  string
		umask int
		src   string
	}{
		{name: "a file, umask 022", umask: 0o022, src: bundle},
		{name: "a file, umask 077", umask: 0o077, src: bundle},
		{name: "a symlink, umask 077", umask: 0o077, src: link},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			old := syscall.Umask(tt.umask)
			defer syscall.Umask(old)
			got, err := readableCopy(tt.src, t.TempDir())
			require.NoError(t, err)
			info, err := os.Lstat(got)
			require.NoError(t, err)
			assert.True(t, info.Mode().IsRegular(), "a plain file, not a link")
			assert.Equal(t, os.FileMode(0o644), info.Mode().Perm(), "readable by apt's _apt user")
			content, err := os.ReadFile(got)
			require.NoError(t, err)
			assert.Equal(t, "pem", string(content))
		})
	}

	_, err := readableCopy(filepath.Join(src, "missing.pem"), t.TempDir())
	require.ErrorIs(t, err, fs.ErrNotExist)
}

func TestToolImage(t *testing.T) {
	forBases(t, func(t *testing.T, rt, base string) {
		tag := ToolImage(t, rt, base)
		assert.Regexp(t, `^localhost/nvke-os-test-tools:[0-9a-f]{16}$`, tag)
		id, ok := imageID(rt, tag)
		require.True(t, ok, "%s exists", tag)

		assert.Equal(t, tag, ToolImage(t, rt, base), "a second call returns the same tag")
		again, ok := imageID(rt, tag)
		require.True(t, ok)
		assert.Equal(t, id, again, "a second call does not rebuild")

		c := Start(t, rt, tag)
		for _, tool := range []string{"reprepro", "gpg", "gpgv", "python3", "dpkg-deb"} {
			r := c.Exec(t, tool, "--version")
			assert.Equal(t, 0, r.Code, "%s --version: %s", tool, r.Stderr)
		}
		assert.NotEqual(t, 0, c.Exec(t, "sh", "-c", "command -v sqv").Code, "sqv is not installed")
		_, version, _ := strings.Cut(BaseName(base), ":")
		assert.Equal(t, version,
			c.MustExec(t, "sh", "-c", `. /etc/os-release && printf %s "$VERSION_ID"`))
		assert.Equal(t, runtime.GOARCH, strings.TrimSpace(c.MustExec(t, "dpkg", "--print-architecture")))

		assert.Empty(t, c.MustExec(t, "find", "/etc/apt/sources.list.d", "-mindepth", "1"), "nothing in sources.list.d")
		assert.Empty(t, c.MustExec(t, "sh", "-c", `[ ! -e /etc/apt/sources.list ] || grep -Ev '^[[:space:]]*(#|$)' /etc/apt/sources.list || true`),
			"no sources.list entry")
		assert.Empty(t, c.MustExec(t, "find", "/var/lib/apt/lists", "-type", "f", "!", "-name", "lock"), "no package list")
		assert.NotEqual(t, 0, c.Exec(t, "test", "-e", toolBuildDir).Code, "the CA copy and the build directory are gone")
		assert.Empty(t, c.MustExec(t, "sh", "-c", "apt-config dump | grep -i cainfo || true"), "apt has no CaInfo setting")
		assert.Empty(t, c.MustExec(t, "sh", "-c", "grep -ril cainfo /etc/apt || true"), "no apt configuration names a CA file")

		installed := func(c *Container) map[string]string {
			out := c.MustExec(t, "dpkg-query", "-W", "-f", "${db:Status-Status} ${binary:Package} ${Version}\n")
			pkgs := map[string]string{}
			for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
				if f := strings.Fields(line); len(f) == 3 && f[0] == "installed" {
					pkgs[f[1]] = f[2]
				}
			}
			return pkgs
		}
		inBase, inTools := installed(Start(t, rt, base)), installed(c)
		require.NotEmpty(t, inBase)
		for _, p := range ToolPackages {
			assert.Contains(t, inTools, p, "%s is installed", p)
		}
		for pkg, was := range inBase {
			now, ok := inTools[pkg]
			if !assert.True(t, ok, "%s %s from the base is still installed", pkg, was) || now == was {
				continue
			}
			assert.Equal(t, 0, c.Exec(t, "dpkg", "--compare-versions", now, "ge", was).Code,
				"%s %s in the tool image is not older than %s in the base", pkg, now, was)
		}
	})
}

// lockHelperEnv is an internal marker, not a user-facing switch: only
// TestToolImageAcrossProcesses sets it, to "<base> <tag>", when it runs this
// test binary again. NVKE_OS_CONTAINER_RUNTIME stays the tier's only switch.
const lockHelperEnv = "NVKE_OS_CONTAINERTEST_LOCK_HELPER"

var lockHelperLine = regexp.MustCompile(`nvke-os-test-lock-helper tag=(\S+) id=(\S+) built=(\S+)`)

// TestLockHelper runs the lock-check-build path ToolImage uses, with a cheap
// build that needs no network: a commit of the base. It reports the image the
// path returned and the image its own build committed, if it built one. It
// skips unless TestToolImageAcrossProcesses runs it.
func TestLockHelper(t *testing.T) {
	marker := os.Getenv(lockHelperEnv)
	if marker == "" {
		t.Skip("internal helper of TestToolImageAcrossProcesses")
	}
	base, tag, ok := strings.Cut(marker, " ")
	require.True(t, ok, "%s=%q", lockHelperEnv, marker)
	rt := Runtime(t)
	built := "-"
	id := lockedImage(t, rt, tag, func() {
		c := Start(t, rt, base)
		built = strings.TrimSpace(runtimeCmd(t, rt, "commit", c.name, tag))
	})
	t.Logf("nvke-os-test-lock-helper tag=%s id=%s built=%s", tag, id, built)
}

// TestToolImageAcrossProcesses runs two processes through the lock-check-build
// path at once, for one new tag: both succeed with the same image, and exactly
// one of them built it.
func TestToolImageAcrossProcesses(t *testing.T) {
	forBases(t, func(t *testing.T, rt, base string) {
		pullMissing(t, rt, base)
		tag := "localhost/nvke-os-test-lock:" + randomHex(t, 8)
		t.Cleanup(func() {
			_ = exec.Command(rt, "rmi", "--force", tag).Run()
			_ = os.Remove(lockPath(tag))
		})

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		type proc struct {
			cmd            *exec.Cmd
			stdout, stderr bytes.Buffer
		}
		procs := make([]*proc, 2)
		for i := range procs {
			p := &proc{cmd: exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLockHelper$", "-test.v", "-test.count=1")}
			p.cmd.Env = append(os.Environ(), lockHelperEnv+"="+base+" "+tag)
			p.cmd.Stdout, p.cmd.Stderr = &p.stdout, &p.stderr
			require.NoError(t, p.cmd.Start())
			procs[i] = p
		}
		var ids, builds []string
		for i, p := range procs {
			err := p.cmd.Wait()
			require.NoError(t, err, "helper %d exits 0\nstdout:\n%s\nstderr:\n%s", i, p.stdout.String(), p.stderr.String())
			m := lockHelperLine.FindStringSubmatch(p.stdout.String())
			require.NotNil(t, m, "helper %d prints its tag and image ID\nstdout:\n%s", i, p.stdout.String())
			assert.Equal(t, tag, m[1], "helper %d", i)
			ids = append(ids, m[2])
			if m[3] != "-" {
				builds = append(builds, m[3])
			}
		}
		assert.Equal(t, ids[0], ids[1], "both processes get the same image")
		assert.Equal(t, []string{ids[0]}, builds, "one process built the image both got")
	})
}
