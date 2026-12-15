package triggers

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

// Builtins returns the default matcher set the agent ships with.
// Order doesn't matter — the engine evaluates every matcher
// independently and emits one Match per fired trigger (a Pod can be
// both ImagePullBackOff and later CrashLoopBackOff and produce both).
//
// New matchers added here automatically participate in the engine. When
// stage 2.3 ships DB-stored playbook config, this list moves into a
// per-tenant pull from the api-server; the matcher SHAPE doesn't change.
func Builtins() []MatcherSpec {
	out := []MatcherSpec{
		podCrashLoopMatcher(),
		podOOMKilledMatcher(),
		imagePullBackoffMatcher(),
		podContainerConfigErrorMatcher(),
		jobFailureMatcher(),
		nodeNotReadyMatcher(),
		nodeUnschedulableMatcher(),
		nodePressureMatcher(),
		podUnschedulableMatcher(),
		serviceNoEndpointsMatcher(),
	}
	// One matcher per babysitter-watched kind. We register them as
	// separate specs (rather than `Kind: "Any"` with an in-predicate
	// kind switch) so the engine's cheap kind-filter still drops events
	// for the wrong kind before we touch the diff machinery.
	for _, kind := range []string{"Deployment", "DaemonSet", "StatefulSet", "Ingress", "Rollout"} {
		out = append(out, babysitterChangeMatcher(kind))
	}
	// ConfigMaps get their own spec: the payload lives in data /
	// binaryData, so the babysitter kinds' "spec"-rooted diff filter
	// never produces a diff for one.
	out = append(out, configMapChangeMatcher())
	return out
}

// ------- Pod CrashLoopBackOff -------

// podCrashLoopMatcher implements PodCrashLoopTrigger: fires when any
// container is in waiting state with reason CrashLoopBackOff AND has
// restarted at least `restart_count` times (default 2). Operation=UPDATE
// only — kubewatch sees CrashLoopBackOff as an UPDATE.
//
// Note on de-dup: we used to require `obj.restartCount > oldObj.restartCount`
// to detect a real transition vs. a kubewatch resync re-emit. That doesn't
// work — kubewatch's UpdateFunc shares one closure-scoped `var newEvent
// Event` (kubewatch/pkg/controller/controller.go:787) and the K8s informer
// passes `old`/`new` as references that often share underlying memory.
// Live capture confirms: every kubewatch UPDATE for a CrashLoopBackOff
// Pod has obj.restartCount == oldObj.restartCount, so the transition gate
// suppressed every real event.
//
// Rate limit: 1h per owner, cleared early when the workload recovers
// (RecoveryPredicate below). A Pod stuck in CrashLoopBackOff fires ~1
// Finding per hour; a Pod that recovers and breaks again fires as soon
// as it breaks again.
//
// Two earlier shapes, and why neither worked:
//
//   - restartCount/5 bucket + 10m rate limit: a fast-crashing Pod (5
//     restarts every ~10m) advanced the bucket every window and produced
//     20+ findings in 6h.
//   - wall-clock hour bucket in the fingerprint (mirroring
//     podOOMKilledMatcher): pinned re-fire to the clock rather than to
//     the failure. Two crashes straddling :00 produced two Findings
//     minutes apart, while a genuine recover-then-crash-again in the
//     middle of an hour produced none at all. Observed live: findings at
//     09:41 and 10:01 for one Deployment, then nothing for the rest of
//     the hour.
//
// The bucket is gone, so the fingerprint is (namespace, owner) and can
// be reconstructed from a healthy Pod — which is what makes the recovery
// reset possible. Nothing downstream depended on the bucket: the
// collector normalizes this aggregation key's fingerprint to owner level
// on ingest anyway.
func podCrashLoopMatcher() MatcherSpec {
	const minRestarts = 2
	return MatcherSpec{
		Name:           "pod_crash_loop",
		Kind:           "Pod",
		Operations:     []string{"update"},
		AggregationKey: "report_crash_loop",
		Priority:       "HIGH",
		FindingType:    "issue",
		RateLimit:      time.Hour,
		Predicate: func(obj, _ map[string]any) bool {
			for _, cs := range podContainerStatuses(obj) {
				st, _ := cs["state"].(map[string]any)
				w, _ := st["waiting"].(map[string]any)
				if w == nil {
					continue
				}
				if reason, _ := w["reason"].(string); reason != "CrashLoopBackOff" {
					continue
				}
				rc, _ := cs["restartCount"].(float64)
				if int(rc) >= minRestarts {
					return true
				}
			}
			return false
		},
		RecoveryPredicate: func(obj, _ map[string]any) bool {
			return podCrashLoopRecovered(obj)
		},
		FingerprintFn: podCrashLoopFingerprint,
		EnrichBlocks:  crashLoopEnrichBlocks,
	}
}

// podCrashLoopFingerprint identifies the workload, not the episode and
// not the Pod: every replica of a Deployment crashing on the same bad
// image is one problem, and the Pod name changes on every recreate.
// Shared by the fire path and the recovery path — both must derive the
// same key from the same Pod or the reset can't find the record to
// clear, so it reads nothing that only a crashing Pod carries.
func podCrashLoopFingerprint(obj map[string]any) string {
	ns, name := metaNS(obj), metaName(obj)
	if owner := ResolveOwner(obj); owner.Name != "" {
		name = owner.Name
	}
	return fp("report_crash_loop", ns, name)
}

// podCrashLoopStableWindow is how long every container has to have been
// running before we call a Pod recovered and drop the rate-limit record.
//
// It exists because CrashLoopBackOff is intermittent by construction:
// the kubelet restarts the container, it runs (and briefly reports
// ready) until it crashes, then goes back to waiting. So "not in
// CrashLoopBackOff right now" is true for part of every backoff cycle,
// and resetting on that would re-fire the matcher every few minutes —
// worse than the bug this fixes. The container must survive longer than
// the crash cycle for the reset to mean anything.
//
// 10m is comfortably past the kubelet's 5m backoff ceiling, so a Pod
// that is still only cycling can't clear it.
const podCrashLoopStableWindow = 10 * time.Minute

// podCrashLoopRecovered reports whether the Pod has been healthy long
// enough that a later CrashLoopBackOff is a new problem rather than a
// continuation of the one we already reported.
//
// Every regular container must be ready and running, with a
// state.running.startedAt at least podCrashLoopStableWindow old. The
// startedAt check doubles as a restart check without needing the
// previous object: the kubelet stamps a fresh startedAt on every
// container start, so a Pod that restarted a minute ago cannot pass it.
//
// Init containers are deliberately not inspected — they terminate
// successfully in a healthy Pod, so requiring them to be running would
// never pass. An init container stuck crashlooping still fails this
// check, because the regular containers behind it are waiting on
// PodInitializing rather than running.
func podCrashLoopRecovered(obj map[string]any) bool {
	if obj == nil {
		return false
	}
	statuses := podRegularContainerStatuses(obj)
	if len(statuses) == 0 {
		// No container statuses at all: a Pod that hasn't been scheduled
		// or admitted yet. Unknown, not healthy — leave suppression as is.
		return false
	}
	for _, cs := range statuses {
		if ready, _ := cs["ready"].(bool); !ready {
			return false
		}
		st, _ := cs["state"].(map[string]any)
		running, _ := st["running"].(map[string]any)
		if running == nil {
			return false
		}
		startedAt, _ := running["startedAt"].(string)
		since, ok := durationSinceRFC3339(startedAt)
		if !ok || since < podCrashLoopStableWindow {
			return false
		}
	}
	return true
}

// crashLoopEnrichBlocks builds the markdown blocks report_crash_loop
// attaches to the Finding. For every container currently waiting with
// restartCount ≥ 1 it emits, in order:
//
//   - "*<name>* restart count: <count>"
//   - "*<name>* waiting reason: <reason>"            (when state.waiting set)
//   - "*<name>* termination reason: <reason>"        (state.terminated)
//   - "*<name>* termination reason: <reason>"        (lastState.terminated)
//
// The legacy enricher additionally shipped the previous container's logs
// as a FileBlock via pod.get_logs(previous=True). EnrichBlocks is a pure
// (obj, oldObj) function with no K8s API access, so the logs file is
// omitted here — closing it requires a relay-side enricher (plan §5b
// stage 2.2). The markdown blocks alone match what the UI's
// per-aggregation_key rendering already expects for `report_crash_loop`
// findings.
func crashLoopEnrichBlocks(obj, _ map[string]any, ec EnrichContext) []EvidenceBlock {
	if obj == nil {
		return nil
	}
	var blocks []EvidenceBlock
	for _, cs := range podContainerStatuses(obj) {
		name, _ := cs["name"].(string)
		st, _ := cs["state"].(map[string]any)
		// "Crashed" predicate: state.waiting set AND restartCount >= 1.
		if _, hasWaiting := st["waiting"].(map[string]any); !hasWaiting {
			continue
		}
		rc, _ := cs["restartCount"].(float64)
		if int(rc) < 1 {
			continue
		}
		if name == "" {
			continue
		}
		blocks = append(blocks, markdownBlock(fmt.Sprintf("*%s* restart count: %d", name, int(rc))))
		if w, _ := st["waiting"].(map[string]any); w != nil {
			if reason, _ := w["reason"].(string); reason != "" {
				blocks = append(blocks, markdownBlock(fmt.Sprintf("*%s* waiting reason: %s", name, reason)))
			}
		}
		if t, _ := st["terminated"].(map[string]any); t != nil {
			if reason, _ := t["reason"].(string); reason != "" {
				blocks = append(blocks, markdownBlock(fmt.Sprintf("*%s* termination reason: %s", name, reason)))
			}
		}
		if ls, _ := cs["lastState"].(map[string]any); ls != nil {
			if t, _ := ls["terminated"].(map[string]any); t != nil {
				if reason, _ := t["reason"].(string); reason != "" {
					blocks = append(blocks, markdownBlock(fmt.Sprintf("*%s* termination reason: %s", name, reason)))
				}
			}
		}
	}
	return blocks
}

// markdownBlock builds the structured-data shape for MarkdownBlock.
// additional_info is nil for this enricher (only set for
// callback/header/list).
func markdownBlock(text string) EvidenceBlock {
	return EvidenceBlock{
		"type":            "markdown",
		"data":            text,
		"additional_info": nil,
	}
}

// ------- Pod OOMKilled -------

// oomFreshWindow is how old an OOM kill may be and still fire. It is
// tied to the matcher's 1h rate limit: a kill is past this window by the
// time its owner's suppression expires, so one kill fires once per agent
// run however many times the Pod is re-observed. (A node clock running
// ahead of the agent's can let it fire a second time; that repeat carries
// the same occurrence key, so it updates the existing event.) It also
// covers agent downtime of up to an hour — a kill that happened while the
// agent was restarting or being upgraded is still reported once it comes
// back.
const oomFreshWindow = time.Hour

// podOOMKilledMatcher implements PodOomKilledTrigger: fires when a
// container's *most recent* termination was OOMKilled — state.terminated
// when the container is still down, lastState.terminated once it has
// restarted — and that kill is recent. An OOM in lastState that a later
// non-OOM termination has superseded does not fire (see
// containerOOMTermination).
//
// The recency check is what stops an old kill from firing again: the
// status keeps the OOM in lastState for as long as the container keeps
// running, and every later Pod update (an eviction, a probe flip, a
// label change) carries it. Same kubewatch oldObj/obj pointer-aliasing
// problem as pod_crash_loop, so we can't detect the transition itself.
//
// Each fire carries the kill as its occurrence key, so a kill re-reported
// after an agent restart (the rate limiter is in memory) lands on the
// event it already created instead of minting a new one.
func podOOMKilledMatcher() MatcherSpec {
	return podOOMKilledMatcherAt(time.Now)
}

func podOOMKilledMatcherAt(now func() time.Time) MatcherSpec {
	return MatcherSpec{
		Name:           "pod_oom_killed",
		Kind:           "Pod",
		Operations:     []string{"update"},
		AggregationKey: "pod_oom_killer_enricher",
		Priority:       "HIGH",
		FindingType:    "issue",
		RateLimit:      time.Hour,
		Predicate: func(obj, _ map[string]any) bool {
			// Fire on either a current (state.terminated) or a prior
			// (lastState.terminated) OOMKilled. A restartPolicy:Never pod or
			// a Job OOMs once and records it in state.terminated with an empty
			// lastState — checking only lastState missed those entirely.
			// mostRecentOOMKilledContainerStatus applies the same
			// most-recent-termination rule the enricher uses, so the fire
			// predicate and the enrichment stay consistent.
			cs := mostRecentOOMKilledContainerStatus(obj)
			if cs == nil {
				return false
			}
			_, ts := containerOOMTermination(cs)
			finishedAt, err := time.Parse(time.RFC3339, ts)
			if err != nil {
				// The kubelet always sets finishedAt on a termination; one
				// without it is malformed status, not an old kill. Fire —
				// the rate limit still bounds it.
				return true
			}
			// A finishedAt ahead of our clock is node clock skew, not age.
			return now().Sub(finishedAt) <= oomFreshWindow
		},
		FingerprintFn: func(obj map[string]any) string {
			ns, name := metaNS(obj), metaName(obj)
			owner := ResolveOwner(obj)
			if owner.Name != "" {
				name = owner.Name
			}
			// One fingerprint per workload, paired with the 1h rate limit:
			// a Pod stuck OOMing produces ~1 fire/hour, and each fire is a
			// new kill because the predicate drops old ones.
			return fp("pod_oom_killer_enricher", ns, name)
		},
		OccurrenceKeyFn: oomOccurrenceKey,
		EnrichBlocks:    oomKilledEnrichBlocks,
	}
}

// oomKilledEnrichBlocks builds the TableBlock pod_oom_killer_enricher
// attaches to the Finding: pod / namespace / node + the OOM-killed
// container's name, memory requests/limits, and
// terminated.startedAt/finishedAt timestamps.
//
// The legacy enricher additionally fetched the Node and reported
// "Node allocated memory" as a row. We can't reach the K8s API from
// EnrichBlocks (it's a pure (obj, oldObj) function), so that row is
// omitted here — the caller still gets every Pod-derivable field.
// Closing that gap requires a relay-side enricher (plan §5b stage 2.2);
// for the trigger-emitted Finding, the rest of the table is enough for
// the UI's existing per-aggregation_key rendering.
func oomKilledEnrichBlocks(obj, _ map[string]any, ec EnrichContext) []EvidenceBlock {
	if obj == nil {
		return nil
	}
	cs := mostRecentOOMKilledContainerStatus(obj)
	if cs == nil {
		return nil
	}
	rows := [][]string{
		{"Pod", metaName(obj)},
		{"Namespace", metaNS(obj)},
	}
	if node := podNodeName(obj); node != "" {
		rows = append(rows, []string{"Node Name", node})
	}
	cName, _ := cs["name"].(string)
	if cName != "" {
		rows = append(rows, []string{"Container name", cName})
		req, lim := containerMemoryResourcesMB(obj, cName)
		memReq := "No request"
		if req > 0 {
			memReq = fmt.Sprintf("%dMB request", req)
		}
		memLim := "No limit"
		if lim > 0 {
			memLim = fmt.Sprintf("%dMB limit", lim)
		}
		rows = append(rows, []string{"Container memory", memReq + ", " + memLim})
	}
	// Pull timestamps from whichever terminated state the most-recent-OOM
	// scan picked (state preferred over lastState — same precedence
	// pod_most_recent_oom_killed_container applies).
	if t, _ := containerOOMTermination(cs); t != nil {
		if v, _ := t["startedAt"].(string); v != "" {
			rows = append(rows, []string{"Container started at", v})
		}
		if v, _ := t["finishedAt"].(string); v != "" {
			rows = append(rows, []string{"Container finished at", v})
		}
	}

	rowsAny := make([]any, len(rows))
	for i, r := range rows {
		rowsAny[i] = []any{r[0], r[1]}
	}
	return []EvidenceBlock{{
		"type": "table",
		"data": map[string]any{
			"table_name":       "*Pod and Node OOMKilled data*",
			"headers":          []any{"field", "value"},
			"rows":             rowsAny,
			"column_renderers": map[string]any{},
		},
		"additional_info": nil,
	}}
}

// ------- Image pull backoff -------

// imagePullBackoffMatcher fires when any container is currently in
// ImagePullBackOff or ErrImagePull. Same kubewatch pointer-aliasing
// caveat as pod_crash_loop — we can't rely on oldObj→obj transition
// detection. The fingerprint (`owner, image`) dedupes: distinct bad
// images each fire once per 10-min window.
func imagePullBackoffMatcher() MatcherSpec {
	return MatcherSpec{
		Name:           "image_pull_backoff",
		Kind:           "Pod",
		Operations:     []string{"update"},
		AggregationKey: "image_pull_backoff_reporter",
		Priority:       "MEDIUM",
		FindingType:    "issue",
		RateLimit:      10 * time.Minute,
		Predicate: func(obj, _ map[string]any) bool {
			return len(containersInImagePullBackoff(obj)) > 0
		},
		FingerprintFn: func(obj map[string]any) string {
			ns, name := metaNS(obj), metaName(obj)
			owner := ResolveOwner(obj)
			if owner.Name != "" {
				name = owner.Name
				// A Pod owned by a Job resolves to that Job, whose name
				// carries a per-run suffix — so a creator that runs one Job
				// per unit of work (our image scanner: one Job per image)
				// produced a brand-new fingerprint every run and never
				// chained. Collapse to the job family (#36647).
				if owner.Kind == "job" {
					name = JobFamily(name)
				}
			}
			// Include the bad image — different bad images on the same
			// workload should be distinct Findings (operator just typo'd
			// one container, the rest are fine). This also keeps per-image
			// resolution after the job-family collapse above: one scan Job
			// family with two bad images is still two Findings.
			image := firstFailingImage(obj)
			return fp("image_pull_backoff_reporter", ns, name, image)
		},
		EnrichBlocks: imagePullBackoffEnrichBlocks,
	}
}

// imagePullBackoffEnrichBlocks builds the HeaderBlock + MarkdownBlock pair
// image_pull_backoff_reporter attaches per failing container:
//
//   - "ImagePullBackOff in container <name>"  (header)
//   - "*Image:* <image>"                       (markdown)
//
// The legacy enricher additionally called the K8s Events API and ran an
// ImagePullBackoffInvestigator over Warning/Failed events to classify the
// reason (RepoDoesntExist / NotAuthorized / ImageDoesntExist / TagNotFound)
// and emit a "*Reason:* X" or "*Possible reasons:* …" markdown.
// EnrichBlocks is a pure (obj, oldObj) function with no API access, so
// the investigator block is omitted here — closing it requires a
// relay-side enricher (plan §5b stage 2.2). The header + image lines
// alone match what the UI's per-aggregation_key rendering already expects.
func imagePullBackoffEnrichBlocks(obj, _ map[string]any, ec EnrichContext) []EvidenceBlock {
	if obj == nil {
		return nil
	}
	var blocks []EvidenceBlock
	for _, cs := range podContainerStatuses(obj) {
		st, _ := cs["state"].(map[string]any)
		w, _ := st["waiting"].(map[string]any)
		if w == nil {
			continue
		}
		reason, _ := w["reason"].(string)
		// Both ImagePullBackOff and ErrImagePull count (same as
		// get_image_pull_backoff_container_statuses). The matcher's
		// predicate uses the same set, so the enricher must too —
		// otherwise the trigger fires with no blocks.
		if reason != "ImagePullBackOff" && reason != "ErrImagePull" {
			continue
		}
		name, _ := cs["name"].(string)
		image, _ := cs["image"].(string)
		if name == "" {
			continue
		}
		blocks = append(blocks,
			headerBlock(fmt.Sprintf("ImagePullBackOff in container %s", name)),
			markdownBlock(fmt.Sprintf("*Image:* %s", image)),
		)
	}
	return blocks
}

// ------- Pod CreateContainerConfigError -------

// podContainerConfigErrorMatcher fires when any container is waiting with
// reason CreateContainerConfigError: the kubelet could not build the
// container's configuration, most often because a ConfigMap or Secret (or a
// key in one) that the pod reads through env or envFrom does not exist. It
// also covers a runAsNonRoot check the image fails. A missing ConfigMap or
// Secret mounted as a volume shows up as FailedMount instead and is not
// matched here.
//
// Fires on the first update that shows the reason, like image_pull_backoff:
// the kubelet writes it once and then retries without changing the Pod. The
// fingerprint is the workload, so every replica of one bad rollout is one
// Finding.
func podContainerConfigErrorMatcher() MatcherSpec {
	return MatcherSpec{
		Name:           "pod_container_config_error",
		Kind:           "Pod",
		Operations:     []string{"update"},
		AggregationKey: "pod_container_config_error",
		Priority:       "MEDIUM",
		FindingType:    "issue",
		RateLimit:      10 * time.Minute,
		Predicate: func(obj, _ map[string]any) bool {
			return len(containersInConfigError(obj)) > 0
		},
		FingerprintFn: func(obj map[string]any) string {
			name := metaName(obj)
			if owner := ResolveOwner(obj); owner.Name != "" {
				name = owner.Name
				if owner.Kind == "job" {
					name = JobFamily(name)
				}
			}
			return fp("pod_container_config_error", metaNS(obj), name)
		},
		EnrichBlocks: containerConfigErrorEnrichBlocks,
	}
}

// containerConfigError is one container waiting on CreateContainerConfigError.
type containerConfigError struct {
	name    string
	message string // the kubelet's, e.g. `configmap "app-config" not found`
}

// containersInConfigError returns, in status order, the containers waiting
// with reason CreateContainerConfigError and the kubelet's message for each.
func containersInConfigError(obj map[string]any) []containerConfigError {
	var out []containerConfigError
	if obj == nil {
		return out
	}
	for _, cs := range podContainerStatuses(obj) {
		st, _ := cs["state"].(map[string]any)
		w, _ := st["waiting"].(map[string]any)
		if reason, _ := w["reason"].(string); reason != "CreateContainerConfigError" {
			continue
		}
		name, _ := cs["name"].(string)
		msg, _ := w["message"].(string)
		out = append(out, containerConfigError{name: name, message: msg})
	}
	return out
}

// containerConfigErrorEnrichBlocks attaches, per failing container, a header
// naming it and the kubelet's message (e.g. `configmap "app-config" not
// found`), which names what is missing.
func containerConfigErrorEnrichBlocks(obj, _ map[string]any, _ EnrichContext) []EvidenceBlock {
	var blocks []EvidenceBlock
	for _, c := range containersInConfigError(obj) {
		blocks = append(blocks, headerBlock(fmt.Sprintf("CreateContainerConfigError in container %s", c.name)))
		if c.message != "" {
			blocks = append(blocks, markdownBlock(fmt.Sprintf("*Reason:* %s", c.message)))
		}
	}
	return blocks
}

// headerBlock builds the structured-data shape for HeaderBlock.
// additional_info is nil — only set for callback/list blocks.
func headerBlock(text string) EvidenceBlock {
	return EvidenceBlock{
		"type":            "header",
		"data":            text,
		"additional_info": nil,
	}
}

// ------- Job failure (transition) -------

// jobFailureMatcher implements JobFailedTrigger: fires only on the
// transition into Failed (the new obj has a
// `status.conditions[].type=Failed` and the old obj did not). Without
// the transition gate we'd fire repeatedly for as long as the failed
// Job lingers in the cluster.
func jobFailureMatcher() MatcherSpec {
	return MatcherSpec{
		Name:           "job_failure",
		Kind:           "Job",
		Operations:     []string{"update"},
		AggregationKey: "job_failure",
		Priority:       "MEDIUM",
		FindingType:    "issue",
		// Was 0 ("terminal — fingerprint by UID is enough"). That reasoning
		// depended on the UID making every run unique; now that runs of the
		// same job share a fingerprint, leaving this unlimited would re-emit
		// for as long as the failed Job lingers. The transition gate cannot be
		// relied on to prevent that either — same kubewatch pointer-aliasing
		// caveat as pod_crash_loop, and prod shows single failed Jobs emitting
		// ~68 times. The occurrence chain still counts every repeat; this only
		// bounds emission rate.
		RateLimit: 10 * time.Minute,
		Predicate: func(obj, oldObj map[string]any) bool {
			return jobHasFailedCondition(obj) && !jobHasFailedCondition(oldObj)
		},
		FingerprintFn: func(obj map[string]any) string {
			ns := metaNS(obj)
			// Prefer the CronJob parent — the watched object here is the Job
			// itself, so its ownerReferences carry the CronJob when there is
			// one. A directly-created Job has no owner to walk, and its own
			// name is unique per run, so fall back to the job family.
			// Keying on metadata.uid (the previous behaviour) made every run
			// a distinct problem and stopped the occurrence chain from ever
			// forming (#36647).
			name := metaName(obj)
			if owner := ResolveOwner(obj); owner.Name != "" {
				name = owner.Name
			} else {
				name = JobFamily(name)
			}
			return fp("job_failure", ns, name)
		},
	}
}

// ------- Node NotReady (sustained) -------

// nodeNotReadyMinDuration is how long a Node must continuously report
// Ready=False before it's worth a Finding. Short-lived NotReady is
// expected churn — spot/preemptible reclaim, autoscaler scale-down, and
// graceful-shutdown drains all flip a Node NotReady for well under a
// minute right before it's deleted. Only a Node that stays NotReady past
// this window is a real, still-present problem.
const nodeNotReadyMinDuration = 15 * time.Minute

// nodeNotReadyMatcher fires when a Node has been Ready=False for at least
// nodeNotReadyMinDuration. This is level-triggered, not edge-triggered:
// the predicate re-evaluates true on every heartbeat once the window is
// crossed, so the RateLimit window (keyed on the per-episode fingerprint)
// keeps a long outage from re-firing on each kubelet update. A Node that's
// reclaimed quickly is deleted before the window elapses and never fires.
func nodeNotReadyMatcher() MatcherSpec {
	return MatcherSpec{
		Name:           "node_not_ready",
		Kind:           "Node",
		Operations:     []string{"update"},
		AggregationKey: "node_not_ready",
		Priority:       "HIGH",
		FindingType:    "issue",
		// One fire per outage episode; re-fire only if it's still NotReady
		// 6h later (the fingerprint pins the episode via lastTransitionTime).
		RateLimit: 6 * time.Hour,
		Predicate: func(obj, _ map[string]any) bool {
			if nodeReadyStatus(obj) != "False" {
				return false
			}
			ts := nodeReadyLastTransition(obj)
			since, ok := durationSinceRFC3339(ts)
			if !ok {
				return false
			}
			return since >= nodeNotReadyMinDuration
		},
		FingerprintFn: func(obj map[string]any) string {
			name := metaName(obj)
			// lastTransitionTime pins the NotReady episode: a Node that
			// recovers and fails again gets a distinct fingerprint (and
			// thus a distinct Finding) rather than reusing this one.
			ts := nodeReadyLastTransition(obj)
			return fp("node_not_ready", name, ts)
		},
	}
}

// nodeUnschedulableMinDuration skips brief operator cordons — drains,
// upgrades and maintenance flip a Node unschedulable for a few minutes. Only
// a Node left cordoned past this window is worth a Finding.
const nodeUnschedulableMinDuration = 15 * time.Minute

// nodeUnschedulableMatcher fires when a Node has been cordoned
// (spec.unschedulable=true) for at least nodeUnschedulableMinDuration. There
// is no Prometheus equivalent for cordon, so the agent is the only source.
// The cordon episode is pinned in the fingerprint via the unschedulable
// taint's timeAdded, so a re-cordon after an uncordon gets a fresh Finding.
func nodeUnschedulableMatcher() MatcherSpec {
	return MatcherSpec{
		Name:           "node_unschedulable",
		Kind:           "Node",
		Operations:     []string{"update"},
		AggregationKey: "node_unschedulable",
		Priority:       "MEDIUM",
		FindingType:    "issue",
		RateLimit:      6 * time.Hour,
		Predicate: func(obj, _ map[string]any) bool {
			if !nodeUnschedulable(obj) {
				return false
			}
			// The node.kubernetes.io/unschedulable taint (our duration anchor)
			// is added asynchronously by the node controller after
			// spec.unschedulable flips, so on the first cordon update it may
			// be absent. Don't fire until we can read timeAdded and confirm the
			// cordon has outlasted the window — otherwise a routine drain or
			// upgrade fires immediately on the first update event.
			ts := nodeUnschedulableSince(obj)
			if ts == "" {
				return false
			}
			since, ok := durationSinceRFC3339(ts)
			if !ok {
				return false
			}
			return since >= nodeUnschedulableMinDuration
		},
		FingerprintFn: func(obj map[string]any) string {
			return fp("node_unschedulable", metaName(obj), nodeUnschedulableSince(obj))
		},
	}
}

// nodePressureWindow is both the rate-limit window and the fingerprint bucket
// for node_pressure. They MUST stay equal: the limiter is keyed on the
// fingerprint, so a bucket shorter than the window would mint a new key before
// the limit expired and defeat it again.
const nodePressureWindow = 6 * time.Hour

// nodePressureMatcher fires when a Node reports Disk/Memory/PID pressure
// (kubelet is reclaiming or evicting). The condition is read straight off the
// watched Node object (KSM-derived, not node-exporter), so it survives a
// degraded Prometheus rule engine — the failure mode that lets the upstream
// KubeNodePressure rule miss it under load.
//
// Fingerprinted by TIME BUCKET, not by the condition's lastTransitionTime.
// Pressure is a RECURRING condition, not an episode: kubelet fills the disk,
// garbage-collects images, and fills it again, so DiskPressure flips True →
// False → True continuously. lastTransitionTime moves on every flip, which
// minted a new fingerprint each time — and since the rate limiter is keyed on
// spec.Name+":"+fingerprint (engine.go), the RateLimit below never engaged.
// Measured on production: one node produced 7 findings in 53 minutes against
// a 6h limit, and across 30 days node_pressure averaged 7.7 findings per node
// over 42 nodes.
//
// This is why it does NOT get the dwell guard its neighbours use
// (nodeNotReadyMinDuration and friends). A 15-minute minimum would silence a
// node flapping every 8 minutes — exactly the node most worth alerting on,
// since the pressure there is real and continuous. The condition belongs with
// report_crash_loop and pod_oom_killed, which are also "keeps happening"
// signals bucketed by time, rather than with node_not_ready / cordon, which
// are genuine single episodes.
//
// The bucket matches RateLimit so the two agree: at most one finding per node
// per condition per window, whether the condition flaps or holds. `cond` stays
// in the key so a node that develops a SECOND kind of pressure still reports
// promptly instead of being suppressed for the rest of the window.
func nodePressureMatcher() MatcherSpec {
	return MatcherSpec{
		Name:           "node_pressure",
		Kind:           "Node",
		Operations:     []string{"update"},
		AggregationKey: "node_pressure",
		Priority:       "HIGH",
		FindingType:    "issue",
		RateLimit:      nodePressureWindow,
		Predicate: func(obj, _ map[string]any) bool {
			return activeNodePressure(obj) != ""
		},
		FingerprintFn: func(obj map[string]any) string {
			cond := activeNodePressure(obj)
			// Bucket the condition's OWN transition time, truncated to the
			// window -- not wall-clock now. A fingerprint has to be a function
			// of the object observed: bucketing on now() would collapse a
			// backlog replayed after a restart into whichever window the
			// catch-up happened to run in, and would make this untestable
			// (two calls in one test always share the same now()).
			//
			// Flaps inside a window truncate to the same bucket, so they stay
			// one finding. A condition that simply HOLDS keeps one stable
			// fingerprint, so the RateLimit expires and re-fires it against
			// the same key -- the re-fire behaviour node_not_ready documents.
			bucket := time.Now().UTC().Truncate(nodePressureWindow).Unix()
			if t, err := time.Parse(time.RFC3339, nodeConditionLastTransition(obj, cond)); err == nil {
				bucket = t.UTC().Truncate(nodePressureWindow).Unix()
			}
			return fp("node_pressure", metaName(obj), cond, fmt.Sprintf("b%d", bucket))
		},
	}
}

// PodUnschedulableMinDuration is how long a Pod must stay unschedulable
// before it's worth a Finding. A minute or two of PodScheduled=False is
// normal while cluster-autoscaler / Karpenter provisions a node, so we wait
// past most scale-ups; a slow node boot can still raise a Finding. A Pod
// stuck Pending stops changing after the scheduler's first attempt, so the
// predicate is re-run on it by the k8s watch's re-check (pkg/k8swatch,
// Config.RecheckInterval), not by a change to the Pod.
const PodUnschedulableMinDuration = 3 * time.Minute

// podUnschedulableMatcher fires when a Pod's PodScheduled condition has been
// False (no node fits — insufficient resources, affinity, taints) for at
// least PodUnschedulableMinDuration. Pods that are scheduled but slow to
// start (image pull, init, PVC) have PodScheduled=True and are handled by
// other matchers, so they're excluded here.
func podUnschedulableMatcher() MatcherSpec {
	return MatcherSpec{
		Name:           "pod_unschedulable",
		Kind:           "Pod",
		Operations:     []string{"update"},
		AggregationKey: "pod_unschedulable",
		Priority:       "HIGH",
		FindingType:    "issue",
		RateLimit:      6 * time.Hour,
		Predicate: func(obj, _ map[string]any) bool {
			ok, ts := podScheduledFalse(obj)
			if !ok {
				return false
			}
			since, parsed := durationSinceRFC3339(ts)
			if !parsed {
				return false
			}
			return since >= PodUnschedulableMinDuration
		},
		FingerprintFn: func(obj map[string]any) string {
			name := metaName(obj)
			if owner := ResolveOwner(obj); owner.Name != "" {
				name = owner.Name
			}
			_, ts := podScheduledFalse(obj)
			return fp("pod_unschedulable", metaNS(obj), name, ts)
		},
	}
}

// ------- Babysitter (config-change with diff) -------

// babysitterChangeMatcher implements resource_babysitter. Fires
// on UPDATE when the diff between obj and oldObj contains at least one
// monitored field (default: "spec" + sub-paths) that isn't in the
// omitted list (status, metadata.generation, .resourceVersion,
// .managedFields). Emits aggregation_key
// "ConfigurationChange/KubernetesResource/Change"
// (FindingAggregationKey.CONFIGURATION_CHANGE_KUBERNETES_RESOURCE_CHANGE).
//
// Unlike the "drop without diff body is useless" concern flagged in
// stage-2.1 planning, this matcher computes the diff in the agent and
// attaches it as a `markdown` evidence block via EnrichBlocks. The
// Finding therefore carries the actual change set on its own — no
// server-side enricher needed.
func babysitterChangeMatcher(kind string) MatcherSpec {
	diffOpt := DefaultSpecDiffOptions()
	if strings.EqualFold(kind, "Ingress") {
		// An Ingress keeps its routing rules in spec, but how traffic is
		// actually handled — body-size ceilings, timeouts, buffering,
		// SSL redirect, injected nginx snippets — lives in annotations.
		// The spec-only filter reports nothing for the change most
		// likely to have broken traffic.
		diffOpt = IngressDiffOptions()
	}
	return MatcherSpec{
		Name:           "babysitter_" + strings.ToLower(kind),
		Kind:           kind,
		Operations:     []string{"update"},
		AggregationKey: "ConfigurationChange/KubernetesResource/Change",
		Priority:       "INFO",
		FindingType:    "configuration_change",
		// Short rate-limit absorbs the rare spurious double-fire
		// (kubewatch occasionally re-delivers the same event). A real
		// second edit within the window is not lost to it in practice:
		// the predicate requires an actual spec diff, and the status-only
		// updates that dominate a rollout are excluded by diffOpt.
		RateLimit: 30 * time.Second,
		Predicate: func(obj, oldObj map[string]any) bool {
			if oldObj == nil {
				return false
			}
			diffs := ComputeSpecDiff(obj, oldObj, diffOpt)
			return len(diffs) > 0
		},
		FingerprintFn: func(obj map[string]any) string {
			ns := metaNS(obj)
			name := metaName(obj)
			// Identity is the resource that changed, NOT the individual
			// change. This previously mixed in metadata.resourceVersion so
			// "each spec change is a distinct finding" — but resourceVersion
			// advances on every write, so no two changes to the same resource
			// ever shared a fingerprint and the occurrence chain never formed:
			// all 8824 of these in 30d of prod had occurrence_number = 1
			// (#36647). Each change is still its own event row carrying its
			// own diff evidence; they now chain into one recurring entry with
			// a repeat count. Kind is included so a Deployment and a Service
			// of the same name in one namespace stay distinct.
			return fp("ConfigurationChange/KubernetesResource/Change", ns, strings.ToLower(kind), name)
		},
		EnrichBlocks: func(obj, oldObj map[string]any, _ EnrichContext) []EvidenceBlock {
			diffs := ComputeSpecDiff(obj, oldObj, diffOpt)
			if len(diffs) == 0 {
				return nil
			}
			// Emit the `type: "diff"` block — the only shape the UI
			// renders as a side-by-side YAML diff. KubernetesTable2.jsx:1184-1199
			// filters on type==='diff' and feeds data.old/data.new to the
			// CodeMirrorDiffViewer; any other block ("markdown", etc.) shows
			// "No diff available."
			return []EvidenceBlock{
				BuildKubernetesDiffBlock(obj, oldObj, kind, diffs),
			}
		},
	}
}

// ------- ConfigMap data change -------

// configMapChangeMatcher fires when a ConfigMap's data or binaryData
// changes. It shares the babysitter aggregation key — a config change is
// a config change as far as the UI's change history and the "what
// changed before this alert" correlation are concerned — but filters on
// the fields a ConfigMap actually stores its payload in.
//
// The gap this closes: a value consumed with `envFrom` (or mounted as a
// file) appears nowhere in the consuming pod template, so editing it
// leaves the Deployment spec byte-identical. `kubectl rollout history`
// has no revision to diff, ConfigMap edits emit no Kubernetes events at
// all, and `metadata.managedFields` records a timestamp but never the
// previous value. This event is the only place the old value survives.
func configMapChangeMatcher() MatcherSpec {
	diffOpt := ConfigMapDiffOptions()
	return MatcherSpec{
		Name:           "babysitter_configmap",
		Kind:           "ConfigMap",
		Operations:     []string{"update"},
		SuppressChurn:  true,
		AggregationKey: "ConfigurationChange/KubernetesResource/Change",
		Priority:       "INFO",
		FindingType:    "configuration_change",
		RateLimit:      30 * time.Second,
		Predicate: func(obj, oldObj map[string]any) bool {
			if oldObj == nil || isNoisyConfigMap(obj) {
				return false
			}
			return len(ComputeSpecDiff(obj, oldObj, diffOpt)) > 0
		},
		FingerprintFn: func(obj map[string]any) string {
			// Same identity rule as the babysitter kinds: the resource
			// that changed, not the individual change, so repeat edits
			// to one ConfigMap chain into a recurring entry.
			return fp("ConfigurationChange/KubernetesResource/Change",
				metaNS(obj), "configmap", metaName(obj))
		},
		EnrichBlocks: func(obj, oldObj map[string]any, _ EnrichContext) []EvidenceBlock {
			diffs := ComputeSpecDiff(obj, oldObj, diffOpt)
			if len(diffs) == 0 {
				return nil
			}
			return []EvidenceBlock{BuildConfigMapDiffBlock(obj, oldObj, diffs)}
		},
	}
}

// ConfigMapIgnored reports a ConfigMap whose changes the config-change
// matcher always drops, by namespace and name alone: the root-CA bundle
// written into every namespace, and anything in the excluded namespaces
// except the tracked system ConfigMaps. The runner's own watch uses it to
// skip such changes before encoding them.
func ConfigMapIgnored(namespace, name string) bool {
	// Written into every namespace by the root-CA controller.
	if name == "kube-root-ca.crt" {
		return true
	}
	return inExcludedNamespace(namespace) && !isTrackedSystemConfigMap(name)
}

// isNoisyConfigMap drops ConfigMaps that rewrite themselves as part of
// normal cluster operation. Without this the change feed fills with
// coordination traffic that no operator wants to read, and the signal —
// somebody edited a value an application depends on — drowns in it.
func isNoisyConfigMap(obj map[string]any) bool {
	if ConfigMapIgnored(metaNS(obj), metaName(obj)) {
		return true
	}
	meta, _ := obj["metadata"].(map[string]any)
	if meta == nil {
		return false
	}
	// Pre-Lease leader election stores the current holder in this
	// annotation and rewrites it every few seconds, indefinitely.
	annotations, _ := meta["annotations"].(map[string]any)
	if _, held := annotations["control-plane.alpha.kubernetes.io/leader"]; held {
		return true
	}
	// Helm/Tiller release bookkeeping. Modern Helm keeps release state in
	// Secrets, but charts and operators carrying the legacy label still
	// exist, and that state is not user-facing configuration.
	labels, _ := meta["labels"].(map[string]any)
	switch owner, _ := labels["OWNER"].(string); owner {
	case "TILLER", "HELM":
		return true
	}
	return false
}

// ConfigMapExcludedNamespaces are the namespaces whose ConfigMap changes are
// dropped by default. These hold the platform's own moving parts — an
// autoscaler's status, a webhook heartbeat — which are state stored in a
// ConfigMap rather than configuration anyone edits.
//
// Overridable at boot from CONFIGMAP_CHANGE_EXCLUDED_NAMESPACES, because
// "system namespace" is a cluster-by-cluster judgement: an operator who runs
// their platform config out of kube-system needs to turn this off.
var ConfigMapExcludedNamespaces = []string{
	"kube-system",
	"kube-public",
	"kube-node-lease",
	"gke-managed-system",
	"gke-managed-cim",
	"gmp-system",
	"gke-gmp-system",
}

// trackedSystemConfigMaps are reported even inside an excluded namespace.
//
// Excluding kube-system wholesale would drop some of the highest-consequence
// configuration in the cluster along with the noise. Editing coredns' Corefile
// breaks name resolution cluster-wide; aws-auth governs who can reach the API
// at all; kube-proxy's config decides how traffic is forwarded. Those are
// exactly the changes worth waking someone for, and they are edited by hand,
// rarely — the opposite profile to the churn this filter exists to remove.
var trackedSystemConfigMaps = map[string]bool{
	"coredns":                              true,
	"kube-dns":                             true,
	"aws-auth":                             true,
	"kube-proxy":                           true,
	"kubelet-config":                       true,
	"cluster-autoscaler-priority-expander": true,
}

func inExcludedNamespace(namespace string) bool {
	if namespace == "" {
		return false
	}
	for _, ns := range ConfigMapExcludedNamespaces {
		if ns == namespace {
			return true
		}
		// OpenShift spreads its platform across dozens of openshift-* names;
		// matching the prefix avoids enumerating them.
		if strings.HasSuffix(ns, "*") && strings.HasPrefix(namespace, strings.TrimSuffix(ns, "*")) {
			return true
		}
	}
	return false
}

func isTrackedSystemConfigMap(name string) bool {
	return trackedSystemConfigMaps[name]
}

// -------- helpers --------

func podContainerStatuses(obj map[string]any) []map[string]any {
	st, _ := obj["status"].(map[string]any)
	if st == nil {
		return nil
	}
	all := []map[string]any{}
	for _, key := range []string{"containerStatuses", "initContainerStatuses", "ephemeralContainerStatuses"} {
		raw, _ := st[key].([]any)
		for _, item := range raw {
			cs, _ := item.(map[string]any)
			if cs != nil {
				all = append(all, cs)
			}
		}
	}
	return all
}

// podRegularContainerStatuses returns status.containerStatuses only —
// no init or ephemeral containers. Callers that reason about whether the
// Pod's actual workload is running want this; callers looking for a
// failure anywhere in the Pod want podContainerStatuses.
func podRegularContainerStatuses(obj map[string]any) []map[string]any {
	st, _ := obj["status"].(map[string]any)
	if st == nil {
		return nil
	}
	raw, _ := st["containerStatuses"].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		if cs, _ := item.(map[string]any); cs != nil {
			out = append(out, cs)
		}
	}
	return out
}

func firstFailingImage(obj map[string]any) string {
	for _, cs := range podContainerStatuses(obj) {
		st, _ := cs["state"].(map[string]any)
		w, _ := st["waiting"].(map[string]any)
		if w == nil {
			continue
		}
		reason, _ := w["reason"].(string)
		if reason == "ImagePullBackOff" || reason == "ErrImagePull" {
			img, _ := cs["image"].(string)
			return img
		}
	}
	return ""
}

func jobHasFailedCondition(obj map[string]any) bool {
	if obj == nil {
		return false
	}
	st, _ := obj["status"].(map[string]any)
	if st == nil {
		return false
	}
	conds, _ := st["conditions"].([]any)
	for _, c := range conds {
		cm, _ := c.(map[string]any)
		t, _ := cm["type"].(string)
		s, _ := cm["status"].(string)
		if t == "Failed" && s == "True" {
			return true
		}
	}
	return false
}

func nodeReadyStatus(obj map[string]any) string {
	if obj == nil {
		return ""
	}
	st, _ := obj["status"].(map[string]any)
	if st == nil {
		return ""
	}
	conds, _ := st["conditions"].([]any)
	for _, c := range conds {
		cm, _ := c.(map[string]any)
		t, _ := cm["type"].(string)
		if t == "Ready" {
			s, _ := cm["status"].(string)
			return s
		}
	}
	return ""
}

func nodeReadyLastTransition(obj map[string]any) string {
	st, _ := obj["status"].(map[string]any)
	conds, _ := st["conditions"].([]any)
	for _, c := range conds {
		cm, _ := c.(map[string]any)
		t, _ := cm["type"].(string)
		if t == "Ready" {
			ts, _ := cm["lastTransitionTime"].(string)
			return ts
		}
	}
	return ""
}

// nodeConditionStatus returns the status ("True"/"False"/"Unknown") of the
// named Node condition, or "" when absent.
func nodeConditionStatus(obj map[string]any, condType string) string {
	st, _ := obj["status"].(map[string]any)
	conds, _ := st["conditions"].([]any)
	for _, c := range conds {
		cm, _ := c.(map[string]any)
		if t, _ := cm["type"].(string); t == condType {
			s, _ := cm["status"].(string)
			return s
		}
	}
	return ""
}

// nodeConditionLastTransition returns the lastTransitionTime of the named
// Node condition, or "" when absent.
func nodeConditionLastTransition(obj map[string]any, condType string) string {
	st, _ := obj["status"].(map[string]any)
	conds, _ := st["conditions"].([]any)
	for _, c := range conds {
		cm, _ := c.(map[string]any)
		if t, _ := cm["type"].(string); t == condType {
			ts, _ := cm["lastTransitionTime"].(string)
			return ts
		}
	}
	return ""
}

// activeNodePressure returns the first Disk/Memory/PID pressure condition that
// is True, or "" when the node is under no pressure.
func activeNodePressure(obj map[string]any) string {
	for _, cond := range []string{"DiskPressure", "MemoryPressure", "PIDPressure"} {
		if nodeConditionStatus(obj, cond) == "True" {
			return cond
		}
	}
	return ""
}

// nodeUnschedulable reports whether the Node is cordoned (spec.unschedulable).
func nodeUnschedulable(obj map[string]any) bool {
	spec, _ := obj["spec"].(map[string]any)
	u, _ := spec["unschedulable"].(bool)
	return u
}

// nodeUnschedulableSince returns the timeAdded of the
// node.kubernetes.io/unschedulable taint (set when a Node is cordoned), or ""
// when absent.
func nodeUnschedulableSince(obj map[string]any) string {
	spec, _ := obj["spec"].(map[string]any)
	taints, _ := spec["taints"].([]any)
	for _, t := range taints {
		tm, _ := t.(map[string]any)
		if k, _ := tm["key"].(string); k == "node.kubernetes.io/unschedulable" {
			ts, _ := tm["timeAdded"].(string)
			return ts
		}
	}
	return ""
}

// podScheduledFalse reports whether the Pod's PodScheduled condition is False
// (the scheduler can't place it) and returns its lastTransitionTime. A Pod
// held back on purpose by spec.schedulingGates (Kueue, JobSet) is False with
// reason SchedulingGated; the scheduler has not tried it, so it is not counted.
func podScheduledFalse(obj map[string]any) (bool, string) {
	st, _ := obj["status"].(map[string]any)
	conds, _ := st["conditions"].([]any)
	for _, c := range conds {
		cm, _ := c.(map[string]any)
		if t, _ := cm["type"].(string); t == "PodScheduled" {
			if reason, _ := cm["reason"].(string); reason == "SchedulingGated" {
				return false, ""
			}
			if s, _ := cm["status"].(string); s == "False" {
				ts, _ := cm["lastTransitionTime"].(string)
				return true, ts
			}
			return false, ""
		}
	}
	return false, ""
}

// durationSinceRFC3339 parses an RFC3339 timestamp and returns how long
// ago it was, or ok=false if the string is empty/unparseable. RFC3339Nano
// is used so timestamps with fractional seconds parse too (the layout
// makes the fractional part optional, so plain-seconds values still work).
func durationSinceRFC3339(ts string) (time.Duration, bool) {
	if ts == "" {
		return 0, false
	}
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return 0, false
	}
	return time.Since(t), true
}

func metaName(obj map[string]any) string {
	m, _ := obj["metadata"].(map[string]any)
	n, _ := m["name"].(string)
	return n
}

func metaNS(obj map[string]any) string {
	m, _ := obj["metadata"].(map[string]any)
	n, _ := m["namespace"].(string)
	return n
}

// fp produces a stable sha256 hex of joined fields. Used by FingerprintFn
// so all matchers produce same-shape fingerprints (inspectable, hex-safe).
func fp(parts ...string) string {
	h := sha256.Sum256([]byte(strings.Join(parts, ":")))
	return hex.EncodeToString(h[:])
}

// mostRecentOOMKilledContainerStatus walks every container status
// (regular + init) and returns the one whose most recent termination
// was OOMKilled with the highest finishedAt timestamp.
// state.terminated is preferred over lastState.terminated (a container
// currently in OOMKilled state is a fresher signal than one that recovered).
// Returns nil when no container in the pod was OOMKilled.
func mostRecentOOMKilledContainerStatus(obj map[string]any) map[string]any {
	var best map[string]any
	var bestTS string
	for _, cs := range podContainerStatuses(obj) {
		t, ts := containerOOMTermination(cs)
		if t == nil {
			continue
		}
		if best == nil || ts > bestTS {
			best, bestTS = cs, ts
		}
	}
	return best
}

// containerOOMTermination returns (terminated_state, finishedAt) when the
// container's most recent termination was OOMKilled. state.terminated is
// the most recent termination when present, so a non-OOM one there ends
// the search: the OOM still sitting in lastState belongs to an earlier
// incarnation and re-reporting it labels the current crash an OOM.
// (Seen on workflow-server: a container OOMed once, ran for 21h, then
// died with exitCode 2 — the moment state.terminated said Error while
// lastState still said OOMKilled produced a bogus "was OOMKilled"
// Finding.) Returns (nil, "") when the most recent termination was not
// an OOM, or when the container never terminated.
func containerOOMTermination(cs map[string]any) (map[string]any, string) {
	if st := terminatedState(cs["state"]); st != nil {
		if !isOOM(st) {
			return nil, ""
		}
		ts, _ := st["finishedAt"].(string)
		return st, ts
	}
	if st := terminatedState(cs["lastState"]); st != nil && isOOM(st) {
		ts, _ := st["finishedAt"].(string)
		return st, ts
	}
	return nil, ""
}

// terminatedState unwraps a ContainerState's `terminated` sub-object,
// or nil when the container is not in a terminated state.
func terminatedState(v any) map[string]any {
	st, _ := v.(map[string]any)
	if st == nil {
		return nil
	}
	t, _ := st["terminated"].(map[string]any)
	return t
}

func isOOM(terminated map[string]any) bool {
	reason, _ := terminated["reason"].(string)
	return reason == "OOMKilled"
}

// oomOccurrenceKey identifies the kill a pod_oom_killed fire reports:
// the Pod, the container and the kill's finishedAt. The Pod name (not the
// owner) keeps two replicas killed in the same second apart. Empty when
// the termination carries no finishedAt, in which case the Finding gets a
// random ID as before.
func oomOccurrenceKey(obj map[string]any) string {
	cs := mostRecentOOMKilledContainerStatus(obj)
	if cs == nil {
		return ""
	}
	_, ts := containerOOMTermination(cs)
	if ts == "" {
		return ""
	}
	cName, _ := cs["name"].(string)
	return strings.Join([]string{metaNS(obj), metaName(obj), cName, ts}, "/")
}

// podNodeName returns spec.nodeName, or "" when unset (pod not yet scheduled).
func podNodeName(obj map[string]any) string {
	spec, _ := obj["spec"].(map[string]any)
	n, _ := spec["nodeName"].(string)
	return n
}

// containerMemoryResourcesMB walks spec.containers (and initContainers /
// ephemeralContainers) for the named container and returns (requests_mb,
// limits_mb). Either or both can be 0 when the container declares no
// requests/limits.
func containerMemoryResourcesMB(obj map[string]any, containerName string) (int, int) {
	spec, _ := obj["spec"].(map[string]any)
	if spec == nil {
		return 0, 0
	}
	for _, key := range []string{"containers", "initContainers", "ephemeralContainers"} {
		raw, _ := spec[key].([]any)
		for _, item := range raw {
			c, _ := item.(map[string]any)
			if c == nil {
				continue
			}
			if name, _ := c["name"].(string); name != containerName {
				continue
			}
			res, _ := c["resources"].(map[string]any)
			req, _ := res["requests"].(map[string]any)
			lim, _ := res["limits"].(map[string]any)
			reqMem, _ := req["memory"].(string)
			limMem, _ := lim["memory"].(string)
			return parseMemMB(reqMem), parseMemMB(limMem)
		}
	}
	return 0, 0
}

// parseMemMB parses a Kubernetes memory quantity ("128Mi", "1Gi", "512M",
// raw bytes, …) into MB (1024*1024 bytes). Empty / unparseable input → 0
// (the row just renders as "No request").
func parseMemMB(s string) int {
	bytes := parseMemBytes(s)
	return int(bytes / (1024 * 1024))
}

func parseMemBytes(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	// Two-letter binary suffixes (Ki, Mi, Gi, …) take precedence over the
	// single-letter SI suffixes since "Mi" ends in "i" but contains "M".
	binary := map[string]int64{
		"Ki": 1024,
		"Mi": 1024 * 1024,
		"Gi": 1024 * 1024 * 1024,
		"Ti": 1024 * 1024 * 1024 * 1024,
		"Pi": 1024 * 1024 * 1024 * 1024 * 1024,
		"Ei": 1024 * 1024 * 1024 * 1024 * 1024 * 1024,
	}
	if len(s) > 2 {
		if mult, ok := binary[s[len(s)-2:]]; ok {
			return parseInt64(s[:len(s)-2]) * mult
		}
	}
	si := map[byte]int64{
		'k': 1000,
		'K': 1000,
		'M': 1000 * 1000,
		'G': 1000 * 1000 * 1000,
		'T': 1000 * 1000 * 1000 * 1000,
		'P': 1000 * 1000 * 1000 * 1000 * 1000,
		'E': 1000 * 1000 * 1000 * 1000 * 1000 * 1000,
	}
	if len(s) > 1 {
		if mult, ok := si[s[len(s)-1]]; ok {
			return parseInt64(s[:len(s)-1]) * mult
		}
	}
	return parseInt64(s)
}

func parseInt64(s string) int64 {
	var n int64
	var seenDigit bool
	for _, c := range s {
		switch {
		case c >= '0' && c <= '9':
			n = n*10 + int64(c-'0')
			seenDigit = true
		case c == '.':
			// truncate fractional part — equivalent to int(float(x))
			if !seenDigit {
				return 0
			}
			return n
		default:
			return 0
		}
	}
	if !seenDigit {
		return 0
	}
	return n
}

// containersInImagePullBackoff returns the set of container names whose
// current state is waiting with reason ImagePullBackOff or ErrImagePull.
func containersInImagePullBackoff(obj map[string]any) map[string]bool {
	out := map[string]bool{}
	if obj == nil {
		return out
	}
	for _, cs := range podContainerStatuses(obj) {
		name, _ := cs["name"].(string)
		st, _ := cs["state"].(map[string]any)
		w, _ := st["waiting"].(map[string]any)
		if w == nil {
			continue
		}
		reason, _ := w["reason"].(string)
		if reason == "ImagePullBackOff" || reason == "ErrImagePull" {
			out[name] = true
		}
	}
	return out
}
