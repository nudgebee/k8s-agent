// Package config loads agent configuration from environment variables.
//
// Env vars (chart-compatibility names):
//
//	NUDGEBEE_AUTH_SECRET_KEY   - shared secret for relay and backend Basic-Auth
//	WEBSOCKET_RELAY_ADDRESS    - relay /register URL (ws:// or wss://)
//	NUDGEBEE_ENDPOINT          - backend HTTP base URL (for discovery/alert forward)
//	ACCOUNT_ID                 - tenant account id (sent in greeting; informational)
//	CLUSTER_NAME               - cluster name (informational)
//	TIMESERIES_CLUSTER         - cluster label on ClickHouse's TimeSeries data; filters
//	                             PromQL sent to ClickHouse (empty = no filter)
//	KUBE_STATE_METRICS_ENABLED - serve kube-state-metrics series from the informer
//	                             cache at /metrics/kube-state (default false)
//	CLICKHOUSE_PROMQL_USER     - ClickHouse user PromQL and label queries run as
//	                             (default CLICKHOUSE_USER)
//	CLICKHOUSE_PROMQL_PASSWORD - its password (default CLICKHOUSE_PASSWORD)
//	CLICKHOUSE_PROMQL_MAX_CONCURRENT_QUERIES - how many of those queries run at
//	                             once; the rest wait (default 0, no limit)
//	CLICKHOUSE_PROMQL_MAX_MEMORY - bytes one PromQL or label query may use
//	                             in ClickHouse (default 1000000000)
//	CLICKHOUSE_PROMQL_TIMEOUT  - how long one PromQL query may run while PromQL
//	                             goes to ClickHouse, as a Go duration (default 150s)
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// DefaultClickHousePromQLMaxMemory is ClickHousePromQLMaxMemory when
// CLICKHOUSE_PROMQL_MAX_MEMORY is unset, sized for the chart's ClickHouse pod
// limit (2000Mi).
const DefaultClickHousePromQLMaxMemory = 1_000_000_000

// DefaultClickHousePromQLTimeout is ClickHousePromQLTimeout when
// CLICKHOUSE_PROMQL_TIMEOUT is unset. ClickHouse's PromQL engine is slower
// than a Prometheus: a service map's heaviest queries (TCP and HTTP edges)
// take over a minute on a busy cluster, and the map is not drawn without
// them. The relay waits 180s for the whole map.
const DefaultClickHousePromQLTimeout = 150 * time.Second

type Config struct {
	AuthSecretKey   string
	RelayURL        string
	BackendEndpoint string
	AccountID       string
	ClusterName     string
	// TimeSeriesCluster is the cluster label the collector puts on the
	// node-agent metrics it writes to ClickHouse's TimeSeries table. Kept
	// apart from ClusterName, which the runner also reports to the backend.
	TimeSeriesCluster string
	// KubeStateMetricsEnabled serves a subset of kube-state-metrics from the
	// informer cache at /metrics/kube-state, for the collector to write to
	// ClickHouse's TimeSeries table (pkg/kubestate).
	KubeStateMetricsEnabled bool

	// Optional datasource URLs. Empty = subsystem disabled.
	PrometheusURL     string
	PrometheusHeaders string // raw "Header: value" string, parsed into http.Header
	LokiURL           string
	LokiHeaders       string
	LokiUsername      string // optional Basic-Auth (LOKI_USERNAME)
	LokiPassword      string // optional Basic-Auth (LOKI_PASSWORD)

	// PrometheusDiscoveryEnabled false stops the runner looking for a
	// Prometheus Service in the cluster, at startup and afterwards, so only
	// PROMETHEUS_URL is used. Without one, PromQL can then go to ClickHouse
	// even in a cluster that runs a Prometheus of its own.
	PrometheusDiscoveryEnabled bool

	// LokiDiscoveryEnabled false stops the runner looking for a Loki Service
	// in the cluster at startup, so only LOKI_URL is used. A cluster that ships
	// its logs to its own ClickHouse (logs.collection=node-agent) and runs a
	// Loki it does not want offered sets it.
	LokiDiscoveryEnabled bool

	// Prometheus managed-provider auth (mirrors the legacy prometrix configs).
	// Coralogix uses a `token` header; AWS signs each request with SigV4;
	// Azure mints a Bearer token via managed identity or client-secret.
	CoralogixPrometheusToken string
	AWSAccessKey             string
	AWSSecretAccessKey       string
	AWSServiceName           string // default "aps" (Amazon Managed Prometheus)
	AWSRegion                string
	AzureUseManagedID        string
	AzureClientSecret        string
	AzureClientID            string
	AzureTenantID            string
	AzureResource            string
	AzureMetadataEndpoint    string
	AzureTokenEndpoint       string

	// Elasticsearch
	ElasticsearchURL      string
	ElasticsearchUser     string
	ElasticsearchPassword string
	ElasticsearchAPIKey   string
	// ELASTICSEARCH_HEADERS; ";"-separated "Key: Value" pairs, same form as
	// PROMETHEUS_HEADERS / LOKI_EXTRA_HEADER. Needed by OpenSearch-compatible
	// services that authenticate on a custom header rather than ApiKey or
	// basic auth — Logz.io wants X-API-TOKEN, for instance.
	ElasticsearchHeaders   string
	ElasticsearchEnabled   bool // ELASTICSEARCH_ENABLED; default true when URL is set
	ElasticsearchSSLVerify bool // ELASTICSEARCH_SSL_VERIFY; default false (skip cert verify) to match legacy

	// Signoz
	SignozURL      string
	SignozAPIKey   string
	SignozUser     string
	SignozPassword string

	// Jaeger
	JaegerURL   string
	JaegerToken string // optional Bearer token (JAEGER_TOKEN)

	// Chronosphere
	ChronosphereURL    string
	ChronosphereAPIKey string

	// Pinot
	PinotURL       string
	PinotAuthToken string // optional Bearer token
	PinotUsername  string // optional Basic-Auth
	PinotPassword  string

	// HTTP proxy targets — semicolon-delimited "name=url" pairs.
	// Example: "grafana=http://grafana:3000;datadog=https://api.datadoghq.com"
	// Use "*=ignored" to opt into explicit-URL targets (security risk; off by default).
	HTTPProxyTargets string

	// Loki rules HTTP API URL (separate from LOKI_URL which is for queries).
	LokiRulesURL string

	// GCP — enables gke_logs + gke_traces. Auth via ADC / Workload Identity.
	GCPEnabled   bool
	GCPProjectID string

	// HTTP server (alerts intake + healthz). Default :5000.
	HTTPListenAddr string

	// PprofEnabled exposes net/http/pprof on the HTTP listener. Off by
	// default — the profiling endpoints are unauthenticated and can be
	// abused for DoS/info-disclosure, so enable only for active debugging.
	PprofEnabled bool

	// HTTPActionsEnabled serves POST /api/actions on the HTTP listener, which
	// runs an action without the relay. Off by default: the listener has no
	// authentication. For local testing.
	HTTPActionsEnabled bool

	// Discovery: enabled when DiscoveryEnabled=true. Resync interval is
	// DISCOVERY_RESYNC (default 30m); KUBECONFIG env is honoured by client-go.
	DiscoveryEnabled bool
	DiscoveryResync  time.Duration
	// AlertRulesInterval is how often the agent pushes Prometheus alert
	// rules (api/v1/rules + PrometheusRule CRDs) to the collector's
	// /v1/k8s/discovery endpoint. Gated by DiscoveryEnabled (same toggle
	// that controls the rest of the discovery push loop).
	AlertRulesInterval time.Duration

	// Scalability knobs for large clusters (1k nodes / 100k workloads).
	//
	// DiscoverySnapshotBatching turns the full-load snapshot into N-item
	// batches (DiscoveryBatchSize each) using the envelope's batch fields.
	// OFF by default: it changes the /v1/k8s/discovery wire behavior and the
	// collector must support batch reassembly + deferred deletion-reconcile
	// (accumulate by batch_id, reconcile only on is_last_batch) before it is
	// safe to enable.
	DiscoverySnapshotBatching bool
	DiscoveryBatchSize        int
	// IncrementalBatchSize coalesces up to N queued informer events into one
	// incremental envelope. Default 1 (no coalescing — wire-identical to the
	// historical one-item-per-event path). Raising it sends a multi-item
	// `data` list and requires the collector's incremental handler to iterate
	// `data` rather than read data[0].
	IncrementalBatchSize int
	// IncrementalBatchWindow optionally lets the coalescer wait briefly to
	// accumulate more events. Default 0 (drain the current backlog only).
	IncrementalBatchWindow time.Duration
	// EmitTombstones makes the incremental path emit a `deleted:true` tombstone
	// on resource deletion instead of waiting for the next full snapshot. OFF
	// by default: requires collector support for incremental deletes.
	EmitTombstones bool

	// ForwardPoolSize bounds concurrent event-forward goroutines in pkg/alerts
	// (kubewatch + AlertManager intake). Excess is shed (HTTP 202 already
	// returned). Default 64.
	ForwardPoolSize int
	// KubewatchWorkers / KubewatchQueueSize / KubewatchQueueMaxBytes size the
	// kubewatch intake in pkg/alerts: workers matching events, and how many
	// events (and bytes of them) may wait. Over either bound, events are shed
	// and counted. Defaults 8 / 2048 / 64 MiB.
	KubewatchWorkers       int
	KubewatchQueueSize     int
	KubewatchQueueMaxBytes int64
	// K8sWatchEnabled feeds the trigger matchers from the runner's own
	// informers (pkg/k8swatch) instead of kubewatch, and makes /api/handle
	// ignore kubewatch so a change is never matched twice. K8sWatchWorkers
	// match in parallel; K8sWatchMaxPending bounds the objects with changes
	// waiting (updates to one object coalesce). Defaults false / 8 / 10000.
	K8sWatchEnabled    bool
	K8sWatchWorkers    int
	K8sWatchMaxPending int
	// K8sWatchNamespace and K8sWatchKinds carry kubewatch's `namespace` and
	// `resource` settings over: one namespace (empty: all) and the kinds to
	// watch, lower-case (nil: every kind a matcher reads).
	K8sWatchNamespace string
	K8sWatchKinds     []string
	// K8sWatchCustomResources are the custom resources whose changes the
	// runner's watch reports (configuration_change Findings with a diff).
	// From K8S_WATCH_CUSTOM_RESOURCES, a JSON list; see
	// ParseK8sWatchCustomResources. K8sWatchCustomResourcesErr is why the
	// value was rejected, for main to log; the list is then empty.
	K8sWatchCustomResources    []K8sWatchCustomResource
	K8sWatchCustomResourcesErr error
	// TriggerEventsCache serves the evidence tables on a matched Finding
	// (recent subject / node / namespace events) from a trimmed Event
	// informer instead of three API List calls per match. Default true.
	TriggerEventsCache bool
	// RelayHandlerPoolSize bounds concurrent inbound WS handler goroutines in
	// pkg/relay as a soft outer guard against goroutine pile-up. Default 32.
	RelayHandlerPoolSize int
	// RelayReplyMaxBytes caps one reply sent to the relay; over it the agent
	// answers 413 naming the action and the size. 0 (the default) disables the
	// cap.
	RelayReplyMaxBytes int
	// DiscoveryMaxBodyBytes caps one discovery POST body (JSON, before gzip).
	// A snapshot batch over it is split in two until each part fits; the
	// backend refuses bodies over 16 MiB. 0 disables splitting.
	DiscoveryMaxBodyBytes int

	// TriggerRateLimits overrides the per-matcher suppression window of the
	// trigger engine, keyed by MatcherSpec.Name ("pod_crash_loop",
	// "pod_oom_killed", ...). Empty (the default) leaves every matcher on the
	// window compiled into pkg/triggers.
	//
	// From TRIGGER_RATE_LIMITS, a "name=duration,name=duration" string.
	// Durations are Go's form: "5m", "30s", "2h". See
	// ParseTriggerRateLimits for what is rejected and why.
	TriggerRateLimits map[string]time.Duration

	// Kube primitives (group B): enabled when KubeEnabled=true. Independent
	// of discovery so an operator can run primitives-only without paying
	// for the full informer cache.
	KubeEnabled bool
	// GetResourceMaxBytes caps the JSON one get_resource call returns; over it
	// the call fails and says to scope the request. 0 disables the cap.
	// GetResourceUnscopedConcurrency bounds how many get_resource lists not
	// scoped to a namespace, name or selector run at once; 0 removes the bound.
	// Defaults 64 MiB / 2. A call peaks near 10x its result in heap (the
	// decoded list, then the evidence, which nests the JSON as a string twice),
	// so the two together keep get_resource near 1.3 GB at worst, under the
	// default 2000Mi limit.
	GetResourceMaxBytes            int
	GetResourceUnscopedConcurrency int

	// KubectlAllowWrite lifts the read-only verb allowlist on
	// kubectl_command_executor. Set by the chart from
	// runner.enableWritePermissions — the same switch that grants the service
	// account its write RBAC — so the runner allowlist and cluster RBAC move
	// together. Default false keeps kubectl strictly read-only.
	KubectlAllowWrite bool

	// Scanners (group F): enabled when ScannersEnabled=true. Needs a
	// namespace + service account that Trivy/Popeye/KRR/etc. can run as.
	ScannersEnabled       bool
	ScannerNamespace      string
	ScannerServiceAccount string

	// ScriptServiceAccount is the account pod_script_run_enricher pods run as
	// (the chart's <release>-script: cluster reads, no writes). Empty on a chart that
	// predates it; main then falls back to ScannerServiceAccount.
	ScriptServiceAccount string
	// ScriptWriteServiceAccount is the account a signed script request with
	// cluster_access=write runs as. Empty unless runner.scriptPods.allowWrite.
	ScriptWriteServiceAccount string

	// RunnerIdentityMode "split" makes each Kubernetes call as the reader,
	// exec or writer ServiceAccount (pkg/identity). Set by the chart only when
	// it renders those accounts; anything else = every call as the runner.
	RunnerIdentityMode   string
	ReaderServiceAccount string
	// Exec/WriterServiceAccount are empty when the chart disabled them.
	ExecServiceAccount   string
	WriterServiceAccount string
	// ScopedIdentities maps each runner.scopedIdentities name to its
	// ServiceAccount (RUNNER_SCOPED_IDENTITIES, "name=sa,name=sa"); split
	// mode only. ScopedKubectlDir is where scoped kubectl commands get their
	// working directory (SCOPED_KUBECTL_DIR).
	ScopedIdentities map[string]string
	ScopedKubectlDir string
	// ScopedScriptIdentities are the scoped identity names with allowScripts
	// (RUNNER_SCOPED_SCRIPT_IDENTITIES, "name,name"): pod_script_run_scoped
	// runs a script pod only as one of these.
	ScopedScriptIdentities map[string]struct{}
	// RunnerServiceAccount is the runner pod's own ServiceAccount
	// (RUNNER_SERVICE_ACCOUNT); a scoped identity naming it is dropped.
	RunnerServiceAccount string

	// ScannerAutoCopyPullSecrets lets image scans pull private images by copying
	// the scanned workload's imagePullSecrets into the scanner namespace. On by
	// default: the node-local image copy a scan reuses is routinely gone by scan
	// time, and an unauthenticated re-pull leaves private images unscannable.
	// When off, the agent never reads/copies registry credentials and
	// private-image scans rely on the scanner SA's own pull secrets. Paired with
	// the chart's conditional secret-write RBAC; read-only installs force it off.
	ScannerAutoCopyPullSecrets bool

	// ScannerNodeAccessImages are the image repositories a scan Job may run
	// with hostPID or a hostPath volume (SCANNER_NODE_ACCESS_IMAGES,
	// "repo,repo"; tags and digests are ignored). ScannerNodeAccessImagesSet
	// is false when the variable is unset, and the agent then uses its default
	// (the CIS node benchmark image); set but empty allows none.
	ScannerNodeAccessImages    map[string]struct{}
	ScannerNodeAccessImagesSet bool

	// PodExecEnabled (group D): pod_bash_enricher / pod_script_run_enricher.
	PodExecEnabled bool

	// PodScriptRunRequireSignature stops accepting unsigned
	// pod_script_run_enricher requests even when RELAY_SIGNING_PUBLIC_KEY is
	// not set (in which case none get through). With the key set,
	// WriteActionsRequireSignature already covers it.
	PodScriptRunRequireSignature bool

	// WriteActionsRequireSignature makes the light actions that change the
	// cluster (scan Jobs, alert rules, continuous rightsizing, script pods,
	// kubectl writes, non-GET HTTP proxy calls) need a valid relay signature.
	// Takes effect only when RELAY_SIGNING_PUBLIC_KEY is set: without the key
	// the agent cannot verify any signature, so those actions stay unsigned.
	// On by default; false is the escape hatch for a keyed agent whose writes
	// fail verification (clock skew, a stale key after rotation).
	WriteActionsRequireSignature bool

	// MutateEnabled (group D): delete_pod / cordon / uncordon / rollout_restart.
	// These need a valid relay signature (except the alert-rule light actions).
	MutateEnabled   bool
	AlertManagerURL string

	// VMAlertEnabled: the chart runs vmalert to evaluate alert rules against
	// ClickHouse (no Prometheus). The alert-rule actions then write vmalert
	// rule ConfigMaps instead of PrometheusRules, and the alert-rules push
	// reports those ConfigMaps.
	VMAlertEnabled bool
	// VMAlertURL is the bundled vmalert's base URL. When set, the runner
	// watches it and raises an event when rules are not being evaluated.
	VMAlertURL string

	// RelaySigningPublicKey is the relay-server's global Ed25519 PUBLIC key(s)
	// (comma/whitespace-separated for rotation). When set, the agent verifies
	// relay-signed requests and authorizes any action carrying a valid relay
	// signature — this is how UI-triggered mutations are authorized on native
	// k8s agents. Unset = relay signatures ignored (back-compat).
	RelaySigningPublicKey string

	// ClickHouse — backs the `query_data` action. The chart sets these from
	// the in-cluster ClickHouse Service the agent ships alongside.
	ClickHouseEnabled  bool
	ClickHouseHost     string
	ClickHousePort     int
	ClickHouseUser     string
	ClickHousePassword string
	ClickHouseDB       string
	ClickHouseSSL      bool

	// ServiceMapSource is where service_map reads the eBPF edge and container
	// metrics: "prometheus" (default), "clickhouse" (falls back to Prometheus
	// when ClickHouse cannot serve the window) or "shadow" (serves Prometheus,
	// logs how the ClickHouse map differs). Needs the collector's node-agent
	// metrics pipeline writing into ClickHouse.
	ServiceMapSource string
	// ServiceMapInventory is where service_map gets pods, readiness, replicas,
	// labels and services: "prometheus" (default, the kube_* queries) or
	// "kubernetes" (the runner's informer cache; needs discovery or the k8s
	// watch running).
	ServiceMapInventory string

	// Where logs are written in that ClickHouse, for the logs health check. The
	// chart sets these from the bundled collector's exporter config. Unset (the
	// collector off, or an external writer), they fall back to otel_logs in
	// ClickHouseDB.
	ClickHouseLogsDatabase string
	ClickHouseLogsTable    string
	// ClickHouseLogsCollected: the chart's logs.collection ships this cluster's
	// container logs into that ClickHouse. Set by the chart from that switch
	// only (CLICKHOUSE_LOGS_COLLECTED), and reported as clickhouseLogsCollected.
	ClickHouseLogsCollected bool
	// ClickHouseLogsLabelProjection is CLICKHOUSE_LOGS_LABEL_PROJECTION, as set:
	// the runner keeps the label projection on the logs table when it is "true",
	// drops it for any other value, and leaves the table alone when it is unset
	// (clickhouse.ParseLogLabelProjection). The chart sets "true" for the
	// ClickHouse it bundles; an operator turns it off in additional_env_vars.
	ClickHouseLogsLabelProjection string

	// ClickHouseDiskAlertsEnabled makes the runner read the bundled ClickHouse's
	// system.disks and raise ClickHouseDiskFilling / ClickHouseDiskAlmostFull
	// itself (pkg/clickhousedisk). The chart sets it only where its
	// PrometheusRule with those alerts is not rendered, so they never come twice.
	// ClickHouseStatefulSet names that ClickHouse in the alerts.
	ClickHouseDiskAlertsEnabled bool
	ClickHouseStatefulSet       string

	// ClickHouseReaderUser is a read-only ClickHouse user with query limits, which
	// the chart creates in the bundled ClickHouse. query_data and trace lookups
	// use it; schema changes and the logs table check keep ClickHouseUser.
	// Empty: everything uses ClickHouseUser. ClickHouseReaderPassword is
	// ClickHousePassword when CLICKHOUSE_READER_PASSWORD is not set: charts from
	// before it give both users one password.
	ClickHouseReaderUser     string
	ClickHouseReaderPassword string
	// ClickHouseReaderMaxConcurrentQueries is the reader user's
	// max_concurrent_queries_for_user. The runner runs that many of the
	// reader's queries at once and queues the rest, so ClickHouse doesn't
	// refuse them. 0: no limit.
	ClickHouseReaderMaxConcurrentQueries int
	// ClickHousePromQLUser is the ClickHouse user that PromQL and label lookups
	// run as: the read-only user with memory and concurrency caps that the chart
	// creates in the bundled ClickHouse, or ClickHouseUser without one.
	ClickHousePromQLUser     string
	ClickHousePromQLPassword string
	// ClickHousePromQLMaxConcurrentQueries is that user's
	// max_concurrent_queries_for_user: the runner runs that many of its queries
	// at once and queues the rest, which ClickHouse would refuse. 0 is no limit.
	ClickHousePromQLMaxConcurrentQueries int
	// ClickHousePromQLMaxMemory is the max_memory_usage, in bytes, of each
	// PromQL and label query the runner sends to ClickHouse, so a
	// broad query cannot take the memory that inserts and the other queries
	// share. A value that is not a positive number gives the default:
	// ClickHouse takes 0 as no limit.
	ClickHousePromQLMaxMemory int64
	// ClickHousePromQLTimeout is the PromQL client's HTTP timeout when PromQL
	// can fall back to ClickHouse (no Prometheus configured), and so also the
	// max_execution_time each query gets there. A value that is not a
	// positive duration gives the default.
	ClickHousePromQLTimeout time.Duration
}

// FromEnv reads config from env vars and returns it. Missing required fields
// produce an error; missing optional fields are left blank.
func FromEnv() (*Config, error) {
	c := &Config{
		AuthSecretKey:           os.Getenv("NUDGEBEE_AUTH_SECRET_KEY"),
		RelaySigningPublicKey:   os.Getenv("RELAY_SIGNING_PUBLIC_KEY"),
		RelayURL:                os.Getenv("WEBSOCKET_RELAY_ADDRESS"),
		BackendEndpoint:         os.Getenv("NUDGEBEE_ENDPOINT"),
		AccountID:               os.Getenv("ACCOUNT_ID"),
		ClusterName:             os.Getenv("CLUSTER_NAME"),
		TimeSeriesCluster:       os.Getenv("TIMESERIES_CLUSTER"),
		KubeStateMetricsEnabled: envBool("KUBE_STATE_METRICS_ENABLED", false),
		PrometheusURL:           os.Getenv("PROMETHEUS_URL"),
		PrometheusHeaders:       os.Getenv("PROMETHEUS_HEADERS"), // matches runner.yaml secret
		LokiURL:                 os.Getenv("LOKI_URL"),
		LokiHeaders:             os.Getenv("LOKI_EXTRA_HEADER"), // matches runner.yaml secret
		LokiUsername:            os.Getenv("LOKI_USERNAME"),
		LokiPassword:            os.Getenv("LOKI_PASSWORD"),

		PrometheusDiscoveryEnabled: envBool("PROMETHEUS_DISCOVERY_ENABLED", true),
		LokiDiscoveryEnabled:       envBool("LOKI_DISCOVERY_ENABLED", true),

		// Prometheus managed-provider auth. Defaults mirror the legacy
		// prometrix env handling (utils.py): AWS service defaults to "aps",
		// Azure resource/endpoints have the same fallbacks.
		CoralogixPrometheusToken: os.Getenv("CORALOGIX_PROMETHEUS_TOKEN"),
		AWSAccessKey:             os.Getenv("AWS_ACCESS_KEY"),
		AWSSecretAccessKey:       os.Getenv("AWS_SECRET_ACCESS_KEY"),
		AWSServiceName:           cmp(os.Getenv("AWS_SERVICE_NAME"), "aps"),
		AWSRegion:                os.Getenv("AWS_REGION"),
		AzureUseManagedID:        os.Getenv("AZURE_USE_MANAGED_ID"),
		AzureClientSecret:        os.Getenv("AZURE_CLIENT_SECRET"),
		AzureClientID:            os.Getenv("AZURE_CLIENT_ID"),
		AzureTenantID:            os.Getenv("AZURE_TENANT_ID"),
		AzureResource:            cmp(os.Getenv("AZURE_RESOURCE"), "https://prometheus.monitor.azure.com"),
		AzureMetadataEndpoint:    cmp(os.Getenv("AZURE_METADATA_ENDPOINT"), "http://169.254.169.254/metadata/identity/oauth2/token"),
		AzureTokenEndpoint:       os.Getenv("AZURE_TOKEN_ENDPOINT"),
		ElasticsearchURL:         os.Getenv("ELASTICSEARCH_URL"),
		ElasticsearchUser:        os.Getenv("ELASTICSEARCH_USERNAME"),
		ElasticsearchPassword:    os.Getenv("ELASTICSEARCH_PASSWORD"),
		ElasticsearchAPIKey:      os.Getenv("ELASTICSEARCH_APIKEY"),
		ElasticsearchHeaders:     os.Getenv("ELASTICSEARCH_HEADERS"),
		// ELASTICSEARCH_ENABLED is the explicit opt-in for ES as the logs
		// provider, defaulting false to match the legacy agent
		// (env_vars.ELASTICSEARCH_ENABLED = load_bool(..., False)) and the prod
		// chart (runner.es.enabled: false). ES must be turned on deliberately —
		// a bare ELASTICSEARCH_URL (e.g. the prod chart's default
		// monitoring.svc URL carried into a values file) must NOT auto-select
		// ES and mask an explicitly-configured provider like SigNoz.
		ElasticsearchEnabled: envBool("ELASTICSEARCH_ENABLED", false),
		// ELASTICSEARCH_SSL_VERIFY defaults false — the legacy client passes
		// verify_certs=False by default, so we skip cert verification unless
		// the operator opts in. Only affects https URLs.
		ElasticsearchSSLVerify: envBool("ELASTICSEARCH_SSL_VERIFY", false),
		SignozURL:              os.Getenv("SIGNOZ_URL"),
		SignozAPIKey:           os.Getenv("SIGNOZ_API_KEY"),
		SignozUser:             os.Getenv("SIGNOZ_USER"),
		SignozPassword:         os.Getenv("SIGNOZ_PASSWORD"),
		// JAEGER_URL drives the jaeger read-proxy handlers + light-action
		// allowlist. Fall back to JAEGER_QUERY_URL (the var the telemetry
		// heartbeat uses to tell the backend jaeger is enabled) so a
		// deployment that only sets JAEGER_QUERY_URL doesn't end up with the
		// backend dispatching jaeger_query_* while the agent rejects them as
		// "not in light-action allowlist".
		JaegerURL:          cmp(os.Getenv("JAEGER_URL"), os.Getenv("JAEGER_QUERY_URL")),
		JaegerToken:        os.Getenv("JAEGER_TOKEN"),
		ChronosphereURL:    os.Getenv("CHRONOSPHERE_URL"),
		ChronosphereAPIKey: os.Getenv("CHRONOSPHERE_API_KEY"),
		PinotURL:           os.Getenv("PINOT_URL"),
		PinotAuthToken:     os.Getenv("PINOT_AUTH_TOKEN"),
		PinotUsername:      os.Getenv("PINOT_USERNAME"),
		PinotPassword:      os.Getenv("PINOT_PASSWORD"),
		HTTPProxyTargets:   os.Getenv("HTTP_PROXY_TARGETS"),
		LokiRulesURL:       os.Getenv("LOKI_RULES_URL"),
		HTTPListenAddr:     cmp(os.Getenv("HTTP_LISTEN_ADDR"), ":5000"),
		PprofEnabled:       envBool("PPROF_ENABLED", false),
		HTTPActionsEnabled: envBool("HTTP_ACTIONS_ENABLED", false),
		// K8s subsystems default-on so the agent is drop-in compatible with
		// the legacy runner Deployment — no env additions needed for cutover.
		// Operators can opt out per-subsystem via DISCOVERY_ENABLED=false etc.
		DiscoveryEnabled:   envBool("DISCOVERY_ENABLED", true),
		DiscoveryResync:    parseDuration(os.Getenv("DISCOVERY_RESYNC"), 30*time.Minute),
		AlertRulesInterval: parseDuration(os.Getenv("ALERT_RULES_INTERVAL"), 30*time.Minute),
		// Scalability knobs — wire-changing features OFF by default (need
		// collector support).
		DiscoverySnapshotBatching:      envBool("DISCOVERY_SNAPSHOT_BATCHING", false),
		DiscoveryBatchSize:             envInt("DISCOVERY_BATCH_SIZE", 1000),
		IncrementalBatchSize:           envInt("DISCOVERY_INCREMENTAL_BATCH_SIZE", 1),
		IncrementalBatchWindow:         parseDuration(os.Getenv("DISCOVERY_INCREMENTAL_BATCH_WINDOW"), 0),
		EmitTombstones:                 envBool("DISCOVERY_EMIT_TOMBSTONES", false),
		ForwardPoolSize:                envInt("FORWARD_POOL_SIZE", 64),
		KubewatchWorkers:               envInt("KUBEWATCH_WORKERS", 8),
		KubewatchQueueSize:             envInt("KUBEWATCH_QUEUE_SIZE", 2048),
		KubewatchQueueMaxBytes:         int64(envInt("KUBEWATCH_QUEUE_MAX_BYTES", 64<<20)),
		TriggerEventsCache:             envBool("TRIGGER_EVENTS_CACHE", true),
		K8sWatchEnabled:                envBool("K8S_WATCH_ENABLED", false),
		K8sWatchWorkers:                envInt("K8S_WATCH_WORKERS", 8),
		K8sWatchMaxPending:             envInt("K8S_WATCH_MAX_PENDING", 10000),
		K8sWatchNamespace:              strings.TrimSpace(os.Getenv("K8S_WATCH_NAMESPACE")),
		K8sWatchKinds:                  envList("K8S_WATCH_KINDS"),
		RelayHandlerPoolSize:           envInt("RELAY_HANDLER_POOL_SIZE", 32),
		RelayReplyMaxBytes:             envInt("RELAY_REPLY_MAX_BYTES", 0),
		DiscoveryMaxBodyBytes:          envInt("DISCOVERY_MAX_BODY_BYTES", 15<<20),
		TriggerRateLimits:              ParseTriggerRateLimits(os.Getenv("TRIGGER_RATE_LIMITS")),
		KubeEnabled:                    envBool("KUBE_ENABLED", true),
		GetResourceMaxBytes:            envInt("GET_RESOURCE_MAX_BYTES", 64<<20),
		GetResourceUnscopedConcurrency: envInt("GET_RESOURCE_UNSCOPED_CONCURRENCY", 2),
		KubectlAllowWrite:              envBool("KUBECTL_ALLOW_WRITE", false),
		PodExecEnabled:                 envBool("PODEXEC_ENABLED", true),
		PodScriptRunRequireSignature:   envBool("POD_SCRIPT_RUN_REQUIRE_SIGNATURE", false),
		WriteActionsRequireSignature:   envBool("WRITE_ACTIONS_REQUIRE_SIGNATURE", true),
		// Off by default — these need extra config (scanner SA, GCP ADC):
		ScannersEnabled:           envBool("SCANNERS_ENABLED", false),
		ScannerNamespace:          cmp(os.Getenv("SCANNER_NAMESPACE"), "nudgebee-agent"),
		ScannerServiceAccount:     os.Getenv("SCANNER_SERVICE_ACCOUNT"),
		ScriptServiceAccount:      os.Getenv("SCRIPT_SERVICE_ACCOUNT"),
		ScriptWriteServiceAccount: os.Getenv("SCRIPT_WRITE_SERVICE_ACCOUNT"),
		RunnerIdentityMode:        os.Getenv("RUNNER_IDENTITY_MODE"),
		ReaderServiceAccount:      os.Getenv("READER_SERVICE_ACCOUNT"),
		ExecServiceAccount:        os.Getenv("EXEC_SERVICE_ACCOUNT"),
		WriterServiceAccount:      os.Getenv("WRITER_SERVICE_ACCOUNT"),
		ScopedIdentities:          ParseScopedIdentities(os.Getenv("RUNNER_SCOPED_IDENTITIES")),
		ScopedKubectlDir:          os.Getenv("SCOPED_KUBECTL_DIR"),
		ScopedScriptIdentities:    ParseNameSet(os.Getenv("RUNNER_SCOPED_SCRIPT_IDENTITIES")),
		RunnerServiceAccount:      os.Getenv("RUNNER_SERVICE_ACCOUNT"),
		// On by default: an image scan runs the target image as its own container,
		// and the node-local copy it relies on is routinely gone by scan time
		// (containerd GCs the image record, the workload rolled, a spot node was
		// replaced). Without the workload's own pull credentials the re-pull is
		// unauthenticated and every private image is permanently unscannable. The
		// copies are namespaced to the scanner namespace and owned by the scan Job,
		// so they are GC'd with it. Set to false to keep the agent from reading any
		// registry credential; readOnly installs force it off via the chart.
		ScannerAutoCopyPullSecrets:    envBool("SCANNER_AUTO_COPY_PULL_SECRETS", true),
		MutateEnabled:                 envBool("MUTATE_ENABLED", false),
		AlertManagerURL:               os.Getenv("ALERTMANAGER_URL"),
		VMAlertEnabled:                envBool("VMALERT_ENABLED", false),
		VMAlertURL:                    os.Getenv("VMALERT_URL"),
		GCPEnabled:                    envBool("GCP_ENABLED", false),
		GCPProjectID:                  os.Getenv("GCP_PROJECT_ID"),
		ClickHouseEnabled:             envBool("CLICKHOUSE_ENABLED", true),
		ClickHouseHost:                os.Getenv("CLICKHOUSE_HOST"),
		ClickHousePort:                envInt("CLICKHOUSE_PORT", 8123),
		ClickHouseUser:                os.Getenv("CLICKHOUSE_USER"),
		ClickHousePassword:            os.Getenv("CLICKHOUSE_PASSWORD"),
		ClickHouseDB:                  cmp(os.Getenv("CLICKHOUSE_DB"), "default"),
		ClickHouseSSL:                 envBool("CLICKHOUSE_SSL_ENABLED", false),
		ServiceMapSource:              cmp(os.Getenv("SERVICE_MAP_SOURCE"), "prometheus"),
		ServiceMapInventory:           cmp(os.Getenv("SERVICE_MAP_INVENTORY"), "prometheus"),
		ClickHouseLogsTable:           cmp(os.Getenv("CLICKHOUSE_LOGS_TABLE"), "otel_logs"),
		ClickHouseLogsCollected:       envBool("CLICKHOUSE_LOGS_COLLECTED", false),
		ClickHouseLogsLabelProjection: os.Getenv("CLICKHOUSE_LOGS_LABEL_PROJECTION"),
		ClickHouseReaderUser:          os.Getenv("CLICKHOUSE_READER_USER"),
		ClickHouseReaderPassword:      cmp(os.Getenv("CLICKHOUSE_READER_PASSWORD"), os.Getenv("CLICKHOUSE_PASSWORD")),

		ClickHouseDiskAlertsEnabled: envBool("CLICKHOUSE_DISK_ALERTS_ENABLED", false),
		ClickHouseStatefulSet:       os.Getenv("CLICKHOUSE_STATEFULSET"),
	}
	c.ClickHouseLogsDatabase = cmp(os.Getenv("CLICKHOUSE_LOGS_DATABASE"), c.ClickHouseDB)
	c.ClickHouseReaderMaxConcurrentQueries = envInt("CLICKHOUSE_READER_MAX_CONCURRENT_QUERIES", 0)
	c.ClickHousePromQLUser, c.ClickHousePromQLPassword = c.ClickHouseUser, c.ClickHousePassword
	if u := os.Getenv("CLICKHOUSE_PROMQL_USER"); u != "" {
		c.ClickHousePromQLUser = u
		c.ClickHousePromQLPassword = cmp(os.Getenv("CLICKHOUSE_PROMQL_PASSWORD"), c.ClickHousePassword)
	}
	c.ClickHousePromQLMaxConcurrentQueries = envInt("CLICKHOUSE_PROMQL_MAX_CONCURRENT_QUERIES", 0)
	c.ClickHousePromQLMaxMemory = DefaultClickHousePromQLMaxMemory
	if n, err := strconv.ParseInt(os.Getenv("CLICKHOUSE_PROMQL_MAX_MEMORY"), 10, 64); err == nil && n > 0 {
		c.ClickHousePromQLMaxMemory = n
	}
	if c.ClickHousePromQLTimeout = parseDuration(os.Getenv("CLICKHOUSE_PROMQL_TIMEOUT"), DefaultClickHousePromQLTimeout); c.ClickHousePromQLTimeout <= 0 {
		c.ClickHousePromQLTimeout = DefaultClickHousePromQLTimeout
	}
	c.K8sWatchCustomResources, c.K8sWatchCustomResourcesErr = ParseK8sWatchCustomResources(os.Getenv("K8S_WATCH_CUSTOM_RESOURCES"))
	if v, ok := os.LookupEnv("SCANNER_NODE_ACCESS_IMAGES"); ok {
		c.ScannerNodeAccessImages, c.ScannerNodeAccessImagesSet = ParseNameSet(v), true
	}
	// Azure token endpoint defaults to the tenant-scoped login URL, mirroring
	// the legacy f-string default (utils.py).
	if c.AzureTokenEndpoint == "" {
		c.AzureTokenEndpoint = "https://login.microsoftonline.com/" + c.AzureTenantID + "/oauth2/token"
	}
	if c.RelayURL == "" {
		return nil, errors.New("WEBSOCKET_RELAY_ADDRESS not set")
	}
	if c.AuthSecretKey == "" {
		return nil, errors.New("NUDGEBEE_AUTH_SECRET_KEY not set")
	}
	return c, nil
}

// cmp returns a if non-empty, otherwise fallback.
func cmp(a, fallback string) string {
	if a != "" {
		return a
	}
	return fallback
}

// envBool reads a "true"/"false" env var with a fallback when unset. Any
// value that's neither "true" nor "false" is treated as fallback (so a
// stray empty string or "1" doesn't silently flip a setting).
func envBool(name string, fallback bool) bool {
	switch os.Getenv(name) {
	case "true":
		return true
	case "false":
		return false
	default:
		return fallback
	}
}

// envInt reads an int env var with a fallback when unset or invalid.
func envInt(name string, fallback int) int {
	s := os.Getenv(name)
	if s == "" {
		return fallback
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return fallback
	}
	return n
}

// envList reads a comma-separated, lower-cased list. Unset gives nil; set but
// empty gives an empty, non-nil list.
func envList(name string) []string {
	s, ok := os.LookupEnv(name)
	if !ok {
		return nil
	}
	out := []string{}
	for _, part := range strings.Split(s, ",") {
		if part = strings.ToLower(strings.TrimSpace(part)); part != "" {
			out = append(out, part)
		}
	}
	return out
}

func parseDuration(s string, fallback time.Duration) time.Duration {
	if s == "" {
		return fallback
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return fallback
	}
	return d
}

// K8sWatchCustomResource is one entry of K8S_WATCH_CUSTOM_RESOURCES.
type K8sWatchCustomResource struct {
	Group    string `json:"group"`
	Resource string `json:"resource"`
	// Version is optional; empty means the API server's preferred version
	// at runner start.
	Version string `json:"version,omitempty"`
	// DiffPaths are the top-level fields diffed and sent; empty means
	// ["spec"].
	DiffPaths []string `json:"diffPaths,omitempty"`
}

// ParseK8sWatchCustomResources parses K8S_WATCH_CUSTOM_RESOURCES. Empty is no
// entries. Malformed JSON, an entry without a group or resource, or a
// diffPaths entry naming metadata (always sent) or a nested path is an error,
// and no entries are returned: an operator who listed resources must see the
// value refused, not watch a subset of it.
func ParseK8sWatchCustomResources(s string) ([]K8sWatchCustomResource, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	var out []K8sWatchCustomResource
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return nil, fmt.Errorf("K8S_WATCH_CUSTOM_RESOURCES is not a JSON list: %w", err)
	}
	for i, e := range out {
		if strings.TrimSpace(e.Group) == "" || strings.TrimSpace(e.Resource) == "" {
			return nil, fmt.Errorf("K8S_WATCH_CUSTOM_RESOURCES[%d]: group and resource are required", i)
		}
		for _, p := range e.DiffPaths {
			if p == "" || p == "metadata" || p == "apiVersion" || p == "kind" || strings.ContainsAny(p, ".[") {
				return nil, fmt.Errorf("K8S_WATCH_CUSTOM_RESOURCES[%d]: diffPaths entry %q must be a top-level field other than metadata, apiVersion and kind", i, p)
			}
		}
	}
	return out, nil
}

// ParseTriggerRateLimits parses a "name=duration,name=duration" string into
// per-matcher suppression windows. Used for the TRIGGER_RATE_LIMITS env var.
//
// Malformed pairs are skipped rather than fatal: this knob is reached for while
// something is already going wrong (an alert is too quiet, or too loud), and a
// typo in one entry should not take the agent down or silently discard the
// entries around it.
//
// Only positive durations are accepted. Zero means "no rate limit" inside the
// engine, and the conditions these matchers watch re-emit constantly — a Pod in
// CrashLoopBackOff produces a kubewatch UPDATE on every backoff cycle, plus
// resyncs — so a zero here is not "more alerts", it is a Finding every few
// seconds for every affected Pod. Lowering the window is supported; removing it
// is not.
func ParseTriggerRateLimits(s string) map[string]time.Duration {
	out := map[string]time.Duration{}
	if s == "" {
		return out
	}
	for _, pair := range strings.Split(s, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		i := strings.IndexByte(pair, '=')
		if i <= 0 {
			continue
		}
		name := strings.TrimSpace(pair[:i])
		d, err := time.ParseDuration(strings.TrimSpace(pair[i+1:]))
		if err != nil || d <= 0 || name == "" {
			continue
		}
		out[name] = d
	}
	return out
}

// ParseScopedIdentities parses RUNNER_SCOPED_IDENTITIES, "name=sa,name=sa",
// into name -> ServiceAccount. Entries without both parts are skipped; nil
// when there are none.
func ParseScopedIdentities(s string) map[string]string {
	var out map[string]string
	for _, pair := range strings.Split(s, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(pair), "=")
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if ok && k != "" && v != "" {
			if out == nil {
				out = map[string]string{}
			}
			out[k] = v
		}
	}
	return out
}

// ParseNameSet parses a comma-separated list of names into a set, skipping
// empty entries; nil when there are none.
func ParseNameSet(s string) map[string]struct{} {
	var out map[string]struct{}
	for _, name := range strings.Split(s, ",") {
		if name = strings.TrimSpace(name); name != "" {
			if out == nil {
				out = map[string]struct{}{}
			}
			out[name] = struct{}{}
		}
	}
	return out
}

// ParseTargets parses a "name=url;name=url" string into a map. Used for
// HTTP_PROXY_TARGETS env var.
func ParseTargets(s string) map[string]string {
	out := map[string]string{}
	if s == "" {
		return out
	}
	for _, pair := range strings.Split(s, ";") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		i := strings.IndexByte(pair, '=')
		if i <= 0 {
			continue
		}
		k := strings.TrimSpace(pair[:i])
		v := strings.TrimSpace(pair[i+1:])
		if k != "" {
			out[k] = v
		}
	}
	return out
}

// ParseHeaders splits a "Header: value" list into an http.Header. Returns an
// empty Header for empty input. Same shape used by the GRAFANA_EXTRA_HEADER /
// LOKI_EXTRA_HEADER / PROMETHEUS_HEADERS / ELASTICSEARCH_HEADER pattern.
//
// ";" is the canonical separator: the legacy Python agent splits every one of
// these vars on ";" (prometheus/utils.go, loki_client, grafana_client,
// es_client, silence_utils), so a header *value* may itself contain a comma
// (e.g. a multi-value Accept header) without being truncated.
//
// "," is still accepted as a fallback when the input contains no ";", because
// this runner shipped comma-splitting from its first release and live
// deployments were configured against that. Such configs keep working; they
// just cannot express a comma inside a value. New config should use ";".
// HeadersUseLegacyCommaSplit reports whether a given value took that path, so
// callers can log a deprecation notice.
func ParseHeaders(s string) http.Header {
	h := http.Header{}
	if s == "" {
		return h
	}
	sep := ";"
	if HeadersUseLegacyCommaSplit(s) {
		sep = ","
	}
	for _, part := range strings.Split(s, sep) {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		i := strings.IndexByte(part, ':')
		if i <= 0 {
			continue
		}
		k := strings.TrimSpace(part[:i])
		v := strings.TrimSpace(part[i+1:])
		if k != "" {
			h.Add(k, v)
		}
	}
	return h
}

// HeadersUseLegacyCommaSplit reports whether s must be split on "," rather
// than the canonical ";" — i.e. it carries no ";" and *every* comma-separated
// piece independently looks like a "Header: value" pair.
//
// That last condition is what keeps a comma inside a single header's value
// safe: "Accept: text/html, application/json" splits into a piece with no
// colon, so it is treated as one header whose value contains a comma (the
// legacy behavior) instead of being truncated at the comma. Meanwhile a
// genuine multi-header config written the old way, "X-A: 1, X-B: 2", still
// parses as two headers.
func HeadersUseLegacyCommaSplit(s string) bool {
	if strings.Contains(s, ";") || !strings.Contains(s, ",") {
		return false
	}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if i := strings.IndexByte(part, ':'); i <= 0 {
			return false
		}
	}
	return true
}
