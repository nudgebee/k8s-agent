package alerts

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func vmAlert(startsAt, endsAt string) alertManagerAlert {
	return alertManagerAlert{
		StartsAt:    startsAt,
		EndsAt:      endsAt,
		Labels:      map[string]string{"alertname": "ApplicationServerErrors", "namespace": "prod", "deployment": "web", "severity": "critical"},
		Annotations: map[string]string{"summary": "web returns 5xx"},
	}
}

func buildOne(t *testing.T, b *Builder, ep *vmalertEpisodes, a alertManagerAlert, now time.Time) FindingEnvelope {
	t.Helper()
	raw, _ := json.Marshal([]alertManagerAlert{a})
	envs, dropped, err := b.FromVMAlert(raw, ep, now)
	if err != nil || dropped != 0 || len(envs) != 1 {
		t.Fatalf("FromVMAlert: envs=%d dropped=%d err=%v", len(envs), dropped, err)
	}
	return envs[0]
}

// The status comes from endsAt: vmalert sends firing alerts with endsAt ahead
// of now and resolved ones with endsAt at the resolve time.
func TestVMAlertStatus(t *testing.T) {
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		endsAt, want string
	}{
		{"2026-12-09T10:02:00Z", "firing"},
		{"2026-12-09T09:59:30Z", "resolved"},
		{"2026-12-09T10:00:00Z", "resolved"},
		{"", "firing"},
		{"0001-01-01T00:00:00Z", "firing"},
		{"not-a-time", "firing"},
	} {
		if got := vmalertStatus(c.endsAt, now); got != c.want {
			t.Errorf("vmalertStatus(%q) = %q; want %q", c.endsAt, got, c.want)
		}
	}
}

// One occurrence keeps one finding ID across re-sends, a vmalert restart (new
// startsAt) and the repeated resolves; the next firing after the resolve gets
// a new one.
func TestVMAlertEpisodes(t *testing.T) {
	b := &Builder{AccountID: "acc", Cluster: "c"}
	ep := newVMAlertEpisodes()
	t0 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

	first := buildOne(t, b, ep, vmAlert("2026-12-09T10:00:00Z", "2026-12-09T10:02:00Z"), t0)
	id := first.Finding.ID
	if first.Finding.Fingerprint == "" {
		t.Fatal("fingerprint not set")
	}

	resend := buildOne(t, b, ep, vmAlert("2026-12-09T10:00:00Z", "2026-12-09T10:02:30Z"), t0.Add(30*time.Second))
	afterRestart := buildOne(t, b, ep, vmAlert("2026-12-09T10:05:00Z", "2026-12-09T10:07:00Z"), t0.Add(5*time.Minute))
	resolved := buildOne(t, b, ep, vmAlert("2026-12-09T10:05:00Z", "2026-12-09T10:06:00Z"), t0.Add(6*time.Minute))
	resolvedAgain := buildOne(t, b, ep, vmAlert("2026-12-09T10:05:00Z", "2026-12-09T10:06:00Z"), t0.Add(7*time.Minute))
	for name, e := range map[string]FindingEnvelope{"re-send": resend, "after vmalert restart": afterRestart, "resolve": resolved, "repeated resolve": resolvedAgain} {
		if e.Finding.ID != id {
			t.Errorf("%s: id = %s; want the first firing's %s", name, e.Finding.ID, id)
		}
		if e.Finding.Fingerprint != first.Finding.Fingerprint {
			t.Errorf("%s: fingerprint changed", name)
		}
	}

	again := buildOne(t, b, ep, vmAlert("2026-12-09T10:20:00Z", "2026-12-09T10:22:00Z"), t0.Add(20*time.Minute))
	if again.Finding.ID == id {
		t.Error("a firing after the resolve reused the resolved event's id")
	}

	// Unsent for longer than vmalertEpisodeIdle: a new occurrence.
	later := buildOne(t, b, ep, vmAlert("2026-12-09T11:30:00Z", "2026-12-09T11:32:00Z"), t0.Add(90*time.Minute))
	if later.Finding.ID == again.Finding.ID {
		t.Error("a firing after the idle limit reused the old event's id")
	}
}

// Labels in any order give the same fingerprint, and different labels a
// different one.
func TestVMAlertFingerprint(t *testing.T) {
	b := &Builder{AccountID: "acc"}
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	a := buildOne(t, b, newVMAlertEpisodes(), vmAlert("2026-12-09T10:00:00Z", "2026-12-09T10:02:00Z"), now)
	other := vmAlert("2026-12-09T10:00:00Z", "2026-12-09T10:02:00Z")
	other.Labels["deployment"] = "api"
	o := buildOne(t, b, newVMAlertEpisodes(), other, now)
	if a.Finding.Fingerprint == o.Finding.Fingerprint {
		t.Error("different labels, same fingerprint")
	}
	again := buildOne(t, b, newVMAlertEpisodes(), vmAlert("2026-12-09T10:00:00Z", "2026-12-09T10:02:00Z"), now)
	if a.Finding.Fingerprint != again.Finding.Fingerprint {
		t.Error("same labels, different fingerprint")
	}
}

// POST /api/v2/alerts takes vmalert's array, answers 202, and forwards a
// prometheus-source Finding whose evidence carries the derived status and
// fingerprint: the collector closes the event from those two fields.
func TestForwarder_VMAlertResolved(t *testing.T) {
	gotBody := make(chan []byte, 1)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotBody <- body
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	f := NewForwarder(backend.URL, "s", "acc-uuid", "cluster-x", slog.Default())
	srv := httptest.NewServer(f.Mux())
	defer srv.Close()

	past := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	payload := `[{"labels":{"alertname":"ApplicationServerErrors","namespace":"prod","deployment":"web"},
		"annotations":{"summary":"web returns 5xx"},
		"startsAt":"` + past + `","endsAt":"` + past + `","generatorURL":"http://vmalert/x"}]`
	resp, err := http.Post(srv.URL+"/api/v2/alerts", "application/json", strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d; want 202", resp.StatusCode)
	}

	select {
	case body := <-gotBody:
		var env FindingEnvelope
		if err := json.Unmarshal(body, &env); err != nil {
			t.Fatal(err)
		}
		if env.Finding.Source != "prometheus" || env.Finding.Fingerprint == "" || env.Finding.SubjectName != "web" {
			t.Errorf("finding = %+v", env.Finding)
		}
		if len(env.Evidence) != 1 || !strings.Contains(env.Evidence[0].Data, `\"status\":\"resolved\"`) ||
			!strings.Contains(env.Evidence[0].Data, env.Finding.Fingerprint) {
			t.Errorf("evidence lacks status/fingerprint: %v", env.Evidence)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("nothing forwarded")
	}
}
