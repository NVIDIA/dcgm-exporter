#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
# Run a host test command with a privately extracted, verified DCGM runtime.
set -euo pipefail

arg0="$(basename "$0")"
package_version=""
probe=""
run_seconds=1200
stage=""
engine_launcher_pid=""
child_pid=""
command=()

# usage prints usage and an optional error to standard error.
usage() {
  [[ $# -eq 0 ]] || echo "${arg0}: $*" >&2
  echo "Usage: ${arg0} --package-version DEBIAN_VERSION --probe PATH [--timeout-seconds N] -- COMMAND [ARG...]" >&2
}

# fail reports an error and leaves cleanup to the exit trap.
fail() {
  echo "${arg0}: $*" >&2
  exit 1
}

# flags reads fixture options and retains the child command verbatim.
flags() {
  while [[ $# -gt 0 ]]; do
    local option="$1" value="${2-}"
    case "${option}" in
      --package-version) package_version="${value}" ;;
      --probe) probe="${value}" ;;
      --timeout-seconds) run_seconds="${value}" ;;
      -h | --help) usage; exit 0 ;;
      --) shift; command=("$@"); break ;;
      *) usage "unknown option ${option}"; exit 2 ;;
    esac
    [[ $# -gt 1 ]] || { usage "${option} needs a value"; exit 2; }
    shift 2
  done
  [[ "${package_version}" =~ ^([0-9]+:)?[0-9]+\.[0-9]+\.[0-9]+-[a-zA-Z0-9.+~]+$ ]] || { usage "an exact Debian package version is required"; exit 2; }
  [[ "${run_seconds}" =~ ^[1-9][0-9]{0,5}$ ]] || { usage "timeout must be 1 to 999999 seconds"; exit 2; }
  [[ -x "${probe}" && ${#command[@]} -gt 0 ]] || { usage "an executable probe and child command are required"; exit 2; }
  probe="$(realpath "${probe}")"
}

# stop_process_group terminates the process group created by GNU timeout, even when
# the direct command exited before its foreground descendants.
stop_process_group() {
  local launcher_pid="$1" attempt
  [[ -n "${launcher_pid}" ]] || return 0
  if kill -0 -- "-${launcher_pid}" 2>/dev/null; then
    kill -TERM -- "-${launcher_pid}" 2>/dev/null || true
    for (( attempt=0; attempt<50; attempt++ )); do
      kill -0 -- "-${launcher_pid}" 2>/dev/null || break
      sleep 0.1
    done
    kill -KILL -- "-${launcher_pid}" 2>/dev/null || true
  elif kill -0 "${launcher_pid}" 2>/dev/null; then
    # A signal can arrive before timeout has created its process group.
    kill -TERM "${launcher_pid}" 2>/dev/null || true
  fi
  wait "${launcher_pid}" 2>/dev/null || true
}

# cleanup preserves the failure status, stops owned processes and removes private files.
cleanup() {
  local status=$?
  trap - EXIT
  trap '' INT TERM
  # The child and its descendants may still be using the probe socket.
  stop_process_group "${child_pid}"
  stop_process_group "${engine_launcher_pid}"
  if [[ -n "${stage}" ]]; then
    if (( status != 0 )); then
      for log in "${stage}/engine.stdout" "${stage}/engine.log" "${stage}/probe.log"; do
        if [[ -f "${log}" ]]; then
          echo "${arg0}: ${log##*/}:" >&2
          tail -n 80 "${log}" >&2
        fi
      done
    fi
    rm -rf -- "${stage}"
  fi
  exit "${status}"
}

# download_runtime downloads matching DCGM dependencies through authenticated APT and checks SHA256 before extraction.
download_runtime() {
  local name expected archive directory
  local -a archives
  if ! apt-cache depends --recurse --important --no-recommends --no-suggests \
    --no-conflicts --no-breaks --no-replaces --no-enhances \
    "datacenter-gpu-manager-4-core=${package_version}" \
    "datacenter-gpu-manager-4-proprietary=${package_version}" > "${stage}/dependencies"; then
    fail "APT could not resolve DCGM dependencies for ${package_version}"
  fi
  awk '/^(datacenter-gpu-manager-4[^ :]*|libdcgm|nv-hostengine|dcgmi)$/ {print}' \
    "${stage}/dependencies" | sort -u > "${stage}/packages"
  [[ -s "${stage}/packages" ]] || fail "APT found no DCGM packages"
  while IFS= read -r name; do
    if ! expected="$(apt-cache show "${name}=${package_version}" | sed -n 's/^SHA256: //p' | sort -u)"; then
      fail "APT could not read package metadata for ${name}=${package_version}"
    fi
    [[ "${expected}" =~ ^[a-fA-F0-9]{64}$ ]] || fail "no unique SHA256 for ${name}=${package_version}"
    directory="${stage}/packages-${name}"
    mkdir "${directory}"
    (
      cd "${directory}"
      apt-get -o APT::Get::AllowUnauthenticated=false \
        -o Acquire::AllowInsecureRepositories=false \
        -o Acquire::AllowDowngradeToInsecureRepositories=false \
        -o Acquire::Retries=0 -o Acquire::http::Timeout=30 -o Acquire::https::Timeout=30 \
        download "${name}=${package_version}"
    )
    archives=("${directory}"/*.deb)
    [[ ${#archives[@]} -eq 1 && -f "${archives[0]}" ]] || fail "expected one archive for ${name}"
    archive="${archives[0]}"
    if ! printf '%s  %s\n' "${expected}" "${archive}" | sha256sum --check --status; then
      fail "SHA256 verification failed for ${name}=${package_version}"
    fi
    [[ "$(dpkg-deb -f "${archive}" Package)" == "${name}" ]] || fail "archive package mismatch"
    [[ "$(dpkg-deb -f "${archive}" Version)" == "${package_version}" ]] || fail "archive version mismatch"
    echo "${arg0}: verified ${name}=${package_version} SHA256=${expected}"
    dpkg-deb -x "${archive}" "${stage}/root"
  done < "${stage}/packages"
}

# check_peer compares the connected engine and client version keys with the package version.
check_peer() {
  python3 - "${stage}/peer.json" "${package_version}" <<'PY'
import json
import sys

with open(sys.argv[1], encoding="utf-8") as stream:
    report = json.load(stream)
expected = sys.argv[2].split(":")[-1].split("-")[0]
for name in ("peer", "client"):
    versions = []
    for entry in report[name].split(";"):
        key, _, value = entry.partition(":")
        if key.strip().lower() == "version":
            versions.append(value.strip())
    if versions != [expected]:
        sys.exit(f"{name} version {versions} does not match package {expected}")
print(json.dumps(report, sort_keys=True))
PY
}

# start_probe_engine verifies that the child will reach the staged engine on its private socket.
start_probe_engine() {
  local deadline=$((SECONDS + 40)) engine_pid library
  # Allow startup time in addition to the child's own timeout.
  timeout --kill-after=5s "$((run_seconds + 60))s" "${stage}/root/usr/bin/nv-hostengine" -n -d "${stage}/dcgm.sock" \
    --pid "${stage}/engine.pid" -f "${stage}/engine.log" \
    > "${stage}/engine.stdout" 2>&1 &
  engine_launcher_pid=$!
  while ! timeout --kill-after=1s 5s "${probe}" hostengine-version \
    --hostengine "unix://${stage}/dcgm.sock" > "${stage}/peer.json" 2> "${stage}/probe.log"; do
    kill -0 "${engine_launcher_pid}" 2>/dev/null || fail "private hostengine exited before responding"
    (( SECONDS < deadline )) || fail "private hostengine did not respond within 40 seconds"
    sleep 0.2
  done
  check_peer
  engine_pid="$(awk '{print $1}' "/proc/${engine_launcher_pid}/task/${engine_launcher_pid}/children")"
  [[ "${engine_pid}" =~ ^[0-9]+$ ]] || fail "invalid private engine PID"
  [[ "$(readlink -f "/proc/${engine_pid}/exe")" == "${stage}/root/usr/bin/nv-hostengine" ]] || fail "private engine executable mismatch"
  awk '$NF ~ /\/libdcgm[^/]*\.so/ {print $NF}' "/proc/${engine_pid}/maps" | sort -u > "${stage}/mapped-libraries"
  [[ -s "${stage}/mapped-libraries" ]] || fail "no DCGM library found in private engine maps"
  while IFS= read -r library; do
    [[ "${library}" == "${stage}/root/"* ]] || fail "engine loaded system DCGM library: ${library}"
  done < "${stage}/mapped-libraries"
  export DCGMI_HOSTENGINE_ADDRESS="unix://${stage}/dcgm.sock"
}

# main stages package files, qualifies the isolated runtime, then runs the host command in its environment.
main() {
  local tool library_path library temporary_root
  for tool in apt-cache apt-get awk dpkg-deb find paste python3 readlink realpath sed sha256sum sort tail timeout; do
    command -v "${tool}" >/dev/null || fail "required command not found: ${tool}"
  done
  umask 077
  temporary_root="$(realpath /tmp)" || fail "resolve temporary directory /tmp"
  stage="$(mktemp -d "${temporary_root}/dcgm-stage.XXXXXXXX")"
  trap cleanup EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  download_runtime
  [[ -x "${stage}/root/usr/bin/nv-hostengine" && -x "${stage}/root/usr/bin/dcgmi" ]] || fail "packages lack DCGM executables"
  [[ -s "${stage}/root/usr/share/datacenter-gpu-manager-4/error_thresholds.yaml" ]] || fail "packages lack error_thresholds.yaml"
  [[ -s "${stage}/root/usr/share/datacenter-gpu-manager-4/error_thresholds.schema.yaml" ]] || fail "packages lack error_thresholds.schema.yaml"
  library="$(find "${stage}/root/usr" -name 'libdcgm.so.4' -print -quit)"
  [[ -n "${library}" && -f "${library}" ]] || fail "packages lack libdcgm.so.4"
  [[ "$(realpath "${library}")" == "${stage}/root/"* ]] || fail "libdcgm links outside staging"
  [[ -n "$(find "${stage}/root/usr" -name 'libdcgmmoduleconfig.so*' -print -quit)" ]] || fail "packages lack DCGM modules"
  library_path="$(find "${stage}/root/usr" -name '*.so*' -printf '%h\n' | sort -u | paste -sd :)"
  [[ -n "${library_path}" ]] || fail "packages lack DCGM libraries and modules"
  # Prefer staged tools and replace library paths; driver libraries use the host loader defaults.
  export PATH="${stage}/root/usr/bin:${PATH}"
  export LD_LIBRARY_PATH="${library_path}"
  export DCGM_ERROR_THRESHOLDS_FILE="${stage}/root/usr/share/datacenter-gpu-manager-4/error_thresholds.yaml"
  mkdir "${stage}/home"
  export DCGM_HOME_DIR="${stage}/home"
  unset LD_PRELOAD LD_AUDIT
  start_probe_engine
  timeout --kill-after=5s "${run_seconds}s" "${command[@]}" &
  child_pid=$!
  wait "${child_pid}"
}

flags "$@"
main
