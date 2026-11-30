# Release artifacts

This document describes the names and versions of published DCGM Exporter
artifacts.

## Version mapping

`EXPORTER_VERSION` and `DCGM_VERSION` come from `hack/versions.env`. Release
candidate (`.rc`) tag pipelines set `PACKAGE_VERSION` to
`<EXPORTER_VERSION>.<CI_PIPELINE_IID>`, where `CI_PIPELINE_IID` is the numeric
CI pipeline number. Release tags are `X.Y.Z` or `X.Y.Z.rcN` for
`EXPORTER_VERSION`; `RELEASE_TAG=<tag> task release:tag:check` checks a tag
before it is pushed.

<!-- sync:release-artifact-example:start -->
For `EXPORTER_VERSION=4.10.0` and `CI_PIPELINE_IID=1234`, the package artifacts are:

```text
dcgm_exporter-linux-x86_64-4.10.0.1234.tar.gz
dcgm_exporter-linux-sbsa-4.10.0.1234.tar.gz
RPM/DEB package version: 4.10.0.1234-1
```
<!-- sync:release-artifact-example:end -->

The version mapping is implemented in these repository files:

- `hack/versions.env` defines `EXPORTER_VERSION` and `DCGM_VERSION`.
- Release candidate (`.rc`) tag pipelines derive `PACKAGE_VERSION`.
- `Taskfile.yml` adds `PACKAGE_VERSION` to package archive names.
- `hack/package/test.sh` validates the RPM/DEB version and package release.

Binary and Helm versions use `EXPORTER_VERSION`. The released distroless
container has these public tags:

<!-- sync:distroless-tag-examples:start -->
- `${EXPORTER_VERSION}`, the tag to use (for example, `4.10.0`)
- `latest` as the moving alias
- `${DCGM_VERSION}-${EXPORTER_VERSION}-distroless` and
  `${DCGM_VERSION}-${EXPORTER_VERSION}`, legacy aliases kept for existing
  references (for example, `4.8.0-4.10.0-distroless`)
<!-- sync:distroless-tag-examples:end -->

## Native package runtime requirements

When changing the supported DCGM packages, update `DCGM_VERSION`,
`DCGM_PACKAGE_REVISION`, `DCGM_DEB_EPOCH`, and `DCGM_RPM_EPOCH` as needed in
`hack/versions.env`. Run `task deps:sync` and `task deps:sync:check`.
The [archive manifest](packaging/README.md#runtime-dependency-manifest) records
the exact DEB and RPM dependency versions.

Before approving a release, inspect the built DEB and RPM dependencies and
test resolution with the native package managers. For a correction to a
published archive, build a new release.
