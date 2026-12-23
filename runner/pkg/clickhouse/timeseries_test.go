package clickhouse

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParseSelector(t *testing.T) {
	cases := []struct {
		in   string
		want []Matcher
	}{
		{"up", []Matcher{{"__name__", "=", "up"}}},
		{`container_cpu_usage_seconds_total{namespace="demo", pod=~"web-.*"}`, []Matcher{
			{"__name__", "=", "container_cpu_usage_seconds_total"}, {"namespace", "=", "demo"}, {"pod", "=~", "web-.*"},
		}},
		{`{__name__=~".*cpu.*"}`, []Matcher{{"__name__", "=~", ".*cpu.*"}}},
		{`{"my.metric", job!="x",}`, []Matcher{{"__name__", "=", "my.metric"}, {"job", "!=", "x"}}},
		{`{a='it\'s "q"', b=` + "`raw\\d`" + `, c!~"x\"y"}`, []Matcher{{"a", "=", `it's "q"`}, {"b", "=", `raw\d`}, {"c", "!~", `x"y`}}},
		{` m { a = "1" } `, []Matcher{{"__name__", "=", "m"}, {"a", "=", "1"}}},
	}
	for _, c := range cases {
		got, err := ParseSelector(c.in)
		if err != nil {
			t.Errorf("ParseSelector(%q): %v", c.in, err)
			continue
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("ParseSelector(%q) = %v, want %v", c.in, got, c.want)
		}
	}
	for _, bad := range []string{"", "{}", "{a}", `{a="b"`, "m{", `{a=b}`, `{a="b"} x`, `{a~"b"}`, `{a="unterminated}`, "{\u00ea=\"x\"}", "{a\u00ea=\"x\"}"} {
		if got, err := ParseSelector(bad); err == nil {
			t.Errorf("ParseSelector(%q) = %v, want an error", bad, got)
		}
	}
}

func mustSel(t *testing.T, s string) []Matcher {
	t.Helper()
	m, err := ParseSelector(s)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestLabelValuesSQL(t *testing.T) {
	start := time.UnixMilli(1_700_000_000_000)
	end := time.UnixMilli(1_700_003_600_000)
	cases := []struct {
		name string
		q    LabelValuesQuery
		want string
	}{
		{
			name: "metric names, no filter",
			q:    LabelValuesQuery{Table: "default.ts", Label: "__name__"},
			want: "SELECT DISTINCT metric_name AS v FROM timeSeriesTags(default.ts) WHERE metric_name != '' ORDER BY v",
		},
		{
			name: "names matching a regex, one cluster, limits",
			q: LabelValuesQuery{Table: "default.ts", Label: "__name__", Cluster: "c1",
				Selectors: [][]Matcher{mustSel(t, `{__name__=~".*cpu.*"}`)}, Limit: 10, MaxExecution: 2500 * time.Millisecond, MaxMemory: 1000},
			want: "SELECT DISTINCT metric_name AS v FROM timeSeriesTags(default.ts) WHERE metric_name != '' AND tags['cluster'] = 'c1'" +
				" AND ((match(metric_name, '^(?:.*cpu.*)$'))) ORDER BY v LIMIT 10 SETTINGS max_execution_time = 3, max_memory_usage = 1000",
		},
		{
			name: "label of named metrics in a window: per series",
			q: LabelValuesQuery{Table: "default.ts", Label: "namespace", Start: start, End: end,
				Selectors: [][]Matcher{mustSel(t, `a{job="x"}`), mustSel(t, `b`)}},
			want: "SELECT DISTINCT tags['namespace'] AS v FROM timeSeriesTags(default.ts) WHERE tags['namespace'] != ''" +
				" AND ((metric_name = 'a' AND tags['job'] = 'x') OR (metric_name = 'b'))" +
				" AND id IN (SELECT id FROM timeSeriesTimeRanges(default.ts) WHERE id.1 IN (sipHash64('a'), sipHash64('b'))" +
				" AND max_time >= fromUnixTimestamp64Milli(1700000000000) AND min_time <= fromUnixTimestamp64Milli(1700003600000)) ORDER BY v",
		},
		{
			name: "names in a window, no named metric: per metric",
			q:    LabelValuesQuery{Table: "default.ts", Label: "__name__", Start: start, Selectors: [][]Matcher{mustSel(t, `{namespace!="kube-system"}`)}},
			want: "SELECT DISTINCT metric_name AS v FROM timeSeriesTags(default.ts) WHERE metric_name != ''" +
				" AND ((tags['namespace'] != 'kube-system'))" +
				" AND sipHash64(metric_name) IN (SELECT DISTINCT id.1 FROM timeSeriesTimeRanges(default.ts) WHERE max_time >= fromUnixTimestamp64Milli(1700000000000)) ORDER BY v",
		},
		{
			name: "values are quoted",
			q:    LabelValuesQuery{Table: "default.ts", Label: "pod", Cluster: `x' OR 1=1 --`, Selectors: [][]Matcher{{{"job", "!~", `a\'b`}}}},
			want: `SELECT DISTINCT tags['pod'] AS v FROM timeSeriesTags(default.ts) WHERE tags['pod'] != '' AND tags['cluster'] = 'x\' OR 1=1 --'` +
				` AND ((NOT match(tags['job'], '^(?:a\\\'b)$'))) ORDER BY v`,
		},
	}
	for _, c := range cases {
		got, err := c.q.SQL()
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.name, got, c.want)
		}
	}

	for _, bad := range []LabelValuesQuery{
		{Table: "default.ts", Label: "a'b"},
		{Table: "default.ts", Label: ""},
		{Table: "ts; DROP TABLE x", Label: "__name__"},
		{Table: "default.ts", Label: "__name__", Selectors: [][]Matcher{{{"bad-label", "=", "x"}}}},
		{Table: "default.ts", Label: "__name__", Selectors: [][]Matcher{{{"a", "<>", "x"}}}},
	} {
		if sql, err := bad.SQL(); err == nil {
			t.Errorf("%+v: got %q, want an error", bad, sql)
		}
	}
}

func TestLabelNamesSQL(t *testing.T) {
	cases := []struct {
		name string
		q    LabelValuesQuery
		want string
	}{
		{
			name: "no filter",
			q:    LabelValuesQuery{Table: "default.ts"},
			want: "SELECT arrayJoin(groupUniqArrayArray(tags.keys)) AS v FROM timeSeriesTags(default.ts) ORDER BY v",
		},
		{
			name: "selector, cluster, window, limits",
			q: LabelValuesQuery{Table: "default.ts", Cluster: "c1", Start: time.UnixMilli(1_700_000_000_000),
				Selectors: [][]Matcher{mustSel(t, `a{job="x"}`)}, Limit: 5, MaxExecution: 10 * time.Second, MaxMemory: 1000},
			want: "SELECT arrayJoin(groupUniqArrayArray(tags.keys)) AS v FROM timeSeriesTags(default.ts)" +
				" WHERE tags['cluster'] = 'c1' AND ((metric_name = 'a' AND tags['job'] = 'x'))" +
				" AND id IN (SELECT id FROM timeSeriesTimeRanges(default.ts) WHERE id.1 IN (sipHash64('a'))" +
				" AND max_time >= fromUnixTimestamp64Milli(1700000000000))" +
				" ORDER BY v LIMIT 5 SETTINGS max_execution_time = 10, max_memory_usage = 1000",
		},
	}
	for _, c := range cases {
		got, err := c.q.NamesSQL()
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.name, got, c.want)
		}
	}
	for _, bad := range []LabelValuesQuery{
		{Table: "ts; DROP TABLE x"},
		{Table: "default.ts", Selectors: [][]Matcher{{{"bad-label", "=", "x"}}}},
	} {
		if sql, err := bad.NamesSQL(); err == nil {
			t.Errorf("%+v: got %q, want an error", bad, sql)
		}
	}
}

func TestTimeSeriesLabelValues(t *testing.T) {
	var gotSQL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotSQL = string(b)
		if strings.Contains(gotSQL, "fail") {
			http.Error(w, "Code: 241. Memory limit exceeded", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"meta":[{"name":"v","type":"String"}],"data":[["a"],["b"]]}`))
	}))
	defer srv.Close()
	c := New(Config{Host: strings.TrimPrefix(srv.URL, "http://")})

	got, err := c.TimeSeriesLabelValues(context.Background(), LabelValuesQuery{Table: "default.ts", Label: "__name__"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Errorf("values = %v", got)
	}
	if !strings.HasPrefix(gotSQL, "SELECT DISTINCT metric_name") || !strings.HasSuffix(gotSQL, "FORMAT JSONCompact") {
		t.Errorf("sql = %q", gotSQL)
	}

	got, err = c.TimeSeriesLabelNames(context.Background(), LabelValuesQuery{Table: "default.ts"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []string{"a", "b"}) || !strings.HasPrefix(gotSQL, "SELECT arrayJoin(groupUniqArrayArray(tags.keys))") {
		t.Errorf("names = %v, sql = %q", got, gotSQL)
	}

	_, err = c.TimeSeriesLabelValues(context.Background(), LabelValuesQuery{Table: "default.ts", Label: "__name__", Cluster: "fail"})
	if err == nil || !strings.Contains(err.Error(), "Memory limit exceeded") {
		t.Errorf("err = %v, want the ClickHouse error", err)
	}
}
