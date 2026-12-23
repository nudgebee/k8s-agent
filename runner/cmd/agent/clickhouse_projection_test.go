package main

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	chclient "github.com/nudgebee/nudgebee-agent/pkg/clickhouse"
	"github.com/nudgebee/nudgebee-agent/pkg/config"
)

// chProjections answers system.projections with the projection present, or
// fails while broken is set.
func chProjections(t *testing.T, broken *atomic.Bool) *chclient.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if broken.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("Code: 159. DB::Exception: Timeout exceeded"))
			return
		}
		_, _ = w.Write([]byte(`{"meta":[{"name":"name","type":"String"}],"data":[["` + chclient.LogLabelProjection + `"]]}`))
	}))
	t.Cleanup(srv.Close)
	return chclient.New(chclient.Config{Host: strings.TrimPrefix(srv.URL, "http://")})
}

func projectionCfg(v string) *config.Config {
	return &config.Config{ClickHouseLogsLabelProjection: v, ClickHouseLogsDatabase: "default", ClickHouseLogsTable: "otel_logs"}
}

// A failing check is warned once, stays quiet while it keeps failing, and its
// recovery is logged.
func TestLogLabelProjection_WarnsOnceAndLogsRecovery(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	var broken atomic.Bool
	broken.Store(true)
	ch := chProjections(t, &broken)
	var k logLabelProjection

	for range 3 {
		k.ensure(context.Background(), ch, projectionCfg("true"), true, logger)
	}
	if n := strings.Count(buf.String(), "log label projection check failed"); n != 1 {
		t.Fatalf("warned %d times over 3 failing ticks, want 1:\n%s", n, buf.String())
	}
	if !strings.Contains(buf.String(), "default.otel_logs") || !strings.Contains(buf.String(), "Timeout exceeded") {
		t.Errorf("warning lacks the table or the error:\n%s", buf.String())
	}

	broken.Store(false)
	k.ensure(context.Background(), ch, projectionCfg("true"), true, logger)
	k.ensure(context.Background(), ch, projectionCfg("true"), true, logger)
	if n := strings.Count(buf.String(), "succeeded again"); n != 1 {
		t.Fatalf("recovery logged %d times, want 1:\n%s", n, buf.String())
	}

	broken.Store(true)
	buf.Reset()
	k.ensure(context.Background(), ch, projectionCfg("true"), true, logger)
	if !strings.Contains(buf.String(), "log label projection check failed") {
		t.Errorf("a failure after a recovery was not warned:\n%s", buf.String())
	}
}

// A value other than true or false turns the projection off, and says so once.
func TestLogLabelProjection_UnrecognizedValueWarnsOnce(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	var broken atomic.Bool
	ch := chProjections(t, &broken)
	var k logLabelProjection

	k.ensure(context.Background(), ch, projectionCfg("off"), true, logger)
	k.ensure(context.Background(), ch, projectionCfg("off"), true, logger)
	if n := strings.Count(buf.String(), "neither \\\"true\\\" nor \\\"false\\\""); n != 1 {
		t.Fatalf("unrecognized value warned %d times, want 1:\n%s", n, buf.String())
	}
	if !strings.Contains(buf.String(), "value=off") {
		t.Errorf("warning does not name the value:\n%s", buf.String())
	}
	if !strings.Contains(buf.String(), "DROP PROJECTION") {
		t.Errorf("\"off\" did not drop the projection:\n%s", buf.String())
	}
}

// start returns at once and runs one check at a time: a tick that finds the
// last check still running does not start another.
func TestLogLabelProjection_StartRunsOneCheckAtATime(t *testing.T) {
	release := make(chan struct{})
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		<-release
		_, _ = w.Write([]byte(`{"meta":[{"name":"name","type":"String"}],"data":[["` + chclient.LogLabelProjection + `"]]}`))
	}))
	t.Cleanup(srv.Close)
	ch := chclient.New(chclient.Config{Host: strings.TrimPrefix(srv.URL, "http://")})
	logger := slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))
	var k logLabelProjection

	k.start(ch, projectionCfg("true"), true, logger)
	k.start(ch, projectionCfg("true"), true, logger)
	for calls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	close(release)
	for k.running.Load() {
		time.Sleep(time.Millisecond)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("two ticks during one check sent %d reads, want 1", n)
	}

	k.start(ch, projectionCfg("true"), true, logger)
	for k.running.Load() {
		time.Sleep(time.Millisecond)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("a tick after the check finished sent %d reads in all, want 2", n)
	}
}
