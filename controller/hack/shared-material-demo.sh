#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# The shared-material relay demo: a sealed CAPD cluster whose control-plane
# nodes get the cluster's CA and service-account keys from the relay, with no
# kubeadm-certs Secret. See usage() below, or run with --help.

set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"

usage() {
  cat <<'EOF'
shared-material-demo.sh [--setup | --reuse]

Runs the shared-material relay demo against the local Tilt environment. Each
step prints the command it runs, then that command's output.

  1. --setup deletes the demo clusters and waits until they are gone. Run it
     before every take and as the last step.
  2. Create a cluster with 3 control-plane nodes and 1 worker. The request
     omits sharedMaterialMode, so the cluster takes the site default, sealed.
  3. On the tenant cluster, kubeadm-certs in kube-system is NotFound.
  4. Every control-plane node has the same ca.crt SHA-256 fingerprint.
  5. The node agents' audit lines for the relay requests: request name and
     result, no payload. The agent's journal and log files hold no private
     key.
  6. A create with sharedMaterialMode legacy returns 400, and no cluster is
     created.

Options:

  --setup   Delete DEMO_CLUSTER and DEMO_LEGACY_CLUSTER, wait until both are
            gone, and exit.
  --reuse   Skip step 2 and use the provisioned sealed cluster DEMO_CLUSTER.
            Step 3 proves most on a cluster under two hours old: a
            kubeadm-certs Secret expires two hours after kubeadm uploads it.
  -h, --help

The script exits 1 when a check fails and 2 when it cannot run.

Environment:

  KUBE_CONTEXT              management cluster context (default kind-controller-capi)
  NKE_HTTP_URL              NVKE API (default http://127.0.0.1:${NVKE_CONTROLLER_HTTP_PORT},
                            Tilt's port-forward)
  NVKE_CONTROLLER_HTTP_PORT default 8080
  DEMO_CLUSTER              default relay-demo
  DEMO_LEGACY_CLUSTER       default relay-demo-legacy
  KUBERNETES_VERSION        default 1.36.3
  CNI_PLUGIN                default ovn-kubernetes
  CAPD_KINDEST_NODE_IMAGE   default cwe-capd-kindest-node:local
  BUNDLE_SERVER_URL         bundle server the node agents use (default
                            NKE_E2E_BUNDLE_SERVER_URL; empty keeps the image's)
  NKE_TOKEN_TTL             API token lifetime (default 2h)
  CONTROL_PLANE_VIP         default: the first unused address in DEFAULT_VIP_RANGE
  DEFAULT_VIP_RANGE         default 172.31.1.0/24
  FIRST_CONTROL_PLANE_VIP   default 172.31.1.1
  BGP_CONTAINERS_CONTAINER_NAME
                            default bgp-containers
  ALLOW_CONTROL_PLANE_WITHOUT_VIP
                            true sends no controlPlaneVIP; the controller must
                            allow that too (default false)
  READY_TIMEOUT_SECONDS     default 3600
  DELETE_TIMEOUT_SECONDS    default 1200
  POLL_SECONDS              default 10

Requires curl, jq, docker and kubectl. Run it from the repository root. The
API token comes from controller/hack/nvke-token.sh, which prints nothing when
authentication is off.
EOF
}

KUBE_CONTEXT="${KUBE_CONTEXT:-kind-controller-capi}"
# A creation can outlast nvke-token.sh's default 30m token, so ask for longer.
NKE_TOKEN_TTL="${NKE_TOKEN_TTL:-2h}"
NVKE_CONTROLLER_HTTP_PORT="${NVKE_CONTROLLER_HTTP_PORT:-8080}"
NKE_HTTP_URL="${NKE_HTTP_URL:-http://127.0.0.1:${NVKE_CONTROLLER_HTTP_PORT}}"
API="${NKE_HTTP_URL%/}/api"
DEMO_CLUSTER="${DEMO_CLUSTER:-relay-demo}"
DEMO_LEGACY_CLUSTER="${DEMO_LEGACY_CLUSTER:-relay-demo-legacy}"
KUBERNETES_VERSION="${KUBERNETES_VERSION:-1.36.3}"
CNI_PLUGIN="${CNI_PLUGIN:-ovn-kubernetes}"
CAPD_KINDEST_NODE_IMAGE="${CAPD_KINDEST_NODE_IMAGE:-cwe-capd-kindest-node:local}"
BUNDLE_SERVER_URL="${BUNDLE_SERVER_URL:-${NKE_E2E_BUNDLE_SERVER_URL:-}}"
BUNDLE_SERVER_URL="${BUNDLE_SERVER_URL%/}"
CONTROL_PLANE_VIP="${CONTROL_PLANE_VIP:-}"
DEFAULT_VIP_RANGE="${DEFAULT_VIP_RANGE:-172.31.1.0/24}"
FIRST_CONTROL_PLANE_VIP="${FIRST_CONTROL_PLANE_VIP:-172.31.1.1}"
ALLOW_CONTROL_PLANE_WITHOUT_VIP="${ALLOW_CONTROL_PLANE_WITHOUT_VIP:-false}"
BGP_CONTAINERS_CONTAINER_NAME="${BGP_CONTAINERS_CONTAINER_NAME:-bgp-containers}"
READY_TIMEOUT_SECONDS="${READY_TIMEOUT_SECONDS:-3600}"
DELETE_TIMEOUT_SECONDS="${DELETE_TIMEOUT_SECONDS:-1200}"
POLL_SECONDS="${POLL_SECONDS:-10}"

CONTROL_PLANE_COUNT=3
WORKER_COUNT=1
# kubeadm's admin.conf names its context after clusterName, which NVKE renders
# as "kubernetes".
TENANT_CONTEXT="kubernetes-admin@kubernetes"
AGENT_UNIT="nvke-agent.service"
AGENT_AUDIT_LOG="/var/log/nvke-agent-audit.log"
AGENT_SCRIPT_LOG="/var/log/nvke-execute-scripts.log"
RELAY_METHODS="BeginSharedMaterialReceive|ExportSharedMaterial|InstallSharedMaterial|GetKubeadmJoinCommand"

die() { echo "FATAL: $*" >&2; exit 2; }

MODE="run"
while [[ $# -gt 0 ]]; do
  case "$1" in
    --setup) MODE="setup"; shift ;;
    --reuse) MODE="reuse"; shift ;;
    -h|--help) usage; exit 0 ;;
    *) echo "unknown argument: $1" >&2; usage >&2; exit 2 ;;
  esac
done

need() { command -v "$1" >/dev/null 2>&1 || die "$1 not found on PATH"; }
need curl
need jq
need docker
need kubectl

curl -s -o /dev/null --max-time 5 "${API}/version" \
  || die "no NVKE API on ${NKE_HTTP_URL}; run tilt up, or kubectl --context ${KUBE_CONTEXT} -n nvke-controller port-forward deployment/nvke-controller ${NVKE_CONTROLLER_HTTP_PORT}:8080, or set NKE_HTTP_URL"

TOKEN_CMD="KUBE_CONTEXT=${KUBE_CONTEXT} NKE_TOKEN_TTL=${NKE_TOKEN_TTL} controller/hack/nvke-token.sh"
printf '$ %s\n' "TOKEN=\"\$(${TOKEN_CMD})\""
TOKEN="$(cd "${REPO_ROOT}" && bash -c "${TOKEN_CMD}")" || die "controller/hack/nvke-token.sh failed"
export TOKEN
# The commands on screen name $TOKEN, never its value.
AUTH=""
# shellcheck disable=SC2016 # the shell that runs each command expands $TOKEN
[[ -n "${TOKEN}" ]] && AUTH='-H "Authorization: Bearer $TOKEN" '

WORK_DIR="$(mktemp -d /tmp/relay-demo.XXXXXX)" || die "mktemp failed"
trap 'rm -rf "${WORK_DIR}"' EXIT

# --- helpers --------------------------------------------------------------

# run prints a command line, runs that same line with bash, and prints its
# output. OUT keeps the output for the checks. Only $TOKEN is left for the
# shell to expand.
OUT=""
run() {
  printf '\n$ %s\n' "$1"
  OUT="$(bash -o pipefail -c "$1" 2>&1)"
  local rc=$?
  [[ -n "${OUT}" ]] && printf '%s\n' "${OUT}"
  return "${rc}"
}

# quiet runs a command line without printing it or its errors. The wait loops
# use it, so a wait prints nothing.
quiet() { bash -o pipefail -c "$1" 2>/dev/null; }

step() { printf '\n== %s\n' "$*"; }

elapsed() { printf '%dm%02ds' $(( $1 / 60 )) $(( $1 % 60 )); }

ROWS=()
failures=0
check() {
  local name="$1" ok="$2" detail="${3:-}" result="PASS"
  if [[ "${ok}" != "true" ]]; then
    result="FAIL"
    failures=$(( failures + 1 ))
  fi
  echo "${result}: ${name}${detail:+ (${detail})}"
  ROWS+=("$(printf '%-6s %s' "${result}" "${name}")")
}

cluster_ids() {
  quiet "curl -sS --fail-with-body ${AUTH}'${API}/clusters?name=$1' | jq -r '.clusters[].id'"
}

# --- setup ----------------------------------------------------------------

delete_cluster() {
  local name="$1" id code deadline started status
  run "curl -sS --fail-with-body ${AUTH}'${API}/clusters?name=${name}' | jq -r '.clusters[].id'" \
    || die "could not list clusters named ${name}"
  for id in ${OUT}; do
    run "curl -sS -o /dev/null -w '%{http_code}\n' -X DELETE ${AUTH}${API}/clusters/${id}"
    code="${OUT##*$'\n'}"
    [[ "${code}" == "202" || "${code}" == "404" ]] || die "deleting cluster ${name} returned HTTP ${code}"
    printf '\n$ %s\n' "curl -sS -o /dev/null -w '%{http_code}\n' ${AUTH}${API}/clusters/${id}   # until 404"
    started=${SECONDS}
    deadline=$(( SECONDS + DELETE_TIMEOUT_SECONDS ))
    while :; do
      code="$(quiet "curl -sS -o /dev/null -w '%{http_code}' ${AUTH}${API}/clusters/${id}")"
      [[ "${code}" == "404" ]] && break
      status="$(quiet "curl -sS --fail-with-body ${AUTH}${API}/clusters/${id} | jq -r '.conditions.deleting.status + \": \" + .conditions.deleting.message'")"
      [[ "${status}" == False:* ]] && die "deleting cluster ${name} failed: ${status#False: }"
      (( SECONDS < deadline )) || die "cluster ${name} still exists after ${DELETE_TIMEOUT_SECONDS}s: ${status}"
      sleep "${POLL_SECONDS}"
    done
    echo "404 after $(elapsed $(( SECONDS - started )))"
  done
}

if [[ "${MODE}" == "setup" ]]; then
  step "1. Delete the demo clusters"
  delete_cluster "${DEMO_CLUSTER}"
  delete_cluster "${DEMO_LEGACY_CLUSTER}"
  echo
  echo "No demo clusters remain."
  exit 0
fi

# --- 2. create a sealed cluster -------------------------------------------

SEALED_BODY="${WORK_DIR}/sealed.json"
LEGACY_BODY="${WORK_DIR}/legacy.json"

write_sealed_body() {
  local vip_field=""
  if [[ -z "${CONTROL_PLANE_VIP}" && "${ALLOW_CONTROL_PLANE_WITHOUT_VIP}" != "true" ]]; then
    docker ps --format '{{.Names}}' | grep -qx "${BGP_CONTAINERS_CONTAINER_NAME}" \
      || die "3 control-plane nodes need a controlPlaneVIP: start ${BGP_CONTAINERS_CONTAINER_NAME}, set CONTROL_PLANE_VIP, or set ALLOW_CONTROL_PLANE_WITHOUT_VIP=true"
    # shellcheck disable=SC1091 # resolved from this script's directory
    source "${SCRIPT_DIR}/control-plane-vip.sh"
    local clusters
    clusters="$(quiet "curl -sS --fail-with-body ${AUTH}${API}/clusters")" || die "could not list clusters"
    CONTROL_PLANE_VIP="$(first_available_control_plane_vip "${DEFAULT_VIP_RANGE}" "${clusters}" "${FIRST_CONTROL_PLANE_VIP}")" \
      || die "no control-plane VIP available"
  fi
  [[ -n "${CONTROL_PLANE_VIP}" ]] && vip_field="\"controlPlaneVIP\": \"${CONTROL_PLANE_VIP}\","

  # The machine template matches hack/create-capd-cluster.sh. No
  # sharedMaterialMode: the site default is sealed.
  local machine_template
  machine_template=$(cat <<EOF
{
  "machineTemplate": {
    "apiVersion": "infrastructure.cluster.x-k8s.io/v1beta2",
    "kind": "DockerMachineTemplate",
    "spec": {
      "template": {
        "spec": {
          "customImage": "${CAPD_KINDEST_NODE_IMAGE}",
          "extraMounts": [
            {"containerPath": "/var/run/docker.sock", "hostPath": "/var/run/docker.sock"}
          ]
        }
      }
    }
  },
  "preKubeadmCommands": [
    "mkdir -p /run/cluster-api",
    "echo success > /run/cluster-api/bootstrap-success.complete"
  ]
}
EOF
)
  # A jq program, not JSON input, so both pools take the machine template from $infra.
  local program
  program=$(cat <<EOF
{
  "name": "${DEMO_CLUSTER}",
  "controlPlaneKubernetesVersion": "${KUBERNETES_VERSION}",
  "cniPlugin": "${CNI_PLUGIN}",
  "etcdEncrypted": false,
  ${vip_field}
  "controlPlaneConfig": {
    "desiredCount": ${CONTROL_PLANE_COUNT},
    "systemReservedMemory": "1Gi",
    "infra": \$infra
  },
  "infra": {
    "cluster": {
      "apiVersion": "infrastructure.cluster.x-k8s.io/v1beta2",
      "kind": "DockerCluster",
      "metadata": {"name": "${DEMO_CLUSTER}"},
      "spec": {}
    }
  },
  "nodePools": [
    {
      "name": "worker",
      "nodeNamePrefix": "w",
      "systemReservedMemory": "1Gi",
      "desiredNodeCount": ${WORKER_COUNT},
      "controlPlane": false,
      "autoProvisionDisabled": false,
      "autoModeDisabled": false,
      "recycleBudget": 0,
      "infra": \$infra
    }
  ]
}
EOF
)
  # Cloud-init replaces the agent arguments baked into the node image, so an
  # environment the e2e harness set up loses its bundle server. Put it back the
  # way test/e2e/internal/nvke/request.go does.
  if [[ -n "${BUNDLE_SERVER_URL}" ]]; then
    local restore
    # shellcheck disable=SC2016 # expanded by the node's shell, not this one
    restore='agent_env=/etc/default/nvke-agent; sed_url=$(printf "%s" "$1" | sed "s/[\\\\&|]/\\\\&/g"); sed -E -i.bak "/^AGENT_ARGS=/ { s/ --(bundle-server-url|index-file-url)(=[^ \" ]+| [^ \" ]+)//g; s/^AGENT_ARGS=\"--disable-mlx5-rescan ?/AGENT_ARGS=\"/; s/ --disable-mlx5-rescan//g; s|\"$| --disable-mlx5-rescan --bundle-server-url ${sed_url}/ --index-file-url ${sed_url}/index.json\"|; }" "$agent_env"; rm -f "$agent_env.bak"; systemctl restart nvke-agent.service'
    machine_template=$(jq --arg c "sh -ec '${restore}' -- '${BUNDLE_SERVER_URL}'" \
      '.preKubeadmCommands = [$c] + .preKubeadmCommands' <<<"${machine_template}") \
      || die "could not add the bundle server to the machine template"
  fi
  jq -n --argjson infra "${machine_template}" "${program}" >"${SEALED_BODY}" \
    || die "could not write ${SEALED_BODY}"
}

wait_ready() {
  local id="$1" started=${SECONDS} deadline=$(( SECONDS + READY_TIMEOUT_SECONDS ))
  local cluster provisioned provisioning message ready_nodes
  local total=$(( CONTROL_PLANE_COUNT + WORKER_COUNT ))
  printf '\n$ %s\n' "curl -sS ${AUTH}${API}/clusters/${id} | jq -r .conditions.provisioned.status   # until True"
  printf '$ %s\n' "curl -sS ${AUTH}'${API}/nodes?clusterID=${id}' | jq '[.nodes[] | select(.conditions.provisioned.status == \"True\")] | length'   # until ${total}"
  while :; do
    cluster="$(quiet "curl -sS --fail-with-body ${AUTH}${API}/clusters/${id}")"
    provisioned="$(jq -r '.conditions.provisioned.status // empty' <<<"${cluster}" 2>/dev/null)"
    provisioning="$(jq -r '.conditions.provisioning.status // empty' <<<"${cluster}" 2>/dev/null)"
    message="$(jq -r '.conditions.provisioning.message // empty' <<<"${cluster}" 2>/dev/null)"
    [[ "${provisioning}" == "False" && "${provisioned}" != "True" ]] \
      && die "provisioning ${DEMO_CLUSTER} failed: ${message}"
    if [[ "${provisioned}" == "True" ]]; then
      ready_nodes="$(quiet "curl -sS --fail-with-body ${AUTH}'${API}/nodes?clusterID=${id}' | jq '[.nodes[] | select(.conditions.provisioned.status == \"True\")] | length'")"
      if [[ "${ready_nodes}" == "${total}" ]]; then
        echo "True"
        echo "${total}"
        echo "ready after $(elapsed $(( SECONDS - started )))"
        return 0
      fi
    fi
    (( SECONDS < deadline )) \
      || die "${DEMO_CLUSTER} not ready after ${READY_TIMEOUT_SECONDS}s: provisioned=${provisioned:-?} nodes=${ready_nodes:-?}/${total}: ${message}"
    sleep "${POLL_SECONDS}"
  done
}

CLUSTER_ID=""
if [[ "${MODE}" == "reuse" ]]; then
  step "2. Reuse the sealed cluster ${DEMO_CLUSTER}"
  ids="$(cluster_ids "${DEMO_CLUSTER}")" || die "could not list clusters"
  [[ -n "${ids}" && "${ids}" != *$'\n'* ]] || die "expected one cluster named ${DEMO_CLUSTER}, found: ${ids:-none}"
  CLUSTER_ID="${ids}"
  run "curl -sS --fail-with-body ${AUTH}${API}/clusters/${CLUSTER_ID} | jq '{id, name, sharedMaterialMode, provisioned: .conditions.provisioned.status}'" \
    || die "could not read cluster ${DEMO_CLUSTER}"
  [[ "$(jq -r .provisioned <<<"${OUT}")" == "True" ]] \
    || die "${DEMO_CLUSTER} is not provisioned; wait, or run --setup and start again"
  [[ "$(jq -r .sharedMaterialMode <<<"${OUT}")" == "sealed" ]] \
    || die "${DEMO_CLUSTER} is not sealed; run --setup and start again"
else
  step "2. Create a cluster with ${CONTROL_PLANE_COUNT} control-plane nodes and ${WORKER_COUNT} worker"
  [[ -z "$(cluster_ids "${DEMO_CLUSTER}")" ]] \
    || die "${DEMO_CLUSTER} exists; run --setup first, or pass --reuse"
  write_sealed_body
  run "jq '{name, sharedMaterialMode, controlPlaneVIP, controlPlane: .controlPlaneConfig.desiredCount, workers: .nodePools[0].desiredNodeCount}' ${SEALED_BODY}"
  run "curl -sS --fail-with-body -o ${WORK_DIR}/created.json ${AUTH}-H 'Content-Type: application/json' --data @${SEALED_BODY} ${API}/clusters" \
    || { cat "${WORK_DIR}/created.json" 2>/dev/null; echo; die "create failed"; }
  run "jq '{id, name, sharedMaterialMode}' ${WORK_DIR}/created.json"
  CLUSTER_ID="$(jq -r .id "${WORK_DIR}/created.json")"
  [[ -n "${CLUSTER_ID}" && "${CLUSTER_ID}" != "null" ]] || die "the create response has no id"
  check "the created cluster is sealed" \
    "$([[ "$(jq -r .sharedMaterialMode "${WORK_DIR}/created.json")" == "sealed" ]] && echo true)"
  wait_ready "${CLUSTER_ID}"
fi

# The control-plane nodes, by name. CAPD names each node's container after the
# node.
CP_NODES=()
while IFS= read -r node; do
  [[ -n "${node}" ]] && CP_NODES+=("${node}")
done < <(quiet "curl -sS --fail-with-body ${AUTH}'${API}/nodes?clusterID=${CLUSTER_ID}&controlPlane=true' | jq -r '.nodes[].name' | sort")
[[ ${#CP_NODES[@]} -eq ${CONTROL_PLANE_COUNT} ]] \
  || die "expected ${CONTROL_PLANE_COUNT} control-plane nodes in ${DEMO_CLUSTER}, found ${#CP_NODES[@]}: ${CP_NODES[*]:-none}"
for node in "${CP_NODES[@]}"; do
  docker ps --format '{{.Names}}' | grep -qx "${node}" || die "no running container named ${node}"
done
run "curl -sS ${AUTH}'${API}/nodes?clusterID=${CLUSTER_ID}' | jq -r '.nodes[] | [.name, (if .controlPlane then \"control-plane\" else \"worker\" end)] | @tsv'"

# --- 3. no kubeadm-certs Secret -------------------------------------------

step "3. The tenant cluster has no kubeadm-certs Secret"
FIRST_CP="${CP_NODES[0]}"
TENANT_KUBECTL="kubectl --kubeconfig /etc/kubernetes/admin.conf --context ${TENANT_CONTEXT}"
run "docker exec ${FIRST_CP} ${TENANT_KUBECTL} get nodes"
nodes_rc=$?
check "kubectl reaches the tenant cluster" "$([[ ${nodes_rc} -eq 0 ]] && echo true)"
run "docker exec ${FIRST_CP} ${TENANT_KUBECTL} get secret kubeadm-certs -n kube-system"
secret_rc=$?
check "kubeadm-certs is NotFound" \
  "$([[ ${secret_rc} -ne 0 && "${OUT}" == *NotFound* ]] && echo true)"

# --- 4. the same CA on every control-plane node ---------------------------

step "4. Every control-plane node has the same cluster CA"
FINGERPRINTS=()
for node in "${CP_NODES[@]}"; do
  run "docker exec ${node} openssl x509 -in /etc/kubernetes/pki/ca.crt -noout -fingerprint -sha256"
  [[ "${OUT}" == *Fingerprint=* ]] && FINGERPRINTS+=("${OUT##*=}")
done
distinct="$(printf '%s\n' "${FINGERPRINTS[@]+"${FINGERPRINTS[@]}"}" | sort -u | grep -c .)"
check "ca.crt matches on ${CONTROL_PLANE_COUNT} control-plane nodes" \
  "$([[ ${#FINGERPRINTS[@]} -eq ${CONTROL_PLANE_COUNT} && "${distinct}" == "1" ]] && echo true)" \
  "${#FINGERPRINTS[@]} read, ${distinct} distinct"

# --- 5. the relay requests in the agent logs ------------------------------

step "5. The node agents' audit lines for the relay requests"
# A node that served a request successfully logs it with error "nil".
served() { grep -q "\"method\":\"/proto.NodeAgent/$1\",\"error\":\"nil\"" <<<"${OUT}"; }
exporters=0
installers=0
key_leaks=0
for node in "${CP_NODES[@]}"; do
  run "docker exec ${node} grep -E '\"method\":\"/proto.NodeAgent/(${RELAY_METHODS})\"' ${AGENT_AUDIT_LOG} | jq -c '{time, method, error}'"
  if served ExportSharedMaterial; then exporters=$(( exporters + 1 )); fi
  if served BeginSharedMaterialReceive && served InstallSharedMaterial; then installers=$(( installers + 1 )); fi
done
check "a control-plane node exported the shared material" "$([[ ${exporters} -ge 1 ]] && echo true)" \
  "${exporters} node(s)"
check "$(( CONTROL_PLANE_COUNT - 1 )) joining control-plane nodes received and installed it" \
  "$([[ ${installers} -eq $(( CONTROL_PLANE_COUNT - 1 )) ]] && echo true)" "${installers} node(s)"
for node in "${CP_NODES[@]}"; do
  run "docker exec ${node} sh -c 'journalctl -u ${AGENT_UNIT} --no-pager -o cat; cat ${AGENT_AUDIT_LOG} ${AGENT_SCRIPT_LOG}' | grep -c 'PRIVATE KEY'"
  [[ "${OUT}" == "0" ]] || key_leaks=$(( key_leaks + 1 ))
done
check "the agent's journal and log files hold no private key" "$([[ ${key_leaks} -eq 0 ]] && echo true)" \
  "${key_leaks} node(s) with a match"

# --- 6. legacy is refused on create ---------------------------------------

step "6. A create with sharedMaterialMode legacy returns 400"
if [[ ! -s "${SEALED_BODY}" ]]; then
  # --reuse skipped step 2, so write the same request it would have sent.
  write_sealed_body
fi
run "jq '.name = \"${DEMO_LEGACY_CLUSTER}\" | .infra.cluster.metadata.name = \"${DEMO_LEGACY_CLUSTER}\" | .sharedMaterialMode = \"legacy\"' ${SEALED_BODY} > ${LEGACY_BODY}"
run "diff ${SEALED_BODY} ${LEGACY_BODY}"
run "curl -sS -w '\nHTTP %{http_code}\n' ${AUTH}-H 'Content-Type: application/json' --data @${LEGACY_BODY} ${API}/clusters"
legacy_status="${OUT##*HTTP }"
check "the create returns 400 naming sharedMaterialMode" \
  "$([[ "${legacy_status}" == "400" && "${OUT}" == *sharedMaterialMode* ]] && echo true)" "HTTP ${legacy_status}"
run "curl -sS --fail-with-body ${AUTH}'${API}/clusters?name=${DEMO_LEGACY_CLUSTER}' | jq '.clusters | length'"
check "no cluster named ${DEMO_LEGACY_CLUSTER} exists" "$([[ "${OUT}" == "0" ]] && echo true)"

# --- report ---------------------------------------------------------------

echo
echo "Shared-material relay demo"
echo "  context   ${KUBE_CONTEXT}"
echo "  api       ${API}"
echo "  cluster   ${DEMO_CLUSTER} (${CLUSTER_ID})"
echo
printf '%s\n' "${ROWS[@]}"
echo
echo "Last step: ${BASH_SOURCE[0]} --setup"

if (( failures > 0 )); then
  echo "${failures} of ${#ROWS[@]} checks failed"
  exit 1
fi
echo "all ${#ROWS[@]} checks passed"
