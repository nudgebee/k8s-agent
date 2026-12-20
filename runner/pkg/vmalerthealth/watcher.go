// Package vmalerthealth watches the bundled vmalert and reports when alert
// rules are not being evaluated. Without it a broken rule, a refused rule
// file or a vmalert that cannot be reached looks the same as a quiet cluster:
// no alerts.
//
// Every poll reads vmalert's /api/v1/rules and /metrics and raises, through the
// runner's Alertmanager intake, one event per problem:
//
//   - VMAlertUnreachable: vmalert has not answered for 5 minutes.
//   - VMAlertRulesReloadFailed: vmalert refused the rule files on its last
//     reload and still runs the previous ones.
//   - VMAlertRulesFailing: at least one rule has failed every evaluation for
//     10 minutes. One event for all of them, so ClickHouse going down raises
//     one event and not one per rule.
//
// Each event resolves when its problem clears. State is kept in memory, so:
//
//   - The first poll resolves all three events, ending a second before it,
//     so an event a previous runner left open (a restart or upgrade during a
//     problem) is closed. The fingerprint is stable across restarts, and the
//     backend closes the latest open event of a fingerprint that started
//     before the resolve ended; a resolve that matches no event stores
//     nothing. An event this runner fires starts at or after its first poll,
//     so these resolves never close it. A problem still present is raised
//     again once its threshold passes.
//   - A send can be shed or fail without the watcher knowing, so open events
//     are sent again every resendEvery (5m), and a resolve is sent again for
//     resendResolvedFor (15m). The event ID is derived from the fingerprint and
//     startsAt, so a repeat names the same event.
package vmalerthealth

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	unreachableAfter  = 5 * time.Minute
	failingAfter      = 10 * time.Minute
	resendEvery       = 5 * time.Minute
	resendResolvedFor = 15 * time.Minute
	maxListedRules    = 20
	maxErrorChars     = 300
	responseBodyLimit = 16 << 20

	alertUnreachable  = "VMAlertUnreachable"
	alertReloadFailed = "VMAlertRulesReloadFailed"
	alertRulesFailing = "VMAlertRulesFailing"
)

// ruleStatus is one rule as vmalert last evaluated it.
type ruleStatus struct {
	ID, Group, Name, Health, LastError string
}

// Watcher polls one vmalert. URL and Send are required.
type Watcher struct {
	URL  string // vmalert base URL, e.g. http://nudgebee-agent-vmalert.ns.svc:8880
	HTTP *http.Client
	// Send hands an Alertmanager webhook body ({"alerts": [...]}) to the
	// runner's alert intake.
	Send func(body []byte)
	// Namespace and Name are the vmalert Deployment the events are about.
	Namespace, Name string
	Logger          *slog.Logger
	Now             func() time.Time
	// ResendEvery is how often open events and recent resolves are sent
	// again; 0 means resendEvery.
	ResendEvery time.Duration

	mu               sync.Mutex
	unreachableSince time.Time
	failingSince     map[string]time.Time // rule ID -> first failed poll
	open             map[string]openAlert // alertname -> what was sent
	closed           map[string]openAlert // alertname -> resolve to repeat
	lastResend       time.Time
}

type openAlert struct {
	startsAt    string
	endsAt      string // closed only
	summary     string
	description string
}

type alert struct {
	Status      string            `json:"status"`
	StartsAt    string            `json:"startsAt"`
	EndsAt      string            `json:"endsAt,omitempty"`
	Fingerprint string            `json:"fingerprint"`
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

// Poll reads vmalert once and sends the events whose state changed.
func (w *Watcher) Poll(ctx context.Context) {
	now := w.now()
	rules, rulesErr := w.fetchRules(ctx)
	reloadOK, reloadErr := w.fetchReloadOK(ctx)

	w.mu.Lock()
	var firing, resolved []string
	set := func(name string, on bool, summary, description string, since time.Time) {
		o, isOpen := w.open[name]
		switch {
		case on && isOpen:
			// Keep the latest text for the repeats.
			o.summary, o.description = summary, description
			w.open[name] = o
		case on:
			// Start after the last resolve of this name, which may still be
			// repeated: the backend closes by fingerprint any open event that
			// started before a resolve ended. VMAlertRulesFailing starts at a
			// rule's first failure, which can be earlier.
			if c, ok := w.closed[name]; ok {
				if ended, err := time.Parse(time.RFC3339, c.endsAt); err == nil && !since.After(ended) {
					since = ended.Add(time.Second)
				}
			}
			w.open[name] = openAlert{startsAt: since.UTC().Format(time.RFC3339), summary: summary, description: description}
			firing = append(firing, name)
		case isOpen:
			resolved = append(resolved, name)
		}
	}
	var startup []string
	if w.open == nil {
		w.open = map[string]openAlert{}
		w.closed = map[string]openAlert{}
		w.failingSince = map[string]time.Time{}
		w.lastResend = now
		// Close what a previous runner may have left open.
		before := now.Add(-time.Second).UTC().Format(time.RFC3339)
		for _, name := range []string{alertUnreachable, alertReloadFailed, alertRulesFailing} {
			w.closed[name] = openAlert{startsAt: before, endsAt: before, summary: summaries[name],
				description: "The runner started and closes any event an earlier runner left open; it raises the event again if the problem is still there."}
			startup = append(startup, name)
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
	}

	endsAt := now.UTC().Format(time.RFC3339)
	for _, name := range resolved {
		o := w.open[name]
		o.endsAt = endsAt
		w.closed[name] = o
		delete(w.open, name)
	}
	// Repeat what is open, and recent resolves, in case a send was lost.
	var repeatFiring, repeatResolved []string
	every := w.ResendEvery
	if every <= 0 {
		every = resendEvery
	}
	if now.Sub(w.lastResend) >= every {
		w.lastResend = now
		for name := range w.open {
			if !slices.Contains(firing, name) {
				repeatFiring = append(repeatFiring, name)
			}
		}
		for name, o := range w.closed {
			ended, _ := time.Parse(time.RFC3339, o.endsAt)
			switch {
			case now.Sub(ended) > resendResolvedFor:
				delete(w.closed, name)
			case !slices.Contains(resolved, name):
				repeatResolved = append(repeatResolved, name)
			}
		}
		sort.Strings(repeatFiring)
		sort.Strings(repeatResolved)
	}
	body := w.webhook(append(firing, repeatFiring...), append(append(startup, resolved...), repeatResolved...))
	w.mu.Unlock()

	if body != nil {
		w.Send(body)
	}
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

// summaries are the events' summaries; VMAlertRulesFailing's names the count
// when it fires.
var summaries = map[string]string{
	alertUnreachable:  "vmalert has not answered for 5 minutes",
	alertReloadFailed: "vmalert refused the alert rule files",
	alertRulesFailing: "Alert rules are failing in vmalert",
}

// webhook builds the Alertmanager body: firing names are in open, resolved
// ones in closed. Called with mu held.
func (w *Watcher) webhook(firing, resolved []string) []byte {
	if len(firing)+len(resolved) == 0 {
		return nil
	}
	var alerts []alert
	add := func(o openAlert, name, status string) {
		alerts = append(alerts, alert{
			Status:      status,
			StartsAt:    o.startsAt,
			EndsAt:      o.endsAt,
			Fingerprint: w.fingerprint(name),
			Labels: map[string]string{
				"alertname":  name,
				"severity":   severities[name],
				"namespace":  w.Namespace,
				"deployment": w.Name,
			},
			Annotations: map[string]string{"summary": o.summary, "description": o.description},
		})
	}
	for _, name := range firing {
		add(w.open[name], name, "firing")
	}
	for _, name := range resolved {
		add(w.closed[name], name, "resolved")
	}
	body, err := json.Marshal(map[string]any{"alerts": alerts})
	if err != nil {
		return nil
	}
	return body
}

// fingerprint is stable per event and vmalert, so a resolve sent after a
// runner restart still closes the event the earlier runner opened.
func (w *Watcher) fingerprint(name string) string {
	h := sha256.Sum256([]byte("vmalerthealth|" + name + "|" + w.Namespace + "/" + w.Name))
	return hex.EncodeToString(h[:8])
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
