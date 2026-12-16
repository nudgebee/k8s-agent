package vmalerthealth

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeVMAlert serves /api/v1/rules and /metrics the way vmalert v1.157.0 does.
type fakeVMAlert struct {
	mu       sync.Mutex
	down     bool
	reloadOK bool
	rules    []map[string]any // each: id, name, type, health, lastError, query
}

func (f *fakeVMAlert) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		http.Error(w, "down", http.StatusServiceUnavailable)
		return
	}
	switch r.URL.Path {
	case "/api/v1/rules":
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{
			"groups": []any{map[string]any{"name": "kubernetes-apps", "rules": f.rules}},
		}})
	case "/metrics":
		ok := 0
		if f.reloadOK {
			ok = 1
		}
		_, _ = fmt.Fprintf(w, "vmalert_config_last_reload_total 3\nvmalert_config_last_reload_successful %d\n", ok)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeVMAlert) set(fn func(*fakeVMAlert)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func rule(id, name, health, query string) map[string]any {
	r := map[string]any{"id": id, "name": name, "type": "alerting", "health": health, "query": query}
	if health != "ok" {
		r["lastError"] = "error getting response from http://ch:8123/prometheus: connection refused"
	}
	return r
}

type harness struct {
	t    *testing.T
	vm   *fakeVMAlert
	w    *Watcher
	now  time.Time
	sent []sent
}

// sent is one alert as the forwarder reads it: firing while endsAt is after
// the time it was sent, resolved once it is not.
type sent struct {
	alert
	Status string
}

// newHarness returns a watcher whose startup resolves are already sent and
// repeated, so a test sees only its own alerts.
func newHarness(t *testing.T) *harness {
	h := newBareHarness(t, httptest.NewServer(&fakeVMAlert{reloadOK: true}))
	start := h.now
	for i := range resolveRepeats {
		h.pollAt(start, time.Duration(i-resolveRepeats)*time.Minute)
	}
	h.now, h.sent = start, nil
	h.vm = &fakeVMAlert{reloadOK: true}
	srv := httptest.NewServer(h.vm)
	t.Cleanup(srv.Close)
	h.w.URL = srv.URL
	return h
}

// newBareHarness is a watcher as a runner starts it, on srv.
func newBareHarness(t *testing.T, srv *httptest.Server) *harness {
	t.Cleanup(srv.Close)
	vm, _ := srv.Config.Handler.(*fakeVMAlert)
	h := &harness{t: t, vm: vm, now: time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC)}
	h.w = &Watcher{
		URL:       srv.URL,
		Namespace: "nudgebee-agent",
		Name:      "nudgebee-agent-vmalert",
		Now:       func() time.Time { return h.now },
		Send: func(body []byte, now time.Time) {
			var as []alert
			if err := json.Unmarshal(body, &as); err != nil {
				t.Fatalf("Send got a body that is not a vmalert alert array: %v", err)
			}
			for _, a := range as {
				ends, err := time.Parse(time.RFC3339, a.EndsAt)
				if err != nil {
					t.Fatalf("endsAt %q: %v", a.EndsAt, err)
				}
				status := "resolved"
				if ends.After(now) {
					status = "firing"
				}
				h.sent = append(h.sent, sent{a, status})
			}
		},
	}
	return h
}

// pollAt advances the clock to start+d and polls, returning what was sent.
func (h *harness) pollAt(start time.Time, d time.Duration) []sent {
	h.t.Helper()
	h.now = start.Add(d)
	before := len(h.sent)
	h.w.Poll(context.Background())
	return h.sent[before:]
}

func names(as []sent) []string {
	out := []string{}
	for _, a := range as {
		out = append(out, a.Labels["alertname"]+":"+a.Status)
	}
	return out
}

func expect(t *testing.T, at string, got []sent, want ...string) {
	t.Helper()
	if want == nil {
		want = []string{}
	}
	if !reflect.DeepEqual(names(got), want) {
		t.Fatalf("%s: sent %v, want %v", at, names(got), want)
	}
}

func TestUnreachableFiresAfterFiveMinutesAndResolves(t *testing.T) {
	h := newHarness(t)
	t0 := h.now
	h.vm.set(func(f *fakeVMAlert) { f.down = true })
	expect(t, "first failed poll", h.pollAt(t0, 0))
	expect(t, "4m down", h.pollAt(t0, 4*time.Minute))
	fired := h.pollAt(t0, 5*time.Minute)
	expect(t, "5m down", fired, "VMAlertUnreachable:firing")
	// Sent again on every poll while it fires, as vmalert does.
	again := h.pollAt(t0, 6*time.Minute)
	expect(t, "6m down", again, "VMAlertUnreachable:firing")
	if again[0].StartsAt != fired[0].StartsAt {
		t.Fatalf("repeat starts %s, first send %s", again[0].StartsAt, fired[0].StartsAt)
	}
	h.vm.set(func(f *fakeVMAlert) { f.down = false })
	resolved := h.pollAt(t0, 7*time.Minute)
	expect(t, "back up", resolved, "VMAlertUnreachable:resolved")
	f, r := fired[0], resolved[0]
	if f.StartsAt != r.StartsAt || f.StartsAt != t0.Format(time.RFC3339) || r.EndsAt != t0.Add(7*time.Minute).Format(time.RFC3339) {
		t.Fatalf("fired %s, resolved %s..%s; want startsAt the first failed poll and endsAt the recovery", f.StartsAt, r.StartsAt, r.EndsAt)
	}
	if f.Labels["namespace"] != "nudgebee-agent" || f.Labels["deployment"] != "nudgebee-agent-vmalert" {
		t.Fatalf("subject labels %v", f.Labels)
	}
	// The resolve is repeated, so one lost send does not leave the event open.
	expect(t, "8m", h.pollAt(t0, 8*time.Minute), "VMAlertUnreachable:resolved")
	expect(t, "9m", h.pollAt(t0, 9*time.Minute), "VMAlertUnreachable:resolved")
	expect(t, "10m", h.pollAt(t0, 10*time.Minute))
}

func TestFailingRulesRaiseOneEvent(t *testing.T) {
	h := newHarness(t)
	t0 := h.now
	h.vm.set(func(f *fakeVMAlert) {
		f.rules = []map[string]any{rule("1", "KubeHpaMaxedOut", "err", "a"), rule("2", "KubePodStuckTerminating", "err", "b"), rule("3", "Fine", "ok", "c")}
	})
	expect(t, "first failure", h.pollAt(t0, 0))
	expect(t, "9m", h.pollAt(t0, 9*time.Minute))
	got := h.pollAt(t0, 10*time.Minute)
	expect(t, "10m", got, "VMAlertRulesFailing:firing")
	desc := got[0].Annotations["description"]
	for _, s := range []string{"KubeHpaMaxedOut", "KubePodStuckTerminating", "connection refused"} {
		if !strings.Contains(desc, s) {
			t.Errorf("description lacks %q:\n%s", s, desc)
		}
	}
	if strings.Contains(desc, "Fine") {
		t.Errorf("description lists a healthy rule:\n%s", desc)
	}
	// One rule recovers: the event goes on, listing the rule still failing.
	h.vm.set(func(f *fakeVMAlert) { f.rules[0]["health"] = "ok" })
	got = h.pollAt(t0, 11*time.Minute)
	expect(t, "partial recovery", got, "VMAlertRulesFailing:firing")
	if d := got[0].Annotations["description"]; strings.Contains(d, "KubeHpaMaxedOut") || !strings.Contains(d, "KubePodStuckTerminating") {
		t.Errorf("description after partial recovery:\n%s", d)
	}
	h.vm.set(func(f *fakeVMAlert) { f.rules[1]["health"] = "ok" })
	expect(t, "full recovery", h.pollAt(t0, 12*time.Minute), "VMAlertRulesFailing:resolved")
}

func TestBriefFailureSendsNothing(t *testing.T) {
	h := newHarness(t)
	t0 := h.now
	h.vm.set(func(f *fakeVMAlert) { f.rules = []map[string]any{rule("1", "A", "err", "a")} })
	h.pollAt(t0, 0)
	h.pollAt(t0, 8*time.Minute)
	h.vm.set(func(f *fakeVMAlert) { f.rules[0]["health"] = "ok" })
	h.pollAt(t0, 9*time.Minute)
	// Fails again: the 10 minutes start over.
	h.vm.set(func(f *fakeVMAlert) { f.rules[0]["health"] = "err" })
	h.pollAt(t0, 10*time.Minute)
	h.pollAt(t0, 19*time.Minute)
	if len(h.sent) != 0 {
		t.Fatalf("sent %v for failures shorter than 10m", names(h.sent))
	}
	expect(t, "10m of failure", h.pollAt(t0, 20*time.Minute), "VMAlertRulesFailing:firing")
}

func TestReloadFailureFiresAtOnce(t *testing.T) {
	h := newHarness(t)
	t0 := h.now
	h.vm.set(func(f *fakeVMAlert) { f.reloadOK = false })
	expect(t, "reload failed", h.pollAt(t0, 0), "VMAlertRulesReloadFailed:firing")
	h.vm.set(func(f *fakeVMAlert) { f.reloadOK = true })
	expect(t, "reload ok", h.pollAt(t0, time.Minute), "VMAlertRulesReloadFailed:resolved")
}

// vmalert reports "unknown" for a rule it has not evaluated yet; that is not
// a failure, however long it lasts.
func TestUnknownHealthIsNotFailing(t *testing.T) {
	h := newHarness(t)
	t0 := h.now
	h.vm.set(func(f *fakeVMAlert) {
		f.rules = []map[string]any{{"id": "1", "name": "SlowGroup", "type": "alerting", "health": "unknown", "query": "a"}}
	})
	h.pollAt(t0, 0)
	expect(t, "30m unknown", h.pollAt(t0, 30*time.Minute))
}

// After a vmalert restart or reload a rule reads unknown until its group is
// evaluated. A rule that was failing still counts as failing then, so an
// outage that outlasts the restart keeps its one event; ok clears it.
func TestUnknownAfterFailingKeepsTheEvent(t *testing.T) {
	h := newHarness(t)
	t0 := h.now
	h.vm.set(func(f *fakeVMAlert) { f.rules = []map[string]any{rule("1", "A", "err", "a")} })
	h.pollAt(t0, 0)
	fired := h.pollAt(t0, 10*time.Minute)
	expect(t, "10m of failure", fired, "VMAlertRulesFailing:firing")
	h.vm.set(func(f *fakeVMAlert) { f.rules[0]["health"] = "unknown"; delete(f.rules[0], "lastError") })
	got := h.pollAt(t0, 11*time.Minute)
	expect(t, "unknown after failing", got, "VMAlertRulesFailing:firing")
	if got[0].StartsAt != fired[0].StartsAt {
		t.Fatalf("unknown restarted the event: starts %s, was %s", got[0].StartsAt, fired[0].StartsAt)
	}
	h.vm.set(func(f *fakeVMAlert) { f.rules[0]["health"] = "err" })
	expect(t, "failing again", h.pollAt(t0, 12*time.Minute), "VMAlertRulesFailing:firing")
	h.vm.set(func(f *fakeVMAlert) { f.rules[0]["health"] = "ok" })
	expect(t, "recovery", h.pollAt(t0, 13*time.Minute), "VMAlertRulesFailing:resolved")
}

// No rule can fire while vmalert is unreachable, and no changed rule while it
// refuses its rule files, so those events are critical; failing rules are a
// warning.
func TestSeverities(t *testing.T) {
	h := newHarness(t)
	t0 := h.now
	h.vm.set(func(f *fakeVMAlert) { f.reloadOK = false; f.rules = []map[string]any{rule("1", "A", "err", "a")} })
	h.pollAt(t0, 0)
	h.pollAt(t0, 10*time.Minute) // failing 10m
	h.vm.set(func(f *fakeVMAlert) { f.down = true })
	h.pollAt(t0, 11*time.Minute)
	h.pollAt(t0, 16*time.Minute) // down 5m
	want := map[string]string{"VMAlertRulesReloadFailed": "critical", "VMAlertRulesFailing": "warning", "VMAlertUnreachable": "critical"}
	got := map[string]string{}
	for _, a := range h.sent {
		if a.Status == "firing" {
			got[a.Labels["alertname"]] = a.Labels["severity"]
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("severities %v, want %v", got, want)
	}
}

// A runner restarted during a problem never sees the problem clear, so its
// first polls resolve all three events, ending before anything it fires
// starts. The labels, and so the fingerprint the backend closes by, are those
// the earlier runner fired with. A problem still present fires again after
// the last startup resolve, starting at the first poll.
func TestStartupResolvesWhatAnEarlierRunnerLeftOpen(t *testing.T) {
	before := newHarness(t)
	before.vm.set(func(f *fakeVMAlert) { f.reloadOK = false })
	opened := before.pollAt(before.now, 0)
	expect(t, "earlier runner", opened, "VMAlertRulesReloadFailed:firing")

	// Still failing when the new runner starts.
	h := newBareHarness(t, httptest.NewServer(&fakeVMAlert{reloadOK: false}))
	t0 := h.now.Add(time.Hour)
	all := []string{"VMAlertUnreachable:resolved", "VMAlertRulesReloadFailed:resolved", "VMAlertRulesFailing:resolved"}
	got := h.pollAt(t0, 0)
	expect(t, "first poll", got, all...)
	closed := got[1]
	if !reflect.DeepEqual(closed.Labels, opened[0].Labels) || closed.Annotations["description"] == "" {
		t.Fatalf("startup resolve %+v does not name the earlier runner's alert %v", closed, opened[0].Labels)
	}
	expect(t, "second poll", h.pollAt(t0, time.Minute), all...)
	third := h.pollAt(t0, 2*time.Minute)
	expect(t, "third poll", third, append(all, "VMAlertRulesReloadFailed:firing")...)
	if fired := third[3]; closed.EndsAt >= fired.StartsAt || fired.StartsAt != t0.Format(time.RFC3339) {
		t.Fatalf("firing starts %s; want the first poll %s, after the startup resolve's end %s", fired.StartsAt, t0.Format(time.RFC3339), closed.EndsAt)
	}
	expect(t, "fourth poll", h.pollAt(t0, 3*time.Minute), "VMAlertRulesReloadFailed:firing")
}

// A problem that comes back while its resolve is still being repeated fires
// after the last repeat, so every repeat goes out; a problem that clears
// again in the meantime does not fire at all.
func TestRefireWaitsForTheResolveRepeats(t *testing.T) {
	h := newHarness(t)
	t0 := h.now
	h.vm.set(func(f *fakeVMAlert) { f.reloadOK = false })
	first := h.pollAt(t0, 0)
	h.vm.set(func(f *fakeVMAlert) { f.reloadOK = true })
	expect(t, "recovered", h.pollAt(t0, time.Minute), "VMAlertRulesReloadFailed:resolved")
	h.vm.set(func(f *fakeVMAlert) { f.reloadOK = false })
	expect(t, "failed again", h.pollAt(t0, 2*time.Minute), "VMAlertRulesReloadFailed:resolved")
	again := h.pollAt(t0, 3*time.Minute)
	expect(t, "last repeat", again, "VMAlertRulesReloadFailed:resolved", "VMAlertRulesReloadFailed:firing")
	if again[1].StartsAt != t0.Add(2*time.Minute).Format(time.RFC3339) || again[1].StartsAt == first[0].StartsAt {
		t.Fatalf("held firing starts %s, want when it failed again", again[1].StartsAt)
	}
	expect(t, "still failing", h.pollAt(t0, 4*time.Minute), "VMAlertRulesReloadFailed:firing")

	// Flaps back to ok while held: nothing fires.
	h.vm.set(func(f *fakeVMAlert) { f.reloadOK = true })
	h.pollAt(t0, 5*time.Minute)
	h.vm.set(func(f *fakeVMAlert) { f.reloadOK = false })
	h.pollAt(t0, 6*time.Minute)
	h.vm.set(func(f *fakeVMAlert) { f.reloadOK = true })
	expect(t, "cleared while held", h.pollAt(t0, 7*time.Minute), "VMAlertRulesReloadFailed:resolved")
	expect(t, "after", h.pollAt(t0, 8*time.Minute))
}
