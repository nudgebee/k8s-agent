# NudgeBee Kubernetes Agent

[![License: Apache 2.0](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](LICENSE)
[![Helm Lint](https://github.com/nudgebee/k8s-agent/actions/workflows/helm-dev-lint.yml/badge.svg)](https://github.com/nudgebee/k8s-agent/actions/workflows/helm-dev-lint.yml)
[![Helm Test](https://github.com/nudgebee/k8s-agent/actions/workflows/helm-prod-test.yml/badge.svg)](https://github.com/nudgebee/k8s-agent/actions/workflows/helm-prod-test.yml)
[![Release](https://img.shields.io/github/v/release/nudgebee/k8s-agent)](https://github.com/nudgebee/k8s-agent/releases)
[![OpenSSF Scorecard](https://api.securityscorecards.dev/projects/github.com/nudgebee/k8s-agent/badge)](https://securityscorecards.dev/viewer/?uri=github.com/nudgebee/k8s-agent)

Helm chart for the NudgeBee Kubernetes agent. The agent runs in your cluster, collects Kubernetes state, events, metrics, logs, and traces, and forwards them to the NudgeBee backend for observability, cost visibility, and incident automation.

## What it deploys

| Component | Purpose |
| --- | --- |
| `runner` | Connects to the NudgeBee backend over WebSocket; executes diagnostic and remediation actions in-cluster (source: [`runner/`](runner/)) |
| `kubewatch` (forwarder) | Deprecated; deployed only with `runner.k8sWatch.enabled=false`. Streams Kubernetes resource changes to the runner, which by default watches the cluster itself |
| `node-agent` (DaemonSet) | Per-node logs, profiles, and traces collector (eBPF-based) |
| `opentelemetry-collector` (subchart) | Receives OTLP signals from `node-agent` and exports to ClickHouse |
| `clickhouse` (StatefulSet) | Local store for traces / logs / metrics (7-day TTL by default), on the official ClickHouse image |
| Prometheus rules / ServiceMonitors | Default alerting + scrape config for `kube-prometheus-stack` users |

The runner connects out to `wss://relay.nudgebee.com/register` and `https://collector.nudgebee.com`. No inbound connectivity is required.

## Prerequisites

- Kubernetes 1.24+
- Helm 3.12+
- (Optional but recommended) [`kube-prometheus-stack`](https://github.com/prometheus-community/helm-charts/tree/main/charts/kube-prometheus-stack) — the chart ships `ServiceMonitor` and `PrometheusRule` resources by default
- A StorageClass for the ClickHouse volume — the cluster default is used unless you set one explicitly (see [Storage](#storage))
- A NudgeBee account and auth key — sign up at <https://nudgebee.com>

## Install

```bash
helm repo add nudgebee-agent https://nudgebee.github.io/k8s-agent/
helm repo update

helm upgrade --install nudgebee-agent nudgebee-agent/nudgebee-agent \
  --namespace nudgebee-agent --create-namespace \
  --set runner.nudgebee.auth_secret_key="<your-auth-key>"
```

The chart is also published as an OCI artifact. Both sources serve the same package, so an existing release can move over with a plain `helm upgrade`:

```bash
helm upgrade --install nudgebee-agent oci://ghcr.io/nudgebee/charts/nudgebee-agent \
  --namespace nudgebee-agent --create-namespace \
  --set runner.nudgebee.auth_secret_key="<your-auth-key>"
```

Or use the opinionated installer (auto-installs `kube-prometheus-stack` and wires up Prometheus discovery):

```bash
curl -sSL https://raw.githubusercontent.com/nudgebee/k8s-agent/main/installation.sh \
  | bash -s -- -a "<your-auth-key>"
```

The script refuses to run on a cluster with no default StorageClass — pass `-C <storage-class>` instead, and the name is applied to every PVC it creates: ClickHouse, and the Prometheus (50Gi) and Loki (10Gi) volumes when it installs those stacks:

```bash
curl -sSL https://raw.githubusercontent.com/nudgebee/k8s-agent/main/installation.sh \
  | bash -s -- -a "<your-auth-key>" -C gp3
```

### Verifying chart signatures

Chart packages are signed with [cosign](https://github.com/sigstore/cosign)
keyless signing. Each GitHub release attaches a `<chart>.tgz.sigstore.json`
Sigstore bundle (signature + certificate + transparency-log entry) alongside
the chart tarball. To verify a downloaded package (requires cosign v3+):

```bash
VERSION=0.1.1
BASE="https://github.com/nudgebee/k8s-agent/releases/download/nudgebee-agent-${VERSION}"
curl -sSLO "${BASE}/nudgebee-agent-${VERSION}.tgz"
curl -sSLO "${BASE}/nudgebee-agent-${VERSION}.tgz.sigstore.json"

cosign verify-blob \
  --bundle "nudgebee-agent-${VERSION}.tgz.sigstore.json" \
  --certificate-identity-regexp "^https://github\.com/nudgebee/k8s-agent/\.github/workflows/release(-rc)?\.yml@.*" \
  --certificate-oidc-issuer "https://token.actions.githubusercontent.com" \
  "nudgebee-agent-${VERSION}.tgz"
```

### OpenShift

Install with the OpenShift values file as a cluster-admin (the chart creates
SecurityContextConstraints and ClusterRoles):

```bash
helm upgrade --install nudgebee-agent nudgebee-agent/nudgebee-agent \
  -n nudgebee-agent --create-namespace \
  -f https://raw.githubusercontent.com/nudgebee/k8s-agent/main/openshift-values.yaml \
  --set runner.nudgebee.auth_secret_key="<access_key>:<access_secret>"
```

[`openshift-values.yaml`](openshift-values.yaml) creates the SCCs, lets the
node-agent run under a privileged SCC, and turns off ClickHouse's fixed UID so
OpenShift can assign one. `installation.sh -o` sets the same
values. To run without any privileged workload, also pass
`--set openshift.createPrivilegedScc=false --set nodeAgent.enabled=false`.

### Node-agent metrics in ClickHouse (opt-in)

[`node-agent-metrics-values.yaml`](node-agent-metrics-values.yaml) makes the
bundled OpenTelemetry collector also scrape the node-agent's `/metrics` and
write the service-map metrics into ClickHouse (`otel_metrics_*` tables). It is
off by default and does not change Prometheus scraping:

```bash
helm upgrade nudgebee-agent nudgebee-agent/nudgebee-agent -n nudgebee-agent \
  --reuse-values \
  -f https://raw.githubusercontent.com/nudgebee/k8s-agent/main/node-agent-metrics-values.yaml
```

To turn it off, upgrade without this file and without `--reuse-values`.

### Kubernetes change alerts: the runner watches the cluster

The runner watches the cluster itself and raises Kubernetes change alerts
(crash loops, OOM kills, failed Jobs, node and config changes) from its own
informers. The kubewatch `forwarder` Deployment, its ServiceAccount,
ClusterRole, ClusterRoleBinding and ConfigMap are no longer deployed.
`kubewatch.config.namespace` and `kubewatch.config.resource` still choose what
is watched.

An upgrade with `--reuse-values` keeps the earlier release's
`runner.k8sWatch.enabled=false` and so keeps kubewatch. To switch, upgrade with
`--reset-then-reuse-values` or `--set runner.k8sWatch.enabled=true`. To keep
kubewatch on purpose, set `runner.k8sWatch.enabled=false`. That fallback is
deprecated and will be removed in a later release.

### Upgrading to ClickHouse 26.12

This chart moves ClickHouse from 26.10 to 26.12. The ClickHouse pod restarts
once and keeps its volume, Services and passwords.

- **One-way.** Once 26.12 has written to the volume, 26.10 cannot start on it.
  Snapshot the ClickHouse volume before upgrading, and roll back by restoring
  the snapshot, not with `helm rollback` alone.
- **Metrics in ClickHouse start again** (only with
  `clickhouse.timeseries.enabled`). The upgrade replaces the metrics table with
  an empty one, so PromQL over ClickHouse has no metrics from before it: at most
  7 days, the table's retention. Logs and traces are kept.
- **Mirrored images.** Mirror `ghcr.io/nudgebee/clickhouse:26.12.5-ubi9-nb-1`
  before upgrading. With `clickhouse.timeseries.enabled`, the chart does not
  render with an older version in `clickhouse.image.tag`, which `helm upgrade
  --reuse-values` also carries over: use `--reset-then-reuse-values`.
- **No shell in the ClickHouse container** on most clusters. ClickHouse now hides
  every file it does not need, so `kubectl exec` finds no `bash` or `df` there.
  `clickhouse-client` still works, for example to see the free disk space:

  ```bash
  PW=$(kubectl get secret nudgebee-agent-clickhouse -n nudgebee-agent \
    -o jsonpath='{.data.admin-password}' | base64 -d)
  kubectl exec -n nudgebee-agent nudgebee-agent-clickhouse-shard0-0 -- \
    clickhouse-client --password "$PW" --query \
    "SELECT name, formatReadableSize(free_space), formatReadableSize(total_space) FROM system.disks"
  ```

### Upgrading from 0.1.32 or earlier

Charts up to 0.1.32 ran ClickHouse 24.12 from the Bitnami subchart. Later charts
run ClickHouse 26 on Red Hat UBI 9, on the same StatefulSet and the same
volume: an upgrade restarts the ClickHouse pod once and keeps its data, its
Services and its password.

**The ClickHouse upgrade is one-way.** Once ClickHouse 26 has written to the volume,
24.12 cannot start on it, so `helm rollback` or an older image tag does not
bring it back. Snapshot the ClickHouse volume before upgrading, and roll back by
restoring the snapshot.

`--reuse-values` keeps the earlier release's values, including its Bitnami-based
ClickHouse image, and the upgrade fails while rendering. The error can name an
unrelated missing value, such as `k8sWatch.enabled`. Upgrade with
`--reset-then-reuse-values` (Helm 3.14+), which applies the new chart's defaults
under your own overrides:

```bash
helm upgrade nudgebee-agent nudgebee-agent/nudgebee-agent -n nudgebee-agent \
  --reset-then-reuse-values
```

On Helm older than 3.14, pass your values file instead (`-f my-values.yaml`,
without `--reuse-values`). A `--reuse-values` upgrade fails while rendering,
before anything is applied, so it puts no data at risk.

Before you upgrade:

- **Mirrored images.** The ClickHouse StatefulSet and the pre-upgrade schema
  job both use `ghcr.io/nudgebee/clickhouse:26.12.5-ubi9-nb-1`. If you pull from
  a private mirror, mirror that image first and point `clickhouse.image` at it,
  or the upgrade stops at the pre-upgrade hook. Mirror the collector image,
  `ghcr.io/nudgebee/opentelemetry-collector-contrib:0.164.0-nb2`, as well and
  point `opentelemetry-collector.image` at it. The collector waits for
  ClickHouse in an init container that uses
  `registry.access.redhat.com/ubi9/ubi-micro:9.9-1794478307`: mirror it too and
  set `global.clickhouseWaitImage` to it, or the collector never starts. The
  collector pod takes pull secrets only from
  `opentelemetry-collector.imagePullSecrets`, not `global.imagePullSecrets`, so
  set them there if your mirror needs credentials. `helm test` pulls
  `tests.image` (`registry.access.redhat.com/ubi9/ubi-minimal:9.8-1794186349`);
  mirror it and point `tests.image` at it if you run `helm test`. The chart
  recognises a Bitnami image only by `bitnami` in the repository or `-debian-`
  in the tag, so a mirrored Bitnami image under another name is not caught when
  rendering.
- **One restart.** The upgrade restarts the ClickHouse pod once. The startup
  probe gives it up to 5 minutes to load the volume. Later chart releases do
  not restart it unless its image or configuration changes.
- **Telemetry gap.** ClickHouse and the collector restart during the upgrade.
  Some telemetry sent in that window can be lost, including data the collector
  had already accepted.
- **Password changes.** `clickhouse.auth.password` is used only when the
  `<release>-clickhouse` Secret is first created; changing it later does not
  change the password (the Bitnami image used to re-apply it on every start).
  To change the password, update `admin-password` in that Secret (or in your
  `clickhouse.auth.existingSecret`), then restart the ClickHouse pod, the
  runner and the OpenTelemetry collector, which read it at start. The read-only,
  vmalert and PromQL users have their own passwords in the same Secret
  (`reader-password`, `vmalert-password`, `promql-password`); after changing
  one, restart the ClickHouse pod and the runner. With your own Secret they
  share the admin password until you set `clickhouse.auth.existingSecretReaderKey`,
  `clickhouse.auth.existingSecretVmalertKey` and
  `clickhouse.auth.existingSecretPromqlKey`.
- **OpenShift.** The upgrade has been checked by rendering only; try it on a
  non-production OpenShift cluster first.

### Renaming ClickHouse or using your own Secret

The bundled OpenTelemetry collector finds ClickHouse by the release name. It
does not follow `clickhouse.fullnameOverride`, `clickhouse.nameOverride`,
`clickhouse.auth.existingSecret` or `existingSecretKey`, so set it to match, or
the chart fails to render:

```yaml
opentelemetry-collector:
  extraEnvs:
    - name: CLICKHOUSE_PASSWORD
      valueFrom:
        secretKeyRef:
          name: my-clickhouse-secret
          key: admin-password
  config:
    exporters:
      clickhouse:
        # Only after a rename.
        endpoint: "tcp://my-clickhouse:9000?dial_timeout=10s&compress=lz4&materialized_views_ignore_errors=1"
```

Upgrading from 0.1.32 or earlier:

- The collector's defaults used to be the fixed name
  `nudgebee-agent-clickhouse`. If your release has another name and you gave
  ClickHouse or its Secret that name to match, set the values above.
- `opentelemetry-collector.extraEnvs` and `extraEnvsFrom` are now rendered as
  templates. Write a literal `{{` in them as `{{ "{{" }}`.

## Configuration

All configurable values live in [`charts/nudgebee-agent/values.yaml`](charts/nudgebee-agent/values.yaml). Common overrides:

```yaml
runner:
  # Required
  nudgebee:
    auth_secret_key: "<your-auth-key>"

  # Optional integrations — set the URL to enable
  loki:
    url: ""
  es:
    url: ""
    apiKey: ""
  signoz:
    url: ""
    apiKey: ""
  grafana:
    url: ""
    username: ""
    password: ""

  # Grant write permissions (drain nodes, scale workloads, manage services etc.)
  # Off by default — only enable if you want NudgeBee to perform remediations.
  enableWritePermissions: false

# StorageClass for the PVCs the chart creates (see Storage below)
global:
  storageClass: ""

# The collector subchart can be disabled if not needed. ClickHouse is installed
# together with the collector.
opentelemetry-collector:
  enabled: true
```

Full configuration reference: [installation guide](https://docs.nudgebee.com/docs/installation/agent/installation/).

### Storage

ClickHouse is the only component of *this chart* that claims persistent
storage — one PVC per replica, `50Gi` by default. Left unset, the PVC is
provisioned from the cluster's **default StorageClass**; on clusters that have
none, the PVC stays `Pending` and the ClickHouse pod never starts. Set the class
explicitly:

```yaml
global:
  # Applies to the ClickHouse PVC, the only one this chart creates by default.
  storageClass: "gp3"

clickhouse:
  persistence:
    size: 50Gi
    # Per-component alternative — only consulted when global.storageClass is empty.
    storageClass: ""
```

Or on the command line:

```bash
helm upgrade --install nudgebee-agent nudgebee-agent/nudgebee-agent \
  --namespace nudgebee-agent --create-namespace \
  --set runner.nudgebee.auth_secret_key="<your-auth-key>" \
  --set global.storageClass="gp3" \
  --set clickhouse.persistence.size="100Gi"
```

| Value | Effect |
| --- | --- |
| `""` (default) | `storageClassName` is omitted — the cluster's default StorageClass provisions the volume |
| `"<name>"` | PVCs request that StorageClass (e.g. `gp3`, `managed-csi`, `standard-rwo`) |
| `"-"` | `storageClassName: ""` — dynamic provisioning is disabled, so the PVC binds a pre-created PV |

The `"-"` form is a chart-value convention and works only for the values above,
not for the installer's `-C` flag (see below).

`global.storageClass` takes precedence over `clickhouse.persistence.storageClass`
when both are set. The StorageClass of an existing PVC is immutable, so changing
it on an already-installed release only affects PVCs created afterwards — delete
the old PVC (losing the local traces/logs, which have a 7-day TTL) to move
ClickHouse to a different class.

The stacks `installation.sh` installs alongside the agent claim volumes of their
own, and `-C` sets the class on those too:

| PVC | Size | Value the installer sets |
| --- | --- | --- |
| ClickHouse (this chart) | `50Gi` | `global.storageClass` |
| Prometheus (`kube-prometheus-stack`, via [`kube-prometheus-stack-values.yaml`](kube-prometheus-stack-values.yaml)) | `50Gi` | `prometheus.prometheusSpec.storageSpec.volumeClaimTemplate.spec.storageClassName` |
| Loki (`loki-stack`) | `10Gi` | `loki.persistence.storageClassName` |

Grafana and Alertmanager are left on their chart defaults (no PVC), so nothing
is set for them. Installing the chart directly with `helm` only creates the
ClickHouse PVC — the other two come from stacks the script installs for you.

Before installing anything, the script checks the StorageClass it is about to
use: an unknown `-C` name, or no `-C` on a cluster with no default class, is an
error that lists the classes that do exist. A PVC bound to a missing class only
sits `Pending`, so failing up front is the difference between a one-line message
and a silent stall.

`-C` takes a StorageClass **name** only — not the `"-"` form above, which the
Prometheus and Loki charts do not implement. To bind pre-created PVs, install the
chart directly with `--set global.storageClass=-` and install those stacks
yourself.

## Uninstall

```bash
helm uninstall nudgebee-agent --namespace nudgebee-agent
kubectl delete namespace nudgebee-agent
```

Note: ClickHouse PVCs are not deleted automatically — remove them manually if you no longer need the data.

## Data sent to NudgeBee

By default, the agent forwards:

- Kubernetes object state (deployments, pods, services, etc.) and events
- Cluster and node metrics (via Prometheus scrape)
- Logs, traces, and profiles from `node-agent` (configurable; sensitive HTTP headers are redacted via the `SENSITIVE_HEADERS` env var)

Secrets are explicitly **not** watched, by the runner's change watch or by the deprecated kubewatch forwarder (`kubewatch.config.resource.secret: false`).

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). For security issues, see [SECURITY.md](SECURITY.md).

## License

[Apache License 2.0](LICENSE).
