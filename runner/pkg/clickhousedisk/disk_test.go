package clickhousedisk

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	chclient "github.com/nudgebee/nudgebee-agent/pkg/clickhouse"
)

// fakeCH answers system.disks with one disk of 100 bytes, used fraction `used`,
// or with err.
type fakeCH struct {
	used float64
	err  error
}

func (f *fakeCH) Query(_ context.Context, q string, _ []any) (*chclient.QueryResult, error) {
	if q != disksQuery {
		return nil, errors.New("unexpected query " + q)
	}
	if f.err != nil {
		return nil, f.err
	}
	// ClickHouse quotes UInt64 in JSONCompact.
	return &chclient.QueryResult{Data: [][]any{{"default", fmtNum(100 - f.used*100), "100"}}}, nil
}

func fmtNum(v float64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

type sent struct {
	at     time.Time
	alerts []alert
}

func newChecker(ch *fakeCH) (*Checker, *[]sent) {
	var out []sent
	c := &Checker{
		CH:          ch,
		Namespace:   "nudgebee-agent",
		StatefulSet: "nudgebee-agent-clickhouse-shard0",
		Send: func(body []byte, now time.Time) {
			var a []alert
			if err := json.Unmarshal(body, &a); err != nil {
				panic(err)
			}
			out = append(out, sent{now, a})
		},
	}
	return c, &out
}

func names(s sent) map[string]bool {
	m := map[string]bool{}
	for _, a := range s.alerts {
		m[a.Labels["alertname"]] = true
	}
	return m
}

func TestDiskOverThresholdFiresAfterItsFor(t *testing.T) {
	ch := &fakeCH{used: 0.85}
	c, out := newChecker(ch)
	t0 := time.Date(2026, 12, 15, 13, 0, 0, 0, time.UTC)

	for m := 0; m < 10; m++ {
		c.Check(context.Background(), t0.Add(time.Duration(m)*time.Minute))
	}
	if len(*out) != 0 {
		t.Fatalf("fired before 10 minutes over 80%%: %+v", *out)
	}

	c.Check(context.Background(), t0.Add(10*time.Minute))
	if len(*out) != 1 || !names((*out)[0])["ClickHouseDiskFilling"] || len((*out)[0].alerts) != 1 {
		t.Fatalf("want ClickHouseDiskFilling alone after 10 minutes, got %+v", *out)
	}
	a := (*out)[0].alerts[0]
	want := map[string]string{
		"alertname":   "ClickHouseDiskFilling",
		"severity":    "warning",
		"namespace":   "nudgebee-agent",
		"statefulset": "nudgebee-agent-clickhouse-shard0",
		"disk":        "default",
	}
	for k, v := range want {
		if a.Labels[k] != v {
			t.Errorf("label %s = %q; want %q", k, a.Labels[k], v)
		}
	}
	if a.Annotations["summary"] != "ClickHouse disk default is over 80% full" {
		t.Errorf("summary = %q", a.Annotations["summary"])
	}
	if a.StartsAt != "2026-12-15T13:10:00Z" {
		t.Errorf("startsAt = %s; want when it began firing", a.StartsAt)
	}
	if end, _ := time.Parse(time.RFC3339, a.EndsAt); !end.After((*out)[0].at) {
		t.Errorf("a firing alert's endsAt %s must be ahead of now", a.EndsAt)
	}

	// Still firing: re-sent each check with the same startsAt.
	c.Check(context.Background(), t0.Add(11*time.Minute))
	if got := (*out)[1].alerts[0].StartsAt; got != a.StartsAt {
		t.Errorf("re-sent startsAt = %s; want %s", got, a.StartsAt)
	}
}

func TestOver90FiresBothAfterFiveMinutesForTheCriticalOne(t *testing.T) {
	ch := &fakeCH{used: 0.93}
	c, out := newChecker(ch)
	t0 := time.Date(2026, 12, 15, 13, 0, 0, 0, time.UTC)
	for m := 0; m <= 10; m++ {
		c.Check(context.Background(), t0.Add(time.Duration(m)*time.Minute))
	}
	first := (*out)[0]
	if !first.at.Equal(t0.Add(5*time.Minute)) || !names(first)["ClickHouseDiskAlmostFull"] || names(first)["ClickHouseDiskFilling"] {
		t.Fatalf("want AlmostFull alone at 5 minutes, got %+v", first)
	}
	if a := first.alerts[0]; a.Labels["severity"] != "critical" {
		t.Errorf("severity = %q", a.Labels["severity"])
	}
	last := (*out)[len(*out)-1]
	if !names(last)["ClickHouseDiskAlmostFull"] || !names(last)["ClickHouseDiskFilling"] {
		t.Fatalf("want both at 10 minutes, got %+v", last)
	}
}

func TestAFiringDiskThatFreesUpResolvesAFewTimesThenGoesQuiet(t *testing.T) {
	ch := &fakeCH{used: 0.85}
	c, out := newChecker(ch)
	t0 := time.Date(2026, 12, 15, 13, 0, 0, 0, time.UTC)
	for m := 0; m <= 10; m++ {
		c.Check(context.Background(), t0.Add(time.Duration(m)*time.Minute))
	}
	firing := (*out)[len(*out)-1].alerts[0]

	ch.used = 0.5
	*out = nil
	for m := 11; m <= 16; m++ {
		c.Check(context.Background(), t0.Add(time.Duration(m)*time.Minute))
	}
	if len(*out) != resolveRepeats {
		t.Fatalf("sent %d times after resolving; want %d", len(*out), resolveRepeats)
	}
	for _, s := range *out {
		a := s.alerts[0]
		if a.StartsAt != firing.StartsAt {
			t.Errorf("resolve startsAt = %s; want the firing's %s", a.StartsAt, firing.StartsAt)
		}
		if end, _ := time.Parse(time.RFC3339, a.EndsAt); end.After(s.at) {
			t.Errorf("a resolve's endsAt %s must not be ahead of now %s", a.EndsAt, s.at)
		}
	}
}

func TestADipBelowTheThresholdRestartsTheFor(t *testing.T) {
	ch := &fakeCH{used: 0.85}
	c, out := newChecker(ch)
	t0 := time.Date(2026, 12, 15, 13, 0, 0, 0, time.UTC)
	for m := 0; m < 9; m++ {
		c.Check(context.Background(), t0.Add(time.Duration(m)*time.Minute))
	}
	ch.used = 0.7
	c.Check(context.Background(), t0.Add(9*time.Minute))
	ch.used = 0.85
	for m := 10; m < 19; m++ {
		c.Check(context.Background(), t0.Add(time.Duration(m)*time.Minute))
	}
	if len(*out) != 0 {
		t.Fatalf("fired without 10 minutes over 80%% in a row: %+v", *out)
	}
}

func TestAFailedReadIsNotAResolve(t *testing.T) {
	ch := &fakeCH{used: 0.85}
	c, out := newChecker(ch)
	t0 := time.Date(2026, 12, 15, 13, 0, 0, 0, time.UTC)
	for m := 0; m <= 10; m++ {
		c.Check(context.Background(), t0.Add(time.Duration(m)*time.Minute))
	}
	n := len(*out)

	ch.err = errors.New("connection refused")
	c.Check(context.Background(), t0.Add(11*time.Minute))
	if len(*out) != n {
		t.Fatalf("sent %+v while ClickHouse was unreachable", (*out)[n:])
	}

	ch.err = nil
	c.Check(context.Background(), t0.Add(12*time.Minute))
	if got := (*out)[len(*out)-1].alerts[0]; got.Labels["alertname"] != "ClickHouseDiskFilling" || got.StartsAt != "2026-12-15T13:10:00Z" {
		t.Fatalf("after the outage the same firing goes on, got %+v", got)
	}
}
