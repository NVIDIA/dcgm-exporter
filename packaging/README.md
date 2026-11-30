# packaging

Host-package install extras that are not part of the container runtime image.

## systemd

[`config-files/systemd/nvidia-dcgm-exporter.service`](config-files/systemd/nvidia-dcgm-exporter.service)
is staged by [`packaging/BUILD.bazel`](BUILD.bazel) into packages at
`/lib/systemd/system/nvidia-dcgm-exporter.service`.

It is kept here rather than under `etc/` because:

- Metric CSVs in `etc/` install to `/etc/dcgm-exporter/` and are used by
  containers, packages, and Helm.
- The unit is host-package-only (containers do not ship systemd units).

The unit runs `/usr/bin/dcgm-exporter` and sets
`DCGM_EXPORTER_CONFIG_FILE=/etc/dcgm-exporter/config.yaml`, the same variable the container images set.

### Configuration files

The packages install [`etc/config.yaml`](../etc/config.yaml) and the metric CSVs into
`/etc/dcgm-exporter/`. Their settings match running with no configuration file.

The packages mark these files as configuration files, so an upgrade does not silently overwrite your edits:

- **deb:** apt asks whether to keep your edited file or install the new one. Unattended upgrades keep yours.
- **rpm:** an upgrade keeps your edited file and writes the new one next to it as `<file>.rpmnew`.

The release packages are built outside this repository and must carry the same markings.

### Changing settings

Edit `/etc/dcgm-exporter/config.yaml` and restart the service. Upgrades keep your edits, as
described above.

Or add a drop-in with `systemctl edit nvidia-dcgm-exporter`:

- Set `Environment=DCGM_EXPORTER_CONFIG_FILE=<path>` to use another file.
- Set other `DCGM_EXPORTER_*` variables. They override the file.
- To add flags, clear `ExecStart=` first and then repeat the full command line.

### DCGM host engine

The exporter uses embedded DCGM by default. To use a standalone host engine, run
`systemctl enable --now nvidia-dcgm` and set
`sources.dcgm.hostengine: localhost:5555` in `/etc/dcgm-exporter/config.yaml`.

## Runtime dependency manifest

Each source archive includes one regular file at
`dcgm_exporter/usr/share/dcgm-exporter/packaging/runtime-dependencies.json`.
Both architectures use the same manifest. The manifest looks like this.

```json
{
  "schema_version": 1,
  "dcgm_deb_version": "1:4.8.0-1",
  "dcgm_rpm_evr": "1:4.8.0-1"
}
```

The native package requires DCGM core at or above the manifest version, within
the same minor release line and epoch. It recommends the proprietary package
within that range. For example, `1:4.8.0-1` allows later 4.8 patches and package
revisions and excludes 4.9, including its prereleases. Keep the manifest through
package generation and omit it from installed files and container images.

Reject missing or invalid metadata for new builds. Allow a missing manifest only
for explicitly supported historical versions. Treat manifest values as data.
