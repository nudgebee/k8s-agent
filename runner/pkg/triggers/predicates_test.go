package triggers

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"
)

// asObj is a tiny helper so test fixtures can be inline JSON strings
// rather than verbose map[string]any literals. The tests are
// fixture-heavy (one per condition); JSON keeps them readable + close
// to what kubewatch actually sends.
func asObj(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("test fixture parse: %v\n%s", err, s)
	}
	return m
}

// ---------- pod_crash_loop ----------

func TestPodCrashLoop_FiresOnRestartCountIncrease(t *testing.T) {
	// Transition: oldObj had restartCount=4, new obj has 5 → fire.
	oldPod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"app","restartCount":4,
			 "state":{"waiting":{"reason":"CrashLoopBackOff"}}}
		]}
	}`)
	newPod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"app","restartCount":5,
			 "state":{"waiting":{"reason":"CrashLoopBackOff","message":"back-off"}}}
		]}
	}`)
	m := podCrashLoopMatcher()
	if !m.Predicate(newPod, oldPod) {
		t.Fatal("predicate should fire when restartCount goes up while in CrashLoopBackOff")
	}
	if m.FingerprintFn(newPod) == "" {
		t.Error("fingerprint must be non-empty")
	}
}

func TestPodCrashLoop_FiresOnResyncAndCreate(t *testing.T) {
	// kubewatch's UpdateFunc shares one closure-scoped Event variable
	// (kubewatch/pkg/controller/controller.go:787) and the K8s informer
	// passes old/new as references that often share underlying memory, so
	// every kubewatch UPDATE has obj == oldObj on the wire. The predicate
	// must fire on the bare Pod state regardless; the engine's rate-limit
	// + restartCount-bucket fingerprint dedupes resync re-emits.
	pod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"app","restartCount":5,
			 "state":{"waiting":{"reason":"CrashLoopBackOff"}}}
		]}
	}`)
	if !podCrashLoopMatcher().Predicate(pod, pod) {
		t.Error("predicate must fire on a CrashLooping Pod even when oldObj==obj (kubewatch's wire shape)")
	}
	if !podCrashLoopMatcher().Predicate(pod, nil) {
		t.Error("predicate must fire on a CrashLooping Pod even when oldObj==nil (CREATE / first observation)")
	}
}

func TestPodCrashLoop_DropsBelowRestartThreshold(t *testing.T) {
	// Pod just transitioned 0→1 restart. Below default minRestarts=2 →
	// suppressed even though restartCount went up.
	oldPod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"app","restartCount":0,
			 "state":{"waiting":{"reason":"CrashLoopBackOff"}}}
		]}
	}`)
	newPod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"app","restartCount":1,
			 "state":{"waiting":{"reason":"CrashLoopBackOff"}}}
		]}
	}`)
	if podCrashLoopMatcher().Predicate(newPod, oldPod) {
		t.Error("predicate should not fire below restart threshold (1 < 2)")
	}
}

func TestPodCrashLoop_DropsForOtherWaitingReasons(t *testing.T) {
	oldPod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"app","restartCount":4,
			 "state":{"waiting":{"reason":"ContainerCreating"}}}
		]}
	}`)
	newPod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"app","restartCount":5,
			 "state":{"waiting":{"reason":"ContainerCreating"}}}
		]}
	}`)
	if podCrashLoopMatcher().Predicate(newPod, oldPod) {
		t.Error("ContainerCreating must not fire crash_loop")
	}
}

func TestPodCrashLoop_FingerprintIsWorkloadIdentityOnly(t *testing.T) {
	// The fingerprint must be a pure function of (namespace, owner): no
	// restart count, no Pod name, and — the reason this test exists — no
	// wall-clock bucket. The recovery reset has to rebuild the same key
	// from a healthy Pod, which it can only do if nothing about the
	// failure or the current time went into it.
	mk := func(rc int) map[string]any {
		return asObj(t, `{
			"metadata":{"name":"web-0","namespace":"prod"},
			"status":{"containerStatuses":[
				{"name":"app","restartCount":`+itoa(rc)+`,
				 "state":{"waiting":{"reason":"CrashLoopBackOff"}}}
			]}
		}`)
	}
	m := podCrashLoopMatcher()
	if m.FingerprintFn(mk(2)) != m.FingerprintFn(mk(7)) {
		t.Error("restartCount must not affect the fingerprint")
	}
	if m.FingerprintFn(mk(2)) != m.FingerprintFn(mk(100)) {
		t.Error("restartCount must not affect the fingerprint (rc=100 case)")
	}
	if want := fp("report_crash_loop", "prod", "web-0"); m.FingerprintFn(mk(2)) != want {
		t.Error("fingerprint must be exactly (aggregation key, namespace, owner-or-pod) — " +
			"an extra dimension here breaks the recovery reset silently")
	}
	// A healthy Pod — no waiting state, no restarts — must produce the same
	// key as the crashing one. This is the invariant the reset depends on.
	healthy := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"app","ready":true,"restartCount":0,
			 "state":{"running":{"startedAt":"2020-01-01T00:00:00Z"}}}
		]}
	}`)
	if m.FingerprintFn(healthy) != m.FingerprintFn(mk(5)) {
		t.Error("healthy and crashing Pod must fingerprint identically, " +
			"otherwise the recovery path clears a key nobody set")
	}
}

// ---------- pod_crash_loop recovery ----------

// podFixture builds a single-container Pod with the given readiness and a
// running state that started `runningFor` ago.
func podFixture(t *testing.T, ready bool, runningFor time.Duration) map[string]any {
	t.Helper()
	startedAt := time.Now().Add(-runningFor).UTC().Format(time.RFC3339)
	return asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"app","ready":`+strconv.FormatBool(ready)+`,"restartCount":9,
			 "state":{"running":{"startedAt":"`+startedAt+`"}}}
		]}
	}`)
}

func TestPodCrashLoopRecovered_RequiresSustainedHealth(t *testing.T) {
	cases := []struct {
		name       string
		ready      bool
		runningFor time.Duration
		want       bool
	}{
		{"ready and up well past the window", true, podCrashLoopStableWindow + 10*time.Minute, true},
		{"ready and up exactly at the window", true, podCrashLoopStableWindow, true},
		// The container is running and even ready — which is exactly what a
		// crashlooping Pod looks like for the few seconds between restarts.
		// Resetting here would re-fire the matcher every backoff cycle.
		{"ready but only just started", true, 30 * time.Second, false},
		{"ready but still inside the window", true, podCrashLoopStableWindow - time.Minute, false},
		{"running long enough but not ready", false, time.Hour, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := podCrashLoopRecovered(podFixture(t, tc.ready, tc.runningFor)); got != tc.want {
				t.Errorf("podCrashLoopRecovered = %v; want %v", got, tc.want)
			}
		})
	}
}

func TestPodCrashLoopRecovered_RejectsUnhealthyShapes(t *testing.T) {
	startedLongAgo := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	cases := map[string]string{
		"currently crashlooping": `{
			"metadata":{"name":"web-0","namespace":"prod"},
			"status":{"containerStatuses":[
				{"name":"app","ready":false,"restartCount":9,
				 "state":{"waiting":{"reason":"CrashLoopBackOff"}}}
			]}
		}`,
		"one of two containers still down": `{
			"metadata":{"name":"web-0","namespace":"prod"},
			"status":{"containerStatuses":[
				{"name":"app","ready":true,"state":{"running":{"startedAt":"` + startedLongAgo + `"}}},
				{"name":"sidecar","ready":false,"state":{"waiting":{"reason":"CrashLoopBackOff"}}}
			]}
		}`,
		"no container statuses yet": `{
			"metadata":{"name":"web-0","namespace":"prod"},
			"status":{"phase":"Pending"}
		}`,
		"no status at all": `{"metadata":{"name":"web-0","namespace":"prod"}}`,
		"terminated, not running": `{
			"metadata":{"name":"web-0","namespace":"prod"},
			"status":{"containerStatuses":[
				{"name":"app","ready":false,"state":{"terminated":{"reason":"Completed"}}}
			]}
		}`,
		"running but startedAt unparseable": `{
			"metadata":{"name":"web-0","namespace":"prod"},
			"status":{"containerStatuses":[
				{"name":"app","ready":true,"state":{"running":{"startedAt":"not-a-timestamp"}}}
			]}
		}`,
		// Init container stuck: the regular container is waiting on it, so
		// the Pod fails the check without inspecting initContainerStatuses.
		"blocked behind a failing init container": `{
			"metadata":{"name":"web-0","namespace":"prod"},
			"status":{
				"initContainerStatuses":[
					{"name":"migrate","ready":false,"restartCount":6,
					 "state":{"waiting":{"reason":"CrashLoopBackOff"}}}
				],
				"containerStatuses":[
					{"name":"app","ready":false,"state":{"waiting":{"reason":"PodInitializing"}}}
				]
			}
		}`,
	}
	for name, fixture := range cases {
		t.Run(name, func(t *testing.T) {
			if podCrashLoopRecovered(asObj(t, fixture)) {
				t.Error("podCrashLoopRecovered = true; want false")
			}
		})
	}
	if podCrashLoopRecovered(nil) {
		t.Error("podCrashLoopRecovered(nil) = true; want false")
	}
}

func TestPodCrashLoop_RecoveryResetsTheRateLimit(t *testing.T) {
	// The customer-visible scenario end to end: a workload crashloops,
	// recovers, and crashes again inside the 1h window. Before the reset
	// the second crash was silently dropped.
	crashing := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"app","ready":false,"restartCount":5,
			 "state":{"waiting":{"reason":"CrashLoopBackOff"}}}
		]}
	}`)
	recovered := podFixture(t, true, podCrashLoopStableWindow+time.Minute)

	eng := NewEngine(Builtins(), time.Now().Add(-time.Hour))
	crash := IncomingK8sEvent{Operation: "update", Kind: "Pod", Obj: crashing, OldObj: crashing}

	if !contains(matchNames(eng.Match(crash)), "pod_crash_loop") {
		t.Fatal("first crash must fire")
	}
	if contains(matchNames(eng.Match(crash)), "pod_crash_loop") {
		t.Fatal("repeat crash inside the window must stay suppressed")
	}

	healthy := IncomingK8sEvent{Operation: "update", Kind: "Pod", Obj: recovered, OldObj: recovered}
	if names := matchNames(eng.Match(healthy)); contains(names, "pod_crash_loop") {
		t.Fatal("recovery must clear the limiter without emitting a Finding of its own")
	}
	if !contains(matchNames(eng.Match(crash)), "pod_crash_loop") {
		t.Error("crash after a genuine recovery must fire again, not wait out the hour")
	}
}

func TestPodCrashLoop_BackoffCycleDoesNotResetTheRateLimit(t *testing.T) {
	// The regression this guards: a crashlooping container is briefly
	// running and ready on every restart. If that counted as recovery the
	// limiter would be cleared every cycle and the matcher would fire
	// continuously — noisier than the bug it was meant to fix.
	crashing := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"app","ready":false,"restartCount":5,
			 "state":{"waiting":{"reason":"CrashLoopBackOff"}}}
		]}
	}`)
	justRestarted := podFixture(t, true, 20*time.Second)

	eng := NewEngine(Builtins(), time.Now().Add(-time.Hour))
	crash := IncomingK8sEvent{Operation: "update", Kind: "Pod", Obj: crashing, OldObj: crashing}
	if !contains(matchNames(eng.Match(crash)), "pod_crash_loop") {
		t.Fatal("first crash must fire")
	}
	eng.Match(IncomingK8sEvent{Operation: "update", Kind: "Pod", Obj: justRestarted, OldObj: justRestarted})
	if contains(matchNames(eng.Match(crash)), "pod_crash_loop") {
		t.Error("a mid-backoff-cycle running container must not clear the rate limit")
	}
}

// ---------- pod_crash_loop enrichment ----------

func TestCrashLoopEnrichBlocks_BuildsMarkdownPerCrashedContainer(t *testing.T) {
	// For each container with state.waiting + restartCount ≥ 1, emit
	// markdown blocks for restart count, waiting reason, and (when set)
	// state.terminated and lastState.terminated reasons. The trigger-
	// emitted Finding carries the same evidence the legacy playbook
	// produced (minus the previous-logs FileBlock, which needs a K8s
	// API call and is deferred to a relay-side enricher).
	pod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"app","restartCount":5,
			 "state":{"waiting":{"reason":"CrashLoopBackOff","message":"back-off"}},
			 "lastState":{"terminated":{"reason":"Error","exitCode":1}}}
		]}
	}`)
	blocks := crashLoopEnrichBlocks(pod, nil, EnrichContext{})
	want := []string{
		"*app* restart count: 5",
		"*app* waiting reason: CrashLoopBackOff",
		"*app* termination reason: Error",
	}
	if len(blocks) != len(want) {
		t.Fatalf("blocks = %d; want %d (got %#v)", len(blocks), len(want), blocks)
	}
	for i, b := range blocks {
		if b["type"] != "markdown" {
			t.Errorf("block[%d].type = %v; want markdown", i, b["type"])
		}
		if b["data"] != want[i] {
			t.Errorf("block[%d].data = %q; want %q", i, b["data"], want[i])
		}
	}
}

func TestCrashLoopEnrichBlocks_StateAndLastStateBothPresent(t *testing.T) {
	// Emit two separate "termination reason" markdowns when both
	// state.terminated and lastState.terminated are set — state first,
	// then lastState. The resulting Finding evidence reads chronologically.
	pod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"app","restartCount":3,
			 "state":{
				"waiting":{"reason":"CrashLoopBackOff"},
				"terminated":{"reason":"Error","exitCode":1}
			 },
			 "lastState":{"terminated":{"reason":"OOMKilled","exitCode":137}}}
		]}
	}`)
	blocks := crashLoopEnrichBlocks(pod, nil, EnrichContext{})
	if len(blocks) != 4 {
		t.Fatalf("blocks = %d; want 4 (count, waiting, state.term, lastState.term)", len(blocks))
	}
	if blocks[2]["data"] != "*app* termination reason: Error" {
		t.Errorf("block[2] = %q; want state.terminated reason first", blocks[2]["data"])
	}
	if blocks[3]["data"] != "*app* termination reason: OOMKilled" {
		t.Errorf("block[3] = %q; want lastState.terminated reason second", blocks[3]["data"])
	}
}

func TestCrashLoopEnrichBlocks_SkipsNonCrashedContainers(t *testing.T) {
	// Multi-container pod: one container crashing, one running, one
	// init-container completed. Only the crashing one produces blocks —
	// running and completed containers are noise for a crash report.
	pod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{
			"containerStatuses":[
				{"name":"app","restartCount":2,
				 "state":{"waiting":{"reason":"CrashLoopBackOff"}}},
				{"name":"sidecar","restartCount":0,
				 "state":{"running":{"startedAt":"2026-05-08T03:00:00Z"}}}
			],
			"initContainerStatuses":[
				{"name":"init-db","restartCount":0,
				 "state":{"terminated":{"reason":"Completed","exitCode":0}}}
			]
		}
	}`)
	blocks := crashLoopEnrichBlocks(pod, nil, EnrichContext{})
	for _, b := range blocks {
		data, _ := b["data"].(string)
		if !strings.Contains(data, "*app*") {
			t.Errorf("unexpected block for non-crashed container: %q", data)
		}
	}
	if len(blocks) != 2 {
		t.Errorf("blocks = %d; want 2 (count + waiting reason for app only)", len(blocks))
	}
}

func TestCrashLoopEnrichBlocks_RestartCountZeroSkipped(t *testing.T) {
	// restartCount >= 1 — a container in waiting with 0 restarts is
	// freshly starting up, not crashing. Skip it.
	pod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"app","restartCount":0,
			 "state":{"waiting":{"reason":"ContainerCreating"}}}
		]}
	}`)
	if got := crashLoopEnrichBlocks(pod, nil, EnrichContext{}); got != nil {
		t.Errorf("crashLoopEnrichBlocks = %v; want nil for restartCount=0", got)
	}
}

func TestCrashLoopEnrichBlocks_NoWaitingState(t *testing.T) {
	// Container is running again (state.running set) — even if it has
	// restart history, there's nothing currently waiting to crash-report.
	pod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"app","restartCount":5,
			 "state":{"running":{"startedAt":"2026-05-08T03:00:00Z"}}}
		]}
	}`)
	if got := crashLoopEnrichBlocks(pod, nil, EnrichContext{}); got != nil {
		t.Errorf("crashLoopEnrichBlocks = %v; want nil when no waiting state", got)
	}
}

// ---------- pod_oom_killed ----------

// oomNow is the clock the pod_oom_killed tests run at: just after the
// 2026-05-08T03:00Z kills the fixtures carry, so those count as fresh and
// the 2026-05-07 ones as old.
var oomNow = time.Date(2026, 5, 8, 3, 5, 0, 0, time.UTC)

func oomMatcher() MatcherSpec {
	return podOOMKilledMatcherAt(func() time.Time { return oomNow })
}

// oomPod is a Pod whose app container is running again after an OOM kill
// that finished at finishedAt.
func oomPod(t *testing.T, finishedAt string) map[string]any {
	t.Helper()
	return asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"app","restartCount":1,
			 "state":{"running":{"startedAt":"2026-05-07T10:53:53Z"}},
			 "lastState":{"terminated":{"reason":"OOMKilled","exitCode":137,"finishedAt":"`+finishedAt+`"}}}
		]}
	}`)
}

func TestPodOOMKilled_FiresWhenNewOOMObserved(t *testing.T) {
	// Container OOMed at a new finishedAt timestamp the previous obj
	// didn't carry → fresh OOM event → fire.
	oldPod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"app","restartCount":1,
			 "lastState":{"terminated":{"reason":"OOMKilled","exitCode":137,"finishedAt":"2026-05-07T13:00:00Z"}}}
		]}
	}`)
	newPod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"app","restartCount":2,
			 "state":{"running":{"startedAt":"2026-05-08T03:00:00Z"}},
			 "lastState":{"terminated":{"reason":"OOMKilled","exitCode":137,"finishedAt":"2026-05-08T02:59:30Z"}}}
		]}
	}`)
	if !oomMatcher().Predicate(newPod, oldPod) {
		t.Error("new OOM (different finishedAt) must fire")
	}
}

func TestPodOOMKilled_FiresOnResyncAndCreate(t *testing.T) {
	// kubewatch's wire shape has obj==oldObj; resync de-dup is the rate
	// limiter's job, not the predicate's.
	pod := oomPod(t, "2026-05-08T02:30:00Z")
	if !oomMatcher().Predicate(pod, pod) {
		t.Error("predicate must fire when obj==oldObj on a Pod with a recent OOMKilled lastState")
	}
	if !oomMatcher().Predicate(pod, nil) {
		t.Error("predicate must fire on first observation (oldObj=nil)")
	}
}

func TestPodOOMKilled_DropsOldKill(t *testing.T) {
	// lastState keeps an OOM for as long as the container keeps running,
	// and every later Pod update (an eviction, a node drain, a probe
	// flip) carries it. A kill older than the fresh window is history,
	// not a new failure.
	if oomMatcher().Predicate(oomPod(t, "2026-05-01T03:00:00Z"), nil) {
		t.Error("a week-old OOM in lastState must not fire")
	}
	if oomMatcher().Predicate(oomPod(t, "2026-05-08T02:04:59Z"), nil) {
		t.Error("an OOM just past the 1h window must not fire")
	}
	if !oomMatcher().Predicate(oomPod(t, "2026-05-08T02:05:00Z"), nil) {
		t.Error("an OOM exactly at the window edge must fire")
	}
	// A Job / restartPolicy:Never Pod keeps its OOM in state.terminated
	// until it is deleted, so the same check applies there.
	job := asObj(t, `{
		"metadata":{"name":"oom-never","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"app","restartCount":0,
			 "state":{"terminated":{"reason":"OOMKilled","exitCode":137,"finishedAt":"2026-05-01T03:00:00Z"}}}
		]}
	}`)
	if oomMatcher().Predicate(job, nil) {
		t.Error("an old OOM in state.terminated must not fire")
	}
}

func TestPodOOMKilled_FiresOnSkewedOrMissingFinishedAt(t *testing.T) {
	// finishedAt comes from the node's clock; a node a few minutes ahead
	// of the agent is skew, not an old kill.
	if !oomMatcher().Predicate(oomPod(t, "2026-05-08T03:08:00Z"), nil) {
		t.Error("a finishedAt ahead of the agent clock must fire")
	}
	noTS := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"app","restartCount":1,
			 "lastState":{"terminated":{"reason":"OOMKilled","exitCode":137}}}
		]}
	}`)
	if !oomMatcher().Predicate(noTS, nil) {
		t.Error("an OOM with no finishedAt must still fire")
	}
	if got := oomOccurrenceKey(noTS); got != "" {
		t.Errorf("oomOccurrenceKey = %q; want empty without a finishedAt", got)
	}
}

func TestPodOOMKilled_EngineFiresOnceForOneKill(t *testing.T) {
	// The reported failure end to end: a Pod updated every hour for a
	// day. An old kill must never fire; a fresh one fires once, not once
	// per hour after the rate limit lapses.
	run := func(finishedAt time.Time) int {
		clock := finishedAt.Add(time.Minute)
		now := func() time.Time { return clock }
		eng := NewEngine([]MatcherSpec{podOOMKilledMatcherAt(now)}, clock.Add(-time.Hour))
		eng.rl.now = now
		pod := oomPod(t, finishedAt.Format(time.RFC3339))
		fires := 0
		for h := 0; h < 24; h++ {
			fires += len(eng.Match(IncomingK8sEvent{Operation: "update", Kind: "Pod", Obj: pod, OldObj: pod}))
			clock = clock.Add(61 * time.Minute)
		}
		return fires
	}
	if got := run(oomNow.Add(-time.Minute)); got != 1 {
		t.Errorf("fresh kill re-observed hourly for 24h fired %d times; want 1", got)
	}
	clock := oomNow
	now := func() time.Time { return clock }
	eng := NewEngine([]MatcherSpec{podOOMKilledMatcherAt(now)}, clock.Add(-time.Hour))
	eng.rl.now = now
	pod := oomPod(t, oomNow.Add(-7*24*time.Hour).Format(time.RFC3339))
	for h := 0; h < 24; h++ {
		if ms := eng.Match(IncomingK8sEvent{Operation: "update", Kind: "Pod", Obj: pod, OldObj: pod}); len(ms) != 0 {
			t.Fatalf("week-old kill fired at hour %d", h)
		}
		clock = clock.Add(61 * time.Minute)
	}
}

func TestPodOOMKilled_DropsForOtherTerminationReasons(t *testing.T) {
	oldPod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"app","restartCount":0,
			 "lastState":{"terminated":{"reason":"Completed","exitCode":0,"finishedAt":"2026-05-07T13:00:00Z"}}}
		]}
	}`)
	newPod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"app","restartCount":1,
			 "lastState":{"terminated":{"reason":"Completed","exitCode":0,"finishedAt":"2026-05-08T13:00:00Z"}}}
		]}
	}`)
	if podOOMKilledMatcher().Predicate(newPod, oldPod) {
		t.Error("Completed exit must not fire OOM matcher")
	}
}

func TestPodOOMKilled_DropsStaleLastStateOOMUnderNonOOMTermination(t *testing.T) {
	// The workflow-server shape: the container OOMed once, ran for ~21h,
	// then died with exitCode 2. In the window between the crash and the
	// restart, state.terminated says Error while lastState still says
	// OOMKilled. The most recent termination is the crash, so the OOM
	// matcher must stay silent — firing here labelled a crash an OOM.
	pod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"app","restartCount":1,
			 "state":{"terminated":{"reason":"Error","exitCode":2,"finishedAt":"2026-05-08T07:39:13Z"}},
			 "lastState":{"terminated":{"reason":"OOMKilled","exitCode":137,"finishedAt":"2026-05-07T10:53:50Z"}}}
		]}
	}`)
	if oomMatcher().Predicate(pod, nil) {
		t.Error("non-OOM state.terminated supersedes the OOM in lastState; must not fire")
	}
	if got := oomKilledEnrichBlocks(pod, nil, EnrichContext{}); got != nil {
		t.Errorf("oomKilledEnrichBlocks = %v; want nil when the current termination is not an OOM", got)
	}
}

func TestPodOOMKilled_FingerprintPerWorkloadOccurrencePerKill(t *testing.T) {
	// The fingerprint names the workload, so the 1h rate limit caps a
	// Pod stuck OOMing at ~1 fire/hour. The occurrence key names the
	// kill, so the same kill re-reported after an agent restart gets the
	// same Finding ID and a different kill a different one.
	spec := oomMatcher()
	a, b := oomPod(t, "2026-05-08T02:30:00Z"), oomPod(t, "2026-05-08T02:58:00Z")
	if spec.FingerprintFn(a) != spec.FingerprintFn(b) {
		t.Error("two kills of one workload must share a fingerprint")
	}
	if spec.OccurrenceKeyFn(a) != spec.OccurrenceKeyFn(oomPod(t, "2026-05-08T02:30:00Z")) {
		t.Error("the same kill must keep one occurrence key")
	}
	if spec.OccurrenceKeyFn(a) == spec.OccurrenceKeyFn(b) {
		t.Error("two kills must get different occurrence keys")
	}
}

func TestPodOOMKilled_FiresOnStateTerminatedWithoutRestart(t *testing.T) {
	// restartPolicy:Never / Job pods OOM once: the kill lands in
	// state.terminated with restartCount 0 and an empty lastState. The
	// predicate must fire off state.terminated, not only lastState — the
	// regression guard for the previously-missed Never-restart OOM.
	pod := asObj(t, `{
		"metadata":{"name":"oom-never","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"app","restartCount":0,
			 "state":{"terminated":{"reason":"OOMKilled","exitCode":137,"finishedAt":"2026-05-08T03:00:00Z"}}}
		]}
	}`)
	if !oomMatcher().Predicate(pod, nil) {
		t.Error("OOMKilled in state.terminated (restartPolicy:Never, no lastState) must fire")
	}
}

// ---------- pod_oom_killed enrichment ----------

func TestOOMKilledEnrichBlocks_BuildsTableFromPodSpec(t *testing.T) {
	// The trigger-emitted Finding must carry a TableBlock with pod, ns,
	// node, container name, container memory request/limit, and
	// terminated.startedAt/finishedAt — every field extractable without
	// a Node API call.
	pod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"spec":{
			"nodeName":"ip-10-0-0-1",
			"containers":[
				{"name":"app","resources":{"requests":{"memory":"128Mi"},"limits":{"memory":"256Mi"}}}
			]
		},
		"status":{"containerStatuses":[
			{"name":"app","restartCount":2,
			 "lastState":{"terminated":{
				"reason":"OOMKilled","exitCode":137,
				"startedAt":"2026-05-08T02:30:00Z",
				"finishedAt":"2026-05-08T02:59:30Z"
			 }}}
		]}
	}`)
	blocks := oomKilledEnrichBlocks(pod, nil, EnrichContext{})
	if len(blocks) != 1 {
		t.Fatalf("blocks = %d; want 1", len(blocks))
	}
	b := blocks[0]
	if b["type"] != "table" {
		t.Fatalf("type = %v; want table", b["type"])
	}
	data, _ := b["data"].(map[string]any)
	if data["table_name"] != "*Pod and Node OOMKilled data*" {
		t.Errorf("table_name = %v", data["table_name"])
	}
	headers, _ := data["headers"].([]any)
	if len(headers) != 2 || headers[0] != "field" || headers[1] != "value" {
		t.Errorf("headers = %v; want [field value]", headers)
	}
	want := map[string]string{
		"Pod":                   "web-0",
		"Namespace":             "prod",
		"Node Name":             "ip-10-0-0-1",
		"Container name":        "app",
		"Container memory":      "128MB request, 256MB limit",
		"Container started at":  "2026-05-08T02:30:00Z",
		"Container finished at": "2026-05-08T02:59:30Z",
	}
	got := map[string]string{}
	rows, _ := data["rows"].([]any)
	for _, r := range rows {
		row, _ := r.([]any)
		if len(row) != 2 {
			t.Fatalf("row shape = %v; want [field, value]", row)
		}
		k, _ := row[0].(string)
		v, _ := row[1].(string)
		got[k] = v
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("row %q = %q; want %q", k, got[k], v)
		}
	}
}

func TestOOMKilledEnrichBlocks_EmptyWhenNoOOMContainer(t *testing.T) {
	// Pod restarted from a non-OOM termination (Completed) → nothing for
	// the enricher to surface. Returning nil keeps the matcher cheap when
	// it fires for a different reason later (it shouldn't, but defensive).
	pod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"app","lastState":{"terminated":{"reason":"Completed","exitCode":0}}}
		]}
	}`)
	if got := oomKilledEnrichBlocks(pod, nil, EnrichContext{}); got != nil {
		t.Errorf("oomKilledEnrichBlocks = %v; want nil for non-OOM termination", got)
	}
}

func TestOOMKilledEnrichBlocks_PrefersStateTerminatedOverLastState(t *testing.T) {
	// state.terminated is the **current** OOM (container hasn't restarted
	// yet); lastState.terminated is a stale OOM that the container
	// recovered from. pod_most_recent_oom_killed_container picks state
	// first — the table reflects the live OOM.
	pod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"app",
			 "state":{"terminated":{"reason":"OOMKilled","finishedAt":"2026-05-08T03:00:00Z"}},
			 "lastState":{"terminated":{"reason":"OOMKilled","finishedAt":"2026-05-07T13:00:00Z"}}}
		]}
	}`)
	blocks := oomKilledEnrichBlocks(pod, nil, EnrichContext{})
	rows, _ := blocks[0]["data"].(map[string]any)["rows"].([]any)
	for _, r := range rows {
		row, _ := r.([]any)
		k, _ := row[0].(string)
		v, _ := row[1].(string)
		if k == "Container finished at" && v != "2026-05-08T03:00:00Z" {
			t.Errorf("Container finished at = %q; want state.terminated value", v)
		}
	}
}

func TestOOMKilledEnrichBlocks_PicksMostRecentAcrossContainers(t *testing.T) {
	// Two containers OOMed at different times. Pick the most recent
	// (highest finishedAt) so the table tells the operator about the
	// freshest signal.
	pod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"spec":{"containers":[
			{"name":"app","resources":{"limits":{"memory":"256Mi"}}},
			{"name":"sidecar","resources":{"limits":{"memory":"128Mi"}}}
		]},
		"status":{"containerStatuses":[
			{"name":"app",
			 "lastState":{"terminated":{"reason":"OOMKilled","finishedAt":"2026-05-07T13:00:00Z"}}},
			{"name":"sidecar",
			 "lastState":{"terminated":{"reason":"OOMKilled","finishedAt":"2026-05-08T01:00:00Z"}}}
		]}
	}`)
	blocks := oomKilledEnrichBlocks(pod, nil, EnrichContext{})
	rows, _ := blocks[0]["data"].(map[string]any)["rows"].([]any)
	got := map[string]string{}
	for _, r := range rows {
		row, _ := r.([]any)
		k, _ := row[0].(string)
		v, _ := row[1].(string)
		got[k] = v
	}
	if got["Container name"] != "sidecar" {
		t.Errorf("Container name = %q; want sidecar (most recent OOM)", got["Container name"])
	}
	if !strings.Contains(got["Container memory"], "128MB limit") {
		t.Errorf("memory row = %q; want sidecar's 128MB limit", got["Container memory"])
	}
}

func TestOOMKilledEnrichBlocks_NoMemoryResources(t *testing.T) {
	// Container declares no resources block at all — render
	// "No request, No limit" in this case.
	pod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"spec":{"containers":[{"name":"app"}]},
		"status":{"containerStatuses":[
			{"name":"app","lastState":{"terminated":{"reason":"OOMKilled","finishedAt":"2026-05-08T01:00:00Z"}}}
		]}
	}`)
	blocks := oomKilledEnrichBlocks(pod, nil, EnrichContext{})
	rows, _ := blocks[0]["data"].(map[string]any)["rows"].([]any)
	for _, r := range rows {
		row, _ := r.([]any)
		k, _ := row[0].(string)
		v, _ := row[1].(string)
		if k == "Container memory" && v != "No request, No limit" {
			t.Errorf("Container memory = %q; want \"No request, No limit\"", v)
		}
	}
}

func TestParseMemMB(t *testing.T) {
	// Coverage of the units Kubernetes accepts in memory quantities. Mi
	// and Gi are by far the most common — verify the binary suffix wins
	// over the SI single-letter parse, otherwise "Mi" would resolve to
	// the "M" branch (decimal MB instead of MiB) and the table would
	// under-report by ~5%.
	cases := []struct {
		in  string
		out int
	}{
		{"", 0},
		{"128Mi", 128},
		{"1Gi", 1024},
		{"512M", 488},      // 512_000_000 / 1024^2 = 488
		{"1G", 953},        // 1_000_000_000 / 1024^2 = 953
		{"104857600", 100}, // raw bytes → 100 MiB
		{"4Ki", 0},         // 4096 bytes < 1 MiB → 0
		{"abc", 0},         // unparseable → 0
		{"512.5Mi", 512},   // fractional truncated (int(float(x)))
	}
	for _, tc := range cases {
		if got := parseMemMB(tc.in); got != tc.out {
			t.Errorf("parseMemMB(%q) = %d; want %d", tc.in, got, tc.out)
		}
	}
}

// ---------- image_pull_backoff ----------

func TestImagePullBackoff_FiresOnTransitionIntoBackoff(t *testing.T) {
	for _, reason := range []string{"ImagePullBackOff", "ErrImagePull"} {
		oldPod := asObj(t, `{
			"metadata":{"name":"web-0","namespace":"prod"},
			"status":{"containerStatuses":[
				{"name":"app","image":"registry/web:bad",
				 "state":{"waiting":{"reason":"ContainerCreating"}}}
			]}
		}`)
		newPod := asObj(t, `{
			"metadata":{"name":"web-0","namespace":"prod"},
			"status":{"containerStatuses":[
				{"name":"app","image":"registry/web:bad",
				 "state":{"waiting":{"reason":"`+reason+`"}}}
			]}
		}`)
		if !imagePullBackoffMatcher().Predicate(newPod, oldPod) {
			t.Errorf("predicate did not fire on transition into reason=%s", reason)
		}
	}
}

func TestImagePullBackoff_FiresOnResyncAndCreate(t *testing.T) {
	// kubewatch's wire shape has obj==oldObj; resync de-dup is the rate
	// limiter's job, not the predicate's.
	pod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"app","image":"registry/web:bad",
			 "state":{"waiting":{"reason":"ImagePullBackOff"}}}
		]}
	}`)
	if !imagePullBackoffMatcher().Predicate(pod, pod) {
		t.Error("predicate must fire when obj==oldObj on a Pod stuck in ImagePullBackOff")
	}
	if !imagePullBackoffMatcher().Predicate(pod, nil) {
		t.Error("predicate must fire on first observation (oldObj=nil)")
	}
}

func TestImagePullBackoff_FingerprintIncludesImage(t *testing.T) {
	// Same workload, different bad image → different finding.
	mk := func(img string) map[string]any {
		return asObj(t, `{
			"metadata":{"name":"web-0","namespace":"prod"},
			"status":{"containerStatuses":[
				{"name":"app","image":"`+img+`",
				 "state":{"waiting":{"reason":"ImagePullBackOff"}}}
			]}
		}`)
	}
	m := imagePullBackoffMatcher()
	if m.FingerprintFn(mk("registry/web:bad-v1")) == m.FingerprintFn(mk("registry/web:bad-v2")) {
		t.Error("different bad images must produce different fingerprints")
	}
}

// ---------- image_pull_backoff enrichment ----------

func TestImagePullBackoffEnrichBlocks_BuildsHeaderAndImageBlocks(t *testing.T) {
	// For every container in ImagePullBackOff/ErrImagePull, emit a header
	// with the container name and a markdown line with the image. The
	// trigger-emitted Finding carries the same evidence the legacy
	// playbook produced (minus the events-driven Investigator analysis,
	// which needs a K8s API call and is deferred to a relay-side enricher).
	pod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"app","image":"registry/web:bad-v1",
			 "state":{"waiting":{"reason":"ImagePullBackOff","message":"back-off pulling image"}}}
		]}
	}`)
	blocks := imagePullBackoffEnrichBlocks(pod, nil, EnrichContext{})
	if len(blocks) != 2 {
		t.Fatalf("blocks = %d; want 2 (header + image)", len(blocks))
	}
	if blocks[0]["type"] != "header" || blocks[0]["data"] != "ImagePullBackOff in container app" {
		t.Errorf("blocks[0] = %#v; want header for container app", blocks[0])
	}
	if blocks[1]["type"] != "markdown" || blocks[1]["data"] != "*Image:* registry/web:bad-v1" {
		t.Errorf("blocks[1] = %#v; want markdown with image", blocks[1])
	}
}

func TestImagePullBackoffEnrichBlocks_AcceptsErrImagePull(t *testing.T) {
	// ErrImagePull is the transient cousin of ImagePullBackOff (kubelet
	// emits it on the first failure, before the backoff kicks in).
	// get_image_pull_backoff_container_statuses accepts both.
	pod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"app","image":"registry/web:bad",
			 "state":{"waiting":{"reason":"ErrImagePull"}}}
		]}
	}`)
	blocks := imagePullBackoffEnrichBlocks(pod, nil, EnrichContext{})
	if len(blocks) != 2 {
		t.Errorf("ErrImagePull must produce blocks; got %d", len(blocks))
	}
}

func TestImagePullBackoffEnrichBlocks_PerContainerMultiContainer(t *testing.T) {
	// Two containers fail to pull, one runs fine. Two header/image pairs,
	// nothing for the running container. Order matches container order.
	pod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"app","image":"registry/web:bad",
			 "state":{"waiting":{"reason":"ImagePullBackOff"}}},
			{"name":"sidecar","image":"registry/log:ok",
			 "state":{"running":{"startedAt":"2026-05-08T03:00:00Z"}}},
			{"name":"agent","image":"registry/agent:bad",
			 "state":{"waiting":{"reason":"ErrImagePull"}}}
		]}
	}`)
	blocks := imagePullBackoffEnrichBlocks(pod, nil, EnrichContext{})
	if len(blocks) != 4 {
		t.Fatalf("blocks = %d; want 4 (2 failing × header+markdown)", len(blocks))
	}
	if blocks[0]["data"] != "ImagePullBackOff in container app" {
		t.Errorf("blocks[0] = %v; want app header first", blocks[0]["data"])
	}
	if blocks[2]["data"] != "ImagePullBackOff in container agent" {
		t.Errorf("blocks[2] = %v; want agent header second", blocks[2]["data"])
	}
}

func TestImagePullBackoffEnrichBlocks_SkipsOtherWaitingReasons(t *testing.T) {
	// ContainerCreating, CrashLoopBackOff, etc. — not our concern.
	pod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"app","image":"registry/web",
			 "state":{"waiting":{"reason":"CrashLoopBackOff"}}},
			{"name":"sidecar","image":"registry/log",
			 "state":{"waiting":{"reason":"ContainerCreating"}}}
		]}
	}`)
	if got := imagePullBackoffEnrichBlocks(pod, nil, EnrichContext{}); got != nil {
		t.Errorf("imagePullBackoffEnrichBlocks = %v; want nil for non-IPB waiting reasons", got)
	}
}

func TestImagePullBackoffEnrichBlocks_NilPod(t *testing.T) {
	if got := imagePullBackoffEnrichBlocks(nil, nil, EnrichContext{}); got != nil {
		t.Errorf("nil obj must produce nil blocks; got %v", got)
	}
}

// ---------- job_failure ----------

func TestJobFailure_FiresOnTransitionToFailed(t *testing.T) {
	oldJob := asObj(t, `{
		"metadata":{"name":"j","namespace":"ns","uid":"u-1"},
		"status":{"conditions":[]}
	}`)
	newJob := asObj(t, `{
		"metadata":{"name":"j","namespace":"ns","uid":"u-1"},
		"status":{"conditions":[
			{"type":"Failed","status":"True","reason":"BackoffLimitExceeded"}
		]}
	}`)
	if !jobFailureMatcher().Predicate(newJob, oldJob) {
		t.Fatal("predicate should fire on transition to Failed=True")
	}
}

func TestJobFailure_DoesNotRefireWhilePersistentlyFailed(t *testing.T) {
	// Job that's already failed shouldn't keep firing on every kubewatch
	// update event.
	persistent := asObj(t, `{
		"metadata":{"name":"j","namespace":"ns","uid":"u-1"},
		"status":{"conditions":[{"type":"Failed","status":"True"}]}
	}`)
	if jobFailureMatcher().Predicate(persistent, persistent) {
		t.Error("predicate must not fire when oldObj already had Failed")
	}
}

func TestJobFailure_RunsOfTheSameJobShareAFingerprint(t *testing.T) {
	// Every run of a directly-created Job gets a fresh name and UID. Keying
	// on the UID made each run its own problem, so the server's occurrence
	// chain never formed and a job failing all day looked like N unrelated
	// failures (#36647).
	mk := func(name, uid string) map[string]any {
		return asObj(t, `{
			"metadata":{"name":"`+name+`","namespace":"scan","uid":"`+uid+`"},
			"status":{"conditions":[{"type":"Failed","status":"True"}]}
		}`)
	}
	m := jobFailureMatcher()
	first := m.FingerprintFn(mk("trivy-image-scan-24e032a5", "u-1"))
	second := m.FingerprintFn(mk("trivy-image-scan-ce3efcc1", "u-2"))
	if first != second {
		t.Error("two runs of the same job family must share a fingerprint")
	}
	if other := m.FingerprintFn(mk("kube-bench-scan-177dde3a", "u-3")); other == first {
		t.Error("a different job family must not share the fingerprint")
	}
}

func TestJobFailure_PrefersCronJobOwnerOverName(t *testing.T) {
	// A CronJob-created Job carries the CronJob in ownerReferences, and the
	// generated name suffix is a unix-minute stamp. Both routes must land on
	// the same identity: the CronJob.
	mk := func(name string) map[string]any {
		return asObj(t, `{
			"metadata":{
				"name":"`+name+`","namespace":"ns","uid":"u-`+name+`",
				"ownerReferences":[{"kind":"CronJob","name":"healthchecks","controller":true}]
			},
			"status":{"conditions":[{"type":"Failed","status":"True"}]}
		}`)
	}
	m := jobFailureMatcher()
	if m.FingerprintFn(mk("healthchecks-29764215")) != m.FingerprintFn(mk("healthchecks-29764220")) {
		t.Error("consecutive runs of one CronJob must share a fingerprint")
	}
}

func TestImagePullBackoff_JobOwnedPodsCollapseToJobFamily(t *testing.T) {
	// One-Job-per-image scanners produced a new fingerprint for every scan
	// because the Pod's owner is the per-run Job (#36647).
	mk := func(job string) map[string]any {
		return asObj(t, `{
			"metadata":{
				"name":"`+job+`-p9x2","namespace":"scan",
				"ownerReferences":[{"kind":"Job","name":"`+job+`","controller":true}]
			},
			"status":{"containerStatuses":[
				{"name":"scan","image":"registry/trivy:v1",
				 "state":{"waiting":{"reason":"ImagePullBackOff"}}}
			]}
		}`)
	}
	m := imagePullBackoffMatcher()
	if m.FingerprintFn(mk("trivy-image-scan-24e032a5")) != m.FingerprintFn(mk("trivy-image-scan-ce3efcc1")) {
		t.Error("pods from two runs of the same job family must share a fingerprint")
	}
}

func TestImagePullBackoff_DeploymentReplicasStillCollapse(t *testing.T) {
	// Guards the behaviour that already worked, so the job-family change
	// above cannot regress it.
	mk := func(pod string) map[string]any {
		return asObj(t, `{
			"metadata":{
				"name":"`+pod+`","namespace":"prod",
				"ownerReferences":[{"kind":"ReplicaSet","name":"api-7f9d8c5b6d","controller":true}]
			},
			"status":{"containerStatuses":[
				{"name":"app","image":"registry/api:bad",
				 "state":{"waiting":{"reason":"ImagePullBackOff"}}}
			]}
		}`)
	}
	m := imagePullBackoffMatcher()
	if m.FingerprintFn(mk("api-7f9d8c5b6d-aaaaa")) != m.FingerprintFn(mk("api-7f9d8c5b6d-bbbbb")) {
		t.Error("replicas of one deployment must share a fingerprint")
	}
}

// ---------- node_not_ready ----------

// notReadyNode builds a Node fixture whose Ready condition has been False
// since `ago` before now, so the duration gate can be exercised
// deterministically relative to the test's wall clock.
func notReadyNode(t *testing.T, ago time.Duration) map[string]any {
	t.Helper()
	ts := time.Now().Add(-ago).UTC().Format(time.RFC3339)
	return asObj(t, `{
		"metadata":{"name":"n1"},
		"status":{"conditions":[{"type":"Ready","status":"False","lastTransitionTime":"`+ts+`"}]}
	}`)
}

func TestNodeNotReady_FiresWhenNotReadyBeyondThreshold(t *testing.T) {
	node := notReadyNode(t, nodeNotReadyMinDuration+5*time.Minute)
	if !nodeNotReadyMatcher().Predicate(node, nil) {
		t.Error("predicate should fire once a Node has been NotReady past the threshold")
	}
}

func TestNodeNotReady_DoesNotFireBeforeThreshold(t *testing.T) {
	// Short-lived NotReady (spot reclaim / drain) — under the window.
	node := notReadyNode(t, 1*time.Minute)
	if nodeNotReadyMatcher().Predicate(node, nil) {
		t.Error("predicate must not fire while NotReady is still within the threshold window")
	}
}

func TestNodeNotReady_ParsesFractionalSecondTimestamp(t *testing.T) {
	// Some sources emit lastTransitionTime with fractional seconds; it must
	// still parse (RFC3339Nano), not silently fail and suppress the fire.
	ts := time.Now().Add(-(nodeNotReadyMinDuration + 5*time.Minute)).UTC().Format("2006-01-02T15:04:05.000Z07:00")
	node := asObj(t, `{
		"metadata":{"name":"n1"},
		"status":{"conditions":[{"type":"Ready","status":"False","lastTransitionTime":"`+ts+`"}]}
	}`)
	if !nodeNotReadyMatcher().Predicate(node, nil) {
		t.Error("predicate should fire for a fractional-second lastTransitionTime past the threshold")
	}
}

func TestNodeNotReady_DoesNotFireWhenReady(t *testing.T) {
	ready := asObj(t, `{
		"metadata":{"name":"n1"},
		"status":{"conditions":[{"type":"Ready","status":"True"}]}
	}`)
	if nodeNotReadyMatcher().Predicate(ready, nil) {
		t.Error("predicate must not fire for a Ready node")
	}
}

// ---------- node_unschedulable ----------

// cordonedNode builds a cordoned (spec.unschedulable) Node whose
// unschedulable taint was added `ago` before now.
func cordonedNode(t *testing.T, ago time.Duration) map[string]any {
	t.Helper()
	ts := time.Now().Add(-ago).UTC().Format(time.RFC3339)
	return asObj(t, `{
		"metadata":{"name":"n1"},
		"spec":{"unschedulable":true,"taints":[{"key":"node.kubernetes.io/unschedulable","effect":"NoSchedule","timeAdded":"`+ts+`"}]}
	}`)
}

func TestNodeUnschedulable_FiresWhenCordonedBeyondThreshold(t *testing.T) {
	node := cordonedNode(t, nodeUnschedulableMinDuration+5*time.Minute)
	if !nodeUnschedulableMatcher().Predicate(node, nil) {
		t.Error("predicate should fire once a Node has been cordoned past the threshold")
	}
}

func TestNodeUnschedulable_DoesNotFireBeforeThreshold(t *testing.T) {
	node := cordonedNode(t, 1*time.Minute) // brief maintenance/drain cordon
	if nodeUnschedulableMatcher().Predicate(node, nil) {
		t.Error("predicate must not fire for a brief cordon within the window")
	}
}

func TestNodeUnschedulable_DoesNotFireWhenSchedulable(t *testing.T) {
	node := asObj(t, `{"metadata":{"name":"n1"},"spec":{"unschedulable":false}}`)
	if nodeUnschedulableMatcher().Predicate(node, nil) {
		t.Error("predicate must not fire for a schedulable node")
	}
}

func TestNodeUnschedulable_DoesNotFireBeforeTaintTimestampPresent(t *testing.T) {
	// The unschedulable taint (our duration anchor) is added asynchronously
	// after spec.unschedulable flips. Until it carries a timeAdded we can't
	// confirm the cordon has outlasted the window, so the matcher must not
	// fire — otherwise every cordon alerts on its first update event.
	node := asObj(t, `{"metadata":{"name":"n1"},"spec":{"unschedulable":true}}`)
	if nodeUnschedulableMatcher().Predicate(node, nil) {
		t.Error("predicate must not fire while the unschedulable taint timestamp is absent")
	}
}

// ---------- node_pressure ----------

func TestNodePressure_FiresOnDiskPressure(t *testing.T) {
	node := asObj(t, `{
		"metadata":{"name":"n1"},
		"status":{"conditions":[
			{"type":"Ready","status":"True"},
			{"type":"DiskPressure","status":"True","lastTransitionTime":"2026-05-08T03:00:00Z"}
		]}
	}`)
	if !nodePressureMatcher().Predicate(node, nil) {
		t.Error("predicate should fire when DiskPressure is True")
	}
}

func TestNodePressure_FiresOnMemoryPressure(t *testing.T) {
	node := asObj(t, `{
		"metadata":{"name":"n1"},
		"status":{"conditions":[{"type":"MemoryPressure","status":"True"}]}
	}`)
	if !nodePressureMatcher().Predicate(node, nil) {
		t.Error("predicate should fire when MemoryPressure is True")
	}
}

func TestNodePressure_DoesNotFireWhenNoPressure(t *testing.T) {
	node := asObj(t, `{
		"metadata":{"name":"n1"},
		"status":{"conditions":[
			{"type":"Ready","status":"True"},
			{"type":"DiskPressure","status":"False"},
			{"type":"MemoryPressure","status":"False"},
			{"type":"PIDPressure","status":"False"}
		]}
	}`)
	if nodePressureMatcher().Predicate(node, nil) {
		t.Error("predicate must not fire when no pressure condition is True")
	}
}

// pressuredNode builds a Node whose `cond` pressure condition is True and
// transitioned at `transitioned` — the value that used to drive the fingerprint.
func pressuredNode(t *testing.T, name, cond, transitioned string) map[string]any {
	t.Helper()
	return asObj(t, `{
		"metadata":{"name":"`+name+`"},
		"status":{"conditions":[
			{"type":"Ready","status":"True"},
			{"type":"`+cond+`","status":"True","lastTransitionTime":"`+transitioned+`"}
		]}
	}`)
}

// A flapping condition must NOT mint a new fingerprint. kubelet fills the disk,
// garbage-collects images and fills it again, so DiskPressure flips True →
// False → True every few minutes and lastTransitionTime moves with it. Because
// the rate limiter is keyed on the fingerprint, the old key defeated the 6h
// RateLimit entirely: one production node produced 7 findings in 53 minutes.
func TestNodePressure_FlappingConditionKeepsOneFingerprint(t *testing.T) {
	m := nodePressureMatcher()
	first := m.FingerprintFn(pressuredNode(t, "n1", "DiskPressure", "2026-05-08T10:27:24Z"))
	// Same node, same condition, transitioned again 8 minutes later.
	second := m.FingerprintFn(pressuredNode(t, "n1", "DiskPressure", "2026-05-08T10:35:04Z"))
	if first != second {
		t.Errorf("flap produced a second fingerprint, so the rate limit is bypassed:\n  %s\n  %s", first, second)
	}
}

// The counterpart to the flap test: once the window rolls, continuing pressure
// is a new finding. Without this, a fingerprint that simply ignored the
// timestamp would pass the flap test too.
func TestNodePressure_LaterWindowIsANewFingerprint(t *testing.T) {
	m := nodePressureMatcher()
	inWindow := m.FingerprintFn(pressuredNode(t, "n1", "DiskPressure", "2026-05-08T10:27:24Z"))
	nextWindow := m.FingerprintFn(pressuredNode(t, "n1", "DiskPressure", "2026-05-08T18:05:00Z"))
	if inWindow == nextWindow {
		t.Error("pressure continuing into a later window must report again")
	}
}

// Two flips either side of a window boundary are deliberately two findings:
// the bucket is the unit of reporting, so this pins where the seam falls.
func TestNodePressure_BucketBoundaryIsRespected(t *testing.T) {
	m := nodePressureMatcher()
	before := m.FingerprintFn(pressuredNode(t, "n1", "DiskPressure", "2026-05-08T11:59:59Z"))
	after := m.FingerprintFn(pressuredNode(t, "n1", "DiskPressure", "2026-05-08T12:00:01Z"))
	if before == after {
		t.Error("flips either side of a 6h boundary belong to different windows")
	}
}

// A Node whose condition carries no parseable lastTransitionTime must still
// produce a usable fingerprint rather than an empty bucket shared by every node.
func TestNodePressure_UnparseableTransitionStillDiffersPerNode(t *testing.T) {
	m := nodePressureMatcher()
	a := m.FingerprintFn(pressuredNode(t, "n1", "DiskPressure", "not-a-timestamp"))
	b := m.FingerprintFn(pressuredNode(t, "n2", "DiskPressure", "not-a-timestamp"))
	if a == b {
		t.Error("fallback bucket must still separate nodes")
	}
}

func TestNodePressure_DifferentNodesDiffer(t *testing.T) {
	m := nodePressureMatcher()
	a := m.FingerprintFn(pressuredNode(t, "n1", "DiskPressure", "2026-05-08T10:27:24Z"))
	b := m.FingerprintFn(pressuredNode(t, "n2", "DiskPressure", "2026-05-08T10:27:24Z"))
	if a == b {
		t.Error("two different nodes must not share a fingerprint")
	}
}

// A node already reporting DiskPressure that ALSO runs out of memory is a new
// problem and must not be suppressed for the rest of the window.
func TestNodePressure_DifferentConditionsDiffer(t *testing.T) {
	m := nodePressureMatcher()
	disk := m.FingerprintFn(pressuredNode(t, "n1", "DiskPressure", "2026-05-08T10:27:24Z"))
	mem := m.FingerprintFn(pressuredNode(t, "n1", "MemoryPressure", "2026-05-08T10:27:24Z"))
	if disk == mem {
		t.Error("different pressure conditions on one node must not share a fingerprint")
	}
}

// The bucket and the rate-limit window have to stay equal. A bucket shorter
// than the window mints a new limiter key before the limit expires and
// re-opens the defect this matcher was fixed for.
func TestNodePressure_BucketMatchesRateLimit(t *testing.T) {
	if got := nodePressureMatcher().RateLimit; got != nodePressureWindow {
		t.Errorf("RateLimit %v must equal nodePressureWindow %v", got, nodePressureWindow)
	}
}

// ---------- pod_unschedulable ----------

// unschedulablePod builds a Pending Pod whose PodScheduled condition has been
// False since `ago` before now.
func unschedulablePod(t *testing.T, ago time.Duration) map[string]any {
	t.Helper()
	ts := time.Now().Add(-ago).UTC().Format(time.RFC3339)
	return asObj(t, `{
		"metadata":{"name":"cpu-hog-0","namespace":"prod"},
		"status":{"phase":"Pending","conditions":[{"type":"PodScheduled","status":"False","reason":"Unschedulable","lastTransitionTime":"`+ts+`"}]}
	}`)
}

func TestPodUnschedulable_FiresBeyondThreshold(t *testing.T) {
	pod := unschedulablePod(t, PodUnschedulableMinDuration+2*time.Minute)
	if !podUnschedulableMatcher().Predicate(pod, nil) {
		t.Error("predicate should fire once a Pod has been unschedulable past the threshold")
	}
}

func TestPodUnschedulable_DoesNotFireBeforeThreshold(t *testing.T) {
	// Brief unschedulable while the autoscaler provisions a node.
	pod := unschedulablePod(t, 2*time.Minute)
	if podUnschedulableMatcher().Predicate(pod, nil) {
		t.Error("predicate must not fire while unschedulable is within the window")
	}
}

func TestPodUnschedulable_DoesNotFireWhenSchedulingGated(t *testing.T) {
	pod := asObj(t, `{
		"metadata":{"name":"job-0","namespace":"batch"},
		"status":{"phase":"Pending","conditions":[{"type":"PodScheduled","status":"False","reason":"SchedulingGated",
			"lastTransitionTime":"2020-01-01T00:00:00Z"}]}
	}`)
	if podUnschedulableMatcher().Predicate(pod, nil) {
		t.Error("a pod held back by scheduling gates waits on purpose; it must not fire")
	}
}

func TestPodUnschedulable_DoesNotFireWhenScheduled(t *testing.T) {
	pod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"conditions":[{"type":"PodScheduled","status":"True"}]}
	}`)
	if podUnschedulableMatcher().Predicate(pod, nil) {
		t.Error("predicate must not fire for a scheduled pod")
	}
}

// ---------- pod_container_config_error ----------

func configErrorPod(t *testing.T, name, rs, reason string) map[string]any {
	t.Helper()
	return asObj(t, `{
		"metadata":{"name":"`+name+`","namespace":"prod",
			"ownerReferences":[{"kind":"ReplicaSet","name":"`+rs+`","controller":true}]},
		"status":{"phase":"Pending","containerStatuses":[
			{"name":"app","image":"r/app:1","ready":false,"restartCount":0,
			 "state":{"waiting":{"reason":"`+reason+`","message":"configmap \"app-config\" not found"}}}
		]}
	}`)
}

func TestPodContainerConfigError_Fires(t *testing.T) {
	m := podContainerConfigErrorMatcher()
	if !m.Predicate(configErrorPod(t, "api-7f9d8c5b6d-x1", "api-7f9d8c5b6d", "CreateContainerConfigError"), nil) {
		t.Error("predicate should fire for a container waiting on CreateContainerConfigError")
	}
	for _, reason := range []string{"ContainerCreating", "CrashLoopBackOff", "ImagePullBackOff", "CreateContainerError"} {
		if m.Predicate(configErrorPod(t, "api-x", "api-7f9d8c5b6d", reason), nil) {
			t.Errorf("predicate must not fire for waiting reason %s", reason)
		}
	}
}

func TestPodContainerConfigError_FiresForInitContainer(t *testing.T) {
	pod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"initContainerStatuses":[
			{"name":"migrate","state":{"waiting":{"reason":"CreateContainerConfigError","message":"secret \"db\" not found"}}}
		]}
	}`)
	if !podContainerConfigErrorMatcher().Predicate(pod, nil) {
		t.Error("an init container that cannot be configured blocks the pod too")
	}
}

func TestPodContainerConfigError_FingerprintIsTheWorkload(t *testing.T) {
	m := podContainerConfigErrorMatcher()
	a := m.FingerprintFn(configErrorPod(t, "api-7f9d8c5b6d-x1", "api-7f9d8c5b6d", "CreateContainerConfigError"))
	b := m.FingerprintFn(configErrorPod(t, "api-7f9d8c5b6d-y2", "api-7f9d8c5b6d", "CreateContainerConfigError"))
	if a != b {
		t.Error("two replicas of one rollout must share a fingerprint")
	}
	if c := m.FingerprintFn(configErrorPod(t, "web-5d6c7b8a9f-z3", "web-5d6c7b8a9f", "CreateContainerConfigError")); c == a {
		t.Error("different workloads must not share a fingerprint")
	}
}

func TestPodContainerConfigError_EvidenceNamesWhatIsMissing(t *testing.T) {
	blocks := containerConfigErrorEnrichBlocks(configErrorPod(t, "api-x", "api-7f9d8c5b6d", "CreateContainerConfigError"), nil, EnrichContext{})
	if len(blocks) != 2 {
		t.Fatalf("blocks = %d; want header + reason", len(blocks))
	}
	if blocks[0]["data"] != "CreateContainerConfigError in container app" {
		t.Errorf("header = %v", blocks[0]["data"])
	}
	if blocks[1]["data"] != `*Reason:* configmap "app-config" not found` {
		t.Errorf("reason = %v", blocks[1]["data"])
	}
}

func TestEngine_FiresContainerConfigError(t *testing.T) {
	eng := NewEngine(Builtins(), time.Now().Add(-time.Hour))
	pod := configErrorPod(t, "api-x", "api-7f9d8c5b6d", "CreateContainerConfigError")
	names := matchNames(eng.Match(IncomingK8sEvent{Operation: "update", Kind: "Pod", Obj: pod, OldObj: pod}))
	if !contains(names, "pod_container_config_error") {
		t.Errorf("matches = %v; want pod_container_config_error", names)
	}
}

// A pod re-sent by the k8s watch's re-check arrives with the same object on
// both sides; once past the wait, it must fire.
func TestEngine_FiresUnschedulableOnRecheck(t *testing.T) {
	eng := NewEngine(Builtins(), time.Now().Add(-time.Hour))
	pod := unschedulablePod(t, PodUnschedulableMinDuration+30*time.Second)
	names := matchNames(eng.Match(IncomingK8sEvent{Operation: "update", Kind: "Pod", Obj: pod, OldObj: pod}))
	if !contains(names, "pod_unschedulable") {
		t.Errorf("matches = %v; want pod_unschedulable", names)
	}
	if again := eng.Match(IncomingK8sEvent{Operation: "update", Kind: "Pod", Obj: pod, OldObj: pod}); len(again) != 0 {
		t.Errorf("the next re-check pass must be rate-limited; got %v", matchNames(again))
	}
}

// ---------- engine integration ----------

func TestEngine_FiresMultipleMatchersForSamePod(t *testing.T) {
	// Pod is BOTH ImagePullBackOff (one container, just transitioned in)
	// AND Crashlooping (another container, restartCount went up). Both
	// matchers should fire — the engine doesn't stop at the first match.
	oldPod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"sidecar","image":"r/sidecar:bad",
			 "state":{"waiting":{"reason":"ContainerCreating"}}},
			{"name":"app","restartCount":4,
			 "state":{"waiting":{"reason":"CrashLoopBackOff"}}}
		]}
	}`)
	newPod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"sidecar","image":"r/sidecar:bad",
			 "state":{"waiting":{"reason":"ImagePullBackOff"}}},
			{"name":"app","restartCount":5,
			 "state":{"waiting":{"reason":"CrashLoopBackOff"}}}
		]}
	}`)
	eng := NewEngine(Builtins(), time.Now().Add(-time.Hour))
	matches := eng.Match(IncomingK8sEvent{Operation: "update", Kind: "Pod", Obj: newPod, OldObj: oldPod})
	names := matchNames(matches)
	if !contains(names, "pod_crash_loop") || !contains(names, "image_pull_backoff") {
		t.Errorf("expected both pod_crash_loop and image_pull_backoff to fire; got %v", names)
	}
}

func TestEngine_RateLimitSuppressesRepeats(t *testing.T) {
	// Two identical transitions back-to-back. First one fires, second is
	// rate-limit-suppressed (10-min window per fingerprint).
	oldPod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"app","restartCount":4,"state":{"waiting":{"reason":"CrashLoopBackOff"}}}
		]}
	}`)
	newPod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"app","restartCount":5,"state":{"waiting":{"reason":"CrashLoopBackOff"}}}
		]}
	}`)
	eng := NewEngine(Builtins(), time.Now().Add(-time.Hour))
	first := eng.Match(IncomingK8sEvent{Operation: "update", Kind: "Pod", Obj: newPod, OldObj: oldPod})
	second := eng.Match(IncomingK8sEvent{Operation: "update", Kind: "Pod", Obj: newPod, OldObj: oldPod})
	if !contains(matchNames(first), "pod_crash_loop") {
		t.Fatal("first event should produce a crash_loop match")
	}
	if contains(matchNames(second), "pod_crash_loop") {
		t.Error("second event within rate-limit window should be suppressed")
	}
}

// TestEngine_RateLimiterSuppressesResyncFlood: kubewatch sends one
// UPDATE per resourceVersion bump for an already-broken Pod (and obj
// always equals oldObj on the wire). The engine's predicate fires every
// time, but the rate-limiter dedupes by (matcher, fingerprint) and the
// second fire inside the 10-min window is suppressed.
func TestEngine_RateLimiterSuppressesResyncFlood(t *testing.T) {
	pod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod","creationTimestamp":"2025-01-01T00:00:00Z"},
		"status":{"containerStatuses":[
			{"name":"app","restartCount":1158,"state":{"waiting":{"reason":"CrashLoopBackOff"}}}
		]}
	}`)
	eng := NewEngine(Builtins(), time.Now())
	first := eng.Match(IncomingK8sEvent{Operation: "update", Kind: "Pod", Obj: pod, OldObj: pod})
	if !contains(matchNames(first), "pod_crash_loop") {
		t.Fatal("first resync must fire crash_loop (rate-limit cache fresh)")
	}
	second := eng.Match(IncomingK8sEvent{Operation: "update", Kind: "Pod", Obj: pod, OldObj: pod})
	if contains(matchNames(second), "pod_crash_loop") {
		t.Error("second resync inside the 10-min window must be suppressed by rate-limiter")
	}
}

func TestEngine_KindFilter(t *testing.T) {
	// Pod-shaped matcher must not fire on a Deployment event.
	deploy := asObj(t, `{"metadata":{"name":"d","namespace":"ns"}}`)
	eng := NewEngine(Builtins(), time.Now().Add(-time.Hour))
	matches := eng.Match(IncomingK8sEvent{Operation: "update", Kind: "Deployment", Obj: deploy})
	for _, n := range matchNames(matches) {
		if strings.HasPrefix(n, "pod_") {
			t.Errorf("Pod matcher %q fired on Deployment event", n)
		}
	}
}

func TestEngine_ReturnsEmptyForNoMatch(t *testing.T) {
	// Healthy Pod → no matchers fire → no Findings emitted (the whole point).
	pod := asObj(t, `{
		"metadata":{"name":"web-0","namespace":"prod"},
		"status":{"containerStatuses":[
			{"name":"app","restartCount":0,
			 "state":{"running":{"startedAt":"2026-05-07T13:00:00Z"}}}
		]}
	}`)
	eng := NewEngine(Builtins(), time.Now().Add(-time.Hour))
	matches := eng.Match(IncomingK8sEvent{Operation: "update", Kind: "Pod", Obj: pod})
	if len(matches) != 0 {
		t.Errorf("healthy Pod should produce 0 matches; got %d: %v", len(matches), matchNames(matches))
	}
}

// ---------- owner-walk ----------

func TestJobFamily(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		// Generated per-run suffixes we actually see in the field.
		{"trivy-image-scan-24e032a5", "trivy-image-scan"},             // 8-hex, our scanner
		{"kube-bench-scan-177dde3a", "kube-bench-scan"},               // 8-hex
		{"blinq-api-healthchecks-29764215", "blinq-api-healthchecks"}, // CronJob unix-minute stamp
		{"grade-astropy--astropy-13398", "grade-astropy--astropy"},    // indexed batch creator
		// Full UUID tail must strip whole, not just its last hex group.
		{"nb-llm-ct-7e4998e5-2e91-4579-989e-16926b6158e1", "nb-llm-ct"},
		// Names that must survive untouched.
		{"nightly-backup", "nightly-backup"},
		{"postgres-15", "postgres-15"}, // short numeric tail is meaningful
		{"migrate-v2", "migrate-v2"},
		{"12345678", "12345678"}, // never strip to empty
		{"", ""},
	} {
		if got := JobFamily(tc.in); got != tc.want {
			t.Errorf("JobFamily(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestResolveOwner_ReplicaSetStripsHash(t *testing.T) {
	pod := asObj(t, `{
		"metadata":{"ownerReferences":[
			{"kind":"ReplicaSet","name":"web-7f9d8c5b6","controller":true}
		]}
	}`)
	o := ResolveOwner(pod)
	if o.Name != "web" || o.Kind != "deployment" {
		t.Errorf("owner = %+v; want {web deployment}", o)
	}
}

func TestResolveOwner_DeploymentPodViaLabel(t *testing.T) {
	// The hash is usually 9 or 10 characters but can be shorter, so its length
	// says nothing: the pod-template-hash label is the exact suffix to strip.
	for _, tc := range []struct{ name, rs, label, want string }{
		{"7-char hash", "payments-api-f5678b6", "f5678b6", "payments-api"},
		{"4-char hash", "payments-api-f567", "f567", "payments-api"},
		{"10-char hash", "oom-worker-7bbdb46cff", "7bbdb46cff", "oom-worker"},
		{"own name ends in a short part", "api-v2-7bbdb46cff", "7bbdb46cff", "api-v2"},
		{"own name ends in a hash-like part", "api-bcdfghjkl-f5678b6", "f5678b6", "api-bcdfghjkl"},
		{"label is not the suffix", "web-7f9d8c5b6", "1234567890", "web"},
		{"no label, short part kept", "api-v2", "", "api-v2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			labels := map[string]any{"app": "x"}
			if tc.label != "" {
				labels["pod-template-hash"] = tc.label
			}
			o := ResolveOwner(map[string]any{"metadata": map[string]any{
				"labels": labels,
				"ownerReferences": []any{
					map[string]any{"kind": "ReplicaSet", "name": tc.rs, "controller": true},
				},
			}})
			if o.Name != tc.want || o.Kind != "deployment" {
				t.Errorf("owner = %+v; want {%s deployment}", o, tc.want)
			}
		})
	}
}

func TestResolveOwner_RolloutPodViaLabel(t *testing.T) {
	// Argo Rollout pods carry rollouts-pod-template-hash instead of
	// pod-template-hash; the RS owner must resolve to the Rollout, not
	// to a (nonexistent) Deployment.
	pod := asObj(t, `{
		"metadata":{
			"labels":{"rollouts-pod-template-hash":"7f9d8c5b6"},
			"ownerReferences":[
				{"kind":"ReplicaSet","name":"web-7f9d8c5b6","controller":true}
			]}
	}`)
	o := ResolveOwner(pod)
	if o.Name != "web" || o.Kind != "rollout" {
		t.Errorf("owner = %+v; want {web rollout}", o)
	}
}

func TestResolveOwner_DaemonSetPassesThrough(t *testing.T) {
	pod := asObj(t, `{
		"metadata":{"ownerReferences":[
			{"kind":"DaemonSet","name":"node-agent","controller":true}
		]}
	}`)
	o := ResolveOwner(pod)
	if o.Name != "node-agent" || o.Kind != "daemonset" {
		t.Errorf("owner = %+v; want {node-agent daemonset}", o)
	}
}

func TestResolveOwner_BarePod(t *testing.T) {
	pod := asObj(t, `{"metadata":{"name":"naked"}}`)
	o := ResolveOwner(pod)
	if o.Name != "" || o.Kind != "" {
		t.Errorf("bare Pod owner should be zero; got %+v", o)
	}
}

func TestResolveOwner_PrefersControllerRef(t *testing.T) {
	// Multiple ownerRefs — only the controller=true one wins (k8s convention).
	pod := asObj(t, `{
		"metadata":{"ownerReferences":[
			{"kind":"DaemonSet","name":"unrelated","controller":false},
			{"kind":"ReplicaSet","name":"web-7f9d8c5b6","controller":true}
		]}
	}`)
	o := ResolveOwner(pod)
	if o.Name != "web" || o.Kind != "deployment" {
		t.Errorf("expected controller ref to win; got %+v", o)
	}
}

// ---------- helpers ----------

func matchNames(ms []Match) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = m.Spec.Name
	}
	return out
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

func itoa(n int) string {
	// avoid pulling in strconv just for tests where the values are small
	// digit-by-digit serialise (tests use restartCount 1-9 and a few 100s)
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
