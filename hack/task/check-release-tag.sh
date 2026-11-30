#!/usr/bin/env bash
# Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.

# Check a release tag's form and exporter version. Run it through
# task release:tag:check. It takes no arguments, only these environment
# variables:
#
#   RELEASE_TAG       release tag to check, such as 4.9.0 or 4.9.0.rc1
#   EXPORTER_VERSION  exporter version the tag must be for

set -euo pipefail

# Release tags: X.Y.Z for a production release, X.Y.Z.rcN for a candidate.
readonly RELEASE_TAG_ERE='^(0|[1-9][0-9]*)[.](0|[1-9][0-9]*)[.](0|[1-9][0-9]*)([.]rc([1-9][0-9]*))?$'

# main fails when RELEASE_TAG does not have the release form or is for another
# version than EXPORTER_VERSION.
main() {
    if [[ "$#" -ne 0 ]]; then
        echo "usage: RELEASE_TAG=<tag> EXPORTER_VERSION=<version> $(basename "$0")" >&2
        exit 2
    fi

    : "${RELEASE_TAG:?RELEASE_TAG is required}"
    : "${EXPORTER_VERSION:?EXPORTER_VERSION is required}"

    if ! printf '%s\n' "${RELEASE_TAG}" | grep -Eq "${RELEASE_TAG_ERE}"; then
        echo "ERROR: ${RELEASE_TAG} is not a release tag (X.Y.Z or X.Y.Z.rcN)" >&2
        exit 1
    fi

    # A candidate tag X.Y.Z.rcN is for exporter X.Y.Z.
    local tag_version="${RELEASE_TAG%.rc*}"
    if [[ "${tag_version}" != "${EXPORTER_VERSION}" ]]; then
        echo "ERROR: release tag ${RELEASE_TAG} is for exporter ${tag_version}, expected ${EXPORTER_VERSION}" >&2
        exit 1
    fi

    echo "Release tag ${RELEASE_TAG} matches exporter ${EXPORTER_VERSION}"
}

main "$@"
