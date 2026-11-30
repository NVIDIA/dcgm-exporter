# Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0

# This image validates, but never creates or exports, the Bazel package tar.
# UBI8 is the oldest supported glibc baseline for the host-package binary.
ARG PACKAGE_VALIDATOR_IMAGE=registry.access.redhat.com/ubi8/ubi@sha256:432e88be04b5561187a01fe33429cd2ce7a8408a00f000d8136df368dcab306f
# Hadolint cannot resolve the digest-pinned image supplied through this ARG.
# hadolint ignore=DL3006
FROM ${PACKAGE_VALIDATOR_IMAGE} AS package-validator

ARG TARGETARCH
ADD dist/staged/linux-${TARGETARCH}/package/dcgm_exporter.tar.gz /package-validation/
RUN /package-validation/dcgm_exporter/usr/bin/dcgm-exporter --version \
    && rm -rf /package-validation
