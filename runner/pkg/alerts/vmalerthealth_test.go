package alerts

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nudgebee/nudgebee-agent/pkg/vmalerthealth"
)

// The health watcher's events go through the Alertmanager intake: the
// firing and the resolve must build into findings that name the same event,
// with the resolve carried in the evidence where the collector looks for it.
func TestVMAlertHealthEventsBuildFindings(t *testing.T) {
	down := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path == "/metrics" {
			_, _ = w.Write([]byte("vmalert_config_last_reload_successful 1\n"))
			return
		}
		_, _ = w.Write([]byte(`{"status":"success","data":{"groups":[]}}`))
	}))
	defer srv.Close()

	b := &Builder{AccountID: "acc", Cluster: "c"}
	var envs []FindingEnvelope
	now := time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC)
	w := &vmalerthealth.Watcher{
		URL: srv.URL, Namespace: "nb", Name: "nb-vmalert",
		ResendEvery: time.Hour, // no repeats in this test
		Now:         func() time.Time { return now },
		Send: func(body []byte) {
			got, dropped, err := b.FromAlertManager(body)
			if err != nil || dropped != 0 {
				t.Fatalf("FromAlertManager: %v, dropped %d", err, dropped)
			}
			envs = append(envs, got...)
		},
	}
	w.Poll(context.Background())
	// The first poll resolves all three events, for what a previous runner
	// left open; each builds into a resolve the collector can close by.
	if len(envs) != 3 {
		t.Fatalf("startup: want 3 resolves, got %d findings", len(envs))
	}
	for _, e := range envs {
		if d := e.Evidence[0].Data; !strings.Contains(d, `\"status\":\"resolved\"`) && !strings.Contains(d, `"status":"resolved"`) {
			t.Fatalf("startup finding is not a resolve: %s", d)
		}
	}
	envs = nil
	now = now.Add(5 * time.Minute)
	w.Poll(context.Background())
	down = false
	now = now.Add(time.Minute)
	w.Poll(context.Background())

	if len(envs) != 2 {
		t.Fatalf("want firing + resolve, got %d findings", len(envs))
	}
	fire, res := envs[0].Finding, envs[1].Finding
	if fire.ID != res.ID || fire.Fingerprint != res.Fingerprint {
		t.Fatalf("resolve names another event: %s/%s vs %s/%s", fire.ID, fire.Fingerprint, res.ID, res.Fingerprint)
	}
	if fire.AggregationKey != "VMAlertUnreachable" || fire.SubjectName != "nb-vmalert" || fire.SubjectNamespace != "nb" || fire.Source != "prometheus" {
		t.Fatalf("finding %+v", fire)
	}
	if d := envs[1].Evidence[0].Data; !strings.Contains(d, `\"status\":\"resolved\"`) && !strings.Contains(d, `"status":"resolved"`) {
		t.Fatalf("resolve evidence lacks status resolved: %s", envs[1].Evidence[0].Data)
	}
}
