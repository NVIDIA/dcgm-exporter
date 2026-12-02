#!/usr/bin/env bash
# Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Inspect and install-test dcgm-exporter package tarballs.
#
# This compatibility guard consumes repo-produced
# dist/dcgm_exporter-*.tar.gz payload tarballs, creates temporary CI-only
# RPM/DEB metadata, builds throwaway packages and install-tests them. The
# packages are not byte-for-byte release artifacts.
#
# The inspect command checks the payloads and needs no container. The build
# and install commands run as root in a distribution container, with no Docker
# daemon: build runs in the RPM or DEB builder image, builds the package into
# PACKAGE_OUTPUT_DIR and install-tests it there; install runs in another test
# image of the same kind and install-tests the packages a build left in
# PACKAGE_OUTPUT_DIR, without installing any build tools.
# hack/package/in-image.sh holds the steps that run in the image. The images
# command prints the test images.

set -Eeuo pipefail
export LC_ALL=C

ARG0="$(basename "$0")"
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd "${SCRIPT_DIR}/../.." && pwd)"
export LOG_PREFIX="test-package"

# shellcheck disable=SC1091
# shellcheck source=hack/utils.sh
source "${ROOT_DIR}/hack/utils.sh"

# shellcheck disable=SC1091
# shellcheck source=hack/versions.env
source "${ROOT_DIR}/hack/versions.env"

PACKAGE_NAME="${PACKAGE_NAME:-datacenter-gpu-manager-exporter}"
PACKAGE_VERSION="${PACKAGE_VERSION:-${EXPORTER_VERSION}}"
PACKAGE_RELEASE="${PACKAGE_RELEASE:-1}"
PACKAGE_TARBALLS="${PACKAGE_TARBALLS:-dist/dcgm_exporter-*-${PACKAGE_VERSION}.tar.gz}"
PACKAGE_PLATFORM="${PACKAGE_PLATFORM:-linux/amd64}"
PACKAGE_COMPONENT_DIR="${PACKAGE_COMPONENT_DIR:-dcgm_exporter}"
PACKAGE_WORK_ROOT="${PACKAGE_WORK_ROOT:-${ROOT_DIR}}"

RPM_BUILDER_IMAGE_DEFAULT="${UBI8_IMAGE_REPOSITORY}:${UBI8_IMAGE_TAG}@${UBI8_IMAGE_DIGEST}"
RPM_TEST_IMAGES_DEFAULT="${RPM_BUILDER_IMAGE_DEFAULT}"
RPM_TEST_IMAGES_DEFAULT+=" ${UBI9_IMAGE_REPOSITORY}:${UBI9_IMAGE_TAG}@${UBI9_IMAGE_DIGEST}"
# The Ubuntu images come from Docker Hub, or from DOCKER_HUB_REGISTRY when set.
# Drop docker.io/ and then library/ from the Docker Hub path, as CI does.
UBUNTU_PATH="${UBUNTU_IMAGE_REPOSITORY#docker.io/}"
UBUNTU_PATH="${UBUNTU_PATH#library/}"
UBUNTU_REPOSITORY="${DOCKER_HUB_REGISTRY:-docker.io}/${UBUNTU_PATH}"
DEB_BUILDER_IMAGE_DEFAULT="${UBUNTU_REPOSITORY}:${UBUNTU_2204_IMAGE_TAG}@${UBUNTU_2204_IMAGE_DIGEST}"
DEB_TEST_IMAGES_DEFAULT="${DEB_BUILDER_IMAGE_DEFAULT}"
DEB_TEST_IMAGES_DEFAULT+=" ${UBUNTU_REPOSITORY}:${UBUNTU_2404_IMAGE_TAG}@${UBUNTU_2404_IMAGE_DIGEST}"
DEB_TEST_IMAGES_DEFAULT+=" ${UBUNTU_REPOSITORY}:${UBUNTU_2604_IMAGE_TAG}@${UBUNTU_2604_IMAGE_DIGEST}"

RPM_BUILDER_IMAGE="${RPM_BUILDER_IMAGE:-${RPM_BUILDER_IMAGE_DEFAULT}}"
RPM_TEST_IMAGES="${RPM_TEST_IMAGES:-${RPM_TEST_IMAGES_DEFAULT}}"
DEB_BUILDER_IMAGE="${DEB_BUILDER_IMAGE:-${DEB_BUILDER_IMAGE_DEFAULT}}"
DEB_TEST_IMAGES="${DEB_TEST_IMAGES:-${DEB_TEST_IMAGES_DEFAULT}}"

PACKAGE_CLEANUP_DIR=""
PACKAGE_TARBALL_ARGS=()
PACKAGE_ACTION=""
PACKAGE_TARBALL_PATHS=()
PACKAGE_TEST_DIR=""
PACKAGE_OUTPUT_DIR="${PACKAGE_OUTPUT_DIR:-${ROOT_DIR}/dist/test-packages}"

# usage_info prints the short command summary.
usage_info() {
    cat <<EOF
Usage: ${ARG0} inspect|build|install|images [tarball ...]

Inspect package payload contracts, build and install-test temporary RPM/DEB
packages in the distribution container this runs in, or print the test
images.
EOF
}

# usage prints the short command summary to stderr and exits with a usage error.
usage() {
    exec 1>&2
    usage_info
    exit 1
}

# help prints the full command and option help.
help() {
    usage_info
    cat <<EOF

Options:
  --package-name name          temporary package name (env: PACKAGE_NAME, default: ${PACKAGE_NAME})
  --package-version version    temporary package version (env: PACKAGE_VERSION, default: ${PACKAGE_VERSION})
  --package-release release    temporary package release (env: PACKAGE_RELEASE, default: ${PACKAGE_RELEASE})
  --package-tarballs globs     tarball globs used when no tarball args are passed (env: PACKAGE_TARBALLS)
  --package-platform platform  platform fallback when the tarball name does not identify an arch
  --package-component-dir dir  component directory inside each tarball (env: PACKAGE_COMPONENT_DIR)
  --rpm-builder-image image    RPM builder image (env: RPM_BUILDER_IMAGE, default: ${RPM_BUILDER_IMAGE})
  --rpm-test-images images     space-separated RPM install validation images (env: RPM_TEST_IMAGES)
  --deb-builder-image image    DEB builder image (env: DEB_BUILDER_IMAGE, default: ${DEB_BUILDER_IMAGE})
  --deb-test-images images     space-separated DEB install validation images (env: DEB_TEST_IMAGES)
  -h, --help                   show this help message

Environment:
  DOCKER_HUB_REGISTRY     registry to pull the Docker Hub (Ubuntu) images from
                          (default: docker.io)
  PACKAGE_TEST_IMAGE      build and install: the image this runs in, pinned by
                          digest; build needs the RPM or DEB builder image,
                          install one of the RPM or DEB test images
  PACKAGE_OUTPUT_DIR      where build writes the packages and install reads
                          them (default: ${PACKAGE_OUTPUT_DIR})
  PACKAGE_WORK_ROOT       directory for temporary work directories
                          (default: ${PACKAGE_WORK_ROOT})

Examples:
  ${ARG0} inspect dist/dcgm_exporter-linux-x86-64-${PACKAGE_VERSION}.tar.gz
  task test:package IMAGE="\$(${ARG0} images | head -n1)" STEP=build
EOF
    exit 0
}

# need_value fails when an option that requires a value is missing one.
need_value() {
    local option="${1}"
    local value="${2:-}"
    [[ -n "${value}" ]] || die "No value supplied for ${option}"
}

# flags parses command-line options and records positional tarball paths.
flags() {
    case "${1:-}" in
        inspect|build|install|images)
            PACKAGE_ACTION="$1"
            shift
            ;;
    esac

    while [[ $# -gt 0 ]]; do
        case "$1" in
            --package-name)
                need_value "$1" "${2:-}"
                PACKAGE_NAME="$2"
                shift 2
                ;;
            --package-version)
                need_value "$1" "${2:-}"
                PACKAGE_VERSION="$2"
                shift 2
                ;;
            --package-release)
                need_value "$1" "${2:-}"
                PACKAGE_RELEASE="$2"
                shift 2
                ;;
            --package-tarballs)
                need_value "$1" "${2:-}"
                PACKAGE_TARBALLS="$2"
                shift 2
                ;;
            --package-platform)
                need_value "$1" "${2:-}"
                PACKAGE_PLATFORM="$2"
                shift 2
                ;;
            --package-component-dir)
                need_value "$1" "${2:-}"
                PACKAGE_COMPONENT_DIR="$2"
                shift 2
                ;;
            --rpm-builder-image)
                need_value "$1" "${2:-}"
                RPM_BUILDER_IMAGE="$2"
                shift 2
                ;;
            --rpm-test-images)
                need_value "$1" "${2:-}"
                RPM_TEST_IMAGES="$2"
                shift 2
                ;;
            --deb-builder-image)
                need_value "$1" "${2:-}"
                DEB_BUILDER_IMAGE="$2"
                shift 2
                ;;
            --deb-test-images)
                need_value "$1" "${2:-}"
                DEB_TEST_IMAGES="$2"
                shift 2
                ;;
            -h|--help|help)
                help
                ;;
            -*)
                die "Unsupported option ${1}"
                ;;
            *)
                PACKAGE_TARBALL_ARGS+=("$1")
                shift
                ;;
        esac
    done
}

# cleanup removes the temporary package build workspace.
cleanup() {
    if [[ -n "${PACKAGE_CLEANUP_DIR}" ]]; then
        rm -rf "${PACKAGE_CLEANUP_DIR}"
    fi
}

# abs_path prints an absolute path rooted at the repository for relative input.
abs_path() {
    local path="${1}"

    if [[ "${path}" = /* ]]; then
        printf '%s\n' "${path}"
    else
        printf '%s/%s\n' "${ROOT_DIR}" "${path}"
    fi
}

# resolve_tarballs prints explicit tarball paths or expands PACKAGE_TARBALLS globs.
resolve_tarballs() {
    local pattern
    local match
    local -a patterns=()
    local -a resolved=()

    if [[ $# -gt 0 ]]; then
        for match in "$@"; do
            [[ -f "${match}" ]] || die "Package tarball not found: ${match}"
            abs_path "${match}"
        done
        return
    fi

    # shellcheck disable=SC2206
    patterns=(${PACKAGE_TARBALLS})
    for pattern in "${patterns[@]}"; do
        while IFS= read -r match; do
            [[ -f "${match}" ]] && resolved+=("${match}")
        done < <(compgen -G "${pattern}" || true)
    done

    if [[ "${#resolved[@]}" -eq 0 ]]; then
        die "No package tarballs found for: ${PACKAGE_TARBALLS}"
    fi

    for match in "${resolved[@]}"; do
        abs_path "${match}"
    done
}

# infer_platform maps a package tarball name to its platform (linux/amd64 or linux/arm64).
infer_platform() {
    local tarball_name="${1}"

    case "${tarball_name}" in
        *linux-sbsa*|*linux-aarch64*|*linux-arm64*)
            printf '%s\n' "linux/arm64"
            ;;
        *linux-x86_64*|*linux-x86-64*|*linux-amd64*)
            printf '%s\n' "linux/amd64"
            ;;
        *)
            printf '%s\n' "${PACKAGE_PLATFORM}"
            ;;
    esac
}

# rpm_arch_for_platform maps a platform to an RPM architecture.
rpm_arch_for_platform() {
    case "${1}" in
        linux/amd64) printf '%s\n' "x86_64" ;;
        linux/arm64) printf '%s\n' "aarch64" ;;
        *) die "Unsupported package platform for RPM: ${1}" ;;
    esac
}

# deb_arch_for_platform maps a platform to a Debian architecture.
deb_arch_for_platform() {
    case "${1}" in
        linux/amd64) printf '%s\n' "amd64" ;;
        linux/arm64) printf '%s\n' "arm64" ;;
        *) die "Unsupported package platform for DEB: ${1}" ;;
    esac
}

# expected_elf_machine prints the readelf machine expected for a platform.
expected_elf_machine() {
    case "${1}" in
        linux/amd64) printf '%s\n' "Advanced Micro Devices X86-64" ;;
        linux/arm64) printf '%s\n' "AArch64" ;;
        *) die "Unsupported package platform for ELF inspection: ${1}" ;;
    esac
}

# needed_libraries prints the binary's direct ELF NEEDED entries.
needed_libraries() {
    local binary="${1}"

    readelf -W -d "${binary}" |
        sed -n 's/.*Shared library: \[\([^]]*\)\].*/\1/p' |
        LC_ALL=C sort
}

# assert_mode checks one installed path's permission bits.
assert_mode() {
    local path="${1}"
    local expected="${2}"
    local actual

    actual="$(stat -c '%a' "${path}")"
    [[ "${actual}" = "${expected}" ]] ||
        die "Expected mode ${expected} for ${path}, got ${actual}"
}

# inspect_metric_presets verifies packaged metric files and archive ownership.
inspect_metric_presets() {
    local component_root="${1}"
    local tarball="${2:-}"
    local metric_path metric_preset tar_listing
    local -a metric_presets

    # in-image.sh owns the preset list, shared with the in-container checks.
    mapfile -t metric_presets < <(bash "${SCRIPT_DIR}/in-image.sh" metric-presets)
    [[ "${#metric_presets[@]}" -gt 0 ]] || die "in-image.sh listed no metric presets"

    for metric_preset in "${metric_presets[@]}"; do
        metric_path="etc/dcgm-exporter/${metric_preset}"
        [[ -f "${component_root}/${metric_path}" ]] ||
            die "Packaged metric preset is missing: ${metric_preset}"
        assert_mode "${component_root}/${metric_path}" 644

        if [[ -n "${tarball}" ]]; then
            tar_listing="$(tar --numeric-owner -tvzf \
                "${tarball}" "${PACKAGE_COMPONENT_DIR}/${metric_path}")"
            [[ "${tar_listing}" =~ ^-rw-r--r--[[:space:]]+0/0[[:space:]] ]] ||
                die "Packaged metric preset is not owned by root: ${metric_preset}"
        fi
    done
}

# assert_systemd_logging rejects the legacy exporter log-file override so the
# packaged unit can retain systemd's default journald output.
assert_systemd_logging() {
    local systemd_unit="${1}"
    local logging_pattern

    logging_pattern='^[[:space:]]*Standard(Output|Error)[[:space:]]*='
    logging_pattern+='[[:space:]]*(append:|file:|truncate:)?/var/log/dcgm-exporter\.log'
    logging_pattern+='([[:space:]]|$)'

    if grep -Eq "${logging_pattern}" "${systemd_unit}"; then
        die "Packaged systemd unit must log through journald"
    fi
}

# inspect_payload checks the archive contract without building distro packages.
inspect_payload() {
    local payload_dir="${1}"
    local platform="${2}"
    local tarball="${3:-}"
    local component_root="${payload_dir}/${PACKAGE_COMPONENT_DIR}"
    local binary="${component_root}/usr/bin/dcgm-exporter"
    local systemd_unit="${component_root}/lib/systemd/system/nvidia-dcgm-exporter.service"
    local expected_machine
    local actual_machine
    local expected_version="DCGM Exporter version ${EXPORTER_VERSION}"
    local actual_version
    local libraries

    [[ -d "${component_root}" ]] || die "Package component directory is missing: ${component_root}"
    if [[ ! -x "${binary}" ]]; then
        log_error "expected executable not found in package payload"
        diagnose_payload_binary "${binary}"
        return 1
    fi

    [[ -f "${component_root}/LICENSE" ]] || die "Packaged LICENSE is missing"
    [[ -s "${component_root}/THIRD_PARTY_NOTICES" ]] || die "Packaged THIRD_PARTY_NOTICES is missing or empty"
    [[ -f "${systemd_unit}" ]] || die "Packaged systemd unit is missing"

    assert_mode "${binary}" 755
    assert_mode "${component_root}/LICENSE" 644
    assert_mode "${component_root}/THIRD_PARTY_NOTICES" 644
    assert_mode "${systemd_unit}" 644

    inspect_metric_presets "${component_root}" "${tarball}"
    assert_systemd_logging "${systemd_unit}"

    expected_machine="$(expected_elf_machine "${platform}")"
    actual_machine="$(readelf -W -h "${binary}" | sed -n 's/^[[:space:]]*Machine:[[:space:]]*//p')"
    [[ "${actual_machine}" = "${expected_machine}" ]] ||
        die "Expected ELF machine ${expected_machine}, got ${actual_machine:-missing}"

    libraries="$(needed_libraries "${binary}")"
    [[ -n "${libraries}" ]] || die "Packaged exporter has no ELF NEEDED libraries"
    grep -Fxq 'libc.so.6' <<< "${libraries}" ||
        die "Packaged exporter does not declare libc.so.6"

    actual_version="$("${binary}" --version)"
    [[ "${actual_version}" = "${expected_version}" ]] ||
        die "Expected version output '${expected_version}', got '${actual_version}'"

    log_info "Payload ELF machine: ${actual_machine}"
    log_info "Payload linked libraries: ${libraries//$'\n'/, }"
    log_info "Payload version: ${actual_version}"
}

# extract_and_inspect_tarball expands one archive and checks its payload.
extract_and_inspect_tarball() {
    local tarball="${1}"
    local destination="${2}"
    local platform

    platform="$(infer_platform "$(basename "${tarball}")")"
    mkdir -p "${destination}"
    tar -xzf "${tarball}" -C "${destination}"
    inspect_payload "${destination}" "${platform}" "${tarball}"
}

# diagnose_payload_binary prints ELF diagnostics for a missing or invalid payload binary.
diagnose_payload_binary() {
    local binary="${1}"

    log_info "---- payload binary diagnostics: ${binary}"
    if command -v file >/dev/null 2>&1; then
        file "${binary}" || true
    fi
    if command -v ldd >/dev/null 2>&1; then
        ldd "${binary}" || true
    fi
    if command -v readelf >/dev/null 2>&1; then
        readelf -W -d "${binary}" || true
        readelf -W --version-info "${binary}" 2>/dev/null \
            | sed -n '/Name: /p' \
            | sort -u || true
    fi
    log_info "---- end diagnostics"
}

# write_rpm_spec writes the temporary CI RPM spec file, which copies the
# payload from payload_root at build time.
write_rpm_spec() {
    local spec_path="${1}"
    local payload_etc_dir="${2}"
    local payload_root="${3}"
    local config_lines=""
    local config_file

    # Every file under /etc/dcgm-exporter is a configuration file whose local
    # edits an upgrade keeps. Listing the payload covers files added later.
    while IFS= read -r config_file; do
        config_lines+="%config(noreplace) %attr(0644,root,root) /etc/dcgm-exporter/${config_file}"$'\n'
    done < <(find "${payload_etc_dir}" -maxdepth 1 -type f -printf '%f\n' | LC_ALL=C sort)

    cat > "${spec_path}" <<EOF
Name:           ${PACKAGE_NAME}
Version:        ${PACKAGE_VERSION}
Release:        ${PACKAGE_RELEASE}%{?dist}
Summary:        NVIDIA DCGM Exporter
License:        Apache-2.0
URL:            https://github.com/NVIDIA/dcgm-exporter
AutoReqProv:    yes

%description
NVIDIA DCGM Exporter exposes NVIDIA DCGM GPU metrics in Prometheus text format.

%install
rm -rf %{buildroot}
mkdir -p %{buildroot}
cp -a "${payload_root}/${PACKAGE_COMPONENT_DIR}/." %{buildroot}/

%files
%license /LICENSE
%license /THIRD_PARTY_NOTICES
/usr/bin/dcgm-exporter
%dir %attr(0755,root,root) /etc/dcgm-exporter
${config_lines%$'\n'}
/lib/systemd/system/nvidia-dcgm-exporter.service
EOF
}

# prepare_rpm_context writes the RPM build context: the payload, a copy whose
# config.yaml differs, and the two spec files. payload_root is the path of
# context_dir/payload that the spec files copy from.
prepare_rpm_context() {
    local payload_dir="${1}"
    local context_dir="${2}"
    local payload_root="${3}"

    rm -rf "${context_dir}"
    mkdir -p "${context_dir}/payload"
    cp -a "${payload_dir}/${PACKAGE_COMPONENT_DIR}" "${context_dir}/payload/${PACKAGE_COMPONENT_DIR}"
    write_rpm_spec "${context_dir}/package.spec" \
        "${context_dir}/payload/${PACKAGE_COMPONENT_DIR}/etc/dcgm-exporter" "${payload_root}"

    mkdir -p "${context_dir}/payload-newer"
    cp -a "${payload_dir}/${PACKAGE_COMPONENT_DIR}" "${context_dir}/payload-newer/${PACKAGE_COMPONENT_DIR}"
    echo "# new default" >> "${context_dir}/payload-newer/${PACKAGE_COMPONENT_DIR}/etc/dcgm-exporter/config.yaml"
    sed -e 's/^Version:.*/&.1/' -e "s|cp -a \"${payload_root}/|cp -a \"${payload_root}-newer/|" \
        "${context_dir}/package.spec" > "${context_dir}/package-newer.spec"
}

# write_deb_control writes the temporary CI Debian control file.
write_deb_control() {
    local control_path="${1}"
    local deb_arch="${2}"

    cat > "${control_path}" <<EOF
Package: ${PACKAGE_NAME}
Version: ${PACKAGE_VERSION}-${PACKAGE_RELEASE}
Section: utils
Priority: optional
Architecture: ${deb_arch}
Maintainer: NVIDIA <dcgm@nvidia.com>
Depends: libc6
Description: NVIDIA DCGM Exporter
 NVIDIA DCGM Exporter exposes NVIDIA DCGM GPU metrics in Prometheus text format.
EOF
}

# prepare_deb_context writes the DEB build context: the payload and the
# control file.
prepare_deb_context() {
    local deb_arch="${1}"
    local payload_dir="${2}"
    local context_dir="${3}"

    rm -rf "${context_dir}"
    mkdir -p "${context_dir}/payload"
    cp -a "${payload_dir}/${PACKAGE_COMPONENT_DIR}" "${context_dir}/payload/${PACKAGE_COMPONENT_DIR}"
    write_deb_control "${context_dir}/control" "${deb_arch}"
}

# deb_file_name prints the temporary Debian package file name for deb_arch.
deb_file_name() {
    printf '%s\n' "${PACKAGE_NAME}_${PACKAGE_VERSION}-${PACKAGE_RELEASE}_${1}.deb"
}

# machine_platform prints the platform of the machine this runs on.
machine_platform() {
    case "$(uname -m)" in
        x86_64) printf '%s\n' "linux/amd64" ;;
        aarch64|arm64) printf '%s\n' "linux/arm64" ;;
        *) die "Unsupported machine: $(uname -m)" ;;
    esac
}

# require_listed_image fails unless PACKAGE_TEST_IMAGE, the image this runs
# in, has the digest of one of the space-separated images in $1. The digest
# names the image whatever registry or mirror it was pulled through.
require_listed_image() {
    local digest image
    local -a images=()

    [[ -n "${PACKAGE_TEST_IMAGE:-}" ]] || die "PACKAGE_TEST_IMAGE is required: the image this runs in"
    digest="${PACKAGE_TEST_IMAGE##*@}"
    [[ "${digest}" =~ ^sha256:[0-9a-f]{64}$ ]] ||
        die "PACKAGE_TEST_IMAGE must be pinned by digest: ${PACKAGE_TEST_IMAGE}"

    read -r -a images <<< "${1//$'\n'/ }"
    for image in "${images[@]}"; do
        if [[ "${image##*@}" == "${digest}" ]]; then
            log_info "Test image: ${image}"
            return 0
        fi
    done
    die "${PACKAGE_TEST_IMAGE} is not one of the images allowed here: ${1}"
}

# package_kind prints rpm or deb for the distribution this runs in.
package_kind() {
    if has_command dnf; then
        printf '%s\n' rpm
    elif has_command apt-get; then
        printf '%s\n' deb
    else
        die "build and install need dnf or apt-get: this is not an RPM or DEB distribution"
    fi
}

# build_tarball_package builds the temporary package for one tarball into
# PACKAGE_OUTPUT_DIR/<kind> with the builder image's own tools.
build_tarball_package() {
    local tarball="${1}"
    local tmpdir="${2}"
    local kind="${3}"
    local platform="${4}"
    local tarball_name work_dir payload_dir out_dir deb_arch

    tarball_name="$(basename "${tarball}")"
    work_dir="${tmpdir}/${tarball_name%.tar.gz}"
    payload_dir="${work_dir}/payload"
    out_dir="${PACKAGE_OUTPUT_DIR}/${kind}"
    rm -rf "${out_dir}"
    log_info "==> Unpacking ${tarball}"
    mkdir -p "${payload_dir}"
    tar -xzf "${tarball}" -C "${payload_dir}"

    # Only the release recipes use this manifest.
    rm -f "${payload_dir}/${PACKAGE_COMPONENT_DIR}/usr/share/dcgm-exporter/packaging/runtime-dependencies.json"

    if [[ "${kind}" = rpm ]]; then
        prepare_rpm_context "${payload_dir}" "${work_dir}/context" "${work_dir}/context/payload"

        RPM_ARCH="$(rpm_arch_for_platform "${platform}")" \
            bash "${SCRIPT_DIR}/in-image.sh" build-rpm "${work_dir}/context" "${out_dir}"
    else
        deb_arch="$(deb_arch_for_platform "${platform}")"
        prepare_deb_context "${deb_arch}" "${payload_dir}" "${work_dir}/context"

        PACKAGE_COMPONENT_DIR="${PACKAGE_COMPONENT_DIR}" PACKAGE_FILE="$(deb_file_name "${deb_arch}")" \
            bash "${SCRIPT_DIR}/in-image.sh" build-deb "${work_dir}/context" "${out_dir}"
    fi

    log_info "Built packages in ${out_dir}:"
    find "${out_dir}" -type f -name "*.${kind}" | sort
}

# build_action builds the package for this machine's architecture in the
# builder image, then install-tests it here. Check that exactly one tarball
# matches before changing the output directory.
build_action() {
    local kind tarball builder platform tarball_platform selected=""

    kind="$(package_kind)"
    if [[ "${kind}" = rpm ]]; then
        builder="${RPM_BUILDER_IMAGE}"
    else
        builder="${DEB_BUILDER_IMAGE}"
    fi
    require_listed_image "${builder}"

    platform="$(machine_platform)"
    for tarball in "${PACKAGE_TARBALL_PATHS[@]}"; do
        tarball_platform="$(infer_platform "$(basename "${tarball}")")"
        if [[ "${tarball_platform}" != "${platform}" ]]; then
            log_info "Skipping ${tarball}: it is for ${tarball_platform}, not this machine"
            continue
        fi
        [[ -z "${selected}" ]] || die "Multiple package tarballs for ${platform}: ${selected}, ${tarball}"
        selected="${tarball}"
    done
    [[ -n "${selected}" ]] || die "No package tarball for ${platform}"

    build_tarball_package "${selected}" "${PACKAGE_TEST_DIR}" "${kind}" "${platform}"
    install_action
}

# install_action install-tests the packages in PACKAGE_OUTPUT_DIR for this
# machine's architecture in this container. It installs no build tools.
install_action() {
    local kind platform dir rpm_arch deb_arch package newer

    kind="$(package_kind)"
    platform="$(machine_platform)"
    dir="${PACKAGE_OUTPUT_DIR}/${kind}"
    [[ -d "${dir}" ]] || die "No ${kind} packages in ${dir}; run build first"

    if [[ "${kind}" = rpm ]]; then
        require_listed_image "${RPM_TEST_IMAGES}"
        rpm_arch="$(rpm_arch_for_platform "${platform}")"

        [[ -d "${dir}/newer" ]] || die "No newer RPM package in ${dir}/newer; run build first"
        package="$(find "${dir}" -maxdepth 1 -type f -name "*.${rpm_arch}.rpm" | sort | head -n1)"
        newer="$(find "${dir}/newer" -maxdepth 1 -type f -name "*.${rpm_arch}.rpm" | sort | head -n1)"
        [[ -n "${package}" && -n "${newer}" ]] || die "No ${rpm_arch} RPM packages in ${dir}; run build first"

        PACKAGE_NAME="${PACKAGE_NAME}" EXPECTED_VERSION="${EXPORTER_VERSION}" \
            bash "${SCRIPT_DIR}/in-image.sh" check-rpm "${package}" "${newer}"
    else
        require_listed_image "${DEB_TEST_IMAGES}"
        deb_arch="$(deb_arch_for_platform "${platform}")"

        package="$(find "${dir}" -maxdepth 1 -type f -name "*_${deb_arch}.deb" | sort | head -n1)"
        [[ -n "${package}" ]] || die "No ${deb_arch} DEB package in ${dir}; run build first"

        PACKAGE_NAME="${PACKAGE_NAME}" EXPECTED_VERSION="${EXPORTER_VERSION}" \
            bash "${SCRIPT_DIR}/in-image.sh" check-deb "${package}"
    fi
}

# validate_configuration checks package settings and action-specific inputs.
validate_configuration() {
    local command
    local -a commands=(find grep readelf sed sort stat tar)

    [[ -n "${PACKAGE_COMPONENT_DIR}" ]] || die "PACKAGE_COMPONENT_DIR is required"
    [[ "${PACKAGE_COMPONENT_DIR}" != */* ]] || die "PACKAGE_COMPONENT_DIR must not contain slashes"
    [[ -d "${PACKAGE_WORK_ROOT}" ]] || die "PACKAGE_WORK_ROOT does not exist: ${PACKAGE_WORK_ROOT}"

    # build and install do not use readelf or stat before they install them.
    if [[ "${PACKAGE_ACTION}" = build || "${PACKAGE_ACTION}" = install ]]; then
        commands=(find grep sed sort tar uname)
        [[ "$(id -u)" -eq 0 ]] || die "${PACKAGE_ACTION} installs packages: run it as root in a distribution container"
    fi
    for command in "${commands[@]}"; do
        require_command "${command}"
    done

}

# resolve_package_tarballs expands inputs and creates the temporary workspace.
resolve_package_tarballs() {
    local resolved_tarballs

    if ! resolved_tarballs="$(cd "${ROOT_DIR}" && resolve_tarballs "${PACKAGE_TARBALL_ARGS[@]}")"; then
        exit 1
    fi
    mapfile -t PACKAGE_TARBALL_PATHS <<< "${resolved_tarballs}"
    [[ "${#PACKAGE_TARBALL_PATHS[@]}" -gt 0 && -n "${PACKAGE_TARBALL_PATHS[0]}" ]] \
        || die "No package tarballs found for: ${PACKAGE_TARBALLS}"
    PACKAGE_TEST_DIR="$(mktemp -d "${PACKAGE_WORK_ROOT%/}/.test-package.XXXXXX")"
    PACKAGE_CLEANUP_DIR="${PACKAGE_TEST_DIR}"
    trap cleanup EXIT
}

# inspect_tarballs checks each resolved payload without building packages.
inspect_tarballs() {
    local index=0
    local tarball

    for tarball in "${PACKAGE_TARBALL_PATHS[@]}"; do
        index=$((index + 1))
        log_info "==> Inspecting $(basename "${tarball}")"
        extract_and_inspect_tarball "${tarball}" "${PACKAGE_TEST_DIR}/inspect-${index}"
    done
}

# main dispatches the selected package inspection or installation.
main() {
    if [[ "${PACKAGE_ACTION}" = "images" ]]; then
        local -a images=()
        read -r -a images <<< "${RPM_TEST_IMAGES//$'\n'/ } ${DEB_TEST_IMAGES//$'\n'/ }"
        printf '%s\n' "${images[@]}"
        return
    fi

    [[ -n "${PACKAGE_ACTION}" ]] || usage

    validate_configuration
    if [[ "${PACKAGE_ACTION}" = "install" ]]; then
        install_action
        return
    fi

    resolve_package_tarballs

    log_info "Package name: ${PACKAGE_NAME}"
    log_info "Package version: ${PACKAGE_VERSION}-${PACKAGE_RELEASE}"

    case "${PACKAGE_ACTION}" in
        inspect) inspect_tarballs ;;
        build) build_action ;;
        *)
            die "Unsupported package action: ${PACKAGE_ACTION}"
            ;;
    esac
}

flags "$@"
main
