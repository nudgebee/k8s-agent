// Package vmalerthealth watches the bundled vmalert and reports when alert
// rules are not being evaluated. Without it a broken rule, a refused rule
// file or a vmalert that cannot be reached looks the same as a quiet cluster:
// no alerts.
//
// Every poll reads vmalert's /api/v1/rules and /metrics and raises one event
// per problem:
//
//   - VMAlertUnreachable: vmalert has not answered for 5 minutes.
//   - VMAlertRulesReloadFailed: vmalert refused the rule files on its last
//     reload and still runs the previous ones.
//   - VMAlertRulesFailing: at least one rule has failed every evaluation for
//     10 minutes. One event for all of them, so ClickHouse going down raises
//     one event and not one per rule.
//
// The alerts go out in vmalert's own Alertmanager v2 shape, on the path
// vmalert's alerts take (alerts.Forwarder.ForwardRuleAlerts), so the runner's
// vmalert episodes give each event one finding ID from firing to resolve. As
// vmalert does, a firing alert is sent on every poll with endsAt a few polls
// ahead, and a resolve, endsAt now, on resolveRepeats polls, so a lost send is
// repaired by the next one. A problem that comes back while its resolve is
// being repeated fires after the last repeat, up to resolveRepeats polls late.
//
// State is kept in memory, so the first poll also resolves all three events,
// ending a second before it: that closes an event an earlier runner left open
// (a restart or upgrade during a problem). The resolve names no event this
// runner knows, so the backend closes the open event of the alert's
// fingerprint (its labels, which a restart does not change) that started
// before the resolve ended; everything this runner fires starts at or after
// its first poll. A problem still present is raised again once its threshold
// passes.
package vmalerthealth

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	unreachableAfter  = 5 * time.Minute
	failingAfter      = 10 * time.Minute
	maxListedRules    = 20
	maxErrorChars     = 300
	responseBodyLimit = 16 << 20

	// firingLead is how far ahead a firing alert's endsAt is, as vmalert puts
	// it a few evaluations ahead; the forwarder reads a future endsAt as firing.
	firingLead = 4 * time.Minute
	// resolveRepeats is how many polls a resolve is sent on.
	resolveRepeats = 3

	alertUnreachable  = "VMAlertUnreachable"
	alertReloadFailed = "VMAlertRulesReloadFailed"
	alertRulesFailing = "VMAlertRulesFailing"
)

// alertNames is the order alerts go out in.
var alertNames = []string{alertUnreachable, alertReloadFailed, alertRulesFailing}

const startupDescription = "The runner started and closes any event an earlier runner left open; it raises the event again if the problem is still there."

// ruleStatus is one rule as vmalert last evaluated it.
type ruleStatus struct {
	ID, Group, Name, Health, LastError string
}

// Watcher polls one vmalert. URL and Send are required.
type Watcher struct {
	URL  string // vmalert base URL, e.g. http://nudgebee-agent-vmalert.ns.svc:8880
	HTTP *http.Client
	// Send forwards a JSON array of alerts in vmalert's Alertmanager v2 shape,
	// as alerts.Forwarder.ForwardRuleAlerts takes it; now is when they were
	// made, against which endsAt tells firing from resolved.
	Send func(body []byte, now time.Time)
	// Namespace and Name are the vmalert Deployment the events are about.
	Namespace, Name string
	Logger          *slog.Logger
	Now             func() time.Time

	mu               sync.Mutex
	started          bool
	unreachableSince time.Time
	failingSince     map[string]time.Time // rule ID -> first failed poll
	events           map[string]*event    // alertname -> what is being sent
}

// event is one alert being sent: firing, or a resolve still to repeat.
type event struct {
	firing       bool
	startsAt     time.Time
	endsAt       time.Time // resolves only
	resolvesLeft int
	summary      string
	description  string
	// next is a firing held until this resolve's repeats are sent.
	next *event
}

type alert struct {
	StartsAt    string            `json:"startsAt"`
	EndsAt      string            `json:"endsAt"`
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
}

// Run polls every interval until ctx is done.
func (w *Watcher) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		w.Poll(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Poll reads vmalert once and sends the alerts that are firing or resolving.
func (w *Watcher) Poll(ctx context.Context) {
	now := w.now()
	rules, rulesErr := w.fetchRules(ctx)
	reloadOK, reloadErr := w.fetchReloadOK(ctx)

	w.mu.Lock()
	if !w.started {
		w.started = true
		w.failingSince = map[string]time.Time{}
		w.events = map[string]*event{}
		// Close what an earlier runner may have left open.
		before := now.Add(-time.Second)
		for _, name := range alertNames {
			w.events[name] = &event{startsAt: before, endsAt: before, resolvesLeft: resolveRepeats,
				summary: summaries[name], description: startupDescription}
		}
	}
	// A problem that comes back while its resolve is still being repeated
	// fires only after the last repeat: the episodes would name a repeat
	// read after the new firing as that firing's resolve, so stopping the
	// repeats instead would leave the old event open whenever its first
	// resolve was lost. The hold is at most resolveRepeats polls.
	set := func(name string, on bool, summary, description string, since time.Time) {
		e := w.events[name]
		switch {
		case on && e != nil && e.firing:
			e.summary, e.description = summary, description
		case on && e != nil:
			if e.next == nil {
				e.next = &event{firing: true, startsAt: since}
			}
			e.next.summary, e.next.description = summary, description
		case on:
			w.events[name] = &event{firing: true, startsAt: since, summary: summary, description: description}
		case e != nil && e.firing:
			e.firing, e.endsAt, e.resolvesLeft = false, now, resolveRepeats
		case e != nil:
			e.next = nil
		}
	}

	if rulesErr != nil {
		if w.unreachableSince.IsZero() {
			w.unreachableSince = now
		}
		w.logger().Debug("vmalert unreachable", "err", rulesErr)
		set(alertUnreachable, now.Sub(w.unreachableSince) >= unreachableAfter,
			summaries[alertUnreachable],
			fmt.Sprintf("The runner could not read %s/api/v1/rules: %v. No alert rule is being evaluated while vmalert is down.", w.URL, rulesErr),
			w.unreachableSince)
	} else {
		w.unreachableSince = time.Time{}
		set(alertUnreachable, false, "", "", now)
		w.trackFailing(rules, now, set)
	}

	if reloadErr == nil {
		set(alertReloadFailed, !reloadOK,
			summaries[alertReloadFailed],
			"vmalert's last reload of the rule files failed, so it still evaluates the rules it loaded before. A rule added or changed since then is not in effect. vmalert's log names the file and the error.",
			now)
	} else if rulesErr == nil {
		// vmalert answers but its reload metric can't be read (missing, or
		// with labels this check does not match): no reload failure can be
		// raised until it can.
		w.logger().Debug("vmalert reload check skipped", "err", reloadErr)
	}

	// Resolves go out before firings, so a held firing that starts on its
	// resolve's last repeat is read after it.
	var out []alert
	for _, name := range alertNames {
		e := w.events[name]
		if e == nil || e.firing {
			continue
		}
		out = append(out, w.alert(name, e, e.endsAt))
		if e.resolvesLeft--; e.resolvesLeft == 0 {
			if e.next != nil {
				w.events[name] = e.next
			} else {
				delete(w.events, name)
			}
		}
	}
	for _, name := range alertNames {
		if e := w.events[name]; e != nil && e.firing {
			out = append(out, w.alert(name, e, now.Add(firingLead)))
		}
	}
	w.mu.Unlock()

	if len(out) == 0 {
		return
	}
	body, err := json.Marshal(out)
	if err != nil {
		w.logger().Warn("vmalert health: encode alerts", "err", err)
		return
	}
	w.Send(body, now)
}

// trackFailing raises one event while any rule has failed for failingAfter.
func (w *Watcher) trackFailing(rules []ruleStatus, now time.Time, set func(string, bool, string, string, time.Time)) {
	seen := map[string]bool{}
	var failing []ruleStatus
	var since time.Time
	for _, r := range rules {
		key := r.ID
		// vmalert's health is ok, err or unknown; unknown is a rule not
		// evaluated yet, as in a group whose interval exceeds failingAfter.
		// A rule that was failing and reads unknown has not been evaluated
		// since vmalert restarted or reloaded: it still counts as failing,
		// so an outage that outlasts the restart keeps its one event. Only
		// ok, or the rule leaving the response, clears it.
		first, ok := w.failingSince[key]
		switch {
		case r.Health == "err":
		case r.Health == "unknown" && ok:
			if r.LastError == "" {
				r.LastError = "not evaluated since vmalert restarted or reloaded its rules; failing before that"
			}
		default:
			continue
		}
		seen[key] = true
		if !ok {
			first = now
			w.failingSince[key] = now
		}
		if now.Sub(first) >= failingAfter {
			failing = append(failing, r)
			if since.IsZero() || first.Before(since) {
				since = first
			}
		}
	}
	for key := range w.failingSince {
		if !seen[key] {
			delete(w.failingSince, key)
		}
	}
	if len(failing) == 0 {
		set(alertRulesFailing, false, "", "", now)
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d alert rule(s) have failed every evaluation for at least 10 minutes, so they cannot fire:\n", len(failing))
	for i, r := range failing {
		if i == maxListedRules {
			fmt.Fprintf(&b, "- and %d more\n", len(failing)-i)
			break
		}
		fmt.Fprintf(&b, "- %s/%s: %s\n", r.Group, r.Name, truncate(r.LastError, maxErrorChars))
	}
	set(alertRulesFailing, true,
		fmt.Sprintf("%d alert rule(s) are failing in vmalert", len(failing)),
		strings.TrimSuffix(b.String(), "\n"), since)
}

// severities: while vmalert is unreachable or refuses its rule files, no
// alert rule (or no changed one) can fire, so those are critical; failing
// rules are a warning.
var severities = map[string]string{
	alertUnreachable:  "critical",
	alertReloadFailed: "critical",
	alertRulesFailing: "warning",
}

// summaries are the events' summaries, also sent with the startup resolve;
// VMAlertRulesFailing's names the count when it fires.
var summaries = map[string]string{
	alertUnreachable:  "vmalert has not answered for 5 minutes",
	alertReloadFailed: "vmalert refused the alert rule files",
	alertRulesFailing: "Alert rules are failing in vmalert",
}

func (w *Watcher) alert(name string, e *event, endsAt time.Time) alert {
	return alert{
		StartsAt: e.startsAt.UTC().Format(time.RFC3339),
		EndsAt:   endsAt.UTC().Format(time.RFC3339),
		Labels: map[string]string{
			"alertname":  name,
			"severity":   severities[name],
			"namespace":  w.Namespace,
			"deployment": w.Name,
		},
		Annotations: map[string]string{"summary": e.summary, "description": e.description},
	}
}

func (w *Watcher) fetchRules(ctx context.Context) ([]ruleStatus, error) {
	raw, err := w.get(ctx, "/api/v1/rules")
	if err != nil {
		return nil, err
	}
	var resp struct {
		Status string `json:"status"`
		Data   struct {
			Groups []struct {
				Name  string `json:"name"`
				Rules []struct {
					ID        string `json:"id"`
					Name      string `json:"name"`
					Health    string `json:"health"`
					LastError string `json:"lastError"`
				} `json:"rules"`
			} `json:"groups"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("parse /api/v1/rules: %w", err)
	}
	if resp.Status != "success" {
		return nil, fmt.Errorf("/api/v1/rules status %q", resp.Status)
	}
	rules := []ruleStatus{}
	for _, g := range resp.Data.Groups {
		for _, r := range g.Rules {
			id := r.ID
			if id == "" {
				id = g.Name + "/" + r.Name
			}
			rules = append(rules, ruleStatus{ID: id, Group: g.Name, Name: r.Name, Health: r.Health, LastError: r.LastError})
		}
	}
	return rules, nil
}

// fetchReloadOK reads vmalert_config_last_reload_successful from /metrics.
func (w *Watcher) fetchReloadOK(ctx context.Context) (bool, error) {
	raw, err := w.get(ctx, "/metrics")
	if err != nil {
		return false, err
	}
	sc := bufio.NewScanner(strings.NewReader(string(raw)))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		v, ok := strings.CutPrefix(sc.Text(), "vmalert_config_last_reload_successful ")
		if !ok {
			continue
		}
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return false, fmt.Errorf("parse reload metric: %w", err)
		}
		return f == 1, nil
	}
	return false, fmt.Errorf("vmalert_config_last_reload_successful not in /metrics")
}

func (w *Watcher) get(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(w.URL, "/")+path, nil)
	if err != nil {
		return nil, err
	}
	client := w.HTTP
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, responseBodyLimit))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: HTTP %d", path, resp.StatusCode)
	}
	return body, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func (w *Watcher) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

func (w *Watcher) logger() *slog.Logger {
	if w.Logger != nil {
		return w.Logger
	}
	return slog.Default()
}
