package clickhouse

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// projectionStub answers system.projections reads with names and records every
// statement it is sent.
type projectionStub struct {
	names     []string
	failRead  bool
	failAlter bool
	queries   []string
}

func (s *projectionStub) client(t *testing.T) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		q := string(body)
		s.queries = append(s.queries, q)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(q, "ALTER TABLE"):
			if s.failAlter {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte("Code: 36. DB::Exception: bad projection"))
				return
			}
			w.WriteHeader(http.StatusOK)
		case strings.Contains(q, "system.projections"):
			if s.failRead {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte("Code: 241. DB::Exception: Memory limit exceeded"))
				return
			}
			rows := make([][]any, 0, len(s.names))
			for _, n := range s.names {
				rows = append(rows, []any{n})
			}
			writeRows(w, "name", rows)
		default:
			t.Errorf("unexpected query: %s", q)
			writeRows(w, "x", nil)
		}
	}))
	t.Cleanup(srv.Close)
	return New(Config{Host: strings.TrimPrefix(srv.URL, "http://"), Database: "default"})
}

func (s *projectionStub) alters() []string {
	var out []string
	for _, q := range s.queries {
		if strings.Contains(q, "ALTER TABLE") {
			out = append(out, strings.TrimSuffix(q, " FORMAT JSONCompact"))
		}
	}
	return out
}

func ensure(t *testing.T, s *projectionStub, mode LogLabelProjectionMode, present bool) error {
	t.Helper()
	return EnsureLogLabelProjection(context.Background(), s.client(t), "logs_db", "otel_logs", mode, present, discardLogger())
}

func TestEnsureLogLabelProjection_AddsWhenAbsent(t *testing.T) {
	s := &projectionStub{}
	if err := ensure(t, s, LogLabelProjectionOn, true); err != nil {
		t.Fatalf("err = %v", err)
	}
	read := s.queries[0]
	for _, want := range []string{"system.projections", "database = 'logs_db'", "table = 'otel_logs'", "startsWith(name, 'nb_labels_')"} {
		if !strings.Contains(read, want) {
			t.Errorf("read %q lacks %q", read, want)
		}
	}
	want := "ALTER TABLE `logs_db`.`otel_logs` ADD PROJECTION IF NOT EXISTS nb_labels_v1 (" + LogLabelProjectionBody + ")"
	if got := s.alters(); len(got) != 1 || got[0] != want {
		t.Fatalf("alters = %q, want [%q]", got, want)
	}
}

func TestEnsureLogLabelProjection_NothingWhenPresent(t *testing.T) {
	s := &projectionStub{names: []string{LogLabelProjection}}
	if err := ensure(t, s, LogLabelProjectionOn, true); err != nil {
		t.Fatalf("err = %v", err)
	}
	if got := s.alters(); len(got) != 0 {
		t.Fatalf("alters = %q, want none", got)
	}
}

func TestEnsureLogLabelProjection_ReplacesOtherVersions(t *testing.T) {
	s := &projectionStub{names: []string{"nb_labels_v0", "nb_labels_v1_old"}}
	if err := ensure(t, s, LogLabelProjectionOn, true); err != nil {
		t.Fatalf("err = %v", err)
	}
	got := s.alters()
	want := []string{
		"ADD PROJECTION IF NOT EXISTS nb_labels_v1 (",
		"DROP PROJECTION IF EXISTS `nb_labels_v0`",
		"DROP PROJECTION IF EXISTS `nb_labels_v1_old`",
	}
	if len(got) != len(want) {
		t.Fatalf("alters = %q, want %d statements", got, len(want))
	}
	for i := range want {
		if !strings.Contains(got[i], want[i]) {
			t.Errorf("alter %d = %q, want it to contain %q", i, got[i], want[i])
		}
	}
}

func TestEnsureLogLabelProjection_OffDropsEveryVersion(t *testing.T) {
	s := &projectionStub{names: []string{LogLabelProjection, "nb_labels_v0"}}
	if err := ensure(t, s, LogLabelProjectionOff, true); err != nil {
		t.Fatalf("err = %v", err)
	}
	want := []string{
		"ALTER TABLE `logs_db`.`otel_logs` DROP PROJECTION IF EXISTS `nb_labels_v0`",
		"ALTER TABLE `logs_db`.`otel_logs` DROP PROJECTION IF EXISTS `nb_labels_v1`",
	}
	got := s.alters()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("alters = %q, want %q", got, want)
	}
}

func TestEnsureLogLabelProjection_OffWithNoneIsQuiet(t *testing.T) {
	s := &projectionStub{}
	if err := ensure(t, s, LogLabelProjectionOff, true); err != nil {
		t.Fatalf("err = %v", err)
	}
	if got := s.alters(); len(got) != 0 {
		t.Fatalf("alters = %q, want none", got)
	}
}

func TestEnsureLogLabelProjection_UnmanagedOrAbsentTableSendsNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		mode    LogLabelProjectionMode
		present bool
	}{
		"unmanaged":         {LogLabelProjectionUnmanaged, true},
		"table absent, on":  {LogLabelProjectionOn, false},
		"table absent, off": {LogLabelProjectionOff, false},
		"unmanaged, absent": {LogLabelProjectionUnmanaged, false},
	} {
		t.Run(name, func(t *testing.T) {
			s := &projectionStub{names: []string{LogLabelProjection}}
			if err := ensure(t, s, tc.mode, tc.present); err != nil {
				t.Fatalf("err = %v", err)
			}
			if len(s.queries) != 0 {
				t.Fatalf("queries = %q, want none", s.queries)
			}
		})
	}
}

func TestEnsureLogLabelProjection_NilClient(t *testing.T) {
	if err := EnsureLogLabelProjection(context.Background(), nil, "d", "t", LogLabelProjectionOn, true, discardLogger()); err != nil {
		t.Fatalf("err = %v", err)
	}
}

func TestEnsureLogLabelProjection_Errors(t *testing.T) {
	read := &projectionStub{failRead: true}
	if err := ensure(t, read, LogLabelProjectionOn, true); err == nil || !strings.Contains(err.Error(), "system.projections") {
		t.Errorf("failed read: err = %v, want one naming system.projections", err)
	}
	if got := read.alters(); len(got) != 0 {
		t.Errorf("failed read: alters = %q, want none", got)
	}
	alter := &projectionStub{failAlter: true}
	err := ensure(t, alter, LogLabelProjectionOn, true)
	if err == nil || !strings.Contains(err.Error(), "ADD PROJECTION IF NOT EXISTS nb_labels_v1") || !strings.Contains(err.Error(), "bad projection") {
		t.Errorf("failed ALTER: err = %v, want the statement and ClickHouse's message", err)
	}
}

func TestParseLogLabelProjection(t *testing.T) {
	for v, want := range map[string]struct {
		mode       LogLabelProjectionMode
		recognized bool
	}{
		"":      {LogLabelProjectionUnmanaged, true},
		"  ":    {LogLabelProjectionUnmanaged, true},
		"true":  {LogLabelProjectionOn, true},
		"false": {LogLabelProjectionOff, true},
		"0":     {LogLabelProjectionOff, false},
		"off":   {LogLabelProjectionOff, false},
		"False": {LogLabelProjectionOff, false},
		"TRUE":  {LogLabelProjectionOff, false},
	} {
		mode, ok := ParseLogLabelProjection(v)
		if mode != want.mode || ok != want.recognized {
			t.Errorf("ParseLogLabelProjection(%q) = %v, %v; want %v, %v", v, mode, ok, want.mode, want.recognized)
		}
	}
}

// TestLogLabelProjectionBody_PinnedToName fails when the projection's keys change
// without its name. An install that already has the projection keeps it under
// that name with the old keys: only a new name makes the runner replace it.
// Changing the body: bump LogLabelProjection (nb_labels_v2), set the hash below,
// and update api-server's copy (see projection.go).
func TestLogLabelProjectionBody_PinnedToName(t *testing.T) {
	pinned := map[string]string{
		"nb_labels_v1": "c1ce299773143a79a7b5649920b7c7bf55d1975c344373e3fe2a64b7f75e5052",
	}
	sum := sha256.Sum256([]byte(LogLabelProjectionBody))
	got := hex.EncodeToString(sum[:])
	if pinned[LogLabelProjection] != got {
		t.Fatalf("%s body hashes to %s, pinned %q: a new key list needs a new projection name", LogLabelProjection, got, pinned[LogLabelProjection])
	}
}
