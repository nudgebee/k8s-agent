package alerts

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nudgebee/nudgebee-agent/pkg/vmalerthealth"
)

// The health watcher's alerts take vmalert's path (FromVMAlert), so the
// episodes name each event: every send of one firing and its resolves carry
// one finding ID, a resolve carries its status in the evidence where the
// collector looks for it, and the startup resolves name no event this runner
// fired but share the fingerprint of the alert a restart leaves open.
func TestVMAlertHealthEventsBuildFindings(t *testing.T) {
	var reloadOK atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/metrics" {
			if reloadOK.Load() {
				_, _ = w.Write([]byte("vmalert_config_last_reload_successful 1\n"))
			} else {
				_, _ = w.Write([]byte("vmalert_config_last_reload_successful 0\n"))
			}
			return
		}
		_, _ = w.Write([]byte(`{"status":"success","data":{"groups":[]}}`))
	}))
	defer srv.Close()

	b := &Builder{AccountID: "acc", Cluster: "c"}
	episodes := newVMAlertEpisodes()
	var polls [][]FindingEnvelope
	lose := false // the forward of this poll's alerts fails after they are named
	now := time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC)
	w := &vmalerthealth.Watcher{
		URL: srv.URL, Namespace: "nb", Name: "nb-vmalert",
		Now: func() time.Time { return now },
		Send: func(body []byte, sentAt time.Time) {
			got, dropped, err := b.FromVMAlert(body, episodes, sentAt)
			if err != nil || dropped != 0 {
				t.Fatalf("FromVMAlert: %v, dropped %d", err, dropped)
			}
			if !lose {
				polls[len(polls)-1] = append(polls[len(polls)-1], got...)
			}
		},
	}
	poll := func() []FindingEnvelope {
		polls = append(polls, nil)
		w.Poll(context.Background())
		now = now.Add(time.Minute)
		return polls[len(polls)-1]
	}
	resolved := func(e FindingEnvelope) bool {
		d := e.Evidence[0].Data
		return strings.Contains(d, `\"status\":\"resolved\"`) || strings.Contains(d, `"status":"resolved"`)
	}
	key := func(e FindingEnvelope) string { return e.Finding.AggregationKey }

	// Startup, with the reload failing: three resolves on three polls, then
	// the firing.
	first := poll()
	if len(first) != 3 || len(poll()) != 3 {
		t.Fatalf("first poll: %d findings, want 3 resolves", len(first))
	}
	third := poll()
	if len(third) != 4 {
		t.Fatalf("third poll: %d findings, want 3 resolves and a firing", len(third))
	}
	startup, fire := first[1], third[3]
	if key(startup) != "VMAlertRulesReloadFailed" || !resolved(startup) || key(fire) != "VMAlertRulesReloadFailed" || resolved(fire) {
		t.Fatalf("first poll order: %s resolved=%v ... %s resolved=%v", key(startup), resolved(startup), key(fire), resolved(fire))
	}
	if startup.Finding.ID == fire.Finding.ID || startup.Finding.Fingerprint != fire.Finding.Fingerprint {
		t.Fatalf("startup resolve %s/%s must name no event of this runner but share the fingerprint of %s/%s",
			startup.Finding.ID, startup.Finding.Fingerprint, fire.Finding.ID, fire.Finding.Fingerprint)
	}
	if fire.Finding.SubjectName != "nb-vmalert" || fire.Finding.SubjectNamespace != "nb" || fire.Finding.Source != "prometheus" {
		t.Fatalf("finding %+v", fire.Finding)
	}

	// Still failing: the same event on every poll.
	for range 3 {
		for _, e := range poll() {
			if key(e) == "VMAlertRulesReloadFailed" && e.Finding.ID != fire.Finding.ID {
				t.Fatalf("firing re-send named %s, want %s", e.Finding.ID, fire.Finding.ID)
			}
		}
	}

	// Recovers: the resolves name the event and say resolved.
	reloadOK.Store(true)
	var resolves int
	for range 4 {
		for _, e := range poll() {
			if key(e) != "VMAlertRulesReloadFailed" {
				continue
			}
			if e.Finding.ID != fire.Finding.ID || !resolved(e) {
				t.Fatalf("after recovery: %s resolved=%v, want the resolve of %s", e.Finding.ID, resolved(e), fire.Finding.ID)
			}
			resolves++
		}
	}
	if resolves != 3 {
		t.Fatalf("%d resolves, want 3", resolves)
	}

	// Fails again: a new event.
	reloadOK.Store(false)
	again := poll()
	if len(again) != 1 || again[0].Finding.ID == fire.Finding.ID || resolved(again[0]) {
		t.Fatalf("second failure: %d findings, id %s (first event %s)", len(again), again[0].Finding.ID, fire.Finding.ID)
	}
	second := again[0].Finding.ID

	// Recovers, but that resolve is lost, and fails again at once: the
	// repeats still close the second event, and the third is a new one.
	reloadOK.Store(true)
	lose = true
	poll()
	lose = false
	reloadOK.Store(false)
	var closedSecond bool
	var third3 string
	for range 3 {
		for _, e := range poll() {
			switch {
			case resolved(e) && e.Finding.ID == second:
				closedSecond = true
			case resolved(e):
				t.Fatalf("resolve named %s, want %s", e.Finding.ID, second)
			default:
				third3 = e.Finding.ID
			}
		}
	}
	if !closedSecond || third3 == "" || third3 == second {
		t.Fatalf("after a lost resolve: closed second=%v, new firing %q (second %s)", closedSecond, third3, second)
	}
}
