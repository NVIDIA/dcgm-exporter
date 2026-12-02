#!/usr/bin/env bash
# Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.

# Copy the third-party notices out of a built exporter image and check that
# they are not empty. Run it through task build:image:notices. It takes no
# arguments, only these environment variables:
#
#   ARCH       architecture of the image to read
#   IMAGE_REF  image to read; it must already be in the local Docker store
#
# The notices are written to dist/notices/THIRD_PARTY_NOTICES-linux-<ARCH>.

set -euo pipefail

NOTICE_CONTAINER=""

# remove_container removes the container the notices were copied from.
remove_container() {
    if [[ -n "${NOTICE_CONTAINER}" ]]; then
        docker rm -f "${NOTICE_CONTAINER}" >/dev/null 2>&1 || true
    fi
}

# main copies /licenses/THIRD_PARTY_NOTICES from the image and checks it.
main() {
    if [[ "$#" -ne 0 ]]; then
        echo "usage: ARCH=<arch> IMAGE_REF=<image> $(basename "$0")" >&2
        exit 2
    fi

    : "${ARCH:?ARCH is required}"
    : "${IMAGE_REF:?IMAGE_REF is required}"

    local notice_path="dist/notices/THIRD_PARTY_NOTICES-linux-${ARCH}"

    mkdir -p "$(dirname "${notice_path}")"
    trap remove_container EXIT
    NOTICE_CONTAINER="$(docker create --pull=never --platform "linux/${ARCH}" "${IMAGE_REF}")"
    docker cp "${NOTICE_CONTAINER}:/licenses/THIRD_PARTY_NOTICES" "${notice_path}"

    if [[ ! -s "${notice_path}" ]]; then
        echo "ERROR: ${IMAGE_REF} has empty third-party notices" >&2
        exit 1
    fi

    echo "Copied the notices from ${IMAGE_REF} to ${notice_path}"
}

main "$@"
