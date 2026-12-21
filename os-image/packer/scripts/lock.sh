#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Run `nvke-os lock` for one release spec in its series' pinned ubuntu image.
#
#   lock.sh <24.04|26.04> <lock|check> <debs dir> [arch...]
#
# The debs dir holds what fetch-artifacts.sh builds (packer/artifacts after a
# bake). Each deb is filed under the spec input it comes from. With no arch,
# every architecture the debs cover is resolved; the others stay as committed.
# LOCK_SNAPSHOT moves the Ubuntu snapshot when locking; a first lock needs it.
set -euo pipefail

series=${1:?series (24.04 or 26.04) is required}
mode=${2:?lock or check is required}
debs=${3:?debs dir is required}
shift 3
archs=("$@")

# The images apt resolves in, pinned by digest. A new digest changes the
# resolver, so relock both series with it.
case "$series" in
  24.04) image=docker.io/library/ubuntu@sha256:168a88cc61bdd95c8f871e3903d4e0a525e340c2b28a70dadd6d1503ecc7c391 ;;
  26.04) image=docker.io/library/ubuntu@sha256:a8417def3fc37c2d8cf513fe69ef871d415a45a27847779fae461c5047710edd ;;
  *) echo "unknown series ${series}" >&2; exit 2 ;;
esac
case "$mode" in lock) check=() ;; check) check=(--check) ;; *) echo "mode must be lock or check" >&2; exit 2 ;; esac

os_image=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
work=$(mktemp -d)
cid=""
trap 'rm -rf "$work"; [[ -n "$cid" ]] && docker rm -f "$cid" >/dev/null' EXIT

# File each deb under its spec input; the table mirrors fetch-artifacts.sh.
# DOCA's names come from its lock, so an unlisted deb fails instead of passing as DOCA.
doca=" $(awk '$1 == "artifact" { print $2 }' "$os_image"/packages/doca-ovs/lock/*.lock | sort -u | tr '\n' ' ')"
# A build that publishes the locked suite (PUBLISH_LOCKED=1, #2211) also holds the
# locked Ubuntu debs and the rendered metapackages in the pool. They are what the
# lock resolved to, not inputs to it, so they are skipped: only our own debs file
# under a spec input, as with the switch off. The lock quotes a filename whose
# version holds a "~", so the quotes come off before the name is compared.
lock_file="$os_image/release/${series}.lock.yaml"
declare -A resolved=() rendered=()
if [[ -f "$lock_file" ]]; then
  while IFS= read -r deb; do resolved["$(basename "$deb")"]=1; done \
    < <(sed -n '/origin: ubuntu,/s/.*filename: \([^}]*\)}.*/\1/p' "$lock_file" | tr -d '"')
  while IFS= read -r pkg; do rendered["$pkg"]=1; done \
    < <(sed -n '/origin: render}/s/.*{name: \([^,]*\),.*/\1/p' "$lock_file")
fi
found=0
declare -A covered=()
while IFS= read -r f; do
  name=$(basename "$f")
  [[ -z "${resolved[$name]:-}" && -z "${rendered[${name%%_*}]:-}" ]] || continue
  found=1
  case "$name" in
    nvke-agent*|nvke-node-sysconfig_*|nvke-node-boot_*|nvke-node-identity_*) origin=local-nvke ;;
    spire-agent_*) origin=lock-spire-agent ;;
    nvke-kubeadm-distro-*) origin=lock-kubeadm-distro ;;
    nvke-cni-calico-*) origin=lock-cni-calico ;;
    nvke-cni-ovn-*) origin=lock-cni-ovn ;;
    *) [[ "$doca" == *" ${name%%_*} "* ]] || { echo "${f}: no spec input for this deb; add it to lock.sh" >&2; exit 2; }
       origin=lock-doca-ovs ;;
  esac
  mkdir -p "$work/debs/$origin"
  cp "$f" "$work/debs/$origin/"
  case "$name" in *_amd64.deb) covered[amd64]=1 ;; *_arm64.deb) covered[arm64]=1 ;; esac
done < <(find "$debs" -name '*.deb' -type f | sort)
if (( found == 0 )); then
  echo "no debs under ${debs}; bake first, or run packer/scripts/fetch-artifacts.sh" >&2
  exit 48
fi
# Our debs build per architecture, so the ones present say which to resolve.
if (( ${#archs[@]} == 0 )); then
  archs=($(printf '%s\n' "${!covered[@]}" | sort))
fi

# A static nvke-os for the Docker host's architecture.
host_arch=$(docker version -f '{{.Server.Arch}}')
(cd "$os_image" && CGO_ENABLED=0 GOOS=linux GOARCH="$host_arch" go build -o "$work/nvke-os" ./cmd/nvke-os)

# Copy rather than mount, so a Docker VM that cannot see this path still works.
mkdir -p "$work/src/os-image/release" "$work/src/os-image/packages"
cp "$os_image"/release/"$series".* "$work/src/os-image/release/"
(cd "$os_image" && find packages -path '*/lock/*' -type f | tar -cf - -T -) | tar -C "$work/src/os-image" -xf -

cid=$(docker create -w /src -e NVKE_OS_RESOLVER_IMAGE="$image" "$image" sleep infinity)
docker start "$cid" >/dev/null
docker cp "$work/src/." "$cid:/src"
docker cp "$work/debs" "$cid:/debs"
docker cp "$work/nvke-os" "$cid:/usr/local/bin/nvke-os"
# TLS roots for apt, which the base image lacks. They secure the transport
# only: apt verifies the archive by its signature.
if [[ -r /etc/ssl/certs/ca-certificates.crt ]]; then
  docker exec "$cid" mkdir -p /etc/ssl/certs
  docker cp /etc/ssl/certs/ca-certificates.crt "$cid:/etc/ssl/certs/ca-certificates.crt"
else
  docker exec -e DEBIAN_FRONTEND=noninteractive "$cid" sh -c 'apt-get update -qq && apt-get install -y -qq --no-install-recommends ca-certificates >/dev/null'
fi

args=(--spec "os-image/release/${series}.yaml" ${check[@]+"${check[@]}"})
for d in "$work"/debs/*; do
  o=$(basename "$d")
  args+=(--debs "${o/-//}=/debs/${o}")
done
for a in ${archs[@]+"${archs[@]}"}; do args+=(--arch "$a"); done
if [[ "$mode" == lock && -n "${LOCK_SNAPSHOT:-}" ]]; then args+=(--snapshot "$LOCK_SNAPSHOT"); fi

status=0
docker exec "$cid" nvke-os lock "${args[@]}" || status=$?
if [[ "$mode" == lock && "$status" -eq 0 ]]; then
  docker cp "$cid:/src/os-image/release/${series}.lock.yaml" "$os_image/release/${series}.lock.yaml"
fi
exit "$status"
