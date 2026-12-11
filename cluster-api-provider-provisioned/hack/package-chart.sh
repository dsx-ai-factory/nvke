#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

set -euo pipefail

if [[ $# -ne 1 ]]; then
  echo "Usage: $0 <output-directory>" >&2
  exit 2
fi

provider_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
staging_dir="$(mktemp -d)"
trap 'rm -rf -- "$staging_dir"' EXIT

chart_dir="$staging_dir/chart"
cp -R "$provider_dir/deploy/chart" "$chart_dir"
cp -R "$provider_dir"/config/{crd,manager,rbac} "$chart_dir/"

helm lint "$chart_dir"
mkdir -p "$1"
helm package "$chart_dir" --destination "$1" \
  ${CHART_VERSION:+--version "$CHART_VERSION"} \
  ${CHART_APP_VERSION:+--app-version "$CHART_APP_VERSION"}
