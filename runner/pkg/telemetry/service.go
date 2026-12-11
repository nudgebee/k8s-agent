// Package telemetry posts a periodic ClusterStatus snapshot to the backend so
// the UI can show "Prometheus / AlertManager / Loki / Traces /
// NodeAgent connected".
//
// The collector reads a handful of fields directly out of `activity_stats`
// : prometheusUrl, prometheusConnection, logsConnection,
// logsConnectionProvider, traceProvider, tracesEnabled) and stores the rest
// of the dict as `connection_status` JSON in the `agent` table — that's what
// the UI reads to render the per-datasource Connected/Disconnected pills.
//
// Inputs that need K8s/Prometheus access (NodeAgentCount via PromQL,
// LogsProviderStatus via Loki/Signoz health) are
// computed by the caller and passed in via Datasources, so this package stays
// dependency-free and unit-testable.
package telemetry

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/nudgebee/nudgebee-agent/pkg/redact"
)

// ActivityStats is the activity-stats payload. Pydantic on the legacy side
// emits camelCase wire keys for all fields except the snake_case ones
// (`schedule_jobs`, `log_provider_config`); we match exactly so the
// collector + UI parsers see what they expect.
//
// `Optional[T]` fields are emitted as null when unset — Go's `omitempty`
// mostly produces the same output (skipping vs null is a difference the
// collector tolerates because every read uses `.get()` with a default).
// We keep `omitempty` on the strings/maps and explicit emit on
// numerics/bools so a `false`/`0` is always present.
//
// OpencostConnection and OpencostConnectionError are always false and "": the
// agent no longer runs or probes OpenCost, cost is computed server-side. The
// keys stay on the wire because the collector merges activity_stats into
// `agent.connection_status` with jsonb `||` — omitting them would strand a
// `true` (or an error) reported by an older agent, and the server only takes
// over cost for clusters where opencostConnection is not true.
type ActivityStats struct {
	AlertManagerConnection  bool     `json:"alertManagerConnection"`
	PrometheusConnection    bool     `json:"prometheusConnection"`
	PrometheusRetentionTime string   `json:"prometheusRetentionTime,omitempty"`
	TracesEnabled           bool     `json:"tracesEnabled"`
	LogsConnectionProvider  string   `json:"logsConnectionProvider,omitempty"`
	LogsConnection          bool     `json:"logsConnection"`
	NodeAgentConnection     bool     `json:"nodeAgentConnection"`
	NodeAgentCount          int      `json:"nodeAgentCount"`
	OpencostConnection      bool     `json:"opencostConnection"`
	GrafanaEnabled          bool     `json:"grafanaEnabled"`
	Errors                  []string `json:"errors"`
	InstallationNamespace   string   `json:"installationNamespace,omitempty"`
	// Per-feature health-check failure reasons, populated only when the
	// corresponding *Connection probe failed (e.g. "HTTP 401: token is
	// expired"). The UI renders these next to the "Disconnected" status.
	//
	// Like TracesConnectionError below, deliberately no `omitempty`: the
	// collector merges activity_stats into `agent.connection_status` with the
	// jsonb `||` operator, so an omitted key would strand the last failure
	// reason in the DB after the datasource recovers — an explicit "" is
	// required to clear it.
	PrometheusConnectionError   string         `json:"prometheusConnectionError"`
	AlertManagerConnectionError string         `json:"alertManagerConnectionError"`
	LogsConnectionError         string         `json:"logsConnectionError"`
	OpencostConnectionError     string         `json:"opencostConnectionError"`
	LogProviderConfig           map[string]any `json:"log_provider_config,omitempty"`
	LogProviderURL              string         `json:"logProviderUrl,omitempty"`
	PrometheusURL               string         `json:"prometheusUrl,omitempty"`
	// PrometheusBackend is where PromQL goes: "prometheus", "clickhouse" (the
	// Prometheus query API over the node-agent TimeSeries table, which holds
	// no cAdvisor or kube-state metrics) or "" with neither. Always sent, so
	// the jsonb merge does not keep a stale value.
	PrometheusBackend          string            `json:"prometheusBackend"`
	PrometheusAdditionalLabels map[string]string `json:"prometheusAdditionalLabels,omitempty"`
	AlertManagerURL            string            `json:"alertmanagerUrl,omitempty"`
	TracesURL                  string            `json:"tracesUrl,omitempty"`
	AutoScalerVersion          string            `json:"autoScalerVersion,omitempty"`
	AutoScalerEnabled          bool              `json:"autoScalerEnabled"`
	AutoScalerNamespace        string            `json:"autoScalerNamespace,omitempty"`
	AutoScalerType             string            `json:"autoScalerType,omitempty"`
	AgentURL                   string            `json:"agentUrl,omitempty"`
	AgentWSEnabled             bool              `json:"agentWSEnabled"`
	HealthCheckDuration        float64           `json:"healthCheckDuration,omitempty"`
	TraceProvider              string            `json:"traceProvider,omitempty"`
	TraceProviderConfig        map[string]any    `json:"traceProviderConfig,omitempty"`
	// TracesConnectionError is the reason traces are disconnected, rendered by
	// the UI's Agent Health card under the Traces pill ("Reason - ...").
	//
	// Deliberately no `omitempty`: the collector merges activity_stats into
	// `agent.connection_status` with the jsonb `||` operator, so an omitted key
	// leaves the previous value in place. Once ClickHouse recovers we must post
	// an explicit "" to clear the stale reason — dropping the key would strand
	// it in the DB forever.
	TracesConnectionError string `json:"tracesConnectionError"`

	// ClickHouse logs, reported beside the logs provider above rather than in
	// its place, so a cluster can read logs from ClickHouse without the agent
	// dropping its Loki. ClickhouseLogsConnection means ClickHouse answers and
	// the logs table is present — not that logs are arriving. Table is the
	// checked `database.table`, empty when the agent has no ClickHouse client.
	// No omitempty, for the same jsonb-merge reason as tracesConnectionError:
	// a false or "" must overwrite a stale true or reason.
	ClickhouseLogsConnection      bool   `json:"clickhouseLogsConnection"`
	ClickhouseLogsConnectionError string `json:"clickhouseLogsConnectionError"`
	ClickhouseLogsTable           string `json:"clickhouseLogsTable"`
	// ClickhouseLogsCollected: the chart's logs.collection ships this cluster's
	// container logs into that ClickHouse. Without it the logs table holds at
	// most OTLP logs from instrumented apps, so the backend doesn't offer it as
	// the cluster's logs provider. No omitempty: false must overwrite a stale true.
	ClickhouseLogsCollected bool `json:"clickhouseLogsCollected"`

	// Alert-rule write capabilities, read by api-server before it offers an edit
	// or disable of a Prometheus rule. No omitempty: a false must overwrite a
	// stale true in connection_status (same jsonb merge as above).
	//
	// AlertRuleLocatorWrites: this agent edits/removes a rule inside the
	// PrometheusRule named in the request (instead of the canonical CR only).
	AlertRuleLocatorWrites bool `json:"alertRuleLocatorWrites"`
	// PrometheusRuleClusterWrite: the agent's service account may update
	// PrometheusRules in every namespace (false for a runner.readOnly install,
	// which can write only in its own namespace).
	PrometheusRuleClusterWrite bool `json:"prometheusRuleClusterWrite"`

	// Request signing, so the backend can see which agents verify the relay's
	// signature. No omitempty, same jsonb-merge reason as above.
	//
	// RelaySignatureVerification: RELAY_SIGNING_PUBLIC_KEY is set and parsed.
	RelaySignatureVerification bool `json:"relaySignatureVerification"`
	// WriteActionsRequireSignature: actions that change the cluster need a
	// valid relay signature (verification on and not switched off).
	WriteActionsRequireSignature bool `json:"writeActionsRequireSignature"`

	// IdentityMode is "split" when Kubernetes calls run as the reader / exec /
	// writer accounts, "legacy" when they run as the runner's own account.
	// The backend counts legacy agents before the runner's ClusterRole is
	// removed. IdentityProblems names each identity whose last check failed
	// (identity -> reason); empty when all pass. No omitempty (jsonb merge).
	IdentityMode     string            `json:"identityMode"`
	IdentityProblems map[string]string `json:"identityProblems"`
	// ScopedIdentities names the chart's runner.scopedIdentities, sorted;
	// empty when none. No omitempty (jsonb merge).
	ScopedIdentities []string `json:"scopedIdentities"`
}

// ClusterStatus is the wire payload posted to /v1/k8s/telemetry.
type ClusterStatus struct {
	AccountID    string        `json:"account_id,omitempty"`
	ClusterID    string        `json:"cluster_id,omitempty"`
	Version      string        `json:"version"`
	LastAlertAt  string        `json:"last_alert_at,omitempty"`
	LightActions []string      `json:"light_actions"`
	Stats        ClusterStats  `json:"stats"`
	ActivityStat ActivityStats `json:"activity_stats"`
	Playbooks    []any         `json:"playbooks"`
	SchedJobs    []any         `json:"schedule_jobs,omitempty"`
}

// ClusterStats is the cluster-stats payload. `the backend` reads
// `provider` and `k8s_version`; the seven provider_* fields + `cluster_name`
// are consumed by the cloud_account_attrs auto-populate path.
//
// The provider_* + cluster_name fields intentionally omit `omitempty` — Python
// declares them as `Optional[str] = ""` (Pydantic v1 default), which always
// emits the empty string. The backend's UPSERT skips empty values either way,
// but matching the Python wire shape exactly keeps cross-language diffs tight.
type ClusterStats struct {
	Provider              string `json:"provider"`
	K8sVersion            string `json:"k8s_version,omitempty"`
	ClusterName           string `json:"cluster_name"`
	ProviderAccountNumber string `json:"provider_account_number"`
	ProviderRegion        string `json:"provider_region"`
	ProviderZone          string `json:"provider_zone"`
	ProviderProjectID     string `json:"provider_project_id"`
	ProviderResourceGroup string `json:"provider_resource_group"`
	ProviderClusterName   string `json:"provider_cluster_name"`
	ProviderClusterIssuer string `json:"provider_cluster_issuer"`
}

// Datasources is the snapshot the caller assembles before each tick. Fields
// map 1:1 to the PrometheusHealthStatus inputs + the trace-helper env
// vars so probe() can mirror the legacy logic without reaching into env
// or running its own queries.
type Datasources struct {
	// URLs the agent has discovered (env or autodiscovery).
	PrometheusURL string
	// PrometheusBackend: see ActivityStats.PrometheusBackend.
	PrometheusBackend string
	AlertManagerURL   string
	LokiURL           string // (informational; logs provider URL is LogsProviderURL below)

	// Logs provider — caller picks based on env (ELASTICSEARCH_ENABLED →
	// SIGNOZ_ENABLED → loki) and probes health.
	LogsProvider       string // "ES" | "signoz" | "loki" | ""
	LogsProviderURL    string
	LogsProviderStatus bool
	// LogsProviderError is the health-probe failure reason for the logs
	// provider, set by the caller when LogsProviderStatus is false (e.g.
	// "HTTP 401: token is expired"). Empty when healthy or unconfigured.
	LogsProviderError string
	LogProviderConfig map[string]any

	// PrometheusConnected is the caller-computed connectivity result: an
	// authenticated `vector(1)` query via the prometheus client (which carries
	// PROMETHEUS_HEADERS). Computed by the caller — like NodeAgentCount — so it
	// reflects "can we actually query metrics?" rather than "does GET /-/healthy
	// return 2xx?". Query-only backends (Chronosphere, Thanos Query, Grafana
	// Mimir, Amazon Managed Prometheus) don't serve the Prometheus /-/healthy
	// admin endpoint and require auth, so the old unauthenticated /-/healthy
	// probe reported them Disconnected even when queries worked.
	PrometheusConnected bool
	// PrometheusConnectedError is the failure reason set by the caller when
	// PrometheusConnected is false (query error / non-success status). Empty
	// when connected or unconfigured. Surfaced next to "Disconnected" in the UI.
	PrometheusConnectedError string

	// Prometheus retention from `flags.retentionTime` (utils.get_prometheus_flags).
	PrometheusRetentionTime    string
	PrometheusAdditionalLabels map[string]string

	// Trace inputs — exactly the ones the get_trace_* helpers consult.
	TraceTable                string // TRACE_TABLE
	JaegerEnabled             bool   // JAEGER_ENABLED
	JaegerQueryURL            string // JAEGER_QUERY_URL
	ChronosphereTracesEnabled bool   // CHRONOSPHERE_TRACES_ENABLED
	ChronosphereTracesURL     string // CHRONOSPHERE_TRACES_URL
	ChronosphereURL           string // CHRONOSPHERE_URL (query endpoint; reported as the traces URL when no explicit traces URL)
	// ClickHouseStatus is the `clickhouse_status` flag — used only as the
	// fallback for tracesEnabled when no other provider matches.
	ClickHouseStatus bool
	// ClickHouseURL is CLICKHOUSE_HOST verbatim (bare host, no scheme/port) —
	// same value the legacy checker put on `clickhouse_url`. Reported as
	// tracesUrl for the otel_clickhouse provider; the backend substring-matches
	// it to pick the trace table (`otel.traces` for Last9, else `otel_traces`).
	ClickHouseURL string
	// ClickHouseError is why the probe failed, already stripped of credentials
	// by the caller. Empty when ClickHouse is healthy or was never probed
	// (unconfigured / disabled). Surfaced as tracesConnectionError.
	ClickHouseError string
	// ClickHouse logs table check, computed by the caller (this package stays
	// free of a ClickHouse dependency). TablePresent is the clickhouseLogsConnection
	// flag, TableError its reason (credentials already stripped), Table the
	// `database.table` that was checked.
	ClickHouseLogsTablePresent bool
	ClickHouseLogsTableError   string
	ClickHouseLogsTable        string
	// ClickHouseLogsCollected is the chart's logs-collection switch, reported as
	// clickhouseLogsCollected.
	ClickHouseLogsCollected bool
	// HasMaterializedColumns reports whether otel_traces carries the
	// agent-added materialized columns (workload_name, trace_source, …).
	// Reported to the backend as traceProviderConfig.hasMaterializedColumn,
	// which selects between reading those columns directly and recomputing
	// them from SpanAttributes/ResourceAttributes on every query.
	//
	// Computed by the caller via clickhouse.EnsureMaterializedColumns, which
	// also creates the columns when they are missing. False whenever the
	// schema could not be confirmed — the recompute shape is the safe default.
	HasMaterializedColumns bool

	// Node-agent: count of `up{job=~"...nudgebee(-.*)?-node-agent"}` from
	// Prometheus, computed by the caller.
	NodeAgentCount int

	// Auto-scaler info from KarpenterDiscovery / AutoScalerDiscovery /
	// AutoScalerForGKEDiscovery.
	AutoScalerEnabled   bool
	AutoScalerType      string
	AutoScalerVersion   string
	AutoScalerNamespace string

	// Grafana connection — probed by the caller out-of-band.
	GrafanaEnabled bool

	// AgentURL is published to the UI as the cluster's "agent" address so
	// pop-out actions know where to call. Defaults to AGENT_HTTP_URL env.
	AgentURL string

	// Alert-rule write capabilities; see ActivityStats.
	AlertRuleLocatorWrites     bool
	PrometheusRuleClusterWrite bool

	// Request signing; see ActivityStats.
	RelaySignatureVerification   bool
	WriteActionsRequireSignature bool

	// Identities; see ActivityStats.
	IdentityMode     string
	IdentityProblems map[string]string
	ScopedIdentities []string
}

// Service is the periodic poster.
type Service struct {
	Endpoint     string // e.g. https://collector.dev.nudgebee.pollux.in
	AuthSecret   string
	AccountID    string
	ClusterName  string
	AgentVersion string
	Namespace    string
	Period       time.Duration
	HTTP         *http.Client
	Logger       *slog.Logger

	// Mutable input the agent updates as it learns about its environment.
	Datasources func() Datasources
	// LightActions is the same set the dispatcher uses for light-action auth;
	// the UI shows it as the agent's action surface.
	LightActions func() []string

	// Provider is the cluster-provider snapshot, computed once at agent
	// startup (DetectProvider) and passed in by main.go. Stable for the
	// process lifetime; we don't re-detect per tick. Zero-value is fine —
	// empty fields get skipped by the backend's UPSERT.
	Provider ProviderInfo

	// K8sVersion is the kubernetes server version (`v1.33.10-gke.1234`
	// etc.) fetched once at startup via Discovery().ServerVersion(). The
	// backend stores it on `agent.k8s_version`; the UI's Agent Health
	// card renders it as "K8s(Provider/Version)". Empty string is
	// tolerated (UI shows `GKE /`).
	K8sVersion string
}

// Run blocks until ctx is done. Posts immediately on start so the UI flips
// Connected within one tick of agent boot, then every Period after.
func (s *Service) Run(ctx context.Context) error {
	if s.Endpoint == "" {
		s.Logger.Info("telemetry disabled — backend endpoint empty")
		<-ctx.Done()
		return nil
	}
	if s.HTTP == nil {
		s.HTTP = &http.Client{Timeout: 30 * time.Second}
	}
	if s.Period <= 0 {
		s.Period = 60 * time.Second
	}
	t := time.NewTimer(0)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			if err := s.postOnce(ctx); err != nil {
				s.Logger.Warn("telemetry post failed", "err", err)
			}
			t.Reset(s.Period)
		}
	}
}

func (s *Service) postOnce(ctx context.Context) error {
	if s.HTTP == nil {
		// Defensive — Run() also initializes this, but tests call postOnce
		// directly, and either path produces the same client.
		s.HTTP = &http.Client{Timeout: 30 * time.Second}
	}
	start := time.Now()
	ds := Datasources{}
	if s.Datasources != nil {
		ds = s.Datasources()
	}
	stats := s.probe(ctx, ds)
	stats.HealthCheckDuration = time.Since(start).Seconds()
	stats.InstallationNamespace = s.Namespace
	stats.AgentWSEnabled = true
	stats.Errors = []string{} // explicit empty slice — Pydantic deserializer rejects null

	light := []string{}
	if s.LightActions != nil {
		light = s.LightActions()
	}
	body := ClusterStatus{
		ClusterID:    s.ClusterName,
		Version:      s.AgentVersion,
		LightActions: light,
		Stats: ClusterStats{
			Provider:              s.Provider.Provider,
			K8sVersion:            s.K8sVersion,
			ClusterName:           s.ClusterName,
			ProviderAccountNumber: s.Provider.AccountNumber,
			ProviderRegion:        s.Provider.Region,
			ProviderZone:          s.Provider.Zone,
			ProviderProjectID:     s.Provider.ProjectID,
			ProviderResourceGroup: s.Provider.ResourceGroup,
			ProviderClusterName:   s.Provider.ClusterName,
			ProviderClusterIssuer: s.Provider.TokenIssuer,
		},
		ActivityStat: stats,
		Playbooks:    []any{},
	}
	buf, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.Endpoint+"/v1/k8s/telemetry", bytes.NewReader(buf))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if s.AuthSecret != "" {
		// Bare base64, no "Basic " prefix — same auth shape the collector
		// expects on /v1/k8s/discovery.
		req.Header.Set("Authorization", base64.StdEncoding.EncodeToString([]byte(s.AuthSecret)))
	}
	if s.AccountID != "" {
		req.Header.Set("X-NB-Account-Id", s.AccountID)
	}
	if s.ClusterName != "" {
		req.Header.Set("X-NB-Cluster", s.ClusterName)
	}
	resp, err := s.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(respBody))
	}
	s.Logger.Debug("telemetry posted",
		"prom", stats.PrometheusConnection,
		"logs", stats.LogsConnection,
		"alertmanager", stats.AlertManagerConnection,
		"node_agent", stats.NodeAgentCount,
		"trace_provider", stats.TraceProvider,
	)
	return nil
}

// probe assembles ActivityStats from Datasources by HTTP-probing the simple
// healthy endpoints and applying the get_trace_* helpers verbatim.
//
// Probes implemented in-package:
//
//	AlertManager /-/healthy  (silence_utils.get_alertmanager_silences_connection)
//
// Inputs the caller pre-computes (see Datasources):
//
//	PrometheusConnected   — authenticated `vector(1)` query via prometheus client
//	NodeAgentCount        — Prometheus query, mirrors lines 246-264
//	LogsProviderStatus    — loki/es/signoz health, mirrors lines 204-242
//	GrafanaEnabled        — grafana_client.health(), mirrors lines 284-293
//	ClickHouseStatus      — db.health(), mirrors lines 297-305
//	AutoScaler*           — Karpenter/CA/GKE detection, mirrors lines 309-350
func (s *Service) probe(ctx context.Context, ds Datasources) ActivityStats {
	out := ActivityStats{
		PrometheusURL:              ds.PrometheusURL,
		PrometheusBackend:          ds.PrometheusBackend,
		PrometheusRetentionTime:    ds.PrometheusRetentionTime,
		PrometheusAdditionalLabels: ds.PrometheusAdditionalLabels,
		AlertManagerURL:            ds.AlertManagerURL,
		LogProviderURL:             ds.LogsProviderURL,
		LogProviderConfig:          ds.LogProviderConfig,
		LogsConnectionProvider:     ds.LogsProvider,
		LogsConnection:             ds.LogsProviderStatus,
		LogsConnectionError:        ds.LogsProviderError,
		NodeAgentCount:             ds.NodeAgentCount,
		NodeAgentConnection:        ds.NodeAgentCount > 0, // line 254: count > 0
		GrafanaEnabled:             ds.GrafanaEnabled,
		AutoScalerEnabled:          ds.AutoScalerEnabled,
		AutoScalerType:             ds.AutoScalerType,
		AutoScalerVersion:          ds.AutoScalerVersion,
		AutoScalerNamespace:        ds.AutoScalerNamespace,
		AgentURL:                   ds.AgentURL,
		AlertRuleLocatorWrites:     ds.AlertRuleLocatorWrites,
		PrometheusRuleClusterWrite: ds.PrometheusRuleClusterWrite,

		RelaySignatureVerification:   ds.RelaySignatureVerification,
		WriteActionsRequireSignature: ds.WriteActionsRequireSignature,

		IdentityMode:     ds.IdentityMode,
		IdentityProblems: nonNilProblems(ds.IdentityProblems),
		ScopedIdentities: nonNilNames(ds.ScopedIdentities),
	}

	// Prometheus: connectivity is computed by the caller via an authenticated
	// query (see Datasources.PrometheusConnected) so query-only backends that
	// don't serve /-/healthy (Chronosphere/Thanos/Mimir/AMP) report correctly.
	out.PrometheusConnection = ds.PrometheusConnected
	out.PrometheusConnectionError = ds.PrometheusConnectedError
	// AlertManager: HTTP /-/healthy — the endpoint kube-prometheus-stack ships,
	// no auth needed for in-cluster AlertManager.
	if ds.AlertManagerURL != "" {
		out.AlertManagerConnection, out.AlertManagerConnectionError = httpHealth(ctx, s.HTTP, ds.AlertManagerURL+"/-/healthy")
	}

	// Trace status / provider / URL — verbatim port of the backend.
	out.TracesEnabled = traceStatus(ds)
	out.TraceProvider = traceProvider(ds)
	out.TracesURL = traceURL(ds)
	// The reason slot only makes sense while traces are down, and ClickHouse is
	// the only trace backend the agent actually probes — the others (bigquery,
	// chronosphere, jaeger) are env-configured and force TracesEnabled true
	// without a health check, so they never have a failure to report.
	if !out.TracesEnabled {
		out.TracesConnectionError = ds.ClickHouseError
	}
	// traceProviderConfig: the otel_traces materialized-column flag, which
	// picks which of two SQL shapes the backend uses for every trace query.
	// The caller probes the real schema (clickhouse.EnsureMaterializedColumns)
	// and passes the answer in — this package stays free of a ClickHouse
	// dependency, same as NodeAgentCount and the logs-provider status.
	//
	// This was hardcoded false for the whole of the Go rewrite, on the
	// assumption the backend recomputed it. The backend reads the field back
	// verbatim, so installs that did have the columns were told they didn't
	// and were forced onto the recompute-from-attributes query shape.
	out.TraceProviderConfig = map[string]any{"hasMaterializedColumn": ds.HasMaterializedColumns}

	// ClickHouse logs table: checked by the caller, reported as found.
	out.ClickhouseLogsConnection = ds.ClickHouseLogsTablePresent
	out.ClickhouseLogsConnectionError = ds.ClickHouseLogsTableError
	out.ClickhouseLogsTable = ds.ClickHouseLogsTable
	out.ClickhouseLogsCollected = ds.ClickHouseLogsCollected

	redactReportedURLs(&out, ds)
	return out
}

// redactReportedURLs strips credentials from everything in the report that
// can carry a datasource URL. Operators commonly configure basic auth inline
// (https://user:pass@host); the probes above need it, but activity_stats is
// stored as the agent's connection status and rendered verbatim in the UI, so
// the userinfo must not leave the cluster.
//
// TestRedactReportedURLs_CoversEveryField fails when a URL or error field is
// added to ActivityStats without being listed here.
func redactReportedURLs(out *ActivityStats, ds Datasources) {
	for _, f := range []*string{
		&out.PrometheusURL,
		&out.AlertManagerURL,
		&out.LogProviderURL,
		&out.TracesURL,
		&out.AgentURL,
	} {
		*f = redact.URL(*f)
	}
	for _, f := range []*string{
		&out.PrometheusConnectionError,
		&out.AlertManagerConnectionError,
		&out.LogsConnectionError,
		&out.OpencostConnectionError,
		&out.TracesConnectionError,
		&out.ClickhouseLogsConnectionError,
	} {
		*f = redact.Text(*f)
	}
	// A URL whose credentials the client misread fails with an error that can
	// quote fragments of them outside any URL. Report the cause instead.
	for _, p := range []struct {
		url string
		err *string
	}{
		{ds.PrometheusURL, &out.PrometheusConnectionError},
		{ds.AlertManagerURL, &out.AlertManagerConnectionError},
		{ds.LogsProviderURL, &out.LogsConnectionError},
		{ds.ClickHouseURL, &out.TracesConnectionError},
		{ds.ClickHouseURL, &out.ClickhouseLogsConnectionError},
	} {
		if *p.err != "" && redact.Misparsed(p.url) {
			*p.err = redact.MisparsedMessage
		}
	}
	for i, e := range out.Errors {
		out.Errors[i] = redact.Text(e)
	}
	out.LogProviderConfig = redactConfigURLs(out.LogProviderConfig)
	out.TraceProviderConfig = redactConfigURLs(out.TraceProviderConfig)
}

// redactConfigURLs returns a copy of a provider config map with every string
// value passed through redact.URL — any of them may be an endpoint. It copies
// rather than mutates because the map comes from the caller's Datasources.
func redactConfigURLs(cfg map[string]any) map[string]any {
	if cfg == nil {
		return nil
	}
	out := make(map[string]any, len(cfg))
	for k, v := range cfg {
		if s, ok := v.(string); ok {
			v = redact.URL(s)
		}
		out[k] = v
	}
	return out
}

// traceStatus mirrors get_trace_status.
func traceStatus(ds Datasources) bool {
	if ds.TraceTable != "" {
		return true
	}
	if isChronosphereEnabled(ds) {
		return true
	}
	if isJaegerEnabled(ds) {
		return true
	}
	return ds.ClickHouseStatus
}

// traceProvider mirrors get_trace_provider. Note
// the default is "otel_clickhouse" even when ClickHouse isn't healthy — UI
// uses (provider, status) to decide what to render.
func traceProvider(ds Datasources) string {
	if ds.TraceTable != "" {
		return "bigquery"
	}
	if isChronosphereEnabled(ds) {
		return "chronosphere"
	}
	if isJaegerEnabled(ds) {
		return "jaeger"
	}
	return "otel_clickhouse"
}

// traceURL mirrors get_trace_url. The legacy's first argument
// `url_from_prometheus` is what it passes as `clickhouse_url` (CLICKHOUSE_HOST)
// — reported here via isClickHouseEnabled, but checked last rather than first:
// the legacy order returns the ClickHouse host even when TRACE_TABLE makes the
// provider `bigquery`, and the backend then quotes that host as a BigQuery
// table. Checking it last keeps the URL consistent with the reported provider.
func traceURL(ds Datasources) string {
	if ds.TraceTable != "" {
		return ds.TraceTable
	}
	if isJaegerEnabled(ds) {
		return ds.JaegerQueryURL
	}
	// For Chronosphere, report a real endpoint so the UI shows the trace
	// backend instead of a "localhost" placeholder: explicit traces URL first,
	// then the query endpoint (CHRONOSPHERE_URL).
	if isChronosphereEnabled(ds) {
		if ds.ChronosphereTracesURL != "" {
			return ds.ChronosphereTracesURL
		}
		return ds.ChronosphereURL
	}
	if isClickHouseEnabled(ds) {
		return ds.ClickHouseURL
	}
	return ""
}

// isChronosphereEnabled mirrors _is_chronosphere_enabled.
func isChronosphereEnabled(ds Datasources) bool {
	if !ds.ChronosphereTracesEnabled {
		return false
	}
	if ds.ChronosphereTracesURL != "" {
		return true
	}
	return ds.PrometheusURL != "" && strings.Contains(ds.PrometheusURL, "chronosphere.io")
}

// isJaegerEnabled mirrors _is_jaeger_enabled.
func isJaegerEnabled(ds Datasources) bool {
	return ds.JaegerEnabled && ds.JaegerQueryURL != ""
}

// isClickHouseEnabled is the otel_clickhouse counterpart of isJaegerEnabled:
// a reachable ClickHouse we have an address for. The status flag alone isn't
// enough to report a URL — TRACES_ENABLED=true forces the flag on without
// probing, so it can be true with CLICKHOUSE_HOST unset.
//
// Deliberately not used by traceStatus: gating tracesEnabled on the URL would
// turn traces off for exactly that TRACES_ENABLED=true-without-host config,
// which the agent supports for external ClickHouse it can't probe.
func isClickHouseEnabled(ds Datasources) bool {
	return ds.ClickHouseStatus && ds.ClickHouseURL != ""
}

// httpHealth probes GET <url> with a 5s budget. It returns ok=true iff the
// response is 2xx; on failure it also returns a short one-line reason
// (transport error or "HTTP <status>: <body-snippet>") that the UI surfaces
// next to the "Disconnected" status. reason is empty when ok is true.
func httpHealth(ctx context.Context, c *http.Client, url string) (ok bool, reason string) {
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, url, nil)
	if err != nil {
		return false, err.Error()
	}
	resp, err := c.Do(req)
	if err != nil {
		return false, err.Error()
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		// Drain the body so the transport can reuse the keep-alive connection;
		// this probe runs every telemetry cycle against every datasource.
		_, _ = io.Copy(io.Discard, resp.Body)
		return true, ""
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return false, healthErr(resp.StatusCode, body)
}

// healthErr formats a non-2xx probe response into a compact single-line reason
// suitable for the health UI: whitespace collapsed and truncated so a verbose
// JSON error body doesn't blow up the payload.
func healthErr(status int, body []byte) string {
	msg := strings.Join(strings.Fields(string(body)), " ")
	if len(msg) > 200 {
		msg = msg[:200] + "…"
	}
	if msg == "" {
		return fmt.Sprintf("HTTP %d", status)
	}
	return fmt.Sprintf("HTTP %d: %s", status, msg)
}

// nonNilProblems sends {} rather than null so the backend's jsonb merge
// clears problems that were reported earlier and are now fixed.
func nonNilProblems(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

func nonNilNames(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
