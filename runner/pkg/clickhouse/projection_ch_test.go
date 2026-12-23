package clickhouse

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// TestLogLabelProjection_Planner_CH runs against a real ClickHouse: the
// runner-lint-test workflow starts the image charts/nudgebee-agent/values.yaml
// ships and sets CLICKHOUSE_TEST_URL. For each shape of the exporter's logs table
// (an older collector's, and the one collectors since v0.156 create, with text
// indexes on the attribute maps), it creates the table, adds the projection with
// EnsureLogLabelProjection, and checks that ClickHouse
// answers each of api-server's label-values queries (testdata/label_values.sql)
// from the projection, with the values the table gives. A change to the
// projection, the image or the SQL that stops ClickHouse from choosing the
// projection fails here, where otherwise every install would just scan again.
func TestLogLabelProjection_Planner_CH(t *testing.T) {
	url := os.Getenv("CLICKHOUSE_TEST_URL")
	if url == "" {
		t.Skip("CLICKHOUSE_TEST_URL is not set")
	}
	c := New(Config{Host: url, User: os.Getenv("CLICKHOUSE_TEST_USER"), Password: os.Getenv("CLICKHOUSE_TEST_PASSWORD")})
	for _, ddl := range []string{"testdata/otel_logs.sql", "testdata/otel_logs_v0164.sql"} {
		t.Run(strings.TrimSuffix(strings.TrimPrefix(ddl, "testdata/"), ".sql"), func(t *testing.T) { logLabelProjectionPlanner(t, c, ddl) })
	}
}

func logLabelProjectionPlanner(t *testing.T, c *Client, ddl string) {
	ctx := context.Background()
	db := fmt.Sprintf("nb_projection_%d", time.Now().UnixNano())
	chExec(t, c, "CREATE DATABASE "+db)
	t.Cleanup(func() { _, _ = c.Query(context.Background(), "DROP DATABASE IF EXISTS "+db, nil) })
	table := db + ".otel_logs"
	chExec(t, c, strings.ReplaceAll(sqlFile(t, ddl), "{table}", table))

	if err := EnsureLogLabelProjection(ctx, c, db, "otel_logs", LogLabelProjectionOn, true, discardLogger()); err != nil {
		t.Fatalf("EnsureLogLabelProjection: %v", err)
	}
	if have, err := labelProjections(ctx, c, db, "otel_logs"); err != nil || !have[LogLabelProjection] {
		t.Fatalf("projections after ensure = %v, %v; want %s", have, err, LogLabelProjection)
	}

	// Three hours of node-agent-shaped rows, written after the projection exists.
	hour := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	chExec(t, c, fmt.Sprintf(`INSERT INTO %s (Timestamp, ServiceName, Body, ResourceAttributes, LogAttributes)
SELECT toDateTime64(%d, 9) + toIntervalMillisecond(number * 36), concat('/k8s/', ns, '/', wl), 'line',
  map('k8s.namespace.name', ns, 'k8s.pod.name', concat(wl, '-', toString(number %% 3)), 'k8s.container.name', 'c',
      'k8s.node.name', concat('node-', toString(number %% 4)),
      if(number %% 5 = 0, 'k8s.statefulset.name', 'k8s.deployment.name'), wl),
  map('log.iostream', if(number %% 7 = 0, 'stderr', 'stdout'), 'log.file.path', concat('/var/log/pods/', wl, '.log'))
FROM (SELECT number, concat('ns-', toString(number %% 10)) AS ns, concat('wl-', toString(number %% 40)) AS wl FROM numbers(300000))`,
		table, hour.Unix()))

	// An unaligned window: part of the first hour to part of the third.
	start := hour.Add(17 * time.Minute).UnixNano()
	end := hour.Add(2*time.Hour + 5*time.Minute).UnixNano()
	queries := labelValuesQueries(t)
	if len(queries) == 0 {
		t.Fatal("testdata/label_values.sql holds no queries")
	}
	for name, q := range queries {
		sql := strings.NewReplacer("{table}", table, "{start}", fmt.Sprint(start), "{end}", fmt.Sprint(end)).Replace(q)
		t.Run(name, func(t *testing.T) {
			if plan := chRows(t, c, "EXPLAIN projections = 1 "+sql); !strings.Contains(plan, LogLabelProjection) {
				t.Errorf("EXPLAIN does not read %s:\n%s", LogLabelProjection, plan)
			}
			with := chRows(t, c, sql)
			// The query ends in its own SETTINGS clause.
			without := chRows(t, c, sql+", optimize_use_projections = 0")
			if with == "" || with != without {
				t.Errorf("values with the projection differ from the table's:\n with: %.300s\n without: %.300s", with, without)
			}
		})
	}

	if err := EnsureLogLabelProjection(ctx, c, db, "otel_logs", LogLabelProjectionOff, true, discardLogger()); err != nil {
		t.Fatalf("EnsureLogLabelProjection off: %v", err)
	}
	if have, err := labelProjections(ctx, c, db, "otel_logs"); err != nil || len(have) != 0 {
		t.Fatalf("projections after turning it off = %v, %v; want none", have, err)
	}
}

// labelValuesQueries reads testdata/label_values.sql: each "-- name: X" line
// names the query on the next line.
func labelValuesQueries(t *testing.T) map[string]string {
	t.Helper()
	b, err := os.ReadFile("testdata/label_values.sql")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	name := ""
	for _, line := range strings.Split(string(b), "\n") {
		switch {
		case strings.HasPrefix(line, "-- name: "):
			name = strings.TrimPrefix(line, "-- name: ")
		case strings.HasPrefix(line, "--"), strings.TrimSpace(line) == "":
		case name != "":
			out[name] = line
			name = ""
		}
	}
	return out
}

// sqlFile reads a testdata statement without its comment lines.
func sqlFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, line := range strings.Split(string(b), "\n") {
		if !strings.HasPrefix(line, "--") {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

func chExec(t *testing.T, c *Client, sql string) {
	t.Helper()
	res, err := c.Query(context.Background(), sql, nil)
	if err == nil && res.Error != nil {
		err = fmt.Errorf("%s", *res.Error)
	}
	if err != nil {
		t.Fatalf("%.120s: %v", sql, err)
	}
}

// chRows runs sql and returns its rows, one per line.
func chRows(t *testing.T, c *Client, sql string) string {
	t.Helper()
	res, err := c.Query(context.Background(), sql, nil)
	if err == nil && res.Error != nil {
		err = fmt.Errorf("%s", *res.Error)
	}
	if err != nil {
		t.Fatalf("%.120s: %v", sql, err)
	}
	rows := make([]string, len(res.Data))
	for i, r := range res.Data {
		rows[i] = fmt.Sprint(r...)
	}
	return strings.Join(rows, "\n")
}
