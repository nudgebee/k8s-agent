package main

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	chclient "github.com/nudgebee/nudgebee-agent/pkg/clickhouse"
	"github.com/nudgebee/nudgebee-agent/pkg/config"
)

// logLabelProjectionTimeout bounds one check. It is its own budget, not the
// heartbeat's: the check runs beside the heartbeat (start), never inside it.
const logLabelProjectionTimeout = 2 * time.Minute

// logLabelProjection keeps the label projection on the logs table in line with
// CLICKHOUSE_LOGS_LABEL_PROJECTION, once per heartbeat (pkg/clickhouse/projection.go).
//
// It is not latched like ensureTraceColumns: the exporter recreates a table
// that was dropped, and an operator can turn the projection off, so every tick
// reads system.projections again. A failure is warned once and then quiet
// until a check succeeds, which is logged; a ClickHouse that stays down would
// otherwise repeat the warning every minute.
type logLabelProjection struct {
	running     atomic.Bool
	failing     atomic.Bool
	valueWarned atomic.Bool
}

var logLabelProjectionKeeper logLabelProjection

// start runs ensure in the background so a slow ClickHouse or a long ALTER
// does not use up the heartbeat's probe budget. A tick that finds the previous
// check still running skips its own.
func (k *logLabelProjection) start(ch *chclient.Client, cfg *config.Config, tablePresent bool, logger *slog.Logger) {
	if !k.running.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer k.running.Store(false)
		k.ensure(context.Background(), ch, cfg, tablePresent, logger)
	}()
}

// ensure runs one check against the admin client. tablePresent is the logs
// health check's answer from the same tick.
func (k *logLabelProjection) ensure(ctx context.Context, ch *chclient.Client, cfg *config.Config, tablePresent bool, logger *slog.Logger) {
	mode, recognized := chclient.ParseLogLabelProjection(cfg.ClickHouseLogsLabelProjection)
	if !recognized && !k.valueWarned.Swap(true) {
		logger.Warn("CLICKHOUSE_LOGS_LABEL_PROJECTION is neither \"true\" nor \"false\"; dropping the log label projection",
			"value", cfg.ClickHouseLogsLabelProjection)
	}
	ctx, cancel := context.WithTimeout(ctx, logLabelProjectionTimeout)
	defer cancel()
	table := cfg.ClickHouseLogsDatabase + "." + cfg.ClickHouseLogsTable
	err := chclient.EnsureLogLabelProjection(ctx, ch, cfg.ClickHouseLogsDatabase, cfg.ClickHouseLogsTable, mode, tablePresent, logger)
	switch {
	case err == nil:
		if k.failing.Swap(false) {
			logger.Info("clickhouse: log label projection check succeeded again", "table", table)
		}
	case !k.failing.Swap(true):
		logger.Warn("clickhouse: log label projection check failed; retrying every heartbeat, quiet until it succeeds",
			"table", table, "err", err)
	}
}
