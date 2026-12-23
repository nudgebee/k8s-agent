package clickhouse

// The label projection on the OTel logs table.
//
// The Logs page lists the values of a label (every namespace, every pod) for its
// pickers, and api-server checks the labels a generated query names against the
// same lists. The exporter's otel_logs keeps those labels only in its
// ResourceAttributes and LogAttributes maps and sorts by service and time, so
// each listing reads every log line in the window: seconds per day of logs,
// and a timeout over a week.
//
// nb_labels_v1 is an aggregate projection holding one row per hour and label
// combination with its count. ClickHouse fills it as rows are inserted and
// reads it instead of the table for a query it can answer, so a listing reads
// thousands of rows instead of millions. The key list is what api-server's
// label-values SQL selects and filters on: raw map lookups only, because the
// planner never matches a key that is an expression over them (a stored
// multiIf for the workload, for instance), and an hour bucket, because it
// matches only an hour-rounded time window. The SQL also turns off
// query_plan_direct_read_from_text_index: on the table collectors since v0.156
// create, ClickHouse otherwise answers a condition on the attribute maps from
// their text index and then never gives the query to the projection.
//
// api-server keeps a copy of LogLabelProjectionBody
// (api-server/services/observability/providers/otel_clickhouse/testdata/label_projection.sql
// in nudgebee-enterprise) and tests that its SQL uses it; TestLogLabelProjection_Planner_CH
// here runs that SQL (testdata/label_values.sql) against the chart's ClickHouse image.
//
// Changing the projection means a new name: an install keeps a projection with
// the old key list under the old name forever otherwise, because the runner
// checks for the name, not the keys. TestLogLabelProjectionBody_PinnedToName
// fails when the body changes without the name. The runner drops any other
// nb_labels_* projection it finds, so a new version replaces the old one when
// the agent is upgraded.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
)

// LogLabelProjection names the projection; see the package comment above.
const LogLabelProjection = "nb_labels_v1"

// logLabelProjectionPrefix marks the projections this runner owns, of any version.
const logLabelProjectionPrefix = "nb_labels_"

// logLabelProjectionKeys are the projection's GROUP BY keys, in order.
var logLabelProjectionKeys = []string{
	"toStartOfHour(Timestamp)",
	"ResourceAttributes['k8s.namespace.name']",
	"ResourceAttributes['k8s.deployment.name']",
	"ResourceAttributes['k8s.statefulset.name']",
	"ResourceAttributes['k8s.daemonset.name']",
	"ResourceAttributes['k8s.cronjob.name']",
	"ResourceAttributes['k8s.job.name']",
	"ResourceAttributes['k8s.pod.name']",
	"ResourceAttributes['k8s.container.name']",
	"ResourceAttributes['k8s.node.name']",
	"LogAttributes['log.iostream']",
	"LogAttributes['log.file.path']",
}

// LogLabelProjectionBody is the projection's query, as ADD PROJECTION takes it.
var LogLabelProjectionBody = "SELECT " + strings.Join(logLabelProjectionKeys, ", ") +
	", count() GROUP BY " + strings.Join(logLabelProjectionKeys, ", ")

// LogLabelProjectionMode is what CLICKHOUSE_LOGS_LABEL_PROJECTION asks for.
type LogLabelProjectionMode int

const (
	// LogLabelProjectionUnmanaged: the variable is unset or empty, and the
	// runner leaves the table alone. The chart sets it only for the ClickHouse
	// it bundles.
	LogLabelProjectionUnmanaged LogLabelProjectionMode = iota
	// LogLabelProjectionOn: keep the projection.
	LogLabelProjectionOn
	// LogLabelProjectionOff: drop it.
	LogLabelProjectionOff
)

// ParseLogLabelProjection reads CLICKHOUSE_LOGS_LABEL_PROJECTION. Only "true"
// keeps the projection. Any other value turns it off, and recognized is false
// unless that value is "false": the variable is the switch an operator reaches
// for when inserts fail, so a "0", "off" or "False" must not leave the
// projection on in silence. The caller warns about an unrecognized value.
func ParseLogLabelProjection(v string) (mode LogLabelProjectionMode, recognized bool) {
	switch strings.TrimSpace(v) {
	case "":
		return LogLabelProjectionUnmanaged, true
	case "true":
		return LogLabelProjectionOn, true
	case "false":
		return LogLabelProjectionOff, true
	default:
		return LogLabelProjectionOff, false
	}
}

// EnsureLogLabelProjection brings database.table's nb_labels_* projections in
// line with mode: with LogLabelProjectionOn, LogLabelProjection present and no
// other version; with LogLabelProjectionOff, none. It reads system.projections
// and issues DDL only where that disagrees, so it is cheap to call on every
// heartbeat, which is what repairs a table the exporter created or recreated
// since the last one.
//
// ADD PROJECTION is metadata only: parts written from then on carry the
// projection, older ones are read as before. DROP PROJECTION removes it from
// every part. Each statement that runs is logged at info.
//
// The caller passes whether the table exists (the logs health check has just
// read it); when it does not, nothing is read or changed.
func EnsureLogLabelProjection(ctx context.Context, c *Client, database, table string, mode LogLabelProjectionMode, tablePresent bool, logger *slog.Logger) error {
	if c == nil || mode == LogLabelProjectionUnmanaged || !tablePresent {
		return nil
	}
	have, err := labelProjections(ctx, c, database, table)
	if err != nil {
		return fmt.Errorf("read system.projections: %w", err)
	}
	var stmts []string
	if mode == LogLabelProjectionOn && !have[LogLabelProjection] {
		stmts = append(stmts, fmt.Sprintf("ADD PROJECTION IF NOT EXISTS %s (%s)", LogLabelProjection, LogLabelProjectionBody))
	}
	var drop []string
	for name := range have {
		if mode == LogLabelProjectionOff || name != LogLabelProjection {
			drop = append(drop, name)
		}
	}
	sort.Strings(drop)
	for _, name := range drop {
		stmts = append(stmts, "DROP PROJECTION IF EXISTS "+quoteIdent(name))
	}
	for _, stmt := range stmts {
		full := fmt.Sprintf("ALTER TABLE %s.%s %s", quoteIdent(database), quoteIdent(table), stmt)
		res, err := c.Query(ctx, full, nil)
		if err == nil && res.Error != nil {
			err = errors.New(*res.Error)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", strings.SplitN(stmt, " (", 2)[0], err)
		}
		logger.Info("clickhouse: log label projection changed", "table", database+"."+table, "statement", strings.SplitN(stmt, " (", 2)[0])
	}
	return nil
}

// labelProjections returns the names of database.table's nb_labels_* projections.
func labelProjections(ctx context.Context, c *Client, database, table string) (map[string]bool, error) {
	q := fmt.Sprintf(
		"SELECT name FROM system.projections WHERE database = '%s' AND table = '%s' AND startsWith(name, '%s')",
		escapeLiteral(database), escapeLiteral(table), logLabelProjectionPrefix,
	)
	res, err := c.Query(ctx, q, nil)
	if err != nil {
		return nil, err
	}
	if res.Error != nil {
		return nil, errors.New(*res.Error)
	}
	out := make(map[string]bool, len(res.Data))
	for _, row := range res.Data {
		if len(row) == 0 {
			continue
		}
		if name, ok := row[0].(string); ok && name != "" {
			out[name] = true
		}
	}
	return out, nil
}
