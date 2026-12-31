// Package podexec orchestrates a privileged debugger pod on the same
// node as the target — it streams the pod's log output, parses per-line
// JSON events, then `kubectl cp`s the result file out as a FileBlock.
//
// The agent_task path: the backend inserts an `agent_task` row with
// action_name="pod_profiler" and the UI-collected fields (name,
// namespace, seconds, profile_type, lang, profile_tool, output_type).
// pkg/tasks/poller drains the queue and dispatches here.
package podexec

import (
	"bufio"
	"context"
	"crypto/md5" //nolint:gosec // content fingerprint, not security
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/utils/ptr"
)

// Programming languages the profiler recognises.
// The wire-encoded values match the legacy wire shape exactly so an
// api-server caller passing { lang: "python" } continues to work after
// the cutover.
type ProgrammingLanguage string

const (
	LangJava          ProgrammingLanguage = "java"
	LangPython        ProgrammingLanguage = "python"
	LangGo            ProgrammingLanguage = "go"
	LangNode          ProgrammingLanguage = "node"
	LangRust          ProgrammingLanguage = "rust"
	LangClang         ProgrammingLanguage = "clang"
	LangClangPlusPlus ProgrammingLanguage = "c++"
	LangRuby          ProgrammingLanguage = "ruby"
	LangUnknown       ProgrammingLanguage = "unknown"
)

// langDetectTimeout bounds the container_application_type lookup, its one
// retry included. It runs before the debugger pod is created and inside the
// dispatcher's 180s budget, so it has to stay small enough to be noise.
const langDetectTimeout = 10 * time.Second

// langDetectFirstAttempt caps the first lookup so that a connection which
// hangs still leaves the retry part of langDetectTimeout. A lookup that fails
// fast (a reset or refused connection) leaves the retry nearly all of it.
const langDetectFirstAttempt = 6 * time.Second

// langDetectRetryDelay is the pause before a failed lookup's one retry.
const langDetectRetryDelay = 2 * time.Second

// langDetectWindow is how far back the lookup reads container_application_type.
// The node-agent reports it on every scrape, but a series that missed a scrape
// or two has no sample at "now" — an instant selector returns nothing for it,
// and the run fails as if the pod had never reported a language.
const langDetectWindow = "15m"

// profileOverhead is what a run costs on top of the profile window itself:
// scheduling the debugger pod, pulling its image, the profiler's staggered
// fan-out across the target's PIDs, and tarring the result back out. It
// bounds the handler and rejects durations that cannot fit its budget.
const profileOverhead = 3 * time.Minute

// fallbackSlack is the time, beyond the profile window, a run must still have
// left to retry a Go CPU profile with eBPF. Less than profileOverhead because
// the retry reuses the image the failed attempt already pulled.
const fallbackSlack = time.Minute

// debuggerImagePullGrace is how long the debugger pod may sit in
// ErrImagePull / ImagePullBackOff before the run gives up on it. The kubelet
// retries a failed pull with back-off (10s, 20s, 40s, …), so this rides out a
// registry hiccup but not an image that cannot be pulled at all, which would
// otherwise hold the run until its readiness timeout.
const debuggerImagePullGrace = time.Minute

// debuggerLogTailLines / debuggerLogTailTimeout bound the debugger log tail
// that goes into the error of a run whose debugger pod failed.
const (
	debuggerLogTailLines   = 20
	debuggerLogTailTimeout = 5 * time.Second
)

// ProfilingTool — `ProfilingTool` enum.
type ProfilingTool string

const (
	ToolAsyncProfiler ProfilingTool = "async-profiler"
	ToolJcmd          ProfilingTool = "jcmd"
	ToolPyspy         ProfilingTool = "pyspy"
	ToolBpf           ProfilingTool = "bpf"
	ToolPerf          ProfilingTool = "perf"
	ToolRbspy         ProfilingTool = "rbspy"
	ToolAustin        ProfilingTool = "austin"
	ToolPprof         ProfilingTool = "pprof"
)

// OutputType — `OutputType` enum.
type OutputType string

const (
	OutputJfr           OutputType = "jfr"
	OutputThreadDump    OutputType = "threaddump"
	OutputHeapDump      OutputType = "heapdump"
	OutputHeapHistogram OutputType = "heaphistogram"
	OutputFlameGraph    OutputType = "flamegraph"
	OutputFlat          OutputType = "flat"
	OutputTraces        OutputType = "traces"
	OutputCollapsed     OutputType = "collapsed"
	OutputTree          OutputType = "tree"
	OutputRaw           OutputType = "raw"
	OutputPprof         OutputType = "pprof"
)

// ProfileType — `ProfileType` enum.
// The UI offers "memory" / "cpu" today; the (tool, output) tuple they
// imply for each language is the legacy map.
type ProfileType string

const (
	ProfileMemory ProfileType = "memory"
	ProfileCPU    ProfileType = "cpu"
)

// ProfileRequest is the Go-side shape of api-server's profiler request
// payload (services/application/profiler.go:45-64). Field names match
// the JSON keys the api-server sends, so we can json-Unmarshal the
// dispatch params directly into this struct without rewrites.
type ProfileRequest struct {
	Name        string              `json:"name"`
	Namespace   string              `json:"namespace"`
	Seconds     int                 `json:"seconds"`
	ProfileType ProfileType         `json:"profile_type"`
	ProfileTool ProfilingTool       `json:"profile_tool,omitempty"`
	Lang        ProgrammingLanguage `json:"lang,omitempty"`
	OutputType  OutputType          `json:"output_type,omitempty"`
}

// FileResult is the FileBlock the agent returns once the profiler pod
// has produced output. Mirrors the {filename, contents, additional_info}
// shape FileBlock serialises to.
type FileResult struct {
	Filename       string `json:"filename"`
	ContentsBase64 string `json:"contents_base64"`
	Lang           string `json:"lang"`
	ProfileTool    string `json:"profile_tool"`
	ProfileType    string `json:"profile_type"`
	Duration       int    `json:"profile_duration"`
	// FallbackFrom is set when the profile was not taken with the tool the
	// run picked first: it names that tool, ProfileTool names the one that
	// produced the file, and FallbackReason says why the first one could not
	// be used. Both are omitted otherwise, so readers that predate them see
	// the same shape as before.
	FallbackFrom   string `json:"fallback_from,omitempty"`
	FallbackReason string `json:"fallback_reason,omitempty"`
}

// ProfilerHandler holds the K8s client + rest config the SPDY exec needs
// for the post-profile file fetch. Constructed once at startup; the
// dispatch handler closes over it.
type ProfilerHandler struct {
	cs      kubernetes.Interface
	restCfg *rest.Config
	// debuggerNamespace is where we spawn profiler pods. Defaults to the
	// same namespace as the target so customer NetworkPolicies that
	// scope by namespace don't break the privileged sidecar pattern.
	// Empty = same as target namespace.
	debuggerNamespace string
	// image returns the profiler image to run for a given (lang, tool)
	// pair. Uses PROFILER_IMAGE env. Pulled out as a func so tests can
	// substitute without reaching into env.
	image func(lang ProgrammingLanguage, tool ProfilingTool) string
	// prom answers the container_application_type query used to resolve
	// the target's language when the caller didn't pass one. Nil when the
	// agent has no Prometheus configured — detection is then skipped.
	prom promQuerier
	// copyFile, when set, replaces copyFileFromPod (SPDY exec) for reading
	// the result file out of the debugger pod. Tests set it: the fake
	// clientset serves everything else a run does, but not an exec.
	copyFile func(ctx context.Context, namespace, pod, container, path string) ([]byte, error)
	// langRetryDelay and imagePullGrace are langDetectRetryDelay and
	// debuggerImagePullGrace, held per handler so tests need not wait them out.
	langRetryDelay time.Duration
	imagePullGrace time.Duration
}

// promQuerier is the slice of the Prometheus client this package needs.
// Declared here (consumer side) so podexec doesn't import the client
// package just for a type.
type promQuerier interface {
	Query(ctx context.Context, query, atTime, timeout string) (json.RawMessage, error)
}

// NewProfilerHandler wires the dispatch path. cs / restCfg can both be
// nil — handler returns a clear error rather than panicking when the
// agent has no in-cluster client.
func NewProfilerHandler(cs kubernetes.Interface, restCfg *rest.Config) *ProfilerHandler {
	return &ProfilerHandler{
		cs:             cs,
		restCfg:        restCfg,
		image:          defaultProfilerImage,
		langRetryDelay: langDetectRetryDelay,
		imagePullGrace: debuggerImagePullGrace,
	}
}

// SetLanguageDetector enables language auto-detection for requests that
// carry no `lang`. Same optional-capability pattern as mutate.SetExec /
// SetDynamic: without it the handler still works, it just requires the
// caller to name the language.
func (h *ProfilerHandler) SetLanguageDetector(p promQuerier) { h.prom = p }

// applicationTypeToLang maps the node-agent's detected application_type
// label onto the languages we have a profiler for. Types with no entry
// (nginx, redis, postgres, envoy, …) are native binaries with no
// language-specific tool, so they stay unresolved rather than being
// forced into a wrong one.
var applicationTypeToLang = map[string]ProgrammingLanguage{
	"golang": LangGo,
	"java":   LangJava,
	"python": LangPython,
	"nodejs": LangNode,
	"ruby":   LangRuby,
}

// promMatcherValue prepares a string for use inside a PromQL double-quoted
// label-matcher value. QuoteMeta escapes regex metacharacters with a
// backslash, but PromQL string literals process escapes themselves and
// reject unknown ones — a raw `\.` makes the whole query a parse error, so
// the backslash has to survive as `\\`.
func promMatcherValue(s string) string {
	return strings.ReplaceAll(regexp.QuoteMeta(s), `\`, `\\`)
}

// detectLang resolves the target pod's language from the node-agent's
// container_application_type metric — the same signal the pod-details UI
// uses to preselect the language dropdown. It returns LangUnknown plus the
// reason, which the caller puts in its error so "no Prometheus configured"
// and "this pod runs nginx" don't read the same.
func (h *ProfilerHandler) detectLang(ctx context.Context, namespace, pod string) (ProgrammingLanguage, string) {
	if h.prom == nil {
		return LangUnknown, "the agent has no Prometheus configured, so the language could not be looked up"
	}
	// container_id is "/k8s/<namespace>/<pod>/<container>"; escape so a dot
	// in a pod name can't widen the match. last_over_time keeps the
	// application_type label, so the result reads the same as an instant
	// vector would.
	query := fmt.Sprintf(`last_over_time(container_application_type{container_id=~"/k8s/%s/%s/.*"}[%s])`,
		promMatcherValue(namespace), promMatcherValue(pod), langDetectWindow)

	qctx, cancel := context.WithTimeout(ctx, langDetectTimeout)
	defer cancel()
	raw, err := h.queryLang(qctx, query, langDetectFirstAttempt)
	if err != nil && qctx.Err() == nil {
		// One retry for a failed lookup: a dropped connection or a busy
		// Prometheus is usually gone two seconds later. An empty result is
		// an answer, not a failure, so it is not retried.
		select {
		case <-time.After(h.langRetryDelay):
			raw, err = h.queryLang(qctx, query, 0)
		case <-qctx.Done():
		}
	}
	if err != nil {
		return LangUnknown, fmt.Sprintf("the container_application_type lookup failed: %v", err)
	}

	var resp struct {
		Status string `json:"status"`
		Data   struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return LangUnknown, fmt.Sprintf("the container_application_type response could not be read: %v", err)
	}
	if resp.Status != "success" {
		return LangUnknown, "Prometheus rejected the container_application_type query"
	}
	// A pod can report several containers (app + sidecars). Take the first
	// one that maps to a profilable language — a sidecar the node-agent
	// labels "envoy" shouldn't shadow the java app next to it.
	for _, s := range resp.Data.Result {
		if lang, ok := applicationTypeToLang[strings.ToLower(s.Metric["application_type"])]; ok {
			return lang, ""
		}
	}
	if len(resp.Data.Result) == 0 {
		return LangUnknown, fmt.Sprintf("no container_application_type metric reported for it in the last %s", langDetectWindow)
	}
	return LangUnknown, "it reports no language we have a profiler for"
}

// queryLang runs one language lookup, capped at limit when limit > 0 and
// otherwise at whatever ctx has left. The same cap goes to Prometheus as its
// evaluation timeout so the server stops working when the agent stops waiting.
func (h *ProfilerHandler) queryLang(ctx context.Context, query string, limit time.Duration) (json.RawMessage, error) {
	if limit > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, limit)
		defer cancel()
	}
	timeout := ""
	if deadline, ok := ctx.Deadline(); ok {
		if secs := int(time.Until(deadline).Seconds()); secs > 0 {
			timeout = strconv.Itoa(secs) + "s"
		}
	}
	return h.prom.Query(ctx, query, "", timeout)
}

// defaultProfilerImage picks the image variant by tool first, then
// language. PROFILER_IMAGE env is honoured so a chart cutover doesn't
// require a Helm value bump.
func defaultProfilerImage(lang ProgrammingLanguage, tool ProfilingTool) string {
	template := os.Getenv("PROFILER_IMAGE")
	if template == "" {
		// The legacy default embeds a date pin + git sha; we keep
		// the operator override mandatory for production but provide a
		// sensible localhost fallback for tests / dev clusters.
		template = "registry.dev.nudgebee.pollux.in/nudgebee-profiler-{}:latest"
	}
	variant := "bpf"
	switch {
	case strings.EqualFold(string(tool), string(ToolPerf)):
		variant = "perf"
	case lang == LangPython:
		variant = "python"
	case lang == LangJava:
		variant = "jvm"
	case lang == LangRuby:
		variant = "ruby"
	case lang == LangNode:
		variant = "perf"
	}
	return strings.Replace(template, "{}", variant, 1)
}

// Profile runs one pod_profiler invocation end-to-end. It is the entry
// the dispatch handler calls; the FileResult it returns is wrapped by
// the handler in a Finding-shape envelope upstream.
func (h *ProfilerHandler) Profile(ctx context.Context, req ProfileRequest) (*FileResult, error) {
	if h.cs == nil || h.restCfg == nil {
		return nil, errors.New("pod_profiler: kube client not configured")
	}
	if req.Name == "" || req.Namespace == "" {
		return nil, errors.New("pod_profiler: name and namespace required")
	}
	if req.Seconds <= 0 {
		req.Seconds = 60
	}
	// A profile longer than the budget this action has left can only ever end
	// in "context deadline exceeded" once the whole budget has burned — say
	// so now instead.
	need := time.Duration(req.Seconds)*time.Second + profileOverhead
	if deadline, ok := ctx.Deadline(); ok {
		if budget := time.Until(deadline); budget < need {
			return nil, fmt.Errorf(
				"pod_profiler: a %ds profile does not fit the %ds this action has left "+
					"(the debugger pod still has to start and the file be copied back) — ask for a shorter duration",
				req.Seconds, int(budget.Seconds()))
		}
	}
	// pod_profiler runs as a long action so a 600s profile isn't cut off at
	// the 180s default, but that ceiling is shared with the rightsize_pvc
	// data migration and measured in tens of minutes. Hold ourselves to what
	// this profile can legitimately need.
	ctx, cancel := context.WithTimeout(ctx, need)
	defer cancel()

	pod, err := h.cs.CoreV1().Pods(req.Namespace).Get(ctx, req.Name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, h.targetGoneError(ctx, req.Namespace, req.Name)
		}
		return nil, fmt.Errorf("pod_profiler: get target pod: %w", err)
	}
	if pod.Spec.NodeName == "" {
		return nil, errors.New("pod_profiler: target pod has no nodeName (not scheduled yet)")
	}
	node, err := h.cs.CoreV1().Nodes().Get(ctx, pod.Spec.NodeName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("pod_profiler: get node: %w", err)
	}
	containerID, podUID, err := targetContainer(pod)
	if err != nil {
		return nil, err
	}

	lang := req.Lang
	if lang == "" || lang == LangUnknown {
		detected, why := h.detectLang(ctx, req.Namespace, req.Name)
		if detected == "" || detected == LangUnknown {
			// Do NOT fall back to Go. The Go path scrapes
			// http://127.0.0.1:<port>/debug/pprof inside the target, so on
			// any non-Go process it fails as a wget 404/connection error
			// that reads like a network fault instead of "we guessed the
			// language wrong". Callers with no language (the pod_profiler
			// playbook action) are better served by being told to name one.
			return nil, fmt.Errorf(
				"pod_profiler: could not determine the application language for %s/%s — %s; pass lang explicitly",
				req.Namespace, req.Name, why)
		}
		lang = detected
	}
	tool, output, err := resolveTool(lang, req)
	if err != nil {
		return nil, err
	}

	runtimeName, runtimePath := containerRuntimeFor(node)
	debuggerNamespace := h.debuggerNamespace
	if debuggerNamespace == "" {
		debuggerNamespace = req.Namespace
	}
	args := buildDebuggerArgs{
		Namespace:            debuggerNamespace,
		NodeName:             pod.Spec.NodeName,
		Image:                h.image(lang, tool),
		Lang:                 lang,
		Tool:                 tool,
		Output:               output,
		PodUID:               podUID,
		ContainerID:          containerID,
		ContainerRuntime:     runtimeName,
		ContainerRuntimePath: runtimePath,
		DurationSeconds:      req.Seconds,
	}
	file, err := h.runDebugger(ctx, args)
	if err == nil {
		return newFileResult(file, lang, tool, req), nil
	}

	// go_pprof reads net/http/pprof over HTTP from inside the target's network
	// namespace, on the first port the process listens on. An endpoint behind
	// auth, on another port, or not registered at all fails it no matter how
	// healthy the process is.
	var perr *profilerError
	if lang != LangGo || tool != ToolPprof || !errors.As(err, &perr) {
		return nil, err
	}
	endpoint, ok := classifyPprofFailure(perr.Reason)
	if !ok {
		return nil, err
	}
	switch {
	case output == OutputHeapDump:
		// A heap profile has no eBPF equivalent: Go's allocator state is only
		// readable through the runtime's own endpoint.
		return nil, fmt.Errorf("pod_profiler: %s; a Go heap profile can only be read from that endpoint, "+
			"so serve /debug/pprof without authentication on a port the profiler can reach, or take a cpu profile", endpoint)
	case output == OutputRaw || req.ProfileTool != "":
		// raw bundles a heap profile, which eBPF cannot take either; and a
		// tool the caller named is run as asked, never swapped.
		return nil, fmt.Errorf("pod_profiler: %s", endpoint)
	}
	// Anything else is a CPU profile: pprof, or an output the profiler
	// turns into one.
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < time.Duration(req.Seconds)*time.Second+fallbackSlack {
		return nil, fmt.Errorf("pod_profiler: %s, and too little of this action's budget is left to retry with eBPF sampling", endpoint)
	}
	// eBPF stack sampling profiles the process from the kernel side, so it
	// needs no endpoint at all — only a flamegraph instead of a pprof file.
	args.Tool, args.Output, args.Image = ToolBpf, OutputFlameGraph, h.image(lang, ToolBpf)
	file, ferr := h.runDebugger(ctx, args)
	if ferr != nil {
		return nil, fmt.Errorf("pod_profiler: %s, and the eBPF fallback failed too: %s",
			endpoint, strings.TrimPrefix(ferr.Error(), "pod_profiler: "))
	}
	res := newFileResult(file, lang, ToolBpf, req)
	res.FallbackFrom = string(ToolPprof)
	res.FallbackReason = endpoint.String()
	return res, nil
}

// profileFile is the result file one debugger run copied back.
type profileFile struct {
	Name     string
	Contents []byte
}

func newFileResult(f *profileFile, lang ProgrammingLanguage, tool ProfilingTool, req ProfileRequest) *FileResult {
	return &FileResult{
		Filename:       f.Name,
		ContentsBase64: base64Std.EncodeToString(f.Contents),
		Lang:           string(lang),
		ProfileTool:    string(tool),
		ProfileType:    string(req.ProfileType),
		Duration:       req.Seconds,
	}
}

// runDebugger launches one debugger pod for args, waits for its result and
// copies the file out. The pod is deleted on the way out, after any failure
// details have been read from it.
func (h *ProfilerHandler) runDebugger(ctx context.Context, args buildDebuggerArgs) (*profileFile, error) {
	args.Name = generateDebuggerPodName()
	created, err := h.cs.CoreV1().Pods(args.Namespace).Create(ctx, buildDebuggerPod(args), metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("pod_profiler: create debugger pod: %w", err)
	}
	defer func() {
		// Best-effort cleanup. The pod has restartPolicy=Never so even
		// if delete races with the apiserver the pod won't reschedule;
		// orphaned pods become visible via the managed-by label.
		_ = h.cs.CoreV1().Pods(args.Namespace).Delete(context.Background(), created.Name, metav1.DeleteOptions{})
	}()

	// wait_for_pod_ready first; the underlying ready check is "all
	// containers ready" — so a pull-image failure surfaces here instead
	// of as an empty log stream.
	if err := h.waitForPodReady(ctx, args.Namespace, created.Name, time.Duration(args.DurationSeconds*5)*time.Second); err != nil {
		return nil, fmt.Errorf("pod_profiler: %w", err)
	}

	// Stream and parse logs until we hit a `result` event or the pod
	// reports `error`/`progress.stage=ended`.
	resultLog, err := h.streamUntilResult(ctx, args.Namespace, created.Name)
	if err != nil {
		return nil, err
	}

	// Pull the result file out via `tar cf - <file>` — kubectl cp uses
	// the same approach under the hood, a thin wrapper over tar-exec.
	return h.fetchResultFile(ctx, args.Namespace, created.Name, resultLog)
}

// replicaSetPodName matches the name a ReplicaSet gives its pods,
// "<replicaset>-<5 chars>", the suffix drawn from apimachinery's random-name
// alphabet (no vowels, no 0/1/3).
var replicaSetPodName = regexp.MustCompile(`^(.+)-[bcdfghjklmnpqrstvwxz2456789]{5}$`)

// maxLivePods caps how many replacement pods the "no longer exists" error
// lists.
const maxLivePods = 5

// targetGoneError reports a target pod that is not there. Callers usually
// pass a name they read a while ago, and a Deployment's pods are renamed on
// every rollout or reschedule — so when the name looks ReplicaSet-generated,
// the error lists the pods the same workload runs now.
func (h *ProfilerHandler) targetGoneError(ctx context.Context, namespace, name string) error {
	msg := fmt.Sprintf("pod_profiler: pod %s/%s no longer exists", namespace, name)
	if hint := h.livePodsHint(ctx, namespace, name); hint != "" {
		msg += "; " + hint
	}
	return errors.New(msg)
}

// livePodsHint names the pods currently run by the workload that owned the
// missing pod, or returns "" when that cannot be worked out. Every lookup is
// best effort: a ReplicaSet that is gone too, or RBAC that does not allow the
// read, leaves the plain "no longer exists" message.
func (h *ProfilerHandler) livePodsHint(ctx context.Context, namespace, name string) string {
	m := replicaSetPodName.FindStringSubmatch(name)
	if m == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rs, err := h.cs.AppsV1().ReplicaSets(namespace).Get(ctx, m[1], metav1.GetOptions{})
	if err != nil {
		return ""
	}
	owner, selector := "replicaset "+rs.Name, rs.Spec.Selector
	// A rollout scales the old ReplicaSet to zero, so its own pod list is
	// empty exactly when the caller's name went stale. The Deployment's
	// selector spans its ReplicaSets and finds the replacements.
	if ref := metav1.GetControllerOf(rs); ref != nil && ref.Kind == "Deployment" {
		if dep, err := h.cs.AppsV1().Deployments(namespace).Get(ctx, ref.Name, metav1.GetOptions{}); err == nil {
			owner, selector = "deployment "+dep.Name, dep.Spec.Selector
		}
	}
	sel, err := metav1.LabelSelectorAsSelector(selector)
	if err != nil || sel.Empty() {
		return ""
	}
	list, err := h.cs.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: sel.String()})
	if err != nil {
		return ""
	}
	live := make([]corev1.Pod, 0, len(list.Items))
	for _, p := range list.Items {
		if p.DeletionTimestamp == nil {
			live = append(live, p)
		}
	}
	if len(live) == 0 {
		return owner + " currently has no pods"
	}
	// Running pods first: those are the ones a profile can attach to.
	sort.SliceStable(live, func(i, j int) bool {
		ri, rj := live[i].Status.Phase == corev1.PodRunning, live[j].Status.Phase == corev1.PodRunning
		if ri != rj {
			return ri
		}
		return live[i].Name < live[j].Name
	})
	names := make([]string, 0, maxLivePods)
	for _, p := range live[:min(len(live), maxLivePods)] {
		names = append(names, fmt.Sprintf("%s (%s)", p.Name, p.Status.Phase))
	}
	hint := owner + " currently runs " + strings.Join(names, ", ")
	if extra := len(live) - maxLivePods; extra > 0 {
		hint += fmt.Sprintf(" and %d more", extra)
	}
	return hint
}

// targetContainer reads container_id + pod_uid from the target pod's
// status. Returns an error when the
// pod has no container statuses yet.
func targetContainer(pod *corev1.Pod) (containerID, podUID string, err error) {
	if len(pod.Status.ContainerStatuses) == 0 {
		return "", "", errors.New("pod_profiler: target pod has no container statuses (not running yet)")
	}
	cs := pod.Status.ContainerStatuses[0]
	if cs.ContainerID == "" {
		return "", "", errors.New("pod_profiler: target pod's first container has no containerID")
	}
	return cs.ContainerID, string(pod.UID), nil
}

// containerRuntimeFor picks runtime + host runtime path from the node's
// containerRuntimeVersion. The path
// matters because the profiler pod hostMounts it: stock containerd at
// /run/containerd; k3s at /run/k3s/containerd; CRI-O (OpenShift) at its
// storage root. The runtime portion is the prefix before the first ":"
// ("containerd://1.7.x" → "containerd"), except that the node says "cri-o"
// where the profiler only accepts "crio".
func containerRuntimeFor(node *corev1.Node) (runtimeName, runtimePath string) {
	v := node.Status.NodeInfo.ContainerRuntimeVersion
	if i := strings.IndexByte(v, ':'); i > 0 {
		runtimeName = v[:i]
	} else {
		runtimeName = v
	}
	if runtimeName == "cri-o" || runtimeName == "crio" {
		return "crio", "/var/lib/containers/storage"
	}
	runtimePath = "/run/containerd"
	if strings.Contains(v, "k3s") {
		runtimePath = "/run/k3s/containerd"
	}
	return runtimeName, runtimePath
}

// profilingToolForType is the (lang, profile_type) → (tool, output) map.
// The CPU rows are the legacy map, kept so the same UI calls produce the
// same artefacts. ok is false when the profiler image has no tool that takes
// that kind of profile for the language: those requests used to fall through
// to a CPU sampler, so a "memory" profile came back as a CPU flamegraph with
// nothing saying so.
func profilingToolForType(lang ProgrammingLanguage, pt ProfileType) (tool ProfilingTool, output OutputType, ok bool) {
	switch lang {
	case LangJava:
		if pt == ProfileMemory {
			return ToolJcmd, OutputHeapHistogram, true
		}
		if pt == ProfileCPU {
			return ToolJcmd, OutputThreadDump, true
		}
	case LangPython:
		if pt == ProfileCPU {
			return ToolPyspy, OutputFlameGraph, true
		}
		if pt == ProfileMemory {
			return ToolAustin, OutputRaw, true
		}
	case LangNode:
		if pt == ProfileCPU {
			return ToolPerf, OutputFlameGraph, true
		}
		// No Node memory row. perf only samples stacks, so the profiler
		// replaced the heapdump this used to ask it for with a CPU
		// flamegraph. Its one Node heap path (node-dummy) signals the target
		// to write a heap snapshot, which only a process started with
		// --heapsnapshot-signal does: with no signal configured the profiler
		// sends signal 0, a no-op, and waits out a two-minute timeout; a real
		// one (SIGUSR2) terminates a process that did not opt in, and nothing
		// here can tell whether the target did. Its result also arrives in
		// chunks, which fetchResultFile does not reassemble.
	case LangGo:
		if pt == ProfileCPU {
			return ToolPprof, OutputPprof, true
		}
		if pt == ProfileMemory {
			return ToolPprof, OutputHeapDump, true
		}
	case LangRuby:
		if pt == ProfileCPU {
			return ToolRbspy, OutputFlameGraph, true
		}
	}
	if pt == ProfileMemory {
		return "", "", false
	}
	// Default fallback — (Bpf, FlameGraph) for everything not explicitly mapped.
	return ToolBpf, OutputFlameGraph, true
}

// toolOutputs is what each tool really returns for each kind of profile. It
// follows the profiler's own tool → output table, narrowed to what each tool's
// code path produces for that profile type and that the image can build
// (pprof's raw output needs a Go toolchain the image does not ship). The
// profiler swaps an output its tool cannot produce for that tool's default
// without saying so — asked for a flamegraph, go_pprof returns a CPU profile —
// so a caller's output_type is only safe to pass on when it is listed here.
var toolOutputs = map[ProfilingTool]map[ProfileType][]OutputType{
	ToolJcmd: {
		ProfileCPU:    {OutputThreadDump, OutputJfr},
		ProfileMemory: {OutputHeapHistogram, OutputHeapDump},
	},
	// async-profiler runs with the itimer event (see buildDebuggerPod),
	// which samples CPU time.
	ToolAsyncProfiler: {
		ProfileCPU: {OutputFlameGraph, OutputFlat, OutputTraces, OutputCollapsed, OutputTree, OutputRaw},
	},
	ToolPyspy: {
		ProfileCPU: {OutputFlameGraph, OutputThreadDump, OutputRaw},
	},
	// austin always runs in memory mode here; both outputs render the same
	// allocation samples.
	ToolAustin: {
		ProfileMemory: {OutputRaw, OutputFlameGraph},
	},
	ToolPerf: {
		ProfileCPU: {OutputFlameGraph, OutputRaw},
	},
	ToolBpf: {
		ProfileCPU: {OutputFlameGraph, OutputRaw},
	},
	ToolPprof: {
		ProfileCPU:    {OutputPprof},
		ProfileMemory: {OutputHeapDump},
	},
	ToolRbspy: {
		ProfileCPU: {OutputFlameGraph},
	},
}

func toolProduces(tool ProfilingTool, pt ProfileType, output OutputType) bool {
	for _, o := range toolOutputs[tool][pt] {
		if o == output {
			return true
		}
	}
	return false
}

// resolveTool picks the (tool, output) pair for a request whose language is
// known.
//
// profile_type, when set, decides the tool: it is what the user asked for
// ("memory"), while output_type is a rendering preference — the profiler
// screen sends "flamegraph" with every cpu and memory request. output_type is
// honoured only when a tool that takes this kind of profile can return it;
// otherwise the profile type's default output is used. A caller that names
// the tool gets exactly that tool, as before.
func resolveTool(lang ProgrammingLanguage, req ProfileRequest) (ProfilingTool, OutputType, error) {
	if req.ProfileTool != "" || req.ProfileType == "" {
		tool, output := req.ProfileTool, req.OutputType
		// Default the output before deriving the tool from it: Java's tool
		// depends on the output, and an empty one matched none of its cases,
		// so a bare Java request fell through to eBPF (no JIT frames) instead
		// of async-profiler.
		if output == "" {
			output = OutputFlameGraph
		}
		if tool == "" {
			tool = profilingToolForOutput(lang, output)
		}
		return tool, output, nil
	}
	if req.ProfileType != ProfileCPU && req.ProfileType != ProfileMemory {
		return "", "", fmt.Errorf("pod_profiler: unknown profile_type %q (want %q or %q)",
			req.ProfileType, ProfileCPU, ProfileMemory)
	}
	tool, output, ok := profilingToolForType(lang, req.ProfileType)
	if !ok {
		return "", "", fmt.Errorf("pod_profiler: %s profiling is not available for %s targets — "+
			"the profiler has no %s profiler for this language; ask for a cpu profile instead",
			req.ProfileType, lang, req.ProfileType)
	}
	want := req.OutputType
	switch {
	case want == "" || want == output:
	case toolProduces(tool, req.ProfileType, want):
		output = want
	default:
		// Same profile type, another tool: Java's CPU default is jcmd's
		// thread dump, but a CPU flamegraph comes from async-profiler.
		if alt := profilingToolForOutput(lang, want); toolProduces(alt, req.ProfileType, want) {
			tool, output = alt, want
		}
	}
	return tool, output, nil
}

// profilingToolForOutput is the inverse map (lang, output) → tool. Used
// when the caller specifies an output_type without a tool.
func profilingToolForOutput(lang ProgrammingLanguage, output OutputType) ProfilingTool {
	switch lang {
	case LangJava:
		switch output {
		case OutputJfr, OutputThreadDump, OutputHeapDump, OutputHeapHistogram:
			return ToolJcmd
		case OutputFlameGraph, OutputFlat, OutputTraces, OutputCollapsed, OutputTree, OutputRaw:
			return ToolAsyncProfiler
		}
	case LangPython:
		return ToolPyspy
	case LangNode:
		return ToolPerf
	case LangGo:
		return ToolPprof
	case LangRuby:
		return ToolRbspy
	}
	return ToolBpf
}

// pprofEndpointFailure is a Go profile that failed because the target's
// /debug/pprof endpoint could not be read, as opposed to the profiler or
// the process failing.
type pprofEndpointFailure struct {
	// Ports are the ports the profiler tried; empty when its error named none.
	Ports []string
	// Status is the HTTP status the endpoint answered with; 0 when it did
	// not answer, or when the profiler did not say (see Denied).
	Status int
	// Denied is set when the endpoint wants credentials and the profiler did
	// not say whether it answered 401 or 403.
	Denied bool
	// Reset is set when the port took the connection and dropped it without
	// an HTTP answer — what a gRPC or other non-HTTP/1.1 listener does.
	Reset bool
}

func (f pprofEndpointFailure) String() string {
	if len(f.Ports) > 1 {
		// Each port failed its own way, so no single cause covers them all.
		return "the profiler could not read /debug/pprof on any port it tried (:" + strings.Join(f.Ports, ", :") + ")"
	}
	on := ""
	if len(f.Ports) == 1 {
		on = " on :" + f.Ports[0]
	}
	switch {
	case f.Denied:
		return "the pprof endpoint" + on + " requires authentication"
	case f.Status == 401:
		return "the pprof endpoint" + on + " requires authentication (HTTP 401)"
	case f.Status == 403:
		return "the pprof endpoint" + on + " refused the request (HTTP 403)"
	case f.Status == 404:
		return "the target serves no /debug/pprof" + on + " (HTTP 404)"
	case f.Reset:
		return "the target reset the connection to its pprof endpoint" + on +
			" without answering — that port does not serve /debug/pprof over HTTP"
	default:
		return "nothing in the target accepted a connection to its pprof endpoint" + on
	}
}

// The profiler's errors come in two wordings, and operators can pin an image
// with either. Up to application-profiler 0.1.1 it quoted wget's output. Since
// then it explains 401/403, 404 and a refused connection itself (function
// pprofScrapeError in its go_pprof.go) and quotes wget or curl for the rest.
var (
	// pprofScrapeRe matches an error about reading the endpoint, as opposed
	// to one from finding or entering the target.
	pprofScrapeRe = regexp.MustCompile(`/debug/pprof|no listening port found|the pprof endpoint on :\d+|nothing listening on :\d+`)
	// pprofPortRe finds each port tried, in the scraped URL or in the
	// profiler's own wording ("… on :8080").
	pprofPortRe   = regexp.MustCompile(`(?://127\.0\.0\.1:| on :)(\d+)`)
	pprofStatusRe = regexp.MustCompile(`(?:HTTP/\d(?:\.\d)? |ERROR )(401|403|404)\b`)
	// The profiler words 401 and 403 the same.
	pprofDeniedRe    = regexp.MustCompile(`the pprof endpoint on :\d+ requires authentication`)
	pprofNoHandlerRe = regexp.MustCompile(`no /debug/pprof handler on :\d+`)
	// busybox wget says "can't connect to remote host (…): Connection
	// refused"; the profiler says "nothing listening on :8080", or "no
	// listening port found" when it cannot tell which port the process
	// serves on.
	pprofRefusedRe = regexp.MustCompile(`(?i)connection refused|can't connect to remote host|nothing listening on :\d+|no listening port found`)
	// busybox wget says "error getting response: Connection reset by peer"
	// when the port is not an HTTP/1.1 server. The profiler scrapes the
	// first port the process listens on, which is often a gRPC one.
	pprofResetRe = regexp.MustCompile(`(?i)connection reset by peer|error getting response`)
)

// classifyPprofFailure reads the profiler's error for a Go pprof run and
// reports whether it failed on the endpoint itself: an HTTP 401/403/404 from
// /debug/pprof, no listener on the port it tried, or a port that does not
// speak HTTP. The profiler may have tried several ports or processes; one
// such failure among them is enough.
func classifyPprofFailure(reason string) (pprofEndpointFailure, bool) {
	var f pprofEndpointFailure
	for _, m := range pprofPortRe.FindAllStringSubmatch(reason, -1) {
		if !slices.Contains(f.Ports, m[1]) {
			f.Ports = append(f.Ports, m[1])
		}
	}
	// A guessed port's error carries "no listening port found" in front of
	// what that port answered, so the answers are checked first.
	switch {
	case !pprofScrapeRe.MatchString(reason):
		// Not the endpoint scrape that failed.
	case pprofDeniedRe.MatchString(reason):
		f.Denied = true
		return f, true
	case pprofNoHandlerRe.MatchString(reason):
		f.Status = 404
		return f, true
	case pprofStatusRe.MatchString(reason):
		f.Status, _ = strconv.Atoi(pprofStatusRe.FindStringSubmatch(reason)[1])
		return f, true
	case pprofRefusedRe.MatchString(reason):
		return f, true
	case pprofResetRe.MatchString(reason):
		f.Reset = true
		return f, true
	}
	return pprofEndpointFailure{}, false
}

// buildDebuggerArgs is the closed bag-of-fields for buildDebuggerPod —
// passing eight separate strings into one constructor scrambles the
// reading order. The struct keeps the call site self-documenting.
type buildDebuggerArgs struct {
	Name                 string
	Namespace            string
	NodeName             string
	Image                string
	Lang                 ProgrammingLanguage
	Tool                 ProfilingTool
	Output               OutputType
	PodUID               string
	ContainerID          string
	ContainerRuntime     string
	ContainerRuntimePath string
	DurationSeconds      int
}

// debuggerContainer is the name of the profiler container in the debugger
// pod — the one logs are read from and the result file is copied out of.
const debuggerContainer = "profiler"

// debuggerGraceSeconds is how long the profiler stays up after profiling, so
// its result file can be copied out.
const debuggerGraceSeconds = 600

// buildDebuggerPod constructs the privileged profiler pod the action
// spawns on the target node.
// — same /app/agent command, same args, same hostPath volumes.
func buildDebuggerPod(a buildDebuggerArgs) *corev1.Pod {
	cmd := []string{
		"/app/agent",
		"--target-container-runtime", a.ContainerRuntime,
		"--target-container-runtime-path", a.ContainerRuntimePath,
		"--target-pod-uid", a.PodUID,
		"--target-container-id", a.ContainerID,
		"--lang", string(a.Lang),
		"--event-type", "itimer",
		"--profiling-tool", string(a.Tool),
		"--output-type", string(a.Output),
		"--grace-period-ending", fmt.Sprintf("%ds", debuggerGraceSeconds),
		"--duration", fmt.Sprintf("%ds", a.DurationSeconds),
		"--compressor-type", "gzip",
	}

	dirOrCreate := corev1.HostPathDirectoryOrCreate
	volumes := []corev1.Volume{
		{
			Name: "modules",
			VolumeSource: corev1.VolumeSource{
				HostPath: &corev1.HostPathVolumeSource{Path: "/lib/modules", Type: &dirOrCreate},
			},
		},
		{
			Name: "target-filesystem",
			VolumeSource: corev1.VolumeSource{
				HostPath: &corev1.HostPathVolumeSource{Path: a.ContainerRuntimePath, Type: &dirOrCreate},
			},
		},
	}
	mounts := []corev1.VolumeMount{
		{Name: "modules", MountPath: "/lib/modules"},
		{Name: "target-filesystem", MountPath: a.ContainerRuntimePath},
	}

	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      a.Name,
			Namespace: a.Namespace,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "nudgebee-agent",
				"nudgebee.com/role":            "pod-profiler",
			},
		},
		Spec: corev1.PodSpec{
			NodeName:      a.NodeName,
			RestartPolicy: corev1.RestartPolicyNever,
			// Stops a privileged pod the agent died before deleting.
			ActiveDeadlineSeconds: ptr.To(debuggerDeadlineSeconds(a.DurationSeconds)),
			HostPID:               true, // profiler reads /proc/<pid> across containers
			// Runs as the workload namespace's default account; it never calls
			// the API, so it gets no token.
			AutomountServiceAccountToken: ptr.To(false),
			Volumes:                      volumes,
			Containers: []corev1.Container{{
				Name:    debuggerContainer,
				Image:   a.Image,
				Command: cmd,
				SecurityContext: &corev1.SecurityContext{
					Privileged: ptr.To(true),
					Capabilities: &corev1.Capabilities{
						Add: []corev1.Capability{"SYS_ADMIN"},
					},
				},
				VolumeMounts: mounts,
			}},
		},
	}
}

// debuggerDeadlineSeconds outlasts any run the agent still waits on: up to five
// times the profile length to become ready (see runDebugger), the profile
// itself, and the grace period in which its result is copied out.
func debuggerDeadlineSeconds(durationSeconds int) int64 {
	return int64(durationSeconds)*6 + debuggerGraceSeconds
}

// generateDebuggerPodName produces a DNS-safe unique name for the
// debugger pod. Uses a time-derived suffix so concurrent profile runs
// against the same target don't collide.
func generateDebuggerPodName() string {
	return fmt.Sprintf("nudgebee-profiler-%d", time.Now().UnixNano())
}

// Waiting reasons that end the wait for the debugger pod. The first set
// cannot clear on its own; the second is a failed image pull the kubelet keeps
// retrying, tolerated for imagePullGrace.
var (
	unstartableReasons = map[string]bool{
		"InvalidImageName":           true,
		"ErrImageNeverPull":          true,
		"CreateContainerConfigError": true,
	}
	imagePullReasons = map[string]bool{
		"ErrImagePull":     true,
		"ImagePullBackOff": true,
	}
)

var (
	errDebuggerFailed      = errors.New("debugger pod failed")
	errDebuggerUnstartable = errors.New("debugger pod cannot start")
)

// waitForPodReady polls until all containers in the pod are ready or
// timeout. Treats "all ContainerStatuses ready=true" as the readiness
// signal. A pod that failed, or that is stuck on an image it cannot pull,
// ends the wait early, and the error carries what the pod reported — its
// status, its container's exit, and the tail of its log — read now, before
// the caller's cleanup deletes the pod and all of it with it.
func (h *ProfilerHandler) waitForPodReady(ctx context.Context, namespace, name string, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	pollCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	var last *corev1.Pod
	var pullFailingSince time.Time
	err := wait.PollUntilContextCancel(pollCtx, 2*time.Second, true, func(ctx context.Context) (bool, error) {
		p, err := h.cs.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		last = p
		switch p.Status.Phase {
		case corev1.PodFailed:
			return false, errDebuggerFailed
		case corev1.PodSucceeded:
			// The profiler already exited 0. Its events are in the log,
			// which streamUntilResult reads to the end.
			return true, nil
		}
		if len(p.Status.ContainerStatuses) == 0 {
			return false, nil
		}
		ready := true
		for _, cs := range p.Status.ContainerStatuses {
			if cs.State.Terminated != nil && cs.State.Terminated.ExitCode != 0 {
				return false, errDebuggerFailed
			}
			if w := cs.State.Waiting; w != nil {
				if unstartableReasons[w.Reason] {
					return false, errDebuggerUnstartable
				}
				if imagePullReasons[w.Reason] {
					if pullFailingSince.IsZero() {
						pullFailingSince = time.Now()
					}
					if time.Since(pullFailingSince) >= h.imagePullGrace {
						return false, errDebuggerUnstartable
					}
				}
			}
			if !cs.Ready {
				ready = false
			}
		}
		return ready, nil
	})
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errDebuggerFailed):
		return fmt.Errorf("%w: %s", errDebuggerFailed,
			describeDebugger(last, h.debuggerLogTail(ctx, namespace, name)))
	case errors.Is(err, errDebuggerUnstartable):
		return fmt.Errorf("%w: %s", errDebuggerUnstartable, describeDebugger(last, nil))
	case last != nil && pollCtx.Err() != nil:
		return fmt.Errorf("debugger pod not ready after %s: %s",
			time.Since(start).Round(time.Second), describeDebugger(last, nil))
	}
	return fmt.Errorf("wait for debugger pod: %w", err)
}

// debuggerLogTail returns the last lines the debugger container wrote, or nil
// when they cannot be read. The read is detached from ctx so the details of a
// run that ran out of time can still be collected.
func (h *ProfilerHandler) debuggerLogTail(ctx context.Context, namespace, name string) []string {
	lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), debuggerLogTailTimeout)
	defer cancel()
	stream, err := h.cs.CoreV1().Pods(namespace).GetLogs(name, &corev1.PodLogOptions{
		Container: debuggerContainer,
		TailLines: ptr.To(int64(debuggerLogTailLines)),
	}).Stream(lctx)
	if err != nil {
		return nil
	}
	defer func() { _ = stream.Close() }()
	var tail lineTail
	scanner := bufio.NewScanner(io.LimitReader(stream, 256<<10))
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	for scanner.Scan() {
		tail.add(scanner.Text())
	}
	return tail.lines()
}

// debuggerSettled re-reads the debugger pod after its log stream ended, giving
// the kubelet a few seconds to record how the container exited — the stream
// closes as the process dies, a moment before the pod status says so.
func (h *ProfilerHandler) debuggerSettled(ctx context.Context, namespace, name string) *corev1.Pod {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), debuggerLogTailTimeout)
	defer cancel()
	var last *corev1.Pod
	_ = wait.PollUntilContextCancel(ctx, 500*time.Millisecond, true, func(ctx context.Context) (bool, error) {
		p, err := h.cs.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, nil
		}
		last = p
		if p.Status.Phase == corev1.PodFailed || p.Status.Phase == corev1.PodSucceeded {
			return true, nil
		}
		for _, cs := range p.Status.ContainerStatuses {
			if cs.State.Terminated != nil {
				return true, nil
			}
		}
		return false, nil
	})
	return last
}

// describeDebugger renders what the debugger pod reported about itself:
// phase, pod-level reason (Evicted, OutOfmemory, …), each container's exit or
// waiting reason, then the log tail. A nil pod leaves just the log tail.
func describeDebugger(p *corev1.Pod, logTail []string) string {
	var parts []string
	if p != nil {
		phase := string(p.Status.Phase)
		if phase == "" {
			phase = string(corev1.PodPending)
		}
		s := "phase " + phase
		if why := joinReason(p.Status.Reason, oneLine(p.Status.Message)); why != "" {
			s += " (" + why + ")"
		}
		parts = append(parts, s)
		for _, cs := range p.Status.ContainerStatuses {
			switch {
			case cs.State.Terminated != nil:
				t := cs.State.Terminated
				reason := t.Reason
				if reason == "" {
					reason = "terminated"
				}
				s := fmt.Sprintf("container %s exited: %s, exit code %d", cs.Name, reason, t.ExitCode)
				if msg := oneLine(t.Message); msg != "" {
					s += ": " + msg
				}
				parts = append(parts, s)
			case cs.State.Waiting != nil && cs.State.Waiting.Reason != "":
				w := cs.State.Waiting
				parts = append(parts, "container "+cs.Name+" waiting: "+joinReason(w.Reason, oneLine(w.Message)))
			}
		}
	}
	if len(logTail) > 0 {
		parts = append(parts, "last log lines:\n  "+strings.Join(logTail, "\n  "))
	}
	return strings.Join(parts, "; ")
}

// joinReason joins a reason and its message, either of which may be empty.
func joinReason(parts ...string) string {
	kept := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, ": ")
}

// maxDetailLen bounds one message or log line quoted into an error.
const maxDetailLen = 300

// oneLine flattens and bounds a status message or log line for an error.
func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > maxDetailLen {
		s = strings.ToValidUTF8(s[:maxDetailLen], "") + "…"
	}
	return s
}

// lineTail keeps the last debuggerLogTailLines log lines, rendered for an
// error message.
type lineTail struct {
	buf []string
}

func (t *lineTail) add(line string) {
	line = strings.TrimSpace(line)
	if line == "" {
		return
	}
	if len(t.buf) == debuggerLogTailLines {
		t.buf = t.buf[1:]
	}
	t.buf = append(t.buf, compactLogLine(line))
}

func (t *lineTail) lines() []string { return t.buf }

// compactLogLine renders one profiler log line for an error. The profiler
// writes JSON events; they are cut down to their payload so the tail reads as
// text. Anything else (a Go panic, a shell error) is kept as written.
func compactLogLine(line string) string {
	var ev resultEvent
	if strings.HasPrefix(line, "{") && json.Unmarshal([]byte(line), &ev) == nil && ev.Type != "" {
		for _, k := range []string{"reason", "msg", "stage", "file"} {
			if v, ok := ev.Data[k].(string); ok && v != "" {
				return oneLine(ev.Type + ": " + v)
			}
		}
	}
	return oneLine(line)
}

// resultEvent is one parsed JSON line from the profiler pod's stdout.
// Three event shapes — `progress`, `error`, `result`. We only act on
// `result` and `error`/`progress.stage=ended`; other events are
// progress noise.
type resultEvent struct {
	Type string                 `json:"type"`
	Data map[string]interface{} `json:"data"`
}

// profilerError is an `error` event from the profiler: the debugger pod ran,
// and the profiler inside it gave up. Reason is the profiler's own message.
type profilerError struct {
	Reason string
}

func (e *profilerError) Error() string {
	return "pod_profiler: profiler reported error: " + e.Reason
}

var (
	errEndedWithoutResult = errors.New("profiler ended without emitting a result event")
	errStreamClosed       = errors.New("log stream closed before result")
)

// streamUntilResult tails the profiler pod's logs, parses each line as
// JSON, and returns the first `result` event's data. Returns an error
// if the pod reports `error` or terminates without producing a result.
//
// Implementation note: client-go's GetLogs+Stream gives a long-lived
// reader we can scan line-by-line. We don't use Watch here because the
// line-streaming path is simpler and matches what kubectl logs -f emits.
func (h *ProfilerHandler) streamUntilResult(ctx context.Context, namespace, name string) (map[string]interface{}, error) {
	req := h.cs.CoreV1().Pods(namespace).GetLogs(name, &corev1.PodLogOptions{Container: debuggerContainer, Follow: true})
	stream, err := req.Stream(ctx)
	if err != nil {
		return nil, fmt.Errorf("pod_profiler: open log stream: %w", err)
	}
	defer func() { _ = stream.Close() }()

	res, tail, err := readProfilerEvents(stream)
	if err == nil {
		return res, nil
	}
	var perr *profilerError
	if errors.As(err, &perr) {
		return nil, err
	}
	// No verdict from the profiler. When the stream closed on its own, the
	// container most likely died (OOMKilled, a crash, an eviction), and only
	// the pod status says so. When the profiler said "ended", or the run ran
	// out of time, the pod is still running and the log says how far it got.
	var p *corev1.Pod
	if !errors.Is(err, errEndedWithoutResult) && ctx.Err() == nil {
		p = h.debuggerSettled(ctx, namespace, name)
	}
	if p == nil && len(tail) == 0 {
		return nil, fmt.Errorf("pod_profiler: %w", err)
	}
	return nil, fmt.Errorf("pod_profiler: %w: %s", err, describeDebugger(p, tail))
}

// readProfilerEvents scans the profiler's event stream up to its verdict: the
// first `result` event's data, or a *profilerError for an `error` event. It
// also returns the last lines read, for the error when there is no verdict.
func readProfilerEvents(r io.Reader) (map[string]interface{}, []string, error) {
	scanner := bufio.NewScanner(r)
	// Profiler events can be large (chunked-result manifests have
	// per-chunk metadata). Bump the scanner buffer past the default 64K.
	scanner.Buffer(make([]byte, 1<<20), 16<<20)

	var tail lineTail
	endedSeen := false
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		tail.add(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var ev resultEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		switch ev.Type {
		case "result":
			return ev.Data, nil, nil
		case "error":
			reason, _ := ev.Data["reason"].(string)
			if reason == "" {
				reason = fmt.Sprintf("%v", ev.Data)
			}
			return nil, nil, &profilerError{Reason: reason}
		case "progress":
			if stage, _ := ev.Data["stage"].(string); stage == "ended" {
				endedSeen = true
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, tail.lines(), fmt.Errorf("log scan: %w", err)
	}
	if endedSeen {
		return nil, tail.lines(), errEndedWithoutResult
	}
	return nil, tail.lines(), errStreamClosed
}

// fetchResultFile reads `result.file` (or the first chunk file) out of
// the profiler pod via tar-exec and validates the MD5 checksum.
func (h *ProfilerHandler) fetchResultFile(ctx context.Context, namespace, name string, resultData map[string]interface{}) (*profileFile, error) {
	filename, _ := resultData["file"].(string)
	wantSum, _ := resultData["checksum"].(string)
	if filename == "" {
		return nil, errors.New("pod_profiler: result missing `file`")
	}

	copyFile := h.copyFile
	if copyFile == nil {
		copyFile = func(ctx context.Context, namespace, pod, container, path string) ([]byte, error) {
			return copyFileFromPod(ctx, h.cs, h.restCfg, namespace, pod, container, path)
		}
	}
	contents, err := copyFile(ctx, namespace, name, debuggerContainer, filename)
	if err != nil {
		return nil, fmt.Errorf("pod_profiler: copy file: %w", err)
	}
	if wantSum != "" {
		gotSum := md5sumHex(contents)
		if gotSum != wantSum {
			return nil, fmt.Errorf("pod_profiler: checksum mismatch (got %s, want %s)", gotSum, wantSum)
		}
	}
	return &profileFile{Name: filename, Contents: contents}, nil
}

// copyFileFromPod runs `tar cf - <path>` inside the named container and
// reads stdout, returning the file's raw bytes. This is the same
// mechanism `kubectl cp` uses; we invoke it directly via SPDY exec so
// no kubectl binary needs to be in the agent image.
//
// We constrain to a single file (not a directory) because tar-streaming
// a directory tree is more complex than the action needs and the legacy
// playbook copied just one file at a time.
func copyFileFromPod(ctx context.Context, cs kubernetes.Interface, restCfg *rest.Config, namespace, pod, container, srcPath string) ([]byte, error) {
	if cs == nil || restCfg == nil {
		return nil, errors.New("pod_profiler: kube client not configured")
	}
	restReq := cs.CoreV1().RESTClient().Post().
		Resource("pods").
		Name(pod).
		Namespace(namespace).
		SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: container,
			Command:   []string{"tar", "cf", "-", srcPath},
			Stdin:     false,
			Stdout:    true,
			Stderr:    true,
		}, scheme.ParameterCodec)
	exec, err := remotecommand.NewSPDYExecutor(restCfg, "POST", restReq.URL())
	if err != nil {
		return nil, fmt.Errorf("build SPDY executor: %w", err)
	}
	var stdout, stderr strings.Builder
	streamErr := exec.StreamWithContext(ctx, remotecommand.StreamOptions{Stdout: writerFor(&stdout), Stderr: writerFor(&stderr)})
	if streamErr != nil {
		return nil, fmt.Errorf("tar exec: %w (stderr: %s)", streamErr, stderr.String())
	}
	return extractTarSingleFile(strings.NewReader(stdout.String()), srcPath)
}

// writerFor adapts strings.Builder to io.Writer (it already implements
// it since 1.12, but we wrap so the call site reads cleanly).
func writerFor(b *strings.Builder) io.Writer { return b }

// md5sumHex computes the md5 hex digest of the file bytes (matches
// calculate_checksum). md5 here is a content fingerprint, not a
// security primitive.
func md5sumHex(b []byte) string {
	sum := md5.Sum(b) //nolint:gosec // content fingerprint
	return hex.EncodeToString(sum[:])
}
