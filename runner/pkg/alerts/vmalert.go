package alerts

// Intake for vmalert, which evaluates alert rules on clusters that keep their
// metrics in ClickHouse instead of Prometheus. vmalert posts to an
// Alertmanager's v2 API: a JSON array of alerts carrying labels, annotations,
// startsAt, endsAt and generatorURL, with no fingerprint and no status. This
// file fills in the two missing fields and decides which event each alert
// belongs to; the Finding itself is built by alertToFinding, as for /api/alerts.

import (
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/common/model"
)

// vmalertEpisodeIdle is how long a firing alert may go unsent before its next
// firing opens a new event. vmalert re-sends a firing alert on every
// evaluation and sends nothing while its datasource is down, so a gap shorter
// than this is an outage or a vmalert restart, not a new occurrence.
const vmalertEpisodeIdle = time.Hour

// vmalertEpisodeMemory is how long an episode's ID is kept after its alert was
// last sent. It outlasts vmalertEpisodeIdle so that a firing after the idle
// limit can still be told apart from the event it follows (see findingID).
const vmalertEpisodeMemory = 24 * time.Hour

// vmalertEpisodes remembers, per alert fingerprint, the finding ID of the
// event its current firing was reported under.
//
// vmalert sets startsAt when an alert starts firing, so after a vmalert
// restart a still-firing alert comes back with a new startsAt. Hashing
// startsAt into the ID, as alertFindingID does for Alertmanager, would then
// open a second event while the first stayed open. Reusing the ID of the open
// firing keeps one event per occurrence across vmalert restarts. A restart of
// the runner itself loses this memory; vmalert keeps startsAt while it runs,
// so only a restart of both at once opens a second event.
type vmalertEpisodes struct {
	mu        sync.Mutex
	open      map[string]vmalertEpisode
	lastSwept time.Time
}

type vmalertEpisode struct {
	id       string
	lastSeen time.Time
	resolved bool
}

func newVMAlertEpisodes() *vmalertEpisodes {
	return &vmalertEpisodes{open: map[string]vmalertEpisode{}}
}

// findingID returns the finding ID for one alert, whose Fingerprint and Status
// are already set.
//
//   - A firing alert reuses the ID of the fingerprint's open firing, unless that
//     firing resolved or went unsent for vmalertEpisodeIdle; otherwise it starts
//     a new one, named by a UUIDv5 of (account, fingerprint, startsAt), so a
//     restarted runner names a still-firing alert's event the same way.
//   - A firing unsent past the idle limit that comes back with the same
//     startsAt keeps its ID: vmalert kept the alert in memory (its datasource
//     was down, say), so it is the same occurrence, and the event it opened is
//     still open. A new ID there would open a second event and leave the first
//     open for good, since every later resolve would name the new one.
//   - A firing after a resolve never reuses the resolved event's ID: the
//     backend never reopens a closed event, so a firing named after one would
//     go unseen. When its hash equals the old ID a random ID is used instead.
//     A random ID is also used when startsAt is missing, as alertFindingID does.
//   - A resolved alert reuses the ID of the firing it ends, so the resolve names
//     that event; vmalert repeats the resolve for several minutes, and every
//     repeat names the same event. A resolve with no remembered firing (the
//     runner restarted) gets the hashed ID; when that names no event the
//     collector closes the fingerprint's open event instead.
//
// Episodes are updated before the Finding is forwarded, and two requests from
// vmalert may be handled out of order. vmalert sends at most one request per
// evaluation, so an out-of-order resolve and firing of one alert is not
// expected; a failed forward is repaired by vmalert's next re-send, which
// carries the same ID.
func (e *vmalertEpisodes) findingID(accountID string, a alertManagerAlert, now time.Time) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	ep, known := e.open[a.Fingerprint]
	recent := known && now.Sub(ep.lastSeen) < vmalertEpisodeIdle
	if a.Status == "resolved" {
		if !recent {
			if id := vmalertHashID(accountID, a); id != "" {
				return id
			}
			return uuid.NewString()
		}
		ep.resolved = true
		ep.lastSeen = now
		e.open[a.Fingerprint] = ep
		return ep.id
	}
	if !recent || ep.resolved {
		id := vmalertHashID(accountID, a)
		if id == "" || (known && ep.resolved && id == ep.id) {
			id = uuid.NewString()
		}
		ep = vmalertEpisode{id: id}
	}
	ep.lastSeen = now
	e.open[a.Fingerprint] = ep
	return ep.id
}

// vmalertSweepInterval spaces the sweeps, so a request does not scan the whole
// map every time vmalert sends.
const vmalertSweepInterval = 10 * time.Minute

// sweep forgets episodes unsent for vmalertEpisodeMemory, so the map holds only
// alerts vmalert reported in the last day. It runs at most once per
// vmalertSweepInterval.
func (e *vmalertEpisodes) sweep(now time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if now.Sub(e.lastSwept) < vmalertSweepInterval {
		return
	}
	e.lastSwept = now
	for fp, ep := range e.open {
		if now.Sub(ep.lastSeen) >= vmalertEpisodeMemory {
			delete(e.open, fp)
		}
	}
}

// vmalertHashID names an occurrence by (account, fingerprint, startsAt), or
// returns "" when startsAt is missing or unparseable.
func vmalertHashID(accountID string, a alertManagerAlert) string {
	t, err := time.Parse(time.RFC3339, a.StartsAt)
	if err != nil || t.Year() <= 1 {
		return ""
	}
	start := t.UTC().Truncate(time.Second).Format(time.RFC3339)
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(accountID+"|vmalert|"+a.Fingerprint+"|"+start)).String()
}

// vmalertStatus derives an alert's status from its endsAt. vmalert sends a
// firing alert with endsAt in the future (a few evaluation intervals ahead)
// and a resolved one with endsAt at the moment it resolved.
//
// endsAt is used only for this. A firing alert's endsAt passing without a
// re-send is not a resolve: vmalert sends nothing while ClickHouse is
// unreachable, and treating the silence as a resolve would close the event
// falsely.
//
// This compares vmalert's clock with the runner's. Both run in the same
// cluster; a runner clock ahead of vmalert's by more than vmalert's lead on a
// firing alert (four evaluation intervals) would read firing alerts as
// resolved.
func vmalertStatus(endsAt string, now time.Time) string {
	t, err := time.Parse(time.RFC3339, endsAt)
	if err != nil || t.Year() <= 1 || t.After(now) {
		return "firing"
	}
	return "resolved"
}

// FromVMAlert wraps vmalert's Alertmanager v2 notification (a JSON array of
// alerts) into Finding envelopes, one per alert. Each alert gets the
// fingerprint Alertmanager would give its labels, a status from its endsAt,
// and the finding ID of its occurrence from episodes.
func (b *Builder) FromVMAlert(raw []byte, episodes *vmalertEpisodes, now time.Time) ([]FindingEnvelope, int, error) {
	var alerts []alertManagerAlert
	if err := json.Unmarshal(raw, &alerts); err != nil {
		return nil, 0, fmt.Errorf("vmalert: parse notification: %w", err)
	}
	episodes.sweep(now)
	out := make([]FindingEnvelope, 0, len(alerts))
	dropped := 0
	for _, a := range alerts {
		a.Fingerprint = toLabelSet(a.Labels).Fingerprint().String()
		a.Status = vmalertStatus(a.EndsAt, now)
		env, err := b.alertToFindingWithID(a, episodes.findingID(b.AccountID, a, now))
		if err != nil {
			dropped++
			continue
		}
		out = append(out, env)
	}
	return out, dropped, nil
}

func toLabelSet(labels map[string]string) model.LabelSet {
	ls := make(model.LabelSet, len(labels))
	for k, v := range labels {
		ls[model.LabelName(k)] = model.LabelValue(v)
	}
	return ls
}
