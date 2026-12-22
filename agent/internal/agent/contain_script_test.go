// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These run the break-glass scripts with systemctl, crictl and docker stubbed on PATH.

const (
	nodeScriptPath   = "../../scripts/nvke-contain-node.sh"
	remoteScriptPath = "../../scripts/nvke-contain-remote.sh"
)

const systemctlStub = `#!/bin/sh
echo "systemctl $*" >> "$STUB_DIR/calls"
case $1 in
mask)
	# A mask that fails once, then works.
	if [ -f "$STUB_DIR/mask-fails-once" ]; then rm "$STUB_DIR/mask-fails-once"; exit 1; fi
	# Like systemd, refuse to replace a regular file where the unit lives.
	if [ -f "$NVKE_CONTAIN_KUBELET_UNIT_FILE" ] && [ ! -L "$NVKE_CONTAIN_KUBELET_UNIT_FILE" ]; then
		echo "Failed to mask unit: File '$NVKE_CONTAIN_KUBELET_UNIT_FILE' already exists" >&2
		exit 1
	fi
	echo masked > "$STUB_DIR/enabled"
	;;
kill) [ -f "$STUB_DIR/kubelet-survives" ] || echo inactive > "$STUB_DIR/active" ;;
is-enabled) cat "$STUB_DIR/enabled"; [ "$(cat "$STUB_DIR/enabled")" = masked ] && exit 1 ;;
is-active) cat "$STUB_DIR/active"; [ "$(cat "$STUB_DIR/active")" = active ] || exit 3 ;;
esac
exit 0
`

// crictl reads a table of running containers, one per line in containers.db:
//
//	ID CONTAINER POD NAMESPACE COMPONENT TIER
//
// COMPONENT and TIER are the pod's labels ("-" for none). pods and ps apply the
// filters they are given, as the real crictl does. stop removes a container unless its
// ID is listed in the file immortal.
const crictlStub = `#!/bin/sh
echo "crictl $*" >> "$STUB_DIR/calls"
db=$STUB_DIR/containers.db
case $1 in
pods)
	[ -f "$STUB_DIR/list-fails" ] && exit 1
	ns=; component=; tier=
	while [ $# -gt 0 ]; do
		case $1 in
		--namespace) ns=$2 ;;
		--label)
			case $2 in
			component=*) component=${2#component=} ;;
			tier=*) tier=${2#tier=} ;;
			esac
			;;
		esac
		shift
	done
	awk -v ns="$ns" -v c="$component" -v t="$tier" '$4==ns && $5==c && $6==t {print $3}' "$db" | sort -u
	exit 0
	;;
ps)
	[ -f "$STUB_DIR/list-fails" ] && exit 1
	pod=; name=
	while [ $# -gt 0 ]; do
		case $1 in
		--pod) pod=$2 ;;
		--name) name=${2#^}; name=${name%\$} ;;
		esac
		shift
	done
	awk -v p="$pod" -v n="$name" '$3==p && $2==n {print $1}' "$db"
	exit 0
	;;
stop)
	for last; do :; done
	[ -f "$STUB_DIR/immortal" ] && grep -qx "$last" "$STUB_DIR/immortal" && exit 0
	grep -v "^$last " "$db" > "$db.new"
	mv "$db.new" "$db"
	exit 0
	;;
esac
exit 0
`

// docker stands in for a transport: "docker exec -i NAME sh -s". A container named
// like "down*" is unreachable (exit 255, as ssh reports); any other runs the script.
const dockerStub = `#!/bin/sh
echo "docker $*" >> "$STUB_DIR/transport-calls"
case $3 in
down*) cat > /dev/null; echo "no route to host" >&2; exit 255 ;;
hangzero*) trap 'exit 0' TERM; cat > /dev/null; sleep 30 & wait ;;
stubborn*) trap '' TERM; cat > /dev/null; while :; do sleep 1; done ;;
hang*) cat > /dev/null; exec sleep 30 ;;
esac
exec sh -s
`

type containFixture struct {
	extraEnv []string
	t        *testing.T
	dir      string
	bin      string
	path     string
}

func newContainFixture(t *testing.T) *containFixture {
	t.Helper()
	f := &containFixture{t: t, dir: t.TempDir(), bin: t.TempDir()}
	for name, body := range map[string]string{
		"systemctl": systemctlStub, "crictl": crictlStub, "docker": dockerStub,
	} {
		require.NoError(t, os.WriteFile(filepath.Join(f.bin, name), []byte(body), 0o755)) //nolint:gosec // an executable stub
	}
	f.write("enabled", "enabled\n")
	f.write("active", "active\n")
	f.write("containers.db", "api-1 kube-apiserver pod-api kube-system kube-apiserver control-plane\n"+
		"etcd-1 etcd pod-etcd kube-system etcd control-plane\n")
	f.path = f.bin + string(os.PathListSeparator) + "/usr/bin:/bin"
	return f
}

func (f *containFixture) unitFile() string {
	return filepath.Join(f.dir, "kubelet.service")
}

func (f *containFixture) write(name, body string) {
	f.t.Helper()
	require.NoError(f.t, os.WriteFile(filepath.Join(f.dir, name), []byte(body), 0o644)) //nolint:gosec // test state
}

func (f *containFixture) read(name string) string {
	f.t.Helper()
	b, err := os.ReadFile(filepath.Join(f.dir, name))
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	require.NoError(f.t, err)
	return string(b)
}

func (f *containFixture) run(name string, args ...string) (string, int) {
	f.t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(),
		"PATH="+f.path, "STUB_DIR="+f.dir, "NVKE_CONTAIN_INTERVAL=0", "NVKE_CONTAIN_ATTEMPTS=3",
		"NVKE_CONTAIN_KUBELET_UNIT_FILE="+f.unitFile())
	cmd.Env = append(cmd.Env, f.extraEnv...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		return out.String(), 0
	case errors.As(err, &exitErr):
		return out.String(), exitErr.ExitCode()
	default:
		f.t.Fatalf("running %s: %v", name, err)
		return "", -1
	}
}

func TestContainNodeScriptContainsEverything(t *testing.T) {
	f := newContainFixture(t)

	out, rc := f.run("sh", nodeScriptPath)

	assert.Equal(t, 0, rc, out)
	assert.Contains(t, out, "kubelet\tverified")
	assert.Contains(t, out, "kube-apiserver\tverified")
	assert.Contains(t, out, "etcd\tverified")
	assert.Contains(t, out, "contained=true")

	calls := f.read("calls")
	mask := strings.Index(calls, "systemctl mask kubelet")
	kill := strings.Index(calls, "systemctl kill --kill-whom=all --signal=SIGKILL kubelet")
	crictlStop := strings.Index(calls, "crictl stop --timeout 0 api-1")
	require.GreaterOrEqual(t, mask, 0, calls)
	assert.Less(t, mask, kill, "the kubelet is masked before it is killed")
	assert.Less(t, kill, crictlStop, "the kubelet goes before any container")
	assert.Contains(t, calls, "crictl stop --timeout 0 etcd-1")
	assert.NotContains(t, f.read("containers.db"), "api-1 ")
}

func TestContainNodeScriptParksAKubeletUnitThatIsARegularFile(t *testing.T) {
	f := newContainFixture(t)
	f.write("kubelet.service", "[Unit]\nDescription=kubelet\n")

	out, rc := f.run("sh", nodeScriptPath)

	assert.Equal(t, 0, rc, out)
	assert.Contains(t, out, "kubelet\tverified")
	assert.NoFileExists(t, f.unitFile())
	assert.Equal(t, "[Unit]\nDescription=kubelet\n", f.read("kubelet.service.nvke-contained"), "the unit is kept for recovery")

	out, rc = f.run("sh", nodeScriptPath)
	assert.Equal(t, 0, rc, out)
}

func TestContainNodeScriptIsIdempotent(t *testing.T) {
	f := newContainFixture(t)
	_, rc := f.run("sh", nodeScriptPath)
	require.Equal(t, 0, rc)

	out, rc := f.run("sh", nodeScriptPath)

	assert.Equal(t, 0, rc, out)
	assert.Contains(t, out, "contained=true")
}

func TestContainNodeScriptReportsAKubeletThatWillNotDieAndStillKillsTheRest(t *testing.T) {
	f := newContainFixture(t)
	f.write("kubelet-survives", "")

	out, rc := f.run("sh", nodeScriptPath)

	assert.Equal(t, 1, rc, out)
	assert.Contains(t, out, "kubelet\tFAILED")
	assert.Contains(t, out, "kube-apiserver\tverified")
	assert.Contains(t, out, "etcd\tverified")
	assert.Contains(t, out, "contained=false")
}

func TestContainNodeScriptReportsAContainerThatSurvives(t *testing.T) {
	f := newContainFixture(t)
	f.write("immortal", "etcd-1\n")

	out, rc := f.run("sh", nodeScriptPath)

	assert.Equal(t, 1, rc, out)
	assert.Contains(t, out, "etcd\tFAILED\tetcd container(s) still running")
	assert.Contains(t, out, "kube-apiserver\tverified")
}

// A runtime that cannot be listed must not read as "nothing running".
func TestContainNodeScriptDoesNotTreatAFailedListingAsEmpty(t *testing.T) {
	f := newContainFixture(t)
	f.write("list-fails", "")

	out, rc := f.run("sh", nodeScriptPath)

	assert.Equal(t, 1, rc, out)
	assert.Contains(t, out, "kube-apiserver\tFAILED\tcould not list")
	assert.Contains(t, out, "etcd\tFAILED\tcould not list")
	assert.Contains(t, out, "kubelet\tverified")
}

func TestContainRemoteDocker(t *testing.T) {
	t.Run("every node contained", func(t *testing.T) {
		f := newContainFixture(t)

		out, rc := f.run("bash", remoteScriptPath, "docker", "node-a", "node-b")

		assert.Equal(t, 0, rc, out)
		assert.Contains(t, out, "all 2 node(s) contained")
		transport := f.read("transport-calls")
		assert.Contains(t, transport, "docker exec -i node-a sh -s")
		assert.Contains(t, transport, "docker exec -i node-b sh -s")
	})

	t.Run("an unreachable node is named and fails the run", func(t *testing.T) {
		f := newContainFixture(t)

		out, rc := f.run("bash", remoteScriptPath, "docker", "node-a", "down-b")

		assert.Equal(t, 1, rc, out)
		assert.Regexp(t, `down-b\s+UNREACHABLE \(exit 255\)`, out)
		assert.Regexp(t, `node-a\s+contained`, out)
		assert.Contains(t, out, "1 of 2 node(s) are NOT confirmed contained")
	})

	t.Run("a node that is not fully contained fails the run and shows why", func(t *testing.T) {
		f := newContainFixture(t)
		f.write("immortal", "etcd-1\n")

		out, rc := f.run("bash", remoteScriptPath, "docker", "node-a")

		assert.Equal(t, 1, rc, out)
		assert.Regexp(t, `node-a\s+NOT CONTAINED`, out)
		assert.Contains(t, out, "etcd\tFAILED")
	})
}

func TestContainRemoteUsageErrors(t *testing.T) {
	for name, args := range map[string][]string{
		"no transport":      {},
		"unknown transport": {"carrier-pigeon", "node-a"},
		"docker no targets": {"docker"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newContainFixture(t)

			out, rc := f.run("bash", append([]string{remoteScriptPath}, args...)...)

			assert.Equal(t, 2, rc, out)
			assert.Contains(t, out, "usage:")
		})
	}
}

// Containment must kill only kubeadm's control-plane static pods. A customer pod can
// have a container named etcd, and so can another kube-system pod, even one whose
// name starts with the static pod's.
func TestContainNodeScriptLeavesLookalikeContainersAlone(t *testing.T) {
	f := newContainFixture(t)
	f.write("containers.db", f.read("containers.db")+
		"customer-etcd-1 etcd app-0 default - -\n"+
		"backup-etcd-1 etcd etcd-backup kube-system - -\n"+
		"customer-api-1 kube-apiserver kube-apiserver-clone default kube-apiserver control-plane\n")

	out, rc := f.run("sh", nodeScriptPath)

	assert.Equal(t, 0, rc, out)
	calls := f.read("calls")
	assert.Contains(t, calls, "crictl stop --timeout 0 etcd-1")
	assert.Contains(t, calls, "crictl stop --timeout 0 api-1")
	db := f.read("containers.db")
	for _, id := range []string{"customer-etcd-1", "backup-etcd-1", "customer-api-1"} {
		assert.NotContains(t, calls, "crictl stop --timeout 0 "+id, "%s was stopped", id)
		assert.Contains(t, db, id+" ", "%s is gone", id)
	}
}

// Empty is-active output, such as a failed systemctl, must not verify.
func TestContainNodeScriptDoesNotVerifyAnUnknownKubeletState(t *testing.T) {
	f := newContainFixture(t)
	f.write("active", "")
	f.write("kubelet-survives", "")

	out, rc := f.run("sh", nodeScriptPath)

	assert.Equal(t, 1, rc, out)
	assert.Contains(t, out, "kubelet\tFAILED")
}

// A second run must never replace the saved unit, which recovery needs.
func TestContainNodeScriptDoesNotOverwriteASavedKubeletUnit(t *testing.T) {
	f := newContainFixture(t)
	f.write("kubelet.service", "new")
	f.write("kubelet.service.nvke-contained", "original")

	_, _ = f.run("sh", nodeScriptPath)

	assert.Equal(t, "original", f.read("kubelet.service.nvke-contained"))
}

// One node that connects and then hangs must not hold back the other results.
func TestContainRemoteTimesOutAHungNode(t *testing.T) {
	f := newContainFixture(t)
	f.extraEnv = []string{"NVKE_CONTAIN_TIMEOUT=5"}
	start := time.Now()

	out, rc := f.run("bash", remoteScriptPath, "docker", "node-a", "hang-b")

	assert.Equal(t, 1, rc, out)
	assert.Regexp(t, `hang-b\s+TIMED OUT after 5s`, out)
	assert.Regexp(t, `node-a\s+contained`, out)
	assert.Less(t, time.Since(start), 20*time.Second, "the run waited for the hung node")
}

// A run that stopped between the link and the remove leaves both names on one file.
// The next run must finish the removal, or mask can never succeed.
func TestContainNodeScriptFinishesAnInterruptedParking(t *testing.T) {
	f := newContainFixture(t)
	f.write("kubelet.service", "[Unit]\n")
	require.NoError(t, os.Link(f.unitFile(), f.unitFile()+".nvke-contained"))

	out, rc := f.run("sh", nodeScriptPath)

	assert.Equal(t, 0, rc, out)
	assert.NoFileExists(t, f.unitFile())
	assert.Equal(t, "[Unit]\n", f.read("kubelet.service.nvke-contained"))
}

// Some transports, such as the docker CLI, exit 0 when they are terminated. A target
// that was still running at the deadline must never be reported as contained.
func TestContainRemoteDoesNotTrustTheExitStatusOfATimedOutTarget(t *testing.T) {
	f := newContainFixture(t)
	f.extraEnv = []string{"NVKE_CONTAIN_TIMEOUT=5"}

	out, rc := f.run("bash", remoteScriptPath, "docker", "node-a", "hangzero-b")

	assert.Equal(t, 1, rc, out)
	assert.Regexp(t, `hangzero-b\s+TIMED OUT`, out)
	assert.NotRegexp(t, `hangzero-b\s+contained`, out)
	assert.Regexp(t, `node-a\s+contained`, out)
}

// A transport that ignores SIGTERM must not block the run indefinitely.
func TestContainRemoteKillsATransportThatIgnoresTerm(t *testing.T) {
	f := newContainFixture(t)
	f.extraEnv = []string{"NVKE_CONTAIN_TIMEOUT=5"}
	start := time.Now()

	out, rc := f.run("bash", remoteScriptPath, "docker", "node-a", "stubborn-b")

	assert.Equal(t, 1, rc, out)
	assert.Regexp(t, `stubborn-b\s+TIMED OUT`, out)
	assert.Less(t, time.Since(start), 25*time.Second, "the run waited for a transport that ignores SIGTERM")
}

// A mask that failed, or that an overlapping run removed, is put back by the next
// attempt, so the node ends masked instead of reporting a stale result.
func TestContainNodeScriptPutsBackAMaskThatFailed(t *testing.T) {
	f := newContainFixture(t)
	f.write("mask-fails-once", "")

	out, rc := f.run("sh", nodeScriptPath)

	assert.Equal(t, 0, rc, out)
	assert.Contains(t, out, "kubelet\tverified")
}
