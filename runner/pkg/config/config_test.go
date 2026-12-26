package config

import (
	"net/http"
	"reflect"
	"testing"
	"time"
)

func TestFromEnv_RequiredFieldsErrorOnMissing(t *testing.T) {
	t.Setenv("WEBSOCKET_RELAY_ADDRESS", "")
	t.Setenv("NUDGEBEE_AUTH_SECRET_KEY", "x")
	if _, err := FromEnv(); err == nil {
		t.Error("expected error for missing WEBSOCKET_RELAY_ADDRESS")
	}

	t.Setenv("WEBSOCKET_RELAY_ADDRESS", "ws://relay")
	t.Setenv("NUDGEBEE_AUTH_SECRET_KEY", "")
	if _, err := FromEnv(); err == nil {
		t.Error("expected error for missing NUDGEBEE_AUTH_SECRET_KEY")
	}
}

func TestFromEnv_ReadsAllFields(t *testing.T) {
	t.Setenv("WEBSOCKET_RELAY_ADDRESS", "ws://relay")
	t.Setenv("NUDGEBEE_AUTH_SECRET_KEY", "secret")
	t.Setenv("NUDGEBEE_ENDPOINT", "https://api.example.com")
	t.Setenv("ACCOUNT_ID", "acc-1")
	t.Setenv("CLUSTER_NAME", "prod-cluster")
	t.Setenv("PROMETHEUS_URL", "http://prom:9090")
	t.Setenv("PROMETHEUS_HEADERS", "X-Scope-OrgID: t1")
	t.Setenv("LOKI_URL", "http://loki:3100")
	t.Setenv("LOKI_EXTRA_HEADER", "X-Scope-OrgID: t1")
	t.Setenv("HTTP_LISTEN_ADDR", ":7000")
	t.Setenv("DISCOVERY_ENABLED", "true")
	t.Setenv("DISCOVERY_RESYNC", "10m")

	c, err := FromEnv()
	if err != nil {
		t.Fatalf("FromEnv: %v", err)
	}
	want := &Config{
		AuthSecretKey:     "secret",
		RelayURL:          "ws://relay",
		BackendEndpoint:   "https://api.example.com",
		AccountID:         "acc-1",
		ClusterName:       "prod-cluster",
		PrometheusURL:     "http://prom:9090",
		PrometheusHeaders: "X-Scope-OrgID: t1",
		LokiURL:           "http://loki:3100",
		LokiHeaders:       "X-Scope-OrgID: t1",
		HTTPListenAddr:    ":7000",
		// Managed-provider auth defaults, applied even when the env vars are
		// unset (mirrors the legacy prometrix defaults).
		AWSServiceName:        "aps",
		AzureResource:         "https://prometheus.monitor.azure.com",
		AzureMetadataEndpoint: "http://169.254.169.254/metadata/identity/oauth2/token",
		AzureTokenEndpoint:    "https://login.microsoftonline.com//oauth2/token",
		// ES is opt-in: defaults off when ELASTICSEARCH_ENABLED is unset, so a
		// bare ELASTICSEARCH_URL doesn't auto-select ES (matches prod/legacy).
		ElasticsearchEnabled: false,
		// K8s subsystems default-on (drop-in compatible with the legacy runner);
		// operators opt out per-subsystem via DISCOVERY_ENABLED=false etc.
		DiscoveryEnabled:   true,
		DiscoveryResync:    10 * time.Minute,
		AlertRulesInterval: 30 * time.Minute, // default when ALERT_RULES_INTERVAL unset
		// Scalability knobs — defaults applied when their env vars are unset.
		DiscoveryBatchSize:             1000,
		IncrementalBatchSize:           1,
		ForwardPoolSize:                64,
		KubewatchWorkers:               8,
		KubewatchQueueSize:             2048,
		KubewatchQueueMaxBytes:         64 << 20,
		TriggerEventsCache:             true,
		K8sWatchWorkers:                8,
		K8sWatchMaxPending:             10000,
		RelayHandlerPoolSize:           32,
		DiscoveryMaxBodyBytes:          15 << 20,
		TriggerRateLimits:              map[string]time.Duration{},
		KubeEnabled:                    true,
		GetResourceMaxBytes:            64 << 20,
		GetResourceUnscopedConcurrency: 2,
		PodExecEnabled:                 true,
		WriteActionsRequireSignature:   true,
		ScannerNamespace:               "nudgebee-agent", // applied as default even when SCANNER_NAMESPACE unset
		// Pull-secret copy is on unless SCANNER_AUTO_COPY_PULL_SECRETS says
		// otherwise: without it, a private image whose node-local copy is gone
		// can never be scanned.
		ScannerAutoCopyPullSecrets: true,
		// ClickHouse defaults: enabled, port 8123, db "default" — so the
		// chart's existing CH config (CLICKHOUSE_HOST in runner-secret)
		// just works.
		ClickHouseEnabled:   true,
		ClickHousePort:      8123,
		ClickHouseDB:        "default",
		ServiceMapSource:    "prometheus",
		ServiceMapInventory: "prometheus",

		PrometheusDiscoveryEnabled: true,
		LokiDiscoveryEnabled:       true,

		// The logs check falls back to otel_logs in that database.
		ClickHouseLogsDatabase: "default",
		ClickHouseLogsTable:    "otel_logs",

		ClickHousePromQLMaxMemory: DefaultClickHousePromQLMaxMemory,
		ClickHousePromQLTimeout:   DefaultClickHousePromQLTimeout,
	}
	if !reflect.DeepEqual(c, want) {
		t.Errorf("Config\n got:  %+v\n want: %+v", c, want)
	}
}

func TestFromEnv_DefaultsWhenOptionalMissing(t *testing.T) {
	t.Setenv("WEBSOCKET_RELAY_ADDRESS", "ws://relay")
	t.Setenv("NUDGEBEE_AUTH_SECRET_KEY", "secret")
	t.Setenv("HTTP_LISTEN_ADDR", "")
	t.Setenv("DISCOVERY_RESYNC", "")
	t.Setenv("DISCOVERY_ENABLED", "")
	t.Setenv("KUBE_ENABLED", "")
	t.Setenv("PODEXEC_ENABLED", "")
	t.Setenv("SCANNERS_ENABLED", "")
	t.Setenv("MUTATE_ENABLED", "")
	t.Setenv("GCP_ENABLED", "")
	c, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if c.HTTPListenAddr != ":5000" {
		t.Errorf("HTTPListenAddr default = %q; want :5000", c.HTTPListenAddr)
	}
	if c.DiscoveryResync != 30*time.Minute {
		t.Errorf("DiscoveryResync default = %v; want 30m", c.DiscoveryResync)
	}
	// K8s subsystems default ON for drop-in compatibility with the legacy runner.
	if !c.DiscoveryEnabled {
		t.Error("DiscoveryEnabled default should be true (drop-in compat)")
	}
	if !c.KubeEnabled {
		t.Error("KubeEnabled default should be true (drop-in compat)")
	}
	if c.GetResourceMaxBytes != 64<<20 || c.GetResourceUnscopedConcurrency != 2 {
		t.Errorf("get_resource limits = %d bytes / %d concurrent; want 64 MiB / 2",
			c.GetResourceMaxBytes, c.GetResourceUnscopedConcurrency)
	}
	if !c.PodExecEnabled {
		t.Error("PodExecEnabled default should be true (drop-in compat)")
	}
	// These need extra config (RSA key / scanner SA / GCP ADC) so they
	// stay opt-in.
	if c.ScannersEnabled {
		t.Error("ScannersEnabled default should be false (needs SCANNER_SERVICE_ACCOUNT)")
	}
	if c.MutateEnabled {
		t.Error("MutateEnabled default should be false")
	}
	if c.GCPEnabled {
		t.Error("GCPEnabled default should be false (needs GCP_PROJECT_ID + ADC)")
	}
}

func TestEnvBool_FallbackBehavior(t *testing.T) {
	t.Setenv("X_TEST", "")
	if !envBool("X_TEST", true) {
		t.Error("empty value should fall back to true")
	}
	if envBool("X_TEST", false) {
		t.Error("empty value should fall back to false")
	}

	t.Setenv("X_TEST", "true")
	if !envBool("X_TEST", false) {
		t.Error(`"true" should override fallback`)
	}
	t.Setenv("X_TEST", "false")
	if envBool("X_TEST", true) {
		t.Error(`"false" should override fallback`)
	}
	t.Setenv("X_TEST", "1") // unrecognised — fallback applies
	if !envBool("X_TEST", true) {
		t.Error(`unrecognised value should fall back to true`)
	}
	if envBool("X_TEST", false) {
		t.Error(`unrecognised value should fall back to false`)
	}
}

func TestParseDuration_FallbackOnInvalid(t *testing.T) {
	if got := parseDuration("not-a-duration", 7*time.Second); got != 7*time.Second {
		t.Errorf("parseDuration invalid = %v; want fallback", got)
	}
	if got := parseDuration("", 7*time.Second); got != 7*time.Second {
		t.Errorf("parseDuration empty = %v; want fallback", got)
	}
	if got := parseDuration("90s", time.Second); got != 90*time.Second {
		t.Errorf("parseDuration 90s = %v; want 90s", got)
	}
}

func TestParseHeaders(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want http.Header
	}{
		{"empty", "", http.Header{}},
		{"one", "X-Scope-OrgID: tenant-1", http.Header{"X-Scope-Orgid": []string{"tenant-1"}}},
		{
			"multi",
			"X-Scope-OrgID: tenant-1; Authorization: Bearer abc",
			http.Header{
				"X-Scope-Orgid": []string{"tenant-1"},
				"Authorization": []string{"Bearer abc"},
			},
		},
		{"trims_whitespace", "  X-A : v ", http.Header{"X-A": []string{"v"}}},
		{"skips_invalid", "no-colon-here; X-Y: ok", http.Header{"X-Y": []string{"ok"}}},
		{"value_can_contain_colons", "Authorization: Bearer x:y:z",
			http.Header{"Authorization": []string{"Bearer x:y:z"}}},
		// A comma inside a value must survive: the comma-separated pieces do
		// not all look like "Header: value" pairs, so this stays one header.
		{"value_can_contain_comma", "Accept: text/html, application/json",
			http.Header{"Accept": []string{"text/html, application/json"}}},
		// Back-compat: this runner shipped comma-splitting first, so an
		// existing multi-header config written with "," keeps working.
		{
			"legacy_comma_multi_header",
			"X-Scope-OrgID: tenant-1, Authorization: Bearer abc",
			http.Header{
				"X-Scope-Orgid": []string{"tenant-1"},
				"Authorization": []string{"Bearer abc"},
			},
		},
		// ";" wins whenever present, even if a value also contains a comma.
		{
			"semicolon_wins_over_comma",
			"Accept: text/html, application/json; X-A: 1",
			http.Header{
				"Accept": []string{"text/html, application/json"},
				"X-A":    []string{"1"},
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ParseHeaders(c.in)
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("ParseHeaders(%q)\n got:  %v\n want: %v", c.in, got, c.want)
			}
		})
	}
}

func TestParseTriggerRateLimits(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want map[string]time.Duration
	}{
		{"empty", "", map[string]time.Duration{}},
		{"single", "pod_crash_loop=5m", map[string]time.Duration{"pod_crash_loop": 5 * time.Minute}},
		{
			"multiple with spaces",
			" pod_crash_loop = 5m , pod_oom_killed=30m ",
			map[string]time.Duration{"pod_crash_loop": 5 * time.Minute, "pod_oom_killed": 30 * time.Minute},
		},
		{"go duration forms", "a=90s,b=1h30m", map[string]time.Duration{"a": 90 * time.Second, "b": 90 * time.Minute}},
		// Zero would disable suppression, and the watched conditions re-emit on
		// every Kubernetes update — that is a Finding every few seconds, not an
		// operator asking for slightly more alerts. Rejected, not honoured.
		{"zero rejected", "pod_crash_loop=0s", map[string]time.Duration{}},
		{"negative rejected", "pod_crash_loop=-5m", map[string]time.Duration{}},
		{"unparseable duration skipped", "pod_crash_loop=soon", map[string]time.Duration{}},
		{"missing separator skipped", "pod_crash_loop", map[string]time.Duration{}},
		{"empty name skipped", "=5m", map[string]time.Duration{}},
		{"trailing comma tolerated", "pod_crash_loop=5m,", map[string]time.Duration{"pod_crash_loop": 5 * time.Minute}},
		// One bad entry must not discard the good ones: this knob is reached for
		// while something is already wrong.
		{
			"bad entry does not poison the rest",
			"pod_crash_loop=nope,pod_oom_killed=30m",
			map[string]time.Duration{"pod_oom_killed": 30 * time.Minute},
		},
		{"last value wins on repeat", "a=1m,a=2m", map[string]time.Duration{"a": 2 * time.Minute}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ParseTriggerRateLimits(tc.in); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("ParseTriggerRateLimits(%q) = %v; want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestFromEnv_ReadsTriggerRateLimits(t *testing.T) {
	t.Setenv("WEBSOCKET_RELAY_ADDRESS", "ws://relay")
	t.Setenv("NUDGEBEE_AUTH_SECRET_KEY", "x")
	t.Setenv("TRIGGER_RATE_LIMITS", "pod_crash_loop=5m")
	cfg, err := FromEnv()
	if err != nil {
		t.Fatalf("FromEnv: %v", err)
	}
	if got := cfg.TriggerRateLimits["pod_crash_loop"]; got != 5*time.Minute {
		t.Errorf("TriggerRateLimits[pod_crash_loop] = %v; want 5m", got)
	}
}

func TestFromEnv_TriggerRateLimitsDefaultsEmpty(t *testing.T) {
	t.Setenv("WEBSOCKET_RELAY_ADDRESS", "ws://relay")
	t.Setenv("NUDGEBEE_AUTH_SECRET_KEY", "x")
	t.Setenv("TRIGGER_RATE_LIMITS", "")
	cfg, err := FromEnv()
	if err != nil {
		t.Fatalf("FromEnv: %v", err)
	}
	if len(cfg.TriggerRateLimits) != 0 {
		t.Errorf("TriggerRateLimits = %v; want empty so matchers keep their compiled windows", cfg.TriggerRateLimits)
	}
}

// With nothing set (bundled collector off, or an external writer), the logs
// check falls back to otel_logs in CLICKHOUSE_DB rather than reporting no table.
func TestFromEnv_ClickHouseLogsTableFallsBack(t *testing.T) {
	t.Setenv("WEBSOCKET_RELAY_ADDRESS", "ws://relay")
	t.Setenv("NUDGEBEE_AUTH_SECRET_KEY", "secret")
	t.Setenv("CLICKHOUSE_DB", "telemetry")
	c, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if c.ClickHouseLogsDatabase != "telemetry" || c.ClickHouseLogsTable != "otel_logs" {
		t.Errorf("logs table = %q.%q; want telemetry.otel_logs", c.ClickHouseLogsDatabase, c.ClickHouseLogsTable)
	}
}

func TestFromEnv_ClickHouseLogsTableFromEnv(t *testing.T) {
	t.Setenv("WEBSOCKET_RELAY_ADDRESS", "ws://relay")
	t.Setenv("NUDGEBEE_AUTH_SECRET_KEY", "secret")
	t.Setenv("CLICKHOUSE_LOGS_DATABASE", "logs_db")
	t.Setenv("CLICKHOUSE_LOGS_TABLE", "app_logs")
	c, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if c.ClickHouseLogsDatabase != "logs_db" || c.ClickHouseLogsTable != "app_logs" {
		t.Errorf("logs table = %q.%q; want logs_db.app_logs", c.ClickHouseLogsDatabase, c.ClickHouseLogsTable)
	}
}

// CLICKHOUSE_PROMQL_MAX_MEMORY sets the cap; unset, 0, negative or not a
// number keeps the default, since ClickHouse takes 0 as no limit.
func TestFromEnv_ClickHousePromQLMaxMemory(t *testing.T) {
	for _, tc := range []struct {
		env  string
		want int64
	}{
		{"", DefaultClickHousePromQLMaxMemory},
		{"3000000000", 3_000_000_000},
		{"0", DefaultClickHousePromQLMaxMemory},
		{"-1", DefaultClickHousePromQLMaxMemory},
		{"2GB", DefaultClickHousePromQLMaxMemory},
	} {
		t.Setenv("WEBSOCKET_RELAY_ADDRESS", "ws://relay")
		t.Setenv("NUDGEBEE_AUTH_SECRET_KEY", "secret")
		t.Setenv("CLICKHOUSE_PROMQL_MAX_MEMORY", tc.env)
		c, err := FromEnv()
		if err != nil {
			t.Fatal(err)
		}
		if c.ClickHousePromQLMaxMemory != tc.want {
			t.Errorf("CLICKHOUSE_PROMQL_MAX_MEMORY=%q: got %d; want %d", tc.env, c.ClickHousePromQLMaxMemory, tc.want)
		}
	}
}

// CLICKHOUSE_PROMQL_TIMEOUT sets the timeout; unset, invalid, zero or
// negative keeps the default.
func TestFromEnv_ClickHousePromQLTimeout(t *testing.T) {
	for _, tc := range []struct {
		env  string
		want time.Duration
	}{
		{"", DefaultClickHousePromQLTimeout},
		{"90s", 90 * time.Second},
		{"3m", 3 * time.Minute},
		{"0s", DefaultClickHousePromQLTimeout},
		{"-5s", DefaultClickHousePromQLTimeout},
		{"150", DefaultClickHousePromQLTimeout},
	} {
		t.Setenv("WEBSOCKET_RELAY_ADDRESS", "ws://relay")
		t.Setenv("NUDGEBEE_AUTH_SECRET_KEY", "secret")
		t.Setenv("CLICKHOUSE_PROMQL_TIMEOUT", tc.env)
		c, err := FromEnv()
		if err != nil {
			t.Fatal(err)
		}
		if c.ClickHousePromQLTimeout != tc.want {
			t.Errorf("CLICKHOUSE_PROMQL_TIMEOUT=%q: got %v; want %v", tc.env, c.ClickHousePromQLTimeout, tc.want)
		}
	}
}

// Without a reader user everything uses CLICKHOUSE_USER, as before.
func TestFromEnv_ClickHouseReaderUser(t *testing.T) {
	t.Setenv("WEBSOCKET_RELAY_ADDRESS", "ws://relay")
	t.Setenv("NUDGEBEE_AUTH_SECRET_KEY", "secret")
	c, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if c.ClickHouseReaderUser != "" {
		t.Errorf("ClickHouseReaderUser = %q with CLICKHOUSE_READER_USER unset", c.ClickHouseReaderUser)
	}
	t.Setenv("CLICKHOUSE_READER_USER", "nudgebee_reader")
	if c, err = FromEnv(); err != nil {
		t.Fatal(err)
	}
	if c.ClickHouseReaderUser != "nudgebee_reader" {
		t.Errorf("ClickHouseReaderUser = %q; want nudgebee_reader", c.ClickHouseReaderUser)
	}
	// Charts from before CLICKHOUSE_READER_PASSWORD give both users one password.
	t.Setenv("CLICKHOUSE_PASSWORD", "admin")
	for env, want := range map[string]string{"": "admin", "own": "own"} {
		t.Setenv("CLICKHOUSE_READER_PASSWORD", env)
		if c, err = FromEnv(); err != nil {
			t.Fatal(err)
		}
		if c.ClickHouseReaderPassword != want || c.ClickHousePassword != "admin" {
			t.Errorf("CLICKHOUSE_READER_PASSWORD=%q: reader password %q, admin password %q; want %q, admin",
				env, c.ClickHouseReaderPassword, c.ClickHousePassword, want)
		}
	}
	if c.ClickHouseReaderMaxConcurrentQueries != 0 {
		t.Errorf("ClickHouseReaderMaxConcurrentQueries = %d with CLICKHOUSE_READER_MAX_CONCURRENT_QUERIES unset", c.ClickHouseReaderMaxConcurrentQueries)
	}
	t.Setenv("CLICKHOUSE_READER_MAX_CONCURRENT_QUERIES", "8")
	if c, err = FromEnv(); err != nil {
		t.Fatal(err)
	}
	if c.ClickHouseReaderMaxConcurrentQueries != 8 {
		t.Errorf("ClickHouseReaderMaxConcurrentQueries = %d; want 8", c.ClickHouseReaderMaxConcurrentQueries)
	}
}

// PromQL runs as CLICKHOUSE_USER, unlimited, unless the chart names a user for
// it. That user has the admin's password when it is given none of its own.
func TestFromEnv_ClickHousePromQLUser(t *testing.T) {
	t.Setenv("WEBSOCKET_RELAY_ADDRESS", "ws://relay")
	t.Setenv("NUDGEBEE_AUTH_SECRET_KEY", "secret")
	t.Setenv("CLICKHOUSE_USER", "default")
	t.Setenv("CLICKHOUSE_PASSWORD", "admin")
	for _, tc := range []struct {
		user, password, slots string
		wantUser, wantPW      string
		wantSlots             int
	}{
		{"", "", "", "default", "admin", 0},
		{"", "own", "", "default", "admin", 0},
		{"nudgebee_promql", "", "", "nudgebee_promql", "admin", 0},
		{"nudgebee_promql", "own", "4", "nudgebee_promql", "own", 4},
	} {
		t.Setenv("CLICKHOUSE_PROMQL_USER", tc.user)
		t.Setenv("CLICKHOUSE_PROMQL_PASSWORD", tc.password)
		t.Setenv("CLICKHOUSE_PROMQL_MAX_CONCURRENT_QUERIES", tc.slots)
		c, err := FromEnv()
		if err != nil {
			t.Fatal(err)
		}
		if c.ClickHousePromQLUser != tc.wantUser || c.ClickHousePromQLPassword != tc.wantPW || c.ClickHousePromQLMaxConcurrentQueries != tc.wantSlots {
			t.Errorf("%+v: got user %q password %q slots %d", tc, c.ClickHousePromQLUser, c.ClickHousePromQLPassword, c.ClickHousePromQLMaxConcurrentQueries)
		}
	}
}

// Off unless the chart's logs.collection switch sets it.
func TestFromEnv_ClickHouseLogsCollected(t *testing.T) {
	t.Setenv("WEBSOCKET_RELAY_ADDRESS", "ws://relay")
	t.Setenv("NUDGEBEE_AUTH_SECRET_KEY", "secret")
	c, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if c.ClickHouseLogsCollected {
		t.Error("ClickHouseLogsCollected = true with CLICKHOUSE_LOGS_COLLECTED unset")
	}
	t.Setenv("CLICKHOUSE_LOGS_COLLECTED", "true")
	if c, err = FromEnv(); err != nil {
		t.Fatal(err)
	}
	if !c.ClickHouseLogsCollected {
		t.Error("ClickHouseLogsCollected = false with CLICKHOUSE_LOGS_COLLECTED=true")
	}
}

// Passed through as set: clickhouse.ParseLogLabelProjection decides what it means.
func TestFromEnv_ClickHouseLogsLabelProjection(t *testing.T) {
	t.Setenv("WEBSOCKET_RELAY_ADDRESS", "ws://relay")
	t.Setenv("NUDGEBEE_AUTH_SECRET_KEY", "secret")
	for _, v := range []string{"", "true", "false", "off"} {
		t.Setenv("CLICKHOUSE_LOGS_LABEL_PROJECTION", v)
		c, err := FromEnv()
		if err != nil {
			t.Fatal(err)
		}
		if c.ClickHouseLogsLabelProjection != v {
			t.Errorf("ClickHouseLogsLabelProjection = %q with CLICKHOUSE_LOGS_LABEL_PROJECTION=%q", c.ClickHouseLogsLabelProjection, v)
		}
	}
}

func TestFromEnv_K8sWatchScope(t *testing.T) {
	t.Setenv("WEBSOCKET_RELAY_ADDRESS", "ws://relay")
	t.Setenv("NUDGEBEE_AUTH_SECRET_KEY", "secret")
	t.Setenv("K8S_WATCH_NAMESPACE", " app ")
	t.Setenv("K8S_WATCH_KINDS", "Pod, node,,configmap")
	c, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if c.K8sWatchNamespace != "app" || !reflect.DeepEqual(c.K8sWatchKinds, []string{"pod", "node", "configmap"}) {
		t.Errorf("namespace %q kinds %v", c.K8sWatchNamespace, c.K8sWatchKinds)
	}
	t.Setenv("K8S_WATCH_KINDS", "")
	if c, _ = FromEnv(); c.K8sWatchKinds == nil || len(c.K8sWatchKinds) != 0 {
		t.Errorf("set but empty = %v; want an empty, non-nil list", c.K8sWatchKinds)
	}
}

func TestFromEnv_PrometheusDiscoveryEnabled(t *testing.T) {
	for _, tc := range []struct {
		name, env string
		want      bool
	}{
		{"unset keeps discovery on", "", true},
		{"false turns it off", "false", false},
		{"true keeps it on", "true", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("WEBSOCKET_RELAY_ADDRESS", "ws://relay")
			t.Setenv("NUDGEBEE_AUTH_SECRET_KEY", "secret")
			t.Setenv("PROMETHEUS_DISCOVERY_ENABLED", tc.env)
			c, err := FromEnv()
			if err != nil {
				t.Fatal(err)
			}
			if c.PrometheusDiscoveryEnabled != tc.want {
				t.Errorf("PrometheusDiscoveryEnabled = %v; want %v", c.PrometheusDiscoveryEnabled, tc.want)
			}
		})
	}
}

func TestFromEnv_LokiDiscoveryEnabled(t *testing.T) {
	for _, tc := range []struct {
		name, env string
		want      bool
	}{
		{"unset keeps discovery on", "", true},
		{"false turns it off", "false", false},
		{"true keeps it on", "true", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("WEBSOCKET_RELAY_ADDRESS", "ws://relay")
			t.Setenv("NUDGEBEE_AUTH_SECRET_KEY", "secret")
			t.Setenv("LOKI_DISCOVERY_ENABLED", tc.env)
			c, err := FromEnv()
			if err != nil {
				t.Fatal(err)
			}
			if c.LokiDiscoveryEnabled != tc.want {
				t.Errorf("LokiDiscoveryEnabled = %v; want %v", c.LokiDiscoveryEnabled, tc.want)
			}
		})
	}
}

func TestParseK8sWatchCustomResources(t *testing.T) {
	got, err := ParseK8sWatchCustomResources(`[{"group":"cert-manager.io","resource":"certificates"},{"group":"a.io","resource":"things","version":"v2","diffPaths":["spec","config"]}]`)
	if err != nil || len(got) != 2 || got[1].Version != "v2" || len(got[1].DiffPaths) != 2 {
		t.Fatalf("got %+v, %v", got, err)
	}
	if got, err := ParseK8sWatchCustomResources("  "); got != nil || err != nil {
		t.Errorf("empty = no entries, got %+v, %v", got, err)
	}
	for _, bad := range []string{
		`{"group":"a.io"}`,                 // not a list
		`[{"group":"","resource":"x"}]`,    // no group
		`[{"group":"a.io","resource":""}]`, // no resource
		`[{"group":"a.io","resource":"x","diffPaths":["metadata"]}]`,
		`[{"group":"a.io","resource":"x","diffPaths":["spec.foo"]}]`,
		`[{"group":"a.io","resource":"x","diffPaths":[""]}]`,
	} {
		if got, err := ParseK8sWatchCustomResources(bad); err == nil || got != nil {
			t.Errorf("%s: want an error and no entries, got %+v, %v", bad, got, err)
		}
	}
}

func TestParseScopedIdentities(t *testing.T) {
	got := ParseScopedIdentities(" ns-a=rel-scoped-ns-a, scaler=rel-scoped-scaler,,bad,=x,y= ")
	want := map[string]string{"ns-a": "rel-scoped-ns-a", "scaler": "rel-scoped-scaler"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
	if len(ParseScopedIdentities("")) != 0 {
		t.Fatal("empty input must give no identities")
	}
}

func TestParseNameSet(t *testing.T) {
	got := ParseNameSet(" ops, ,ns-a,ops,")
	if len(got) != 2 {
		t.Fatalf("got %v, want ops and ns-a", got)
	}
	for _, name := range []string{"ops", "ns-a"} {
		if _, ok := got[name]; !ok {
			t.Fatalf("got %v, missing %s", got, name)
		}
	}
	if ParseNameSet("") != nil {
		t.Fatal("empty input must give nil")
	}
}

func TestFromEnv_ScannerNodeAccessImages(t *testing.T) {
	t.Setenv("WEBSOCKET_RELAY_ADDRESS", "ws://relay")
	t.Setenv("NUDGEBEE_AUTH_SECRET_KEY", "secret")

	c, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if c.ScannerNodeAccessImagesSet {
		t.Error("unset SCANNER_NODE_ACCESS_IMAGES reported as set")
	}

	t.Setenv("SCANNER_NODE_ACCESS_IMAGES", " mirror.example.com/kube-bench , ghcr.io/nudgebee/kube-bench ")
	if c, err = FromEnv(); err != nil {
		t.Fatal(err)
	}
	want := map[string]struct{}{"mirror.example.com/kube-bench": {}, "ghcr.io/nudgebee/kube-bench": {}}
	if !c.ScannerNodeAccessImagesSet || !reflect.DeepEqual(c.ScannerNodeAccessImages, want) {
		t.Errorf("images = %v (set %v); want %v", c.ScannerNodeAccessImages, c.ScannerNodeAccessImagesSet, want)
	}

	t.Setenv("SCANNER_NODE_ACCESS_IMAGES", "")
	if c, err = FromEnv(); err != nil {
		t.Fatal(err)
	}
	if !c.ScannerNodeAccessImagesSet || len(c.ScannerNodeAccessImages) != 0 {
		t.Errorf("empty value: images = %v (set %v); want none, set", c.ScannerNodeAccessImages, c.ScannerNodeAccessImagesSet)
	}
}
