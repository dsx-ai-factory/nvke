#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
# The macOS package build, in nixpkgs' stock Linux builder (darwin.linux-builder).
# Included by the flake's writeShellApplication, which prepends the variables
# checked below and puts every host command used here on PATH.
#
# The VM has no SSH and no port. Its serial console logs the guest's `builder`
# user in, and this types one line there to run stock-guest.sh. Everything else
# moves through the VM's /tmp/xchg share ($xchg here), one file per run and role:
#
#   File            Written by   Holds
#   src-ID.tar      this script  the checkout's tracked and untracked files
#   env-ID.sh       this script  the build's settings, credentials included; the guest deletes it
#   run-ID.sh       this script  stock-guest.sh
#   imds-agent-ID   this script  IMDS_AGENT_FILE, when set
#   started-ID      the guest    nothing; it marks the build as started
#   log-ID          the guest    the build's output, streamed to the terminal
#   out-ID.tar      the guest    the artifacts, on success
#   status-ID       the guest    the build's exit status, written last
set -euo pipefail
: "${arch:?}" "${vm_drv:?}" "${vm_program:?}" "${guest_script:?}"
source_dir=$PWD
artifacts=
check=0
while (($#)); do
  case "$1" in
    --source) source_dir=${2:?--source requires a path}; shift 2 ;;
    --output) artifacts=${2:?--output requires a path}; shift 2 ;;
    --check) check=1; shift ;;
    --help|-h) echo 'Usage: build-packages [--check] --output PATH [--source CHECKOUT]'; exit 0 ;;
    *) echo "Unknown argument: $1" >&2; exit 2 ;;
  esac
done
if [[ "$check" == 0 ]]; then : "${artifacts:?--output is required}"; fi
boot_timeout=${NKE_BUILDER_BOOT_TIMEOUT:-900}
start_timeout=${NKE_BUILDER_START_TIMEOUT:-120}
for timeout in "$boot_timeout" "$start_timeout"; do
  if [[ ! "$timeout" =~ ^[1-9][0-9]*$ ]]; then
    echo "NKE_BUILDER_BOOT_TIMEOUT and NKE_BUILDER_START_TIMEOUT must be whole seconds" >&2
    exit 2
  fi
done

die() { echo "$*" >&2; exit 1; }

state=${NKE_BUILDER_STATE_DIR:-${XDG_CACHE_HOME:-$HOME/.cache}/nke/builders/$arch}/stock
mkdir -p "$state"
# It holds the open share and the guest's disk; no other host user needs it.
chmod 700 "$state"
mkdir -p "$state/keys"
# Paths are compared as strings below.
state=$(realpath -- "$state")
# QEMU inherits the lock, so it is held until the VM exits, even if this script is killed.
exec {lock_fd}>"$state/build.lock"
flock -n "$lock_fd" || die "Builder state is already in use: $state"

# The guest is nixpkgs' own, fetched from the binary cache: a Mac cannot build it.
# The out-link is a GC root, so a garbage collection cannot delete it mid-run.
vm=$(nix build --out-link "$state/vm" --print-out-paths "$vm_drv^out") ||
  die "nixpkgs' Linux builder guest is not in the binary cache for this nixpkgs pin, and a Mac cannot build it. See os-image/nix/README.md."
if [[ "$check" == 1 ]]; then exit 0; fi

repo=$(git -C "$source_dir" rev-parse --show-toplevel)
repo=$(realpath -- "$repo")
mkdir -p -- "$artifacts"
artifacts=$(realpath -- "$artifacts")
case "$artifacts/" in
  "$state/"*) echo "--output must be outside the stock builder's state directory, $state" >&2; exit 2 ;;
esac
# --output's files are not archived: one that holds the checkout would leave the guest no source.
case "$repo/" in
  "${artifacts%/}/"*) echo "--output must not hold the checkout, $repo" >&2; exit 2 ;;
esac
if [[ -n "${IMDS_AGENT_FILE:-}" && ( ! -f "$IMDS_AGENT_FILE" || -L "$IMDS_AGENT_FILE" ) ]]; then
  die "missing regular IMDS input file: $IMDS_AGENT_FILE"
fi
version=${VERSION:-$(git -C "$repo" describe --tags --always --dirty --match 'v*')}
id=$(date +%s)-$$
disk=$state/root.qcow2
runtime=$state/runtime
xchg=$runtime/xchg
console=$state/console.log
build_log=$state/build.log
unset QEMU_NET_OPTS  # the VM must not listen on the host at all
vm_pid=
tail_pid=
logged_in=0

vm_alive() { [[ -n "$vm_pid" ]] && kill -0 "$vm_pid" 2>/dev/null; }
vm_exited() { ! vm_alive; }

# wait_for SECONDS CMD... polls until CMD succeeds. It fails once the VM has
# exited or SECONDS have passed; 0 waits for as long as the VM runs.
wait_for() {
  local limit=$1 deadline=$((SECONDS + $1))
  shift
  until "$@"; do
    if vm_exited || ((limit > 0 && SECONDS >= deadline)); then return 1; fi
    sleep 1
  done
}

stop_log_stream() {
  [[ -n "$tail_pid" ]] || return 0
  kill "$tail_pid" 2>/dev/null || true
  wait "$tail_pid" 2>/dev/null || true
  tail_pid=
}

# stop_vm powers the guest off from its console, once it has logged in, and
# then stops QEMU if it is still running.
stop_vm() {
  # A signal can arrive after launch but before vm_pid=$! records the only job.
  vm_pid=${vm_pid:-$(jobs -pr)}
  [[ -n "$vm_pid" ]] || return 0
  if ((logged_in)) && vm_alive; then
    printf 'systemctl poweroff\n' >&"$console_fd" || true
    wait_for 60 vm_exited || true
  fi
  kill -TERM -- "-$vm_pid" 2>/dev/null || true
  wait_for 10 vm_exited || true
  kill -KILL -- "-$vm_pid" 2>/dev/null || true
  wait "$vm_pid" 2>/dev/null || true
  vm_pid=
  logged_in=0
}

cleanup() {
  local status=$?
  trap - EXIT
  trap '' INT TERM  # a second signal must not orphan the VM mid-cleanup
  stop_log_stream
  stop_vm
  # A signal can also arrive after the log's tail starts but before tail_pid=$!
  # records it. With the VM stopped, the tail is the only job left.
  tail_pid=$(jobs -pr)
  stop_log_stream
  rm -rf -- "$runtime"  # the share holds the env file, credentials included
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# stage writes this run's inputs to a fresh share.
stage() {
  rm -rf -- "$runtime"
  mkdir -p "$xchg"
  # The guest's user is not this one; the 0700 state directory keeps other host users out.
  chmod 0777 "$xchg"
  # Tracked and untracked files, not ignored or deleted ones. The list is
  # written first, so a git failure stops the run.
  git -C "$repo" ls-files -z --cached --others --exclude-standard >"$runtime/files"
  while IFS= read -r -d '' file; do
    case "$repo/$file" in "$state/"* | "$artifacts/"*) continue ;; esac
    if [[ -e "$repo/$file" || -L "$repo/$file" ]]; then printf '%s\0' "$file"; fi
  done <"$runtime/files" |
    # Git lists a nested repository, such as a worktree, as one directory: keep its files out.
    # COPYFILE_DISABLE keeps macOS's own tar, if it is the one on PATH, from adding ._ files.
    COPYFILE_DISABLE=1 tar -C "$repo" --null --no-recursion -T - -cf "$xchg/src-$id.tar"
  # Credentials such as NGC_API_KEY go only in this file, never on the logged console.
  {
    printf 'export ARCH=%q VERSION=%q\n' "$arch" "$version"
    for name in K8S_VERSIONS CALICO_VERSIONS OVN_STREAMS NGC_API_KEY SPIRE_VERSION TPM_PLUGIN_VERSION \
      NKE_TARGET_UBUNTU_SERIES DOCA_VERSION IMDS_AGENT_SHA256 IMDS_AGENT_ARCH; do
      if [[ -n "${!name+x}" ]]; then printf 'export %s=%q\n' "$name" "${!name}"; fi
    done
  } >"$xchg/env-$id.sh"
  cp "$guest_script" "$xchg/run-$id.sh"
  if [[ -n "${IMDS_AGENT_FILE:-}" ]]; then cp -- "$IMDS_AGENT_FILE" "$xchg/imds-agent-$id"; fi
  # The guest reads them as another user, whatever this script's umask.
  chmod 0644 "$xchg"/*
}

# boot starts the VM with a FIFO as its console and waits for the guest to log in.
boot() {
  rm -f -- "$state/console.in"
  mkfifo -m 0600 "$state/console.in"
  : >"$console"  # so the wait below never reads the previous run's login
  exec {console_fd}<>"$state/console.in"  # held open, so QEMU never reads end-of-file
  # QEMU gets its own process group, so a Ctrl-C typed on the terminal reaches
  # only this script, which powers the guest off cleanly. Job control is on only
  # for this launch: with it on, a Ctrl-C would stop only the command running.
  set -m
  (
    umask 022  # the launcher copies the host's CA bundle into the share for the guest
    KEYS="$state/keys" NIX_DISK_IMAGE="$disk" TMPDIR="$runtime" USE_TMPDIR=1 exec "$vm/bin/$vm_program"
  ) <"$state/console.in" >"$console" 2>&1 &
  vm_pid=$!
  set +m
  wait_for "$boot_timeout" grep -q "automatic login" "$console" ||
    die "The builder VM did not reach its console login; see $console"
  logged_in=1
}

start_build() {
  printf 'bash /tmp/xchg/run-%s.sh %s &\n' "$id" "$id" >&"$console_fd"
  wait_for "$start_timeout" test -e "$xchg/started-$id" ||
    die "The guest did not start the build; see $console"
}

# follow_build streams the guest's log until the guest writes its status or the
# VM exits, then stops the VM. A build has no deadline: emulated, one is slow.
follow_build() {
  tail -n +1 -F "$xchg/log-$id" 2>/dev/null {lock_fd}>&- {console_fd}>&- &
  tail_pid=$!
  wait_for 0 test -e "$xchg/status-$id" || true
  # The guest powers off after writing its status; this stops it if that fails.
  stop_vm
  sleep 1  # let tail print the last lines
  stop_log_stream
  if [[ -e "$xchg/log-$id" ]]; then cp "$xchg/log-$id" "$build_log"; fi
}

see_logs() {
  if [[ -e "$build_log" ]]; then echo "see $build_log and $console"; else echo "see $console"; fi
}

collect_artifacts() {
  [[ -e "$xchg/status-$id" ]] || die "The guest powered off with no status; $(see_logs)"
  local status out=$runtime/out expected=debs/nvke-archive-keyring.gpg
  status=$(<"$xchg/status-$id")
  [[ "$status" == 0 ]] || die "The package build failed in the guest (status $status); $(see_logs)"
  [[ -s "$xchg/out-$id.tar" ]] || die "The guest returned no artifacts; $(see_logs)"
  mkdir -p "$out"
  tar -xpf "$xchg/out-$id.tar" -C "$out"
  # Checked before anything is copied, so a failed build leaves --output as it was.
  [[ -e "$out/$expected" ]] || die "The guest returned no $expected; $(see_logs)"
  # debs/ is the signed suite the guest published, the builder's own tree, so files
  # an earlier build left there go; the rest of --output is the caller's, an older
  # build's nvke-agent.deb included.
  rsync -a --exclude=/debs "$out/" "$artifacts/"
  rsync -a --delete "$out/debs/" "$artifacts/debs/"
}

rm -f -- "$build_log"  # so an error never names the previous run's log
stage
boot
echo "Builder console: $console"
start_build
follow_build
collect_artifacts
echo "Packages returned to $artifacts"
