// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package containertest

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStart(t *testing.T) {
	forBases(t, func(t *testing.T, rt, base string) {
		image := ToolImage(t, rt, base)
		c := Start(t, rt, image)
		assert.Equal(t, "lo", strings.TrimSpace(c.MustExec(t, "ls", "/sys/class/net")), "no network but loopback")
		machine := map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[runtime.GOARCH]
		assert.Equal(t, machine, strings.TrimSpace(c.MustExec(t, "uname", "-m")))

		c.MustExec(t, "sh", "-c", "echo one > /tmp/nvke-start-marker")
		other := Start(t, rt, image)
		assert.NotEqual(t, 0, other.Exec(t, "test", "-e", "/tmp/nvke-start-marker").Code,
			"a file written in one container is absent from another")

		var name string
		t.Run("scoped", func(t *testing.T) {
			name = Start(t, rt, image).name
		})
		// A plain rm succeeds on an existing container, running or stopped.
		var stderr bytes.Buffer
		rm := exec.Command(rt, "rm", name)
		rm.Stderr = &stderr
		require.Error(t, rm.Run(), "the container of a finished subtest no longer exists")
		assert.Contains(t, strings.ToLower(stderr.String()), "no such container")
	})
}

func TestExec(t *testing.T) {
	forBases(t, func(t *testing.T, rt, base string) {
		c := toolContainer(t, rt, base)
		assert.Equal(t, "0\n", c.Exec(t, "id", "-u").Stdout, "runs as root")
		assert.Equal(t, Result{Stdout: "out", Stderr: "err", Code: 3},
			c.Exec(t, "sh", "-c", "printf out; printf err >&2; exit 3"))
	})
}

func TestMustExec(t *testing.T) {
	forBases(t, func(t *testing.T, rt, base string) {
		c := toolContainer(t, rt, base)
		assert.Equal(t, "out", c.MustExec(t, "sh", "-c", "printf out; printf err >&2"))

		_, tb := runStub(t, func(tb testing.TB) string {
			return c.MustExec(tb, "sh", "-c", "printf partial; printf boom >&2; exit 4")
		})
		require.True(t, tb.Failed(), "a non-zero exit fails the test")
		msg := tb.message()
		assert.Contains(t, msg, "printf partial; printf boom >&2; exit 4", "names the command")
		assert.Contains(t, msg, "exit 4", "names the exit code")
		assert.Contains(t, msg, "boom", "shows stderr")
	})
}

func TestCopy(t *testing.T) {
	first := map[string]string{"a.txt": "first a\n", "sub/b.txt": "first b\n", "sub/deeper/c.txt": "first c\n"}
	second := map[string]string{"d.txt": "second d\n", "other/e.txt": "second e\n"}
	forBases(t, func(t *testing.T, rt, base string) {
		c := toolContainer(t, rt, base)
		ctrTree := func(p string) map[string]string {
			tree := map[string]string{}
			require.NoError(t, json.Unmarshal([]byte(c.MustExec(t, "python3", "-c", ctrTreeScript, p)), &tree))
			return tree
		}
		hostFile := func(content string) string {
			p := filepath.Join(t.TempDir(), "file")
			require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
			return p
		}

		t.Run("file in", func(t *testing.T) {
			for _, content := range []string{"first\n", "second\n"} {
				c.CopyIn(t, hostFile(content), "/tmp/nvke-copy/in/file.txt")
				assert.Equal(t, map[string]string{".": content}, ctrTree("/tmp/nvke-copy/in/file.txt"))
			}
		})
		t.Run("tree in", func(t *testing.T) {
			for _, files := range []map[string]string{first, second} {
				src := writeTree(t, files)
				c.CopyIn(t, src, "/tmp/nvke-copy/in/tree")
				assert.Equal(t, hostTree(t, src), ctrTree("/tmp/nvke-copy/in/tree"))
			}
		})
		t.Run("file out", func(t *testing.T) {
			dst := filepath.Join(t.TempDir(), "out", "file.txt")
			for _, content := range []string{"first\n", "second\n"} {
				c.CopyIn(t, hostFile(content), "/tmp/nvke-copy/out/file.txt")
				c.CopyOut(t, "/tmp/nvke-copy/out/file.txt", dst)
				assert.Equal(t, map[string]string{".": content}, hostTree(t, dst))
			}
		})
		t.Run("tree out", func(t *testing.T) {
			dst := filepath.Join(t.TempDir(), "out", "tree")
			for _, files := range []map[string]string{first, second} {
				src := writeTree(t, files)
				c.CopyIn(t, src, "/tmp/nvke-copy/out/tree")
				c.CopyOut(t, "/tmp/nvke-copy/out/tree", dst)
				assert.Equal(t, hostTree(t, src), hostTree(t, dst))
			}
		})
	})
}

func TestServe(t *testing.T) {
	forBases(t, func(t *testing.T, rt, base string) {
		c := toolContainer(t, rt, base)
		one := []byte{0, 1, 2, 'o', 'n', 'e', 0xff}
		two := []byte("two\n")
		c.CopyIn(t, writeTree(t, map[string]string{"one.bin": string(one)}), "/srv/nvke-one")
		c.CopyIn(t, writeTree(t, map[string]string{"two.bin": string(two)}), "/srv/nvke-two")
		fetch := func(url string) []byte {
			out := c.MustExec(t, "python3", "-c",
				"import sys, urllib.request; sys.stdout.write(urllib.request.urlopen(sys.argv[1], timeout=10).read().hex())", url)
			b, err := hex.DecodeString(out)
			require.NoError(t, err)
			return b
		}

		first := c.Serve(t, "/srv/nvke-one")
		assert.Regexp(t, `^http://127\.0\.0\.1:[0-9]+/$`, first)
		assert.Equal(t, one, fetch(first+"one.bin"))

		second := c.Serve(t, "/srv/nvke-two")
		assert.NotEqual(t, first, second, "another port")
		assert.Equal(t, two, fetch(second+"two.bin"))
		assert.Equal(t, one, fetch(first+"one.bin"), "the first server still serves its own directory")
	})
}
