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

# Derive the CI product image references used by the build, manifest, image
# scan and test package jobs. The tag depends on the pipeline:
#
#   tag pipeline                        the Git tag
#   default branch                      main
#   release branch (rel_*, release/*)   the branch slug
#   merge request, merge train          mr-<merge request iid>
#
# Other branch pipelines push no image. Each tag moves to the newest image, so
# jobs of one pipeline pass the image to each other by digest, not by tag.

set -euo pipefail

# image_version prints the tag for this pipeline's image, without the
# architecture suffix, or fails when this pipeline pushes no image.
image_version() {
    if [[ -n "${CI_COMMIT_TAG:-}" ]]; then
        printf '%s\n' "${CI_COMMIT_TAG}"
        return
    fi

    if [[ -n "${CI_COMMIT_BRANCH:-}" && "${CI_COMMIT_BRANCH}" == "${CI_DEFAULT_BRANCH:-}" ]]; then
        printf 'main\n'
        return
    fi

    if [[ "${CI_COMMIT_BRANCH:-}" =~ ^(rel_.*|release/.*)$ ]]; then
        : "${CI_COMMIT_REF_SLUG:?CI_COMMIT_REF_SLUG is required}"
        printf '%s\n' "${CI_COMMIT_REF_SLUG}"
        return
    fi

    if [[ -n "${CI_MERGE_REQUEST_IID:-}" ]]; then
        printf 'mr-%s\n' "${CI_MERGE_REQUEST_IID}"
        return
    fi

    echo "ERROR: only tag, default branch, release branch and merge request pipelines push an image" >&2
    return 1
}

# configure_e2e_image exports IMAGE_REPOSITORY and IMAGE_VERSION, and, when
# ARCHITECTURE is set, IMAGE_TAG and IMAGE_REF for that architecture's image.
configure_e2e_image() {
    : "${CONTAINER_REGISTRY:?CONTAINER_REGISTRY is required}"
    : "${CONTAINER_IMAGE_NAME:?CONTAINER_IMAGE_NAME is required}"

    IMAGE_REPOSITORY="${CONTAINER_REGISTRY}/${CONTAINER_IMAGE_NAME}"
    IMAGE_VERSION="$(image_version)" || return 1
    export IMAGE_REPOSITORY IMAGE_VERSION

    if [[ -n "${ARCHITECTURE:-}" ]]; then
        IMAGE_TAG="${IMAGE_VERSION}-${ARCHITECTURE}"
        IMAGE_REF="${IMAGE_REPOSITORY}:${IMAGE_TAG}"
        export IMAGE_TAG IMAGE_REF
    fi
}

configure_e2e_image
