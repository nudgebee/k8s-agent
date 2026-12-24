# NudgeBee Agent

The agent runs in your cluster, collects Kubernetes state, events, metrics, logs and traces, and sends them to the NudgeBee backend. It connects out to `relay.nudgebee.com` and `collector.nudgebee.com`; no inbound access is needed.

## Prerequisites

- Kubernetes 1.24+ or Red Hat OpenShift
- Helm 3.12+
- A StorageClass for the ClickHouse volume
- A NudgeBee account and agent auth key (<https://nudgebee.com>)

## Install

```bash
helm repo add nudgebee-agent https://nudgebee.github.io/k8s-agent/
helm upgrade --install nudgebee-agent nudgebee-agent/nudgebee-agent \
  -n nudgebee-agent --create-namespace \
  --set runner.nudgebee.auth_secret_key="<your-auth-key>"
```

## Install on OpenShift

Install as a cluster-admin: the chart creates SecurityContextConstraints and ClusterRoles. The node-agent runs under a privileged SecurityContextConstraints.

```bash
helm upgrade --install nudgebee-agent nudgebee-agent/nudgebee-agent \
  -n nudgebee-agent --create-namespace \
  -f https://raw.githubusercontent.com/nudgebee/k8s-agent/main/openshift-values.yaml \
  --set runner.nudgebee.auth_secret_key="<your-auth-key>"
```

To install without any privileged workload, add `--set openshift.createPrivilegedScc=false --set nodeAgent.enabled=false`.

## Verify

```bash
helm test nudgebee-agent -n nudgebee-agent
```

## Upgrade and uninstall

```bash
helm repo update
helm upgrade nudgebee-agent nudgebee-agent/nudgebee-agent -n nudgebee-agent --reset-then-reuse-values  # Helm 3.14+
helm uninstall nudgebee-agent -n nudgebee-agent
```

ClickHouse volumes are not deleted on uninstall.

### Private images and vulnerability scans (0.1.32 and later)

From 0.1.32 the agent no longer copies a workload's pull secrets for image scans
(`runner.scannerAutoCopyPullSecrets` defaults to `false`, because copying them needs
access to Secrets). Images from a registry that needs credentials are then reported as
unscannable. To scan them, do one of:

- add the registry's pull secret to `runnerServiceAccount.imagePullSecrets`; scan and
  script pods carry it too;
- set `runner.scannerAutoCopyPullSecrets: true`, which lets the runner `get` Secrets in
  every namespace.

After the change, start a rescan with **Scan Image** on a workload that uses the image.
Otherwise one image per registry is retried each day.

### Node benchmark image from a mirror

The CIS node benchmark scan reads the node's Kubernetes config through `hostPID` and
read-only host path mounts. The agent runs a scan with that access only from an image
repository in `runner.scannerNodeAccessImages` (default `ghcr.io/nudgebee/kube-bench`;
tags are ignored). If you mirror the benchmark image to your own registry, add the
mirror's repository there, or the benchmark scan is refused. An empty list (or `null`)
refuses every scan with node access.

## Common settings

| Value | Default | Effect |
| --- | --- | --- |
| `runner.nudgebee.auth_secret_key` | `""` | Agent auth key |
| `runner.readOnly` | `false` | Install a strictly read-only role |
| `runner.enableWritePermissions` | `false` | Let the agent change workloads |
| `globalConfig.prometheus_url` | `""` | Prometheus to query; empty means auto-discover |
| `global.storageClass` | `""` | StorageClass for the chart's volumes |
| `nodeAgent.enabled` | `true` | Per-node logs, traces and profiles collector |
| `openshift.enabled` | `false` | Create the OpenShift resources |
| `clickhouse.timeseries.enabled` | `false` | Store metrics in the bundled ClickHouse, for clusters without Prometheus |
| `clickhouse.timeseries.applicationMetrics` | `true` | With it, also store the metrics applications send to the collector over OTLP |
| `vmalert.enabled` | `false` | Evaluate the alert rules on the bundled ClickHouse, for clusters without Prometheus. Needs `clickhouse.timeseries.enabled`. All default rules except `HighErrorCriticalLogs`, which needs more memory than vmalert's ClickHouse user has |
| `tests.image` | UBI 9 minimal | Image of the `helm test` pod |

### Log label projection

On the bundled ClickHouse the runner adds a projection, `nb_labels_v1`, to the logs table. It is an hourly summary of the Kubernetes labels (namespace, workload, pod, container, node, stream, file), which the Logs page reads to list a label's values instead of reading every log line. ClickHouse fills it as logs arrive; logs written before it existed are still read the slow way until they expire.

To remove it, set the runner variable `CLICKHOUSE_LOGS_LABEL_PROJECTION` to `"false"`. Helm replaces the list `runner.additional_env_vars` instead of adding to it, so put the whole list in a values file, with the chart's three defaults and any entries of your own (`helm get values nudgebee-agent -n nudgebee-agent` shows them):

```yaml
# runner-env.yaml
runner:
  additional_env_vars:
    - name: CLICKHOUSE_PORT
      value: "8123"
    - name: CLICKHOUSE_USER
      value: default
    - name: CLICKHOUSE_DB
      value: default
    # your own entries, if you have any
    - name: CLICKHOUSE_LOGS_LABEL_PROJECTION
      value: "false"
```

```sh
helm upgrade nudgebee-agent nudgebee-agent/nudgebee-agent -n nudgebee-agent --reset-then-reuse-values -f runner-env.yaml
```

Do not add `--set 'runner.additional_env_vars[N]…'` to this command instead: it drops the entries the release already has, whatever the index.

The runner then drops the projection within a minute. Any value other than `true` drops it. The runner does not touch a ClickHouse set with `CLICKHOUSE_HOST`; there, run `ALTER TABLE otel_logs ADD PROJECTION nb_labels_v1 (…)` with the statement in `runner/pkg/clickhouse/projection.go` if you want it.

All settings are in `values.yaml`. Full guide: <https://docs.nudgebee.com/docs/installation/agent/installation/>
