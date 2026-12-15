package enrichers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nudgebee/nudgebee-agent/pkg/observability/loki"
)

// TestLokiCompat_SendsBasicAuth covers LOKI_USERNAME/LOKI_PASSWORD on the
// compat actions: they build their own request instead of going through
// loki.Client.get, and used to drop the credentials.
func TestLokiCompat_SendsBasicAuth(t *testing.T) {
	var gotUser, gotPass, gotHeader string
	var gotAuth bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUser, gotPass, gotAuth = r.BasicAuth()
		gotHeader = r.Header.Get("X-Scope-OrgID")
		_, _ = w.Write([]byte(`{"status":"success","data":["namespace"]}`))
	}))
	defer srv.Close()

	c := loki.New(srv.URL, &http.Client{Timeout: 5 * time.Second})
	c.Username = "reader"
	c.Password = "s3cret"
	c.ExtraHeaders = http.Header{"X-Scope-OrgID": []string{"tenant-1"}}
	handlers := NewLokiCompat(c).Handlers()

	for _, action := range []string{"query_loki", "query_loki_labels"} {
		gotUser, gotPass, gotHeader, gotAuth = "", "", "", false
		res, err := handlers[action](context.Background(), map[string]any{"query": "query=%7Bjob%3D%22x%22%7D"})
		if err != nil {
			t.Fatalf("%s: %v", action, err)
		}
		if m, _ := res.(map[string]any); m["success"] != true {
			t.Fatalf("%s: reply %v, want success", action, res)
		}
		if !gotAuth || gotUser != "reader" || gotPass != "s3cret" {
			t.Errorf("%s: basic auth = (%q, %q, %v), want (reader, s3cret, true)", action, gotUser, gotPass, gotAuth)
		}
		if gotHeader != "tenant-1" {
			t.Errorf("%s: X-Scope-OrgID = %q, want tenant-1", action, gotHeader)
		}
	}
}

// TestLokiCompat_NoCredentialsNoAuthHeader keeps an unauthenticated Loki
// unauthenticated: a half-configured pair sends nothing, as loki.Client does.
func TestLokiCompat_NoCredentialsNoAuthHeader(t *testing.T) {
	var gotAuth bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _, gotAuth = r.BasicAuth()
		_, _ = w.Write([]byte(`{"status":"success","data":[]}`))
	}))
	defer srv.Close()

	c := loki.New(srv.URL, &http.Client{Timeout: 5 * time.Second})
	c.Username = "reader" // no password
	if _, err := NewLokiCompat(c).Handlers()["query_loki_labels"](context.Background(), map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if gotAuth {
		t.Error("sent Basic-Auth with no password configured")
	}
}

// A failure keeps the reply's {success, data} shape, with success false, and
// carries a failure status. Platform 1.17 and earlier read only the body;
// newer releases read the status.
func TestLokiCompat_FailuresCarryAFailureStatus(t *testing.T) {
	refusing := func(status int, contentType, body string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", contentType)
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()

	cases := []struct {
		name       string
		url        string
		action     string
		params     map[string]any
		wantStatus int
		wantData   any
	}{
		{
			name:       "Loki rejects the query with a text reason",
			url:        refusing(400, "text/plain", "parse error at line 1, col 22: invalid char escape"),
			action:     "query_loki",
			params:     map[string]any{"query": "query=count_over_time%28%7Bjob%3D%22x%22%7D+%7C~+%22%5Cd%22%5B1m%5D%29"},
			wantStatus: http.StatusBadGateway,
			wantData:   "parse error at line 1, col 22: invalid char escape",
		},
		{
			name:       "Loki answers an error status with a JSON body",
			url:        refusing(500, "application/json", `{"status":"error","error":"too many outstanding requests"}`),
			action:     "query_loki_labels",
			params:     map[string]any{},
			wantStatus: http.StatusBadGateway,
			wantData:   map[string]any{"status": "error", "error": "too many outstanding requests"},
		},
		{
			name:       "Loki cannot be reached",
			url:        closed.URL,
			action:     "query_grafana_loki_series",
			params:     map[string]any{},
			wantStatus: http.StatusBadGateway,
		},
		{
			name:       "Loki is not configured",
			url:        "",
			action:     "query_loki",
			params:     map[string]any{"query": "query=x"},
			wantStatus: http.StatusServiceUnavailable,
			wantData:   map[string]any{"error": "loki: not configured"},
		},
		{
			name:       "label values without a label",
			url:        refusing(200, "application/json", `{"status":"success","data":[]}`),
			action:     "query_grafana_loki_label_values",
			params:     map[string]any{},
			wantStatus: http.StatusBadRequest,
			wantData:   map[string]any{"error": "label is required"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := loki.New(tc.url, &http.Client{Timeout: 5 * time.Second})
			resp, err := NewLokiCompat(c).Handlers()[tc.action](context.Background(), tc.params)
			f := failure(t, resp, err)
			if f.Status != tc.wantStatus {
				t.Errorf("status = %d; want %d (%s)", f.Status, tc.wantStatus, f.Message)
			}
			if s, ok := tc.wantData.(string); ok && !strings.Contains(f.Message, s) {
				t.Errorf("log message = %q; want Loki's reason %q in it", f.Message, s)
			}
			if f.Body["success"] != false {
				t.Errorf("success = %v; want false", f.Body["success"])
			}
			if tc.wantData == nil {
				if data, _ := f.Body["data"].(map[string]any); data["error"] == nil {
					t.Errorf("data = %v; want the transport error in data.error", f.Body["data"])
				}
				return
			}
			if !reflect.DeepEqual(f.Body["data"], tc.wantData) {
				t.Errorf("data = %#v; want %#v", f.Body["data"], tc.wantData)
			}
		})
	}
}

// A Loki call that runs out of time is a 504, whether the task's own deadline
// or the HTTP client's timeout fired first.
func TestLokiCompat_TimeoutIs504(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	t.Run("task deadline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		c := loki.New(srv.URL, &http.Client{Timeout: 5 * time.Second})
		resp, err := NewLokiCompat(c).Handlers()["query_loki"](ctx, map[string]any{"query": "query=x"})
		if f := failure(t, resp, err); f.Status != http.StatusGatewayTimeout {
			t.Errorf("status = %d; want 504 (%s)", f.Status, f.Message)
		}
	})
	t.Run("client timeout", func(t *testing.T) {
		c := loki.New(srv.URL, &http.Client{Timeout: 50 * time.Millisecond})
		resp, err := NewLokiCompat(c).Handlers()["query_loki"](context.Background(), map[string]any{"query": "query=x"})
		if f := failure(t, resp, err); f.Status != http.StatusGatewayTimeout {
			t.Errorf("status = %d; want 504 (%s)", f.Status, f.Message)
		}
	})
}
