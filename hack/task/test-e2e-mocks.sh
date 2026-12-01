#!/usr/bin/env bash
# Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.

# Run the host e2e scenarios that need no GPU, from the e2e bundle in
# E2E_BUNDLE_ROOT: the config commands and config-file startup errors, then
# exporter parity under each NVML injection fixture in NVML_INJECTION_DIR, the
# config-file scenarios under H200.yaml, the MIG XID counter check under
# H200-With-MIG.yaml, and parity under each NVSDM mock in NVSDM_MOCK_DIR. The
# fixtures must match DCGM_VERSION. The MIG check's output is kept in
# dist/mig-xid-counters-evidence.log. Run it through task test:e2e:mocks,
# which sets the three folders. DCGM_VERSION comes from hack/versions.env,
# which the task loads.
#
# SHARD selects one part of the run, so CI can run the parts at the same time:
#
#   `all`           everything below, in order (the default)
#   `mig-parity`    parity under H200-With-MIG.yaml
#   `config`        the config-file scenarios under H200.yaml
#   `short-checks`  the short checks: the config commands and startup errors,
#                   parity under every NVML injection fixture except
#                   H200-With-MIG.yaml, the MIG XID counter check and NVSDM
#                   parity
#
# Each fixture and scenario belongs to exactly one shard.
#
# It needs a DCGM development build with NVML injection (nv-hostengine and
# dcgmi on PATH) and must run as root.

set -euo pipefail

BUNDLE=""
INJECTION_DIR=""
NVSDM_DIR=""
SHARD="${SHARD:-all}"

# fail prints an error and stops the script.
fail() {
  echo "ERROR: $*" >&2
  exit 1
}

# check_shard fails unless SHARD names a known shard.
check_shard() {
  case "${SHARD}" in
    all|mig-parity|config|short-checks) ;;
    *) fail "unknown SHARD '${SHARD}': use all, mig-parity, config or short-checks" ;;
  esac
}

# in_shard reports whether the selected SHARD runs the part named $1.
in_shard() {
  [[ "${SHARD}" == all || "${SHARD}" == "$1" ]]
}

# run_host_scenarios runs host suite scenarios with the bundle's exporter and
# no bootstrap; the arguments select the scenarios and any fixture.
run_host_scenarios() {
  # shellcheck disable=SC2154
  "${BUNDLE}/bin/e2e" tests \
    --prebuilt-binaries \
    --tools-dir "${BUNDLE}/bin" \
    --exporter-binary "${BUNDLE}/bin/dcgm-exporter" \
    --suite host \
    --dcgm-version "${DCGM_VERSION}" \
    --bootstrap=skip \
    "$@"
}

# list_fixtures prints the YAML fixtures under folder $1, NUL-separated and
# sorted.
list_fixtures() {
  find "$1" -type f -name '*.yaml' -print0 | sort -z
}

# find_one_fixture prints the path of the one NVML injection fixture named
# $1; it fails when the folder has none or more than one.
find_one_fixture() {
  local name="$1"
  local matches

  mapfile -d '' matches < <(find "${INJECTION_DIR}" -type f -name "${name}" -print0)
  if (( ${#matches[@]} != 1 )); then
    echo "ERROR: expected exactly one ${name} in ${INJECTION_DIR}, found ${#matches[@]}" >&2
    return 1
  fi
  printf '%s\n' "${matches[0]}"
}

# run_mig_check runs the MIG XID counter check under the MIG fixture $1 and
# prints the probe, fixture and DCGM it used.
run_mig_check() {
  local mig_fixture="$1"

  echo "MIG XID counter regression: DCGM ${DCGM_VERSION} fixtures, source:"
  git rev-parse HEAD
  sha256sum "${BUNDLE}/bin/e2e-dcgm-probe" "${mig_fixture}"
  go version -m "${BUNDLE}/bin/e2e-dcgm-probe"
  dcgmi --version
  run_host_scenarios \
    --scenario host/migXidCounters \
    --result-markers \
    --dcgm-nvml-injection-yaml "${mig_fixture}"
}

# main checks the inputs, then runs the parts the selected SHARD includes:
# the checks that need no fixture, then each fixture set.
main() {
  if (( $# != 0 )); then
    printf 'Usage: SHARD=<all|mig-parity|config|short-checks> %s (no arguments)\n' "$0" >&2
    return 2
  fi

  : "${E2E_BUNDLE_ROOT:?E2E_BUNDLE_ROOT is required}"
  : "${NVML_INJECTION_DIR:?NVML_INJECTION_DIR is required}"
  : "${NVSDM_MOCK_DIR:?NVSDM_MOCK_DIR is required}"
  : "${DCGM_VERSION:?DCGM_VERSION is required}"
  check_shard

  BUNDLE="$(cd "${E2E_BUNDLE_ROOT}" && pwd -P)"
  INJECTION_DIR="$(cd "${NVML_INJECTION_DIR}" && pwd -P)"
  NVSDM_DIR="$(cd "${NVSDM_MOCK_DIR}" && pwd -P)"

  # Check both fixture sets and find the two named fixtures before any run,
  # so every shard fails the same way on a missing fixture.
  local fixtures nvsdm_fixtures fixture fixture_shard mig_fixture config_fixture t400_fixture mig_status
  mapfile -d '' fixtures < <(list_fixtures "${INJECTION_DIR}")
  mapfile -d '' nvsdm_fixtures < <(list_fixtures "${NVSDM_DIR}")
  (( ${#fixtures[@]} > 0 )) || fail "no NVML injection fixtures were found in ${INJECTION_DIR}"
  (( ${#nvsdm_fixtures[@]} > 0 )) || fail "no NVSDM mock fixtures were found in ${NVSDM_DIR}"
  mig_fixture="$(find_one_fixture H200-With-MIG.yaml)"
  config_fixture="$(find_one_fixture H200.yaml)"
  if in_shard config; then
    # host/mixedModelStartup reads T400.yaml beside the run's H200.yaml.
    t400_fixture="$(find_one_fixture T400.yaml)"
    [[ "$(dirname "${t400_fixture}")" == "$(dirname "${config_fixture}")" ]] \
      || fail "T400.yaml must be in the same folder as ${config_fixture} for host/mixedModelStartup"
  fi

  # These checks fail before DCGM starts or never start it, so they need
  # neither a GPU nor an NVML injection fixture.
  if in_shard short-checks; then
    echo "Validating config commands and YAML config startup errors"
    run_host_scenarios \
      --scenario host/configInspection \
      --scenario host/configStartupErrors
  fi

  # Parity under the MIG fixture takes as long as all the others together,
  # so it is a shard of its own.
  for fixture in "${fixtures[@]}"; do
    fixture_shard=short-checks
    if [[ "${fixture}" == "${mig_fixture}" ]]; then
      fixture_shard=mig-parity
    fi
    in_shard "${fixture_shard}" || continue

    echo "Validating direct DCGM/exporter parity for $(basename "${fixture}")"
    run_host_scenarios \
      --scenario host/nvmlInjectionMetrics \
      --dcgm-nvml-injection-yaml "${fixture}"
  done

  # One invocation: scenarios that use the injection file cannot share a
  # run with scenarios that do not.
  if in_shard config; then
    echo "Validating YAML config files under NVML injection"
    run_host_scenarios \
      --scenario host/configServesMetrics \
      --scenario host/mixedModelStartup \
      --scenario host/configFile \
      --scenario host/configPrecedence \
      --scenario host/watchGroups \
      --scenario host/configEnrichment \
      --scenario host/hpcJobMapping \
      --scenario host/reload \
      --dcgm-nvml-injection-yaml "${config_fixture}"
  fi

  # Everything after this point belongs to the `short-checks` shard.
  in_shard short-checks || return 0

  # Keep the MIG check's output in dist/.
  mkdir -p dist
  set +e
  (set -e; run_mig_check "${mig_fixture}") 2>&1 | tee dist/mig-xid-counters-evidence.log
  mig_status=("${PIPESTATUS[@]}")
  set -e
  if (( mig_status[0] != 0 || mig_status[1] != 0 )); then
    fail "MIG XID regression or evidence capture failed: ${mig_status[*]}"
  fi

  for fixture in "${nvsdm_fixtures[@]}"; do
    echo "Validating direct DCGM/exporter NVSDM parity for $(basename "${fixture}")"
    run_host_scenarios \
      --scenario host/nvsdmMockMetrics \
      --dcgm-nvsdm-mock-yaml "${fixture}"
  done
}

main "$@"
