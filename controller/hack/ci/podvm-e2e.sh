#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# PodVM E2E lane: a kind host cluster with Kata, Multus, MetalLB and block
# volumes (hack/podvm-kind), the NVKE controller from the podvm-e2e deploy path,
# CAPNICo from source and the NICo simulator on the host. The tenant cluster has
# three control plane nodes as Kata pods and workers as containers of the
# simulator.
#
# The script runs the pages of the kind host cluster with no person:
# hack/podvm-kind/README.md, sections 1 to 7, and scenarios 1, 2, 3, 8 and 10 of
# hack/podvm-kind/SCENARIOS.md. A command here is the command of the page. Where
# it is not, a comment says why.
#
# Runs on the host, not in ci/backend-e2e.sh's container: up.sh needs modprobe,
# losetup and docker exec into the kind nodes, and the simulator is a process of
# the host that makes the workers through the Docker daemon.
#
# Usage:
#   podvm-e2e.sh            the whole run, then the tear down of what the run made
#   podvm-e2e.sh teardown   only the tear down, for a run that was killed. It ends what
#                           is left of that run, removes the kind cluster of that name,
#                           whoever made it, as down.sh does, and redacts and marks the
#                           diagnostics again
#   podvm-e2e.sh guest-key  print one word that names the two guest files that this tree
#                           builds, and do nothing else. A caller that keeps the files of a
#                           run for PODVM_E2E_KATA_GUEST_DIR of a later run keeps them by it
#
# Environment:
#   NKE_E2E_STATE_DIR         diagnostics directory, the one that a workflow uploads
#                             (default: controller/.local/podvm-e2e/<run>)
#   NKE_E2E_RUN_ID            names the two directories (default: GITHUB_RUN_ID or local-<pid>)
#   NKE_E2E_KEEP              non-empty keeps the host cluster, the simulator and the port forward on exit
#   NKE_E2E_DOCKERHUB_MIRROR  registry host that the pulls from Docker Hub go through
#   PODVM_E2E_WORK_DIR        builds, guest files, volumes and kubeconfigs, never uploaded
#                             (default: controller/.local/podvm-e2e-work/<run>)
#   PODVM_E2E_KATA_GUEST_DIR  a directory with vmlinux and kata-containers.img. When it is set,
#                             the two guest builds do not run
#   PODVM_E2E_LEG             the part of the lane that this run is: scenarios, pools, upgrade,
#                             controller or encryption (default: scenarios). A leg sets the
#                             five settings below that name "the leg" as their default. The
#                             list of the legs, with what each one runs, is below the settings
#   PODVM_E2E_SCENARIOS       the scenarios to run, out of "1 2 3 8 10", or "none" for a run
#                             of the specs alone (default: those of the leg)
#   PODVM_E2E_RUN_LIMIT       minutes after which the run stops itself (default: 75)
#   PODVM_E2E_SUITE           "false" leaves out the specs of controller/test/e2e (default: true)
#   NKE_E2E_LABEL_FILTER      the Ginkgo label filter of those specs (default: that of the leg)
#   NKE_E2E_GINKGO_TIMEOUT    their -ginkgo.timeout, whole minutes with the letter m
#                             (default: that of the leg)
#   NKE_E2E_FAIL_FAST         "true" ends the specs at the first one that fails. For a filter
#                             that selects more than one cluster (default: that of the leg)
#   NKE_E2E_REQUIRE_AUTHN     "false" lets an authentication spec skip where it finds no
#                             authentication on the NVKE controller (default: true, it fails)
#   PODVM_E2E_UPGRADE_VERSION a Kubernetes version, as 1.37.0. The run then also builds the node
#                             image of that version and loads it into the kind nodes, for a
#                             spec that upgrades a cluster to it (default: that of the leg)
#   CAPNICO_SOURCE_DIR        a writable copy of the CAPNICo module (default: a copy of the Go module)
#   GITHUB_TOKEN              for clusterctl, which reads provider manifests through the GitHub API.
#                             No other program of the run gets it
#
# Exit codes: 0 passed, 1 a fault outside a step, and one code for each step. The
# last line of the output names the step too.
#   11 machine-check       16 images             21 capnico-sim         26 scenario-3
#   12 guest-kernel        17 host-cluster       22 management-plane    27 scenario-8-add
#   13 guest-image         18 kata-check         23 api-access          28 scenario-8-delete
#   14 kata-deploy-image   19 image-load         24 scenario-1          29 scenario-8-reboot
#   15 base-image          20 cluster-api        25 scenario-2          30 scenario-10
#   32 suite-build         33 suite              34 upgrade-image       31 teardown
#
# No shell trace anywhere: a trace writes the token of the API into the log.

set -Eeuo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CONTROLLER_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"
WORKSPACE_ROOT="$(cd "${CONTROLLER_ROOT}/.." && pwd)"
PODVM_KIND_DIR="${CONTROLLER_ROOT}/hack/podvm-kind"
# shellcheck source=controller/hack/backend-e2e-lib.sh
source "${CONTROLLER_ROOT}/hack/backend-e2e-lib.sh"
# The Kata trees of the guest kernel and of the guest image.
# shellcheck source=controller/hack/podvm-kind/kata-guest-source.sh
source "${PODVM_KIND_DIR}/kata-guest-source.sh"
# The pages run their commands from the repository root.
cd "${WORKSPACE_ROOT}"

MODE="${1:-run}"
RUN_ID="${NKE_E2E_RUN_ID:-${GITHUB_RUN_ID:-local-$$}}"
RUN_ID="${RUN_ID//[^a-zA-Z0-9_.-]/-}"
STATE_DIR="${NKE_E2E_STATE_DIR:-${CONTROLLER_ROOT}/.local/podvm-e2e/${RUN_ID}}"
# The mark of a state directory that the workflow may upload. finish and the
# tear down alone set it last, for a tree that nothing changes any more.
DIAGNOSTICS_MARKER="${STATE_DIR}/SAFE_TO_UPLOAD"
# The stamp of a run that collected its diagnostics. A tear down alone then
# does not collect a second time, from a cluster that is half gone.
DIAGNOSTICS_COLLECTED="${STATE_DIR}/diagnostics-collected"
# Everything that is not a diagnostic: the Kata trees, the guest files, the
# files of the volumes and the bundles. redact_diagnostics rewrites each file
# of the state directory, so none of these may be there.
WORK_DIR="${PODVM_E2E_WORK_DIR:-${CONTROLLER_ROOT}/.local/podvm-e2e-work/${RUN_ID}}"
# Kubeconfigs and the token cache of nvkectl. The tear down removes it.
PRIVATE_DIR="${WORK_DIR}/private"
KEEP="${NKE_E2E_KEEP:-}"

# The legs of the lane. A leg is one run of this script, with a host cluster
# of its own: the workflow of the lane gives each leg a runner, so that no
# run takes much more than an hour. A leg names five things: the scenarios,
# the label filter of the specs, whether the specs end at the first failure,
# their Ginkgo timeout, and the Kubernetes version of a second node image. A
# setting of the caller comes before the setting of the leg. Each leg runs the
# three health specs, which look at the management plane of its own host
# cluster.
LEG="${PODVM_E2E_LEG:-scenarios}"
LEG_SCENARIOS=none
LEG_LABEL_FILTER=""
LEG_FAIL_FAST=false
LEG_GINKGO_TIMEOUT=30m
LEG_UPGRADE_VERSION=""
case "${LEG}" in
  # The five scenarios of controller/hack/podvm-kind, and then the "podvm"
  # entry of controller/test/e2e: one cluster with the checks of the
  # "nico-vms" happy path.
  scenarios)
    LEG_SCENARIOS="1 2 3 8 10"
    LEG_LABEL_FILTER="podvm-happy-path || health"
    ;;
  # Specs that need no scenario. The "podvm node pools" entry is one cluster
  # with the node pool operations of the "nico-containers" happy path. The
  # "podvm multi pod CIDRs" entry is one cluster with two pod ranges, whose
  # control plane grows to four nodes and sheds one. The authentication specs
  # make no cluster: they call the NVKE controller of the host cluster. No
  # authn-spire, as in NICo E2E: the deploy path of this lane leaves out the
  # client of that spec, see controller/deploy/podvm-e2e/nvke-deploy.yaml.
  #
  # The specs end at the first failure, for the two clusters. They run one
  # after the other with the same address of the control plane Service, and
  # the specs keep a cluster after a failure, so the second would only wait
  # for the address until its limit.
  pools)
    LEG_LABEL_FILTER="podvm-nodepool || podvm-multi-pod-cidrs || (authn && !authn-spire) || authn-permissive || health"
    LEG_FAIL_FAST=true
    LEG_GINKGO_TIMEOUT=45m
    ;;
  # The "podvm k8s upgrade" entry: one cluster that gets etcd encryption
  # after its create and then a new Kubernetes version. A node of this
  # backend runs the version of its node image, so the run builds the node
  # image of that version too and loads it, which no other leg needs. The
  # version is the one that the entry upgrades to,
  # podvmUpgradeKubernetesVersion in controller/test/e2e/tenant_test.go.
  upgrade)
    LEG_LABEL_FILTER="podvm-upgrade || health"
    LEG_GINKGO_TIMEOUT=45m
    LEG_UPGRADE_VERSION=1.37.0
    ;;
  # Two entries that start with one control plane node. The "podvm via
  # nvkectl" entry makes its cluster and a worker pool through nvkectl. The
  # "podvm control-plane controller" entry grows the control plane from one
  # node to three and then deletes control plane nodes: one delete that the
  # NVKE controller refuses, one with a fourth node, and one of a node whose
  # kubelet is stopped. Its last spec takes the etcd volume claim and the pod
  # of a control plane node away and replaces that node.
  #
  # The specs end at the first failure, for the two clusters, as in the leg
  # pools.
  controller)
    LEG_LABEL_FILTER="podvm-nvkectl || podvm-cp-controller || health"
    LEG_FAIL_FAST=true
    LEG_GINKGO_TIMEOUT=45m
    ;;
  # Two entries that start with three control plane nodes. The "podvm with
  # etcd encryption" entry is one cluster that is born with etcd encryption,
  # with the rotation of its key. The "podvm brownfield OIDC enablement"
  # entry is one cluster that gets OIDC after its create, and then a fourth
  # control plane node.
  #
  # The specs end at the first failure, for the two clusters, as in the leg
  # pools.
  encryption)
    LEG_LABEL_FILTER="podvm-encryption || podvm-oidc-enable || health"
    LEG_FAIL_FAST=true
    LEG_GINKGO_TIMEOUT=45m
    ;;
esac

SCENARIOS="${PODVM_E2E_SCENARIOS:-${LEG_SCENARIOS}}"
RUN_LIMIT_MINUTES="${PODVM_E2E_RUN_LIMIT:-75}"
# The specs of controller/test/e2e, the suite that the other E2E lanes run.
SUITE="${PODVM_E2E_SUITE:-true}"
LABEL_FILTER="${NKE_E2E_LABEL_FILTER:-${LEG_LABEL_FILTER}}"
GINKGO_TIMEOUT="${NKE_E2E_GINKGO_TIMEOUT:-${LEG_GINKGO_TIMEOUT}}"
FAIL_FAST="${NKE_E2E_FAIL_FAST:-${LEG_FAIL_FAST}}"
# The deploy path of this lane turns authentication on. An authentication spec
# that finds none must fail and not skip, as in ci/nico-vms-e2e.sh: a skip
# would hide that the deploy path lost it. The specs read the variable.
export NKE_E2E_REQUIRE_AUTHN="${NKE_E2E_REQUIRE_AUTHN:-true}"
# The Kubernetes version of a second node image, for an upgrade.
UPGRADE_VERSION="${PODVM_E2E_UPGRADE_VERSION:-${LEG_UPGRADE_VERSION}}"
export KIND_CLUSTER_NAME="${KIND_CLUSTER_NAME:-podvm}"
# up.sh and down.sh read these three.
export PODVM_KIND_STATE_DIR="${WORK_DIR}/podvm-kind"
export KATA_GUEST_DIR="${PODVM_E2E_KATA_GUEST_DIR:-${WORK_DIR}/kata-guest}"
export NKE_E2E_DOCKERHUB_MIRROR="${NKE_E2E_DOCKERHUB_MIRROR:-}"
# kind writes the context of the host cluster here and not into ~/.kube/config,
# so a runner or a machine of a person keeps its own file.
export KUBECONFIG="${PRIVATE_DIR}/kubeconfig"
# The simulator needs cgo for sqlite; without it the binary fails at the first query.
export CGO_ENABLED="${CGO_ENABLED:-1}"
UP="${PODVM_KIND_DIR}/up.sh"
DOWN="${PODVM_KIND_DIR}/down.sh"
KATA_SRC="${WORK_DIR}/kata-containers"
NVKECTL_BIN="${WORKSPACE_ROOT}/cli/bin/nvkectl"
# The test binary of the suite. In the work directory: it is no diagnostic.
E2E_BIN="${WORK_DIR}/nvke-e2e.test"
E2E_CONFIG="${WORK_DIR}/e2e-config.json"
# The log, the reports and the artifacts of the specs, in the diagnostics.
SUITE_DIR="${STATE_DIR}/suite"
# The name of this file, by which stop_run_processes knows another shell of
# this script. Not $0: a test reads this file into its own shell.
SCRIPT_NAME="${BASH_SOURCE[0]##*/}"
# The logs of the commands that pull an image or download what a build or an
# install needs. run_logged runs such a command again after a fetch fault. The
# image builds of the lane and what feeds them make an image or a file from
# nothing, so a second run does no harm. The three installs at the end of the
# list are safe to run again too: install-capnico.sh and deploy-stack.sh apply
# each object and call helm upgrade --install for each release, and up.sh sim
# starts the simulator only where none answers. clusterctl init is not in the
# list: a second call stops at a provider that the first one installed.
FETCHING_LOGS=" guest-kernel-build.log guest-image-build.log kata-deploy-image.log base-image-build.log node-image-build.log controller-image-build.log provider-image-build.log profiles-image-build.log nvkectl-build.log upgrade-image-build.log capnico-install.log nico-sim-start.log deploy-stack.log "
# What a fetch fault looks like in such a log: a registry, a mirror or the
# network failed, and not the build. The first three are the rate limit and
# the missing layer of the Docker Hub mirror, as Docker and BuildKit print
# them. Then comes the Go proxy, as in build_with_retry of ci/backend-e2e.sh.
# The next two are a status that says nothing about the file: 429, a 5xx, or
# a 6xx such as the 618 that the release downloads of GitHub gave, as curl
# prints it for the build of the guest image and as helm prints it for a
# chart. A 404 is an answer and is not in it.
#
# The last one is the builder image of Kata, which the build of the guest
# image starts with. Kata builds it with "docker build -q", which prints of a
# RUN line that failed only its exit code. Two RUN lines of that image fetch,
# and they compile nothing: the first installs packages and downloads three
# release files, with the script install_gh.sh at its end, and the second
# installs packages and ends with the removal of the package lists. So each
# failure of one of them counts as a fetch fault, with each exit code: curl
# gave 22 for a status of 400 or more, and a script that reports its failed
# download itself gave 1. A fault that stays, such as a file that is gone,
# gets the tries too.
FETCH_FAULT='429 Too Many Requests|toomanyrequests|httpReadSeeker: failed open|could not fetch content descriptor|TLS handshake timeout|i/o timeout|connection reset by peer|Temporary failure in name resolution|Could not resolve host|50[234] (Bad Gateway|Service Unavailable|Gateway Time-?out)|proxy\.golang\.org.*(stream error|unexpected EOF|connection reset)|The requested URL returned error: (429|5[0-9][0-9]|6[0-9][0-9])|failed to fetch [^ ]+ : (429|5[0-9][0-9]|6[0-9][0-9])|(install_gh\.sh|rm -rf /var/lib/apt/lists)" did not complete successfully: exit code: [0-9]+'
# The seconds before the second, the third and the fourth try. They grow: the
# place that serves a file can fail for some minutes, and a try right after
# the failure can meet the same fault.
FETCH_RETRY_WAITS=(20 60 120)
# helm names the address that it could not fetch. A wait of the list above is
# blind for such a fault: the release downloads of GitHub answered "618
# jwt:expired" for one chart on one runner in four tries over three minutes,
# while another runner got that chart in the same minutes and lost another
# one. The cause is not known. A redirect that a store on the way keeps for
# longer than its signed target lives would give that fault. So before the
# next try the script asks each address that failed itself, each
# FETCH_ADDRESS_INTERVAL seconds, until it answers again, and for
# FETCH_ADDRESS_LIMIT seconds at most.
FETCH_ADDRESS_INTERVAL=20
FETCH_ADDRESS_LIMIT=300
SUITE_PID_FILE="${PRIVATE_DIR}/suite.pid"
# The token cache of the nvkectl that the specs start. Each program that the
# test binary starts has this directory in its environment.
SUITE_CACHE_DIR="${PRIVATE_DIR}/nvkectl-suite"
SIM_PID_FILE="${PODVM_KIND_STATE_DIR}/nico-sim/nico-sim.pid"
PORT_FORWARD_PID_FILE="${PRIVATE_DIR}/port-forward.pid"
# The log of the port forward to the API. It is in the work directory: a run
# that keeps its host cluster keeps the port forward, and no process may
# write into a state directory that has the mark. The diagnostics take a copy.
PORT_FORWARD_LOG="${WORK_DIR}/port-forward.log"
STATE_MONITOR_PID_FILE="${PRIVATE_DIR}/state-monitor.pid"
# The script of a run, for a tear down alone that finds it still there.
RUN_PID_FILE="${PRIVATE_DIR}/run.pid"
# The names of the pages: the example cluster, its address, the node network
# and the label that the simulator gives each worker container.
CLUSTER=podvm-example
CLUSTER_ENDPOINT=172.28.255.220
CLUSTER_KUBECONFIG="${PRIVATE_DIR}/${CLUSTER}.kubeconfig"
POD_NAMESPACE=podvm-clusters
NODE_NETWORK=podvm-nodenet
WORKER_LABEL=nvidia.com/nico-containers.managed=true
WORKER_NAME_LABEL=nvidia.com/nico-containers.instance-name
BASE_NODE_IMAGE="cwe-capd-kindest-node:local"
NODE_IMAGE="podvm-node:local"
CONTROLLER_IMAGE="nvke-controller:local"
PROVIDER_IMAGE="cluster-api-provider-podvm:latest"
PROFILES_IMAGE="docker.local/cwe-profiles:tilt"

# clusterctl alone gets the token. The guest image build runs the code of a
# Kata tree in containers and hands GITHUB_TOKEN and GH_TOKEN to them.
CLUSTERCTL_GITHUB_TOKEN="${GITHUB_TOKEN:-}"
unset GITHUB_TOKEN GH_TOKEN

# A CI runner can be a pod of a cluster of its own. kubectl, helm, clusterctl
# and nvkectl then find the service account of that pod: with a kubeconfig
# whose context names no namespace they take the namespace of the pod, and
# with no kubeconfig they talk to the cluster of the runner. Both come from
# these two variables. Without them no program of this run sees that cluster.
# up.sh also names the namespace default in the context of the kind cluster.
# The machine facts keep that the variable was there, and not its value.
IN_KUBERNETES_POD=no
[[ -z "${KUBERNETES_SERVICE_HOST:-}" ]] || IN_KUBERNETES_POD=yes
unset KUBERNETES_SERVICE_HOST KUBERNETES_SERVICE_PORT

# A CI runner is no login session: an ARC runner has no USER. The guest image
# build of Kata reads USER and HOME with nounset, so both get the values of
# the user database when the environment has none. The machine check looks at
# what came out.
if [[ -z "${USER:-}" ]]; then
  USER="$(id -un 2>/dev/null || true)"
  export USER
fi
if [[ -z "${HOME:-}" ]]; then
  HOME="$(getent passwd "$(id -u)" 2>/dev/null | cut -d: -f6 || true)"
  export HOME
fi

declare -A STEP_CODES=(
  [machine-check]=11 [guest-kernel]=12 [guest-image]=13 [kata-deploy-image]=14 [base-image]=15
  [images]=16 [host-cluster]=17 [kata-check]=18 [image-load]=19 [cluster-api]=20
  [capnico-sim]=21 [management-plane]=22 [api-access]=23 [scenario-1]=24 [scenario-2]=25
  [scenario-3]=26 [scenario-8-add]=27 [scenario-8-delete]=28 [scenario-8-reboot]=29
  [scenario-10]=30 [teardown]=31 [suite-build]=32 [suite]=33 [upgrade-image]=34
)
CURRENT_STEP=""
STEP_DEADLINE=0
STEP_LIMIT=""
RUN_DEADLINE=0
WAIT_STATE=""
HOST_ARCH=""
# What the Docker daemon has in its own file system, from probe containers of
# the machine check. On a machine of a person it is this host. On a CI runner
# the daemon can be another container, which shares the work directory with
# the job and nothing else.
BUSYBOX_IMAGE=""
DAEMON_MKE2FS_CONF=""
DAEMON_DEV=""
# A run removes only what it made: a kind cluster of the same name that was
# there before the run stays.
HOST_CLUSTER_OWNED=false
SIM_OWNED=false
STATE_MONITOR_PID=""
# What a tear down left, for the last line of the output. failure.txt can
# have the cause of a step that failed before the tear down.
TEARDOWN_FAILURE=""
PORT_FORWARD_PID=""
PORT_FORWARD_RESTARTS=0
API_PORT=""
API=""
TOKEN=""
# The version that the image build gave the NVKE controller, which a health
# spec compares with the version that the controller reports.
CONTROLLER_BUILD_VERSION=""

# The output of the script as it was at its start. A step can fail while the
# output of a command goes to a file, as in run_logged, and the shell then
# ends with that file as its output. fail and finish write here, so that the
# cause, the digest, the tear down and the last line reach the job log.
exec 3>&1 4>&2

log() { printf '[podvm-e2e] %s %s\n' "$(date -u +%H:%M:%S)" "$*"; }
# The first message goes to a file too: a step can fail in a subshell, which
# takes its variables with it.
fail() {
  log "ERROR: ${CURRENT_STEP:+${CURRENT_STEP}: }$*" >&4
  [[ -e "${STATE_DIR}/failure.txt" ]] || printf '%s\n' "$*" >"${STATE_DIR}/failure.txt" 2>/dev/null
  exit "${STEP_CODES[${CURRENT_STEP:-none}]:-1}"
}
# A command that ends a step with no message of this script.
on_error() {
  [[ -e "${STATE_DIR}/failure.txt" ]] ||
    printf 'line %s: %s ended with an error\n' "$1" "${2%%$'\n'*}" >"${STATE_DIR}/failure.txt" 2>/dev/null
}
require_command() {
  command -v "$1" >/dev/null 2>&1 || fail "$1 is required"
}
as_root() { if [[ "$(id -u)" -eq 0 ]]; then "$@"; else sudo "$@"; fi; }
wants() { [[ " ${SCENARIOS} " == *" $1 "* ]]; }

# ── Time limits ─────────────────────────────────────────────────────────────

# run_step NAME MINUTES FUNCTION: one step with its limit. The limit of the
# whole run cuts the limit of a late step.
run_step() {
  local name="$1" minutes="$2" fn="$3" started=${SECONDS} elapsed
  CURRENT_STEP="${name}"
  STEP_DEADLINE=$((SECONDS + minutes * 60))
  STEP_LIMIT="the limit of the step, ${minutes} min"
  if ((STEP_DEADLINE > RUN_DEADLINE)); then
    STEP_DEADLINE=${RUN_DEADLINE}
    STEP_LIMIT="the limit of the whole run, ${RUN_LIMIT_MINUTES} min"
  fi
  ((SECONDS < RUN_DEADLINE)) || fail "the run reached ${STEP_LIMIT} before this step"
  rm -f "${STATE_DIR}/step-log.txt"
  log "step ${name}: start, limit ${minutes} min"
  "${fn}"
  # The step passed, so a message that a command of it left is no cause of
  # a failure. A pipeline in a process substitution leaves one through the
  # ERR trap when it ends with an error that nothing reads, as the search
  # for skipped specs does when no spec skipped. A later failure with no
  # message of its own would show that text as its cause.
  rm -f "${STATE_DIR}/failure.txt"
  elapsed=$((SECONDS - started))
  printf '%s\t%s\t%s\n' "${name}" "${elapsed}" "$((minutes * 60))" >>"${STATE_DIR}/step-times.tsv"
  log "step ${name}: passed in ${elapsed} s, limit ${minutes} min"
  CURRENT_STEP=""
}

# limited COMMAND...: a program of the step, under what is left of the limit of
# the step. Not for a shell function: timeout runs a program.
#
# timeout ends with 124 when it ended the program at the limit, and with 137
# when the program did not end on SIGTERM and got SIGKILL 30 s later. Both
# codes also come before the limit. 137 is the exit code of a program that
# another process ended with SIGKILL, as the kernel does when the memory
# runs out: the caller gets it and names the signal. 124 then means that
# timeout itself got a signal, which it passes on to the program. So the
# limit is named only when it has passed.
limited() {
  local left=$((STEP_DEADLINE - SECONDS)) rc=0 started="${SECONDS}"
  ((left > 0)) || fail "${STEP_LIMIT} passed before $1 started"
  timeout --kill-after=30 "${left}" "$@" || rc=$?
  if ((rc == 124 || rc == 137)); then
    ((SECONDS - started < left)) || fail "$1 did not end within ${STEP_LIMIT}"
    ((rc != 124)) || fail "$1 was ended by a signal $((SECONDS - started)) s after its start, and not by ${STEP_LIMIT}"
  fi
  return "${rc}"
}

# ended_by CODE: for a message with the exit code of a command, the signal
# that ended the command. An exit code above 128 is 128 plus the number of
# that signal. It prints nothing for another exit code.
ended_by() {
  local signal=""
  (($1 <= 128)) || signal="$(kill -l "$1" 2>/dev/null || true)"
  [[ -z "${signal}" ]] || printf ', which is the signal %s' "${signal}"
}

# run_logged FILE COMMAND...: the same, with the output in a file of the
# diagnostics. When the step fails, the end of that file goes to the job log,
# after the redaction: print_failure_digest reads the name that this leaves.
#
# address_status URL [CURL OPTION...]: the status of the last answer to a GET
# of the address, through its redirects, and 000 when no answer came.
address_status() {
  local url="$1" status
  shift
  status="$(curl --silent --location --max-time 60 --output /dev/null --write-out '%{http_code}' "$@" "${url}" 2>/dev/null || true)"
  printf '%s\n' "${status:-000}"
}

# wait_for_addresses FILE: the wait before the next try of a command whose
# log FILE has fetch faults of helm. It asks each address that failed, in
# this try and in each one before it, until all of them answer in one round.
# One chart can fail in one try and another one in the next, and each try
# fetches each chart again, so a try is only worth it when all of them answer.
#
# An address has to answer three times in a row: a look at such an address
# showed two stored answers that took turns. Before that the script sends one
# request that asks each store on the way to get the answer again. The answer
# to that request does not count, because helm asks without it.
#
# The wait ends after FETCH_ADDRESS_LIMIT seconds, and after half of what is
# left of the step, so that the try after it has as much time as the wait.
# The try then starts all the same.
#
# An address comes from a line of a log and goes to curl. So only what starts
# with https:// counts as one: no line can give curl an option or another
# scheme.
wait_for_addresses() {
  local file="$1" started="${SECONDS}" limit url status="" bad first=true
  local -a urls
  mapfile -t urls < <(grep -E -o 'failed to fetch https://[^ ]+ : ' "${file}" | cut -d' ' -f4 | sort -u)
  limit=$(((STEP_DEADLINE - SECONDS) / 2))
  ((limit <= FETCH_ADDRESS_LIMIT)) || limit="${FETCH_ADDRESS_LIMIT}"
  while :; do
    bad=""
    for url in "${urls[@]}"; do
      address_status "${url}" --header 'Cache-Control: no-cache' --header 'Pragma: no-cache' >/dev/null
      for _ in 1 2 3; do
        status="$(address_status "${url}")"
        if [[ "${status}" != [23]?? ]]; then
          bad="${url}"
          break 2
        fi
      done
    done
    if [[ -z "${bad}" ]]; then
      log "each of the ${#urls[@]} address(es) that failed answers again, $((SECONDS - started)) s after the fault"
      return 0
    fi
    if [[ "${first}" == true ]]; then
      first=false
      # What tells a stored answer from a fault of the place that serves the
      # file: a query string makes an address that no store has an answer for.
      log "WARNING: ${bad} answers ${status}, and $(address_status "${bad}?fresh=$(date +%s)") with a query string that no store on the way has seen"
    fi
    if ((SECONDS - started + FETCH_ADDRESS_INTERVAL > limit)); then
      log "WARNING: ${bad} still answers ${status} after $((SECONDS - started)) s; the next try starts all the same"
      return 0
    fi
    sleep "${FETCH_ADDRESS_INTERVAL}"
  done
}

# A command that pulls an image or downloads what a build needs runs again
# after a fetch fault, up to three times: FETCHING_LOGS has the logs of those
# commands. The fault must be in the lines that this try wrote. Between two
# tries it waits for the addresses that failed when the fault names an https
# address, as helm does, see wait_for_addresses, and else the seconds of
# FETCH_RETRY_WAITS. A command that fails for another reason ends the step at
# its first try, and a command that fails four times ends it with the output
# of the last try.
run_logged() {
  local name="$1" file="${STATE_DIR}/$1" rc try tries=1 from fault pause
  shift
  [[ "${FETCHING_LOGS}" != *" ${name} "* ]] || tries=$((${#FETCH_RETRY_WAITS[@]} + 1))
  printf '%s\n' "${file}" >"${STATE_DIR}/step-log.txt"
  for ((try = 1; ; try++)); do
    from=0
    [[ ! -f "${file}" ]] || from="$(wc -l <"${file}")"
    printf '=== %s %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$*" >>"${file}"
    rc=0
    limited "$@" >>"${file}" 2>&1 || rc=$?
    ((rc != 0)) || return 0
    fault=""
    # The first fault of this try. One line can have two, and the log line
    # below names one. For a chart it has the URL of the chart.
    ((try >= tries)) || fault="$(tail -n "+$((from + 1))" "${file}" | grep -E -o "${FETCH_FAULT}" | head -n 1 || true)"
    [[ -n "${fault}" ]] || break
    if tail -n "+$((from + 1))" "${file}" | grep -q -E 'failed to fetch https://[^ ]+ : '; then
      if ((SECONDS + FETCH_ADDRESS_INTERVAL >= STEP_DEADLINE)); then
        log "WARNING: $1 ended with exit code ${rc} after a fetch fault (${fault}), try ${try} of ${tries} for ${name}; ${STEP_LIMIT} leaves no time for one more try"
        break
      fi
      log "WARNING: $1 ended with exit code ${rc} after a fetch fault (${fault}), try ${try} of ${tries} for ${name}; the next try starts when each address that failed answers again"
      wait_for_addresses "${file}"
      continue
    fi
    pause="${FETCH_RETRY_WAITS[try - 1]}"
    # A try that cannot start inside the limit of the step is no try.
    if ((SECONDS + pause >= STEP_DEADLINE)); then
      log "WARNING: $1 ended with exit code ${rc} after a fetch fault (${fault}), try ${try} of ${tries} for ${name}; ${STEP_LIMIT} leaves no time for one more try"
      break
    fi
    log "WARNING: $1 ended with exit code ${rc} after a fetch fault (${fault}), try ${try} of ${tries} for ${name}; the next try starts in ${pause} s"
    sleep "${pause}"
  done
  fail "$1 ended with exit code ${rc}$(ended_by "${rc}")$( ((try == 1)) || echo " in try ${try} of ${tries}"); the end of its output is below, and all of it is in ${file}"
}

# Each call of kubectl, nvkectl and the API has a limit of its own, so that a
# call with no answer cannot hold a wait past the limit of the step.
#
# call COMMAND...: a call of kubectl whose error output is kept when it
# fails, with the call itself, so that print_failure_digest can show the last
# one. The output still goes where the caller sends it.
call() {
  local rc=0 errors="${STATE_DIR}/call-error.txt"
  "$@" 2>"${errors}.new" || rc=$?
  cat "${errors}.new" >&2
  if ((rc != 0)); then
    {
      printf 'exit code %s: %s\n' "${rc}" "$*" | cut -c1-400
      cat "${errors}.new"
    } >"${errors}"
  fi
  rm -f "${errors}.new"
  return "${rc}"
}
kh() { call timeout "${CALL_LIMIT:-60}" kubectl --context "kind-${KIND_CLUSTER_NAME}" "$@"; }
kc() { call timeout "${CALL_LIMIT:-60}" kubectl --kubeconfig "${CLUSTER_KUBECONFIG}" "$@"; }
# nvkectl keeps its sites and its token cache in the private directory and not
# in the home directory.
nv() {
  XDG_CONFIG_HOME="${PRIVATE_DIR}/nvkectl" XDG_CACHE_HOME="${PRIVATE_DIR}/nvkectl" \
    timeout "${CALL_LIMIT:-120}" "${NVKECTL_BIN}" "$@"
}
api() { curl -sS --max-time 30 -H "Authorization: Bearer ${TOKEN}" "$@"; }
# The helper nodes of SCENARIOS.md: one line for each node, with its ID, name,
# address, true for a control plane node, and the status of kubernetesReady.
nodes() {
  api "${API}/api/nodes?clusterName=${CLUSTER}" |
    jq -r '.nodes[] | [.id, .name, .ip, .controlPlane, .conditions.kubernetesReady.status] | @tsv'
}
# A token lasts one hour, so each scenario takes a new one.
new_token() { TOKEN="$(kh -n nke-clients create token nke-client --audience https://nke.tilt.local 2>/dev/null)"; }
fresh_token() {
  local attempt
  for attempt in 1 2 3; do
    new_token && return 0
    sleep $((attempt * 5))
  done
  fail "the host cluster gave no token for the API"
}

# wait_guard: what must hold in each look of a wait. The simulator has no
# supervisor: when it is gone, a wait for a worker would run to its limit.
wait_guard() {
  local out
  if [[ "${SIM_OWNED}" == true ]] && ! out="$("${UP}" sim-check 2>&1)"; then
    fail "the NICo simulator ended during the step: ${out}"
  fi
  if [[ -n "${PORT_FORWARD_PID}" ]] && ! kill -0 "${PORT_FORWARD_PID}" 2>/dev/null; then
    ((PORT_FORWARD_RESTARTS < 3)) || fail "the port forward to the API ended four times"
    PORT_FORWARD_RESTARTS=$((PORT_FORWARD_RESTARTS + 1))
    log "WARNING: the port forward to the API ended; starting it again (${PORT_FORWARD_RESTARTS} of 3)"
    start_port_forward
  fi
}

# wait_for WHAT SECONDS PREDICATE...: look every SECONDS until the predicate
# holds. The limit is the limit of the step. A predicate says what it saw in
# WAIT_STATE, and the message of a wait that fails has it.
wait_for() {
  local what="$1" interval="$2" started=${SECONDS} told=${SECONDS}
  shift 2
  WAIT_STATE=""
  while true; do
    wait_guard
    if "$@"; then
      log "${what}: after $((SECONDS - started)) s"
      return 0
    fi
    ((SECONDS < STEP_DEADLINE)) ||
      fail "${what}: not so after $((SECONDS - started)) s, at ${STEP_LIMIT}. Last look: ${WAIT_STATE:-nothing}"
    if ((SECONDS - told >= 60)); then
      told=${SECONDS}
      log "waiting, ${what}: $((SECONDS - started)) s. Last look: ${WAIT_STATE:-nothing}"
    fi
    sleep "${interval}"
  done
}

# ── Diagnostics and cleanup ─────────────────────────────────────────────────

# Same redaction as ci/nico-vms-e2e.sh, with one more rule for a service
# account token. The reports of the suite carry the output of the specs once
# more, in JSON and in XML, where a quote is \" or &#34;. So the two rules
# that look for a key and its value take those forms of the quote too, and a
# value ends at a backslash or an ampersand, which keeps both formats valid.
# Fails closed: a leftover match means no SAFE_TO_UPLOAD marker.
redact_diagnostics() {
  local file
  local -a files=()
  while IFS= read -r -d '' file; do
    files+=("${file}")
    sed -E -i.bak \
      -e 's/[a-z0-9]{6}\.[a-z0-9]{16}/REDACTED-KUBEADM-TOKEN/g' \
      -e 's/(--certificate-key[=[:space:]]+)[0-9a-fA-F]{64}/\1REDACTED/g' \
      -e 's/(discovery-token-ca-cert-hash[=[:space:]]+sha256:)[0-9a-fA-F]{64}/\1REDACTED/g' \
      -e 's/((apiEncryptionKey|api_encryption_key|certificateKey|certificate_key|client-key-data)(\\?"|&#34;| )*[:=](\\?"|&#34;| )*)[^"\\&,[:space:]]+/\1REDACTED/g' \
      -e 's/((spireJoinToken|spire_join_token|joinToken|join_token)(\\?"|&#34;| )*[:=](\\?"|&#34;| )*)[^"\\&,[:space:]]+/\1REDACTED/g' \
      -e 's/(-joinToken[=[:space:]]+)[^[:space:]]+/\1REDACTED/g' \
      -e 's/eyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}/REDACTED-JWT/g' \
      "${file}" || return 1
    rm -f "${file}.bak"
  done < <(find "${STATE_DIR}" -type f -print0)
  ((${#files[@]} > 0)) || return 0
  if grep -EIl \
    -e '[a-z0-9]{6}\.[a-z0-9]{16}' \
    -e 'certificate-key[=[:space:]]+[0-9a-fA-F]{64}' \
    -e 'discovery-token-ca-cert-hash[=[:space:]]+sha256:[0-9a-fA-F]{64}' \
    -e '(apiEncryptionKey|api_encryption_key|certificateKey|certificate_key|client-key-data)(\\?"|&#34;| )*[:=](\\?"|&#34;| )*[A-Za-z0-9+/=]{20,}' \
    -e '(spireJoinToken|spire_join_token|joinToken|join_token)(\\?"|&#34;| )*[:=](\\?"|&#34;| )*[^"\\&,[:space:]]{12,}' \
    -e '-joinToken[=[:space:]]+[^[:space:]]{12,}' \
    -e 'eyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}' \
    -- "${files[@]}" >/dev/null; then
    return 1
  fi
  return 0
}

capture() {
  # capture <file> <command...>: best effort, one file per command, two minutes
  # at most. A command that fails, as for a thing that the run had not made
  # yet, leaves its output as <file>.failed, so that the digest of a failure
  # shows only what is there.
  local out="${STATE_DIR}/$1"
  shift
  timeout 120 "$@" >"${out}" 2>&1 || mv -f "${out}" "${out}.failed"
}

# Every 30s: memory and disk of the machine, and the machines of Cluster API
# with the reason of the provider. A snapshot at the end does not show the
# highest use, and it does not show a machine that waited and went on.
start_state_monitor() {
  (
    while true; do
      captured_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
      printf '=== %s memory MB (total used free shared cache available), disk MB of %s (used available), load\n' \
        "${captured_at}" "${WORK_DIR}"
      free -m | awk 'NR == 2 {print $2, $3, $4, $5, $6, $7}'
      df -m --output=used,avail "${WORK_DIR}" 2>/dev/null | tail -n 1
      cut -d' ' -f1-3 /proc/loadavg
      # The kubeconfig of the run is there from the start of the host cluster on.
      if [[ -s "${KUBECONFIG}" ]]; then
        printf '=== %s machines\n' "${captured_at}"
        timeout 20 kubectl --context "kind-${KIND_CLUSTER_NAME}" get machines -A --no-headers 2>/dev/null ||
          printf '(no machine list)\n'
        timeout 20 kubectl --context "kind-${KIND_CLUSTER_NAME}" get podvmmachines -A --no-headers \
          -o custom-columns='NAME:.metadata.name,POD:.status.podName,REASON:.status.conditions[?(@.type=="Ready")].reason' \
          2>/dev/null || printf '(no PodVMMachine list)\n'
        printf '=== %s containers: %s\n' "${captured_at}" "$(docker ps -q 2>/dev/null | wc -l)"
      fi
      sleep 30
    done
  ) >>"${STATE_DIR}/state-timeline.log" 2>&1 &
  STATE_MONITOR_PID=$!
  echo "${STATE_MONITOR_PID}" >"${STATE_MONITOR_PID_FILE}"
}

# The loop is a child of this script. A signal that kills the script does not
# reach it, and it then runs on with no end. So its ID is in a file too, and
# the tear down of a run that was killed ends it from there.
stop_state_monitor() {
  local pid="${STATE_MONITOR_PID}" children
  if [[ -z "${pid}" && -s "${STATE_MONITOR_PID_FILE}" ]]; then
    pid="$(cat "${STATE_MONITOR_PID_FILE}")"
    # Only a shell of this script, and not this one: after a run that was
    # killed the number can belong to another process.
    if [[ "${pid}" == "$$" ]] || ! grep -qa "${0##*/}" "/proc/${pid}/cmdline" 2>/dev/null; then
      pid=""
    fi
  fi
  if [[ -n "${pid}" ]]; then
    # The sleep of the loop, which would stay for half a minute.
    children="$(cat "/proc/${pid}/task/${pid}/children" 2>/dev/null || true)"
    kill "${pid}" >/dev/null 2>&1 || true
    wait "${pid}" >/dev/null 2>&1 || true
    # shellcheck disable=SC2086  # one argument for each process
    [[ -z "${children}" ]] || kill ${children} >/dev/null 2>&1 || true
  fi
  rm -f "${STATE_MONITOR_PID_FILE}"
  STATE_MONITOR_PID=""
}

# digest TITLE FILE LINES [PATTERN]: the last lines of a file of the
# diagnostics in the job log, all of them or those that match the pattern.
digest() {
  local title="$1" file="${STATE_DIR}/$2" lines="$3" pattern="${4:-}"
  [[ -s "${file}" ]] || return 0
  # A list with nothing in it is no section: the words of kubectl for it, and
  # the answer of the API of NVKE for a cluster that it does not have.
  grep -q -v '^No resources found' "${file}" || return 0
  [[ "$(tr -d '[:space:]' <"${file}" | head -c 13)" != '{"nodes":[]}' ]] || return 0
  printf '[podvm-e2e] ---- %s (%s)\n' "${title}" "$2"
  # Long lines are cut, so that one line of JSON does not fill the job log.
  if [[ -n "${pattern}" ]]; then
    grep -E -i "${pattern}" "${file}" | tail -n "${lines}" | cut -c1-600
  else
    tail -n "${lines}" "${file}" | cut -c1-600
  fi
}

# The specs of controller/test/e2e that failed, each with the place of the
# failure and the first lines of its message, from the JSON report of Ginkgo.
suite_failures_digest() {
  local report="${STATE_DIR}/suite/report.json" failures
  [[ -s "${report}" ]] || return 0
  # shellcheck disable=SC2016  # jq reads its own variables
  failures="$(jq -r '.[0].SpecReports[]?
    | select(.LeafNodeType == "It" and (.State | IN("failed", "panicked", "timedout", "interrupted", "aborted")))
    | "\(.State): \(((.ContainerHierarchyTexts // []) + [.LeafNodeText]) | join(" "))",
      "  at \(.Failure.Location.FileName // "a place that the report does not name"):\(.Failure.Location.LineNumber // 0)",
      ((.Failure.Message // "") | split("\n") | .[0:8][] | "  " + .)' "${report}" 2>/dev/null)" || return 0
  [[ -n "${failures}" ]] || return 0
  printf '[podvm-e2e] ---- the specs that failed (suite/report.json)\n'
  cut -c1-600 <<<"${failures}"
}

# One try on a runner costs minutes, so the job log itself must say why a run
# failed, with no download of the upload. This runs after the redaction and
# reads only files of the state directory, so each line went through it.
print_failure_digest() {
  local step_log file
  printf '[podvm-e2e] ==== what the diagnostics say about the failure\n'
  suite_failures_digest
  if [[ -s "${STATE_DIR}/step-log.txt" ]]; then
    step_log="$(cat "${STATE_DIR}/step-log.txt")"
    digest "the end of the output of the step" "${step_log#"${STATE_DIR}"/}" 80
  fi
  digest "the last call of kubectl that failed, and what it said" call-error.txt 15
  digest "pods of the host cluster that do not run" host-pods-not-running.txt 30
  digest "what Kubernetes says about them" host-pods-not-running-describe.txt 60 'Warning|Failed|Error|BackOff|Unhealthy|FailedScheduling|FailedMount|^Name:|State:|Reason:|Message:'
  digest "the last events of the host cluster that are not Normal" host-events.txt 25 'Warning|Failed|Error|BackOff'
  digest "the machines of Cluster API" machines.txt 20
  digest "the reason of the provider for each machine" podvmmachine-reasons.txt 12
  digest "the control plane pods, claims and Service" control-plane-pods.txt 20
  digest "the nodes of the tenant cluster" tenant-nodes.txt 12
  for file in "${STATE_DIR}"/tenants/*-nodes.txt; do
    [[ -e "${file}" ]] || continue
    digest "the nodes of the tenant cluster that the specs left" "${file#"${STATE_DIR}"/}" 12
  done
  digest "what the specs wrote about a cluster that did not come up" suite/tenant-diagnostics.json 3
  digest "the nodes as NVKE has them" api-nodes.json 5
  digest "errors of the NVKE controller" nvke-controller.log 25 'error|fail'
  digest "errors of the provider" podvm-provider.log 15 'error|fail'
  digest "errors of CAPNICo" capnico-controller.log 15 'error|fail'
  digest "the end of the log of the simulator" nico-sim.log 20
  digest "the pods of kata-deploy" kata-deploy-pods.txt 8
  digest "errors of Kata and its hypervisor on the first kind worker" "kata/${KIND_CLUSTER_NAME}-worker-journal.txt" 20 'error|fail'
  printf '[podvm-e2e] ==== end of the diagnostics of the failure, all of them are in %s\n' "${STATE_DIR}"
}

# What the machine and the Docker daemon are, at the start of the run, for a
# failure in a later step: a CI runner is a container with its own /dev and
# its own set of capabilities, and its Docker daemon can be another container.
# All of it goes to machine-facts.txt. machine_facts_summary prints the part
# that decided each failure so far.
record_machine_facts() {
  local out="${STATE_DIR}/machine-facts.txt" busybox
  busybox="$(dockerhub_image busybox:1.36)"
  {
    echo "=== $(date -u +%Y-%m-%dT%H:%M:%SZ) kernel"
    uname -a
    cat /proc/version_signature 2>/dev/null
    echo "=== identity: id, USER, LOGNAME, HOME, the group docker"
    id
    echo "USER=${USER:-<unset>} LOGNAME=${LOGNAME:-<unset>} HOME=${HOME:-<unset>}"
    getent group docker
    echo "=== container: /.dockerenv, the environment of Kubernetes, systemd-detect-virt, the cgroup of process 1"
    ls -l /.dockerenv /run/.containerenv 2>&1
    echo "KUBERNETES_SERVICE_HOST was set at the start of the script: ${IN_KUBERNETES_POD}"
    systemd-detect-virt 2>&1
    cat /proc/1/cgroup
    echo "=== capabilities of this process"
    grep -E '^(Cap|NoNewPrivs|Seccomp)' /proc/self/status
    command -v capsh >/dev/null 2>&1 && capsh --decode="$(awk '/^CapEff/ {print $2}' /proc/self/status)"
    echo "=== capabilities of root through sudo"
    as_root grep -E '^(Cap|NoNewPrivs|Seccomp)' /proc/self/status
    command -v capsh >/dev/null 2>&1 && capsh --decode="$(as_root cat /proc/self/status | awk '/^CapEff/ {print $2}')"
    echo "=== cgroup: the file system of /sys/fs/cgroup and the cgroup of this process"
    stat -fc %T /sys/fs/cgroup
    cat /proc/self/cgroup
    echo "=== resources"
    nproc
    free -m
    df -h "${WORK_DIR}" /tmp /var/lib/docker 2>&1
    ulimit -a
    echo "=== sysctl values that the run needs or sets"
    sysctl fs.inotify.max_user_instances fs.inotify.max_user_watches net.ipv4.ip_forward \
      net.bridge.bridge-nf-call-iptables kernel.pid_max vm.max_map_count 2>&1
    echo "=== kernel modules: all of /sys/module that matter here, then lsmod"
    for module in kvm kvm_intel kvm_amd vhost vhost_net vhost_vsock openvswitch loop overlay br_netfilter bridge veth \
      nf_tables ip_tables geneve vxlan tun; do
      if [[ -e "/sys/module/${module}" ]]; then echo "${module}: there"; else echo "${module}: not in /sys/module"; fi
    done
    lsmod 2>&1
    echo "=== /lib/modules of this host"
    ls -l /lib/modules 2>&1
    echo "=== /dev of this host: its file system, then its entries"
    awk '$2 == "/dev" {print}' /proc/mounts
    ls -l /dev
    echo "=== loop devices: those of the kernel, then those that are attached"
    find /sys/block -maxdepth 1 -name 'loop*' | wc -l
    losetup --list --output NAME,BACK-FILE,DIO,AUTOCLEAR 2>&1
    echo "=== mount table"
    cat /proc/self/mountinfo
    echo "=== docker version and info"
    docker version 2>&1
    docker info 2>&1
    echo "=== the side of the Docker daemon, from a privileged container with its root file system: process 1,"
    echo "=== the system, /etc/mke2fs.conf, /lib/modules, and kvm, vhost and loop in /dev with its file system"
    # shellcheck disable=SC2016  # the shell of the container expands these
    timeout 120 docker run --rm --privileged -v /:/daemon:ro "${busybox}" sh -c '
      echo "process 1 of the daemon side: $(tr "\0" " " </daemon/proc/1/cmdline)"
      head -n 3 /daemon/etc/os-release
      ls -ld /daemon/etc/mke2fs.conf 2>&1
      ls -l /daemon/lib/modules 2>&1
      awk "\$2 == \"/daemon/dev\" {print}" /proc/mounts
      ls -l /daemon/dev | grep -E "kvm|vhost|loop|^total"
      ls /daemon/var/run/docker.sock /daemon/run/docker.sock 2>&1' 2>&1
  } >"${out}" 2>&1
  machine_facts_summary
}

# has_capability HEX NUMBER: the bit of that capability is in the set.
has_capability() { (((16#$1 >> $2) & 1)); }

machine_facts_summary() {
  local cap capabilities="" name number
  cap="$(as_root cat /proc/self/status 2>/dev/null | awk '/^CapEff/ {print $2}')" || cap=""
  if [[ -n "${cap}" ]]; then
    for name in net_admin:12 sys_module:16 sys_admin:21 mknod:27; do
      number="${name#*:}"
      if has_capability "${cap}" "${number}"; then capabilities+=" ${name%%:*}"; else capabilities+=" NO-${name%%:*}"; fi
    done
  fi
  log "machine facts are in ${STATE_DIR}/machine-facts.txt. In short:"
  log "  kernel $(uname -r), cgroup $(stat -fc %T /sys/fs/cgroup 2>/dev/null), in a container: $([[ -f /.dockerenv || "${IN_KUBERNETES_POD}" == yes ]] && echo yes || echo "no sign of one")"
  log "  root through sudo has CapEff ${cap:-unknown}:${capabilities:- unknown}"
  log "  /dev is a $(awk '$2 == "/dev" {print $3; exit}' /proc/mounts) with $(find /dev -maxdepth 1 -name 'loop[0-9]*' | wc -l) loop nodes, the kernel has $(find /sys/block -maxdepth 1 -name 'loop*' | wc -l) loop devices, $(losetup --list --noheadings 2>/dev/null | wc -l) attached"
  log "  Docker $(docker info --format '{{.ServerVersion}}, storage {{.Driver}}, cgroup driver {{.CgroupDriver}}, runtime {{.DefaultRuntime}}, root {{.DockerRootDir}}' 2>/dev/null)"
  log "  $(grep -m 1 '^process 1 of the daemon side' "${STATE_DIR}/machine-facts.txt" 2>/dev/null || echo 'the side of the Docker daemon: no answer of the probe container')"
}

collect_diagnostics() {
  local -a host=(kubectl --context "kind-${KIND_CLUSTER_NAME}")
  local pod name node namespace tenant token secret api_up=false
  mkdir -p "${STATE_DIR}"
  capture docker-ps.txt docker ps --all --no-trunc
  capture docker-networks.txt docker network ls
  capture loop-devices.txt losetup --list --output NAME,BACK-FILE,DIO
  capture memory.txt free -m
  capture disk.txt df -h "${WORK_DIR}"
  # The log of the simulator, which README.md names for a worker that does not come.
  cp -f "${PODVM_KIND_STATE_DIR}/nico-sim/nico-sim.log" "${STATE_DIR}/nico-sim.log" 2>/dev/null
  # Console, units and journal of each worker container, before the tear down removes it.
  # shellcheck disable=SC2016  # the inner shell expands its own arguments
  timeout 300 bash -c 'source "$1" && e2e_collect_node_diagnostics "$2" "$3"' _ \
    "${CONTROLLER_ROOT}/hack/backend-e2e-lib.sh" "${STATE_DIR}/workers" "${BASE_NODE_IMAGE}" >/dev/null 2>&1

  # Not from a kind cluster of the same name that the run did not make.
  if [[ "${HOST_CLUSTER_OWNED}" == true ]] &&
    kind get clusters 2>/dev/null | grep -Fxq "${KIND_CLUSTER_NAME}" &&
    timeout 30 "${host[@]}" cluster-info >/dev/null 2>&1; then
    capture host-nodes.txt "${host[@]}" get nodes -o wide
    capture host-nodes-describe.txt "${host[@]}" describe nodes
    capture host-pods.txt "${host[@]}" get pods -A -o wide
    # The pods that do not run, and what Kubernetes says about each.
    capture host-pods-not-running.txt "${host[@]}" get pods -A -o wide --field-selector=status.phase!=Running,status.phase!=Succeeded
    while read -r namespace name; do
      [[ -n "${name}" ]] || continue
      timeout 60 "${host[@]}" -n "${namespace}" describe pod "${name}" >>"${STATE_DIR}/host-pods-not-running-describe.txt" 2>&1
    done < <(timeout 30 "${host[@]}" get pods -A --field-selector=status.phase!=Running,status.phase!=Succeeded \
      -o jsonpath='{range .items[*]}{.metadata.namespace} {.metadata.name}{"\n"}{end}' 2>/dev/null)
    capture host-events.txt "${host[@]}" get events -A --sort-by=.lastTimestamp
    capture host-volumes.txt "${host[@]}" get pv,pvc -A -o wide
    # Helm 4 lists the releases in each state, and it has no flag --all.
    capture helm-list.txt helm --kube-context "kind-${KIND_CLUSTER_NAME}" list --all-namespaces
    capture nvke-controller.log "${host[@]}" -n nvke-controller logs deployment/nvke-controller --all-containers --timestamps --tail=-1
    capture podvm-provider.log "${host[@]}" -n podvm-system logs deployment/podvm-controller-manager --all-containers --timestamps --tail=-1
    capture capnico-controller.log "${host[@]}" -n capnico-system logs deployment/controller-manager --all-containers --timestamps --tail=-1
    capture capi-controller.log "${host[@]}" -n capi-system logs deployment/capi-controller-manager --all-containers --timestamps --tail=-1
    capture capi-kubeadm-bootstrap-controller.log "${host[@]}" -n capi-kubeadm-bootstrap-system logs deployment/capi-kubeadm-bootstrap-controller-manager --all-containers --timestamps --tail=-1
    # README.md names these logs for a volume that does not come. The pods
    # write nothing in a run with no fault.
    capture local-static-provisioner.log "${host[@]}" -n local-static-provisioner logs --selector app.kubernetes.io/instance=local-static-provisioner --all-containers --prefix --timestamps --tail=-1 --max-log-requests 20
    capture kata-deploy-pods.txt "${host[@]}" -n kube-system get pods --selector name=kata-deploy -o wide
    capture kata-deploy.log "${host[@]}" -n kube-system logs --selector name=kata-deploy --all-containers --prefix --timestamps --tail=-1 --max-log-requests 20
    capture multus.log "${host[@]}" -n kube-system logs daemonset/kube-multus-ds --all-containers --prefix --timestamps --tail=-1
    capture metallb.log "${host[@]}" -n metallb-system logs --selector app.kubernetes.io/name=metallb --all-containers --prefix --timestamps --tail=200 --max-log-requests 20
    capture machines.txt "${host[@]}" get clusters,machinedeployments,machinesets,machines -A -o wide
    capture capi-resources.yaml "${host[@]}" get clusters,machinedeployments,machinesets,machines,kubeadmconfigs -A -o yaml
    capture capi-describe.txt "${host[@]}" describe clusters,machinedeployments,machines -A
    capture provider-resources.yaml "${host[@]}" get podvmclusters,podvmmachines,podvmmachinetemplates,nicomachines,nicomachinetemplates -A -o yaml
    # The reason of the provider for each machine, the first look of SCENARIOS.md at a fault.
    capture podvmmachine-reasons.txt "${host[@]}" get podvmmachines -A \
      -o custom-columns='NAME:.metadata.name,POD:.status.podName,REASON:.status.conditions[?(@.type=="Ready")].reason'
    # The journal of a node is in memory and is gone with its pod, so it is read now.
    capture control-plane-pods.txt "${host[@]}" -n "${POD_NAMESPACE}" get pods,pvc,service -o wide
    capture control-plane-pods-describe.txt "${host[@]}" -n "${POD_NAMESPACE}" describe pods
    mkdir -p "${STATE_DIR}/control-plane-pods"
    while IFS= read -r pod; do
      [[ -n "${pod}" ]] || continue
      name="${pod#pod/}"
      capture "control-plane-pods/${name}.log" "${host[@]}" -n "${POD_NAMESPACE}" logs "${name}" --all-containers --timestamps --tail=-1
      capture "control-plane-pods/${name}-previous.log" "${host[@]}" -n "${POD_NAMESPACE}" logs "${name}" --all-containers --timestamps --previous --tail=-1
      # The journal has the node agent, kubeadm through it, the kubelet,
      # containerd, the SPIRE agent and the bootstrap program of the image.
      capture "control-plane-pods/${name}-journal.txt" "${host[@]}" -n "${POD_NAMESPACE}" exec "${name}" -- journalctl --no-pager --output short-iso --lines 20000
      capture "control-plane-pods/${name}-state.txt" "${host[@]}" -n "${POD_NAMESPACE}" exec "${name}" -- sh -c '
        echo "=== cloud-init status"; cat /var/lib/nico-containers/cloud-init/status 2>&1
        echo "=== the markers of the bootstrap program"; ls -l /var/lib/podvm/bootstrap 2>&1; cat /var/lib/podvm/bootstrap/commands 2>&1
        echo "=== the control plane endpoint gate"; cat /var/lib/nvke/control-plane-endpoint.gate 2>&1
        echo "=== units that failed"; systemctl --no-pager --failed 2>&1
        echo "=== units of the node"; systemctl --no-pager --no-legend list-units "nvke-agent*" "spire-agent*" "podvm-*" kubelet containerd 2>&1
        echo "=== containers"; crictl --runtime-endpoint unix:///run/containerd/containerd.sock ps -a 2>&1
        echo "=== addresses and routes"; ip -brief address 2>&1; ip route 2>&1
        echo "=== block devices and mounts"; lsblk 2>&1; df -h /var /var/lib/etcd 2>&1'
    done < <(timeout 30 "${host[@]}" -n "${POD_NAMESPACE}" get pods -o name 2>/dev/null)
    if [[ -s "${CLUSTER_KUBECONFIG}" ]]; then
      capture tenant-nodes.txt kubectl --kubeconfig "${CLUSTER_KUBECONFIG}" get nodes -o wide
      capture tenant-pods.txt kubectl --kubeconfig "${CLUSTER_KUBECONFIG}" get pods -A -o wide
      capture tenant-events.txt kubectl --kubeconfig "${CLUSTER_KUBECONFIG}" get events -A --sort-by=.lastTimestamp
    fi
    # What the API of NVKE says. A spec can have ended the port forward.
    if restore_port_forward; then
      api_up=true
    elif [[ -n "${API}" ]]; then
      log "WARNING: the port forward to the API did not start again: the diagnostics have no answer of the API"
    fi
    if [[ "${api_up}" == true && -n "${TOKEN}" ]]; then
      api "${API}/api/clusters" >"${STATE_DIR}/api-clusters.json" 2>&1
      api "${API}/api/nodes?clusterName=${CLUSTER}" >"${STATE_DIR}/api-nodes.json" 2>&1
    fi
    # A cluster that the specs of controller/test/e2e made and kept after a
    # spec failed. The host cluster has its kubeconfigs as Secrets. The copy
    # goes to the private directory, and only what kubectl prints with it
    # goes to the diagnostics.
    mkdir -p "${PRIVATE_DIR}"
    while IFS= read -r name; do
      [[ -n "${name}" && "${name}" != "${CLUSTER}" ]] || continue
      mkdir -p "${STATE_DIR}/tenants"
      tenant="${PRIVATE_DIR}/tenant-${name}.kubeconfig"
      # First the admin kubeconfig of tenant access, which nvkectl gets for
      # scenario 1: it has a client certificate. Then, for a cluster that has
      # none yet, the kubeconfig that the controllers use. With OIDC the user
      # of that one is the SPIRE exec-auth plugin, which the pods of the
      # controllers have and this machine does not, and the three files
      # below then say so.
      for secret in "${name}-admin-kubeconfig" "${name}-kubeconfig"; do
        timeout 30 "${host[@]}" -n nvke-system get secret "${secret}" -o jsonpath='{.data.value}' 2>/dev/null |
          base64 -d >"${tenant}" 2>/dev/null
        [[ ! -s "${tenant}" ]] || break
      done
      if [[ -s "${tenant}" ]]; then
        capture "tenants/${name}-nodes.txt" kubectl --kubeconfig "${tenant}" get nodes -o wide
        capture "tenants/${name}-pods.txt" kubectl --kubeconfig "${tenant}" get pods -A -o wide
        capture "tenants/${name}-events.txt" kubectl --kubeconfig "${tenant}" get events -A --sort-by=.lastTimestamp
      fi
      # With a token of its own: the token of the scenarios lasts one hour.
      if [[ "${api_up}" == true ]] && token="$(timeout 30 "${host[@]}" -n nke-clients create token nke-client --audience https://nke.tilt.local 2>/dev/null)"; then
        curl -sS --max-time 30 -H "Authorization: Bearer ${token}" "${API}/api/nodes?clusterName=${name}" \
          >"${STATE_DIR}/tenants/${name}-api-nodes.json" 2>&1
      fi
    done < <(timeout 30 "${host[@]}" -n nvke-system get clusters.cluster.x-k8s.io \
      -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' 2>/dev/null)
    # Kata in each kind node: the files of the guest, the configuration of
    # the runtime class, what the runtime says about itself, and the pods and
    # containers of the node. The journal of the node, with containerd, the
    # kubelet, the shim of Kata and its hypervisor, is in the logs of kind.
    mkdir -p "${STATE_DIR}/kata"
    for node in $(kind get nodes --name "${KIND_CLUSTER_NAME}" 2>/dev/null); do
      # shellcheck disable=SC2016  # the shell of the node expands these
      capture "kata/${node}.txt" docker exec "${node}" sh -c '
        echo "=== guest files"; ls -l /opt/kata-podvm /opt/kata/share/kata-containers 2>&1
        echo "=== devices"; ls -l /dev/kvm /dev/vhost-vsock /dev/vhost-net 2>&1; ls /dev | grep -c "^loop"
        echo "=== runtime handlers of containerd"; grep -n -A4 -i "kata" /etc/containerd/config.toml 2>&1; ls -l /etc/containerd/conf.d /etc/containerd/config.toml.d 2>&1
        for file in $(find /opt/kata/share/defaults/kata-containers /etc/kata-containers -name "*.toml" 2>/dev/null | grep -E "podvm|clh-runtime-rs" | head -n 12); do
          echo "=== ${file}"; grep -v -E "^[[:space:]]*(#|$)" "${file}"
        done
        echo "=== kata-ctl env"; /opt/kata/bin/kata-ctl env 2>&1 | head -n 120
        echo "=== pods and containers of the node"; crictl pods 2>&1; crictl ps -a 2>&1
        echo "=== processes of Kata"; ps -eo pid,etimes,rss,args 2>&1 | grep -E "cloud-hypervisor|containerd-shim-kata|qemu-system" | grep -v grep | cut -c1-300
        echo "=== loop devices and the links of the volumes"; ls -l /mnt/podvm-disks 2>&1
        echo "=== loop devices of the node"; ls /dev | grep -c "^loop"'
      capture "kata/${node}-journal.txt" docker exec "${node}" journalctl --no-pager --output short-iso \
        -t kata -t containerd-shim-kata-v2 -t cloud-hypervisor --lines 400
    done
    timeout 300 kind export logs --name "${KIND_CLUSTER_NAME}" "${STATE_DIR}/kind-logs" >/dev/null 2>&1
  fi
  # The log of the port forward, as it is after the last call of the API above.
  cp -f "${PORT_FORWARD_LOG}" "${STATE_DIR}/port-forward.log" 2>/dev/null
  return 0
}

stop_port_forward() {
  local pid=""
  [[ -s "${PORT_FORWARD_PID_FILE}" ]] && pid="$(cat "${PORT_FORWARD_PID_FILE}")"
  # Only a kubectl port-forward: after a run that was killed the number can
  # belong to another process.
  if [[ -n "${pid}" ]] && grep -qa 'port-forward' "/proc/${pid}/cmdline" 2>/dev/null; then
    kill "${pid}" 2>/dev/null
    for _ in $(seq 1 10); do
      kill -0 "${pid}" 2>/dev/null || break
      sleep 1
    done
    kill -KILL "${pid}" 2>/dev/null
  fi
  rm -f "${PORT_FORWARD_PID_FILE}"
  PORT_FORWARD_PID=""
}

# The port forward to the API of NVKE, README.md, section 7.
start_port_forward() {
  local out="${PORT_FORWARD_LOG}" local_port="${API_PORT}" _
  : >"${out}"
  kubectl --context "kind-${KIND_CLUSTER_NAME}" -n nvke-controller port-forward --address 127.0.0.1 \
    service/nvke-controller "${local_port}:8080" >>"${out}" 2>&1 &
  PORT_FORWARD_PID=$!
  echo "${PORT_FORWARD_PID}" >"${PORT_FORWARD_PID_FILE}"
  for _ in $(seq 1 30); do
    API_PORT="$(sed -n 's/^Forwarding from 127\.0\.0\.1:\([0-9]*\) -> 8080$/\1/p' "${out}" | head -n 1)"
    [[ -n "${API_PORT}" ]] && break
    kill -0 "${PORT_FORWARD_PID}" 2>/dev/null || break
    sleep 1
  done
  [[ -n "${API_PORT}" ]] || { tail -n 5 "${out}" >&2; fail "the port forward to service/nvke-controller did not start"; }
  API="http://localhost:${API_PORT}"
}

# The port forward, for the diagnostics: the API answers on its address, or
# the port forward starts again on the same local port, so the address stays.
# kubectl forwards to one pod of the Service. When a spec restarts the NVKE
# controller, as the brownfield OIDC specs do, that pod goes: kubectl gives
# its next caller an empty reply and then ends. No step looks at the port
# forward while the specs run. A run that had no port forward gets none here,
# and a port forward that does not start again does not end the run.
restore_port_forward() {
  local _
  [[ -n "${API_PORT}" ]] || return 1
  # Any answer of the API will do, so no token and no status.
  curl -s -o /dev/null --max-time 5 "${API}/healthz" && return 0
  stop_port_forward
  mkdir -p "${PRIVATE_DIR}"
  kubectl --context "kind-${KIND_CLUSTER_NAME}" -n nvke-controller port-forward --address 127.0.0.1 \
    service/nvke-controller "${API_PORT}:8080" >>"${PORT_FORWARD_LOG}" 2>&1 &
  PORT_FORWARD_PID=$!
  echo "${PORT_FORWARD_PID}" >"${PORT_FORWARD_PID_FILE}"
  for _ in $(seq 1 20); do
    curl -s -o /dev/null --max-time 2 "${API}/healthz" && return 0
    kill -0 "${PORT_FORWARD_PID}" 2>/dev/null || return 1
    sleep 1
  done
  return 1
}

# The test binary of the suite, when it still runs: after a script that was
# killed it goes on against a host cluster that the tear down removes.
stop_suite() {
  local pid=""
  [[ -s "${SUITE_PID_FILE}" ]] && pid="$(cat "${SUITE_PID_FILE}")"
  # Only that binary: after a run that was killed the number can belong to
  # another process.
  if [[ -n "${pid}" ]] && grep -qa "${E2E_BIN##*/}" "/proc/${pid}/cmdline" 2>/dev/null; then
    log "ending the test binary of the suite, process ${pid}"
    kill "${pid}" 2>/dev/null
    for _ in $(seq 1 10); do
      kill -0 "${pid}" 2>/dev/null || break
      sleep 1
    done
    kill -KILL "${pid}" 2>/dev/null
    # It writes its reports until it is gone.
    wait_gone "${pid}"
  fi
  rm -f "${SUITE_PID_FILE}"
  stop_suite_children
}

# The programs that the test binary started, when they still run after it. An
# entry that makes its cluster through nvkectl starts a kubectl port forward
# and ends it after its last spec. When the specs end at the first failure,
# Ginkgo skips that end, and the port forward goes on with no parent. Each
# program that the binary started has the environment of the binary, and in it
# the cache directory of this run, so no program of another run is taken.
stop_suite_children() {
  local file pid left="" ids _
  # One grep for all processes: a machine can have some thousand of them. It
  # reads each environment as a list of entries with a zero byte between two.
  # grep ends with an error for a process that this user may not read, and
  # where no process has the directory.
  while IFS= read -r file; do
    pid="${file#/proc/}"
    pid="${pid%/environ}"
    [[ "${pid}" != "$$" && "${pid}" != "${BASHPID}" ]] || continue
    left="${left} ${pid}"
  done < <(grep -lxzF "XDG_CACHE_HOME=${SUITE_CACHE_DIR}" /proc/[0-9]*/environ 2>/dev/null || true)
  [[ -n "${left}" ]] || return 0
  ids="${left# }"
  log "ending what the test binary left: $(ps -o comm= -p "${ids// /,}" 2>/dev/null | sort | uniq -c | awk '{printf "%s%s %s", sep, $1, $2; sep = ", "}')"
  # shellcheck disable=SC2086  # one argument for each process
  kill ${left} 2>/dev/null || true
  for _ in $(seq 1 5); do
    # shellcheck disable=SC2086
    kill -0 ${left} 2>/dev/null || return 0
    sleep 1
  done
  # shellcheck disable=SC2086
  kill -KILL ${left} 2>/dev/null || true
}

# process_tree PID...: the processes, and each process that one of them
# started, on one line.
process_tree() {
  local tree="$*" level="$*" next pid
  while [[ -n "${level// /}" ]]; do
    next=""
    for pid in ${level}; do
      next="${next} $(cat "/proc/${pid}"/task/*/children 2>/dev/null || true)"
    done
    tree="${tree} ${next}"
    level="${next}"
  done
  echo "${tree}"
}

# The processes that a clean up does not end: this shell and each process
# above it, and the simulator and the port forward to the API with what they
# started. The tear down ends those two, a run that keeps its host cluster
# keeps them, and neither writes into the state directory.
kept_processes() {
  local pid pid_file keep=""
  pid="${BASHPID}"
  while [[ -n "${pid}" && "${pid}" != 0 ]]; do
    keep="${keep} ${pid}"
    pid="$(awk '$1 == "PPid:" {print $2}' "/proc/${pid}/status" 2>/dev/null || true)"
  done
  for pid_file in "${SIM_PID_FILE}" "${PORT_FORWARD_PID_FILE}"; do
    [[ ! -s "${pid_file}" ]] || keep="${keep} $(process_tree "$(cat "${pid_file}")")"
  done
  echo "${keep}"
}

# wait_gone PID...: until none of the processes is there, 5 s at most.
wait_gone() {
  local _
  for _ in $(seq 1 50); do
    kill -0 "$@" 2>/dev/null || return 0
    sleep 0.1
  done
}

# The script of the run, when it still runs beside a tear down alone. It is
# killed at once, with the shells that it made of itself: its next step, or
# its own clean up, would run beside this one. The programs that it started
# stay for stop_suite and stop_run_processes, which let the test binary write
# its reports.
stop_run_script() {
  local pid keep all=""
  [[ -s "${RUN_PID_FILE}" ]] || return 0
  pid="$(cat "${RUN_PID_FILE}")"
  keep="$(kept_processes)"
  # Only this script: after a run that was killed the number can belong to
  # another process.
  [[ " ${keep} " != *" ${pid} "* ]] || return 0
  grep -qaF "${SCRIPT_NAME}" "/proc/${pid}/cmdline" 2>/dev/null || return 0
  for pid in $(process_tree "${pid}"); do
    [[ " ${keep} " != *" ${pid} "* ]] || continue
    ! grep -qaF "${SCRIPT_NAME}" "/proc/${pid}/cmdline" 2>/dev/null || all="${all} ${pid}"
  done
  [[ -n "${all}" ]] || return 0
  log "ending the script of the run, which still runs: process${all}"
  # shellcheck disable=SC2086  # one argument for each process
  kill -KILL ${all} 2>/dev/null || true
  # shellcheck disable=SC2086
  wait_gone ${all}
}

# Each program of this run that still runs, after a script that was killed:
# up.sh, which goes on and makes the kind cluster after down.sh removed what
# was there, a build or an install of a step, the pipeline of the suite step.
# Each of them can write into the state directory. A program that this script
# started has the state directory of the kind host cluster of the run in its
# environment, so no process of another run is taken. A shell that the script
# made of itself has the environment of the script and not that entry:
# stop_run_script and stop_state_monitor end those, by their pid files.
stop_run_processes() {
  local file pid keep found="" all="" ids _
  keep="$(kept_processes)"
  # One grep for all processes, as in stop_suite_children.
  while IFS= read -r file; do
    pid="${file#/proc/}"
    found="${found} ${pid%/environ}"
  done < <(grep -lxzF "PODVM_KIND_STATE_DIR=${PODVM_KIND_STATE_DIR}" /proc/[0-9]*/environ 2>/dev/null || true)
  # With what they started: a program under sudo has another environment. The
  # grep above is in the list, and is gone by now.
  for pid in $(process_tree "${found}"); do
    [[ " ${keep} ${all} " == *" ${pid} "* ]] || ! kill -0 "${pid}" 2>/dev/null || all="${all} ${pid}"
  done
  [[ -n "${all}" ]] || return 0
  ids="${all# }"
  log "ending what is left of the run: $(ps -o comm= -p "${ids// /,}" 2>/dev/null | sort | uniq -c | awk '{printf "%s%s %s", sep, $1, $2; sep = ", "}')"
  # shellcheck disable=SC2086  # one argument for each process
  kill ${all} 2>/dev/null || true
  for _ in $(seq 1 10); do
    # shellcheck disable=SC2086
    kill -0 ${all} 2>/dev/null || return 0
    sleep 1
  done
  # shellcheck disable=SC2086
  kill -KILL ${all} 2>/dev/null || true
  # shellcheck disable=SC2086
  wait_gone ${all}
}

# After this, nothing but this script writes into the state directory: the
# script of the run, when this is a tear down alone beside it, the state
# monitor, the test binary of the suite with what it started, and each other
# program of the run are ended, and each of them is gone.
stop_writers() {
  stop_run_script
  stop_state_monitor
  stop_suite
  stop_run_processes
}

# The loop devices of the volumes of this run, each with its file, as
# loop-devices.sh finds them: by the file itself and not by its path. Two
# jobs on one runner node can have the same path, and each then sees the
# loop devices of the other, which it must not detach and must not report.
run_loop_devices() {
  [[ -d "${PODVM_KIND_STATE_DIR}/disks" ]] || return 0
  as_root "${PODVM_KIND_DIR}/loop-devices.sh" "${PODVM_KIND_STATE_DIR}/disks"
}

# The tear down of README.md, "Clean up", and then a look for what a run must
# not leave on a runner that the next job gets: the kind cluster, the node
# network, the simulator, the port forward and the loop devices of the
# volumes. The loop devices are of the kernel of the machine and not of the
# job, so one that stays is there for each later job.
#
# It does not delete the tenant cluster through the API first. down.sh removes
# the worker containers, and it frees the volumes of a control plane pod that
# still ran from the loop devices that the kubelet of its kind node left on
# them.
teardown() {
  local sim_pid="" leftovers=() line devices _
  stop_writers
  stop_port_forward
  # kind takes the context of the cluster out of the kubeconfig of the run.
  mkdir -p "${PRIVATE_DIR}"
  [[ -s "${SIM_PID_FILE}" ]] && sim_pid="$(cat "${SIM_PID_FILE}")"
  timeout 170 "${DOWN}" || leftovers+=("down.sh ended with an error")
  if [[ -n "${sim_pid}" ]]; then
    for _ in $(seq 1 10); do
      kill -0 "${sim_pid}" 2>/dev/null || break
      sleep 1
    done
    if kill -0 "${sim_pid}" 2>/dev/null && grep -qa 'nico-sim' "/proc/${sim_pid}/cmdline" 2>/dev/null; then
      kill -KILL "${sim_pid}" 2>/dev/null
      leftovers+=("the simulator process ${sim_pid} did not end and was killed")
    fi
  fi
  if kind get clusters 2>/dev/null | grep -Fxq "${KIND_CLUSTER_NAME}"; then
    leftovers+=("the kind cluster ${KIND_CLUSTER_NAME}")
  fi
  if docker network inspect "${NODE_NETWORK}" >/dev/null 2>&1; then
    leftovers+=("the Docker network ${NODE_NETWORK}")
  fi
  while IFS= read -r line; do
    [[ -n "${line}" ]] && leftovers+=("the worker container ${line}")
  done < <(docker ps --all --filter "label=${WORKER_LABEL}" --filter "network=${NODE_NETWORK}" --format '{{.Names}}' 2>/dev/null)
  # down.sh detaches the loop devices of the volumes. This is for a down.sh
  # that ended before it got there. A look that fails must not pass as a
  # look that found nothing.
  devices="$(run_loop_devices)" || leftovers+=("the loop devices of the run, if there are any: loop-devices.sh failed")
  devices="$(awk '{print $1}' <<<"${devices}")"
  if [[ -n "${devices}" ]]; then
    # shellcheck disable=SC2086  # one argument for each device
    as_root "${PODVM_KIND_DIR}/detach-loop.sh" ${devices} || true
  fi
  # The kernel lets a loop device go when its last user is gone, which can
  # take a moment after the kind nodes ended.
  for _ in $(seq 1 15); do
    [[ -n "$(run_loop_devices)" ]] || break
    sleep 1
  done
  while IFS= read -r line; do
    [[ -n "${line}" ]] && leftovers+=("the loop device ${line}")
  done < <(run_loop_devices)
  # The kubeconfigs and the token cache of nvkectl are of a cluster that is gone.
  [[ -n "${WORK_DIR}" ]] && rm -rf "${PRIVATE_DIR}"
  if ((${#leftovers[@]} > 0)); then
    for line in "${leftovers[@]}"; do
      log "ERROR: left after the tear down: ${line}" >&2
    done
    TEARDOWN_FAILURE="${#leftovers[@]} thing(s) left after the tear down, first: ${leftovers[0]}"
    [[ -e "${STATE_DIR}/failure.txt" ]] || printf '%s\n' "${TEARDOWN_FAILURE}" >"${STATE_DIR}/failure.txt"
    return 1
  fi
  log "tear down: no kind cluster, no network ${NODE_NETWORK}, no simulator, no loop device of the run"
}

finish() {
  local rc=$? failed_step="${CURRENT_STEP}" started name elapsed limit failure
  trap - EXIT ERR INT TERM
  set +eE
  exec 1>&3 2>&4
  if ((rc != 0)) && [[ -n "${failed_step}" ]]; then
    rc="${STEP_CODES[${failed_step}]:-1}"
  fi
  mkdir -p "${STATE_DIR}"
  # The order of the clean up. The mark says that the workflow may upload the
  # state directory, so it comes last, for a tree that nothing changes any
  # more. First each process that can write into the directory ends. Then
  # the diagnostics of the cluster come, while the cluster is there. Then the
  # tear down. Then the redaction, with its check of each file.
  rm -f "${DIAGNOSTICS_MARKER}"
  stop_writers
  log "collecting diagnostics into ${STATE_DIR}"
  collect_diagnostics
  : >"${DIAGNOSTICS_COLLECTED}"
  # The digest of a failure goes to the job log before the tear down, so that
  # a job that is killed in its tear down has it. Only what passed the
  # redaction goes to the job log.
  if ((rc != 0)); then
    if redact_diagnostics; then
      print_failure_digest
    else
      log "diagnostic redaction failed; the job log gets no digest of the failure" >&2
    fi
  fi

  if [[ -n "${KEEP}" ]]; then
    log "NKE_E2E_KEEP set: leaving the kind cluster ${KIND_CLUSTER_NAME}, the simulator and the port forward (${API:-none})"
  elif [[ "${HOST_CLUSTER_OWNED}" != true ]]; then
    log "the run made no host cluster: nothing to tear down"
    [[ -n "${WORK_DIR}" ]] && rm -rf "${PRIVATE_DIR}"
  else
    CURRENT_STEP=teardown
    started=${SECONDS}
    if teardown; then
      printf 'teardown\t%s\t180\n' "$((SECONDS - started))" >>"${STATE_DIR}/step-times.tsv"
    elif ((rc == 0)); then
      rc="${STEP_CODES[teardown]}"
      failed_step=teardown
    fi
  fi

  if [[ -s "${STATE_DIR}/step-times.tsv" ]]; then
    log "the time of each step, with its limit:"
    while IFS=$'\t' read -r name elapsed limit; do
      printf '[podvm-e2e]   %-18s %5s s of %5s s\n' "${name}" "${elapsed}" "${limit}"
    done <"${STATE_DIR}/step-times.tsv"
  fi
  # The tree is final now: the tear down wrote its last file.
  if redact_diagnostics; then
    touch "${DIAGNOSTICS_MARKER}"
  else
    log "diagnostic redaction failed; refusing to mark the state directory safe to upload" >&2
    [[ -e "${STATE_DIR}/failure.txt" ]] || echo "the redaction of the diagnostics failed" >"${STATE_DIR}/failure.txt"
    ((rc == 0)) && rc=1
  fi
  if ((rc == 0)); then
    log "PASSED; diagnostics in ${STATE_DIR}"
  else
    failure="$(head -n 1 "${STATE_DIR}/failure.txt" 2>/dev/null)"
    [[ "${failed_step}" != teardown ]] || failure="${TEARDOWN_FAILURE}"
    log "FAILED in step ${failed_step:-none} (exit ${rc}): ${failure:-a command ended with an error, the lines above have it}; diagnostics in ${STATE_DIR}" >&2
  fi
  exit "${rc}"
}

# ── The tear down alone ─────────────────────────────────────────────────────
# For a run that was killed before its own tear down, as a job that passed its
# limit. It keeps what it can of the diagnostics first.
# The tear down alone, for a run that was killed or cancelled before its own
# tear down ended. A mark that is there says nothing: a process of that run
# can have written into the directory after it. So the order is that of
# finish, and the mark is set again at the end.
teardown_alone() {
  local rc=0
  set +e
  mkdir -p "${STATE_DIR}"
  HOST_CLUSTER_OWNED=true
  rm -f "${DIAGNOSTICS_MARKER}"
  stop_writers
  if [[ ! -f "${DIAGNOSTICS_COLLECTED}" ]]; then
    log "no finished run in ${STATE_DIR}: collecting diagnostics before the tear down"
    collect_diagnostics
    : >"${DIAGNOSTICS_COLLECTED}"
  fi
  CURRENT_STEP=teardown
  if ! teardown; then
    rc="${STEP_CODES[teardown]}"
    log "FAILED in step teardown (exit ${rc}): ${TEARDOWN_FAILURE}; diagnostics in ${STATE_DIR}" >&2
  fi
  if redact_diagnostics; then
    touch "${DIAGNOSTICS_MARKER}"
  else
    log "diagnostic redaction failed; refusing to mark the state directory safe to upload" >&2
    ((rc != 0)) || rc=1
  fi
  return "${rc}"
}

# A test reads this file into its own shell for the functions above. Nothing
# below runs then.
if [[ "${BASH_SOURCE[0]}" != "${0}" ]]; then
  return 0
fi

if [[ "${MODE}" == teardown ]]; then
  teardown_alone || exit "$?"
  exit 0
fi
[[ "${MODE}" == run || "${MODE}" == guest-key ]] || { echo "usage: $0 [teardown|guest-key]" >&2; exit 1; }

# Not for guest-key: that mode makes nothing that a tear down could remove.
if [[ "${MODE}" == run ]]; then
  trap finish EXIT
  trap 'on_error "${LINENO}" "${BASH_COMMAND}"' ERR
  trap 'fail "the run got a signal"' INT TERM
fi

# ── Steps ───────────────────────────────────────────────────────────────────

# The loop devices of the volumes belong to the kernel of the machine and not
# to the runner. A job that was killed leaves them, each on a file that is
# deleted with the work directory of that job, and the kernel keeps the file
# until the device is detached.
detach_stale_loop_devices() {
  local device rest
  while read -r device rest; do
    [[ "${device}" == /dev/loop* ]] || continue
    log "detaching ${device}, a loop device of an earlier run: ${rest}"
    as_root "${PODVM_KIND_DIR}/detach-loop.sh" "${device}" || true
  done < <(losetup --list --noheadings --output NAME,BACK-FILE 2>/dev/null |
    grep -E "/disks/${KIND_CLUSTER_NAME}-worker[0-9]*-(var|etcd)-[0-9]+\.img \(deleted\)" || true)
}

# What the guest image build of Kata takes from the host, in
# tools/packaging/kata-deploy/local-build/kata-deploy-binaries-in-docker.sh of
# its tree: the user by its name, a home directory where it makes .docker, and
# the ID of the group docker. Each is there in a login session and can be
# absent on a CI runner. The build stops at the first one that is missing,
# minutes into the run, so the machine check asks for them at the start.
check_guest_image_build_host() {
  id -u "${USER}" >/dev/null 2>&1 ||
    fail "the user of this run, uid $(id -u) with the name '${USER}', is not in the user database: the guest image build of Kata looks it up by name"
  [[ -n "${HOME}" && -d "${HOME}" && -w "${HOME}" ]] ||
    fail "HOME, '${HOME}', is not a directory that this run can write: the guest image build of Kata makes .docker there"
  getent group docker >/dev/null ||
    fail "this host has no group with the name docker: the guest image build of Kata reads its ID and stops without it"
  log "guest image build: user ${USER} (uid $(id -u), gid $(id -g)), home ${HOME}, group docker with the ID $(getent group docker | cut -d: -f3)"
}

# README.md, "What the machine needs".
step_machine_check() {
  local command docker_version busybox
  # With "|| true" no command of it ends the run: it only writes down.
  record_machine_facts || true
  for command in clusterctl curl docker git go helm jq kind kubectl losetup make python3 sed tar timeout zstd; do
    require_command "${command}"
  done
  [[ "$(uname -s)" == Linux ]] || fail "this entrypoint runs on a Linux host with KVM"
  case "$(uname -m)" in
    x86_64) HOST_ARCH=amd64 ;;
    aarch64) HOST_ARCH=arm64 ;;
    *) fail "unsupported architecture $(uname -m)" ;;
  esac
  [[ -n "${LEG_LABEL_FILTER}" ]] || fail "PODVM_E2E_LEG is '${LEG}': the legs are scenarios, pools, upgrade, controller and encryption"
  if [[ "${SCENARIOS}" != none ]]; then
    for command in ${SCENARIOS}; do
      [[ " 1 2 3 8 10 " == *" ${command} "* ]] || fail "PODVM_E2E_SCENARIOS names ${command}: this script has scenarios 1, 2, 3, 8 and 10"
    done
    wants 1 || fail "PODVM_E2E_SCENARIOS has no scenario 1, which makes the cluster of each other scenario"
  fi
  [[ "${SUITE}" == true || "${SUITE}" == false ]] || fail "PODVM_E2E_SUITE is '${SUITE}': it takes true or false"
  if [[ "${SUITE}" == true ]]; then
    [[ "${GINKGO_TIMEOUT}" =~ ^[1-9][0-9]*m$ ]] ||
      fail "NKE_E2E_GINKGO_TIMEOUT is '${GINKGO_TIMEOUT}': it takes whole minutes with the letter m, as 30m"
    [[ "${FAIL_FAST}" == true || "${FAIL_FAST}" == false ]] || fail "NKE_E2E_FAIL_FAST is '${FAIL_FAST}': it takes true or false"
    # The specs make a cluster with the address of the control plane Service
    # that the cluster of the scenarios has.
    [[ "${SCENARIOS}" == none ]] || wants 10 ||
      fail "PODVM_E2E_SCENARIOS has no scenario 10, so the cluster of the scenarios would keep the address that the specs need: add 10, or set PODVM_E2E_SUITE=false"
  elif [[ "${SCENARIOS}" == none ]]; then
    fail "PODVM_E2E_SCENARIOS is none and PODVM_E2E_SUITE is false: the run would test nothing"
  fi
  [[ -z "${UPGRADE_VERSION}" || "${UPGRADE_VERSION}" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] ||
    fail "PODVM_E2E_UPGRADE_VERSION is '${UPGRADE_VERSION}': it takes a Kubernetes version with no letter v, as 1.37.0"
  docker info >/dev/null 2>&1 || fail "cannot reach the Docker daemon"
  [[ "$(id -u)" -eq 0 ]] || sudo -n true 2>/dev/null ||
    fail "sudo with no password is required: up.sh calls modprobe, sysctl and losetup"
  [[ -n "${PODVM_E2E_KATA_GUEST_DIR:-}" ]] || check_guest_image_build_host
  if kind get clusters 2>/dev/null | grep -Fxq "${KIND_CLUSTER_NAME}"; then
    fail "kind cluster ${KIND_CLUSTER_NAME} already exists; delete it, or run $0 teardown with the directories of the run that made it"
  fi

  log "machine: $(nproc) CPUs, $(free -g | awk 'NR == 2 {print $2}') Gi of memory, $(df -BG --output=avail "${WORK_DIR}" | tail -n 1 | tr -d ' ') of disk free in ${WORK_DIR}"
  # The check of the page: the device, a Docker of 28 or newer with buildx, and
  # a container that reaches the internet.
  [[ -c /dev/kvm ]] || fail "no /dev/kvm: Kata needs KVM, and in a virtual machine nested virtualization"
  docker_version="$(docker version --format '{{.Server.Version}}')"
  [[ "${docker_version%%.*}" -ge 28 ]] || fail "Docker ${docker_version} is older than 28, which docker save --platform needs"
  docker buildx version >/dev/null 2>&1 || fail "docker buildx is required to build the images"
  busybox="$(dockerhub_image busybox:1.36)"
  docker image inspect "${busybox}" >/dev/null 2>&1 || pull_with_retry "${busybox}" >/dev/null ||
    fail "cannot pull ${busybox}"
  limited docker run --rm "${busybox}" wget -q -O /dev/null https://github.com 2>/dev/null ||
    fail "a container does not reach the internet: README.md, Known obstacles, names two causes"
  # Not on the page. Kata runs in the kind nodes, which are privileged
  # containers of the Docker daemon, and up.sh looks for the device on this
  # host only. Where the daemon is not on this host, the two can differ.
  limited docker run --rm --privileged "${busybox}" test -c /dev/kvm ||
    fail "a privileged container of the Docker daemon has no /dev/kvm, so Kata cannot start a guest in a kind node"
  BUSYBOX_IMAGE="${busybox}"
  probe_docker_daemon
  detach_stale_loop_devices
}

# Not on the page. A docker run -v takes its source from the file system of
# the Docker daemon. The builds of this run mount the work directory, which
# the daemon must see, and the image builder of Kata mounts /etc/mke2fs.conf
# and /dev of the daemon. This looks at each from a container.
probe_docker_daemon() {
  local marker="${WORK_DIR}/.docker-daemon-probe"
  : >"${marker}"
  limited docker run --rm -v "${WORK_DIR}:/probe:ro" "${BUSYBOX_IMAGE}" test -f /probe/.docker-daemon-probe ||
    fail "the Docker daemon does not see the work directory ${WORK_DIR}: the builds of this run mount it into their containers. Set PODVM_E2E_WORK_DIR to a directory that the daemon shares"
  rm -f "${marker}"
  # The parent directory and not the file: Docker makes a directory in the
  # place of a source that is missing.
  DAEMON_MKE2FS_CONF="$(limited docker run --rm -v /etc:/daemon-etc:ro "${BUSYBOX_IMAGE}" sh -c \
    'if [ -f /daemon-etc/mke2fs.conf ]; then echo file; elif [ -d /daemon-etc/mke2fs.conf ]; then echo directory; else echo missing; fi')" ||
    fail "a container cannot look at /etc of the Docker daemon"
  # shellcheck disable=SC2016  # awk reads its own fields
  DAEMON_DEV="$(limited docker run --rm --privileged -v /dev:/daemon-dev "${BUSYBOX_IMAGE}" \
    awk '$2 == "/daemon-dev" {print $3; exit}' /proc/mounts)" ||
    fail "a container cannot look at /dev of the Docker daemon"
  log "Docker daemon: it sees the work directory, its /etc/mke2fs.conf is ${DAEMON_MKE2FS_CONF}, its /dev is a ${DAEMON_DEV:-file system of no known kind}"
}

# The specs of controller/test/e2e as one test binary, built as
# ci/nico-vms-e2e.sh builds it: through go.work, with no cgo, and three times
# at most. Early in the run, so that a suite that does not compile costs
# minutes and not the whole set up.
step_suite_build() {
  local attempt rc file="${STATE_DIR}/suite-build.log"
  printf '%s\n' "${file}" >"${STATE_DIR}/step-log.txt"
  for attempt in 1 2 3; do
    rc=0
    printf '=== %s go test -c, attempt %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "${attempt}" >>"${file}"
    # `|` makes go fall back to a direct fetch on any proxy error; the default
    # `,` only does so on 404 and 410.
    limited env CGO_ENABLED=0 GOPROXY="${GOPROXY:-https://proxy.golang.org|direct}" \
      go -C "${CONTROLLER_ROOT}/test/e2e" test -c -o "${E2E_BIN}" . >>"${file}" 2>&1 || rc=$?
    ((rc == 0)) && break
    ((attempt < 3)) ||
      fail "the specs of controller/test/e2e did not compile in three tries; the end of the output is below, and all of it is in ${file}"
    log "the build of the suite failed, attempt ${attempt} of 3; trying again"
    sleep $((attempt * 20))
  done
  [[ -x "${E2E_BIN}" ]] || fail "go test -c left no test binary at ${E2E_BIN}"
  log "the suite is built: $(du -h "${E2E_BIN}" | cut -f1) at ${E2E_BIN}"
}

# git_clone ARGUMENTS...: a clone that tries three times.
git_clone() {
  local attempt target="${*: -1}"
  for attempt in 1 2 3; do
    limited git -c advice.detachedHead=false clone --quiet "$@" && return 0
    rm -rf "${target}"
    ((attempt < 3)) || fail "git clone into ${target} failed three times"
    log "git clone attempt ${attempt} failed, retrying"
    sleep $((attempt * 10))
  done
}

guest_files_given() {
  [[ -n "${PODVM_E2E_KATA_GUEST_DIR:-}" ]] || return 1
  [[ -s "${KATA_GUEST_DIR}/vmlinux" && -s "${KATA_GUEST_DIR}/kata-containers.img" ]] ||
    fail "PODVM_E2E_KATA_GUEST_DIR is ${KATA_GUEST_DIR}, which has no vmlinux or no kata-containers.img"
  log "the guest kernel and the guest image are those of ${KATA_GUEST_DIR}; no build"
}

# The kernel build of Kata calls the yq of github.com/mikefarah/yq. The package
# yq of Ubuntu is another program. Kata installs its own into GOPATH/bin.
ensure_yq() {
  if yq --version 2>/dev/null | grep -q mikefarah; then
    return 0
  fi
  log "installing the yq of the Kata tree into ${WORK_DIR}/gopath/bin"
  run_logged guest-kernel-build.log env GOPATH="${WORK_DIR}/gopath" INSTALL_IN_GOPATH=true \
    "${WORK_DIR}/kata-kernel/kata-containers/ci/install_yq.sh"
  export PATH="${WORK_DIR}/gopath/bin:${PATH}"
}

# The node image README, "The guest kernel", and README.md, section 1.
step_guest_kernel() {
  local dir="${WORK_DIR}/kata-kernel" share version="${KATA_KERNEL_VERSION#v}" phase
  local -a kernels build
  guest_files_given && return 0
  rm -rf "${dir}"
  mkdir -p "${dir}" "${KATA_GUEST_DIR}"
  git_clone --depth 1 --branch "${KATA_VERSION}" "${KATA_REPO}" "${dir}/kata-containers"
  ensure_yq
  cp "${WORKSPACE_ROOT}"/cluster-api-provider-podvm/node-image/kernel/*.conf \
    "${dir}/kata-containers/tools/packaging/kernel/configs/fragments/common/"
  build=(kata-containers/tools/packaging/kernel/build-kernel.sh -a "$(uname -m)" -v "${KATA_KERNEL_VERSION}" -f
    -u "${KATA_KERNEL_URL}" -x -m)
  for phase in setup build; do
    (cd "${dir}" && run_logged guest-kernel-build.log "${build[@]}" "${phase}")
  done
  (cd "${dir}" && run_logged guest-kernel-build.log env DESTDIR="${dir}/out" PREFIX=/opt/kata "${build[@]}" install)
  share="${dir}/out/opt/kata/share/kata-containers"
  kernels=("${share}/vmlinux-${version}"-*)
  [[ ${#kernels[@]} -eq 1 && -s "${kernels[0]}" ]] || fail "the kernel build left no single ${share}/vmlinux-${version}-*"
  cp "${kernels[0]}" "${KATA_GUEST_DIR}/vmlinux"
  # The two option files were in the tree at the setup phase.
  [[ "$(grep -c -E '^CONFIG_(OPENVSWITCH|INET_DIAG_DESTROY)=y' "${share}/config-${kernels[0]##*/vmlinux-}")" == 2 ]] ||
    fail "the guest kernel has no CONFIG_OPENVSWITCH or no CONFIG_INET_DIAG_DESTROY"
  log "guest kernel: ${kernels[0]##*/}"
}

# The Kata tree with the agent changes, at the commit of kata-guest-source.sh.
clone_kata_agent_tree() {
  [[ -d "${KATA_SRC}/.git" ]] && return 0
  git_clone --single-branch --branch "${KATA_AGENT_BRANCH}" "${KATA_AGENT_REPO}" "${KATA_SRC}"
  if [[ "$(git -C "${KATA_SRC}" rev-parse HEAD)" != "${KATA_AGENT_COMMIT}" ]]; then
    log "the branch ${KATA_AGENT_BRANCH} has moved past ${KATA_AGENT_COMMIT}; taking that commit"
    git -C "${KATA_SRC}" checkout --quiet --detach "${KATA_AGENT_COMMIT}" ||
      fail "the commit ${KATA_AGENT_COMMIT} is not on the branch ${KATA_AGENT_BRANCH} of ${KATA_AGENT_REPO}"
  fi
}

# README.md, section 1.
# The image builder of Kata, tools/osbuilder/image-builder/image_builder.sh,
# starts a build container that takes two things from the host: the file
# /etc/mke2fs.conf, when a test in another container finds one, and /dev,
# where it attaches the image file to a loop device and waits for the node of
# its partition. Both are of the Docker daemon. On a CI runner the daemon is a
# container of its own: it has no such file, so Docker makes a directory there
# and the build container does not start, and its /dev is a tmpfs with the
# nodes of its start, where a new loop device and its partition have no node.
#
# This takes each of the two out of the copy of the Kata tree of this run, and
# only where the probe of the machine check found it missing. Without the
# mount the builder image uses its own mke2fs.conf. For the device nodes the
# build container mounts a devtmpfs on its /dev, which has the nodes of the
# kernel as they are. The proper fix is in Kata: look for the file where
# Docker takes it from, and do not lean on /dev of the daemon.
adapt_image_builder_to_daemon() {
  local builder="${KATA_SRC}/tools/osbuilder/image-builder/image_builder.sh"
  if [[ "${DAEMON_MKE2FS_CONF}" != file ]]; then
    log "the Docker daemon has no file /etc/mke2fs.conf (${DAEMON_MKE2FS_CONF}): the image builder of Kata does not mount it in this run"
    # shellcheck disable=SC2016  # the text of the Kata script, not a variable of this one
    sed -i 's|if \[\[ -f "\${mke2fs_conf}" \]\]; then|if false; then # podvm-e2e: the Docker daemon has no such file|' "${builder}"
    grep -q 'podvm-e2e: the Docker daemon has no such file' "${builder}" ||
      fail "${builder} has no test for /etc/mke2fs.conf any more: the way around its mount needs a new look"
  fi
  if [[ "${DAEMON_DEV}" != devtmpfs ]]; then
    log "/dev of the Docker daemon is a ${DAEMON_DEV:-file system of no known kind} and not a devtmpfs: the build container of the image builder of Kata mounts a devtmpfs in this run"
    # shellcheck disable=SC2016  # the text of the Kata script, not a variable of this one
    sed -i 's|bash "/osbuilder/\${script_name}" -o|bash -c '"'"'mount -t devtmpfs devtmpfs /dev \&\& exec bash "$0" "$@"'"'"' "/osbuilder/${script_name}" -o|' "${builder}"
    grep -q 'mount -t devtmpfs devtmpfs /dev' "${builder}" ||
      fail "${builder} does not start its build script as before: the way around /dev of the daemon needs a new look"
  fi
}

step_guest_image() {
  local out="${WORK_DIR}/kata-out"
  guest_files_given && return 0
  clone_kata_agent_tree
  adapt_image_builder_to_daemon
  mkdir -p "${out}" "${KATA_GUEST_DIR}"
  run_logged guest-image-build.log env USE_CACHE=no make -C "${KATA_SRC}/tools/packaging/kata-deploy/local-build" rootfs-image-tarball
  tar --zstd -xf "${KATA_SRC}/tools/packaging/kata-deploy/local-build/build/kata-static-rootfs-image.tar.zst" -C "${out}"
  cp -L "${out}/opt/kata/share/kata-containers/kata-containers.img" "${KATA_GUEST_DIR}/kata-containers.img"
  [[ -s "${KATA_GUEST_DIR}/kata-containers.img" ]] || fail "the guest image build left no kata-containers.img"
  log "guest image: $(du -h "${KATA_GUEST_DIR}/kata-containers.img" | cut -f1)"
}

# guest_key: one word for the two guest files that this tree builds, as a
# hash of what the two builds read: the sources of kata-guest-source.sh, the
# kernel options of the node image, the architecture, and the text of the
# build steps above. Two trees with the same word build the same two files,
# but for what the builds download. A step that is renamed ends the mode with
# an error and not with a word for less than all steps.
guest_key() {
  {
    LC_ALL=C cat "${PODVM_KIND_DIR}/kata-guest-source.sh" "${WORKSPACE_ROOT}"/cluster-api-provider-podvm/node-image/kernel/*.conf
    uname -m
    declare -f ensure_yq step_guest_kernel clone_kata_agent_tree adapt_image_builder_to_daemon step_guest_image
  } | sha256sum | cut -c1-32
}

# README.md, section 1, the one more build of arm64.
step_kata_deploy_image() {
  clone_kata_agent_tree
  run_logged kata-deploy-image.log env KATA_SRC="${KATA_SRC}" "${PODVM_KIND_DIR}/kata-deploy-image.sh"
  [[ "$(docker image inspect "podvm-kata-deploy:${KATA_VERSION}" --format '{{.Architecture}}')" == arm64 ]] ||
    fail "podvm-kata-deploy:${KATA_VERSION} is not an image for arm64"
}

# The node image README, "The base image".
step_base_image() {
  local bundles="${WORK_DIR}/podvm-bundles" version
  (cd "${CONTROLLER_ROOT}" && run_logged base-image-build.log env CNI_PLUGIN=ovn-kubernetes BUNDLE_ARCH="${HOST_ARCH}" \
    bash hack/ci/prepare-capd-bundles.sh "${bundles}")
  (cd "${CONTROLLER_ROOT}" && run_logged base-image-build.log env \
    CAPD_SPIRE_ATTESTATION_METHOD=joinToken \
    CAPD_NODE_AGENT_LOCAL_BUILD=true \
    SPIRE_AGENT_BUNDLE_PATH="${bundles}/spire-agent.tgz" \
    CAPD_CNI_CHARTS_DEB_PATH="${bundles}/nvke-cni-ovn-charts-2.4.2_2.4.2_${HOST_ARCH}.deb" \
    CAPD_CNI_IMAGES_DEB_PATH="${bundles}/nvke-cni-ovn-images-2.4.2_2.4.2_${HOST_ARCH}.deb" \
    CAPD_HELM_DEB_PATH="${bundles}/nke-e2e-helm.deb" \
    CAPD_KINDEST_NODE_IMAGE="${BASE_NODE_IMAGE}" \
    bash hack/capd-kindest-node/build-image.sh)
  version="$(limited docker run --rm --entrypoint /usr/local/bin/nvke-agent "${BASE_NODE_IMAGE}" --version 2>&1 | tail -n 1)"
  printf '%s\n' "${version}" >"${STATE_DIR}/agent-version.txt"
  log "node agent of the base image: ${version}"
  # A clone with no version tag gives a bare commit ID. The scenarios of this
  # script pass with it, and the change that turns etcd encryption on does not.
  [[ "${version}" == *v[0-9]* ]] || log "WARNING: the node agent version is not a release version: the clone has no version tag"
}

# README.md, section 2. The page builds the controller image and the provider
# image with make targets. This script calls docker build as ci/nico-vms-e2e.sh
# does, for two reasons. The targets take no build argument, so the bases
# cannot come through the Docker Hub mirror. And controller/Makefile reads
# GIT_VERSION from CI_COMMIT_SHA when CI is set, which GitHub Actions sets with
# no such variable, so docker-build-local asks for a tag with no name there.
step_images() {
  local git_sha build_version
  local -a controller_args provider_args profiles_args
  git_sha="$(git -C "${WORKSPACE_ROOT}" rev-parse HEAD)"
  build_version="$(git -C "${WORKSPACE_ROOT}" describe --tags --always --dirty --match 'v*' 2>/dev/null || echo v0.0.0)"
  CONTROLLER_BUILD_VERSION="${build_version}"
  run_logged node-image-build.log env BASE_IMAGE="${BASE_NODE_IMAGE}" IMAGE="${NODE_IMAGE}" \
    cluster-api-provider-podvm/node-image/build-image.sh

  mapfile -t controller_args < <(dockerhub_build_args "${CONTROLLER_ROOT}/Dockerfile")
  run_logged controller-image-build.log env DOCKER_BUILDKIT=1 docker build --platform "linux/${HOST_ARCH}" \
    "${controller_args[@]}" --file "${CONTROLLER_ROOT}/Dockerfile" \
    --build-arg "BUILD_VERSION=${build_version}" --build-arg "GIT_VERSION=${git_sha}" \
    --tag "${CONTROLLER_IMAGE}" "${WORKSPACE_ROOT}"

  mapfile -t provider_args < <(dockerhub_build_args "${WORKSPACE_ROOT}/cluster-api-provider-podvm/Dockerfile")
  run_logged provider-image-build.log docker buildx build --platform "linux/${HOST_ARCH}" \
    "${provider_args[@]}" --file "${WORKSPACE_ROOT}/cluster-api-provider-podvm/Dockerfile" \
    --build-arg "BUILD_VERSION=${build_version}" --output type=docker --progress plain \
    --tag "docker.io/library/${PROVIDER_IMAGE}" "${WORKSPACE_ROOT}"

  mapfile -t profiles_args < <(dockerhub_build_args "${CONTROLLER_ROOT}/test/fixtures/Dockerfile")
  run_logged profiles-image-build.log docker build --platform "linux/${HOST_ARCH}" "${profiles_args[@]}" \
    --file "${CONTROLLER_ROOT}/test/fixtures/Dockerfile" --tag "${PROFILES_IMAGE}" "${CONTROLLER_ROOT}/test/fixtures"

  run_logged nvkectl-build.log make -C cli build
  docker image inspect "${NODE_IMAGE}" "${CONTROLLER_IMAGE}" "${PROVIDER_IMAGE}" "${PROFILES_IMAGE}" >/dev/null ||
    fail "one of the four images is not in the image store"
  log "nvkectl: $(nv version 2>&1 | head -n 1)"
}

host_nodes_ready() {
  local list ready
  list="$(kh get nodes --no-headers 2>/dev/null)" || return 1
  ready="$(awk '$2 == "Ready"' <<<"${list}" | wc -l)"
  WAIT_STATE="${ready} of 4 nodes Ready"
  [[ "${ready}" -eq 4 ]]
}

pods_run() {
  local namespace="$1" list bad
  list="$(kh -n "${namespace}" get pods --no-headers 2>/dev/null)" || return 1
  bad="$(awk '$3 != "Running" && $3 != "Completed"' <<<"${list}" | wc -l)"
  WAIT_STATE="$(grep -c . <<<"${list}") pod(s) in ${namespace}, ${bad} not Running"
  [[ -n "${list}" && "${bad}" -eq 0 ]]
}

block_volumes_available() {
  local want="$1" list available
  list="$(kh get pv --no-headers -o custom-columns='CLASS:.spec.storageClassName,PHASE:.status.phase' 2>/dev/null)" || return 1
  available="$(awk '$1 == "podvm-block" && $2 == "Available"' <<<"${list}" | wc -l)"
  WAIT_STATE="${available} of ${want} volumes of the class podvm-block are Available"
  [[ "${available}" -eq "${want}" ]]
}

# README.md, section 3.
step_host_cluster() {
  local address code
  HOST_CLUSTER_OWNED=true
  run_logged up.log "${UP}"
  wait_for "four nodes of the host cluster are Ready" 5 host_nodes_ready
  kh get runtimeclass kata-podvm >/dev/null || fail "the host cluster has no runtime class kata-podvm"
  kh -n "${POD_NAMESPACE}" get network-attachment-definitions nodenet >/dev/null ||
    fail "the namespace ${POD_NAMESPACE} has no network attachment nodenet"
  wait_for "the pods of MetalLB run" 5 pods_run metallb-system
  wait_for "twelve volumes of the class podvm-block are Available" 5 block_volumes_available 12
  # Not on the page. A node network that passes no frame between two kind
  # nodes shows late, as a node that does not join. The kubelet of the second
  # worker answers on its address of the node network, with any status.
  address="$(docker exec "${KIND_CLUSTER_NAME}-worker2" ip -o -4 addr show dev br-nodenet | awk '{print $4}' | cut -d/ -f1 | head -n 1)"
  [[ -n "${address}" ]] || fail "${KIND_CLUSTER_NAME}-worker2 has no address on br-nodenet"
  code="$(docker exec "${KIND_CLUSTER_NAME}-worker" curl -sk -o /dev/null -w '%{http_code}' --max-time 10 "https://${address}:10250/healthz" || true)"
  [[ "${code}" =~ ^[1-5][0-9][0-9]$ ]] ||
    fail "${KIND_CLUSTER_NAME}-worker does not reach ${KIND_CLUSTER_NAME}-worker2 at ${address} on the node network ${NODE_NETWORK}"
}

# README.md, section 3: Kata with a plain pod, before any other step uses it.
step_kata_check() {
  local kernel
  kh delete pod kata-check --ignore-not-found >/dev/null
  kh run kata-check --image=busybox:1.36 --restart=Never --overrides='{"spec":{"runtimeClassName":"kata-podvm"}}' -- sleep 3600 >/dev/null
  if ! CALL_LIMIT=150 kh wait --for=condition=Ready pod/kata-check --timeout=120s >/dev/null; then
    kh describe pod kata-check | tail -n 30 >&2 || true
    fail "the pod kata-check on the runtime class kata-podvm is not Ready after 120 s"
  fi
  kernel="$(kh exec kata-check -- uname -r)"
  [[ "${kernel}" == "${KATA_KERNEL_VERSION#v}" ]] ||
    fail "the guest of kata-check runs the kernel ${kernel} and not ${KATA_KERNEL_VERSION#v}: up.sh kata did not copy the guest kernel of section 1"
  CALL_LIMIT=120 kh delete pod kata-check --timeout=100s >/dev/null
  log "Kata: a pod on the runtime class kata-podvm runs the guest kernel ${kernel}"
}

# load_image IMAGE: the loop of README.md, section 3, for one image. It works
# with both image stores of Docker.
load_image() {
  local image="$1" node
  for node in $(kind get nodes --name "${KIND_CLUSTER_NAME}"); do
    # shellcheck disable=SC2016  # the inner shell expands its own arguments
    limited bash -c 'set -o pipefail; docker save --platform "$1" "$2" | docker exec -i "$3" ctr -n k8s.io images import --digests - >/dev/null' \
      _ "linux/${HOST_ARCH}" "${image}" "${node}" || fail "loading ${image} into ${node} failed"
  done
  log "loaded ${image}"
}

# README.md, section 3.
step_image_load() {
  local image count
  for image in "${NODE_IMAGE}" "${CONTROLLER_IMAGE}" "${PROVIDER_IMAGE}" "${PROFILES_IMAGE}"; do
    load_image "${image}"
  done
  count="$(docker exec "${KIND_CLUSTER_NAME}-worker" crictl images | grep -c -E 'podvm-node|nvke-controller|cluster-api-provider-podvm|cwe-profiles' || true)"
  [[ "${count}" -eq 4 ]] || fail "${KIND_CLUSTER_NAME}-worker has ${count} of the four images"
}

# The node image README, "A second Kubernetes version", and scenario 7 of
# SCENARIOS.md up to its load: a base image from kindest/node of that version,
# the node image on it, and the node image in each kind node. The files of
# prepare-capd-bundles.sh are those of the step base-image. The image names
# are those of the two pages, and the specs of controller/test/e2e name the
# node image in the same way, in PodVMNodeImage of internal/nvke. The upgrade
# itself is a spec there, so this step does no part of scenario 7 after the
# load.
step_upgrade_image() {
  local bundles="${WORK_DIR}/podvm-bundles" kubelet free
  local base="cwe-capd-kindest-node:v${UPGRADE_VERSION}" image="podvm-node:v${UPGRADE_VERSION}"
  (cd "${CONTROLLER_ROOT}" && run_logged upgrade-image-build.log env \
    CAPD_KINDEST_NODE_TAG="v${UPGRADE_VERSION}" \
    CAPD_KINDEST_NODE_IMAGE="${base}" \
    CAPD_SPIRE_ATTESTATION_METHOD=joinToken \
    CAPD_NODE_AGENT_LOCAL_BUILD=true \
    SPIRE_AGENT_BUNDLE_PATH="${bundles}/spire-agent.tgz" \
    CAPD_CNI_CHARTS_DEB_PATH="${bundles}/nvke-cni-ovn-charts-2.4.2_2.4.2_${HOST_ARCH}.deb" \
    CAPD_CNI_IMAGES_DEB_PATH="${bundles}/nvke-cni-ovn-images-2.4.2_2.4.2_${HOST_ARCH}.deb" \
    CAPD_HELM_DEB_PATH="${bundles}/nke-e2e-helm.deb" \
    bash hack/capd-kindest-node/build-image.sh)
  run_logged upgrade-image-build.log env BASE_IMAGE="${base}" IMAGE="${image}" \
    cluster-api-provider-podvm/node-image/build-image.sh
  # Not on the pages. A tag of kindest/node that carries another version
  # would show late, as an upgrade that does not end.
  kubelet="$(limited docker run --rm --entrypoint kubelet "${image}" --version 2>&1 | tail -n 1)"
  [[ "${kubelet}" == "Kubernetes v${UPGRADE_VERSION}" ]] ||
    fail "the kubelet of ${image} reports '${kubelet}' and not Kubernetes v${UPGRADE_VERSION}"
  load_image "${image}"
  docker exec "${KIND_CLUSTER_NAME}-worker" crictl images | grep -E 'podvm-node' | grep -q -F "v${UPGRADE_VERSION}" ||
    fail "${KIND_CLUSTER_NAME}-worker does not have ${image}"
  # A second node image takes 14 to 16 G in the four kind nodes.
  free="$(docker exec "${KIND_CLUSTER_NAME}-worker" df -BG --output=avail /var | tail -n 1 | tr -d ' ')"
  log "the node image of Kubernetes ${UPGRADE_VERSION} is in each kind node; ${free} of disk free in ${KIND_CLUSTER_NAME}-worker"
}

# README.md, section 4.
step_cluster_api() {
  local capi_version
  capi_version="$(make --no-print-directory print-CAPI_VERSION)"
  (
    [[ -z "${CLUSTERCTL_GITHUB_TOKEN}" ]] || export GITHUB_TOKEN="${CLUSTERCTL_GITHUB_TOKEN}"
    run_logged clusterctl-init.log clusterctl init --kubeconfig-context "kind-${KIND_CLUSTER_NAME}" \
      --core "cluster-api:${capi_version}" --bootstrap "kubeadm:${capi_version}" \
      --control-plane "kubeadm:${capi_version}" --wait-providers
  )
  kh apply -k cluster-api-provider-podvm/config/default >/dev/null
  CALL_LIMIT=200 kh -n podvm-system rollout status deployment/podvm-controller-manager --timeout=180s >/dev/null ||
    fail "the provider podvm-controller-manager did not roll out in 180 s"
}

# README.md, section 5.
step_capnico_sim() {
  local module_dir
  kubectl config use-context "kind-${KIND_CLUSTER_NAME}" >/dev/null
  if [[ -z "${CAPNICO_SOURCE_DIR:-}" ]]; then
    module_dir="$(go mod download -json github.com/dsx-ai-factory/cluster-api-provider-nico | jq -er '.Dir')" ||
      fail "cannot read the directory of the CAPNICo module"
    CAPNICO_SOURCE_DIR="${WORK_DIR}/capnico-source"
    mkdir -p "${CAPNICO_SOURCE_DIR}"
    cp -R "${module_dir}/." "${CAPNICO_SOURCE_DIR}/"
    chmod -R u+w "${CAPNICO_SOURCE_DIR}"
  fi
  [[ -f "${CAPNICO_SOURCE_DIR}/chart/Chart.yaml" ]] ||
    fail "CAPNICO_SOURCE_DIR is ${CAPNICO_SOURCE_DIR}, which is not a copy of the CAPNICo module"
  run_logged capnico-install.log env CAPNICO_SOURCE_DIR="${CAPNICO_SOURCE_DIR}" \
    CAPNICO_STAGED_CHART_DIR="${WORK_DIR}/capnico-chart" KIND_CLUSTER_NAME="${KIND_CLUSTER_NAME}" \
    bash controller/hack/nico-provider/install-capnico.sh
  wait_for "the manager of CAPNICo runs" 5 pods_run capnico-system
  SIM_OWNED=true
  run_logged nico-sim-start.log "${UP}" sim
  # CAPNICo asks the simulator from a pod, and up.sh sim from this host.
  run_logged nico-sim-start.log "${UP}" sim-probe
}

releases_deployed() {
  local list missing="" release
  list="$(helm --kube-context "kind-${KIND_CLUSTER_NAME}" list --all-namespaces --output json 2>/dev/null)" || return 1
  for release in postgresql spire-crds temporal spire nvke-controller; do
    jq -e --arg name "${release}" 'any(.[]; .name == $name and .status == "deployed")' <<<"${list}" >/dev/null ||
      missing+=" ${release}"
  done
  WAIT_STATE="releases that are not deployed:${missing:- none}"
  [[ -z "${missing}" ]]
}

# README.md, section 6.
step_management_plane() {
  local settings
  settings="$("${UP}" env)" || fail "up.sh env gave no settings"
  eval "${settings}"
  run_logged deploy-stack.log controller/hack/ci/deploy-stack.sh "${CONTROLLER_IMAGE}"
  wait_for "the five releases of the management plane are deployed" 5 releases_deployed
  CALL_LIMIT=200 kh -n nvke-controller rollout status deployment/nvke-controller --timeout=180s >/dev/null ||
    fail "the NVKE controller did not roll out in 180 s"
  kh get clusterrole nvke-controller-podvm >/dev/null || fail "the ClusterRole nvke-controller-podvm is not there"
  # With nvkeOIDCAuth the kubeconfig Secret of a tenant cluster names the
  # SPIRE exec-auth plugin. The three Cluster API controllers and the provider
  # read that Secret, so each of their Deployments gets the plugin and the
  # workload API of SPIRE. It comes after SPIRE: the patch mounts the CSI
  # driver of SPIRE, and the script waits for a Deployment only when that
  # driver is registered.
  run_logged exec-auth.log controller/hack/apply-capi-spiffe-exec-auth.sh --kubeconfig "${KUBECONFIG}"
}

# kubectl takes a free local port and says which. A later start, after the
# port forward ended, takes the same port, because the site of nvkectl has it.

api_answers() {
  local code
  new_token || { WAIT_STATE="the host cluster gives no token yet"; return 1; }
  code="$(api -o /dev/null -w '%{http_code}' "${API}/api/clusters" 2>/dev/null)" || true
  WAIT_STATE="the API answers ${code:-nothing}"
  [[ "${code}" == 200 ]] && nv get clusters >/dev/null 2>&1
}

# README.md, section 7, up to nvkectl config set-site, and SCENARIOS.md, "Before
# the first scenario".
step_api_access() {
  start_port_forward
  kubectl config view --raw --minify --context "kind-${KIND_CLUSTER_NAME}" >"${PRIVATE_DIR}/podvm.kubeconfig"
  nv config set-site --name podvm --url "${API}" --kubeconfig "${PRIVATE_DIR}/podvm.kubeconfig" >/dev/null
  wait_for "the API answers 200 with a token, and nvkectl lists the clusters" 2 api_answers
  log "the API of NVKE is on ${API}"
}

cluster_has_status() {
  local out
  out="$(nv get clusters "${CLUSTER}" 2>&1)" || true
  WAIT_STATE="$(tail -n 1 <<<"${out}" | tr -s ' ')"
  grep -q "$1" <<<"${out}"
}

# cluster_nodes_ready CONTROL_PLANE WORKERS: that many nodes, each Ready, and no other node.
cluster_nodes_ready() {
  local list control_plane workers total
  list="$(kc get nodes --no-headers 2>/dev/null)" || { WAIT_STATE="the API of the cluster gives no node list"; return 1; }
  total="$(grep -c . <<<"${list}" || true)"
  control_plane="$(awk '$2 == "Ready" && $3 ~ /control-plane/' <<<"${list}" | wc -l)"
  workers="$(awk '$2 == "Ready" && $3 !~ /control-plane/' <<<"${list}" | wc -l)"
  WAIT_STATE="${total} nodes, Ready: ${control_plane} control plane and ${workers} worker"
  [[ "${control_plane}" -eq "$1" && "${workers}" -eq "$2" && "${total}" -eq $(($1 + $2)) ]]
}

# SCENARIOS.md, scenario 1: one request makes the cluster.
step_scenario_1() {
  local address kind_workers
  fresh_token
  nv create cluster -f cli/examples/podvm-cluster.yaml
  wait_for "the cluster has the status Provisioned" 10 cluster_has_status Provisioned
  nv get kubeconfig "${CLUSTER}" --output-file "${CLUSTER_KUBECONFIG}" >/dev/null
  # The context names its namespace, as the context of the kind cluster does:
  # a kubectl with no -n then takes default wherever it runs.
  kc config set-context --current --namespace=default >/dev/null
  wait_for "three control plane nodes and one worker are Ready" 10 cluster_nodes_ready 3 1
  address="$(kh -n "${POD_NAMESPACE}" get service "${CLUSTER}-control-plane" -o jsonpath='{.status.loadBalancer.ingress[0].ip}')"
  [[ "${address}" == "${CLUSTER_ENDPOINT}" ]] ||
    fail "the Service ${CLUSTER}-control-plane has the external address ${address:-none} and not ${CLUSTER_ENDPOINT}"
  kind_workers="$(kh -n "${POD_NAMESPACE}" get pods -o jsonpath='{range .items[*]}{.spec.nodeName}{"\n"}{end}' | sort -u | grep -c .)"
  [[ "${kind_workers}" -eq 3 ]] || fail "the three control plane pods run on ${kind_workers} kind workers and not on three"
  kc get nodes -o wide
}

# SCENARIOS.md, scenario 2: pod traffic between the nodes.
step_scenario_2() {
  local pod ip ips ok=0 bad=0 count
  local -a pods
  kc apply -f - >/dev/null <<'EOF'
apiVersion: apps/v1
kind: DaemonSet
metadata: {name: web}
spec:
  selector: {matchLabels: {app: web}}
  template:
    metadata: {labels: {app: web}}
    spec:
      tolerations: [{operator: Exists}]
      containers:
        - name: web
          image: registry.k8s.io/e2e-test-images/agnhost:2.47
          args: [netexec, --http-port=8080]
---
apiVersion: v1
kind: Service
metadata: {name: web}
spec: {selector: {app: web}, ports: [{port: 8080}]}
EOF
  CALL_LIMIT=170 kc rollout status daemonset/web --timeout=150s >/dev/null ||
    fail "the DaemonSet web did not roll out in 150 s"
  mapfile -t pods < <(kc get pods -l app=web -o name)
  ips="$(kc get pods -l app=web -o jsonpath='{.items[*].status.podIP}')"
  count="${#pods[@]}"
  [[ "${count}" -eq 4 ]] || fail "the DaemonSet web has ${count} pods and not one on each of four nodes"
  for pod in "${pods[@]}"; do
    for ip in ${ips}; do
      if kc exec "${pod}" -- /agnhost connect "${ip}:8080" --timeout=3s; then ok=$((ok + 1)); else
        bad=$((bad + 1))
        log "${pod} to ${ip} FAILED"
      fi
    done
    if kc exec "${pod}" -- /agnhost connect web:8080 --timeout=3s; then ok=$((ok + 1)); else
      bad=$((bad + 1))
      log "${pod} to the Service FAILED"
    fi
  done
  [[ "${bad}" -eq 0 && "${ok}" -eq $((count * count + count)) ]] ||
    fail "pod traffic: ${ok} of $((count * count + count)) connections passed"
  log "pod traffic: ${ok} of ${ok} connections passed, $((count * count)) between pods and ${count} to the Service"
}

LOST_POD="" LOST_POD_UID="" LOST_POD_BOOT_ID=""
lost_pod_is_back() {
  local uid ready boot
  uid="$(kh -n "${POD_NAMESPACE}" get pod "${LOST_POD}" -o jsonpath='{.metadata.uid}' 2>/dev/null)" || true
  ready="$(kc get node "${LOST_POD}" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null)" || true
  boot="$(kc get node "${LOST_POD}" -o jsonpath='{.status.nodeInfo.bootID}' 2>/dev/null)" || true
  WAIT_STATE="new pod: $([[ -n "${uid}" && "${uid}" != "${LOST_POD_UID}" ]] && echo yes || echo no), node Ready: ${ready:-unknown}, new boot ID: $([[ -n "${boot}" && "${boot}" != "${LOST_POD_BOOT_ID}" ]] && echo yes || echo no)"
  [[ -n "${uid}" && "${uid}" != "${LOST_POD_UID}" && "${ready}" == True && -n "${boot}" && "${boot}" != "${LOST_POD_BOOT_ID}" ]]
}

node_address() { kc get node "$1" -o jsonpath='{.status.addresses[?(@.type=="InternalIP")].address}'; }

# SCENARIOS.md, scenario 3: a lost pod comes back. The watch of the page does
# not end, so a wait stands for it.
step_scenario_3() {
  local kind_worker address now
  local -a pods
  fresh_token
  mapfile -t pods < <(kh -n "${POD_NAMESPACE}" get pods -o name)
  [[ ${#pods[@]} -eq 3 ]] || fail "the namespace ${POD_NAMESPACE} has ${#pods[@]} pods and not three"
  LOST_POD="${pods[0]#pod/}"
  LOST_POD_UID="$(kh -n "${POD_NAMESPACE}" get pod "${LOST_POD}" -o jsonpath='{.metadata.uid}')"
  kind_worker="$(kh -n "${POD_NAMESPACE}" get pod "${LOST_POD}" -o jsonpath='{.spec.nodeName}')"
  LOST_POD_BOOT_ID="$(kc get node "${LOST_POD}" -o jsonpath='{.status.nodeInfo.bootID}')"
  address="$(node_address "${LOST_POD}")"
  log "deleting the pod ${LOST_POD} on ${kind_worker}, node address ${address}"
  CALL_LIMIT=150 kh -n "${POD_NAMESPACE}" delete pod "${LOST_POD}" --timeout=120s >/dev/null
  wait_for "a new pod ${LOST_POD} is there, and its node is Ready with another boot ID" 3 lost_pod_is_back
  now="$(kh -n "${POD_NAMESPACE}" get pod "${LOST_POD}" -o jsonpath='{.spec.nodeName}')"
  [[ "${now}" == "${kind_worker}" ]] || fail "the new pod ${LOST_POD} runs on ${now} and not on ${kind_worker}"
  now="$(node_address "${LOST_POD}")"
  [[ "${now}" == "${address}" ]] || fail "the node ${LOST_POD} has the address ${now} and not ${address}"
  wait_for "three control plane nodes and one worker are Ready" 5 cluster_nodes_ready 3 1
}

# workers_ready COUNT: the API of NVKE and the cluster both have that many
# workers, each ready.
workers_ready() {
  local list total ready
  list="$(nodes 2>/dev/null)" || { WAIT_STATE="the API of NVKE gives no node list"; return 1; }
  total="$(awk -F'\t' '$4 == "false"' <<<"${list}" | wc -l)"
  ready="$(awk -F'\t' '$4 == "false" && $5 == "True"' <<<"${list}" | wc -l)"
  WAIT_STATE="NVKE has ${total} workers, ${ready} with True"
  [[ "${total}" -eq "$1" && "${ready}" -eq "$1" ]] || return 1
  cluster_nodes_ready 3 "$1"
}

worker_containers() {
  docker ps --quiet --filter "label=${WORKER_LABEL}" --filter "network=${NODE_NETWORK}" | wc -l
}

# SCENARIOS.md, scenario 8: workers from the simulator. Three steps, so that the
# exit code says which of the three failed.
step_scenario_8_add() {
  local id containers
  fresh_token
  id="$(nv get clusters "${CLUSTER}" -o json | jq -er '.[0].id')" || fail "nvkectl gave no ID for ${CLUSTER}"
  sed "s/^clusterID: .*/clusterID: ${id}/" cli/examples/podvm-nico-mock-nodepool.yaml | nv create nodepool -f -
  nv patch nodepool extra-workers --cluster "${CLUSTER}" --patch 'desiredNodeCount: 2'
  wait_for "three workers are ready" 5 workers_ready 3
  containers="$(worker_containers)"
  [[ "${containers}" -eq 3 ]] || fail "docker ps shows ${containers} worker containers and not one for each of three workers"
}

GONE_WORKER="" WORKERS_BEFORE=""
worker_is_replaced() {
  local list new
  list="$(nodes 2>/dev/null)" || { WAIT_STATE="the API of NVKE gives no node list"; return 1; }
  if awk -F'\t' -v name="${GONE_WORKER}" '$2 == name {found = 1} END {exit !found}' <<<"${list}"; then
    WAIT_STATE="NVKE still lists ${GONE_WORKER}"
    return 1
  fi
  if [[ -n "$(kc get node "${GONE_WORKER}" -o name 2>/dev/null)" ]]; then
    WAIT_STATE="the cluster still has the node ${GONE_WORKER}"
    return 1
  fi
  if [[ -n "$(docker ps --all --quiet --filter "label=${WORKER_NAME_LABEL}=${GONE_WORKER}")" ]]; then
    WAIT_STATE="the container of ${GONE_WORKER} is still there"
    return 1
  fi
  new="$(awk -F'\t' '$4 == "false" && $5 == "True" {print $2}' <<<"${list}" | sort | comm -13 <(printf '%s\n' "${WORKERS_BEFORE}") - | wc -l)"
  if [[ "${new}" -lt 1 ]]; then
    WAIT_STATE="${GONE_WORKER} is gone, and no new worker has True yet"
    return 1
  fi
  workers_ready 3
}

step_scenario_8_delete() {
  local list id code containers
  fresh_token
  list="$(nodes)"
  # The first worker of the list, as on the page.
  id="$(awk -F'\t' '$4 == "false" && !n++ {print $1}' <<<"${list}")"
  GONE_WORKER="$(awk -F'\t' '$4 == "false" && !n++ {print $2}' <<<"${list}")"
  WORKERS_BEFORE="$(awk -F'\t' '$4 == "false" {print $2}' <<<"${list}" | sort)"
  [[ -n "${id}" && -n "${GONE_WORKER}" ]] || fail "the node list of NVKE has no worker"
  log "deleting the worker ${GONE_WORKER}"
  code="$(api -o /dev/null -w '%{http_code}' -X DELETE "${API}/api/nodes/${id}")"
  [[ "${code}" == 202 ]] || fail "the delete of the worker ${GONE_WORKER} answered ${code} and not 202"
  wait_for "the worker ${GONE_WORKER} and its container are gone, and three workers are ready" 5 worker_is_replaced
  containers="$(worker_containers)"
  [[ "${containers}" -eq 3 ]] || fail "docker ps shows ${containers} worker containers and not one for each of three workers"
}

REBOOT_WORKER="" REBOOT_BOOT_ID="" REBOOT_SEEN_NOT_READY=no
worker_is_rebooted() {
  local ready boot
  ready="$(kc get node "${REBOOT_WORKER}" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null)" || true
  boot="$(kc get node "${REBOOT_WORKER}" -o jsonpath='{.status.nodeInfo.bootID}' 2>/dev/null)" || true
  [[ "${ready}" == True ]] || REBOOT_SEEN_NOT_READY=yes
  WAIT_STATE="node Ready: ${ready:-unknown}, new boot ID: $([[ -n "${boot}" && "${boot}" != "${REBOOT_BOOT_ID}" ]] && echo yes || echo no)"
  [[ "${ready}" == True && -n "${boot}" && "${boot}" != "${REBOOT_BOOT_ID}" ]]
}

step_scenario_8_reboot() {
  local list
  fresh_token
  list="$(nodes)"
  # The first worker of the list that is ready, as on the page.
  REBOOT_WORKER="$(awk -F'\t' '$4 == "false" && $5 == "True" && !n++ {print $2}' <<<"${list}")"
  [[ -n "${REBOOT_WORKER}" ]] || fail "the node list of NVKE has no worker that is ready"
  REBOOT_BOOT_ID="$(kc get node "${REBOOT_WORKER}" -o jsonpath='{.status.nodeInfo.bootID}')"
  [[ -n "${REBOOT_BOOT_ID}" ]] || fail "the node ${REBOOT_WORKER} has no boot ID"
  log "asking for a reboot of the worker ${REBOOT_WORKER}"
  kc label node "${REBOOT_WORKER}" nvke.nvidia.com/reboot=try-1 >/dev/null
  wait_for "the worker ${REBOOT_WORKER} is Ready with another boot ID" 2 worker_is_rebooted
  log "the worker ${REBOOT_WORKER} was seen as not Ready on the way: ${REBOOT_SEEN_NOT_READY}"
  wait_for "three workers are ready" 5 workers_ready 3
}

cluster_is_gone() {
  local clusters objects provider
  clusters="$(nv get clusters 2>/dev/null)" || { WAIT_STATE="nvkectl gives no cluster list"; return 1; }
  objects="$(kh -n "${POD_NAMESPACE}" get pods,pvc,service --no-headers 2>/dev/null | grep -c . || true)"
  provider="$(kh -n nvke-system get podvmclusters,podvmmachines --no-headers 2>/dev/null | grep -c . || true)"
  WAIT_STATE="cluster listed: $(grep -q -w "${CLUSTER}" <<<"${clusters}" && echo yes || echo no), ${objects} pods, claims and Services, ${provider} provider objects"
  ! grep -q -w "${CLUSTER}" <<<"${clusters}" && [[ "${objects}" -eq 0 && "${provider}" -eq 0 ]]
}

no_worker_container() {
  local containers
  containers="$(worker_containers)"
  WAIT_STATE="${containers} worker containers"
  [[ "${containers}" -eq 0 ]]
}

# SCENARIOS.md, scenario 10: delete the cluster, and nothing is left.
step_scenario_10() {
  fresh_token
  nv delete cluster "${CLUSTER}"
  wait_for "no cluster, no pod, no claim, no Service and no provider object is left" 5 cluster_is_gone
  wait_for "twelve volumes of the class podvm-block are Available again" 5 block_volumes_available 12
  wait_for "no worker container of the simulator is left" 5 no_worker_container
}

# ── The specs of controller/test/e2e ────────────────────────────────────────

host_kubectl() { timeout 60 kubectl --context "kind-${KIND_CLUSTER_NAME}" "$@"; }

# suite_progress: reads the output of Ginkgo and writes one line for each spec
# that ends, with the result and the name of the spec. No other line of that
# output reaches the job log: all of it is in the diagnostics, which pass the
# redaction first.
#
# The shell reads the lines itself. An awk in this place can hold them back:
# mawk, the awk of Ubuntu, reads a pipe in blocks, and each line then came at
# the end of the suite and not when its spec ended.
#
# Ginkgo writes a rule of 30 dashes before each spec, and then the name of
# the spec with its labels. So the line after a rule is the name, whatever
# the first words of the spec are. Three other things stand after a rule
# too, and are no name: the result of a spec with no output of its own, the
# letters of specs that the filter left out, and a node of the suite such as
# [AfterSuite].
suite_progress() {
  local line spec="" result after_rule=no
  while IFS= read -r line; do
    if [[ "${line}" == ------------------------------ ]]; then
      after_rule=yes
      continue
    fi
    if [[ "${after_rule}" == yes ]]; then
      after_rule=no
      [[ -z "${line}" || "${line}" =~ ^(•|S|P)\ \[ || "${line}" =~ ^[•SP]+$ || "${line}" == \[* ]] || spec="${line}"
    fi
    case "${line}" in
      "• ["* | "S ["* | "P ["*)
        # "• [51.024 seconds]" is a spec that passed. Each other result has
        # its name first, as in "S [SKIPPED] [0.017 seconds]".
        if [[ "${line}" =~ ^•\ \[([0-9.]+)\ seconds\]$ ]]; then
          log "spec passed in ${BASH_REMATCH[1]} s: ${spec}"
        elif [[ "${line}" =~ ^(•|S|P)\ \[(FAILED|PANICKED|TIMEDOUT|INTERRUPTED|ABORTED|SKIPPED|PENDING)\](\ \[([0-9.]+)\ seconds\])? ]]; then
          result="${BASH_REMATCH[2]}"
          [[ "${result}" != SKIPPED ]] || result=skipped
          log "spec ${result}${BASH_REMATCH[4]:+ in ${BASH_REMATCH[4]} s}: ${spec}"
        fi
        ;;
    esac
  done
}

# suite_spec_states: one line for each spec that the filter selected, with its
# state and its name, from the JSON report of Ginkgo. A spec that the filter
# left out is skipped with no message there, and is not in the list.
suite_spec_states() {
  jq -r '.[0].SpecReports[]?
    | select(.LeafNodeType == "It" and (.State != "skipped" or ((.Failure.Message // "") != "")))
    | [.State, (((.ContainerHierarchyTexts // []) + [.LeafNodeText]) | join(" "))] | @tsv' \
    "${SUITE_DIR}/report.json" 2>/dev/null
}

# suite_results: the count of each state, and each spec that did not pass.
suite_results() {
  local states state name
  states="$(suite_spec_states)"
  if [[ -z "${states}" ]]; then
    log "the specs left no report at ${SUITE_DIR}/report.json"
    return 0
  fi
  log "the specs: $(cut -f1 <<<"${states}" | sort | uniq -c | awk '{printf "%s%s %s", sep, $1, $2; sep = ", "}')"
  while IFS=$'\t' read -r state name; do
    [[ "${state}" == passed ]] || log "  ${state}: ${name}"
  done <<<"${states}"
}

# The specs of controller/test/e2e on the host cluster of this run, started as
# ci/nico-vms-e2e.sh starts them: the binary on this host, a config file with
# the kubeconfig and the context of the host cluster, the label filter, the
# JUnit report and the artifacts of the specs in the diagnostics, and then the
# check that no spec skipped at run time but in the two files that
# backend-e2e-lib.sh accepts. Four things differ from that script:
#   - -test.run. The binary also carries the unit tests of the package, which
#     the merge gate runs. They are no part of this lane.
#   - -ginkgo.fail-fast only in a leg that names it, or with
#     NKE_E2E_FAIL_FAST=true. A filter that selects one cluster needs none,
#     and a run that goes on after a spec failed shows each spec that fails.
#     A filter that selects more than one cluster needs it: the specs keep a
#     cluster after a failure, that cluster keeps the address of the control
#     plane Service and half of the volumes, and the next cluster would only
#     wait for both.
#   - A JSON report beside the JUnit report. The lines of this step and the
#     digest of a failure read it.
#   - The output goes to a file of the diagnostics, as that of each other
#     step, and the job log gets one line for each spec.
# The specs make their own cluster, with the address of the control plane
# Service of the example, so no other cluster may be there.
step_suite() {
  local minutes="${GINKGO_TIMEOUT%m}" rc=0 clusters failed runner
  local -a selection=("-ginkgo.label-filter=${LABEL_FILTER}")
  [[ "${FAIL_FAST}" != true ]] || selection+=(-ginkgo.fail-fast)
  clusters="$(host_kubectl get clusters.cluster.x-k8s.io -A --no-headers 2>/dev/null | grep -c . || true)"
  [[ "${clusters}" -eq 0 ]] ||
    fail "the host cluster has ${clusters} tenant cluster(s) before the specs start, and the specs need the address of its control plane Service"
  [[ -x "${E2E_BIN}" ]] || fail "no test binary at ${E2E_BIN}: the step suite-build makes it"
  mkdir -p "${SUITE_DIR}"
  jq -n --arg kubeconfig "${KUBECONFIG}" --arg context "kind-${KIND_CLUSTER_NAME}" \
    '{kube: {kubeconfig: $kubeconfig, context: $context}, lifecycle: {preserveOnFailure: true}}' >"${E2E_CONFIG}"
  printf '%s\n' "${SUITE_DIR}/e2e.log" >"${STATE_DIR}/step-log.txt"
  log "running the specs that match '${LABEL_FILTER}', Ginkgo timeout ${GINKGO_TIMEOUT}$([[ "${FAIL_FAST}" != true ]] || echo ", to the first failure"); their output is in ${SUITE_DIR}/e2e.log"
  # The inner shell writes its ID down and then becomes the test binary, so
  # that the tear down finds a binary that still runs after this script was
  # killed. The binary runs in the directory of its reports, where the specs
  # write tenant-diagnostics.json for a cluster that does not come up.
  #
  # NVKECTL_BIN is for an entry that makes its cluster through nvkectl: the
  # specs start the nvkectl that the step images built, which is the one of
  # the scenarios. With no such binary that entry skips, and the check after
  # the specs then fails the step. That nvkectl keeps its token cache in the
  # private directory, as the one of the scenarios does.
  #
  # The output of the binary goes to a file and not into a pipe, and the lines
  # of this step come from that file until the binary is gone. A program that
  # the binary started and left keeps each pipe of the binary open, so a
  # reader of a pipe would wait for that program and not for the binary. The
  # step then ends such a program.
  : >"${SUITE_DIR}/e2e.log"
  # The braces keep a binary that fails from the ERR trap of this script: the
  # exit code goes to the wait below.
  {
    # shellcheck disable=SC2016  # the inner shell expands its own arguments
    limited bash -c 'echo "$$" >"$1"; cd "$2"; shift 2; exec "$@"' _ "${SUITE_PID_FILE}" "${SUITE_DIR}" \
      env NVKE_CONTROLLER_RELEASES_DIR="${CONTROLLER_ROOT}/test/fixtures/fleet-releases" \
      NVKE_CONTROLLER_EXPECTED_VERSION="${CONTROLLER_BUILD_VERSION}" \
      NVKECTL_BIN="${NVKECTL_BIN}" \
      XDG_CACHE_HOME="${SUITE_CACHE_DIR}" \
      "${E2E_BIN}" \
      -test.run='^TestE2E$' \
      -test.v \
      -test.timeout="$((minutes + 5))m" \
      -e2e.config="${E2E_CONFIG}" \
      -ginkgo.v \
      -ginkgo.no-color \
      -ginkgo.fail-on-empty \
      -ginkgo.timeout="${GINKGO_TIMEOUT}" \
      "${selection[@]}" \
      "-ginkgo.junit-report=${SUITE_DIR}/junit.xml" \
      "-ginkgo.json-report=${SUITE_DIR}/report.json" \
      "-e2e.artifacts-dir=${SUITE_DIR}/artifacts" ||
      exit "$?"
  } >>"${SUITE_DIR}/e2e.log" 2>&1 &
  runner=$!
  tail -n +1 -f --pid="${runner}" "${SUITE_DIR}/e2e.log" 2>/dev/null | suite_progress >&3 ||
    log "WARNING: the lines of the specs could not be read; their output is in ${SUITE_DIR}/e2e.log"
  wait "${runner}" || rc=$?
  rm -f "${SUITE_PID_FILE}"
  stop_suite_children
  suite_results
  if ((rc != 0)); then
    failed="$(suite_spec_states | awk -F'\t' '$1 != "passed" && $1 != "skipped" {n++; if (n == 1) first = $2} END {if (n) printf "%s spec(s) did not pass, the first: %s", n, first}')"
    fail "the specs that match '${LABEL_FILTER}' failed with exit code ${rc}$(ended_by "${rc}"): ${failed:-the report names no spec that failed}"
  fi
  # The list of backend-e2e-lib.sh as it is: pod_cidr_test.go, whose spec is
  # for a cluster with two pod ranges, and oidc_test.go, whose first spec
  # skips in the brownfield entry while that cluster has no OIDC yet.
  e2e_assert_no_new_skips log "${SUITE_DIR}/e2e.log" ||
    fail "a spec skipped at run time that this lane expects to run; the line above names its file"
  e2e_wait_for_zero_tenant_clusters host_kubectl log ||
    fail "the specs passed and left a tenant cluster on the host cluster"
}

# ── The run ─────────────────────────────────────────────────────────────────

if [[ "${MODE}" == guest-key ]]; then
  guest_key
  exit 0
fi

mkdir -p "${STATE_DIR}" "${WORK_DIR}" "${PRIVATE_DIR}"
chmod 700 "${PRIVATE_DIR}"
echo "$$" >"${RUN_PID_FILE}"
rm -f "${DIAGNOSTICS_MARKER}" "${DIAGNOSTICS_COLLECTED}" "${STATE_DIR}/step-times.tsv" "${STATE_DIR}/failure.txt"
RUN_DEADLINE=$((SECONDS + RUN_LIMIT_MINUTES * 60))
log "run ${RUN_ID}, leg ${LEG}: scenarios ${SCENARIOS}, specs $([[ "${SUITE}" == true ]] && echo "'${LABEL_FILTER}'" || echo none)${UPGRADE_VERSION:+, a node image of Kubernetes ${UPGRADE_VERSION}}, limit ${RUN_LIMIT_MINUTES} min, diagnostics in ${STATE_DIR}, work files in ${WORK_DIR}"
start_state_monitor

# The limits are those of the plan of the lane, section 3: about four times
# the time that each step took on amd64. The two guest builds stand for the
# guest files from an artifact there, and have limits of their own.
run_step machine-check 5 step_machine_check
if [[ "${SUITE}" == true ]]; then
  run_step suite-build 10 step_suite_build
fi
run_step guest-kernel 15 step_guest_kernel
run_step guest-image 15 step_guest_image
if [[ "${HOST_ARCH}" == arm64 ]]; then
  run_step kata-deploy-image 5 step_kata_deploy_image
fi
run_step base-image 10 step_base_image
run_step images 8 step_images
run_step host-cluster 15 step_host_cluster
run_step kata-check 3 step_kata_check
run_step image-load 10 step_image_load
if [[ -n "${UPGRADE_VERSION}" ]]; then
  # Two image builds and one load, which took 208 s and 433 s in the two
  # runs of the scenarios page. A runner has no build cache, so the limit is
  # wide.
  run_step upgrade-image 15 step_upgrade_image
fi
run_step cluster-api 5 step_cluster_api
run_step capnico-sim 6 step_capnico_sim
run_step management-plane 12 step_management_plane
run_step api-access 1 step_api_access
if wants 1; then run_step scenario-1 15 step_scenario_1; fi
if wants 2; then run_step scenario-2 3 step_scenario_2; fi
if wants 3; then run_step scenario-3 5 step_scenario_3; fi
if wants 8; then
  run_step scenario-8-add 5 step_scenario_8_add
  run_step scenario-8-delete 5 step_scenario_8_delete
  run_step scenario-8-reboot 5 step_scenario_8_reboot
fi
if wants 10; then run_step scenario-10 5 step_scenario_10; fi
# The Ginkgo timeout, 5 minutes more for the timeout of go test behind it, 5
# for the wait until no tenant cluster is left, and 2 for the rest.
if [[ "${SUITE}" == true ]]; then
  run_step suite "$((${GINKGO_TIMEOUT%m} + 12))" step_suite
fi
log "each step passed"
