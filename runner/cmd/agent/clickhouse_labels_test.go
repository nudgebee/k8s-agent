package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	chclient "github.com/nudgebee/nudgebee-agent/pkg/clickhouse"
	"github.com/nudgebee/nudgebee-agent/pkg/dispatch"
	"github.com/nudgebee/nudgebee-agent/pkg/grafana"
	"github.com/nudgebee/nudgebee-agent/pkg/observability/prometheus"
)

// fakeLabelsClickHouse serves SQL on / (recording each statement) and the
// Prometheus API under /prometheus (recording each request).
type fakeLabelsClickHouse struct {
	mu   sync.Mutex
	sql  []string
	prom []*http.Request
}

func (f *fakeLabelsClickHouse) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if strings.HasPrefix(r.URL.Path, "/prometheus/") {
			f.prom = append(f.prom, r.Clone(context.Background()))
			_, _ = w.Write([]byte(oneSeries))
			return
		}
		b, _ := io.ReadAll(r.Body)
		f.sql = append(f.sql, string(b))
		_, _ = w.Write([]byte(`{"meta":[{"name":"v","type":"String"}],"data":[["container_cpu_usage_seconds_total"],["up"]]}`))
	})
}

func newTestCHProxy(t *testing.T, active bool) (*clickhouseProxy, *fakeLabelsClickHouse) {
	t.Helper()
	f := &fakeLabelsClickHouse{}
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	labels := &clickhouseLabels{
		ch:      chclient.New(chclient.Config{Host: strings.TrimPrefix(srv.URL, "http://"), User: "default", Password: "pw"}),
		cluster: "c1",
		active:  func() bool { return active },
	}
	return &clickhouseProxy{
		labels: labels,
		url:    srv.URL + "/prometheus",
		auth:   &clickhouseQueryLimits{auth: prometheus.NewBasicAuth("default", "pw")},
		http:   srv.Client(),
	}, f
}

func decodeBody(t *testing.T, r *grafana.Response) string {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestClickhouseProxyLabelValuesFromSQL(t *testing.T) {
	p, f := newTestCHProxy(t, true)
	q := url.Values{"match[]": {`{__name__=~".*cpu.*"}`}, "start": {"1700000000"}, "end": {"2023-11-14T23:13:20Z"}}
	resp := p.handle(context.Background(), &dispatch.GrafanaRequest{Method: "GET", URL: "/api/v1/label/__name__/values?" + q.Encode()})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, decodeBody(t, resp))
	}
	var body struct {
		Status string   `json:"status"`
		Data   []string `json:"data"`
	}
	if err := json.Unmarshal([]byte(decodeBody(t, resp)), &body); err != nil {
		t.Fatal(err)
	}
	if body.Status != "success" || len(body.Data) != 2 {
		t.Errorf("body = %+v", body)
	}
	if len(f.prom) != 0 || len(f.sql) != 1 {
		t.Fatalf("prom requests %d, sql %d; want 0 and 1", len(f.prom), len(f.sql))
	}
	for _, want := range []string{
		"SELECT DISTINCT metric_name AS v FROM timeSeriesTags(default.node_agent_ts)",
		"tags['cluster'] = 'c1'",
		"match(metric_name, '^(?:.*cpu.*)$')",
		"max_time >= fromUnixTimestamp64Milli(1700000000000)",
		"min_time <= fromUnixTimestamp64Milli(1700003600000)",
		"max_memory_usage = 1000000000",
		"max_execution_time = ",
	} {
		if !strings.Contains(f.sql[0], want) {
			t.Errorf("sql lacks %q:\n%s", want, f.sql[0])
		}
	}
}

// A configured cap replaces the default in the label-values SQL, as in PromQL.
func TestClickhouseProxyLabelValuesMaxMemory(t *testing.T) {
	p, f := newTestCHProxy(t, true)
	p.labels.maxMemory = 2_000_000_000
	resp := p.handle(context.Background(), &dispatch.GrafanaRequest{Method: "GET", URL: "/api/v1/label/__name__/values"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, decodeBody(t, resp))
	}
	if len(f.sql) != 1 || !strings.Contains(f.sql[0], "max_memory_usage = 2000000000") {
		t.Errorf("sql = %q; want max_memory_usage = 2000000000", f.sql)
	}
}

func TestClickhouseProxyLabelValuesPOSTForm(t *testing.T) {
	p, f := newTestCHProxy(t, true)
	form := url.Values{"match[]": {`kube_pod_info`}}.Encode()
	resp := p.handle(context.Background(), &dispatch.GrafanaRequest{
		Method: "POST", URL: "/api/v1/label/namespace/values",
		Body:   base64.StdEncoding.EncodeToString([]byte(form)),
		Header: map[string][]string{"Content-Type": {"application/x-www-form-urlencoded"}},
	})
	if resp.StatusCode != http.StatusOK || len(f.sql) != 1 || !strings.Contains(f.sql[0], "metric_name = 'kube_pod_info'") {
		t.Fatalf("status %d, sql %v", resp.StatusCode, f.sql)
	}
}

// Label names come from SQL too: ClickHouse's own /api/v1/labels runs out of
// memory. GET and POST forms, with the same filters and limits as values.
func TestClickhouseProxyLabelNamesFromSQL(t *testing.T) {
	form := url.Values{"match[]": {`kube_pod_info{namespace="a"}`}, "start": {"1700000000"}}.Encode()
	for _, r := range []*dispatch.GrafanaRequest{
		{Method: "GET", URL: "/api/v1/labels?" + form},
		{Method: "POST", URL: "/api/v1/labels", Body: base64.StdEncoding.EncodeToString([]byte(form))},
	} {
		p, f := newTestCHProxy(t, true)
		resp := p.handle(context.Background(), r)
		if resp.StatusCode != http.StatusOK || !strings.Contains(decodeBody(t, resp), `"status":"success"`) {
			t.Fatalf("%s: status %d: %s", r.Method, resp.StatusCode, decodeBody(t, resp))
		}
		if len(f.prom) != 0 || len(f.sql) != 1 {
			t.Fatalf("%s: prom requests %d, sql %d; want 0 and 1", r.Method, len(f.prom), len(f.sql))
		}
		for _, want := range []string{
			"SELECT arrayJoin(groupUniqArrayArray(tags.keys)) AS v FROM timeSeriesTags(default.node_agent_ts)",
			"tags['cluster'] = 'c1'",
			"metric_name = 'kube_pod_info' AND tags['namespace'] = 'a'",
			"max_time >= fromUnixTimestamp64Milli(1700000000000)",
			"max_memory_usage = 1000000000",
			"max_execution_time = ",
		} {
			if !strings.Contains(f.sql[0], want) {
				t.Errorf("%s: sql lacks %q:\n%s", r.Method, want, f.sql[0])
			}
		}
	}
}

func TestClickhouseProxyBadRequests(t *testing.T) {
	p, f := newTestCHProxy(t, true)
	for _, u := range []string{
		"/api/v1/label/__name__/values?match[]=" + url.QueryEscape("{a"),
		"/api/v1/label/__name__/values?start=yesterday",
		"/api/v1/label/__name__/values?limit=-1",
		"/api/v1/label/bad-label/values",
		"/api/v1/labels?match[]=" + url.QueryEscape("{a"),
		"/api/v1/labels?start=yesterday",
	} {
		resp := p.handle(context.Background(), &dispatch.GrafanaRequest{Method: "GET", URL: u})
		body := decodeBody(t, resp)
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, `"errorType":"bad_data"`) {
			t.Errorf("%s: %d %s", u, resp.StatusCode, body)
		}
	}
	for _, u := range []string{"//evil.example.com/api/v1/query", "http://evil.example.com/x"} {
		if resp := p.handle(context.Background(), &dispatch.GrafanaRequest{Method: "GET", URL: u}); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", u, resp.StatusCode)
		}
	}
	if len(f.sql) != 0 || len(f.prom) != 0 {
		t.Errorf("refused requests reached ClickHouse: sql %v, prom %d", f.sql, len(f.prom))
	}
}

func TestClickhouseProxyForwardsOtherPaths(t *testing.T) {
	p, f := newTestCHProxy(t, true)
	resp := p.handle(context.Background(), &dispatch.GrafanaRequest{
		Method: "GET", URL: "/api/v1/query?query=up&timeout=5s",
		Header: map[string][]string{"Authorization": {"Bearer caller"}, "X-Clickhouse-User": {"other"}},
	})
	if resp.StatusCode != http.StatusOK || decodeBody(t, resp) != oneSeries {
		t.Fatalf("status %d body %s", resp.StatusCode, decodeBody(t, resp))
	}
	if len(f.prom) != 1 {
		t.Fatalf("prom requests = %d", len(f.prom))
	}
	r := f.prom[0]
	if r.URL.Path != "/prometheus/api/v1/query" || r.URL.Query().Get("query") != "up" {
		t.Errorf("forwarded %s", r.URL)
	}
	if r.URL.Query().Get("timeout") != "" || r.URL.Query().Get("max_execution_time") != "5" {
		t.Errorf("query limits not applied: %s", r.URL.RawQuery)
	}
	if u, pw, _ := r.BasicAuth(); u != "default" || pw != "pw" {
		t.Errorf("auth = %q/%q, want the agent's ClickHouse user", u, pw)
	}
	if r.Header.Get("X-Clickhouse-User") != "" {
		t.Error("caller header reached ClickHouse")
	}
}

func TestGrafanaAdapterUsesClickHouseOnlyWhileActive(t *testing.T) {
	for _, active := range []bool{true, false} {
		p, f := newTestCHProxy(t, active)
		a := &grafanaAdapter{p: grafana.New("", "", "", nil, "", nil, nil), ch: p}
		resp := a.HandlePrometheus(context.Background(), &dispatch.GrafanaRequest{Method: "GET", URL: "/api/v1/label/__name__/values"}).(*grafana.Response)
		if active && (resp.StatusCode != http.StatusOK || len(f.sql) != 1) {
			t.Errorf("active: status %d, sql %d", resp.StatusCode, len(f.sql))
		}
		// Not active: the Grafana proxy answers, here with no Prometheus configured.
		if !active && (resp.StatusCode != http.StatusServiceUnavailable || len(f.sql) != 0) {
			t.Errorf("inactive: status %d, sql %d", resp.StatusCode, len(f.sql))
		}
	}
}

type stubQuerier struct{ calls int }

func (s *stubQuerier) Query(context.Context, string, string, string) ([]byte, error) { return nil, nil }
func (s *stubQuerier) QueryRange(context.Context, string, string, string, string, string) ([]byte, error) {
	return nil, nil
}
func (s *stubQuerier) LabelValues(context.Context, string, string, string, []string) ([]byte, error) {
	s.calls++
	return []byte(`{"status":"success","data":["from-prometheus"]}`), nil
}

func TestClickhouseLabelsQuerier(t *testing.T) {
	p, f := newTestCHProxy(t, true)
	stub := &stubQuerier{}
	q := clickhouseLabelsQuerier{PromQuerier: stub, labels: p.labels}
	raw, err := q.LabelValues(context.Background(), "__name__", "", "", nil)
	if err != nil || stub.calls != 0 || len(f.sql) != 1 || !strings.Contains(string(raw), "container_cpu_usage_seconds_total") {
		t.Fatalf("active: raw %s err %v, prometheus calls %d, sql %d", raw, err, stub.calls, len(f.sql))
	}
	p.labels.active = func() bool { return false }
	raw, err = q.LabelValues(context.Background(), "__name__", "", "", nil)
	if err != nil || stub.calls != 1 || !strings.Contains(string(raw), "from-prometheus") {
		t.Fatalf("inactive: raw %s err %v, prometheus calls %d", raw, err, stub.calls)
	}
}

func TestRawLabelValuesHandler(t *testing.T) {
	p, f := newTestCHProxy(t, true)
	next := func(context.Context, map[string]any) (any, error) { return "next", nil }
	h := p.labels.rawLabelValuesHandler(next)
	got, err := h(context.Background(), map[string]any{"label": "pod", "match[]": []any{`m{namespace="a"}`}, "start": "1700000000"})
	if err != nil {
		t.Fatal(err)
	}
	if raw, ok := got.(json.RawMessage); !ok || !strings.Contains(string(raw), `"status":"success"`) {
		t.Errorf("got %v", got)
	}
	if len(f.sql) != 1 || !strings.Contains(f.sql[0], "tags['namespace'] = 'a'") || !strings.Contains(f.sql[0], "id.1 IN (sipHash64('m'))") {
		t.Errorf("sql = %v", f.sql)
	}
	p.labels.active = func() bool { return false }
	if got, _ := h(context.Background(), map[string]any{"label": "pod"}); got != "next" {
		t.Errorf("inactive: got %v, want next", got)
	}
}

func TestRawLabelNamesHandler(t *testing.T) {
	p, f := newTestCHProxy(t, true)
	next := func(context.Context, map[string]any) (any, error) { return "next", nil }
	h := p.labels.rawLabelNamesHandler(next)
	got, err := h(context.Background(), map[string]any{"match[]": []any{"m"}, "start": "1700000000"})
	if err != nil {
		t.Fatal(err)
	}
	if raw, ok := got.(json.RawMessage); !ok || !strings.Contains(string(raw), `"status":"success"`) {
		t.Errorf("got %v", got)
	}
	if len(f.sql) != 1 || !strings.Contains(f.sql[0], "tags.keys") || !strings.Contains(f.sql[0], "id.1 IN (sipHash64('m'))") {
		t.Errorf("sql = %v", f.sql)
	}
	p.labels.active = func() bool { return false }
	if got, _ := h(context.Background(), nil); got != "next" {
		t.Errorf("inactive: got %v, want next", got)
	}
}

// JSON numbers arrive as float64; dropping them would silently widen the
// window and lift the limit.
func TestActionParamsNumbers(t *testing.T) {
	var p map[string]any
	if err := json.Unmarshal([]byte(`{"start":1700000000,"end":1700003600.5,"limit":3,"match[]":"m"}`), &p); err != nil {
		t.Fatal(err)
	}
	got := actionParams(p)
	want := url.Values{"start": {"1700000000"}, "end": {"1700003600.5"}, "limit": {"3"}, "match[]": {"m"}}
	if got.Encode() != want.Encode() {
		t.Errorf("params = %v, want %v", got, want)
	}
	if got := actionParams(map[string]any{"start": "", "limit": true}); got.Has("start") || got.Has("limit") {
		t.Errorf("empty or wrong-typed params were kept: %v", got)
	}
}

func TestParsePromTime(t *testing.T) {
	for in, want := range map[string]time.Time{
		"":                     {},
		"1700000000":           time.Unix(1700000000, 0).UTC(),
		"1700000000.5":         time.Unix(1700000000, 500_000_000).UTC(),
		"2023-11-14T22:13:20Z": time.Unix(1700000000, 0).UTC(),
	} {
		got, err := parsePromTime(in)
		if err != nil || !got.Equal(want) {
			t.Errorf("parsePromTime(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"NaN", "Inf", "yesterday", "1e300", "-1e300"} {
		if _, err := parsePromTime(bad); err == nil {
			t.Errorf("parsePromTime(%q): want an error", bad)
		}
	}
}

func TestPromLabelsBodyExecutionError(t *testing.T) {
	status, body := promLabelsBody(nil, io.ErrUnexpectedEOF)
	if status != http.StatusUnprocessableEntity || !strings.Contains(string(body), `"errorType":"execution"`) {
		t.Errorf("%d %s", status, body)
	}
	status, body = promLabelsBody(nil, nil)
	if status != http.StatusOK || string(body) != `{"data":[],"status":"success"}` {
		t.Errorf("%d %s", status, body)
	}
}

func TestClickhouseProxyReadAPIOnly(t *testing.T) {
	p, f := newTestCHProxy(t, true)
	for _, c := range []struct {
		method, url string
		want        int
	}{
		{"POST", "/api/v1/write", http.StatusNotFound},
		{"GET", "/api/v1/write", http.StatusNotFound},
		{"POST", "/api/v1/admin/tsdb/delete_series?match[]=up", http.StatusNotFound},
		{"GET", "/api/v1/status/config", http.StatusNotFound},
		{"GET", "/query?query=up", http.StatusNotFound},
		{"PUT", "/api/v1/query?query=up", http.StatusMethodNotAllowed},
		{"DELETE", "/api/v1/series", http.StatusMethodNotAllowed},
	} {
		resp := p.handle(context.Background(), &dispatch.GrafanaRequest{Method: c.method, URL: c.url,
			Header: map[string][]string{"Content-Type": {"application/x-protobuf"}}})
		if resp.StatusCode != c.want {
			t.Errorf("%s %s: status %d, want %d", c.method, c.url, resp.StatusCode, c.want)
		}
	}
	if len(f.prom) != 0 || len(f.sql) != 0 {
		t.Errorf("refused requests reached ClickHouse: prom %d, sql %d", len(f.prom), len(f.sql))
	}
	for _, u := range []string{"/api/v1/query_range?query=up&start=1&end=2&step=1", "/api/v1/series?match[]=up", "/api/v1/labels", "/api/v1/metadata"} {
		if resp := p.handle(context.Background(), &dispatch.GrafanaRequest{Method: "GET", URL: u}); resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s: status %d, want 200", u, resp.StatusCode)
		}
	}
	if resp := p.handle(context.Background(), &dispatch.GrafanaRequest{URL: "/api/v1/query?query=up"}); resp.StatusCode != http.StatusOK {
		t.Errorf("no method: status %d, want 200 (GET)", resp.StatusCode)
	}
}
