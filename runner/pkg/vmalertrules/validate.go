package vmalertrules

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"text/template"

	"github.com/VictoriaMetrics/metricsql"
	"sigs.k8s.io/yaml"
)

// Validate refuses a rule file vmalert would refuse. vmalert checks every rule
// file when it loads them, and one bad file fails the whole load: on a reload
// vmalert keeps its old rules, so later rule changes stop applying, and on a
// start it does not start, so no rule is evaluated at all. Nothing else stands
// between a rule and vmalert (a PrometheusRule had the prometheus-operator's
// admission webhook), so the runner checks a file before it writes it.
//
// The checks are those vmalert v1.157.0 runs on load (app/vmalert/config):
// unknown fields, group names, intervals and limits, one of alert or record per
// rule, a MetricsQL expression, durations, duplicate rules, and label and
// annotation templates. It also refuses recording rules, which vmalert refuses
// without -remoteWrite.url (vmalert -dryRun does not check that). groups is the
// `groups:` list of the file.
func Validate(groups []any) error {
	raw, err := yaml.Marshal(map[string]any{"groups": groups})
	if err != nil {
		return fmt.Errorf("vmalertrules: encode: %w", err)
	}
	var file ruleFile
	if err := yaml.UnmarshalStrict(raw, &file); err != nil {
		return fmt.Errorf("vmalertrules: %w", err)
	}
	var errs []error
	names := map[string]bool{}
	for _, g := range file.Groups {
		if err := g.validate(); err != nil {
			errs = append(errs, fmt.Errorf("group %q: %w", g.Name, err))
			continue
		}
		if names[g.Name] {
			errs = append(errs, fmt.Errorf("group name %q is used twice", g.Name))
		}
		names[g.Name] = true
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("vmalertrules: vmalert would refuse the rules: %w", err)
	}
	return nil
}

// scalar is a YAML scalar read as a string, as vmalert reads one: `for: 300`,
// `severity: 1` and `severity: "1"` are all accepted.
type scalar string

func (s *scalar) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		*s = ""
		return nil
	}
	if bytes.HasPrefix(b, []byte(`"`)) {
		var v string
		if err := json.Unmarshal(b, &v); err != nil {
			return err
		}
		*s = scalar(v)
		return nil
	}
	if bytes.HasPrefix(b, []byte("{")) || bytes.HasPrefix(b, []byte("[")) {
		return fmt.Errorf("want a string, got %s", b)
	}
	*s = scalar(string(b))
	return nil
}

// ruleFile, ruleGroup and rule are vmalert's rule file (app/vmalert/config
// Group and Rule). A field vmalert does not know makes UnmarshalStrict fail, as
// it fails vmalert's load.
type ruleFile struct {
	Groups []ruleGroup `json:"groups"`
}

type ruleGroup struct {
	Name            string              `json:"name"`
	Type            string              `json:"type,omitempty"`
	Interval        *scalar             `json:"interval,omitempty"`
	EvalOffset      *scalar             `json:"eval_offset,omitempty"`
	EvalDelay       *scalar             `json:"eval_delay,omitempty"`
	EvalAlignment   *bool               `json:"eval_alignment,omitempty"`
	Limit           *int                `json:"limit,omitempty"`
	Concurrency     int                 `json:"concurrency,omitempty"`
	Labels          map[string]scalar   `json:"labels,omitempty"`
	Params          map[string][]string `json:"params,omitempty"`
	Headers         []string            `json:"headers,omitempty"`
	NotifierHeaders []string            `json:"notifier_headers,omitempty"`
	Debug           bool                `json:"debug,omitempty"`
	Rules           []rule              `json:"rules"`
}

type rule struct {
	Alert              string            `json:"alert,omitempty"`
	Record             string            `json:"record,omitempty"`
	Expr               string            `json:"expr"`
	For                *scalar           `json:"for,omitempty"`
	KeepFiringFor      *scalar           `json:"keep_firing_for,omitempty"`
	Labels             map[string]scalar `json:"labels,omitempty"`
	Annotations        map[string]scalar `json:"annotations,omitempty"`
	Debug              *bool             `json:"debug,omitempty"`
	UpdateEntriesLimit *int              `json:"update_entries_limit,omitempty"`
}

func (g ruleGroup) validate() error {
	if g.Name == "" {
		return errors.New("group name must be set")
	}
	// vmalert evaluates these rules on ClickHouse's Prometheus API.
	if g.Type != "" && g.Type != "prometheus" {
		return fmt.Errorf("type %q is not supported, only prometheus", g.Type)
	}
	interval, err := duration("interval", g.Interval)
	if err != nil {
		return err
	}
	if interval < 0 {
		return errors.New("interval must not be negative")
	}
	offset, err := duration("eval_offset", g.EvalOffset)
	if err != nil {
		return err
	}
	if offset < 0 {
		offset = -offset
	}
	if offset > interval {
		return errors.New("eval_offset must be smaller than interval, and needs interval set")
	}
	if _, err := duration("eval_delay", g.EvalDelay); err != nil {
		return err
	}
	if g.EvalOffset != nil && g.EvalDelay != nil {
		return errors.New("eval_offset cannot be used with eval_delay")
	}
	if g.Limit != nil && *g.Limit < 0 {
		return fmt.Errorf("limit %d must not be negative", *g.Limit)
	}
	if g.Concurrency < 0 {
		return fmt.Errorf("concurrency %d must not be negative", g.Concurrency)
	}
	seen := map[string]bool{}
	for _, r := range g.Rules {
		name := r.Alert
		if name == "" {
			name = r.Record
		}
		if err := r.validate(); err != nil {
			return fmt.Errorf("rule %q: %w", name, err)
		}
		id := r.id()
		if seen[id] {
			return fmt.Errorf("rule %q is in the group twice with the same expression and labels", name)
		}
		seen[id] = true
	}
	return nil
}

func (r rule) validate() error {
	if (r.Alert == "") == (r.Record == "") {
		return errors.New("exactly one of alert or record must be set")
	}
	// vmalert writes what a recording rule computes to -remoteWrite.url,
	// which the chart does not set; with a recording rule in any file it
	// refuses every file, and a restart then crash-loops.
	if r.Record != "" {
		return errors.New("recording rules are not supported: vmalert here has no remote write target to write them to")
	}
	if r.Expr == "" {
		return errors.New("expr must be set")
	}
	if _, err := metricsql.Parse(r.Expr); err != nil {
		return fmt.Errorf("expr: %w", err)
	}
	if _, ok := r.Labels["__name__"]; ok {
		return errors.New("label __name__ is not allowed")
	}
	if _, err := duration("for", r.For); err != nil {
		return err
	}
	if _, err := duration("keep_firing_for", r.KeepFiringFor); err != nil {
		return err
	}
	if err := templates("labels", r.Labels); err != nil {
		return err
	}
	return templates("annotations", r.Annotations)
}

// id is what makes two rules the same rule to vmalert (config.HashRule).
func (r rule) id() string {
	var b strings.Builder
	b.WriteString(r.Expr)
	b.WriteString("\xff" + r.Alert + "\xff" + r.Record)
	keys := make([]string, 0, len(r.Labels))
	for k := range r.Labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		b.WriteString("\xff" + k + "=" + string(r.Labels[k]))
	}
	return b.String()
}

// duration parses a vmalert duration ("5m", "1h30m", "1d"), zero when unset.
func duration(field string, s *scalar) (int64, error) {
	if s == nil || *s == "" {
		return 0, nil
	}
	ms, err := metricsql.DurationValue(string(*s), 0)
	if err != nil {
		return 0, fmt.Errorf("%s %q: %w", field, *s, err)
	}
	return ms, nil
}

// tplHeader declares the variables vmalert gives every label and annotation
// template (notifier.tplHeaders).
const tplHeader = "{{ $value := .Value }}{{ $type := .Type }}{{ $labels := .Labels }}" +
	"{{ $expr := .Expr }}{{ $interval := .Interval }}{{ $externalLabels := .ExternalLabels }}" +
	"{{ $externalURL := .ExternalURL }}{{ $alertID := .AlertID }}{{ $groupID := .GroupID }}" +
	"{{ $activeAt := .ActiveAt }}{{ $for := .For }}{{ $isPartial := .IsPartial }}"

// tplFuncs are the functions vmalert's templates may call (templates.funcs).
// Parsing only checks that a called function exists, so they do nothing here.
var tplFuncs = func() template.FuncMap {
	fm := template.FuncMap{}
	for _, name := range []string{
		"args", "crlfEscape", "externalURL", "first", "formatTime", "htmlEscape", "humanize",
		"humanize1024", "humanizeDuration", "humanizePercentage", "humanizeTimestamp", "jsonEscape", "label",
		"match", "now", "parseDuration", "parseDurationTime", "pathEscape", "pathPrefix", "query",
		"queryEscape", "quotesEscape", "reReplaceAll", "safeHtml", "sortByLabel", "stripDomain",
		"stripPort", "strvalue", "title", "toLower", "toTime", "toUpper", "value",
	} {
		fm[name] = func(...any) any { return nil }
	}
	return fm
}()

// templates parses each value as vmalert does on load: only values holding
// both "{{" and "}}", after the variable header, without executing them.
func templates(field string, values map[string]scalar) error {
	for k, v := range values {
		text := string(v)
		if !strings.Contains(text, "{{") || !strings.Contains(text, "}}") {
			continue
		}
		if _, err := template.New("").Funcs(tplFuncs).Option("missingkey=zero").Parse(tplHeader + text); err != nil {
			return fmt.Errorf("%s %q: %w", field, k, err)
		}
	}
	return nil
}
