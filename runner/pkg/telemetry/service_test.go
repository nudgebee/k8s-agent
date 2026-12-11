package telemetry

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nudgebee/nudgebee-agent/pkg/redact"
)

// TestService_PostsActivityStatsWithProbedStatus stands up fake datasources
// and verifies the service POSTs the expected wire shape to /v1/k8s/telemetry —
// keys the collector reads plus the URLs the UI
// shows. Confirms:
//   - AlertManager /-/healthy in-package probe flips its Connection bool
//   - caller-provided PrometheusConnected / LogsProviderStatus / NodeAgentCount round-trip
//   - Authorization header is bare base64 (no "Basic " prefix)
//   - URL set + probe down → Connection=false but URL still emitted
//   - traceProvider mirrors get_trace_provider() default ("otel_clickhouse")
func TestService_PostsActivityStatsWithProbedStatus(t *testing.T) {
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/-/healthy" {
			w.WriteHeader(200)
			return
		}
		w.WriteHeader(404)
	}))
	defer prom.Close()
	// AlertManager URL set but server returns 500 → Connection should be false
	// while AlertmanagerUrl still appears in the payload (so the UI can show
	// "URL configured but unhealthy").
	am := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(500)
	}))
	defer am.Close()

	var got struct {
		body []byte
		auth string
	}
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.body, _ = io.ReadAll(r.Body)
		got.auth = r.Header.Get("Authorization")
		w.WriteHeader(200)
	}))
	defer collector.Close()

	s := &Service{
		Endpoint:     collector.URL,
		AuthSecret:   "tok",
		AccountID:    "a929c7a3",
		ClusterName:  "dev",
		AgentVersion: "v0",
		Period:       time.Minute,
		Logger:       slog.Default(),
		Datasources: func() Datasources {
			return Datasources{
				PrometheusURL:       prom.URL,
				PrometheusConnected: true, // caller-computed (authenticated query)
				AlertManagerURL:     am.URL,
				LogsProvider:        "loki",
				LogsProviderURL:     "http://loki.svc:3100",
				LogsProviderStatus:  true,
				NodeAgentCount:      3,
			}
		},
		LightActions: func() []string { return []string{"prometheus_enricher"} },
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.postOnce(ctx); err != nil {
		t.Fatal(err)
	}

	var posted ClusterStatus
	if err := json.Unmarshal(got.body, &posted); err != nil {
		t.Fatalf("unmarshal: %v\nbody=%s", err, got.body)
	}
	if !posted.ActivityStat.PrometheusConnection {
		t.Error("prometheusConnection should be true")
	}
	if !posted.ActivityStat.LogsConnection {
		t.Error("logsConnection should be true (caller provided LogsProviderStatus=true)")
	}
	if posted.ActivityStat.AlertManagerConnection {
		t.Error("alertManagerConnection should be false (probe 500)")
	}
	if posted.ActivityStat.AlertManagerURL != am.URL {
		t.Errorf("alertmanagerUrl = %q; want %q (URL emitted even when probe fails)", posted.ActivityStat.AlertManagerURL, am.URL)
	}
	if posted.ActivityStat.LogsConnectionProvider != "loki" {
		t.Errorf("logsConnectionProvider = %q; want loki", posted.ActivityStat.LogsConnectionProvider)
	}
	if posted.ActivityStat.NodeAgentCount != 3 || !posted.ActivityStat.NodeAgentConnection {
		t.Errorf("nodeAgent: count=%d connection=%v; want 3, true", posted.ActivityStat.NodeAgentCount, posted.ActivityStat.NodeAgentConnection)
	}
	// Default trace provider when nothing else is configured —
	// falls through to "otel_clickhouse".
	if posted.ActivityStat.TraceProvider != "otel_clickhouse" {
		t.Errorf("traceProvider = %q; want otel_clickhouse", posted.ActivityStat.TraceProvider)
	}
	if !equalStrings(posted.LightActions, []string{"prometheus_enricher"}) {
		t.Errorf("light_actions = %v", posted.LightActions)
	}

	// Auth must be bare base64 (no "Basic " prefix) — collector decodes the
	// whole header verbatim. Same shape as discovery sink.
	if got.auth == "" || strings.HasPrefix(got.auth, "Basic ") {
		t.Errorf("Authorization = %q (expected bare base64)", got.auth)
	}
}

// TestService_PostsClusterStatsProviderFields verifies the six new
// ClusterStats fields populated from Provider end up on the wire under their
// snake_case JSON keys. Dropping omitempty matters here — even empty
// strings must be emitted under the right keys, matching Pydantic v1's
// `Optional[str] = ""` shape.
func TestService_PostsClusterStatsProviderFields(t *testing.T) {
	var captured []byte
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured, _ = io.ReadAll(r.Body)
		w.WriteHeader(200)
	}))
	defer collector.Close()

	s := &Service{
		Endpoint:     collector.URL,
		AuthSecret:   "tok",
		ClusterName:  "prod-cluster",
		AgentVersion: "v0",
		Period:       time.Minute,
		Logger:       slog.Default(),
		Provider: ProviderInfo{
			Provider:      "EKS",
			AccountNumber: "123456789012",
			Region:        "us-east-1",
			Zone:          "us-east-1a",
			TokenIssuer:   "https://oidc.eks.us-east-1.amazonaws.com/id/EXAMPLE",
		},
		Datasources:  func() Datasources { return Datasources{} },
		LightActions: func() []string { return nil },
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.postOnce(ctx); err != nil {
		t.Fatal(err)
	}

	// Typed assertion — round-trip through ClusterStats.
	var posted ClusterStatus
	if err := json.Unmarshal(captured, &posted); err != nil {
		t.Fatalf("unmarshal: %v\nbody=%s", err, captured)
	}
	want := ClusterStats{
		Provider:              "EKS",
		ClusterName:           "prod-cluster",
		ProviderAccountNumber: "123456789012",
		ProviderRegion:        "us-east-1",
		ProviderZone:          "us-east-1a",
		ProviderClusterIssuer: "https://oidc.eks.us-east-1.amazonaws.com/id/EXAMPLE",
		// ProjectID / ResourceGroup intentionally empty — must still serialize.
	}
	if posted.Stats != want {
		t.Errorf("stats = %+v\n  want = %+v", posted.Stats, want)
	}

	// Raw JSON-key assertion — guards against omitempty regressions and against
	// rename of any of the contract field names.
	var raw struct {
		Stats map[string]any `json:"stats"`
	}
	if err := json.Unmarshal(captured, &raw); err != nil {
		t.Fatalf("raw unmarshal: %v", err)
	}
	for _, k := range []string{
		"provider",
		"cluster_name",
		"provider_account_number",
		"provider_region",
		"provider_zone",
		"provider_project_id",
		"provider_resource_group",
		"provider_cluster_name",
		"provider_cluster_issuer",
	} {
		if _, ok := raw.Stats[k]; !ok {
			t.Errorf("stats missing key %q (omitempty regression?). keys present: %v", k, raw.Stats)
		}
	}
}

// TestProbe_TraceProviderSelection covers the get_trace_provider /
// get_trace_status / get_trace_url precedence.
func TestProbe_TraceProviderSelection(t *testing.T) {
	cases := []struct {
		name     string
		ds       Datasources
		provider string
		enabled  bool
		url      string
	}{
		{
			name:     "TRACE_TABLE wins",
			ds:       Datasources{TraceTable: "bq.dataset.traces", JaegerEnabled: true, JaegerQueryURL: "http://jaeger"},
			provider: "bigquery",
			enabled:  true,
			url:      "bq.dataset.traces",
		},
		{
			name:     "chronosphere reports explicit traces URL",
			ds:       Datasources{ChronosphereTracesEnabled: true, ChronosphereTracesURL: "https://traces.example.io"},
			provider: "chronosphere",
			enabled:  true,
			url:      "https://traces.example.io",
		},
		{
			name:     "chronosphere falls back to CHRONOSPHERE_URL for the traces URL",
			ds:       Datasources{ChronosphereTracesEnabled: true, PrometheusURL: "https://abc.chronosphere.io/api/prom", ChronosphereURL: "https://abc.chronosphere.io"},
			provider: "chronosphere",
			enabled:  true,
			url:      "https://abc.chronosphere.io",
		},
		{
			name:     "chronosphere inferred from prometheus URL, no chronosphere URL → empty",
			ds:       Datasources{ChronosphereTracesEnabled: true, PrometheusURL: "https://abc.chronosphere.io/api/prom"},
			provider: "chronosphere",
			enabled:  true,
		},
		{
			name:     "jaeger when enabled+url",
			ds:       Datasources{JaegerEnabled: true, JaegerQueryURL: "http://jaeger.svc:16686"},
			provider: "jaeger",
			enabled:  true,
			url:      "http://jaeger.svc:16686",
		},
		{
			name:     "default otel_clickhouse with clickhouse down",
			ds:       Datasources{ClickHouseStatus: false, ClickHouseURL: "nudgebee-agent-clickhouse"},
			provider: "otel_clickhouse",
			enabled:  false,
		},
		{
			name:     "default otel_clickhouse with clickhouse up",
			ds:       Datasources{ClickHouseStatus: true, ClickHouseURL: "nudgebee-agent-clickhouse"},
			provider: "otel_clickhouse",
			enabled:  true,
			url:      "nudgebee-agent-clickhouse",
		},
		{
			// TRACES_ENABLED=true forces the status flag on without a probe;
			// with no CLICKHOUSE_HOST there's no URL to report, but traces
			// must still read as enabled.
			name:     "clickhouse up without a host reports no URL",
			ds:       Datasources{ClickHouseStatus: true},
			provider: "otel_clickhouse",
			enabled:  true,
		},
		{
			// The backend substring-matches tracesUrl to pick `otel.traces`
			// over `otel_traces`; an empty URL silently gets the wrong table.
			name:     "last9 clickhouse host is reported verbatim",
			ds:       Datasources{ClickHouseStatus: true, ClickHouseURL: "otel.last9.io:443"},
			provider: "otel_clickhouse",
			enabled:  true,
			url:      "otel.last9.io:443",
		},
		{
			// Legacy get_trace_url checked clickhouse_url first and would
			// return the CH host here, which the backend then quotes as a
			// BigQuery table name.
			name:     "TRACE_TABLE wins over a live clickhouse",
			ds:       Datasources{TraceTable: "bq.dataset.traces", ClickHouseStatus: true, ClickHouseURL: "nudgebee-agent-clickhouse"},
			provider: "bigquery",
			enabled:  true,
			url:      "bq.dataset.traces",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := traceProvider(tc.ds); got != tc.provider {
				t.Errorf("traceProvider = %q; want %q", got, tc.provider)
			}
			if got := traceStatus(tc.ds); got != tc.enabled {
				t.Errorf("traceStatus = %v; want %v", got, tc.enabled)
			}
			if got := traceURL(tc.ds); got != tc.url {
				t.Errorf("traceURL = %q; want %q", got, tc.url)
			}
		})
	}
}

// TestProbe_PrometheusConnectionFromCaller verifies PrometheusConnection is
// driven by the caller-computed PrometheusConnected flag, NOT an in-package
// /-/healthy probe. This is what lets query-only backends (Chronosphere/Thanos/
// Mimir/AMP) — which don't serve /-/healthy and require auth — report Connected.
func TestProbe_PrometheusConnectionFromCaller(t *testing.T) {
	// A server that 404s everything, standing in for Chronosphere (no /-/healthy).
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(404)
	}))
	defer backend.Close()
	s := &Service{HTTP: &http.Client{Timeout: time.Second}, Logger: slog.Default()}

	// Connected=true flows through even though /-/healthy would 404.
	if got := s.probe(context.Background(), Datasources{PrometheusURL: backend.URL, PrometheusConnected: true}); !got.PrometheusConnection {
		t.Error("PrometheusConnection should be true when caller reports connected")
	}
	// Connected=false → Disconnected, even with a URL set.
	if got := s.probe(context.Background(), Datasources{PrometheusURL: backend.URL, PrometheusConnected: false}); got.PrometheusConnection {
		t.Error("PrometheusConnection should be false when caller reports not connected")
	}
}

// TestService_RunStopsOnContextCancel covers the lifecycle path — Run()
// posts immediately, then exits cleanly when ctx is canceled.
func TestService_RunStopsOnContextCancel(t *testing.T) {
	var posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		posts.Add(1)
		w.WriteHeader(200)
	}))
	defer srv.Close()

	s := &Service{
		Endpoint:     srv.URL,
		AuthSecret:   "x",
		AgentVersion: "v0",
		Period:       time.Hour, // doesn't fire in test window
		Logger:       slog.Default(),
		Datasources:  func() Datasources { return Datasources{} },
		LightActions: func() []string { return nil },
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := s.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if got := posts.Load(); got < 1 {
		t.Errorf("expected at least 1 post; got %d", got)
	}
}

// TestService_NoEndpointIsNoop covers the disabled path — no env, agent
// keeps running, no panic.
func TestService_NoEndpointIsNoop(t *testing.T) {
	s := &Service{Logger: slog.Default()}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := s.Run(ctx); err != nil {
		t.Errorf("Run with empty endpoint should be noop: %v", err)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// The reason slot is meaningful only while traces are down. Because the
// collector merges activity_stats into connection_status with jsonb `||`, a
// recovered ClickHouse must post an explicit "" — omitting the key would strand
// the stale reason in the DB and the UI would keep rendering it.
func TestProbe_TracesConnectionError(t *testing.T) {
	cases := []struct {
		name string
		ds   Datasources
		want string
	}{
		{
			name: "down clickhouse reports its reason",
			ds:   Datasources{ClickHouseStatus: false, ClickHouseError: "ClickHouse ping failed at ch.svc:8123: connection refused"},
			want: "ClickHouse ping failed at ch.svc:8123: connection refused",
		},
		{
			name: "recovered clickhouse clears the reason",
			ds:   Datasources{ClickHouseStatus: true, ClickHouseURL: "ch.svc", ClickHouseError: ""},
			want: "",
		},
		{
			// A stale error alongside a healthy backend must never render.
			name: "healthy traces suppress a leftover reason",
			ds:   Datasources{ClickHouseStatus: true, ClickHouseURL: "ch.svc", ClickHouseError: "connection refused"},
			want: "",
		},
		{
			// Jaeger forces TracesEnabled true without a probe; a ClickHouse
			// reason is irrelevant and would contradict the reported provider.
			name: "jaeger traces ignore the clickhouse reason",
			ds:   Datasources{JaegerEnabled: true, JaegerQueryURL: "http://jaeger", ClickHouseError: "connection refused"},
			want: "",
		},
	}
	s := &Service{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := s.probe(context.Background(), tc.ds).TracesConnectionError; got != tc.want {
				t.Errorf("TracesConnectionError = %q; want %q", got, tc.want)
			}
		})
	}
}

// hasMaterializedColumn selects which of two SQL shapes the backend uses for
// every trace query, and the backend reads this field back verbatim rather than
// recomputing it. It was hardcoded false for the whole of the Go rewrite, so
// installs that did have the columns were forced onto the recompute shape —
// which on a pre-0.156 table also references a column that isn't there and
// fails outright. Pin that it reflects the caller's probe in both directions.
func TestProbe_HasMaterializedColumnReflectsSchema(t *testing.T) {
	s := &Service{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	for _, want := range []bool{true, false} {
		ds := Datasources{ClickHouseStatus: true, ClickHouseURL: "ch.svc", HasMaterializedColumns: want}
		got := s.probe(context.Background(), ds).TraceProviderConfig["hasMaterializedColumn"]
		if got != want {
			t.Errorf("hasMaterializedColumn = %v; want %v", got, want)
		}
	}
}

// tracesConnectionError must survive JSON marshalling as an explicit "" rather
// than vanishing — see the jsonb-merge note on the field.
func TestActivityStats_TracesConnectionErrorAlwaysEmitted(t *testing.T) {
	buf, err := json.Marshal(ActivityStats{})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(buf), `"tracesConnectionError":""`) {
		t.Errorf("marshalled ActivityStats omits an empty tracesConnectionError, so the\ncollector's jsonb merge would keep a stale reason forever: %s", buf)
	}
}

// A healthy probe must not consume the response body as data — it drains it so
// the transport can reuse the keep-alive connection. httpHealth runs every
// telemetry cycle against every configured datasource, so a probe that stranded
// an undrained body would open a fresh TCP connection each time.
func TestHTTPHealth_HealthyProbeReusesConnection(t *testing.T) {
	var conns int32
	// Unstarted, because ConnState has to be installed before the accept loop
	// is running: NewServer starts serving immediately and the server goroutine
	// reads Config.ConnState, so assigning it afterwards is a data race.
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Larger than the 512-byte snippet limit: an undrained body of this
		// size is what breaks connection reuse.
		_, _ = w.Write([]byte(strings.Repeat("x", 4096)))
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			atomic.AddInt32(&conns, 1)
		}
	}
	srv.Start()
	defer srv.Close()

	c := srv.Client()
	for i := 0; i < 3; i++ {
		if ok, reason := httpHealth(context.Background(), c, srv.URL); !ok || reason != "" {
			t.Fatalf("probe %d: ok=%v reason=%q; want true, empty", i, ok, reason)
		}
	}
	if got := atomic.LoadInt32(&conns); got != 1 {
		t.Errorf("opened %d connections across 3 probes; want 1 (body must be drained on success)", got)
	}
}

// A failing probe must explain itself in one compact line — this is the string
// the UI renders next to the integration's "Disconnected" pill.
func TestHTTPHealth_FailureReportsCompactReason(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		// Multi-line body: the reason must collapse to a single line.
		_, _ = w.Write([]byte("{\n  \"error\": \"Token is expired\"\n}"))
	}))
	defer srv.Close()

	ok, reason := httpHealth(context.Background(), srv.Client(), srv.URL)
	if ok {
		t.Fatal("ok = true; want false for a 401")
	}
	if !strings.Contains(reason, "HTTP 401") || !strings.Contains(reason, "Token is expired") {
		t.Errorf("reason = %q; want it to carry the status and the backend's message", reason)
	}
	if strings.ContainsAny(reason, "\n\r") {
		t.Errorf("reason = %q; want a single line", reason)
	}
}

// A verbose error body must not blow up the telemetry payload.
func TestHealthErr_TruncatesLongBodies(t *testing.T) {
	got := healthErr(500, []byte(strings.Repeat("a", 1000)))
	if len(got) > 240 {
		t.Errorf("reason is %d chars; want it truncated", len(got))
	}
	if !strings.HasPrefix(got, "HTTP 500: ") {
		t.Errorf("reason = %q; want it to lead with the status", got)
	}
	// An empty body still names the status rather than going silent.
	if got := healthErr(503, nil); got != "HTTP 503" {
		t.Errorf("healthErr(503, nil) = %q; want %q", got, "HTTP 503")
	}
}

// api-server reads these flags from connection_status before offering a
// Prometheus rule edit. They are merged with jsonb `||`, so a false must be
// sent explicitly or a stale true would survive an RBAC downgrade.
func TestProbe_AlertRuleWriteCapabilities(t *testing.T) {
	s := &Service{}
	for _, tc := range []struct {
		ds   Datasources
		want string
	}{
		{Datasources{}, `"alertRuleLocatorWrites":false`},
		{Datasources{}, `"prometheusRuleClusterWrite":false`},
		{Datasources{AlertRuleLocatorWrites: true, PrometheusRuleClusterWrite: true}, `"alertRuleLocatorWrites":true`},
		{Datasources{AlertRuleLocatorWrites: true, PrometheusRuleClusterWrite: true}, `"prometheusRuleClusterWrite":true`},
	} {
		body, err := json.Marshal(s.probe(context.Background(), tc.ds))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(body), tc.want) {
			t.Errorf("activity stats %s missing %s", body, tc.want)
		}
	}
}

// The ClickHouse logs fields are reported as the caller found them, beside the
// logs provider rather than in its place: Loki stays the reported provider.
func TestProbe_ClickhouseLogsFieldsFromCaller(t *testing.T) {
	s := &Service{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	ds := Datasources{
		LogsProvider:               "loki",
		LogsProviderStatus:         true,
		ClickHouseLogsTablePresent: false,
		ClickHouseLogsTableError:   "table default.otel_logs is not present",
		ClickHouseLogsTable:        "default.otel_logs",
	}

	got := s.probe(context.Background(), ds)

	if got.LogsConnectionProvider != "loki" || !got.LogsConnection {
		t.Errorf("logs provider = %q/%v; want loki/true untouched", got.LogsConnectionProvider, got.LogsConnection)
	}
	if got.ClickhouseLogsConnection || got.ClickhouseLogsConnectionError != ds.ClickHouseLogsTableError || got.ClickhouseLogsTable != "default.otel_logs" {
		t.Errorf("clickhouse logs = %v/%q/%q; want false/%q/default.otel_logs",
			got.ClickhouseLogsConnection, got.ClickhouseLogsConnectionError, got.ClickhouseLogsTable, ds.ClickHouseLogsTableError)
	}
	if got.ClickhouseLogsCollected {
		t.Error("clickhouseLogsCollected = true; the switch is off")
	}
	ds.ClickHouseLogsCollected = true
	if got = s.probe(context.Background(), ds); !got.ClickhouseLogsCollected {
		t.Error("clickhouseLogsCollected = false; the switch is on")
	}
}

// All ClickHouse logs keys must be in every post, false and "" included: the
// collector merges the payload into what it stored before, so a missing key
// would leave a stale "true" or reason behind.
func TestActivityStats_ClickhouseLogsFieldsAlwaysEmitted(t *testing.T) {
	buf, err := json.Marshal(ActivityStats{})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, key := range []string{`"clickhouseLogsConnection":false`, `"clickhouseLogsConnectionError":""`, `"clickhouseLogsTable":""`, `"clickhouseLogsCollected":false`} {
		if !strings.Contains(string(buf), key) {
			t.Errorf("marshalled ActivityStats lacks %s: %s", key, buf)
		}
	}
}

// The agent no longer probes OpenCost, but a probe must still report it as off
// explicitly: the collector merges the payload into what an older agent stored,
// so a missing key would keep opencostConnection true and the server would never
// take over cost for that cluster.
func TestProbe_OpencostReportedOff(t *testing.T) {
	s := &Service{HTTP: &http.Client{Timeout: time.Second}}
	buf, err := json.Marshal(s.probe(context.Background(), Datasources{}))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, key := range []string{`"opencostConnection":false`, `"opencostConnectionError":""`} {
		if !strings.Contains(string(buf), key) {
			t.Errorf("probe output lacks %s: %s", key, buf)
		}
	}
	if strings.Contains(string(buf), "opencostUrl") {
		t.Errorf("probe output still reports an OpenCost URL: %s", buf)
	}
}

// TestRedactReportedURLs_CoversEveryField is the guard for redactReportedURLs'
// explicit field lists: it fills every URL-, error- or config-shaped field of
// ActivityStats with a credential-bearing URL, so a field added later without
// being redacted fails here instead of shipping credentials to the UI.
func TestRedactReportedURLs_CoversEveryField(t *testing.T) {
	const leaky = "https://user:pw@host.example.com/x"
	var stats ActivityStats
	v := reflect.ValueOf(&stats).Elem()
	var filled []string
	for i := 0; i < v.NumField(); i++ {
		name := strings.ToLower(strings.Split(v.Type().Field(i).Tag.Get("json"), ",")[0])
		f := v.Field(i)
		switch {
		case f.Kind() == reflect.String && (strings.Contains(name, "url") || strings.Contains(name, "error")):
			f.SetString(leaky)
		case f.Type() == reflect.TypeOf([]string{}) && strings.Contains(name, "error"):
			f.Set(reflect.ValueOf([]string{leaky}))
		case f.Type() == reflect.TypeOf(map[string]any{}):
			f.Set(reflect.ValueOf(map[string]any{"endpoint": leaky}))
		default:
			continue
		}
		filled = append(filled, name)
	}
	if len(filled) < 10 {
		t.Fatalf("filled only %v; the field filter no longer matches ActivityStats", filled)
	}

	redactReportedURLs(&stats, Datasources{})

	v = reflect.ValueOf(stats)
	for i := 0; i < v.NumField(); i++ {
		if b, _ := json.Marshal(v.Field(i).Interface()); strings.Contains(string(b), "pw") {
			t.Errorf("%s still carries credentials after redaction: %s — add it to redactReportedURLs",
				v.Type().Field(i).Name, b)
		}
	}
}

// A misread URL's error can name the username as a host ("lookup user: no
// such host") or quote a password fragment as a port — neither inside a URL.
func TestProbe_MisparsedURLErrorReplaced(t *testing.T) {
	s := &Service{HTTP: &http.Client{Timeout: time.Second}}
	got := s.probe(context.Background(), Datasources{
		PrometheusURL:            "https://admin:12?secret@prom.example.com",
		PrometheusConnectedError: `Get "https://prom.example.com/api/v1/query": dial tcp: lookup admin: no such host`,
		ClickHouseStatus:         false,
		ClickHouseURL:            "admin:se/cret@clickhouse.example.com",
		ClickHouseError:          `ClickHouse ping failed: invalid port ":se" after host`,
	})
	for name, e := range map[string]string{
		"prometheus": got.PrometheusConnectionError,
		"traces":     got.TracesConnectionError,
	} {
		if e != redact.MisparsedMessage {
			t.Errorf("%s error = %q, want the misparsed-credentials message", name, e)
		}
	}
}

func TestProbe_RedactsURLCredentials(t *testing.T) {
	s := &Service{HTTP: &http.Client{Timeout: time.Second}}
	logCfg := map[string]any{"url": "https://user:secret@loki.example.com"}
	ds := Datasources{
		PrometheusURL:     "https://user:secret@prom.example.com",
		LogsProvider:      "loki",
		LogsProviderURL:   "https://user:secret@loki.example.com",
		LogProviderConfig: logCfg,
		ClickHouseStatus:  true,
		ClickHouseURL:     "default:secret@clickhouse.example.com",
		// net/http masks only the password; the username must go too.
		PrometheusConnectedError: `Get "https://user:***@prom.example.com/api/v1/query": EOF`,
		LogsProviderError:        `Get "https://secret@loki.example.com/ready": EOF`,
	}
	body, err := json.Marshal(s.probe(context.Background(), ds))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "secret") || strings.Contains(string(body), "user") {
		t.Fatalf("credentials leaked into the report: %s", body)
	}
	for _, want := range []string{"https://prom.example.com", "https://loki.example.com", "clickhouse.example.com"} {
		if !strings.Contains(string(body), want) {
			t.Errorf("report missing %q: %s", want, body)
		}
	}
	for _, want := range []string{`Get \"https://prom.example.com/api/v1/query\": EOF`, `Get \"https://loki.example.com/ready\": EOF`} {
		if !strings.Contains(string(body), want) {
			t.Errorf("report missing redacted error %q: %s", want, body)
		}
	}
	if logCfg["url"] != "https://user:secret@loki.example.com" {
		t.Errorf("caller's LogProviderConfig was mutated: %v", logCfg["url"])
	}
}
