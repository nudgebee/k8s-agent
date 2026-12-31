package scanners

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
)

// schedule_k8s_job
// ----------------
// Inbound params:
//
//	{ "spec": <JobSpec JSON> }
//
// Outbound:
//
//	success: { "job_name": "<name>", "job_uuid": "<uuid>" }
//	conflict: { "error": "concurrent_job_limit", "limit": 5 }  (status_code 200; orchestrator backs off)
//	bad spec: handler error → status_code 500 (includes pod settings that
//	          validatePodSettings refuses: privileged, host network, writable or
//	          unlisted host paths, init containers that raise privileges)
func (r *Runner) handleScheduleJob(ctx context.Context, params map[string]any) (any, error) {
	spec, err := decodeJobSpec(params)
	if err != nil {
		return nil, err
	}
	if spec.NamePrefix == "" {
		return nil, errors.New("schedule_k8s_job: name_prefix is required")
	}
	if spec.Image == "" {
		return nil, errors.New("schedule_k8s_job: image is required")
	}
	if err := validatePodSettings(spec, r.NodeAccessImages); err != nil {
		return nil, fmt.Errorf("schedule_k8s_job: %w", err)
	}
	if err := validateEgress(spec.EgressTo); err != nil {
		return nil, fmt.Errorf("schedule_k8s_job: %w", err)
	}

	active, err := r.listManagedJobs(ctx)
	if err != nil {
		return nil, fmt.Errorf("schedule_k8s_job: list active jobs: %w", err)
	}
	limit := r.MaxConcurrentJobs
	if limit <= 0 {
		limit = defaultMaxConcurrent
	}
	if active >= limit {
		// Soft fail — orchestrator should retry. Return a structured payload
		// rather than an error so the relay surfaces it as a normal response.
		return map[string]any{
			"success": false,
			"error":   "concurrent_job_limit",
			"limit":   limit,
			"active":  active,
		}, nil
	}

	jobName, err := makeJobName(spec.NamePrefix)
	if err != nil {
		return nil, fmt.Errorf("schedule_k8s_job: %w", err)
	}
	jobUUID := uuid.NewString()
	job := r.BuildJob(spec, jobName, jobUUID)

	// Opt-in: make the target workload's image-pull credentials available so the
	// Job can pull a private image. Gated by AutoCopyPullSecrets — when off, the
	// field is ignored and no credentials are read or copied.
	//
	// Ordering matters: the copies must be owned by the Job (so they are GC'd with
	// it), but the ownerReference needs the Job's UID, and the agent has `create`
	// but not `update` on secrets — so it can't attach the reference after the
	// fact. We therefore create the Job SUSPENDED (its pod won't start, so it
	// can't try to pull before the credentials exist), reference the not-yet-
	// created copies on the pod, create those copies owned by the Job, then resume
	// it.
	var pendingPullSecrets []*corev1.Secret
	if r.AutoCopyPullSecrets && spec.ImagePullSecretsFrom != nil {
		pendingPullSecrets = r.resolvePullSecrets(ctx, *spec.ImagePullSecretsFrom, jobName)
		for _, s := range pendingPullSecrets {
			job.Spec.Template.Spec.ImagePullSecrets = append(
				job.Spec.Template.Spec.ImagePullSecrets, corev1.LocalObjectReference{Name: s.Name})
		}
	}
	// A confined Job is created suspended for the same reason: its NetworkPolicy
	// is owned by the Job, so it can only be created once the Job exists, and the
	// pod must not run before the policy does.
	suspended := len(pendingPullSecrets) > 0 || len(spec.EgressTo) > 0
	if suspended {
		job.Spec.Suspend = ptr.To(true)
	}

	created, err := r.Client.BatchV1().Jobs(r.Namespace).Create(ctx, job, metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("schedule_k8s_job: create: %w", err)
	}

	if len(spec.EgressTo) > 0 {
		if err := r.createEgressPolicy(ctx, spec.EgressTo, created); err != nil {
			r.deleteSuspendedJob(ctx, created.Name)
			return nil, fmt.Errorf("schedule_k8s_job: confine egress: %w", err)
		}
	}
	if len(pendingPullSecrets) > 0 {
		r.createOwnedSecrets(ctx, pendingPullSecrets, created)
	}
	if suspended {
		if err := r.resumeJob(ctx, created.Name); err != nil {
			r.deleteSuspendedJob(ctx, created.Name)
			return nil, fmt.Errorf("schedule_k8s_job: resume suspended job: %w", err)
		}
	}

	slog.Info("schedule_k8s_job: created",
		"job_name", created.Name,
		"job_uuid", jobUUID,
		"namespace", r.Namespace,
		"image", spec.Image,
		"args", spec.Args,
		"host_pid", spec.HostPID,
		"egress_targets", len(spec.EgressTo),
		"service_account", created.Spec.Template.Spec.ServiceAccountName,
	)

	return map[string]any{
		"success":  true,
		"job_name": created.Name,
		"job_uuid": jobUUID,
	}, nil
}

// deleteSuspendedJob deletes a Job that could not be released, so it does not
// idle forever; what it owns (pull-secret copies, its NetworkPolicy) is GC'd
// with it. Setup most often fails because ctx was cancelled or timed out, so
// the Delete runs on a detached but bounded context.
func (r *Runner) deleteSuspendedJob(ctx context.Context, jobName string) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if err := r.Client.BatchV1().Jobs(r.Namespace).Delete(cleanupCtx, jobName,
		metav1.DeleteOptions{PropagationPolicy: ptr.To(metav1.DeletePropagationBackground)}); err != nil {
		slog.Error("schedule_k8s_job: failed to delete suspended job; it will idle until manual cleanup",
			"job_name", jobName, "error", err)
	}
}

// resumeJob clears spec.suspend so the Job controller starts the Job's pod. Used
// after the Job's copied pull secrets have been created. A strategic-merge patch
// (rather than a read-modify-update) avoids clobbering any concurrent status
// write and needs only `patch` on jobs, which the agent has.
func (r *Runner) resumeJob(ctx context.Context, jobName string) error {
	_, err := r.Client.BatchV1().Jobs(r.Namespace).Patch(
		ctx, jobName, types.StrategicMergePatchType, []byte(`{"spec":{"suspend":false}}`), metav1.PatchOptions{})
	return err
}

// wait_for_k8s_job
// ----------------
// Inbound params:  { "job_name": "<name>" }
//
// Outbound:        { "status": "Running"|"Complete"|"Failed", "failure_reason": "..." }
//
// Single non-blocking call — the api-server orchestrator polls.
func (r *Runner) handleWaitForJob(ctx context.Context, params map[string]any) (any, error) {
	jobName, _ := params["job_name"].(string)
	if jobName == "" {
		return nil, errors.New("wait_for_k8s_job: job_name is required")
	}
	job, err := r.Client.BatchV1().Jobs(r.Namespace).Get(ctx, jobName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return map[string]any{
				"status":         "NotFound",
				"failure_reason": "job no longer exists (TTL expired or never created)",
			}, nil
		}
		return nil, fmt.Errorf("wait_for_k8s_job: get: %w", err)
	}
	status, reason := jobStatusSnapshot(job)
	// A pod wedged on an image pull (ImagePullBackOff/ErrImagePull) never starts
	// its container, so the Job earns no Failed condition and jobStatusSnapshot
	// reports "Running" indefinitely. Surface it as Failed so the orchestrator
	// stops polling, deletes the Job, and records the pull error — otherwise the
	// Job lingers unreaped until it accumulates.
	if status == "Running" {
		if msg, stuck := r.imagePullFailure(ctx, jobName); stuck {
			status, reason = "Failed", msg
		} else if msg, stuck := r.unschedulable(ctx, jobName, time.Now()); stuck {
			status, reason = "Failed", msg
		} else if msg, stuck := r.podNeverCreated(ctx, job, time.Now()); stuck {
			status, reason = "Failed", msg
		}
	}
	out := map[string]any{
		"status":         status,
		"failure_reason": reason,
		"active":         job.Status.Active,
		"succeeded":      job.Status.Succeeded,
		"failed":         job.Status.Failed,
	}
	if job.Status.StartTime != nil {
		out["start_time"] = job.Status.StartTime.UTC().Format("2006-01-02T15:04:05Z")
	}
	if job.Status.CompletionTime != nil {
		out["completion_time"] = job.Status.CompletionTime.UTC().Format("2006-01-02T15:04:05Z")
	}
	return out, nil
}

// get_k8s_job_logs
// ----------------
// Inbound params:  { "job_name": "<name>" }
//
// Outbound:
//
//	{
//	  "stdout_b64_gzip":      "<base64(gzip(stdout))>",
//	  "stdout_size":          <raw byte count that went into the gzip>,
//	  "truncated":            bool,
//	  "stdout_bytes_dropped": int,
//	}
//
// Compression matters because trivy_cis produces ~17 MiB of structured JSON
// and kube_bench can be similar. Gzipping before the relay→api-server hop
// drops the wire payload ~8-10x for that shape, fitting cleanly inside the
// agent dispatch's 180s ceiling. The api-server's relay wrapper inflates
// transparently so callers see a plain string.
func (r *Runner) handleGetJobLogs(ctx context.Context, params map[string]any) (any, error) {
	jobName, _ := params["job_name"].(string)
	if jobName == "" {
		return nil, errors.New("get_k8s_job_logs: job_name is required")
	}
	stdout, truncated, dropped, err := r.fetchPodLogs(ctx, jobName)
	if err != nil {
		return nil, fmt.Errorf("get_k8s_job_logs: %w", err)
	}

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write([]byte(stdout)); err != nil {
		return nil, fmt.Errorf("get_k8s_job_logs: gzip: %w", err)
	}
	if err := gz.Close(); err != nil {
		return nil, fmt.Errorf("get_k8s_job_logs: gzip close: %w", err)
	}
	encoded := base64.StdEncoding.EncodeToString(buf.Bytes())

	return map[string]any{
		"stdout_b64_gzip":      encoded,
		"stdout_size":          len(stdout),
		"truncated":            truncated,
		"stdout_bytes_dropped": dropped,
	}, nil
}

// delete_k8s_job
// --------------
// Inbound params:  { "job_name": "<name>" }
//
// Outbound:        { "deleted": true }   (also returned when the Job is already gone)
//
// The orchestrator calls this right after it has fetched a Job's logs so the
// Job (and its pods) are cleaned up promptly on the happy path, instead of
// waiting out the TTL/reaper grace window. The background reaper is the backstop
// for crash/timeout paths where this call never happens.
//
// Only the runner's own namespace is touched, and only by Job name handed back
// from schedule_k8s_job — the agent never deletes arbitrary cluster objects.
func (r *Runner) handleDeleteJob(ctx context.Context, params map[string]any) (any, error) {
	jobName, _ := params["job_name"].(string)
	if jobName == "" {
		return nil, errors.New("delete_k8s_job: job_name is required")
	}
	if err := r.deleteJobCascade(ctx, jobName); err != nil && !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("delete_k8s_job: %w", err)
	}
	slog.Info("delete_k8s_job: deleted", "job_name", jobName, "namespace", r.Namespace)
	return map[string]any{"deleted": true}, nil
}

// decodeJobSpec re-marshals the params["spec"] map through encoding/json so
// JobSpec's struct tags drive the decode (handles nested corev1.Volume /
// VolumeMount cleanly without bespoke parsing).
func decodeJobSpec(params map[string]any) (JobSpec, error) {
	raw, ok := params["spec"]
	if !ok || raw == nil {
		return JobSpec{}, errors.New("schedule_k8s_job: spec is required")
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return JobSpec{}, fmt.Errorf("re-encode spec: %w", err)
	}
	var spec JobSpec
	if err := json.Unmarshal(encoded, &spec); err != nil {
		return JobSpec{}, fmt.Errorf("decode spec: %w", err)
	}
	return spec, nil
}
