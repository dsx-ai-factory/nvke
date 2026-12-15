// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package containertest

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// stubTB records Skip and Fatal instead of acting on the real test, and ends
// its goroutine with runtime.Goexit as testing.T does. Everything else goes to
// the embedded real test.
type stubTB struct {
	testing.TB

	mu      sync.Mutex
	skipped bool
	failed  bool
	msgs    []string
}

func (s *stubTB) record(skip, fail bool, msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.skipped = s.skipped || skip
	s.failed = s.failed || fail
	s.msgs = append(s.msgs, msg)
}

func (s *stubTB) Skip(args ...any) { s.record(true, false, fmt.Sprint(args...)); runtime.Goexit() }

func (s *stubTB) Skipf(format string, args ...any) {
	s.record(true, false, fmt.Sprintf(format, args...))
	runtime.Goexit()
}

func (s *stubTB) SkipNow() { s.record(true, false, ""); runtime.Goexit() }

func (s *stubTB) Fatal(args ...any) { s.record(false, true, fmt.Sprint(args...)); runtime.Goexit() }

func (s *stubTB) Fatalf(format string, args ...any) {
	s.record(false, true, fmt.Sprintf(format, args...))
	runtime.Goexit()
}

func (s *stubTB) FailNow() { s.record(false, true, ""); runtime.Goexit() }

func (s *stubTB) Error(args ...any) { s.record(false, true, fmt.Sprint(args...)) }

func (s *stubTB) Errorf(format string, args ...any) {
	s.record(false, true, fmt.Sprintf(format, args...))
}

func (s *stubTB) Fail() { s.record(false, true, "") }

func (s *stubTB) Failed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failed
}

func (s *stubTB) Skipped() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.skipped
}

func (s *stubTB) message() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.msgs, "\n")
}

// runStub runs f with a stubTB in its own goroutine, so a Skip or Fatal ends
// only that goroutine, and returns what f returned and the stub.
func runStub[T any](t *testing.T, f func(tb testing.TB) T) (T, *stubTB) {
	t.Helper()
	s := &stubTB{TB: t}
	var v T
	done := make(chan struct{})
	go func() {
		defer close(done)
		v = f(s)
	}()
	<-done
	return v, s
}

// forBases is a container test's body: it starts with Runtime, runs in
// parallel with the other container tests, and runs f for every base as a
// parallel subtest. Runtime comes first, while the unit tests' t.Setenv cannot
// be in effect.
func forBases(t *testing.T, f func(t *testing.T, rt, base string)) {
	t.Helper()
	rt := Runtime(t)
	t.Parallel()
	eachBase(t, rt, f)
}

// eachBase runs f for every base as a parallel subtest of t.
func eachBase(t *testing.T, rt string, f func(t *testing.T, rt, base string)) {
	t.Helper()
	for _, base := range Bases {
		t.Run(base[strings.LastIndex(base, "/")+1:], func(t *testing.T) {
			t.Parallel()
			f(t, rt, base)
		})
	}
}

// toolContainer starts a container from base's tool image.
func toolContainer(t *testing.T, rt, base string) *Container {
	t.Helper()
	return Start(t, rt, ToolImage(t, rt, base))
}

// hostTree maps every directory (with a trailing slash) and file under root to
// its content; a file root maps to ".".
func hostTree(t *testing.T, root string) map[string]string {
	t.Helper()
	tree := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		switch {
		case d.IsDir() && rel != ".":
			tree[filepath.ToSlash(rel)+"/"] = ""
		case !d.IsDir():
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			tree[filepath.ToSlash(rel)] = string(b)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

// ctrTreeScript prints hostTree's map for a path in the container as JSON.
const ctrTreeScript = `import json, os, sys
root, tree = sys.argv[1], {}
if os.path.isfile(root):
    tree["."] = open(root).read()
for d, dirs, files in os.walk(root):
    for n in dirs:
        tree[os.path.relpath(os.path.join(d, n), root) + "/"] = ""
    for n in files:
        tree[os.path.relpath(os.path.join(d, n), root)] = open(os.path.join(d, n)).read()
print(json.dumps(tree))
`

// writeTree writes files (relative path to content) under a new directory and
// returns it.
func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for rel, content := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}
