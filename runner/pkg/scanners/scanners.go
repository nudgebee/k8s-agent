// Package scanners exposes generic Kubernetes Job primitives the api-server
// uses to orchestrate scanners (Trivy, Popeye, KRR, kube-bench, cert-scanner,
// Nova helm-upgrade, k8s-version-upgrade) and any future Job-shaped action.
//
// The agent intentionally has NO knowledge of scanner semantics. The
// api-server constructs a JobSpec (image, args, security context, volumes)
// and passes it through schedule_k8s_job; the agent enforces hygiene gates
// (namespace clamp, TTL clamp, BackoffLimit clamp, concurrency cap, log size
// cap) and bounds what the pod may touch on the node (podpolicy.go: no
// privileged containers or host network, only read-only listed host paths).
// Adding a new scanner is a pure api-server change unless it needs node
// access beyond that bound.
//
// Action surface (registered in handlers.go):
//   - schedule_k8s_job  : create a Job from a server-supplied JobSpec
//   - wait_for_k8s_job  : poll Job status (single call; orchestrator loops)
//   - get_k8s_job_logs  : fetch (capped) stdout from the Job's pod
package scanners

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
)

// Hygiene constants — agent-enforced, server cannot override.
const (
	jobTTLSeconds   int32 = 600 // 10 min after-finish cleanup
	jobBackoffLimit int32 = 0   // fail-fast; orchestrator decides retries
	// minJobActiveDeadlineSeconds is the floor for every Job's
	// ActiveDeadlineSeconds. Without a deadline a Job whose pod never starts its
	// container — wedged in ImagePullBackOff, or unschedulable because the pinned
	// NodeName went away — stays Active with no terminal condition forever, which
	// makes it invisible to both cleanup paths (the TTLAfterFinished controller
	// and our own reaper are finished-only). 30 min is a pure hygiene backstop,
	// comfortably above the api-server orchestrator's 15-min poll budget, so it
	// never cuts short a scan the orchestrator would still accept.
	minJobActiveDeadlineSeconds int64 = 1800

	// unschedulableGrace is how long a pod may stay Unschedulable before the Job
	// is reported Failed. Long enough for a cluster autoscaler to add a node.
	unschedulableGrace = 5 * time.Minute
	// noPodGrace is how long a started Job may have no pod at all before it is
	// reported Failed: admission (an OpenShift SCC, Pod Security, a webhook or a
	// quota) refused every pod the Job controller tried to create.
	noPodGrace               = 2 * time.Minute
	defaultMaxConcurrent int = 5
	// 64 MiB raw stdout cap — large enough to absorb trivy_cis (~17 MiB) and
	// kube_bench full reports without truncation. Agent gzips before sending,
	// so the wire payload is typically ~5-10x smaller than the raw cap.
	defaultLogCapBytes   int = 64 << 20 // 64 MiB
	jobNameRandomBytes   int = 4        // → 8 hex chars
	managedByLabel           = "app.kubernetes.io/managed-by"
	managedByValue           = "nudgebee-agent"
	orchestratorLabel        = "nudgebee.com/orchestrator"
	orchestratorValue        = "api-server"
	jobUUIDLabel             = "nudgebee.com/job-uuid"
	jobNameSelectorLabel     = "job-name"
)

// Runner schedules and watches Jobs. Stateless apart from the K8s client and
// per-Runner namespace + default ServiceAccount; the per-Job hygiene gates
// live in primitives.go and reach Runner via BuildJob.
type Runner struct {
	Client            kubernetes.Interface
	Namespace         string // hard-clamped — server cannot override
	DefaultSA         string // every scan pod runs as this; JobSpec.ServiceAccount is ignored
	MaxConcurrentJobs int    // 0 → defaultMaxConcurrent
	LogCapBytes       int    // 0 → defaultLogCapBytes

	// AutoCopyPullSecrets gates the JobSpec.ImagePullSecretsFrom behavior. When
	// false (default), the field is ignored and the agent never reads or copies
	// registry credentials — scans rely on whatever pull secrets the scanner
	// ServiceAccount already carries. Set from SCANNER_AUTO_COPY_PULL_SECRETS.
	AutoCopyPullSecrets bool

	// NodeAccessImages are the image repositories that may run with hostPID or
	// a hostPath volume (see validatePodSettings). Set from
	// SCANNER_NODE_ACCESS_IMAGES; NewRunner starts from DefaultNodeAccessImages.
	NodeAccessImages map[string]struct{}
}

// NewRunner returns a Runner with the canonical defaults.
//
// namespace defaults to "nudgebee-agent" when empty; the api-server's choice
// of namespace is ignored — the agent enforces the namespace it was deployed
// with so a misbehaving caller can't pile Jobs into kube-system.
func NewRunner(cs kubernetes.Interface, namespace, serviceAccount string) *Runner {
	if namespace == "" {
		namespace = "nudgebee-agent"
	}
	return &Runner{
		Client:            cs,
		Namespace:         namespace,
		DefaultSA:         serviceAccount,
		MaxConcurrentJobs: defaultMaxConcurrent,
		LogCapBytes:       defaultLogCapBytes,
		NodeAccessImages:  DefaultNodeAccessImages,
	}
}

// BuildJob materializes a *batchv1.Job from a server-supplied JobSpec.
//
// Hygiene the agent enforces (server cannot override):
//   - Job runs in r.Namespace.
//   - TTLSecondsAfterFinished = 600 (10 min cleanup).
//   - ActiveDeadlineSeconds = max(spec.TimeoutHintSeconds, 1800), so a Job that
//     can never make progress becomes terminal on its own and the normal
//     finished-Job cleanup applies.
//   - BackoffLimit = 0 (fail-fast).
//   - app.kubernetes.io/managed-by + nudgebee.com/orchestrator labels are stamped.
//   - A per-Job UUID label is added for audit.
//
// Caller is expected to validate JobSpec first; BuildJob will not reject a
// missing NamePrefix or Image — that's the primitive's job before BuildJob
// is called.
func (r *Runner) BuildJob(spec JobSpec, jobName, jobUUID string) *batchv1.Job {
	envs := make([]corev1.EnvVar, 0, len(spec.Env))
	for k, v := range spec.Env {
		envs = append(envs, corev1.EnvVar{Name: k, Value: v})
	}
	container := corev1.Container{
		Name:         "scanner",
		Image:        spec.Image,
		Command:      spec.Command,
		Args:         spec.Args,
		Env:          envs,
		VolumeMounts: spec.VolumeMounts,
		Resources:    spec.Resources,
	}
	if spec.ImagePullPolicy != "" {
		container.ImagePullPolicy = corev1.PullPolicy(spec.ImagePullPolicy)
	}
	// SecurityContext is built only when the server asks for a specific runAsUser
	// (image_scanner runs as root so trivy can read the whole rootfs). Privileged
	// and HostNetwork are never copied: validatePodSettings refuses them before
	// BuildJob runs, and BuildJob does not rely on that.
	if spec.RunAsUser != nil {
		container.SecurityContext = &corev1.SecurityContext{RunAsUser: spec.RunAsUser}
	}
	// A pod that reaches the node (hostPID, host paths) keeps one capability,
	// DAC_OVERRIDE, so root can read node config whose file modes would
	// otherwise hide it (the mounts are read-only, so it grants no writes).
	// With hostPID, the default set would let a root container open other
	// containers' processes through /proc; one capability does not, because
	// that needs every capability the other process holds. DAC_READ_SEARCH is
	// not used: it allows open_by_handle_at, which reads outside the mount.
	if nodeAccess(spec) {
		if container.SecurityContext == nil {
			container.SecurityContext = &corev1.SecurityContext{}
		}
		container.SecurityContext.Capabilities = &corev1.Capabilities{
			Drop: []corev1.Capability{"ALL"},
			Add:  []corev1.Capability{"DAC_OVERRIDE"},
		}
		container.SecurityContext.AllowPrivilegeEscalation = ptr.To(false)
	}

	// Every scan pod runs as the agent's scanner account. A caller-named account
	// could be any account in this namespace, the runner's own included.
	saName := r.DefaultSA
	if spec.ServiceAccount != "" && spec.ServiceAccount != saName {
		slog.Warn("schedule_k8s_job: ignoring requested service account",
			"requested", spec.ServiceAccount, "using", saName, "job", jobName)
	}

	// Host path mounts are read-only (validatePodSettings), and recursively so
	// where the node supports it: a plain read-only bind leaves mounts below
	// the host path, such as pod volumes under /var/lib/kubelet, writable.
	hostPathVolumes := map[string]bool{}
	for _, v := range spec.Volumes {
		if v.HostPath != nil {
			hostPathVolumes[v.Name] = true
		}
	}
	container.VolumeMounts = recursiveReadOnly(container.VolumeMounts, hostPathVolumes)
	var initContainers []corev1.Container
	for _, c := range spec.InitContainers {
		c.VolumeMounts = recursiveReadOnly(c.VolumeMounts, hostPathVolumes)
		initContainers = append(initContainers, c)
	}

	podSpec := corev1.PodSpec{
		RestartPolicy:      corev1.RestartPolicyNever,
		InitContainers:     initContainers,
		Containers:         []corev1.Container{container},
		HostPID:            spec.HostPID,
		NodeName:           spec.NodeName,
		NodeSelector:       spec.NodeSelector,
		ServiceAccountName: saName,
		// NoAPIAccess drops the token for scans that never call the API.
		AutomountServiceAccountToken: ptr.To(!spec.NoAPIAccess),
		Volumes:                      spec.Volumes,
	}

	ttl := jobTTLSeconds
	backoff := jobBackoffLimit
	// Give the Job a wall-clock deadline so Kubernetes terminates it if it never
	// reaches a terminal state on its own. A scanner that declares a longer budget
	// (nova's helm-chart-upgrade sends 3000s) keeps it — the floor only applies to
	// specs that declare nothing.
	deadline := minJobActiveDeadlineSeconds
	if hint := int64(spec.TimeoutHintSeconds); hint > deadline {
		deadline = hint
	}
	labels := map[string]string{
		managedByLabel:    managedByValue,
		orchestratorLabel: orchestratorValue,
		jobUUIDLabel:      jobUUID,
	}
	// The pod carries the Job's labels too, so anything watching pods (the
	// agent's own finding triggers, kube-state-metrics alerting) can tell a scan
	// pod from a workload pod without looking up its owner.
	podLabels := map[string]string{jobNameSelectorLabel: jobName}
	for k, v := range labels {
		podLabels[k] = v
	}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: r.Namespace,
			Labels:    labels,
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:            &backoff,
			TTLSecondsAfterFinished: &ttl,
			ActiveDeadlineSeconds:   &deadline,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: podLabels,
				},
				Spec: podSpec,
			},
		},
	}
}

// recursiveReadOnly returns mounts with RecursiveReadOnly set to IfPossible on
// every read-only mount of a host path volume. IfPossible falls back to a plain
// read-only mount on nodes whose runtime cannot do it.
func recursiveReadOnly(mounts []corev1.VolumeMount, hostPathVolumes map[string]bool) []corev1.VolumeMount {
	if len(mounts) == 0 {
		return mounts
	}
	out := make([]corev1.VolumeMount, len(mounts))
	for i, m := range mounts {
		if hostPathVolumes[m.Name] && m.ReadOnly {
			m.RecursiveReadOnly = ptr.To(corev1.RecursiveReadOnlyIfPossible)
		}
		out[i] = m
	}
	return out
}

// makeJobName returns "<prefix>-<8-hex>". Prefix is sanitized so an attacker
// or a buggy api-server can't smuggle a non-DNS-1123 name into the apiserver.
func makeJobName(prefix string) (string, error) {
	clean := sanitizeDNSPrefix(prefix)
	if clean == "" {
		return "", errors.New("name_prefix is required and must contain at least one DNS-1123 character")
	}
	var buf [4]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("rand: %w", err)
	}
	suffix := hex.EncodeToString(buf[:])
	// Job name max is 63 chars (DNS-1123). Reserve 9 for "-<8hex>".
	const max = 63 - 1 - 8
	if len(clean) > max {
		clean = clean[:max]
	}
	return clean + "-" + suffix, nil
}

func sanitizeDNSPrefix(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	prevDash := false
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			prevDash = false
		default:
			if !prevDash {
				b.WriteRune('-')
				prevDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

// listManagedJobs counts Jobs the agent itself created that haven't reached
// a terminal state. Used by primitives.go for the concurrency cap.
func (r *Runner) listManagedJobs(ctx context.Context) (int, error) {
	jobs, err := r.Client.BatchV1().Jobs(r.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: managedByLabel + "=" + managedByValue + "," + orchestratorLabel + "=" + orchestratorValue,
	})
	if err != nil {
		return 0, err
	}
	active := 0
	for i := range jobs.Items {
		if !jobIsTerminal(&jobs.Items[i]) {
			active++
		}
	}
	return active, nil
}

func jobIsTerminal(j *batchv1.Job) bool {
	for _, c := range j.Status.Conditions {
		if c.Status != corev1.ConditionTrue {
			continue
		}
		if c.Type == batchv1.JobComplete || c.Type == batchv1.JobFailed {
			return true
		}
	}
	return false
}

// jobStatusSnapshot returns ("Running" | "Complete" | "Failed", reason).
// Empty string for status when the Job hasn't reached a condition yet.
func jobStatusSnapshot(j *batchv1.Job) (string, string) {
	for _, c := range j.Status.Conditions {
		if c.Status != corev1.ConditionTrue {
			continue
		}
		if c.Type == batchv1.JobComplete {
			return "Complete", c.Message
		}
		if c.Type == batchv1.JobFailed {
			return "Failed", c.Message
		}
	}
	return "Running", ""
}

// imagePullFailure reports whether the Job's pod is wedged on an image it will
// never get — the container is Waiting with reason ImagePullBackOff, ErrImagePull
// or ErrImageNeverPull. This is terminal in practice (a missing tag, a private
// registry the scanner can't authenticate to, or — for image_scanner, which runs
// pull-policy Never by design — a node-local image that has since been evicted
// won't fix itself) but the kubelet
// never starts the container, so the Job earns no Failed condition and would
// otherwise poll as "Running" until the orchestrator's overall deadline — never
// getting deleted, never reaped (TTL and the reaper only touch finished Jobs).
// Surfacing it as Failed lets the orchestrator stop early, delete the Job, and
// record a precise reason. Best-effort: a list error yields ("", false) so the
// caller falls back to the condition-based snapshot.
//
// Both init and main container statuses are checked — the scanner container is
// the target image being pulled, but a broken TrivyImage would wedge the init
// container the same way.
func (r *Runner) imagePullFailure(ctx context.Context, jobName string) (string, bool) {
	pods, err := r.Client.CoreV1().Pods(r.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: jobNameSelectorLabel + "=" + jobName,
	})
	if err != nil {
		return "", false
	}
	check := func(statuses []corev1.ContainerStatus) (string, bool) {
		for _, cs := range statuses {
			if w := cs.State.Waiting; w != nil && (w.Reason == "ImagePullBackOff" || w.Reason == "ErrImagePull" || w.Reason == "ErrImageNeverPull") {
				return fmt.Sprintf("image pull failed for container %q: %s", cs.Name, w.Message), true
			}
		}
		return "", false
	}
	for i := range pods.Items {
		p := &pods.Items[i]
		if msg, stuck := check(p.Status.InitContainerStatuses); stuck {
			return msg, true
		}
		if msg, stuck := check(p.Status.ContainerStatuses); stuck {
			return msg, true
		}
	}
	return "", false
}

// unschedulable reports whether the Job's pod has had no node for longer than
// unschedulableGrace. Like a failed pull, this earns no Failed condition: the pod
// stays Pending and the Job holds a concurrency slot until its deadline. A pinned
// Job never reaches this, because NodeName bypasses the scheduler. Best-effort: a
// list error yields ("", false).
func (r *Runner) unschedulable(ctx context.Context, jobName string, now time.Time) (string, bool) {
	pods, err := r.Client.CoreV1().Pods(r.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: jobNameSelectorLabel + "=" + jobName,
	})
	if err != nil {
		return "", false
	}
	for i := range pods.Items {
		for _, c := range pods.Items[i].Status.Conditions {
			if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse &&
				c.Reason == corev1.PodReasonUnschedulable && now.Sub(c.LastTransitionTime.Time) > unschedulableGrace {
				return "unschedulable: " + c.Message, true
			}
		}
	}
	return "", false
}

// podNeverCreated reports whether the Job has had no pod for longer than
// noPodGrace since the Job controller started it. Admission refusing the pod
// leaves no pod for imagePullFailure or unschedulable to look at and earns the
// Job no condition until its deadline, so it would poll "Running" until the
// orchestrator gave up. The reason is the Job controller's newest FailedCreate
// event, which carries admission's message. The grace counts from startTime,
// which the controller clears while a Job is suspended (schedule_k8s_job
// creates one suspended when it copies pull secrets).
func (r *Runner) podNeverCreated(ctx context.Context, job *batchv1.Job, now time.Time) (string, bool) {
	if job.Status.Active > 0 || job.Status.StartTime == nil || now.Sub(job.Status.StartTime.Time) <= noPodGrace {
		return "", false
	}
	pods, err := r.Client.CoreV1().Pods(r.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: jobNameSelectorLabel + "=" + job.Name,
	})
	if err != nil || len(pods.Items) > 0 {
		return "", false
	}
	reason := fmt.Sprintf("no pod created for the Job in %s", noPodGrace)
	events, err := r.Client.CoreV1().Events(r.Namespace).List(ctx, metav1.ListOptions{
		FieldSelector: "involvedObject.kind=Job,involvedObject.name=" + job.Name + ",reason=FailedCreate",
	})
	if err != nil {
		return reason, true
	}
	var newest *corev1.Event
	for i := range events.Items {
		e := &events.Items[i]
		if e.InvolvedObject.Kind != "Job" || e.InvolvedObject.Name != job.Name || e.Reason != "FailedCreate" {
			continue
		}
		if newest == nil || eventTime(e).After(eventTime(newest)) {
			newest = e
		}
	}
	if newest != nil {
		reason = "pod not created: " + newest.Message
	}
	return reason, true
}

func eventTime(e *corev1.Event) time.Time {
	switch {
	case !e.LastTimestamp.IsZero():
		return e.LastTimestamp.Time
	case !e.EventTime.IsZero():
		return e.EventTime.Time
	case !e.FirstTimestamp.IsZero():
		return e.FirstTimestamp.Time
	}
	return e.CreationTimestamp.Time
}

// fetchPodLogs reads at most LogCapBytes from the (single) pod the Job
// spawned. Returns (stdout, truncated, droppedBytes, error).
func (r *Runner) fetchPodLogs(ctx context.Context, jobName string) (string, bool, int, error) {
	pods, err := r.Client.CoreV1().Pods(r.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: jobNameSelectorLabel + "=" + jobName,
	})
	if err != nil {
		return "", false, 0, err
	}
	if len(pods.Items) == 0 {
		return "", false, 0, errors.New("no pods found for job")
	}
	cap := r.LogCapBytes
	if cap <= 0 {
		cap = defaultLogCapBytes
	}
	req := r.Client.CoreV1().Pods(r.Namespace).GetLogs(pods.Items[0].Name, &corev1.PodLogOptions{})
	stream, err := req.Stream(ctx)
	if err != nil {
		return "", false, 0, err
	}
	defer func() { _ = stream.Close() }()

	var out strings.Builder
	out.Grow(min(cap, 32<<10))
	buf := make([]byte, 32<<10)
	written := 0
	dropped := 0
	for {
		n, err := stream.Read(buf)
		if n > 0 {
			room := cap - written
			switch {
			case room <= 0:
				dropped += n
			case n <= room:
				out.Write(buf[:n])
				written += n
			default:
				out.Write(buf[:room])
				dropped += n - room
				written = cap
			}
		}
		if err != nil {
			if err == io.EOF {
				break
			}
			break
		}
	}
	return out.String(), dropped > 0, dropped, nil
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
