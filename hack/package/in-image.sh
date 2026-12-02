#!/usr/bin/env bash
# Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.

# The package test steps that run inside a distribution image as root.
# hack/package/test.sh build and install run them in the container they run
# in.
#
# Usage:
#   in-image.sh build-rpm <context-dir> <out-dir>
#   in-image.sh build-deb <context-dir> <out-dir>
#   in-image.sh check-rpm <package.rpm> <newer.rpm>
#   in-image.sh check-deb <package.deb>
#   in-image.sh metric-presets
#
# build-rpm reads package.spec and package-newer.spec from the context
# directory and writes the RPMs to <out-dir> and <out-dir>/newer. build-deb
# reads control and payload/<PACKAGE_COMPONENT_DIR> and writes
# <out-dir>/<PACKAGE_FILE>. Environment: RPM_ARCH (build-rpm),
# PACKAGE_COMPONENT_DIR and PACKAGE_FILE (build-deb), PACKAGE_NAME and
# EXPECTED_VERSION (check-rpm, check-deb).

set -Eeuo pipefail
export LC_ALL=C
export DEBIAN_FRONTEND=noninteractive

readonly METRIC_PRESETS=(1.x-compatibility-metrics.csv config.yaml dcp-metrics-included.csv default-counters.csv)

# fail prints an error and stops the script.
fail() {
    echo "ERROR: $*" >&2
    exit 1
}

# build_rpm builds the package and a newer one whose config.yaml differs.
build_rpm() {
    local context="$1" out="$2"

    : "${RPM_ARCH:?RPM_ARCH is required}"
    dnf install -y --setopt=install_weak_deps=False cpio findutils gzip rpm-build tar
    dnf clean all

    rpmbuild -bb --define "_topdir ${context}/rpmbuild" --target "${RPM_ARCH}" "${context}/package.spec"
    mkdir -p "${out}/newer"
    cp "${context}"/rpmbuild/RPMS/*/*.rpm "${out}/"
    rm -rf "${context}/rpmbuild/RPMS"

    rpmbuild -bb --define "_topdir ${context}/rpmbuild" --target "${RPM_ARCH}" "${context}/package-newer.spec"
    cp "${context}"/rpmbuild/RPMS/*/*.rpm "${out}/newer/"
}

# build_deb builds the package, marking every file under /etc/dcgm-exporter
# as a configuration file.
build_deb() {
    local context="$1" out="$2"
    local pkg="${context}/pkg"

    : "${PACKAGE_COMPONENT_DIR:?PACKAGE_COMPONENT_DIR is required}"
    : "${PACKAGE_FILE:?PACKAGE_FILE is required}"
    mkdir -p "${pkg}/DEBIAN" "${out}"
    cp -a "${context}/payload/${PACKAGE_COMPONENT_DIR}/." "${pkg}/"
    cp "${context}/control" "${pkg}/DEBIAN/control"
    (cd "${pkg}" && find etc/dcgm-exporter -type f | sort | sed "s|^|/|") > "${pkg}/DEBIAN/conffiles"
    chmod 0755 "${pkg}/DEBIAN"
    chmod 0644 "${pkg}/DEBIAN/conffiles"
    dpkg-deb --build --root-owner-group "${pkg}" "${out}/${PACKAGE_FILE}"
}

# check_installed checks the installed files, permissions and version output.
check_installed() {
    local preset

    test -x /usr/bin/dcgm-exporter
    for preset in "${METRIC_PRESETS[@]}"; do
        test -f "/etc/dcgm-exporter/${preset}"
        test "$(stat -c '%a:%u:%g' "/etc/dcgm-exporter/${preset}")" = 644:0:0
    done
    test -f /lib/systemd/system/nvidia-dcgm-exporter.service

    # The unit keeps systemd's journald output, as test.sh checks for the
    # payload; this image has no copy of test.sh, so the rule is repeated here.
    if grep -Eq '^[[:space:]]*Standard(Output|Error)[[:space:]]*=[[:space:]]*(append:|file:|truncate:)?/var/log/dcgm-exporter\.log([[:space:]]|$)' \
        /lib/systemd/system/nvidia-dcgm-exporter.service; then
        fail "packaged systemd unit must log through journald"
    fi

    test -s /LICENSE
    test -s /THIRD_PARTY_NOTICES

    # Diagnostics only: they print what the binary links against.
    file /usr/bin/dcgm-exporter
    ldd /usr/bin/dcgm-exporter || true
    readelf -W -d /usr/bin/dcgm-exporter || true
    readelf -W --version-info /usr/bin/dcgm-exporter 2>/dev/null | sed -n "/Name: /p" | sort -u || true

    test "$(/usr/bin/dcgm-exporter --version)" = "DCGM Exporter version ${EXPECTED_VERSION:?EXPECTED_VERSION is required}"
}

# check_upgrade_kept_edit fails unless an upgrade kept the edited config.yaml
# and wrote the new default to the file named $1.
check_upgrade_kept_edit() {
    local new_default="$1"

    grep -Fxq "# local edit" /etc/dcgm-exporter/config.yaml || fail "the upgrade replaced the edited config.yaml"
    if grep -Fxq "# new default" /etc/dcgm-exporter/config.yaml; then
        fail "the upgrade wrote the new default into the edited config.yaml"
    fi
    ls /etc/dcgm-exporter/
    grep -Fxq "# new default" "${new_default}" || fail "the upgrade did not write ${new_default}"
    echo "upgrade kept the edited config.yaml and left the new default beside it"
}

# check_rpm installs the package, checks it, then upgrades to the newer one.
check_rpm() {
    local rpm="$1" newer="$2"
    local preset configfiles

    : "${PACKAGE_NAME:?PACKAGE_NAME is required}"
    : "${EXPECTED_VERSION:?EXPECTED_VERSION is required}"
    rpm -qpi "${rpm}"
    rpm -qpl "${rpm}"
    rpm -qp --requires "${rpm}" || true

    configfiles="$(rpm -qp --configfiles "${rpm}" | sort)"
    printf '%s\n' "${configfiles}"
    for preset in "${METRIC_PRESETS[@]}"; do
        grep -Fxq "/etc/dcgm-exporter/${preset}" <<<"${configfiles}" || fail "${preset} is not a configuration file"
    done
    test "$(wc -l <<<"${configfiles}")" = "${#METRIC_PRESETS[@]}"

    dnf install -y --setopt=install_weak_deps=False file binutils findutils
    dnf install -y "${rpm}"
    rpm -q "${PACKAGE_NAME}"
    rpm -ql "${PACKAGE_NAME}" | sort
    grep -Fxq /etc/dcgm-exporter <<<"$(rpm -ql "${PACKAGE_NAME}")" || fail "the package does not own /etc/dcgm-exporter"
    check_installed

    echo "# local edit" >> /etc/dcgm-exporter/config.yaml
    rpm -U "${newer}"
    check_upgrade_kept_edit /etc/dcgm-exporter/config.yaml.rpmnew
}

# check_deb installs the package, checks it, then upgrades to a newer copy
# whose config.yaml differs.
check_deb() {
    local deb="$1"
    local preset conffiles scratch

    : "${PACKAGE_NAME:?PACKAGE_NAME is required}"
    : "${EXPECTED_VERSION:?EXPECTED_VERSION is required}"
    scratch="$(mktemp -d)"
    dpkg-deb -I "${deb}"
    dpkg-deb -c "${deb}"

    conffiles="$(dpkg-deb -I "${deb}" conffiles)"
    printf '%s\n' "${conffiles}"
    for preset in "${METRIC_PRESETS[@]}"; do
        grep -Fxq "/etc/dcgm-exporter/${preset}" <<<"${conffiles}" || fail "${preset} is not a configuration file"
    done
    test "$(wc -l <<<"${conffiles}")" = "${#METRIC_PRESETS[@]}"

    dpkg-deb -x "${deb}" "${scratch}/contents"
    for preset in "${METRIC_PRESETS[@]}"; do
        test -f "${scratch}/contents/etc/dcgm-exporter/${preset}"
        test "$(stat -c '%a:%u:%g' "${scratch}/contents/etc/dcgm-exporter/${preset}")" = 644:0:0
    done

    # The Ubuntu archive sometimes fails a request for a minute or two; retry
    # each download instead of failing the job.
    apt-get -o Acquire::Retries=5 update
    apt-get -o Acquire::Retries=5 install -y --no-install-recommends ca-certificates file binutils
    apt-get -o Acquire::Retries=5 install -y "${deb}"
    dpkg -s "${PACKAGE_NAME}"
    dpkg -L "${PACKAGE_NAME}" | sort
    check_installed

    echo "# local edit" >> /etc/dcgm-exporter/config.yaml
    dpkg-deb -R "${deb}" "${scratch}/newer"
    echo "# new default" >> "${scratch}/newer/etc/dcgm-exporter/config.yaml"
    sed -i "s/^Version: .*/&.1/" "${scratch}/newer/DEBIAN/control"
    dpkg-deb --build --root-owner-group "${scratch}/newer" "${scratch}/newer.deb"
    dpkg -i --force-confdef --force-confold "${scratch}/newer.deb"
    check_upgrade_kept_edit /etc/dcgm-exporter/config.yaml.dpkg-dist
    rm -rf "${scratch}"
}

# metric_presets prints the packaged configuration and metric file names, one per
# line, so test.sh checks the same list the package checks use.
metric_presets() {
    printf '%s\n' "${METRIC_PRESETS[@]}"
}

# usage prints the command forms and exits with a usage error.
usage() {
    echo "usage: $(basename "$0") build-rpm|build-deb <context-dir> <out-dir> | check-rpm <rpm> <newer-rpm> | check-deb <deb> | metric-presets" >&2
    exit 2
}

# main runs the step named by $1 with the remaining arguments. The step runs
# outside any && or || list, so set -e stops it at the first failed command.
main() {
    local step="${1:-}" want

    case "${step}" in
        build-rpm | build-deb | check-rpm) want=3 ;;
        check-deb) want=2 ;;
        metric-presets) want=1 ;;
        *) usage ;;
    esac
    [[ "$#" -eq "${want}" ]] || usage
    shift

    # metric-presets prints data for a caller, so it runs without the trace.
    [[ "${step}" = metric-presets ]] || set -x
    "${step//-/_}" "$@"
}

main "$@"
