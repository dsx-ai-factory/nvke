#!/bin/bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

export LC_ALL=C
marker=/var/lib/dsxos/.cidata-consumed
cloud_init_run_dir=/run/cloud-init

if [ -L "$marker" ]; then
    echo 'DSX CIDATA completion marker is not a regular file' >&2
    exit 1
fi
if detail=$(stat -L -- "$marker" 2>&1 >/dev/null); then
    if [ ! -f "$marker" ]; then
        echo 'DSX CIDATA completion marker is not a regular file' >&2
        exit 1
    fi
    echo ready
    exit 0
fi
case "$detail" in
    *': No such file or directory') ;;
    *) printf '%s\n' "$detail" >&2; exit 1 ;;
esac

check_disabled_cloud_init() {
    if ! command -v python3 >/dev/null 2>&1; then
        printf 'cloud-init status disabled and python3 is unavailable to inspect %s\n' "$cloud_init_run_dir" >&2
        return 1
    fi
    python3 - "$cloud_init_run_dir/status.json" "$cloud_init_run_dir/result.json" <<'PY'
import errno
import json
import math
import sys

status_path, result_path = sys.argv[1], sys.argv[2]
stage_names = ("init-local", "init", "modules-config", "modules-final")


def one_line(value):
    return " ".join(str(value).split())


def is_finite_number(value):
    return not isinstance(value, bool) and isinstance(value, (int, float)) and math.isfinite(value)


def reject_constant(token):
    raise ValueError(f"invalid JSON constant: {token}")


def read_json(path):
    try:
        with open(path, "r", encoding="utf-8") as fh:
            return json.load(fh, parse_constant=reject_constant), None
    except OSError as exc:
        if exc.errno == errno.ENOENT:
            return None, f"missing {path}"
        print(f"failed to read {path}: {exc}", file=sys.stderr)
        sys.exit(1)
    except ValueError as exc:
        return None, f"invalid JSON in {path}: {one_line(exc)}"


status_doc, status_err = read_json(status_path)
status_v1 = None
status_stage_err = None
stage_errors = []

if status_err is None:
    candidate = status_doc.get("v1") if isinstance(status_doc, dict) else None
    if not isinstance(candidate, dict):
        status_err = f"incomplete {status_path}"
    else:
        status_v1 = candidate
        if "stage" not in status_v1:
            status_err = f"incomplete {status_path}"
        elif status_v1["stage"] is not None:
            print(f"notready: cloud-init status disabled while stage {one_line(status_v1['stage'])} is running")
            sys.exit(0)
        for stage_name in stage_names:
            if stage_name not in status_v1 or status_v1[stage_name] is None:
                continue
            stage = status_v1[stage_name]
            if not isinstance(stage, dict):
                status_stage_err = f"invalid stage {stage_name} in {status_path}"
                continue
            if "errors" in stage:
                errs = stage["errors"]
                if not isinstance(errs, list):
                    status_stage_err = f"invalid stage {stage_name} errors in {status_path}"
                else:
                    stage_errors.extend(errs)
            if "finished" in stage and stage["finished"] is not None and not is_finite_number(stage["finished"]):
                status_stage_err = f"invalid stage {stage_name} finished in {status_path}"

result_doc, result_err = read_json(result_path)
result_errors = None
if result_err is None:
    result_v1 = result_doc.get("v1") if isinstance(result_doc, dict) else None
    errors = result_v1.get("errors") if isinstance(result_v1, dict) else None
    if not isinstance(errors, list):
        result_err = f"incomplete {result_path}"
    else:
        result_errors = errors

all_errors = list(result_errors or []) + stage_errors
if all_errors:
    print(f"cloud-init error status (disabled after run): {all_errors}", file=sys.stderr)
    sys.exit(1)

if status_err:
    print(f"notready: cloud-init status disabled ({status_err})")
    sys.exit(0)

if status_stage_err:
    print(f"notready: cloud-init status disabled ({status_stage_err})")
    sys.exit(0)

if result_err:
    print(f"notready: cloud-init status disabled ({result_err})")
    sys.exit(0)

modules_final = status_v1.get("modules-final")
finished = modules_final.get("finished") if isinstance(modules_final, dict) else None
if not is_finite_number(finished):
    print("notready: cloud-init status disabled before modules-final finished")
    sys.exit(0)

print("ready")
PY
}

report=$(cloud-init status --long 2>&1)
result=$?
if [ "$result" -ne 0 ] && [ "$result" -ne 2 ]; then
    printf 'cloud-init exited %s: %s\n' "$result" "$report" >&2
    exit 1
fi
state=$(printf '%s\n' "$report" | sed -n 's/^[[:space:]]*[Ss][Tt][Aa][Tt][Uu][Ss]:[[:space:]]*//p' | head -n 1 | tr '[:upper:]' '[:lower:]' | tr -d '\r')
state="${state%"${state##*[![:space:]]}"}"
case "$state" in
    done) echo ready ;;
    error) printf 'cloud-init error status: %s\n' "$report" >&2; exit 1 ;;
    disabled) check_disabled_cloud_init ;;
    '')
        compact_report=$(printf '%s' "$report" | tr '\r\n\t' '   ' | tr -s ' ' | sed -e 's/^ //;s/ $//')
        if [ -n "$compact_report" ]; then
            printf 'notready: cloud-init not done: %s\n' "$compact_report"
        else
            echo 'notready: cloud-init status returned empty output'
        fi
        ;;
    *) printf 'notready: cloud-init status is %s\n' "$state" ;;
esac
