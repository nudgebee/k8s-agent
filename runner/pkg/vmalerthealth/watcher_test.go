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
	sent []alert
}

// newHarness returns a watcher that has already sent its startup resolves,
// and repeated them, and never repeats a send, so a test sees only state
// changes.
func newHarness(t *testing.T) *harness {
	h := newBareHarness(t, httptest.NewServer(&fakeVMAlert{reloadOK: true}), 24*time.Hour)
	h.w.Poll(context.Background())
	h.sent = nil
	h.w.closed = map[string]openAlert{} // as if their repeats were over
	h.vm = &fakeVMAlert{reloadOK: true}
	srv := httptest.NewServer(h.vm)
	t.Cleanup(srv.Close)
	h.w.URL = srv.URL
	return h
}

// newBareHarness is a watcher as a runner starts it, on srv.
func newBareHarness(t *testing.T, srv *httptest.Server, resendEvery time.Duration) *harness {
	t.Cleanup(srv.Close)
	vm, _ := srv.Config.Handler.(*fakeVMAlert)
	h := &harness{t: t, vm: vm, now: time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC)}
	h.w = &Watcher{
		URL:         srv.URL,
		Namespace:   "nudgebee-agent",
		Name:        "nudgebee-agent-vmalert",
		ResendEvery: resendEvery,
		Now:         func() time.Time { return h.now },
		Send: func(body []byte) {
			var b struct {
				Alerts []alert `json:"alerts"`
			}
			if err := json.Unmarshal(body, &b); err != nil {
				t.Fatalf("Send got a body Alertmanager intake cannot parse: %v", err)
			}
			h.sent = append(h.sent, b.Alerts...)
		},
	}
	return h
}

// pollAt advances the clock to start+d and polls, returning what was sent.
func (h *harness) pollAt(start time.Time, d time.Duration) []alert {
	h.t.Helper()
	h.now = start.Add(d)
	before := len(h.sent)
	h.w.Poll(context.Background())
	return h.sent[before:]
}

func names(as []alert) []string {
	out := []string{}
	for _, a := range as {
		out = append(out, a.Labels["alertname"]+":"+a.Status)
	}
	return out
}

func TestUnreachableFiresAfterFiveMinutesAndResolves(t *testing.T) {
	h := newHarness(t)
	t0 := h.now
	h.vm.set(func(f *fakeVMAlert) { f.down = true })
	if got := h.pollAt(t0, 0); len(got) != 0 {
		t.Fatalf("first failed poll sent %v", names(got))
	}
	if got := h.pollAt(t0, 4*time.Minute); len(got) != 0 {
		t.Fatalf("4m down sent %v", names(got))
	}
	fired := h.pollAt(t0, 5*time.Minute)
	if want := []string{"VMAlertUnreachable:firing"}; !reflect.DeepEqual(names(fired), want) {
		t.Fatalf("5m down sent %v, want %v", names(fired), want)
	}
	if got := h.pollAt(t0, 6*time.Minute); len(got) != 0 {
		t.Fatalf("still down re-sent %v", names(got))
	}
	h.vm.set(func(f *fakeVMAlert) { f.down = false })
	resolved := h.pollAt(t0, 7*time.Minute)
	if want := []string{"VMAlertUnreachable:resolved"}; !reflect.DeepEqual(names(resolved), want) {
		t.Fatalf("back up sent %v, want %v", names(resolved), want)
	}
	f, r := fired[0], resolved[0]
	if f.Fingerprint != r.Fingerprint || f.StartsAt != r.StartsAt {
		t.Fatalf("resolve names another event: fired %s@%s, resolved %s@%s", f.Fingerprint, f.StartsAt, r.Fingerprint, r.StartsAt)
	}
	if f.StartsAt != t0.Format(time.RFC3339) || r.EndsAt == "" {
		t.Fatalf("startsAt %q (want first failed poll %s), endsAt %q", f.StartsAt, t0.Format(time.RFC3339), r.EndsAt)
	}
	if f.Labels["namespace"] != "nudgebee-agent" || f.Labels["deployment"] != "nudgebee-agent-vmalert" {
		t.Fatalf("subject labels %v", f.Labels)
	}
}

func TestFailingRulesRaiseOneEvent(t *testing.T) {
	h := newHarness(t)
	t0 := h.now
	h.vm.set(func(f *fakeVMAlert) {
		f.rules = []map[string]any{rule("1", "KubeHpaMaxedOut", "err", "a"), rule("2", "KubePodStuckTerminating", "err", "b"), rule("3", "Fine", "ok", "c")}
	})
	if got := h.pollAt(t0, 0); len(got) != 0 {
		t.Fatalf("sent %v on the first failure", names(got))
	}
	if got := h.pollAt(t0, 9*time.Minute); len(got) != 0 {
		t.Fatalf("sent %v before 10m", names(got))
	}
	got := h.pollAt(t0, 10*time.Minute)
	if want := []string{"VMAlertRulesFailing:firing"}; !reflect.DeepEqual(names(got), want) {
		t.Fatalf("sent %v, want %v", names(got), want)
	}
	desc := got[0].Annotations["description"]
	for _, s := range []string{"KubeHpaMaxedOut", "KubePodStuckTerminating", "connection refused"} {
		if !strings.Contains(desc, s) {
			t.Errorf("description lacks %q:\n%s", s, desc)
		}
	}
	if strings.Contains(desc, "Fine") {
		t.Errorf("description lists a healthy rule:\n%s", desc)
	}
	// One rule recovers: the event stays open, nothing is re-sent.
	h.vm.set(func(f *fakeVMAlert) { f.rules[0]["health"] = "ok" })
	if got := h.pollAt(t0, 11*time.Minute); len(got) != 0 {
		t.Fatalf("partial recovery sent %v", names(got))
	}
	h.vm.set(func(f *fakeVMAlert) { f.rules[1]["health"] = "ok" })
	if got := h.pollAt(t0, 12*time.Minute); !reflect.DeepEqual(names(got), []string{"VMAlertRulesFailing:resolved"}) {
		t.Fatalf("full recovery sent %v", names(got))
	}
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
	if got := h.pollAt(t0, 20*time.Minute); len(got) != 1 {
		t.Fatalf("10m of failure sent %v", names(got))
	}
}

func TestReloadFailureFiresAtOnce(t *testing.T) {
	h := newHarness(t)
	t0 := h.now
	h.vm.set(func(f *fakeVMAlert) { f.reloadOK = false })
	if got := h.pollAt(t0, 0); !reflect.DeepEqual(names(got), []string{"VMAlertRulesReloadFailed:firing"}) {
		t.Fatalf("sent %v", names(got))
	}
	h.vm.set(func(f *fakeVMAlert) { f.reloadOK = true })
	if got := h.pollAt(t0, time.Minute); !reflect.DeepEqual(names(got), []string{"VMAlertRulesReloadFailed:resolved"}) {
		t.Fatalf("sent %v", names(got))
	}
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
	if got := h.pollAt(t0, 30*time.Minute); len(got) != 0 {
		t.Fatalf("unknown health sent %v", names(got))
	}
}

// A runner restarted during a problem never sees the problem clear, so its
// first poll resolves all three events, ending before anything it fires
// starts: same fingerprint as what the previous runner opened, and a problem
// still present fires again as a new event.
func TestStartupResolvesWhatAPreviousRunnerLeftOpen(t *testing.T) {
	before := newHarness(t)
	before.vm.set(func(f *fakeVMAlert) { f.reloadOK = false })
	opened := before.pollAt(before.now, 0)
	if !reflect.DeepEqual(names(opened), []string{"VMAlertRulesReloadFailed:firing"}) {
		t.Fatalf("previous runner sent %v", names(opened))
	}

	// Still failing when the new runner starts.
	vm := &fakeVMAlert{reloadOK: false}
	h := newBareHarness(t, httptest.NewServer(vm), 24*time.Hour)
	t0 := h.now.Add(time.Hour)
	got := h.pollAt(t0, 0)
	want := []string{"VMAlertRulesReloadFailed:firing", "VMAlertUnreachable:resolved", "VMAlertRulesReloadFailed:resolved", "VMAlertRulesFailing:resolved"}
	if !reflect.DeepEqual(names(got), want) {
		t.Fatalf("first poll sent %v, want %v", names(got), want)
	}
	fired, closed := got[0], got[2]
	if closed.Fingerprint != opened[0].Fingerprint || closed.Annotations["summary"] == "" || closed.Annotations["description"] == "" {
		t.Fatalf("resolve %+v does not close the event %s", closed, opened[0].Fingerprint)
	}
	if closed.EndsAt >= fired.StartsAt {
		t.Fatalf("startup resolve ends %s, not before the new event starts %s", closed.EndsAt, fired.StartsAt)
	}
	if got := h.pollAt(t0, time.Minute); len(got) != 0 {
		t.Fatalf("second poll sent %v", names(got))
	}
}

// A send can be lost without the watcher knowing, so an open event is sent
// again every ResendEvery, and a resolve for 15 minutes, each naming the same
// event as the first send.
func TestLostSendsAreRepeated(t *testing.T) {
	h := newHarness(t)
	h.w.ResendEvery = 5 * time.Minute
	t0 := h.now
	h.vm.set(func(f *fakeVMAlert) { f.reloadOK = false })
	fired := h.pollAt(t0, 0)
	for _, m := range []time.Duration{1, 2, 3, 4} {
		if got := h.pollAt(t0, m*time.Minute); len(got) != 0 {
			t.Fatalf("%dm: sent %v before the repeat", m, names(got))
		}
	}
	again := h.pollAt(t0, 5*time.Minute)
	if !reflect.DeepEqual(again, fired) {
		t.Fatalf("repeat %+v differs from the first send %+v", again, fired)
	}
	h.vm.set(func(f *fakeVMAlert) { f.reloadOK = true })
	resolved := h.pollAt(t0, 6*time.Minute)
	if !reflect.DeepEqual(names(resolved), []string{"VMAlertRulesReloadFailed:resolved"}) {
		t.Fatalf("recovery sent %v", names(resolved))
	}
	var repeats int
	for m := 7 * time.Minute; m <= 30*time.Minute; m += time.Minute {
		for _, a := range h.pollAt(t0, m) {
			if !reflect.DeepEqual(a, resolved[0]) {
				t.Fatalf("%v: sent %+v, want the resolve again", m, a)
			}
			repeats++
		}
	}
	// Repeats at 10m, 15m and 20m (14m after the resolve); none after 21m.
	if repeats != 3 {
		t.Fatalf("resolve repeated %d times, want 3", repeats)
	}
}

// VMAlertRulesFailing starts at a rule's first failure, which can be before
// the previous event's resolve ended; that resolve is still being repeated,
// so the new event starts after it, or a repeat could close it.
func TestRefireStartsAfterTheLastResolve(t *testing.T) {
	h := newHarness(t)
	t0 := h.now
	h.vm.set(func(f *fakeVMAlert) { f.rules = []map[string]any{rule("1", "A", "err", "a")} })
	h.pollAt(t0, 0)
	h.pollAt(t0, 10*time.Minute) // A fires
	h.vm.set(func(f *fakeVMAlert) { f.rules = append(f.rules, rule("2", "B", "err", "b")) })
	h.pollAt(t0, 12*time.Minute) // B starts failing
	h.vm.set(func(f *fakeVMAlert) { f.rules[0]["health"] = "ok" })
	resolved := h.pollAt(t0, 13*time.Minute) // A recovers; B fails, not yet 10m
	fired := h.pollAt(t0, 22*time.Minute)    // B has failed 10m, since 12m
	if len(resolved) != 1 || len(fired) != 1 {
		t.Fatalf("resolved %v, fired %v", names(resolved), names(fired))
	}
	if fired[0].StartsAt <= resolved[0].EndsAt {
		t.Fatalf("new event starts %s, not after the last resolve ended %s", fired[0].StartsAt, resolved[0].EndsAt)
	}
}

// After a vmalert restart or reload a rule reads unknown until its group is
// evaluated. A rule that was failing still counts as failing then, so an
// outage that outlasts the restart keeps its one event; ok clears it.
func TestUnknownAfterFailingKeepsTheEvent(t *testing.T) {
	h := newHarness(t)
	t0 := h.now
	h.vm.set(func(f *fakeVMAlert) { f.rules = []map[string]any{rule("1", "A", "err", "a")} })
	h.pollAt(t0, 0)
	if got := h.pollAt(t0, 10*time.Minute); !reflect.DeepEqual(names(got), []string{"VMAlertRulesFailing:firing"}) {
		t.Fatalf("10m of failure sent %v", names(got))
	}
	h.vm.set(func(f *fakeVMAlert) { f.rules[0]["health"] = "unknown"; delete(f.rules[0], "lastError") })
	if got := h.pollAt(t0, 11*time.Minute); len(got) != 0 {
		t.Fatalf("unknown after failing sent %v", names(got))
	}
	h.vm.set(func(f *fakeVMAlert) { f.rules[0]["health"] = "err" })
	if got := h.pollAt(t0, 12*time.Minute); len(got) != 0 {
		t.Fatalf("failing again sent %v", names(got))
	}
	h.vm.set(func(f *fakeVMAlert) { f.rules[0]["health"] = "ok" })
	if got := h.pollAt(t0, 13*time.Minute); !reflect.DeepEqual(names(got), []string{"VMAlertRulesFailing:resolved"}) {
		t.Fatalf("recovery sent %v", names(got))
	}
}

// No rule can fire while vmalert is unreachable, and no changed rule while it
// refuses its rule files, so those events are critical; failing rules are a
// warning.
func TestSeverities(t *testing.T) {
	h := newHarness(t)
	t0 := h.now
	h.vm.set(func(f *fakeVMAlert) { f.reloadOK = false; f.rules = []map[string]any{rule("1", "A", "err", "a")} })
	h.pollAt(t0, 0)
	h.vm.set(func(f *fakeVMAlert) { f.down = true })
	h.pollAt(t0, 9*time.Minute)
	h.vm.set(func(f *fakeVMAlert) { f.down = false })
	h.pollAt(t0, 10*time.Minute) // failing 10m; unreachable < 5m, so not fired
	h.vm.set(func(f *fakeVMAlert) { f.down = true })
	h.pollAt(t0, 11*time.Minute)
	h.pollAt(t0, 16*time.Minute)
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
