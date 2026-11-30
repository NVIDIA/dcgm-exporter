#!/usr/bin/env python3
# Copyright (c) 2026, NVIDIA CORPORATION. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""Exercise runtime dependency verification with real local DEB/RPM fixtures."""

from __future__ import annotations

import hashlib
import io
import json
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile
from pathlib import Path

VERIFIER = Path(__file__).with_name("verify_runtime_dependencies.py")
MEMBER = "dcgm_exporter/usr/share/dcgm-exporter/packaging/runtime-dependencies.json"
CORE = "datacenter-gpu-manager-4-core"
PROPRIETARY = "datacenter-gpu-manager-4-proprietary"
PACKAGE = "datacenter-gpu-manager-exporter"
PAIRING = "1:4.7.0-2"


def run(*command: str) -> str:
    """Run a real native build command and preserve its failure diagnostics."""
    result = subprocess.run(command, capture_output=True, text=True, timeout=120)
    if result.returncode:
        raise RuntimeError(f"{' '.join(command)}:\n{result.stdout}{result.stderr}")
    return result.stdout


def write_archive(destination: Path, payload: bytes, duplicate: bool = False) -> None:
    """Write an immutable manifest fixture without extracting any files."""
    with tarfile.open(destination, "w:gz") as archive:
        for _ in range(2 if duplicate else 1):
            member = tarfile.TarInfo(MEMBER)
            member.size = len(payload)
            archive.addfile(member, io.BytesIO(payload))


def build_package(root: Path, kind: str, case: str) -> Path:
    """Build a native metadata fixture, never an installable release substitute."""

    def bounds(name, floor, ceiling):
        if kind == "deb":
            return f"{name} (>= {floor}), {name} (<< {ceiling})"
        return f"({name} >= {floor} with {name} < {ceiling})"

    floor = "0:4.7.0-2" if case == "wrong-epoch" else PAIRING
    if case == "equivalent-version":
        floor = "01:4.7.0-02"
    ceiling = "1:4.9~" if case == "wrong-ceiling" else "1:4.8~"
    core = bounds(CORE, floor, ceiling)
    optional = bounds(PROPRIETARY, PAIRING, "1:4.8~")
    if case == "exact":
        core = f"{CORE} (= {floor})" if kind == "deb" else f"{CORE} = {floor}"
    if case == "missing-ceiling":
        core = f"{CORE} (>= {floor})" if kind == "deb" else f"{CORE} >= {floor}"
    if case == "independent-rpm-bounds":
        core = f"{CORE} >= {floor}, {CORE} < 1:4.8~"
    if case == "qualified":
        core = f"{CORE}:any (= {PAIRING})"
    if case == "unversioned":
        core = CORE
    if case == "alternative":
        core = f"{CORE} (>= {floor}) | libc6" if kind == "deb" else f"({core} or libc)"
    if case == "extra-module":
        core += (
            f", datacenter-gpu-manager-4-cuda12 (= {PAIRING})"
            if kind == "deb"
            else f", datacenter-gpu-manager-4-cuda12 = {PAIRING}"
        )
    if case == "hard-proprietary":
        core += f", {optional}"
    extra = (
        f"Provides: {CORE} (= {PAIRING})\n"
        if kind == "deb"
        else f"Provides: {CORE} = {PAIRING}\n"
    )
    if case != "self-satisfying":
        extra = ""
    if kind == "deb":
        control = root / "DEBIAN"
        control.mkdir(parents=True)
        (control / "control").write_text(
            f"Package: {PACKAGE}\nVersion: 4.8.0-1\nArchitecture: amd64\n"
            "Maintainer: Native Fixture <fixture@example.invalid>\n"
            "Description: Local verifier fixture, not a release package\n"
            f"Depends: {core}, libc6\nRecommends: {optional}\n{extra}",
            encoding="utf-8",
        )
        if case == "installed-manifest":
            marker = root / MEMBER.split("/", 1)[1]
            marker.parent.mkdir(parents=True)
            marker.write_text("{}")
        package = root.with_suffix(".deb")
        run("dpkg-deb", "--build", "--root-owner-group", str(root), str(package))
        return package

    for directory in ("BUILD", "BUILDROOT", "RPMS", "SOURCES", "SPECS", "SRPMS"):
        (root / directory).mkdir(parents=True)
    self_config = "4.8.0-2" if case == "wrong-self-config" else "4.8.0-1"
    spec = root / "SPECS/fixture.spec"
    spec.write_text(
        f"Name: {PACKAGE}\nVersion: 4.8.0\nRelease: 1\n"
        "Summary: Local native metadata verifier fixture\nLicense: Apache-2.0\n"
        f"Requires: {core}\nRequires: config({PACKAGE}) = {self_config}\n"
        f"Recommends: {optional}\n{extra}"
        "%description\nLocal verifier fixture, not a release package.\n"
        "%install\nmkdir -p %{buildroot}/etc\n"
        "echo fixture > %{buildroot}/etc/dcgm-exporter-fixture.conf\n"
        + (
            "mkdir -p %{buildroot}/usr/share/dcgm-exporter/packaging\n"
            "touch %{buildroot}/usr/share/dcgm-exporter/packaging/runtime-dependencies.json\n"
            if case == "installed-manifest"
            else ""
        )
        + "%files\n%config(noreplace) /etc/dcgm-exporter-fixture.conf\n"
        + (
            "/usr/share/dcgm-exporter/packaging/runtime-dependencies.json\n"
            if case == "installed-manifest"
            else ""
        ),
        encoding="utf-8",
    )
    run("rpmbuild", "--define", f"_topdir {root}", "-bb", str(spec))
    packages = list((root / "RPMS").rglob("*.rpm"))
    if len(packages) != 1:
        raise RuntimeError("fixture build must produce exactly one RPM")
    return packages[0]


def verify(label: str, command: list[str], error: str | None = None) -> None:
    """Assert the CLI result and diagnostic for one named native contract case."""
    result = subprocess.run(
        [sys.executable, str(VERIFIER), *command],
        capture_output=True,
        text=True,
        timeout=120,
    )
    if error is None:
        if result.returncode or not json.loads(result.stdout).get("manifest"):
            raise RuntimeError(
                f"{label}: expected acceptance\n{result.stdout}{result.stderr}"
            )
    elif result.returncode == 0 or error not in result.stderr:
        raise RuntimeError(
            f"{label}: expected rejection containing {error!r}\n{result.stdout}{result.stderr}"
        )
    if error is None and command[0] == "package":
        receipt = json.loads(result.stdout)
        package = Path(command[command.index("--package") + 1])
        expected = {
            "name": PACKAGE,
            "architecture": command[command.index("--architecture") + 1],
            "package_sha256": hashlib.sha256(package.read_bytes()).hexdigest(),
            "core": [CORE, PAIRING],
            "recommends": [PROPRIETARY, PAIRING],
        }
        if any(receipt.get(key) != value for key, value in expected.items()):
            raise RuntimeError(f"{label}: incomplete or incorrect package receipt")
    print(f"PASS {label}", flush=True)


def check_manifest_generator(root: Path) -> None:
    """Check that the generator keeps distinct DEB and RPM epochs."""
    versions = root / "versions.env"
    source = (VERIFIER.parents[1] / "versions.env").read_text()
    for key, epoch in (("DCGM_DEB_EPOCH", 2), ("DCGM_RPM_EPOCH", 3)):
        source, replacements = re.subn(
            rf"^{key}=.*$", f"{key}={epoch}", source, flags=re.MULTILINE
        )
        if replacements != 1:
            raise RuntimeError(f"expected one {key} pin in versions.env")
    versions.write_text(source)
    generated = root / "generated.json"
    run(
        sys.executable,
        str(VERIFIER.parents[1] / "runtime_dependencies.py"),
        "--versions",
        str(versions),
        "--output",
        str(generated),
    )
    inputs = dict(
        line.split("=", 1)
        for line in versions.read_text().splitlines()
        if line.startswith(("DCGM_VERSION=", "DCGM_PACKAGE_REVISION="))
    )
    release = f"{inputs['DCGM_VERSION']}-{inputs['DCGM_PACKAGE_REVISION']}"
    if json.loads(generated.read_text()) != {
        "schema_version": 1,
        "dcgm_deb_version": f"2:{release}",
        "dcgm_rpm_evr": f"3:{release}",
    }:
        raise RuntimeError("generator did not preserve distinct native epochs")
    print("PASS generator/distinct-epochs", flush=True)


def check_native_packages(root: Path, archive: Path) -> None:
    """Build native fixtures and check the verifier's accepted and rejected cases."""
    # Reject an exporter that advertises it provides DCGM core.
    cases = [
        ("self-satisfying", "unexpected DCGM"),
        ("bounded", None),
        ("exact", "expected"),
        ("equivalent-version", None),
        ("wrong-epoch", "expected"),
        ("wrong-ceiling", "expected"),
        ("unversioned", "expected"),
        ("alternative", "unsupported DCGM"),
        ("extra-module", "expected"),
        ("hard-proprietary", "expected"),
        ("wrong-identity", "candidate identity mismatch"),
        ("installed-manifest", "package installs the build-only"),
    ]
    for kind in ("deb", "rpm"):
        native_cases = (
            cases
            + [("missing-ceiling", "expected" if kind == "deb" else "unsupported DCGM")]
            + (
                [
                    ("wrong-self-config", "unsupported DCGM"),
                    ("independent-rpm-bounds", "unsupported DCGM"),
                ]
                if kind == "rpm"
                else [("qualified", "unsupported DCGM relationship")]
            )
        )
        for case, error in native_cases:
            package = build_package(root / f"{kind}-{case}", kind, case)
            architecture = (
                "amd64"
                if kind == "deb"
                else run("rpm", "-qp", "--qf", "%{ARCH}", str(package)).strip()
            )
            verify(
                f"{kind}/{case}",
                [
                    "package",
                    "--archive",
                    str(archive),
                    "--package",
                    str(package),
                    "--package-name",
                    PACKAGE,
                    "--package-version",
                    "4.8.9-1" if case == "wrong-identity" else "4.8.0-1",
                    "--architecture",
                    architecture,
                ],
                error,
            )
    record = root / "source.json"
    record.write_text(
        run(sys.executable, str(VERIFIER), "archive", "--archive", str(archive))
    )
    package = build_package(root / "receipt-package", "deb", "bounded")
    verify(
        "deb/bounds-with-publication-receipt",
        [
            "package",
            "--archive-receipt",
            str(record),
            "--package",
            str(package),
            "--package-name",
            PACKAGE,
            "--package-version",
            "4.8.0-1",
            "--architecture",
            "amd64",
        ],
    )


def check_invalid_archives(archive: Path, payload: bytes) -> None:
    """Check that the verifier rejects bad manifests before publication."""
    write_archive(archive, payload.replace(PAIRING.encode(), b"4.7.0-2"))
    verify(
        "archive/missing-epoch",
        ["archive", "--archive", str(archive)],
        "expected epoch",
    )
    write_archive(archive, payload, duplicate=True)
    verify(
        "archive/duplicate-member",
        ["archive", "--archive", str(archive)],
        "duplicate manifest",
    )
    write_archive(
        archive, payload.replace(b'"schema_version": 1', b'"schema_version": true')
    )
    verify(
        "archive/boolean-schema",
        ["archive", "--archive", str(archive)],
        "schema_version",
    )
    write_archive(archive, b'{"schema_version":1,"schema_version":1}')
    verify(
        "archive/duplicate-json",
        ["archive", "--archive", str(archive)],
        "duplicate field",
    )


def main() -> int:
    """Build disposable fixtures and run the actual verifier with native tools."""
    if len(sys.argv) != 1:
        raise RuntimeError("Usage: python3 hack/package/check_runtime_dependencies.py")
    for command in ("dpkg-deb", "dpkg", "rpm", "rpmbuild"):
        if shutil.which(command) is None:
            raise RuntimeError(f"required native tool is missing: {command}")
    with tempfile.TemporaryDirectory(prefix="dcgm-runtime-check-") as directory:
        root = Path(directory)
        check_manifest_generator(root)

        archive = root / "source.tar.gz"
        manifest = {
            "schema_version": 1,
            "dcgm_deb_version": PAIRING,
            "dcgm_rpm_evr": PAIRING,
        }
        payload = json.dumps(manifest).encode()
        write_archive(archive, payload)
        check_native_packages(root, archive)
        check_invalid_archives(archive, payload)
    print(
        "Checked native-package, archive, and manifest-generator cases without installing fixtures."
    )
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (OSError, ValueError, RuntimeError, subprocess.SubprocessError) as error:
        sys.exit(f"runtime dependency CLI check: {error}")
