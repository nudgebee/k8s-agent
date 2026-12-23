package main

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nudgebee/nudgebee-agent/pkg/alerts"
	"github.com/nudgebee/nudgebee-agent/pkg/relay"
)

func TestActionsEndpoint(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		var got []string
		handle := func(_ context.Context, msg []byte, send relay.SendFunc) {
			got = append(got, string(msg))
			_ = send(&relay.Response{Action: "response", StatusCode: http.StatusOK, Data: "ran"})
		}
		// The alert routes sit under "/", as in main.
		mux := http.NewServeMux()
		mux.Handle("/", (&alerts.Forwarder{}).Mux())
		registerActionsEndpoint(mux, enabled, slog.New(slog.DiscardHandler), handle)

		do := func(method, body string) *httptest.ResponseRecorder {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(method, actionsPath, strings.NewReader(body)))
			return rec
		}
		rec := do(http.MethodPost, `{"action_name":"ping"}`)
		if !enabled {
			if rec.Code != http.StatusNotFound || len(got) != 0 {
				t.Errorf("disabled: status %d, actions run %d; want 404 and none", rec.Code, len(got))
			}
			continue
		}
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ran"`) {
			t.Errorf("enabled: %d %s", rec.Code, rec.Body)
		}
		if len(got) != 1 || !strings.Contains(got[0], `"action_name":"ping"`) {
			t.Errorf("enabled: dispatched %v", got)
		}
		if rec := do(http.MethodGet, ""); rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("GET: %d, want 405", rec.Code)
		}
		if rec := do(http.MethodPost, "{"); rec.Code != http.StatusBadRequest {
			t.Errorf("bad JSON: %d, want 400", rec.Code)
		}
		big := `{"action_name":"` + strings.Repeat("x", 1<<20) + `"}`
		if rec := do(http.MethodPost, big); rec.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("body over 1 MiB: %d, want 413", rec.Code)
		}
		if len(got) != 1 {
			t.Errorf("refused requests ran an action: %d dispatched, want 1", len(got))
		}
	}
}
