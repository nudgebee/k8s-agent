# Configuration

The agent reads its config from environment variables at startup. Variable names align with the existing `nudgebee/k8s-agent` Helm chart Secret so the chart works without major changes — just bump the `runner.image.tag` to a Go-agent image and add the new subsystem toggles below.

## Required

| Variable | Description |
|---|---|
| `WEBSOCKET_RELAY_ADDRESS` | Relay `/register` URL (e.g. `wss://relay.nudgebee.com/register`) |
| `NUDGEBEE_AUTH_SECRET_KEY` | Tenant auth secret. Sent as Basic-Auth on the WS handshake and to the backend. |

## Identification

| Variable | Default | Description |
|---|---|---|
| `NUDGEBEE_ENDPOINT` | (none) | Backend HTTP base URL — alerts forward, refresh_playbook, discovery sink, scanner output upload all need this. |
| `ACCOUNT_ID` | (none) | Tenant account id; sent as `X-NB-Account-Id` on backend HTTP calls. |
| `CLUSTER_NAME` | (none) | Cluster name; sent as `X-NB-Cluster` and used in service-map cluster-filter expansion. |

## HTTP server

| Variable | Default | Description |
|---|---|---|
| `HTTP_LISTEN_ADDR` | `:5000` | Address for the agent's HTTP server (`/api/alerts`, `/metrics`, `/healthz`). |

## Subsystem toggles

The K8s subsystems (discovery, kube reads, pod-exec) **default on** — swapping the runner image is enough; no env additions needed. Operators opt out per-subsystem with `<NAME>=false`.

The subsystems that need extra config (mutate, scanners, GCP) **default off**:

| Toggle | Default | Variable | Notes |
|---|---|---|---|
| Discovery | **on** | `DISCOVERY_ENABLED=false` to disable; `DISCOVERY_RESYNC=30m` | client-go informers; needs RBAC to list/watch core + apps + batch resources |
| Kube reads | **on** | `KUBE_ENABLED=false` to disable | `get_resource` etc. — needs broad cluster read RBAC |
| Pod-exec | **on** | `PODEXEC_ENABLED=false` to disable | Needs a valid relay signature (`RELAY_SIGNING_PUBLIC_KEY`) |
| Mutations | off | `MUTATE_ENABLED=true` | Needs a valid relay signature; configures `dynamic` client for PrometheusRule CRUD |
| Scanners | off | `SCANNERS_ENABLED=true`, `SCANNER_NAMESPACE`, `SCANNER_SERVICE_ACCOUNT` | Needs RBAC to create Jobs in the namespace |
| GCP | off | `GCP_ENABLED=true`, `GCP_PROJECT_ID` | Workload Identity in-cluster |

If a K8s subsystem is enabled but the agent fails to build a K8s client (no kubeconfig, not in-cluster), it logs a warning and disables the K8s subsystems automatically — the agent stays up serving observability proxies.

## Observability targets

| Variable | Required | Description |
|---|---|---|
| `PROMETHEUS_URL` | recommended | Enables `prometheus_*` actions and `service_map` |
| `PROMETHEUS_HEADERS` | optional | Semicolon-separated `Header: value` pairs (e.g. `X-Scope-OrgID: tenant-1`); use for static basic/bearer auth. See [header separator](#header-separator) |
| `AWS_ACCESS_KEY` / `AWS_SECRET_ACCESS_KEY` / `AWS_REGION` | optional | Managed Prometheus: sign requests with AWS SigV4. `AWS_SERVICE_NAME` defaults to `aps` |
| `CORALOGIX_PROMETHEUS_TOKEN` | optional | Managed Prometheus: sent as `token` header |
| `AZURE_USE_MANAGED_ID` / `AZURE_CLIENT_SECRET` (+ `AZURE_CLIENT_ID` / `AZURE_TENANT_ID`) | optional | Managed Prometheus: Azure AD Bearer token (managed identity or client-secret). Precedence: AWS → Coralogix → Azure |
| `LOKI_URL` | optional | Enables `loki_*` actions |
| `LOKI_EXTRA_HEADER` | optional | Same format as PROMETHEUS_HEADERS |
| `LOKI_USERNAME` / `LOKI_PASSWORD` | optional | Loki HTTP Basic-Auth |
| `ELASTICSEARCH_URL` | optional | Enables `query_es*` actions |
| `ELASTICSEARCH_USERNAME` / `_PASSWORD` | optional | Basic auth (one of these or `_APIKEY` is needed if ES requires auth) |
| `ELASTICSEARCH_APIKEY` | optional | Alternative to user/pass |
| `ELASTICSEARCH_HEADER` | optional | Semicolon-separated `Header: value` pairs sent on every ES request (same format as PROMETHEUS_HEADERS). `ELASTICSEARCH_HEADERS` is accepted as an alias — it is what the chart's `runner.es.headers` emits — and `ELASTICSEARCH_HEADER` wins if both are set |
| `ELASTICSEARCH_SSL_VERIFY` | optional | Verify the ES server TLS cert (https only). Default `false` (skip verify), matching the legacy client |
| `SIGNOZ_URL` / `SIGNOZ_API_KEY` | optional | `signoz_*` actions; API key sent as `SIGNOZ-API-KEY` header |
| `SIGNOZ_USER` / `SIGNOZ_PASSWORD` | optional | Alternative auth: JWT minted via `/api/v1/login` (used when `SIGNOZ_API_KEY` is unset) |
| `JAEGER_URL` | optional | `jaeger_*` actions |
| `JAEGER_TOKEN` | optional | Bearer token for the Jaeger query API |
| `CHRONOSPHERE_URL` / `CHRONOSPHERE_API_KEY` | optional | `chronosphere_query_traces`; API key sent as `Authorization: Bearer` |
| `HTTP_PROXY_TARGETS` | optional | `name=url;name=url` for `http_proxy_request` named targets |

## Trigger engine

The agent turns Kubernetes events into Findings through a set of matchers, each
with a suppression window: after a matcher fires for a subject, the same subject
stays quiet for that long. It is what keeps a Pod stuck in CrashLoopBackOff from
producing a Finding on every backoff cycle.

| Variable | Default | Description |
|---|---|---|
| `TRIGGER_RATE_LIMITS` | (none) | Per-matcher window override, `matcher=duration,matcher=duration` (e.g. `pod_crash_loop=5m,pod_oom_killed=30m`). Unset matchers keep their built-in window. |

Chart value: `runner.triggerRateLimits`.

Matcher names: `pod_crash_loop`, `pod_oom_killed`, `image_pull_backoff`,
`job_failure`, `pod_unschedulable`, `node_not_ready`, `node_unschedulable`,
`node_pressure`, `service_no_endpoints`, `babysitter_configmap`, and
`babysitter_<kind>` for `deployment`, `daemonset`, `statefulset`, `ingress` and
`rollout`. An unrecognised name is ignored; the runner logs a warning naming it
and listing the names it accepts, so check the log after setting this.

Only positive durations are accepted — malformed, zero and negative entries are
skipped, and the rest of the string still applies. Zero is rejected rather than
treated as "no limit": the watched conditions re-emit continuously, so it would
mean a Finding every few seconds per affected object rather than simply more of
them.

## Mutation-specific config

| Variable | Description |
|---|---|
| `ALERTMANAGER_URL` | Enables `get_silences`, `add_silence`, `delete_silence` |
| `ALERTMANAGER_HEADERS` | Semicolon-separated headers for AlertManager |
| `LOKI_RULES_URL` | Loki ruler component URL — enables `create_loki_alert_rule`, etc. |
| `LOKI_RULES_HEADERS` | Semicolon-separated headers for Loki rules API |

### Header separator

Every `*_HEADERS` / `*_EXTRA_HEADER` variable takes `Header: value` pairs separated by `;`,
matching the legacy agent:

```
PROMETHEUS_HEADERS=X-Scope-OrgID: tenant-1; Authorization: Bearer abc
```

`,` is still accepted when the value contains no `;` and every comma-separated piece is itself a
`Header: value` pair — earlier releases of this runner split on `,`, so existing configs keep
working. Prefer `;`: it is the only separator that lets a value contain a comma, e.g.
`Accept: text/html, application/json` parses as one header.

## Authentication

| Variable | Required | Description |
|---|---|---|
| `RELAY_SIGNING_PUBLIC_KEY` | for mutations | The relay's Ed25519 public key(s), comma/whitespace-separated for rotation. Without it the agent cannot verify relay signatures: mutations are unreachable and write light actions run unsigned. |
| `WRITE_ACTIONS_REQUIRE_SIGNATURE` | no (default `true`) | With the relay key set, write light actions (see [actions.md](actions.md#auth-class)) need a valid relay signature. `false` is an escape hatch for clock skew or a stale key. |
| `POD_SCRIPT_RUN_REQUIRE_SIGNATURE` | no (default `false`) | Refuse unsigned `pod_script_run_enricher` even without the relay key. |

## RBAC

The agent's ServiceAccount needs:

```yaml
# Read primitives + discovery
- apiGroups: [""]
  resources: [pods, services, namespaces, nodes, configmaps, events]
  verbs: [get, list, watch]
- apiGroups: [apps]
  resources: [deployments, statefulsets, daemonsets, replicasets]
  verbs: [get, list, watch]
- apiGroups: [batch]
  resources: [jobs, cronjobs]
  verbs: [get, list, watch]
# Helm release detection (label-selected secrets)
- apiGroups: [""]
  resources: [secrets]
  verbs: [list, watch]
  resourceNames: []  # filtered server-side by labels in informer

# Pod-exec (only if PODEXEC_ENABLED)
- apiGroups: [""]
  resources: [pods/exec]
  verbs: [create]

# Mutations (only if MUTATE_ENABLED)
- apiGroups: [""]
  resources: [pods, nodes]
  verbs: [delete, patch]
- apiGroups: [""]
  resources: [pods/eviction]
  verbs: [create]
- apiGroups: [apps]
  resources: [deployments, statefulsets, daemonsets]
  verbs: [patch]
- apiGroups: [monitoring.coreos.com]
  resources: [prometheusrules]
  verbs: [get, create, update, delete]

# Scanners (only if SCANNERS_ENABLED)
- apiGroups: [batch]
  resources: [jobs]
  verbs: [create, get, list, watch, delete]
- apiGroups: [""]
  resources: [pods, pods/log]
  verbs: [get, list]
```

Scanners that need cluster-wide reads (`popeye_scan`, `krr_scan`, `trivy_cis_scan`) get them via the `SCANNER_SERVICE_ACCOUNT` — distinct from the agent's own SA so the agent can run with narrower permissions.

### Runner identities

With `RUNNER_IDENTITY_MODE=split` (the chart sets it with `runner.splitIdentities`, default true) the runner makes every Kubernetes call as the account matching it, using short-lived TokenRequest tokens it mints for them (`pkg/identity`):

| Env | Chart sets it to | Used for |
|---|---|---|
| `READER_SERVICE_ACCOUNT` | `<release>-runner-reader` | informers, typed reads, kubectl reads |
| `EXEC_SERVICE_ACCOUNT` | `<release>-runner-exec` (`runner.exec.enabled`) | `pod_bash_enricher`, terminal |
| `WRITER_SERVICE_ACCOUNT` | `<release>-runner-writer` (`runner.changes.enabled`) | mutate actions, rightsizing apply, kubectl writes, `auth can-i`, profiler |

The runner's own account keeps release-namespace housekeeping (script/scan pods, its own PrometheusRules) and mints the tokens. Each kubectl command runs with a private per-command kubeconfig for the reader or writer (a request's `identity` param can force `read`, or `write` when signed — see actions.md); caller identity/endpoint flags, `config`, `debug` and `-v` are refused in this mode. At startup each identity is proven (`SelfSubjectReview`, or a negative access probe where that API is not served) and checked for its permissions; a failing reader makes `/readyz` return 503 and informers do not start; a failing exec or writer only refuses those actions. Checks repeat every 5 minutes. Without the env var every call runs as the runner (legacy).

### Script and scan pod identity

Pods the agent starts run under their own accounts, never the runner's (`templates/script-scanner-service-accounts.yaml`):

| Env | Chart sets it to | Used for |
|---|---|---|
| `SCANNER_SERVICE_ACCOUNT` | `<release>-scanner` | every scan Job; `JobSpec.service_account` is ignored, `no_api_access: true` mounts no token |
| `SCRIPT_SERVICE_ACCOUNT` | `<release>-script` | `pod_script_run_enricher` pods (default `cluster_access: read`; `none` mounts no token) |
| `SCRIPT_WRITE_SERVICE_ACCOUNT` | `<release>-script-write`, only with `runner.scriptPods.allowWrite` | `cluster_access: write`; such a request needs a valid relay signature |

A scan Job's pod settings are bounded whatever account it runs as. `schedule_k8s_job` refuses a request that asks for a privileged container, the host network, a volume other than `emptyDir` or `hostPath`, a host path outside the node-config paths a CIS benchmark reads (`pkg/scanners/podpolicy.go`), a writable host path mount, or an init container that raises its privileges, binds a host port or reads a Secret or ConfigMap through its environment. The error names the refused setting. A pinned node and running as root inside the container stay allowed.

Node access (`hostPID` or a host path) is allowed only to an image whose repository is in `SCANNER_NODE_ACCESS_IMAGES` (chart `runner.scannerNodeAccessImages`, comma-separated, tags and digests ignored; unset = `ghcr.io/nudgebee/kube-bench`, empty = none), with no init containers. Such a pod runs with every capability dropped except `DAC_OVERRIDE` (to read node config whose file modes would hide it from root) and `allowPrivilegeEscalation: false`, and its host path mounts are recursively read-only where the node supports it. A host path may set no `type` or `Directory`.

What this does not bound: a request with an allowed image still chooses its command, and the node-config paths include `/var/lib/kubelet`, which holds the volumes of every pod on the node. Such a pod also runs as root with hostPID, so it can read the filesystem of a root process on the node that holds no capabilities. Who may send such a request is bounded by the relay signature on `schedule_k8s_job` (see actions.md).

`<release>-script` and `<release>-scanner` share `<release>-script-scanner-read`: cluster-wide get/list/watch (the read-only runner rules), no Secrets, no writes, no exec. `<release>-script-write` is bound to the runner's own ClusterRole. When `SCRIPT_SERVICE_ACCOUNT` is unset (a chart older than the image), script pods fall back to `SCANNER_SERVICE_ACCOUNT` and the agent logs a warning.

## Deployment

The agent ships in the `nudgebee/k8s-agent` Helm chart as the `runner` Deployment image (`ghcr.io/nudgebee/nudgebee-agent`). The chart's existing Secret provides every env var the agent needs (NUDGEBEE_ENDPOINT, NUDGEBEE_AUTH_SECRET_KEY, PROMETHEUS_URL, LOKI_URL, ELASTICSEARCH_URL, SIGNOZ_URL, etc.), and discovery / kube reads / pod-exec are default-on, so the agent serves its full surface with zero env additions. The Service name, port, and AlertManager webhook URL stay the same — no AlertManager config change needed.

For mutating actions (drain/cordon/delete + alert-rule CRUD), set `MUTATE_ENABLED=true` and `RELAY_SIGNING_PUBLIC_KEY`. For scanners, set `SCANNERS_ENABLED=true` plus `SCANNER_SERVICE_ACCOUNT`. These are conscious opt-ins because they expand the agent's blast radius.

See [docs/development.md](development.md) for local dev setup.
