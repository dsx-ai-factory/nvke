// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package files_test

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// filesDir is os-image/files, which holds the guard's files.
var filesDir = func() string {
	abs, err := filepath.Abs("..")
	if err != nil {
		panic(err)
	}
	return abs
}()

// fakeNode is a directory of fake id and nft commands for imds-guard.sh.
type fakeNode struct {
	bin string
	// table is where the fake nft keeps the loaded ruleset; `nft list table`
	// prints it, and a missing file means no table is loaded.
	table string
	// loads counts calls to `nft -f -`, one line each.
	loads string
}

// newFakeNode writes the fakes. spireUID is what `id -u spire` prints; empty
// means the user does not exist. The first failLoads loads fail, as a load
// does when the kernel rejects the ruleset.
func newFakeNode(t *testing.T, spireUID string, failLoads int) fakeNode {
	t.Helper()
	n := fakeNode{bin: t.TempDir()}
	state := t.TempDir()
	n.table = filepath.Join(state, "table")
	n.loads = filepath.Join(state, "loads")

	idScript := "#!/bin/sh\necho \"id: $2: no such user\" >&2\nexit 1\n"
	if spireUID != "" {
		idScript = "#!/bin/sh\n[ \"$1\" = -u ] && [ \"$2\" = spire ] || exit 1\necho " + spireUID + "\n"
	}
	nftScript := fmt.Sprintf(`#!/bin/sh
case "$*" in
  "-f -")
    echo x >>%[1]q
    if [ "$(wc -l <%[1]q)" -le %[3]d ]; then cat >/dev/null; echo "nft: simulated failure" >&2; exit 1; fi
    cat >%[2]q.new && mv %[2]q.new %[2]q ;;
  "list table inet nvke_imds_guard")
    # A table removed between a load and the next list: the list after the
    # first load finds nothing, once, if this marker exists.
    if [ -f %[2]q.vanish ]; then rm -f %[2]q.vanish %[2]q; fi
    [ -f %[2]q ] || { echo "Error: No such file or directory" >&2; exit 1; }
    cat %[2]q ;;
  *) echo "fake nft: unexpected arguments: $*" >&2; exit 2 ;;
esac
`, n.loads, n.table, failLoads)
	require.NoError(t, os.WriteFile(filepath.Join(n.bin, "id"), []byte(idScript), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(n.bin, "nft"), []byte(nftScript), 0o755))
	return n
}

// command returns imds-guard.sh with args, run against the fakes with short
// retry and watch intervals.
func (n fakeNode) command(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "bash", append([]string{filepath.Join(filesDir, "imds-guard.sh")}, args...)...)
	cmd.Env = append(os.Environ(),
		"PATH="+n.bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"NOTIFY_SOCKET=",
		"NVKE_IMDS_GUARD_START_DELAY=0.05",
		"NVKE_IMDS_GUARD_WATCH_INTERVAL=0.1",
	)
	return cmd
}

// run runs imds-guard.sh with args to completion.
func (n fakeNode) run(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	cmd := n.command(t, args...)
	var out, errOut strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	err = cmd.Run()
	return out.String(), errOut.String(), err
}

// loadCount is how many times the script ran `nft -f -`.
func (n fakeNode) loadCount(t *testing.T) int {
	t.Helper()
	data, err := os.ReadFile(n.loads)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	require.NoError(t, err)
	return strings.Count(string(data), "\n")
}

// loadedTable is the ruleset the fake nft holds; empty if none is loaded.
func (n fakeNode) loadedTable(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(n.table)
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	require.NoError(t, err)
	return string(data)
}

// syncBuffer collects a running command's output and can be read meanwhile.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// readFile returns a file under os-image/files.
func readFile(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(filesDir, name))
	require.NoError(t, err)
	return string(data)
}

// unitValues returns every value of key in a systemd unit or drop-in, with
// space-separated lists split, in file order.
func unitValues(content, key string) []string {
	var values []string
	for _, line := range strings.Split(content, "\n") {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), key+"="); ok {
			values = append(values, strings.Fields(value)...)
		}
	}
	return values
}

// scriptSetting returns NAME's value in imds-guard.sh.
func scriptSetting(t *testing.T, name string) string {
	t.Helper()
	match := regexp.MustCompile(`(?m)^` + name + `=(\S+)$`).FindStringSubmatch(readFile(t, "imds-guard.sh"))
	require.NotNil(t, match, "imds-guard.sh sets no %s", name)
	return match[1]
}

func TestIMDSGuardRuleset(t *testing.T) {
	tests := []struct {
		name        string
		spireUID    string
		wantAllowed string
		wantStderr  string
	}{
		{
			name:        "root and the spire user may connect",
			spireUID:    "996",
			wantAllowed: "meta skuid { 0, 996 } accept",
		},
		{
			name:        "without a spire user only root may connect",
			wantAllowed: "meta skuid { 0 } accept",
			wantStderr:  "no spire user; only root may reach the metadata service",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := newFakeNode(t, tt.spireUID, 0)
			rules, stderr, err := n.run(t, "--print")
			require.NoError(t, err, stderr)
			assert.Zero(t, n.loadCount(t), "--print must not load the ruleset")
			assert.Contains(t, stderr, tt.wantStderr)

			// Created, deleted and recreated in one transaction, so a load
			// never leaves the addresses open.
			assert.True(t, strings.HasPrefix(rules,
				"table inet nvke_imds_guard\ndelete table inet nvke_imds_guard\ntable inet nvke_imds_guard {\n"), rules)
			assert.Contains(t, rules, "type filter hook output priority filter; policy accept;")
			// Every TCP port, not just 80: user-data is on 7777. Both families.
			assert.Contains(t, rules, "ip daddr 169.254.169.254 meta l4proto tcp jump imds")
			assert.Contains(t, rules, "ip6 daddr fd00:76b9::254 meta l4proto tcp jump imds")
			assert.Contains(t, rules, tt.wantAllowed)
			assert.Contains(t, rules, "counter reject with tcp reset")
			assert.Contains(t, rules, "type filter hook forward priority filter; policy accept;")
			assert.Contains(t, rules, "ip daddr 169.254.169.254 counter reject with icmpx admin-prohibited")
			assert.Contains(t, rules, "ip6 daddr fd00:76b9::254 counter reject with icmpx admin-prohibited")

			// Established connections are let through before the uid check, and
			// the uid check comes before the reject.
			established := strings.Index(rules, "ct state established,related accept")
			allowed := strings.Index(rules, tt.wantAllowed)
			reject := strings.Index(rules, "reject with tcp reset")
			assert.True(t, established >= 0 && established < allowed && allowed < reject, rules)
		})
	}
}

func TestIMDSGuardRulesetIsValidNftables(t *testing.T) {
	// `nft -c` has the kernel check the ruleset without loading it, which
	// needs nft and CAP_NET_ADMIN. imds-guard-functional.sh loads it for real.
	if _, err := exec.LookPath("nft"); err != nil {
		t.Skip("nft is not installed")
	}
	rules, stderr, err := newFakeNode(t, "996", 0).run(t, "--print")
	require.NoError(t, err, stderr)
	check := exec.CommandContext(t.Context(), "nft", "-c", "-f", "-")
	check.Stdin = strings.NewReader(rules)
	out, err := check.CombinedOutput()
	if err != nil && strings.Contains(string(out), "Operation not permitted") {
		t.Skip("nft -c needs CAP_NET_ADMIN")
	}
	require.NoError(t, err, string(out))
}

func TestIMDSGuardLoadsTheRulesetOnce(t *testing.T) {
	n := newFakeNode(t, "996", 0)
	printed, stderr, err := n.run(t, "--print")
	require.NoError(t, err, stderr)

	_, stderr, err = n.run(t)
	require.NoError(t, err, stderr)
	assert.Equal(t, 1, n.loadCount(t))
	assert.Equal(t, printed, n.loadedTable(t))
	assert.Contains(t, stderr, "169.254.169.254 and fd00:76b9::254 restricted to uids 0, 996")
}

func TestIMDSGuardReloadFailsWhenNftFails(t *testing.T) {
	// ExecReload loads once, with no retry, and reports the failure.
	n := newFakeNode(t, "996", 1)
	_, stderr, err := n.run(t)
	require.Error(t, err)
	assert.Contains(t, stderr, "simulated failure")
	assert.NotContains(t, stderr, "restricted to")
}

func TestIMDSGuardStartRetries(t *testing.T) {
	tests := []struct {
		name      string
		failLoads int
		wantErr   bool
	}{
		{name: "loads at once", failLoads: 0},
		{name: "a passing failure is retried", failLoads: 3},
		{name: "gives up after the last attempt", failLoads: 10, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := newFakeNode(t, "996", tt.failLoads)
			_, stderr, err := n.run(t, "--start")
			if tt.wantErr {
				require.Error(t, err)
				assert.Equal(t, 10, n.loadCount(t))
				assert.Contains(t, stderr, "could not load the nvke_imds_guard table after 10 attempts")
				assert.Empty(t, n.loadedTable(t))
				return
			}
			require.NoError(t, err, stderr)
			assert.Equal(t, tt.failLoads+1, n.loadCount(t))
			assert.Equal(t, tt.failLoads, strings.Count(stderr, "retrying in"))
			assert.Contains(t, stderr, "restricted to uids 0, 996")
			assert.NotEmpty(t, n.loadedTable(t))
		})
	}
}

// startWatch starts imds-guard.sh --watch against n and stops it at cleanup.
func startWatch(t *testing.T, n fakeNode) *syncBuffer {
	t.Helper()
	cmd := n.command(t, "--watch")
	stderr := &syncBuffer{}
	cmd.Stderr = stderr
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return stderr
}

func TestIMDSGuardWatchLoadsFirst(t *testing.T) {
	// A table changed while no watcher ran is replaced, not taken as the
	// reference.
	n := newFakeNode(t, "996", 0)
	want, stderr, err := n.run(t, "--print")
	require.NoError(t, err, stderr)
	require.NoError(t, os.WriteFile(n.table, []byte(want+"\t\tmeta skuid 1000 accept\n"), 0o644))

	out := startWatch(t, n)
	require.Eventually(t, func() bool { return strings.Contains(out.String(), "watching the nvke_imds_guard table") },
		5*time.Second, 20*time.Millisecond)
	assert.Equal(t, want, n.loadedTable(t))
	assert.Equal(t, 1, n.loadCount(t))
}

func TestIMDSGuardWatchReloadsATableRemovedBeforeItsReference(t *testing.T) {
	// systemd reports the watcher active before its first load is listed; a
	// table removed in that moment must still be loaded again, not taken as
	// the reference.
	n := newFakeNode(t, "996", 0)
	require.NoError(t, os.WriteFile(n.table+".vanish", nil, 0o644))
	out := startWatch(t, n)
	require.Eventually(t, func() bool { return n.loadCount(t) == 2 && n.loadedTable(t) != "" },
		5*time.Second, 20*time.Millisecond)
	assert.Contains(t, out.String(), "the nvke_imds_guard table was removed; loading it again")
}

func TestIMDSGuardWatchRestoresTheTable(t *testing.T) {
	n := newFakeNode(t, "996", 0)
	stderrBuf := startWatch(t, n)
	stderr := stderrBuf
	require.Eventually(t, func() bool { return n.loadCount(t) == 1 && n.loadedTable(t) != "" },
		10*time.Second, 20*time.Millisecond)
	want := n.loadedTable(t)

	// An unchanged table is left alone, so its counters keep counting.
	time.Sleep(500 * time.Millisecond)
	assert.Equal(t, 1, n.loadCount(t), stderr.String())

	// restored waits until the watcher has loaded the table for the nth time
	// and taken it as its new reference, which it does within an interval.
	restored := func(loads int) {
		t.Helper()
		require.Eventually(t, func() bool { return n.loadCount(t) == loads && n.loadedTable(t) == want },
			5*time.Second, 20*time.Millisecond)
		time.Sleep(300 * time.Millisecond)
		assert.Equal(t, loads, n.loadCount(t), "the restored table was loaded again: %s", stderr.String())
	}

	// Removed, as `nft delete table` or `nft flush ruleset` would.
	require.NoError(t, os.Remove(n.table))
	restored(2)
	assert.Contains(t, stderr.String(), "the nvke_imds_guard table was removed; loading it again")

	// Changed, as an inserted accept rule would.
	require.NoError(t, os.WriteFile(n.table, []byte(want+"\t\tmeta skuid 1000 accept\n"), 0o644))
	restored(3)
	assert.Contains(t, stderr.String(), "the nvke_imds_guard table was changed; loading it again")
}

func TestIMDSGuardAddressesAgree(t *testing.T) {
	want := []string{scriptSetting(t, "IMDS_IPV4") + "/32", scriptSetting(t, "IMDS_IPV6") + "/128"}

	dropIn := readFile(t, "kubepods-imds-guard.conf")
	assert.Contains(t, dropIn, "\n[Slice]\n")
	got := unitValues(dropIn, "IPAddressDeny")
	slices.Sort(got)
	slices.Sort(want)
	assert.Equal(t, want, got, "kubepods-imds-guard.conf must deny exactly the addresses imds-guard.sh guards")
}

func TestIMDSGuardAllowsTheUserSPIRERunsAs(t *testing.T) {
	assert.Equal(t, []string{scriptSetting(t, "SPIRE_USER")}, unitValues(readFile(t, "spire-agent.service"), "User"))
}

func TestIMDSGuardUnit(t *testing.T) {
	unit := readFile(t, "nvke-imds-guard.service")

	assert.Equal(t, []string{"no"}, unitValues(unit, "DefaultDependencies"))
	assert.Equal(t, []string{"oneshot"}, unitValues(unit, "Type"))
	assert.Equal(t, []string{"yes"}, unitValues(unit, "RemainAfterExit"))
	assert.Equal(t, []string{"/usr/lib/nvke/imds-guard.sh", "--start"}, unitValues(unit, "ExecStart"))
	assert.Equal(t, []string{"/usr/lib/nvke/imds-guard.sh"}, unitValues(unit, "ExecReload"))
	// The retries (10 x 3s) fit inside the start timeout.
	assert.Equal(t, []string{"60"}, unitValues(unit, "TimeoutStartSec"))
	script := readFile(t, "imds-guard.sh")
	assert.Contains(t, script, `START_ATTEMPTS="${NVKE_IMDS_GUARD_START_ATTEMPTS:-10}"`)
	assert.Contains(t, script, `START_DELAY="${NVKE_IMDS_GUARD_START_DELAY:-3}"`)
	// No Restart=: a restart of this unit would restart both agents.
	assert.Empty(t, unitValues(unit, "Restart"))
	// Loaded before the network comes up and before every unit with default
	// dependencies.
	assert.Subset(t, unitValues(unit, "Before"), []string{"network-pre.target", "sysinit.target"})
	assert.ElementsMatch(t, []string{"network-pre.target", "nvke-imds-guard-watch.service"}, unitValues(unit, "Wants"))
	assert.Contains(t, unitValues(unit, "After"), "nftables.service")
	assert.NotContains(t, unitValues(unit, "After"), "local-fs.target")
	// nftables.service flushes the ruleset on reload; reload the guard after it.
	assert.Equal(t, []string{"nftables.service"}, unitValues(unit, "ReloadPropagatedFrom"))
	// Not PartOf: a stop or restart of nftables would stop or restart both agents.
	assert.Empty(t, unitValues(unit, "PartOf"))
	assert.Empty(t, unitValues(unit, "ExecStop"), "stopping the unit must not open the addresses")
	assert.Equal(t, []string{"sysinit.target"}, unitValues(unit, "WantedBy"))
	// The agents require the guard from their own drop-ins, which the package
	// ships, rather than through links that enabling this unit would make.
	assert.Empty(t, unitValues(unit, "RequiredBy"))
}

func TestIMDSGuardAgentDropIn(t *testing.T) {
	// Fail closed: the node's identity services do not start without the rules.
	dropIn := readFile(t, "50-nvke-imds-guard.conf")
	assert.Equal(t, []string{"nvke-imds-guard.service"}, unitValues(dropIn, "Requires"))
	assert.Equal(t, []string{"nvke-imds-guard.service"}, unitValues(dropIn, "After"))
}

func TestIMDSGuardWatchUnit(t *testing.T) {
	unit := readFile(t, "nvke-imds-guard-watch.service")

	assert.Equal(t, []string{"/usr/lib/nvke/imds-guard.sh", "--watch"}, unitValues(unit, "ExecStart"))
	assert.Equal(t, []string{"always"}, unitValues(unit, "Restart"))
	assert.Equal(t, []string{"nvke-imds-guard.service"}, unitValues(unit, "PartOf"))
	assert.Contains(t, unitValues(unit, "After"), "nvke-imds-guard.service")
	// Nothing requires the watcher, so restarting it never restarts an agent;
	// and it is started by the guard, not enabled on its own.
	assert.Empty(t, unitValues(unit, "RequiredBy"))
	assert.Empty(t, unitValues(unit, "WantedBy"))
	assert.NotContains(t, unit, "[Install]")
}
