package vmalertrules

import (
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// validateCases are rule files and whether vmalert v1.157.0 loads them. Each
// was also run through `vmalert -dryRun` to check the expectation; refuseOnly
// marks one -dryRun passes but Validate refuses on purpose (a recording rule,
// which vmalert itself refuses on start without -remoteWrite.url).
var validateCases = []struct {
	name       string
	file       string
	wantErr    string // "" loads
	refuseOnly bool
}{
	{name: "chart default rule", file: `
groups:
  - name: kubernetes-apps
    rules:
      - alert: ApplicationServerErrors
        expr: |
          sum by (ns) (rate(container_http_requests_total{status=~"5.."}[5m]))
            / sum by (ns) (rate(container_http_requests_total[5m])) > 0.05
        for: 10m
        keep_firing_for: 5m
        labels: {severity: critical}
        annotations:
          summary: "High 5xx rate for {{ $labels.ns }}"
          description: 'Error rate: {{ $value | humanizePercentage }}, {{ printf "%.1f" $value }}x'
          bytes: '{{ $value | humanize1024 }}B'
`},
	{name: "numbers where vmalert reads strings", file: `
groups:
  - name: g
    interval: 1m
    eval_offset: 30s
    rules:
      - alert: A
        expr: up == 0
        for: 1d
        labels: {severity: 1}
`},
	{name: "recording rule", wantErr: "recording rules are not supported", refuseOnly: true, file: `
groups:
  - name: g
    rules:
      - record: job:up:sum
        expr: sum by (job) (up)
`},
	{name: "bad expression", wantErr: "expr", file: `
groups:
  - name: g
    rules:
      - alert: A
        expr: rate(up[5m]
`},
	{name: "prometheus-operator group field", wantErr: "partial_response_strategy", file: `
groups:
  - name: g
    partial_response_strategy: warn
    rules:
      - alert: A
        expr: up == 0
`},
	{name: "unknown rule field", wantErr: "severity", file: `
groups:
  - name: g
    rules:
      - alert: A
        expr: up == 0
        severity: warning
`},
	{name: "alert and record", wantErr: "exactly one of alert or record", file: `
groups:
  - name: g
    rules:
      - alert: A
        record: a
        expr: up == 0
`},
	{name: "neither alert nor record", wantErr: "exactly one of alert or record", file: `
groups:
  - name: g
    rules:
      - expr: up == 0
`},
	{name: "empty expression", wantErr: "expr must be set", file: `
groups:
  - name: g
    rules:
      - alert: A
        expr: ""
`},
	{name: "unclosed template", wantErr: "annotations", file: `
groups:
  - name: g
    rules:
      - alert: A
        expr: up == 0
        annotations: {summary: "{{ $labels.job  }} is {{ if $value }}down"}
`},
	{name: "unknown template function", wantErr: "humanise", file: `
groups:
  - name: g
    rules:
      - alert: A
        expr: up == 0
        annotations: {summary: "{{ humanise $value }}"}
`},
	{name: "bad duration", wantErr: "for", file: `
groups:
  - name: g
    rules:
      - alert: A
        expr: up == 0
        for: 5 minutes
`},
	{name: "group name twice", wantErr: "used twice", file: `
groups:
  - name: g
    rules: [{alert: A, expr: up == 0}]
  - name: g
    rules: [{alert: B, expr: up == 0}]
`},
	{name: "same rule twice", wantErr: "twice", file: `
groups:
  - name: g
    rules:
      - {alert: A, expr: up == 0}
      - {alert: A, expr: up == 0}
`},
	{name: "__name__ label", wantErr: "__name__", file: `
groups:
  - name: g
    rules:
      - alert: A
        expr: up == 0
        labels: {__name__: x}
`},
	{name: "group without name", wantErr: "group name must be set", file: `
groups:
  - rules: [{alert: A, expr: up == 0}]
`},
	{name: "eval_offset without interval", wantErr: "eval_offset", file: `
groups:
  - name: g
    eval_offset: 30s
    rules: [{alert: A, expr: up == 0}]
`},
	{name: "graphite group", wantErr: "only prometheus", refuseOnly: true, file: `
groups:
  - name: g
    type: graphite
    rules: [{alert: A, expr: "sumSeries(a.b)"}]
`},
}

func TestValidate(t *testing.T) {
	for _, tc := range validateCases {
		t.Run(tc.name, func(t *testing.T) {
			var file struct {
				Groups []any `json:"groups"`
			}
			if err := yaml.Unmarshal([]byte(tc.file), &file); err != nil {
				t.Fatal(err)
			}
			err := Validate(file.Groups)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("refused a file vmalert loads: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("want an error naming %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestValidateEmpty(t *testing.T) {
	if err := Validate(nil); err != nil {
		t.Fatalf("no groups: %v", err)
	}
}
