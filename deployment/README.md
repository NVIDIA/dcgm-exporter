# DCGM Exporter Helm Chart

This chart runs NVIDIA DCGM Exporter on every GPU node of a Kubernetes cluster and serves GPU metrics for Prometheus.

For installation, configuration, verification, administration, and
troubleshooting, see [Install DCGM Exporter](https://docs.nvidia.com/datacenter/dcgm/latest/installation/install-dcgm-exporter.html).
Related documentation includes:

- [Configure Prometheus for DCGM Exporter](https://docs.nvidia.com/datacenter/dcgm/latest/learn/getting-started-for-system-administrators/configure-prometheus-for-dcgm-exporter.html)
- [`dcgm-exporter` command reference](https://docs.nvidia.com/datacenter/dcgm/latest/reference/command-line-reference/dcgm-exporter.html)
- [DCGM Exporter Metrics](https://docs.nvidia.com/datacenter/dcgm/latest/reference/dcgm-exporter-metrics.html)
- [DCGM Exporter Release Notes](https://docs.nvidia.com/datacenter/dcgm/latest/release-notes/dcgm-exporter.html)

## Quick start

```bash
# Build the self-contained chart from source.
task helm:package

helm install dcgm-exporter dist/dcgm-exporter.tgz
touch my-values.yaml   # put your settings in this file
helm upgrade dcgm-exporter dist/dcgm-exporter.tgz -f my-values.yaml
helm uninstall dcgm-exporter
```

The nodes need the NVIDIA driver. The chart creates a `ServiceMonitor`, so install the
Prometheus Operator CRDs first or add `--set serviceMonitor.enabled=false`.

`helm install dcgm-exporter ./deployment` also works when Git checks out
`deployment/files/default-counters.csv` as a symlink. Checkouts without symlink support,
such as Git for Windows with the default `core.symlinks=false`, need the packaged chart.

## Common settings

### NVIDIA runtime class

If the default container runtime does not inject the NVIDIA driver libraries, set the
RuntimeClass your cluster uses. `kubectl get runtimeclass` lists them.

```yaml
runtimeClassName: nvidia
```

### GPU node taints

`tolerations` replaces the default list, so keep the entries you still need.

```yaml
tolerations:
  - key: node-role.kubernetes.io/control-plane
    operator: Exists
    effect: NoSchedule
  - key: nvidia.com/gpu
    operator: Exists
    effect: NoSchedule
```

### ServiceMonitor

The `ServiceMonitor` sets no HTTPS or credentials. With TLS or basic auth on, disable it
and give Prometheus a scrape configuration with the matching scheme and credentials.

```yaml
serviceMonitor:
  enabled: false
```

## Exporter configuration

`config` is the exporter's own YAML file, written as a Helm value. The chart renders it
into a ConfigMap, mounts it and points the exporter at it. Change one key with `--set`;
the other defaults stay.

```bash
helm install dcgm-exporter dist/dcgm-exporter.tgz \
  --set config.sources.dcgm.watch.max_keep_age=5m
```

The default:

```yaml
config:
  version: 2
  metrics:                  # Helm replaces a list whole: repeat the entire entry
    - name: default
      file: /etc/dcgm-exporter/chart/metrics/default-counters.csv
      every: 30s
      enrichment:
        kubernetes: auto    # add pod, namespace and container names when available
        container: false
        dra: false
        hpc_jobs: false
  outputs:
    prometheus:
      type: prometheus
      schema: dcgm/v1
      listen: ":9400"       # the port must equal service.port
  server:
    listen_health: ":9401" # Kubernetes probe port
  observability:
    metrics:
      enabled: false        # true adds the exporter's own go_*, process_* and promhttp_* metrics
```

See the [command reference](https://docs.nvidia.com/datacenter/dcgm/latest/reference/command-line-reference/dcgm-exporter.html)
for flags and environment variables, and [Probes](#probes) for the YAML-only health bind.
Check a file with `dcgm-exporter config validate`, and see where each setting comes from
with `dcgm-exporter config explain`.

The exporter reads the file at startup. A changed `config` rolls the pods on `helm upgrade`.

The image sets `NVIDIA_MIG_MONITOR_DEVICES=all` for node-wide MIG profiling.
The chart grants `SYS_ADMIN` by default. If you remove `SYS_ADMIN` or use CDI
to allocate only specific MIG instances, set `NVIDIA_MIG_MONITOR_DEVICES`
to an empty string in `extraEnv`:

```yaml
extraEnv:
  - name: NVIDIA_MIG_MONITOR_DEVICES
    value: ""
```

For a remote hostengine, set the same empty value on the exporter if it
doesn't need local MIG device access. Configure MIG device access on the hostengine.

`arguments` and `extraEnv` override `config`. The chart's RBAC, port and volumes follow
`config` only, so the chart rejects flags and variables for the settings it relies on:
the listen address, the metrics and web config files, the debug dump switch and
directory, and the pod label, pod UID and DRA switches. Set those in `config`.

### Use your own config file

| Setting | Result |
| --- | --- |
| `config` (default) | The chart creates `<fullname>-config` from `config`. |
| `configMap.existingName` | The chart mounts your ConfigMap and uses `configMap.healthPort` for probes. |
| `config: null` | Requires `configMap.existingName`. |

```yaml
configMap:
  existingName: my-exporter-config
  key: config.yaml        # the key that holds the complete exporter file
  healthPort: 9401          # must match the port in server.listen_health
```

The ConfigMap must hold a version 2 file with `server.listen_health: ":9401"`
for this example. With `hostNetwork: true`, use `"127.0.0.1:9401"` in the
file. If you choose another port, set it in both the file and `configMap.healthPort`.
The port must differ from `service.port`.

Use these values to select the file. The chart rejects `--config-file` and
`DCGM_EXPORTER_CONFIG_FILE` overrides. With an existing ConfigMap, validate the
file and manage any ClusterRole it needs. The install notes show the health bind
and the metrics path if you set `customMetrics`. Restart the Pods after editing
the ConfigMap.

### Mounted files

Each file is a whole-directory mount without `subPath`, so the kubelet keeps it current.

| Path in the container | Source |
| --- | --- |
| `/etc/dcgm-exporter/chart/config/<configMap.key>` | `<fullname>-config`, or `configMap.existingName` |
| `/etc/dcgm-exporter/chart/metrics/default-counters.csv` | `<fullname>-metrics`: the default list, or `customMetrics` |
| `/etc/dcgm-exporter/chart/web-config/web-config.yaml` | `<fullname>-web-config`, when TLS or basic auth is on |
| `/etc/dcgm-exporter/tls` | the TLS Secret, when TLS is on |

A relative `metrics[].file` or `server.web_config_file` starts from the config file's
directory. With an existing ConfigMap, set both to the paths above.

### Choose the metrics

List the metrics inline.

```yaml
config:
  version: 2
  metrics:
    - name: default
      every: 30s
      enrichment:           # repeat it: a switch left out means auto
        kubernetes: auto
        container: false
        dra: false
        hpc_jobs: false
      fields:
        - name: DCGM_FI_DEV_GPU_TEMP_CELSIUS
          prometheus_type: gauge
          help: GPU temperature (in C).
        - name: DCGM_FI_DEV_BOARD_POWER_WATTS
          prometheus_type: gauge
          help: Power draw (in W).
  outputs:
    prometheus:
      type: prometheus
      schema: dcgm/v1
```

Or keep your CSV in a ConfigMap, mount it as a directory and point `metrics[0].file` at it.

```yaml
extraConfigMapVolumes:
  - name: extra-metrics
    configMap:
      name: my-metrics
extraVolumeMounts:
  - name: extra-metrics
    mountPath: /etc/dcgm-exporter/extra
    readOnly: true
```

The running exporter reloads an edited list without a restart. Do not mount over
`/etc/dcgm-exporter/default-counters.csv`, the image's own list.

Select which devices are collected with `entities`, and collect some fields at another
rate with `overrides`. Both belong to the `metrics` entry, so repeat the whole entry.

```yaml
config:
  version: 2
  metrics:
    - name: default
      file: /etc/dcgm-exporter/chart/metrics/default-counters.csv
      every: 30s
      enrichment:           # repeat it: a switch left out means auto
        kubernetes: auto
        container: false
        dra: false
        hpc_jobs: false
      entities:
        gpu: {policy: explicit, gpus: [0, 1], instances: none}
      overrides:
        - name: fast-thermals
          match: [DCGM_FI_DEV_GPU_TEMP_CELSIUS, DCGM_FI_DEV_BOARD_POWER_WATTS]
          every: 5s
  outputs:
    prometheus:
      type: prometheus
      schema: dcgm/v1
```

The `match` list takes exact field names, `*` wildcards such as `DCGM_FI_DEV_NVLINK_*`,
and `/regex/` patterns. Exact DCGM names also match aliases with the same field ID.
XID patterns match both `DCGM_FI_DEV_XID_ERROR` and `DCGM_FI_DEV_XID_ERRORS`.
A `window` override is rejected if it selects a configured field that is not a window
counter, including through a DCGM alias. The command reference lists the rest.

#### customMetrics (deprecated)

`customMetrics` replaces the text of the chart's CSV. Move the lines into `fields`.

```yaml
# Before
customMetrics: |
  DCGM_FI_DEV_GPU_TEMP_CELSIUS, gauge, GPU temperature (in C).
```

```yaml
# After
config:
  version: 2
  metrics:
    - name: default
      every: 30s
      enrichment:           # repeat it: a switch left out means auto
        kubernetes: auto
        container: false
        dra: false
        hpc_jobs: false
      fields:
        - name: DCGM_FI_DEV_GPU_TEMP_CELSIUS
          prometheus_type: gauge
          help: GPU temperature (in C).
  outputs:
    prometheus:
      type: prometheus
      schema: dcgm/v1
```

The exporter reads `customMetrics` when `metrics[].file` points to the chart's
CSV path. For chart-managed config, Helm rejects a different path. With an
existing ConfigMap, set the chart's CSV path in the mounted file yourself.

### Scrape timeouts

Pod metadata can slow a scrape on dense GPU or MIG nodes. Keep the exporter timeouts and
the `ServiceMonitor` consistent.

```yaml
config:
  version: 2
  server:
    read_timeout: 10s
    write_timeout: 30s      # keep above serviceMonitor.scrapeTimeout

serviceMonitor:
  interval: 30s
  scrapeTimeout: 25s        # at most the interval
```

### Stop grace period

On a stop, the exporter waits up to `config.sources.dcgm.cleanup_timeout` (default `5m`) for
DCGM to release its watches. Kubernetes stops the pod after its grace period, 30s by
default, so it can end that wait before it times out. To see the timeout message at
shutdown, lower `config.sources.dcgm.cleanup_timeout` below the grace period. This chart
does not set `terminationGracePeriodSeconds`, so a longer grace period needs a DaemonSet
patch outside Helm.

### Port

`service.port` is the metrics Service and container port. The render fails
when a `config.outputs.<name>.listen` port differs, so change both together.
Pick a different port for [kubelet probes](#probes).

### Debug dumps

Dumps write metrics and device data to JSON files for troubleshooting. They hold runtime
data, so limit access and turn them off when you are done.

```yaml
config:
  version: 2
  debug_dump:
    enabled: true
    directory: /tmp/dcgm-exporter-debug
    retention: 24h
    max_total_bytes: 268435456

debugDump:
  sizeLimit: 512Mi          # the chart's emptyDir; keep it above max_total_bytes
```

The `emptyDir` is lost when the pod is replaced. To keep dumps, add a volume named
`debug-dumps` and mount it at the dump directory. The chart then adds no `emptyDir`.

```yaml
extraConfigMapVolumes:
  - name: debug-dumps
    persistentVolumeClaim: {claimName: exporter-debug}
extraVolumeMounts:
  - name: debug-dumps
    mountPath: /tmp/dcgm-exporter-debug
```

Copy the files out with `kubectl cp <namespace>/<pod>:/tmp/dcgm-exporter-debug ./debug-files`.

## Security

### Remote DCGM hostengine

When using `config.sources.dcgm.hostengine`, follow the
[remote hostengine security guidance](https://github.com/NVIDIA/dcgm-exporter/blob/main/SECURITY.md#remote-dcgm-hostengine-connections).
The HTTP TLS/basic-auth settings below do not secure the separate DCGM connection.

### TLS and basic auth

TLS or basic auth makes the chart render a web config Secret, mount it and set
`config.server.web_config_file`. The render fails if `config` names another file.
With an existing ConfigMap, the chart passes the mounted path through
`DCGM_EXPORTER_WEB_CONFIG_FILE`. Remove any `--web-config-file` or
`DCGM_EXPORTER_WEB_CONFIG_FILE` overrides when enabling chart-managed TLS or basic auth.

```yaml
tlsServerConfig:
  enabled: true
  existingSecret: my-exporter-tls  # tls.crt, tls.key and, for client auth, ca.crt
  clientAuthType: RequireAndVerifyClientCert

basicAuth:
  users:
    prometheus: change-me
```

For TLS, set `tlsServerConfig.existingSecret` or both `tlsServerConfig.cert` and
`tlsServerConfig.key`. For client authentication, include `ca.crt` in the Secret
or set `tlsServerConfig.ca`.

For testing, `tlsServerConfig.autoGenerated: true` generates a new CA and server
certificate on every render. It defaults to `false`.

`RequireAndVerifyClientCert` requires a trusted client certificate.
`RequireAnyClientCert` requires a client certificate and accepts an untrusted one.
`VerifyClientCertIfGiven` verifies a certificate when the client sends one.
`RequestClientCert` requests an optional client certificate and accepts certificates from untrusted issuers.

The chart stores only password hashes in the Secret. Your values and the Helm
release data hold the passwords. Kubelet sends [health probes](#probes) over
plain HTTP without credentials.

### pprof

Profiling is off by default. Turn it on together with TLS or basic auth, which it needs.

```yaml
config:
  version: 2
  server:
    profiling: true
tlsServerConfig:
  enabled: true
  existingSecret: my-exporter-tls
```

### Network policy

The policy admits only `allowedPeers` to the metrics port.

```yaml
networkPolicy:
  enabled: true
  allowedPeers:
    - namespaceSelector:
        matchLabels: {kubernetes.io/metadata.name: monitoring}
      podSelector:
        matchLabels: {app.kubernetes.io/name: prometheus}
```

An empty list blocks every scrape, and a peer of `{}` admits all sources. The network
plugin must enforce NetworkPolicy, and the policy does not replace TLS or basic auth.
Kubelet health probes keep working. GPU Operator ignores these values; see
[the raw example](examples/README.md#metrics-ingress-policy).

The policy opens `service.port`, so the exporter must listen there. While the policy is on
the chart rejects `hostNetwork: true`, which NetworkPolicy does not cover, and every other
way to set the listener:

```text
--address, -a, --web-systemd-socket
DCGM_EXPORTER_LISTEN, DCGM_EXPORTER_SYSTEMD_SOCKET
config.server.systemd_socket
```

### Pod labels, DRA and permissions

Pod labels need an allowlist of RE2 patterns. `[".*"]` exports every label, which can
expose sensitive values.

```yaml
config:
  version: 2
  sources:
    kubernetes:
      pod_uid: true
      pod_labels:
        enabled: true
        allow: ["^app$", "^tier$"]
```

DRA labels need `enrichment.dra` and a `sources.dra` block. Repeat the whole `metrics`
entry, because Helm replaces the list.

```yaml
config:
  version: 2
  metrics:
    - name: default
      file: /etc/dcgm-exporter/chart/metrics/default-counters.csv
      every: 30s
      enrichment:
        kubernetes: auto
        container: false
        dra: true
        hpc_jobs: false
  sources:
    dra:
      mode: kubernetes
```

When `config` turns on pod labels, pod UID or DRA, the chart creates a ClusterRole that
can read Pods (and ResourceSlices for DRA) and mounts the service account token. To manage
permissions yourself, bind your own role and mount the token.

```yaml
kubernetes:
  rbac:
    create: false
serviceAccount:
  create: false
  name: exporter-with-external-rbac
  automountServiceAccountToken: true
```

## Parameters

Each table lists a chart value, what it does and its default. `values.yaml` has the same
list with comments.

### Image

| Name | Description | Value |
| --- | --- | --- |
| `image.repository` | Exporter image repository | `nvcr.io/nvidia/k8s/dcgm-exporter` |
| `image.tag` | Exporter image tag. An empty value uses the chart's `appVersion` | The exporter version pinned in `values.yaml` |
| `image.digest` | Pin the image by digest. The reference becomes `repository@digest` and `tag` is ignored | `""` |
| `image.pullPolicy` | Image pull policy | `IfNotPresent` |
| `imagePullSecrets` | Secrets for pulling the image | `[]` |

### Exporter configuration

| Name | Description | Value |
| --- | --- | --- |
| `config` | The exporter's YAML configuration. `null` requires `configMap.existingName` | see [Exporter configuration](#exporter-configuration) |
| `configMap.existingName` | Mount this existing ConfigMap instead of rendering `config` | `""` |
| `configMap.key` | Key that holds the config file in the ConfigMap | `config.yaml` |
| `configMap.healthPort` | Probe port for an existing ConfigMap. Match the port in its `server.listen_health` | `9401` |
| `extraConfigMaps.enabled` | Enable discovery RBAC and token for an external exporter config | `false` |
| `extraConfigMaps.namespaces` | Namespace list matching an external exporter config; empty uses the exporter namespace | `[]` |
| `extraConfigMaps.rbac.create` | Create ConfigMap-read Roles and RoleBindings in selected namespaces | `true` |
| `customMetrics` | Deprecated. CSV text that replaces the chart's metrics list | unset |
| `arguments` | Extra command-line flags for settings with no `config` key. They override `config` | `[]` |
| `extraEnv` | Extra environment variables. They override `config` | `[]` |
| `kubeletPath` | Directory of the kubelet pod-resources socket | `/var/lib/kubelet/pod-resources` |

### Names

| Name | Description | Value |
| --- | --- | --- |
| `nameOverride` | Replace the chart name | `""` |
| `fullnameOverride` | Replace the generated resource name | `""` |
| `namespaceOverride` | Install the objects in this namespace instead of the release namespace | `""` |

### Pod

| Name | Description | Value |
| --- | --- | --- |
| `hostPID` | Let the exporter see host processes | `false` |
| `hostNetwork` | Use the host network | `false` |
| `runtimeClassName` | RuntimeClass that provides the NVIDIA driver | `""` |
| `priorityClassName` | Pod priority class | `system-node-critical` |
| `rollingUpdate.maxUnavailable` | DaemonSet pods that can be down during an update; exactly one of this and `maxSurge` is nonzero | `1` |
| `rollingUpdate.maxSurge` | Nodes that can run an extra updated pod during an update; exactly one of this and `maxUnavailable` is nonzero | `0` |
| `podLabels` | Extra pod labels | `{}` |
| `podAnnotations` | Extra pod annotations | `{}` |
| `daemonSetAnnotations` | Extra DaemonSet annotations | `{}` |
| `podSecurityContext` | Pod security context | `{}` |
| `securityContext` | Container security context. The default runs as root and keeps only `SYS_ADMIN`, which profiling metrics (`DCGM_FI_PROF_*`) need | see `values.yaml` |
| `resources` | CPU, memory and ephemeral-storage requests and limits | 100m CPU, 128Mi memory and 100Mi ephemeral-storage requests; 200m CPU and 512Mi memory limits |
| `initContainers` | Extra init containers, as full container specs | `[]` |

### Scheduling

| Name | Description | Value |
| --- | --- | --- |
| `nodeSelector` | Node selector | `{}` |
| `tolerations` | Pod tolerations. A new list replaces the default | tolerates the control-plane taint |
| `affinity` | Pod affinity | `{}` |

### Service and ServiceMonitor

| Name | Description | Value |
| --- | --- | --- |
| `service.enable` | Create the Service | `true` |
| `service.type` | Service type | `ClusterIP` |
| `service.internalTrafficPolicy` | `Cluster`, or `Local` to keep traffic on the node | `Cluster` |
| `service.clusterIP` | Fixed cluster IP | `""` |
| `service.port` | Metrics Service and container port. `config.outputs.<name>.listen` must use it | `9400` |
| `service.annotations` | Service annotations | `{}` |
| `serviceMonitor.enabled` | Create a Prometheus Operator `ServiceMonitor` | `true` |
| `serviceMonitor.apiVersion` | `ServiceMonitor` API version | `monitoring.coreos.com/v1` |
| `serviceMonitor.interval` | Scrape interval | `30s` |
| `serviceMonitor.scrapeTimeout` | Scrape timeout. Keep it below `config.server.write_timeout` and at most the interval | `25s` |
| `serviceMonitor.honorLabels` | Keep the labels of the scraped metrics on a conflict | `false` |
| `serviceMonitor.additionalLabels` | Extra labels, for example the label your Prometheus selects on | `{}` |
| `serviceMonitor.relabelings` | Relabelings applied before the scrape | `[]` |
| `serviceMonitor.metricRelabelings` | Relabelings applied to the scraped metrics | `[]` |

### TLS and basic auth

| Name | Description | Value |
| --- | --- | --- |
| `tlsServerConfig.enabled` | Serve HTTPS | `false` |
| `tlsServerConfig.autoGenerated` | Create a new self-signed certificate on every render. For testing only | `false` |
| `tlsServerConfig.existingSecret` | Secret with your certificate. A template is allowed | `""` |
| `tlsServerConfig.certFilename` | Certificate file name in the Secret | `tls.crt` |
| `tlsServerConfig.keyFilename` | Key file name in the Secret | `tls.key` |
| `tlsServerConfig.caFilename` | CA file name in the Secret | `ca.crt` |
| `tlsServerConfig.clientAuthType` | Client certificate policy. See [TLS and basic auth](#tls-and-basic-auth) | `""` |
| `tlsServerConfig.cert` | Certificate text for a Secret the chart creates. Ignored with `existingSecret` | `""` |
| `tlsServerConfig.key` | Key text for a Secret the chart creates. Ignored with `existingSecret` | `""` |
| `tlsServerConfig.ca` | CA text for a Secret the chart creates. Ignored with `existingSecret` | `""` |
| `basicAuth.users` | Map of user to password. The chart stores the hashes | `{}` |

### Kubernetes access

| Name | Description | Value |
| --- | --- | --- |
| `kubernetes.rbac.create` | Create the ClusterRole and binding that pod labels, pod UID and DRA need | `true` |
| `serviceAccount.create` | Create the ServiceAccount | `true` |
| `serviceAccount.name` | ServiceAccount name. Empty uses the generated name | unset |
| `serviceAccount.annotations` | ServiceAccount annotations | `{}` |
| `serviceAccount.automountServiceAccountToken` | Mount the API token. Unset mounts it when `config` needs the Kubernetes API and `kubernetes.rbac.create` is true | unset |

### Volumes and debug dumps

| Name | Description | Value |
| --- | --- | --- |
| `extraHostVolumes` | Extra `hostPath` volumes, each with `name` and `hostPath` | `[]` |
| `extraConfigMapVolumes` | Extra volumes, as full volume specs | `[]` |
| `extraVolumeMounts` | Mounts for the extra volumes | `[]` |
| `debugDump.sizeLimit` | Size of the `emptyDir` the chart adds when debug dumps are on | `512Mi` |

### Probes

Kubelet uses `/healthz` for startup and liveness and `/readyz` for readiness.
Both use a separate HTTP port. Scrapers keep using the metrics Service and its
configured credentials. Readiness returns HTTP 503 during metric warm-up or
when the exporter loses its DCGM connection.

The chart sets `config.server.listen_health` to `:9401`. With
`hostNetwork: true`, it uses `127.0.0.1:9401`. To use another port, set
`:PORT` for Pod networking or `127.0.0.1:PORT` for host networking. Choose a
port different from `service.port`. For an [existing ConfigMap](#use-your-own-config-file),
match the bind in your file to the chart's probe port.

Use a [NetworkPolicy](#network-policy) to restrict Pod access to the health
port on networks that enforce it.

By default, startup has five minutes before kubelet restarts the Pod. If you
disable the startup probe, liveness and readiness wait 45 seconds unless you
set `initialDelaySeconds`.

| Name | Description | Value |
| --- | --- | --- |
| `startupProbe.enabled` | Use a startup probe | `true` |
| `startupProbe.periodSeconds` | Seconds between checks | `5` |
| `startupProbe.failureThreshold` | Failed checks before the pod restarts | `60` |
| `startupProbe.timeoutSeconds` | Seconds before a check times out. Unset uses the Kubernetes default | unset |
| `livenessProbe.periodSeconds` | Seconds between checks | `5` |
| `livenessProbe.initialDelaySeconds` | Seconds before the first check. Unset uses the default described above | unset |
| `livenessProbe.timeoutSeconds` | Seconds before a check times out. Unset uses the Kubernetes default | unset |
| `livenessProbe.failureThreshold` | Failed checks before the pod restarts. Unset uses the Kubernetes default | unset |
| `readinessProbe` | A map with `periodSeconds`, `initialDelaySeconds`, `timeoutSeconds` and `failureThreshold`. Unset keys use the Kubernetes default | `{}` |

### Network policy

| Name | Description | Value |
| --- | --- | --- |
| `networkPolicy.enabled` | Create a NetworkPolicy for the metrics port | `false` |
| `networkPolicy.allowedPeers` | Peers that may scrape, as NetworkPolicy `from` peers. `[]` blocks every scrape | `[]` |

## Troubleshooting

| Symptom | Cause and fix |
| --- | --- |
| `no matches for kind "ServiceMonitor"` | The Prometheus Operator CRDs are missing. Install them, or set `serviceMonitor.enabled=false` |
| Render fails with `removed chart values` | Your values use a setting that moved into `config`. See [Upgrading](#upgrading) |
| Render fails with `must use service.port` | A `config.outputs.<name>.listen` port differs from `service.port`. Change both together |
| Render fails because the health port equals `service.port` | Pick a different port. With an external ConfigMap, set it in both `configMap.healthPort` and `server.listen_health` in the file. Otherwise set `config.server.listen_health`. |
| Probe reports `connection refused` with an external ConfigMap | Check the `HTTP health listener bound` log. If it is missing, check that `server.listen_health` is set. Match its port to `configMap.healthPort` and use `127.0.0.1` with host networking. Restart the Pods after editing the file. |
| The exporter cannot load the NVIDIA libraries | The runtime does not inject the driver. Set `runtimeClassName` |
| A scrape fails with `networkPolicy.enabled` | Prometheus is not in `allowedPeers`. Add its namespace or pod labels |
| The pod is evicted with debug dumps on | The dumps outgrew `debugDump.sizeLimit`. Raise it above `config.debug_dump.max_total_bytes` |
| Edits to `config` have no effect | The exporter reads the file at startup. With `configMap.existingName`, restart the pods |
| Edits to the metrics list have no effect | Check that `config.metrics[].file` names the file you edited |

## Upgrading

### Upgrade to 4.10

Upgrade the Helm chart and the exporter image together to 4.10. The image
serves the probe endpoints on a dedicated listener. Mixed versions are
unsupported. A 4.10 chart with an older image, or an older chart probing the
metrics port on a 4.10 image, can leave pods unready. Update pinned image tags or digests as part of the chart upgrade.

| Previous setup | Change for 4.10 |
| --- | --- |
| Chart-managed config with the default metrics port | Upgrade the chart and image together. The chart fills in `:9401` for kubelet. |
| Metrics already use port 9401 | With chart-managed config, set a different `config.server.listen_health` port. With an existing ConfigMap, set `configMap.healthPort` and the matching `server.listen_health` port in the file. |
| `hostNetwork: true` | The chart uses loopback. For a custom health port, set `127.0.0.1:PORT`. |
| `configMap.existingName` | Put `server.listen_health` in the version 2 file. Set `configMap.healthPort` if the file uses a port other than 9401. |
| `config: null` with no existing ConfigMap | Use chart-managed config or mount your version 2 file with `configMap.existingName`. |
| `--config-file` or `DCGM_EXPORTER_CONFIG_FILE` override | Remove the override and mount your file using `configMap.existingName` and `configMap.key`. |
| Custom probes on the metrics port | Move them to the dedicated listener. Use `/healthz` for startup and liveness and `/readyz` for readiness. |

GPU Operator manages its own exporter DaemonSet. Wait for a GPU Operator release
that updates its deployment for this health listener before overriding its
exporter image to 4.10.

### Upgrade from 4.8 to 4.9

The chart fails the render when your values still use a removed setting. The error names
each one and its replacement. Rewrite the values, then upgrade with `-f`.

```yaml
# 4.8
kubernetes:
  enablePodLabels: true
  podLabelAllowlistRegex: ["^app$"]
service:
  webReadTimeout: 10s
```

```yaml
# 4.9
config:
  version: 2
  sources:
    kubernetes:
      pod_labels:
        enabled: true
        allow: ["^app$"]
  server:
    read_timeout: 10s
```

`helm get values <release> -o yaml` prints your current values as a starting file. Do not
use `--reuse-values` or `--reset-then-reuse-values`, which bring back the removed values.

- The metrics ConfigMap is now `<fullname>-metrics`, and the chart no longer creates the
  `dcgm-exporter-read-cm` Role. The deprecated `--configmap-data` flag needs your own Role
  and a mounted token; use `config.metrics[].file` instead.
- The web config moved from a ConfigMap to a Secret. Delete the old ConfigMap if you apply
  rendered manifests without pruning.
- If your Helm values remove `SYS_ADMIN` or use CDI to allocate only specific
  MIG instances, [set `NVIDIA_MIG_MONITOR_DEVICES` to an empty string](#exporter-configuration)
  in `extraEnv` before upgrading.

## Support

For usage and troubleshooting, see [Install DCGM Exporter](https://docs.nvidia.com/datacenter/dcgm/latest/installation/install-dcgm-exporter.html).
For source or chart issues, create an issue in the project repository.

Enterprise users can review NVIDIA Knowledge Base articles and existing
support cases, or [submit a ticket](https://www.nvidia.com/en-us/data-center/products/ai-enterprise-suite/support/).

### Additional metric ConfigMaps

Set `config.metrics[0].extra_configmaps_selector` to a Kubernetes label selector,
for example `dcgm-exporter-extra-metrics=true`. The chart enables a service account
token and creates a Role/RoleBinding for ConfigMap `get`, `list`, and `watch` in the
release namespace. With `configMap.existingName`, set `extraConfigMaps.enabled: true`
and configure the selector in that external exporter config. Set
`extraConfigMaps.rbac.create: false` when supplying the Role/RoleBinding yourself.

By default, discovery uses the exporter's namespace. Set
`config.metrics[0].extra_configmaps_namespaces: [monitoring, team-a]` to search
exactly those namespaces; include the exporter namespace to keep searching it.
The chart creates a Role and RoleBinding in each selected namespace, bound to the
exporter's ServiceAccount. Target namespaces must already exist and the Helm
installer needs permission to manage their RBAC. For `configMap.existingName`,
set `extraConfigMaps.namespaces` to match the external config's namespace list.

Outside Helm, use `--extra-configmaps-selector=dcgm-exporter-extra-metrics=true`
and optionally `--extra-configmaps-namespaces=monitoring,team-a`, or the matching
`DCGM_EXPORTER_EXTRA_CONFIGMAPS_SELECTOR` and
`DCGM_EXPORTER_EXTRA_CONFIGMAPS_NAMESPACES` environment variables.

Users can then create ConfigMaps in a selected namespace:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: dcgm-exporter-extra-config
  labels:
    dcgm-exporter-extra-metrics: "true"
data:
  metrics: |
    DCGM_FI_DEV_MAX_SM_CLOCK, gauge, Maximum supported SM clock.
```

The exporter combines its base metric source with each selected ConfigMap's
`data.metrics` CSV. Identical parsed definitions deduplicate by resolved field ID
within native/exporter namespaces. Conflicting names, types, or HELP text reject
the candidate and identify both definitions. Keep shared definitions identical.
ConfigMaps are processed in namespace/name order for deterministic diagnostics.

Creation, edits, removal, and label changes hot reload the combined registry.
Successful reloads replace collectors and reset the in-memory XID and clock-event
cumulative counters; their series reappear after a new event is counted.
Deleting a selected ConfigMap removes its extra metrics unless another source
also defines them. An empty `metrics` value adds no rows; a missing key is an error.
Invalid updates keep the last valid registry. API read failures also retain it
and retry after 30 seconds. Startup fails if the complete source set cannot be
read or validated. No additional ConfigMap mounts or DaemonSet rollouts are needed.

The selector and namespace list require a restart to change. The exporter reads
its namespace from `/var/run/secrets/kubernetes.io/serviceaccount/namespace`,
provided by the service account volume. An explicitly supplied `POD_NAMESPACE`
overrides that file. Namespace discovery never defaults to the whole cluster. Base CSV files mounted with `subPath` still require a rollout when their
ConfigMap changes; discovery reads the extra ConfigMaps directly through the API.

Offline `config validate` checks the base source and selector syntax, and reports
extra ConfigMap contents and combined override matching as not checked. Dynamic
sources use the same field support rules as the base CSV.
