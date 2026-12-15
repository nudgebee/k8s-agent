// Package clickhousedisk alerts on the bundled ClickHouse's disks where no
// Prometheus evaluates the chart's ClickHouseDisk rules.
//
// Logs, traces and metrics share the ClickHouse disk, and their TTLs drop data
// by age, not size, so a busy cluster can fill the volume inside its retention.
// ClickHouse then stops inserting at 95% full. The chart's ClickHouseDiskFilling
// and ClickHouseDiskAlmostFull rules read ClickHouse's own /metrics, which only
// a Prometheus scrapes; on a cluster without one (enablePrometheusStack=false)
// those rules are not rendered, and nothing else watches the disk.
//
// The Checker reads system.disks itself and raises the same two alerts, with the
// same thresholds, names and annotations. It sends them in vmalert's
// Alertmanager v2 shape, so they become Findings, and resolve, on the path
// vmalert's alerts take (alerts.Forwarder.ForwardRuleAlerts). The chart turns it
// on only where the PrometheusRule is not rendered, so a cluster never gets both.
package clickhousedisk

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"time"

	chclient "github.com/nudgebee/nudgebee-agent/pkg/clickhouse"
)

// Querier is the part of the ClickHouse client the Checker uses.
type Querier interface {
	Query(ctx context.Context, query string, values []any) (*chclient.QueryResult, error)
}

// Rule is one alert: it fires once a disk has stayed over Threshold (a used
// fraction) for For, as a Prometheus rule with a `for` does.
type Rule struct {
	Name      string
	Severity  string
	Threshold float64
	For       time.Duration
}

// Rules mirror clickhouse.metrics.prometheusRule.rules in the chart's values.yaml.
var Rules = []Rule{
	{Name: "ClickHouseDiskFilling", Severity: "warning", Threshold: 0.8, For: 10 * time.Minute},
	{Name: "ClickHouseDiskAlmostFull", Severity: "critical", Threshold: 0.9, For: 5 * time.Minute},
}

const description = "ClickHouse stops accepting logs, traces and metrics at 95%. Enlarge the volume or shorten the retention."

// DefaultInterval is how often the disks are read.
const DefaultInterval = time.Minute

// resolveRepeats is how many checks a resolve is sent on, as vmalert repeats
// one for a few evaluations, so one lost send does not leave the event open.
const resolveRepeats = 3

const disksQuery = "SELECT name, free_space, total_space FROM system.disks WHERE total_space > 0"

// Checker reads the disks every Interval and sends what fires or resolves.
type Checker struct {
	CH Querier
	// Namespace and StatefulSet name the ClickHouse the alerts are about.
	Namespace   string
	StatefulSet string
	// Send forwards a JSON array of alerts in Alertmanager v2 shape.
	Send     func(body []byte, now time.Time)
	Interval time.Duration
	Logger   *slog.Logger

	state map[string]*alertState // by rule name + "|" + disk
}

type alertState struct {
	rule         Rule
	disk         disk      // as last read
	pendingSince time.Time // first check over the threshold in this run of checks
	firingSince  time.Time // zero while not firing
	resolvesLeft int       // resolves still to send for the firing that ended
	lastStartsAt time.Time // startsAt of the firing a resolve ends
}

type alert struct {
	StartsAt    string            `json:"startsAt"`
	EndsAt      string            `json:"endsAt"`
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
}

// Run checks at once and then every Interval until ctx ends.
func (c *Checker) Run(ctx context.Context) {
	interval := c.interval()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		c.Check(ctx, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Check reads the disks once and sends the alerts that are firing or have just
// resolved. A failed read changes nothing: silence while ClickHouse is down is
// not a resolve.
//
// The state lives in memory, so a runner that restarts while an alert fires
// does not know it fired. Its first read therefore resolves every alert whose
// disk is under the threshold, once: the collector closes the open event of
// that alert's fingerprint (its labels, which a restart does not change), and
// stores nothing when there is none. A disk that leaves system.disks while
// firing is resolved too.
func (c *Checker) Check(ctx context.Context, now time.Time) {
	disks, err := c.disks(ctx)
	if err != nil {
		c.logger().Warn("clickhouse disk check: read system.disks", "err", err)
		return
	}
	first := c.state == nil
	if first {
		c.state = map[string]*alertState{}
	}
	seen := map[string]bool{}
	// A firing alert says it ends a few checks ahead; vmalert does the same, and
	// the forwarder reads an endsAt in the future as firing.
	endsAt := now.Add(4 * c.interval())
	var out []alert
	for _, d := range disks {
		for _, r := range Rules {
			key := r.Name + "|" + d.name
			seen[key] = true
			s := c.state[key]
			if s == nil {
				s = &alertState{rule: r}
				if first {
					s.resolvesLeft, s.lastStartsAt = 1, now
				}
				c.state[key] = s
			}
			s.disk = d
			if d.used > r.Threshold {
				if s.pendingSince.IsZero() {
					s.pendingSince = now
				}
				if now.Sub(s.pendingSince) < r.For {
					continue
				}
				if s.firingSince.IsZero() {
					s.firingSince = now
				}
				s.resolvesLeft = 0
				out = append(out, c.alert(r, d, s.firingSince, endsAt))
				continue
			}
			s.pendingSince = time.Time{}
			if !s.firingSince.IsZero() {
				s.lastStartsAt, s.firingSince, s.resolvesLeft = s.firingSince, time.Time{}, resolveRepeats
			}
			if s.resolvesLeft > 0 {
				s.resolvesLeft--
				out = append(out, c.alert(r, d, s.lastStartsAt, now))
			}
		}
	}
	for key, s := range c.state {
		if seen[key] {
			continue
		}
		if !s.firingSince.IsZero() {
			s.lastStartsAt, s.firingSince, s.resolvesLeft = s.firingSince, time.Time{}, resolveRepeats
		}
		s.pendingSince = time.Time{}
		if s.resolvesLeft > 0 {
			s.resolvesLeft--
			out = append(out, c.alert(s.rule, s.disk, s.lastStartsAt, now))
			continue
		}
		delete(c.state, key)
	}
	if len(out) == 0 {
		return
	}
	body, err := json.Marshal(out)
	if err != nil {
		c.logger().Warn("clickhouse disk check: encode alerts", "err", err)
		return
	}
	c.Send(body, now)
}

func (c *Checker) alert(r Rule, d disk, startsAt, endsAt time.Time) alert {
	return alert{
		StartsAt: startsAt.UTC().Format(time.RFC3339),
		EndsAt:   endsAt.UTC().Format(time.RFC3339),
		Labels: map[string]string{
			"alertname":   r.Name,
			"severity":    r.Severity,
			"namespace":   c.Namespace,
			"statefulset": c.StatefulSet,
			"disk":        d.name,
		},
		Annotations: map[string]string{
			"summary":     fmt.Sprintf("ClickHouse disk %s is over %d%% full", d.name, int(math.Round(r.Threshold*100))),
			"description": fmt.Sprintf("%s Now %.1f%% full: %s free of %s.", description, d.used*100, gib(d.free), gib(d.total)),
		},
	}
}

type disk struct {
	name        string
	free, total float64
	used        float64
}

func (c *Checker) disks(ctx context.Context) ([]disk, error) {
	res, err := c.CH.Query(ctx, disksQuery, nil)
	if err != nil {
		return nil, err
	}
	if res.Error != nil {
		return nil, fmt.Errorf("%s", *res.Error)
	}
	out := make([]disk, 0, len(res.Data))
	for _, row := range res.Data {
		if len(row) < 3 {
			continue
		}
		name, _ := row[0].(string)
		free, total := num(row[1]), num(row[2])
		if name == "" || math.IsNaN(free) || math.IsNaN(total) || total <= 0 {
			continue
		}
		out = append(out, disk{name: name, free: free, total: total, used: 1 - free/total})
	}
	return out, nil
}

func (c *Checker) interval() time.Duration {
	if c.Interval > 0 {
		return c.Interval
	}
	return DefaultInterval
}

func (c *Checker) logger() *slog.Logger {
	if c.Logger != nil {
		return c.Logger
	}
	return slog.Default()
}

// num reads a JSONCompact number; ClickHouse quotes 64-bit integers.
func num(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case string:
		f, err := strconv.ParseFloat(x, 64)
		if err != nil {
			return math.NaN()
		}
		return f
	}
	return math.NaN()
}

func gib(bytes float64) string {
	return fmt.Sprintf("%.1f GiB", bytes/(1<<30))
}
