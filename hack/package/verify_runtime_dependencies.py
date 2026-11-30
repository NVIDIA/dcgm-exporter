#!/usr/bin/env python3
# Copyright (c) 2026, NVIDIA CORPORATION. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""Check an immutable release archive and its native package dependencies."""

from __future__ import annotations

import argparse
import hashlib
import json
import re
import subprocess
import sys
import tarfile
from pathlib import Path, PurePosixPath

MEMBER = "dcgm_exporter/usr/share/dcgm-exporter/packaging/runtime-dependencies.json"
MAX_MANIFEST_BYTES = 16 * 1024
VERSION = re.compile(
    r"(?:(?P<epoch>[0-9]+):)?(?P<version>[0-9][A-Za-z0-9.+~^_]*)-(?P<release>[A-Za-z0-9.+~_]+)"
)
MANIFEST_VERSION = re.compile(
    r"(?P<epoch>[0-9]+):(?P<major>[0-9]+)\.(?P<minor>[0-9]+)"
    r"\.[0-9][A-Za-z0-9.+~]*-[0-9][A-Za-z0-9.+~]*"
)
DEB_RELATION = re.compile(
    r"([a-z0-9][a-z0-9+.-]*)(?:\s*\(\s*(<<|<=|=|>=|>>)\s*([^\s()]+)\s*\))?"
)

RPM_RANGE = re.compile(r"\(([a-z0-9][a-z0-9+.-]*) >= ([^\s()]+) with \1 < ([^\s()]+)\)")


def run(*command: str) -> str:
    """Run a native metadata query without a shell or package installation."""
    result = subprocess.run(command, capture_output=True, text=True, timeout=60)
    if result.returncode:
        raise ValueError(f"{command[0]} metadata query failed: {result.stderr.strip()}")
    return result.stdout.rstrip("\n")


def unique_object(pairs: list[tuple[str, object]]) -> dict:
    """Reject duplicate JSON fields rather than choosing the last value."""
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError(f"manifest contains duplicate field {key}")
        result[key] = value
    return result


def version_parts(value: str) -> tuple[int, str, str]:
    """Accept bounded native EVRs without shell, control, or RPM macro syntax."""
    match = (
        VERSION.fullmatch(value)
        if isinstance(value, str) and len(value) <= 256
        else None
    )
    if match is None:
        raise ValueError("unsupported exact native version")
    return int(match["epoch"] or "0"), match["version"], match["release"]


def read_manifest(archive: Path) -> dict:
    """Read exactly one regular, bounded manifest without extracting the archive."""
    payload = None
    with tarfile.open(archive, "r|*") as source:
        for index, member in enumerate(source):
            if index >= 100000:
                raise ValueError("archive has too many members")
            member_path = PurePosixPath(member.name)
            if member_path.is_absolute() or ".." in member_path.parts:
                raise ValueError("archive contains an unsafe member path")
            normalized = str(member_path)
            if member_path in PurePosixPath(MEMBER).parents and not member.isdir():
                raise ValueError("manifest parent is not a directory")
            if normalized != MEMBER:
                continue
            if payload is not None:
                raise ValueError("archive contains duplicate manifest members")
            if member.name != MEMBER or not member.isfile():
                raise ValueError(
                    "manifest must be a regular member at the exact archive path"
                )
            if not 0 < member.size <= MAX_MANIFEST_BYTES:
                raise ValueError("manifest must contain 1 through 16384 bytes")
            stream = source.extractfile(member)
            if stream is None:
                raise ValueError("cannot read manifest member")
            with stream:
                payload = stream.read(MAX_MANIFEST_BYTES + 1)
            if len(payload) != member.size:
                raise ValueError("manifest member is truncated")

    if payload is None:
        raise ValueError(f"archive is missing {MEMBER}")
    return validate_manifest(json.loads(payload, object_pairs_hook=unique_object))


def validate_manifest(manifest: object) -> dict:
    """Require the same schema and literal version syntax as the native release recipe."""
    if not isinstance(manifest, dict) or set(manifest) != {
        "schema_version",
        "dcgm_deb_version",
        "dcgm_rpm_evr",
    }:
        raise ValueError("manifest must contain exactly the three schema 1 fields")
    if type(manifest["schema_version"]) is not int or manifest["schema_version"] != 1:
        raise ValueError("manifest schema_version must be integer 1")
    for field in ("dcgm_deb_version", "dcgm_rpm_evr"):
        version = manifest[field]
        if (
            not isinstance(version, str)
            or len(version) > 256
            or not MANIFEST_VERSION.fullmatch(version)
        ):
            raise ValueError(f"manifest {field}: expected epoch:version-release")
    return manifest


def next_minor(version: str) -> str:
    """Return the exclusive upper bound for a validated manifest version."""
    parts = MANIFEST_VERSION.fullmatch(version)
    return f"{parts['epoch']}:{parts['major']}.{int(parts['minor']) + 1}~"


def equal_version(actual: str, expected: str, kind: str) -> bool:
    """Compare native versions with the package format's own version comparator."""
    left = version_parts(actual)
    right = version_parts(expected)
    if kind == "deb":
        result = subprocess.run(
            ["dpkg", "--compare-versions", actual, "eq", expected],
            capture_output=True,
            timeout=60,
        )
        if result.returncode not in (0, 1):
            raise ValueError("dpkg version comparison failed")
        return result.returncode == 0
    if left[0] != right[0]:
        return False
    for first, second in zip(left[1:], right[1:]):
        # version_parts rejects characters that could change the RPM Lua expression.
        if (
            run("rpm", "--eval", f'%{{lua:print(rpm.vercmp("{first}", "{second}"))}}')
            != "0"
        ):
            return False
    return True


def deb_relations(package: Path, field: str) -> list[tuple[str, str, str]]:
    """Read DCGM relationships, rejecting alternatives and restrictions on them."""
    relationships = []
    for group in run("dpkg-deb", "-f", str(package), field).split(","):
        if "datacenter-gpu-manager" not in group:
            continue
        match = DEB_RELATION.fullmatch(group.strip())
        if match is None:
            raise ValueError(f"{field}: unsupported DCGM relationship or alternative")
        relationships.append((match[1], match[2] or "", match[3] or ""))
    return relationships


def rpm_relations(
    package: Path, tag: str, package_name: str, package_version: str, architecture: str
) -> list[tuple[str, str, str]]:
    """Query each RPM relationship's name, comparison flags and full EVR."""
    query = f"[%{{{tag}NAME}}\t%{{{tag}FLAGS:depflags}}\t%{{{tag}VERSION}}\n]"
    relationships = []
    self_names = {f"config({package_name})"} if tag in ("REQUIRE", "PROVIDE") else set()
    if tag == "PROVIDE":
        self_names.add(package_name)
        isa = {"x86_64": "x86-64", "aarch64": "aarch-64"}.get(architecture)
        if isa:
            self_names.add(f"{package_name}({isa})")
    for line in run("rpm", "-qp", "--qf", query, str(package)).splitlines():
        if "datacenter-gpu-manager" not in line:
            continue
        columns = line.split("\t")
        # RPM creates these entries for the exporter itself.
        if (
            package_name == "datacenter-gpu-manager-exporter"
            and len(columns) == 3
            and columns[0] in self_names
            and columns[1] == "="
            and equal_version(columns[2], package_version, "rpm")
        ):
            continue
        if len(columns) != 3:
            raise ValueError(f"{tag}: unsupported DCGM relationship")
        name, operator, version = columns
        bounds = RPM_RANGE.fullmatch(name)
        if bounds and tag in ("REQUIRE", "RECOMMEND") and not (operator or version):
            package, floor, ceiling = bounds.groups()
            relationships.extend(((package, ">=", floor), (package, "<", ceiling)))
        elif re.fullmatch(r"[a-z0-9][a-z0-9+.-]*", name) and operator not in (
            ">=",
            "<",
        ):
            relationships.append((name, operator, version))
        else:
            raise ValueError(f"{tag}: unsupported DCGM relationship")
    return relationships


def check_relations(
    actual: list[tuple[str, str, str]],
    expected: tuple[str, str] | None,
    kind: str,
    field: str,
) -> None:
    """Require both DCGM bounds and preserve unrelated dependencies."""
    if expected is None:
        if actual:
            raise ValueError(
                f"{field}: unexpected DCGM relationship strength: {actual}"
            )
        return
    name, floor = expected
    ceiling = next_minor(floor)
    upper_operator = "<<" if kind == "deb" else "<"
    actual = sorted(actual)
    if (
        len(actual) != 2
        or actual[0] != (name, upper_operator, ceiling)
        or actual[1][:2] != (name, ">=")
        or not equal_version(actual[1][2], floor, kind)
    ):
        raise ValueError(
            f"{field}: expected {name} >= {floor} and < {ceiling}; actual {actual}"
        )


def inspect_deb(
    package: Path, core: tuple[str, str], proprietary: tuple[str, str]
) -> tuple[str, str, str, list[str]]:
    """Check DEB dependency fields and return package identity and paths."""
    name, version, architecture = (
        run("dpkg-deb", "-f", str(package), field)
        for field in ("Package", "Version", "Architecture")
    )
    fields = [
        ("Depends", core),
        ("Recommends", proprietary),
        ("Pre-Depends", None),
        ("Suggests", None),
        ("Enhances", None),
        ("Conflicts", None),
        ("Breaks", None),
        ("Replaces", None),
        ("Provides", None),
    ]
    for field, expected in fields:
        check_relations(deb_relations(package, field), expected, "deb", field)
    paths = [
        line.split(maxsplit=5)[-1].split(" -> ", 1)[0]
        for line in run("dpkg-deb", "--contents", str(package)).splitlines()
    ]

    return name, version, architecture, paths


def inspect_rpm(
    package: Path, core: tuple[str, str], proprietary: tuple[str, str]
) -> tuple[str, str, str, list[str]]:
    """Check RPM dependency tags and return package identity and paths."""
    identity = run(
        "rpm",
        "-qp",
        "--qf",
        "%{NAME}\n%{EPOCHNUM}:%{VERSION}-%{RELEASE}\n%{ARCH}",
        str(package),
    ).splitlines()
    if len(identity) != 3:
        raise ValueError("RPM returned invalid package identity")
    name, version, architecture = identity
    fields = [
        ("REQUIRE", core),
        ("RECOMMEND", proprietary),
        ("SUGGEST", None),
        ("SUPPLEMENT", None),
        ("ENHANCE", None),
        ("CONFLICT", None),
        ("OBSOLETE", None),
        ("PROVIDE", None),
    ]
    for field, expected in fields:
        check_relations(
            rpm_relations(package, field, name, version, architecture),
            expected,
            "rpm",
            field,
        )
    paths = run("rpm", "-qpl", str(package)).splitlines()
    return name, version, architecture, paths


def inspect_package(args: argparse.Namespace, manifest: dict) -> dict:
    """Verify explicit candidate identity, dependency strength, and installed paths."""
    package = args.package.resolve(strict=True)
    kind = package.suffix.removeprefix(".")
    if kind not in ("deb", "rpm"):
        raise ValueError("package must have a .deb or .rpm suffix")
    expected_version = manifest["dcgm_deb_version" if kind == "deb" else "dcgm_rpm_evr"]
    major = version_parts(expected_version)[1].split(".")[0]
    core = (f"datacenter-gpu-manager-{major}-core", expected_version)
    proprietary = (f"datacenter-gpu-manager-{major}-proprietary", expected_version)

    inspect_native = inspect_deb if kind == "deb" else inspect_rpm
    name, version, architecture, paths = inspect_native(package, core, proprietary)

    if (
        name != args.package_name
        or architecture != args.architecture
        or not equal_version(version, args.package_version, kind)
    ):
        raise ValueError(
            f"candidate identity mismatch: actual {name} {version} {architecture}; expected {args.package_name} {args.package_version} {args.architecture}"
        )
    if any(
        re.search(r"(^|/)runtime-dependencies[.]json($| -> | link to )", path)
        for path in paths
    ):
        raise ValueError("package installs the build-only runtime dependency manifest")
    return {
        "package": str(package),
        "package_sha256": digest(package),
        "name": name,
        "version": version,
        "architecture": architecture,
        "core": list(core),
        "recommends": list(proprietary),
    }


def digest(path: Path) -> str:
    """Hash the exact input bytes for the validation record."""
    checksum = hashlib.sha256()
    with path.open("rb") as source:
        for block in iter(lambda: source.read(1024 * 1024), b""):
            checksum.update(block)
    return checksum.hexdigest()


def read_archive_record(archive: Path | None, receipt: Path | None) -> dict:
    """Read a source archive or reuse the validated record from the publication job."""
    if receipt is None:
        archive = archive.resolve(strict=True)
        return {
            "archive": str(archive),
            "archive_sha256": digest(archive),
            "manifest": read_manifest(archive),
        }
    record = json.loads(
        receipt.read_text(encoding="utf-8"), object_pairs_hook=unique_object
    )
    if (
        not isinstance(record, dict)
        or not isinstance(record.get("archive"), str)
        or not isinstance(record.get("archive_sha256"), str)
        or not re.fullmatch(r"[0-9a-f]{64}", record["archive_sha256"])
    ):
        raise ValueError("invalid source archive receipt")
    validate_manifest(record.get("manifest"))
    return record


def main() -> int:
    """Validate one archive, or one exact native package against that archive."""
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    for command in ("archive", "package"):
        mode = commands.add_parser(command)
        if command == "archive":
            mode.add_argument("--archive", required=True, type=Path)
        else:
            source = mode.add_mutually_exclusive_group(required=True)
            source.add_argument("--archive", type=Path)
            source.add_argument(
                "--archive-receipt", type=Path, help="trusted publication receipt"
            )
            mode.add_argument("--package", required=True, type=Path)
            mode.add_argument("--package-name", required=True)
            mode.add_argument(
                "--package-version",
                required=True,
                help="full DEB version or RPM epoch:version-release",
            )
            mode.add_argument(
                "--architecture",
                required=True,
                help="native package architecture, e.g. amd64 or x86_64",
            )
    args = parser.parse_args()
    try:
        receipt = getattr(args, "archive_receipt", None)
        record = read_archive_record(args.archive, receipt)
        if args.command == "package":
            record.update(inspect_package(args, record["manifest"]))
        print(json.dumps(record, sort_keys=True))
    except (OSError, ValueError, tarfile.TarError, subprocess.SubprocessError) as error:
        parser.exit(
            1, f"runtime dependency verification: {args.archive or receipt}: {error}\n"
        )
    return 0


if __name__ == "__main__":
    sys.exit(main())
