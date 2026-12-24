package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	chclient "github.com/nudgebee/nudgebee-agent/pkg/clickhouse"
	"github.com/nudgebee/nudgebee-agent/pkg/config"
	"github.com/nudgebee/nudgebee-agent/pkg/observability/prometheus"
)

const (
	oneSeries = `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1,"2052"]}]}}`
	noSeries  = `{"status":"success","data":{"resultType":"vector","result":[]}}`
)

func TestClickhousePromQLURL(t *testing.T) {
	base := config.Config{ClickHouseEnabled: true, ClickHouseHost: "nudgebee-agent-clickhouse", ClickHousePort: 8123}
	for _, tc := range []struct {
		name string
		edit func(*config.Config)
		want string
	}{
		{"fallback", func(*config.Config) {}, "http://nudgebee-agent-clickhouse:8123/prometheus"},
		{"prometheus configured or discovered", func(c *config.Config) { c.PrometheusURL = "http://prom:9090" }, ""},
		{"clickhouse disabled", func(c *config.Config) { c.ClickHouseEnabled = false }, ""},
		{"no host", func(c *config.Config) { c.ClickHouseHost = "" }, ""},
		{"host that normalises to empty", func(c *config.Config) { c.ClickHouseHost = "http://" }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			tc.edit(&cfg)
			if got := clickhousePromQLURL(&cfg); got != tc.want {
				t.Errorf("clickhousePromQLURL = %q; want %q", got, tc.want)
			}
		})
	}
}

// fakeClickHouse serves the Prometheus query API under /prometheus and
// answers with body(), recording the queries and credentials it gets.
type fakeClickHouse struct {
	mu      sync.Mutex
	body    func() (int, string)
	queries []string
	auth    []string
	paths   []string
	params  []url.Values
}

func (f *fakeClickHouse) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u, p, _ := r.BasicAuth()
	f.mu.Lock()
	f.queries = append(f.queries, r.URL.Query().Get("query"))
	f.auth = append(f.auth, u+":"+p)
	f.paths = append(f.paths, r.URL.Path)
	f.params = append(f.params, r.URL.Query())
	body := f.body
	f.mu.Unlock()
	status, b := body()
	w.WriteHeader(status)
	_, _ = w.Write([]byte(b))
}

func (f *fakeClickHouse) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.queries)
}

func newFallbackClient(t *testing.T, ch *fakeClickHouse) (*prometheus.Client, string) {
	t.Helper()
	srv := httptest.NewServer(ch)
	t.Cleanup(srv.Close)
	chURL := srv.URL + clickhousePromQLPath
	c := prometheus.New("", &http.Client{Timeout: 5 * time.Second})
	clickhousePromQLRequests(c, chURL, chclient.New(chclient.Config{Host: srv.URL, User: "default", Password: "pw"}), 0)
	return c, chURL
}

// The probe asks for node-agent data, as the ClickHouse user, and passes only
// on at least one series: vector(1) would pass on an empty table.
func TestProbeClickHousePromQL(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		wantReason string // "" when the probe passes
	}{
		{"node-agent series", 200, oneSeries, ""},
		{"empty table", 200, noSeries, "no node-agent series"},
		{"handler missing", 404, "There is no handle /prometheus/api/v1/query", "HTTP 404"},
		{"auth rejected", 401, "Authentication failed", "HTTP 401"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ch := &fakeClickHouse{body: func() (int, string) { return tc.status, tc.body }}
			c, chURL := newFallbackClient(t, ch)
			err := probeClickHousePromQL(context.Background(), c, chURL, "")
			switch {
			case tc.wantReason == "" && err != nil:
				t.Errorf("probe failed: %v; want it to pass", err)
			case tc.wantReason != "" && (err == nil || !strings.Contains(err.Error(), tc.wantReason)):
				t.Errorf("probe reason = %v; want it to mention %q", err, tc.wantReason)
			}
			ch.mu.Lock()
			defer ch.mu.Unlock()
			if ch.queries[0] != clickhousePromQLProbe("") || ch.auth[0] != "default:pw" || ch.paths[0] != "/prometheus/api/v1/query" {
				t.Errorf("probe sent query=%q auth=%q path=%q", ch.queries[0], ch.auth[0], ch.paths[0])
			}
		})
	}
}

// The fallback turns on once the probe passes (the table filling in after
// startup), and a Prometheus discovered later takes over: the backend, the
// Grafana proxy's upstream and the credentials each backend gets all follow.
func TestWatchClickHousePromQLHandover(t *testing.T) {
	var ready atomic.Bool
	ch := &fakeClickHouse{body: func() (int, string) {
		if ready.Load() {
			return 200, oneSeries
		}
		return 200, noSeries
	}}
	c, chURL := newFallbackClient(t, ch)
	proxyURL := prometheusProxyURL(c, chURL)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		watchClickHousePromQL(ctx, c, chURL, "", 10*time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)))
		close(done)
	}()

	for ch.calls() < 2 {
		time.Sleep(5 * time.Millisecond)
	}
	if got := promBackend(c, chURL); got != "" {
		t.Fatalf("backend while the table is empty = %q; want none", got)
	}
	ready.Store(true)
	<-done
	if got := promBackend(c, chURL); got != promBackendClickHouse {
		t.Fatalf("backend = %q; want clickhouse", got)
	}
	if got := proxyURL(); got != "" {
		t.Errorf("proxy upstream on the fallback = %q; want empty (503)", got)
	}
	if got := nodeAgentCountQuery(promBackend(c, chURL), ""); !strings.Contains(got, "count by (instance)") {
		t.Errorf("node-agent count query on clickhouse = %q", got)
	}

	// Discovery finds a Prometheus.
	var promAuth string
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, _ := r.BasicAuth()
		promAuth = u + ":" + p
		_, _ = w.Write([]byte(noSeries))
	}))
	defer prom.Close()
	c.SetURL(prom.URL)
	if got := promBackend(c, chURL); got != promBackendPrometheus {
		t.Errorf("backend after discovery = %q; want prometheus", got)
	}
	if got := proxyURL(); got != prom.URL {
		t.Errorf("proxy upstream after discovery = %q; want %q", got, prom.URL)
	}
	if got := nodeAgentCountQuery(promBackend(c, chURL), ""); !strings.HasPrefix(got, "up{") {
		t.Errorf("node-agent count query on prometheus = %q", got)
	}
	if _, err := c.Query(context.Background(), "vector(1)", "1", ""); err != nil {
		t.Fatal(err)
	}
	if promAuth != ":" {
		t.Errorf("discovered prometheus got credentials %q; want none", promAuth)
	}
}

// A Prometheus discovered before the probe passes keeps the client: the
// watcher stops without switching it to ClickHouse.
func TestWatchClickHousePromQLPrometheusFirst(t *testing.T) {
	ch := &fakeClickHouse{body: func() (int, string) { return 200, oneSeries }}
	c, chURL := newFallbackClient(t, ch)
	c.SetURL("http://prometheus:9090")

	watchClickHousePromQL(context.Background(), c, chURL, "", time.Hour, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if got := c.URL(); got != "http://prometheus:9090" {
		t.Errorf("URL = %q; want the discovered Prometheus", got)
	}
	if n := ch.calls(); n != 0 {
		t.Errorf("probes sent = %d; want 0", n)
	}
}

// A failing probe logs its reason once at Info, not on every retry.
func TestWatchClickHousePromQLLogsReasonOnce(t *testing.T) {
	var probes atomic.Int64
	ch := &fakeClickHouse{body: func() (int, string) {
		if probes.Add(1) > 3 {
			return 200, oneSeries
		}
		return 200, noSeries
	}}
	c, chURL := newFallbackClient(t, ch)
	var buf safeBuffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	watchClickHousePromQL(ctx, c, chURL, "", time.Millisecond, logger)

	out := buf.String()
	if n := strings.Count(out, "fallback not available yet"); n != 1 {
		t.Errorf("Info lines about the failing probe = %d; want 1:\n%s", n, out)
	}
	if !strings.Contains(out, `reason="no node-agent series"`) {
		t.Errorf("reason missing from the log:\n%s", out)
	}
	if !strings.Contains(out, "PromQL goes to ClickHouse") {
		t.Errorf("switch not logged:\n%s", out)
	}
}

// With a cluster label set, the probe and the node-agent count select this
// cluster's series only, so another cluster's data in a shared ClickHouse
// neither turns the fallback on nor counts as this cluster's node agents.
func TestClickHousePromQLClusterLabel(t *testing.T) {
	if got, want := clickhousePromQLProbe(""), "count(container_net_tcp_bytes_sent_total)"; got != want {
		t.Errorf("probe without cluster = %q; want %q", got, want)
	}
	if got, want := clickhousePromQLProbe("c1"), `count(container_net_tcp_bytes_sent_total{cluster="c1"})`; got != want {
		t.Errorf("probe = %q; want %q", got, want)
	}
	if got, want := nodeAgentCountQuery(promBackendClickHouse, "c1"), `count by (instance) (node_resources_cpu_logical_cores{cluster="c1"})`; got != want {
		t.Errorf("node-agent count = %q; want %q", got, want)
	}
	if got := nodeAgentCountQuery(promBackendPrometheus, "c1"); strings.Contains(got, "c1") {
		t.Errorf("node-agent count on prometheus = %q; want no cluster label", got)
	}

	ch := &fakeClickHouse{body: func() (int, string) { return 200, oneSeries }}
	c, chURL := newFallbackClient(t, ch)
	if err := probeClickHousePromQL(context.Background(), c, chURL, "c1"); err != nil {
		t.Fatal(err)
	}
	ch.mu.Lock()
	defer ch.mu.Unlock()
	if ch.queries[0] != `count(container_net_tcp_bytes_sent_total{cluster="c1"})` {
		t.Errorf("probe sent %q", ch.queries[0])
	}
}

// Each PromQL query to ClickHouse is bounded: the Prometheus `timeout`, which
// ClickHouse fails as an unknown setting, becomes max_execution_time, kept
// within the caller's deadline and the HTTP client's timeout, since ClickHouse
// runs a PromQL query to the end after the client has gone; memory is capped.
// A Prometheus gets the request as the caller made it.
func TestClickHousePromQLQueryLimits(t *testing.T) {
	for _, tc := range []struct {
		name     string
		timeout  string
		deadline time.Duration // 0: no deadline on the context
		wantExec string
	}{
		{"no timeout: the HTTP client's", "", 0, "5"},
		{"shorter timeout", "2s", 0, "2"},
		{"timeout in seconds", "1.5", 0, "2"},
		{"longer timeout: the HTTP client's", "10m", 0, "5"},
		{"unparsable timeout dropped", "soon", 0, "5"},
		{"tiny timeout in seconds", "1e-10", 0, "1"},
		{"huge timeout in seconds ignored", "1e300", 0, "5"},
		{"timeout over a day ignored", "25h", 0, "5"},
		{"NaN timeout ignored", "NaN", 0, "5"},
		{"shorter deadline", "4s", 3 * time.Second, "3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ch := &fakeClickHouse{body: func() (int, string) { return 200, oneSeries }}
			c, chURL := newFallbackClient(t, ch)
			c.SetURL(chURL)
			ctx := context.Background()
			if tc.deadline > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tc.deadline)
				defer cancel()
			}
			if _, err := c.Query(ctx, "up", "", tc.timeout); err != nil {
				t.Fatal(err)
			}
			if _, err := c.QueryRange(ctx, "up", "1", "2", "1", tc.timeout); err != nil {
				t.Fatal(err)
			}
			ch.mu.Lock()
			defer ch.mu.Unlock()
			for i, p := range ch.params {
				if p.Has("timeout") {
					t.Errorf("request %d sent timeout=%q", i, p.Get("timeout"))
				}
				if got := p.Get("max_execution_time"); got != tc.wantExec {
					t.Errorf("request %d max_execution_time = %q; want %q", i, got, tc.wantExec)
				}
				if got := p.Get("max_memory_usage"); got != "1000000000" {
					t.Errorf("request %d max_memory_usage = %q", i, got)
				}
				if p.Get("query") != "up" || ch.auth[i] != "default:pw" {
					t.Errorf("request %d query=%q auth=%q", i, p.Get("query"), ch.auth[i])
				}
			}
		})
	}

	// A deadline that has already passed still sets the shortest limit. The
	// HTTP client would not send such a request, so Apply is called directly.
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	req := httptest.NewRequest(http.MethodGet, "http://ch/prometheus/api/v1/query?query=up&timeout=30s", nil)
	limits := &clickhouseQueryLimits{auth: prometheus.NewBasicAuth("default", "pw"), maxWait: time.Minute}
	if err := limits.Apply(expired, req); err != nil {
		t.Fatal(err)
	}
	if got := req.URL.Query().Get("max_execution_time"); got != "1" {
		t.Errorf("expired deadline: max_execution_time = %q; want 1", got)
	}

	prom := &fakeClickHouse{body: func() (int, string) { return 200, oneSeries }}
	srv := httptest.NewServer(prom)
	t.Cleanup(srv.Close)
	c, _ := newFallbackClient(t, &fakeClickHouse{body: func() (int, string) { return 200, oneSeries }})
	c.SetURL(srv.URL)
	if _, err := c.Query(context.Background(), "up", "", "30s"); err != nil {
		t.Fatal(err)
	}
	prom.mu.Lock()
	defer prom.mu.Unlock()
	if p := prom.params[0]; p.Get("timeout") != "30s" || p.Has("max_execution_time") || p.Has("max_memory_usage") || prom.auth[0] != ":" {
		t.Errorf("prometheus got %v auth=%q; want the request unchanged", p, prom.auth[0])
	}
}

// PromQL queries and label lookups share the PromQL user's query slots, as
// ClickHouse counts them together, and a request to a Prometheus takes none.
func TestClickHousePromQLSharesQuerySlots(t *testing.T) {
	const limit = 2
	var mu sync.Mutex
	inFlight, peak := 0, 0
	arrived, hold := make(chan string, 16), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		inFlight++
		peak = max(peak, inFlight)
		mu.Unlock()
		arrived <- r.URL.Path
		<-hold
		mu.Lock()
		inFlight--
		mu.Unlock()
		if strings.HasPrefix(r.URL.Path, clickhousePromQLPath) {
			_, _ = w.Write([]byte(oneSeries))
			return
		}
		_, _ = w.Write([]byte(`{"meta":[{"name":"v","type":"String"}],"data":[["up"]]}`))
	}))
	t.Cleanup(srv.Close)
	chURL := srv.URL + clickhousePromQLPath
	ch := chclient.New(chclient.Config{Host: srv.URL, User: "promql", Password: "pw", MaxConcurrent: limit})
	c := prometheus.New(chURL, &http.Client{Timeout: 10 * time.Second})
	clickhousePromQLRequests(c, chURL, ch, 0)
	labels := &clickhouseLabels{ch: ch, active: func() bool { return true }}

	errs := make(chan error, 6)
	for range 3 {
		go func() { _, err := c.Query(t.Context(), "up", "", ""); errs <- err }()
		go func() { _, err := labels.values(t.Context(), "__name__", url.Values{}); errs <- err }()
	}
	for range limit {
		<-arrived
	}
	// The slots are taken. A Prometheus the client is pointed at is not held up.
	prom := &fakeClickHouse{body: func() (int, string) { return 200, oneSeries }}
	promSrv := httptest.NewServer(prom)
	t.Cleanup(promSrv.Close)
	if _, err := prometheus.New(promSrv.URL, c.HTTP).Query(t.Context(), "up", "", ""); err != nil {
		t.Errorf("query to a Prometheus with every ClickHouse slot taken: %v", err)
	}
	// A caller that gives up while it waits gets its reason.
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := c.Query(ctx, "up", "", ""); err == nil || !strings.Contains(err.Error(), "no free query slot (all 2 in use)") {
		t.Errorf("query that timed out waiting: %v; want a no-free-slot error", err)
	}
	close(hold)
	for range cap(errs) {
		if err := <-errs; err != nil {
			t.Errorf("queued query failed: %v", err)
		}
	}
	if peak != limit {
		t.Errorf("%d queries at once in ClickHouse; want %d", peak, limit)
	}
}

// A query that waited for its slot may run only until its caller's deadline,
// which is closer than when max_execution_time was first set.
func TestClickHousePromQLWaitShortensQuery(t *testing.T) {
	ch := &fakeClickHouse{body: func() (int, string) { return 200, oneSeries }}
	srv := httptest.NewServer(ch)
	t.Cleanup(srv.Close)
	chURL := srv.URL + clickhousePromQLPath
	user := chclient.New(chclient.Config{Host: srv.URL, User: "promql", Password: "pw", MaxConcurrent: 1})
	c := prometheus.New(chURL, &http.Client{Timeout: 3 * time.Second})
	clickhousePromQLRequests(c, chURL, user, 0)

	release, err := user.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(1100*time.Millisecond, release)
	if _, err := c.Query(t.Context(), "up", "", ""); err != nil {
		t.Fatal(err)
	}
	// The caller's own shorter timeout stays.
	if _, err := c.Query(t.Context(), "up", "", "1s"); err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"2", "1"} {
		if got := ch.params[i].Get("max_execution_time"); got != want {
			t.Errorf("request %d: max_execution_time = %q; want %s", i, got, want)
		}
	}
}

// max_memory_usage is the configured cap, or the default when none is set:
// ClickHouse would take 0 as no limit.
func TestClickHouseQueryLimitsMaxMemory(t *testing.T) {
	for _, tc := range []struct {
		maxMemory int64
		want      string
	}{
		{0, "1000000000"},
		{-1, "1000000000"},
		{2_000_000_000, "2000000000"},
	} {
		req := httptest.NewRequest(http.MethodGet, "http://ch/prometheus/api/v1/query?query=up", nil)
		limits := &clickhouseQueryLimits{auth: prometheus.NewBasicAuth("default", "pw"), maxMemory: tc.maxMemory}
		if err := limits.Apply(context.Background(), req); err != nil {
			t.Fatal(err)
		}
		if got := req.URL.Query().Get("max_memory_usage"); got != tc.want {
			t.Errorf("maxMemory %d: max_memory_usage = %q; want %s", tc.maxMemory, got, tc.want)
		}
	}
}

type safeBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *safeBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// On the ClickHouse fallback the heartbeat does not ask for
// /api/v1/status/flags, which ClickHouse does not serve; on a Prometheus it
// still reads the retention.
func TestPrometheusRetentionSkipsClickHouse(t *testing.T) {
	discard := slog.New(slog.NewTextHandler(io.Discard, nil))
	ch := &fakeClickHouse{body: func() (int, string) { return 404, "No matching endpoint" }}
	c, chURL := newFallbackClient(t, ch)
	c.SetURL(chURL)
	if got := prometheusRetention(context.Background(), c, chURL, discard); got != "" {
		t.Errorf("retention on clickhouse = %q; want empty", got)
	}
	if n := ch.calls(); n != 0 {
		t.Errorf("requests to clickhouse = %d; want 0", n)
	}

	var flagsCalls atomic.Int32
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/status/flags" {
			flagsCalls.Add(1)
		}
		_, _ = w.Write([]byte(`{"status":"success","data":{"storage.tsdb.retention.time":"15d"}}`))
	}))
	defer prom.Close()
	c.SetURL(prom.URL)
	if got := prometheusRetention(context.Background(), c, chURL, discard); got != "15d" {
		t.Errorf("retention on prometheus = %q; want 15d", got)
	}
	if n := flagsCalls.Load(); n != 1 {
		t.Errorf("flags requests to prometheus = %d; want 1", n)
	}
}
