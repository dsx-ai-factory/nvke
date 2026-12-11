// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package containertest

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Container is a running container that a test drives. Start makes one, and
// the test's cleanup removes it.
type Container struct {
	runtime string
	name    string
	removed sync.Once
}

// Result is what a command run by Exec printed and how it exited.
type Result struct {
	Stdout, Stderr string
	Code           int
}

// Start runs image as root with no network, for linux/GOARCH, kept alive by an
// idle command. The container is removed when the test ends, without waiting
// out a stop timeout.
func Start(t testing.TB, runtime, image string) *Container {
	t.Helper()
	return startContainer(t, runtime, image, "--network", "none")
}

// startContainer is Start with the network left to the caller: args go to
// `run` before the image.
func startContainer(t testing.TB, rt, image string, args ...string) *Container {
	t.Helper()
	c := &Container{runtime: rt, name: "nvke-os-test-" + randomHex(t, 8)}
	t.Cleanup(func() { c.remove(t) })
	run := append([]string{"run", "--detach", "--name", c.name, "--platform", platform, "--user", "0:0"}, args...)
	runtimeCmd(t, rt, append(run, image, "sleep", "infinity")...)
	return c
}

// remove kills the container, then removes it. The idle command runs as PID 1,
// which ignores SIGTERM, so a plain stop would wait out the stop timeout.
func (c *Container) remove(t testing.TB) {
	t.Helper()
	c.removed.Do(func() {
		// kill fails when the container never started or already exited;
		// rm -f still removes it.
		_ = exec.Command(c.runtime, "kill", c.name).Run()
		var stderr bytes.Buffer
		cmd := exec.Command(c.runtime, "rm", "-f", c.name)
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil && !strings.Contains(strings.ToLower(stderr.String()), "no such container") {
			t.Errorf("%s rm -f %s: %v\n%s", c.runtime, c.name, err, stderr.String())
		}
	})
}

// Exec runs args in the container as root and returns its stdout, stderr and
// exit code. A non-zero exit does not fail the test.
func (c *Container) Exec(t testing.TB, args ...string) Result {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(c.runtime, append([]string{"exec", "--user", "0:0", c.name}, args...)...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	r := Result{Stdout: stdout.String(), Stderr: stderr.String()}
	var exit *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exit):
		r.Code = exit.ExitCode()
	default:
		t.Fatalf("%s exec %s %q: %v", c.runtime, c.name, args, err)
	}
	return r
}

// MustExec runs args as Exec does and returns stdout. A non-zero exit fails the
// test with the command, the exit code and stderr.
func (c *Container) MustExec(t testing.TB, args ...string) string {
	t.Helper()
	r := c.Exec(t, args...)
	if r.Code != 0 {
		t.Fatalf("%q in %s: exit %d\nstdout:\n%s\nstderr:\n%s", args, c.name, r.Code, r.Stdout, r.Stderr)
	}
	return r.Stdout
}

// CopyIn copies the file or directory tree at hostPath to ctrPath in the
// container, creating its parent. Whatever ctrPath held before is replaced.
func (c *Container) CopyIn(t testing.TB, hostPath, ctrPath string) {
	t.Helper()
	if !path.IsAbs(ctrPath) || path.Clean(ctrPath) == "/" {
		t.Fatalf("CopyIn: container path %q must be absolute and not /", ctrPath)
	}
	if _, err := os.Lstat(hostPath); err != nil {
		t.Fatalf("CopyIn: %v", err)
	}
	c.MustExec(t, "sh", "-c", `rm -rf -- "$1" && mkdir -p -- "$(dirname -- "$1")"`, "sh", ctrPath)
	runtimeCmd(t, c.runtime, "cp", hostPath, c.name+":"+ctrPath)
}

// CopyOut copies the file or directory tree at ctrPath in the container to
// hostPath, creating its parent. Whatever hostPath held before is replaced.
func (c *Container) CopyOut(t testing.TB, ctrPath, hostPath string) {
	t.Helper()
	clean := filepath.Clean(hostPath)
	if hostPath == "" || filepath.Dir(clean) == clean {
		t.Fatalf("CopyOut: host path %q must not be empty or a filesystem root", hostPath)
	}
	if err := os.RemoveAll(clean); err != nil {
		t.Fatalf("CopyOut: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(clean), 0o755); err != nil {
		t.Fatalf("CopyOut: %v", err)
	}
	runtimeCmd(t, c.runtime, "cp", c.name+":"+ctrPath, clean)
}

// serveScript serves argv[1] over HTTP on 127.0.0.1, on a port the kernel
// picks, and writes the port to argv[2] once it is bound.
const serveScript = `import functools, http.server, os, sys
d, port_file = sys.argv[1], sys.argv[2]
s = http.server.ThreadingHTTPServer(("127.0.0.1", 0), functools.partial(http.server.SimpleHTTPRequestHandler, directory=d))
with open(port_file + ".tmp", "w") as f:
    f.write(str(s.server_address[1]))
os.rename(port_file + ".tmp", port_file)
s.serve_forever()
`

// waitScript prints the port in argv[1] once the server on it answers, and
// fails after argv[2] seconds.
const waitScript = `import sys, time, urllib.request
port_file, deadline = sys.argv[1], time.monotonic() + float(sys.argv[2])
while True:
    try:
        port = int(open(port_file).read())
        urllib.request.urlopen("http://127.0.0.1:%d/" % port, timeout=2).close()
        print(port)
        break
    except Exception as e:
        if time.monotonic() > deadline:
            sys.exit("the server for %s did not answer: %s" % (port_file, e))
        time.sleep(0.1)
`

// Serve serves dir, a directory in the container, over plain HTTP with
// python3, bound to 127.0.0.1 inside the container on a free port. It returns
// http://127.0.0.1:<port>/ once the server answers. The server ends with the
// container.
func (c *Container) Serve(t testing.TB, dir string) string {
	t.Helper()
	c.MustExec(t, "test", "-d", dir)
	portFile := "/tmp/nvke-serve-" + randomHex(t, 8) + ".port"
	runtimeCmd(t, c.runtime, "exec", "--detach", "--user", "0:0", c.name, "python3", "-c", serveScript, dir, portFile)
	port := strings.TrimSpace(c.MustExec(t, "python3", "-c", waitScript, portFile, "30"))
	return "http://127.0.0.1:" + port + "/"
}
