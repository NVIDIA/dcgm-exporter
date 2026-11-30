#!/usr/bin/env python3
# Copyright (c) 2026, NVIDIA CORPORATION. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""Generate the release archive's native DCGM dependency manifest."""

from __future__ import annotations

import argparse
import json
import re
import sys
from pathlib import Path

from version_tool.pins import VersioningError, parse_versions_env


def main() -> int:
    """Validate release settings and write deterministic schema 1 metadata."""

    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--versions", required=True, type=Path, help="versions.env input"
    )
    parser.add_argument("--output", required=True, type=Path, help="JSON output path")
    args = parser.parse_args()

    try:
        values = parse_versions_env(args.versions)
        # Both native formats accept these release components without escaping.
        for key, pattern in (
            ("DCGM_VERSION", r"[0-9]+\.[0-9]+\.[0-9]+"),
            ("DCGM_PACKAGE_REVISION", r"[0-9]+"),
        ):
            if not re.fullmatch(pattern, values[key]):
                raise VersioningError(
                    f"{key}: unsupported native package version component"
                )

        release = f"{values['DCGM_VERSION']}-{values['DCGM_PACKAGE_REVISION']}"
        manifest = {
            "schema_version": 1,
            "dcgm_deb_version": f"{values['DCGM_DEB_EPOCH']}:{release}",
            "dcgm_rpm_evr": f"{values['DCGM_RPM_EPOCH']}:{release}",
        }
        args.output.write_text(json.dumps(manifest, indent=2) + "\n", encoding="utf-8")
    except (OSError, VersioningError) as error:
        parser.exit(2, f"runtime dependencies: {error}\n")

    return 0


if __name__ == "__main__":
    sys.exit(main())
