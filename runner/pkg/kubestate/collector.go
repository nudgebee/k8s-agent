// Package kubestate serves a subset of kube-state-metrics from the runner's
// informer cache: the series rightsizing, replica anomalies and the workload
// charts read, under kube-state-metrics' names and labels, so the same PromQL
// works on a cluster that runs no kube-state-metrics.
//
// It is scraped into the bundled ClickHouse's TimeSeries table, never by a
// customer's Prometheus: a cluster with a real kube-state-metrics would get
// every series twice.
package kubestate

import (
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	appslisters "k8s.io/client-go/listers/apps/v1"
	autoscalinglisters "k8s.io/client-go/listers/autoscaling/v2"
	batchlisters "k8s.io/client-go/listers/batch/v1"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
)

// Collector is a prometheus.Collector over the informer cache. Each family
// reports nothing until the informer it reads has synced, so a scrape right
// after start never looks like an empty cluster. An informer that never syncs
// (an API the cluster doesn't serve, or a watch its RBAC forbids) only blanks
// its own families, and is logged once.
type Collector struct {
	pods         corelisters.PodLister
	nodes        corelisters.NodeLister
	replicaSets  appslisters.ReplicaSetLister
	deployments  appslisters.DeploymentLister
	statefulSets appslisters.StatefulSetLister
	daemonSets   appslisters.DaemonSetLister
	jobs         batchlisters.JobLister
	hpas         autoscalinglisters.HorizontalPodAutoscalerLister

	synced  map[string]cache.InformerSynced // by resource
	logger  *slog.Logger
	started time.Time
	warned  sync.Map // resource -> struct{}
}

// stateVersion is the value of kube_nudgebee_state_version. Raise it when a
// default alert rule starts to read a series added here: a rule that leaves
// pods out by a series an older runner doesn't publish would alert on all of
// them, so the rule asks for the version that has it.
//
//	2: container and init container waiting reasons, node Ready condition
const stateVersion = 2

// unsyncedWarnAfter is how long an informer may take to sync before its
// families' absence is logged.
const unsyncedWarnAfter = 5 * time.Minute

// New asks f for the informers the collector reads. Call it before f is
// started.
func New(f informers.SharedInformerFactory, logger *slog.Logger) *Collector {
	if logger == nil {
		logger = slog.Default()
	}
	core, apps := f.Core().V1(), f.Apps().V1()
	hpas := f.Autoscaling().V2().HorizontalPodAutoscalers()
	return &Collector{
		pods:         core.Pods().Lister(),
		nodes:        core.Nodes().Lister(),
		replicaSets:  apps.ReplicaSets().Lister(),
		deployments:  apps.Deployments().Lister(),
		statefulSets: apps.StatefulSets().Lister(),
		daemonSets:   apps.DaemonSets().Lister(),
		jobs:         f.Batch().V1().Jobs().Lister(),
		hpas:         hpas.Lister(),
		synced: map[string]cache.InformerSynced{
			"pods":                     core.Pods().Informer().HasSynced,
			"nodes":                    core.Nodes().Informer().HasSynced,
			"replicasets":              apps.ReplicaSets().Informer().HasSynced,
			"deployments":              apps.Deployments().Informer().HasSynced,
			"statefulsets":             apps.StatefulSets().Informer().HasSynced,
			"daemonsets":               apps.DaemonSets().Informer().HasSynced,
			"jobs":                     f.Batch().V1().Jobs().Informer().HasSynced,
			"horizontalpodautoscalers": hpas.Informer().HasSynced,
		},
		logger:  logger,
		started: time.Now(),
	}
}

// ready reports whether resource's informer has synced, and logs once when
// it still hasn't after unsyncedWarnAfter.
func (c *Collector) ready(resource string) bool {
	if c.synced[resource]() {
		return true
	}
	if time.Since(c.started) > unsyncedWarnAfter {
		if _, loaded := c.warned.LoadOrStore(resource, struct{}{}); !loaded {
			c.logger.Warn("kube-state series not served: informer has not synced", "resource", resource, "after", time.Since(c.started).Round(time.Second))
		}
	}
	return false
}

func desc(name, help string, labels ...string) *prometheus.Desc {
	return prometheus.NewDesc(name, help, labels, nil)
}

// The series, with kube-state-metrics v2's names and label sets.
var (
	podInfo = desc("kube_pod_info", "Information about pod.",
		"namespace", "pod", "uid", "host_ip", "pod_ip", "node", "created_by_kind", "created_by_name", "priority_class", "host_network")
	podOwner = desc("kube_pod_owner", "Information about the Pod's owner.",
		"namespace", "pod", "uid", "owner_kind", "owner_name", "owner_is_controller")
	podPhase = desc("kube_pod_status_phase", "The pods current phase.",
		"namespace", "pod", "uid", "phase")
	podReady = desc("kube_pod_status_ready", "Describes whether the pod is ready to serve requests.",
		"namespace", "pod", "uid", "condition")
	podDeletionTimestamp = desc("kube_pod_deletion_timestamp", "Unix deletion timestamp",
		"namespace", "pod", "uid")
	podStatusReason = desc("kube_pod_status_reason", "The pod status reasons",
		"namespace", "pod", "uid", "reason")
	podDisruptionReason = desc("kube_pod_status_disruption_reason", "The pod disruption condition reason",
		"namespace", "pod", "uid", "reason")
	containerRequests = desc("kube_pod_container_resource_requests", "The number of requested request resource by a container.",
		"namespace", "pod", "uid", "container", "node", "resource", "unit")
	containerLimits = desc("kube_pod_container_resource_limits", "The number of requested limit resource by a container.",
		"namespace", "pod", "uid", "container", "node", "resource", "unit")
	containerRestarts = desc("kube_pod_container_status_restarts_total", "The number of container restarts per container.",
		"namespace", "pod", "uid", "container")
	containerLastTerminated = desc("kube_pod_container_status_last_terminated_reason", "Describes the last reason the container was in terminated state.",
		"namespace", "pod", "uid", "container", "reason")
	containerWaiting = desc("kube_pod_container_status_waiting_reason", "Describes the reason the container is currently in waiting state.",
		"namespace", "pod", "uid", "container", "reason")
	initContainerWaiting = desc("kube_pod_init_container_status_waiting_reason", "Describes the reason the init container is currently in waiting state.",
		"namespace", "pod", "uid", "container", "reason")

	replicaSetOwner = desc("kube_replicaset_owner", "Information about the ReplicaSet's owner.",
		"namespace", "replicaset", "owner_kind", "owner_name", "owner_is_controller")
	replicaSetSpecReplicas = desc("kube_replicaset_spec_replicas", "Number of desired pods for a ReplicaSet.",
		"namespace", "replicaset")
	replicaSetReadyReplicas = desc("kube_replicaset_status_ready_replicas", "The number of ready replicas per ReplicaSet.",
		"namespace", "replicaset")
	jobOwner = desc("kube_job_owner", "Information about the Job's owner.",
		"namespace", "job_name", "owner_kind", "owner_name", "owner_is_controller")

	deploymentSpecReplicas = desc("kube_deployment_spec_replicas", "Number of desired pods for a deployment.",
		"namespace", "deployment")
	deploymentReplicas = desc("kube_deployment_status_replicas", "The number of replicas per deployment.",
		"namespace", "deployment")
	deploymentReadyReplicas = desc("kube_deployment_status_replicas_ready", "The number of ready replicas per deployment.",
		"namespace", "deployment")
	deploymentAvailableReplicas = desc("kube_deployment_status_replicas_available", "The number of available replicas per deployment.",
		"namespace", "deployment")
	statefulSetReplicas = desc("kube_statefulset_replicas", "Number of desired pods for a StatefulSet.",
		"namespace", "statefulset")
	statefulSetReadyReplicas = desc("kube_statefulset_status_replicas_ready", "The number of ready replicas per StatefulSet.",
		"namespace", "statefulset")
	daemonSetDesired = desc("kube_daemonset_status_desired_number_scheduled", "The number of nodes that should be running the daemon pod.",
		"namespace", "daemonset")
	daemonSetReady = desc("kube_daemonset_status_number_ready", "The number of nodes that should be running the daemon pod and have one or more of the daemon pod running and ready.",
		"namespace", "daemonset")

	hpaMinReplicas = desc("kube_horizontalpodautoscaler_spec_min_replicas", "Lower limit for the number of pods that can be set by the autoscaler, default 1.",
		"namespace", "horizontalpodautoscaler")
	hpaMaxReplicas = desc("kube_horizontalpodautoscaler_spec_max_replicas", "Upper limit for the number of pods that can be set by the autoscaler; cannot be smaller than MinReplicas.",
		"namespace", "horizontalpodautoscaler")
	hpaCurrentReplicas = desc("kube_horizontalpodautoscaler_status_current_replicas", "Current number of replicas of pods managed by this autoscaler.",
		"namespace", "horizontalpodautoscaler")
	hpaDesiredReplicas = desc("kube_horizontalpodautoscaler_status_desired_replicas", "Desired number of replicas of pods managed by this autoscaler.",
		"namespace", "horizontalpodautoscaler")

	nodeInfo = desc("kube_node_info", "Information about a cluster node.",
		"node", "kernel_version", "os_image", "container_runtime_version", "kubelet_version", "provider_id", "pod_cidr", "system_uuid", "internal_ip")
	nodeAllocatable = desc("kube_node_status_allocatable", "The allocatable for different resources of a node that are available for scheduling.",
		"node", "resource", "unit")
	nodeCapacity = desc("kube_node_status_capacity", "The capacity for different resources of a node.",
		"node", "resource", "unit")
	nodeCondition = desc("kube_node_status_condition", "The condition of a cluster node. Only the Ready condition is reported.",
		"node", "condition", "status")

	// Not a kube-state-metrics series.
	version = desc("kube_nudgebee_state_version", "Version of the kube-state series this runner publishes, once it has listed the cluster's pods and nodes.")
)

var allDescs = []*prometheus.Desc{
	podInfo, podOwner, podPhase, podReady, podDeletionTimestamp, podStatusReason, podDisruptionReason, containerRequests, containerLimits, containerRestarts, containerLastTerminated, containerWaiting, initContainerWaiting,
	replicaSetOwner, replicaSetSpecReplicas, replicaSetReadyReplicas, jobOwner,
	deploymentSpecReplicas, deploymentReplicas, deploymentReadyReplicas, deploymentAvailableReplicas,
	statefulSetReplicas, statefulSetReadyReplicas, daemonSetDesired, daemonSetReady,
	hpaMinReplicas, hpaMaxReplicas, hpaCurrentReplicas, hpaDesiredReplicas,
	nodeInfo, nodeAllocatable, nodeCapacity, nodeCondition,
	version,
}

// Describe implements prometheus.Collector.
func (c *Collector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range allDescs {
		ch <- d
	}
}

// Collect implements prometheus.Collector.
func (c *Collector) Collect(ch chan<- prometheus.Metric) {
	all := labels.Everything()
	// Asked once: an informer that syncs during this scrape must not add the
	// version to one that has no pod or node series.
	podsReady, nodesReady := c.ready("pods"), c.ready("nodes")
	if podsReady {
		if pods, err := c.pods.List(all); err == nil {
			for _, p := range pods {
				collectPod(ch, p)
			}
		}
	}
	if c.ready("replicasets") {
		if rss, err := c.replicaSets.List(all); err == nil {
			for _, rs := range rss {
				collectReplicaSet(ch, rs)
			}
		}
	}
	if c.ready("jobs") {
		if jobs, err := c.jobs.List(all); err == nil {
			for _, j := range jobs {
				collectJob(ch, j)
			}
		}
	}
	if c.ready("deployments") {
		if ds, err := c.deployments.List(all); err == nil {
			for _, d := range ds {
				collectDeployment(ch, d)
			}
		}
	}
	if c.ready("statefulsets") {
		if ss, err := c.statefulSets.List(all); err == nil {
			for _, s := range ss {
				gauge(ch, statefulSetReplicas, replicas(s.Spec.Replicas), s.Namespace, s.Name)
				gauge(ch, statefulSetReadyReplicas, float64(s.Status.ReadyReplicas), s.Namespace, s.Name)
			}
		}
	}
	if c.ready("daemonsets") {
		if ds, err := c.daemonSets.List(all); err == nil {
			for _, d := range ds {
				gauge(ch, daemonSetDesired, float64(d.Status.DesiredNumberScheduled), d.Namespace, d.Name)
				gauge(ch, daemonSetReady, float64(d.Status.NumberReady), d.Namespace, d.Name)
			}
		}
	}
	if c.ready("horizontalpodautoscalers") {
		if hpas, err := c.hpas.List(all); err == nil {
			for _, h := range hpas {
				collectHPA(ch, h)
			}
		}
	}
	if nodesReady {
		if nodes, err := c.nodes.List(all); err == nil {
			for _, n := range nodes {
				collectNode(ch, n)
			}
		}
	}
	if podsReady && nodesReady {
		gauge(ch, version, stateVersion)
	}
}

func gauge(ch chan<- prometheus.Metric, d *prometheus.Desc, v float64, lv ...string) {
	ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v, lv...)
}

func boolValue(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// owners emits one series per owner reference, or one series with empty
// owner labels, as kube-state-metrics v2 does for its *_owner series.
func owners(ch chan<- prometheus.Metric, d *prometheus.Desc, refs []metav1.OwnerReference, lv ...string) {
	emit := func(kind, name, controller string) {
		vals := make([]string, 0, len(lv)+3)
		vals = append(append(vals, lv...), kind, name, controller)
		gauge(ch, d, 1, vals...)
	}
	if len(refs) == 0 {
		emit("", "", "")
		return
	}
	for _, o := range refs {
		controller := "false"
		if o.Controller != nil && *o.Controller {
			controller = "true"
		}
		emit(o.Kind, o.Name, controller)
	}
}

func collectPod(ch chan<- prometheus.Metric, p *corev1.Pod) {
	ns, name, uid := p.Namespace, p.Name, string(p.UID)

	var createdKind, createdName string
	if o := metav1.GetControllerOf(p); o != nil {
		createdKind, createdName = o.Kind, o.Name
	} else if len(p.OwnerReferences) > 0 {
		createdKind, createdName = p.OwnerReferences[0].Kind, p.OwnerReferences[0].Name
	}
	gauge(ch, podInfo, 1, ns, name, uid, p.Status.HostIP, p.Status.PodIP, p.Spec.NodeName,
		createdKind, createdName, p.Spec.PriorityClassName, strconv.FormatBool(p.Spec.HostNetwork))
	owners(ch, podOwner, p.OwnerReferences, ns, name, uid)

	if phase := p.Status.Phase; phase != "" {
		for _, ph := range []corev1.PodPhase{corev1.PodPending, corev1.PodSucceeded, corev1.PodFailed, corev1.PodUnknown, corev1.PodRunning} {
			gauge(ch, podPhase, boolValue(phase == ph), ns, name, uid, string(ph))
		}
	}
	// A zero time is no deletion: it would read as 1970 and look stuck.
	if t := p.DeletionTimestamp; t != nil && !t.IsZero() {
		gauge(ch, podDeletionTimestamp, float64(t.Unix()), ns, name, uid)
	}
	for _, reason := range statusReasons(p) {
		gauge(ch, podStatusReason, 1, ns, name, uid, reason)
	}
	for _, cond := range p.Status.Conditions {
		if cond.Type == corev1.DisruptionTarget {
			gauge(ch, podDisruptionReason, 1, ns, name, uid, disruptionReason(cond.Reason))
		}
	}
	for _, cond := range p.Status.Conditions {
		if cond.Type != corev1.PodReady {
			continue
		}
		gauge(ch, podReady, boolValue(cond.Status == corev1.ConditionTrue), ns, name, uid, "true")
		gauge(ch, podReady, boolValue(cond.Status == corev1.ConditionFalse), ns, name, uid, "false")
		gauge(ch, podReady, boolValue(cond.Status == corev1.ConditionUnknown), ns, name, uid, "unknown")
	}

	for _, c := range p.Spec.Containers {
		for res, q := range c.Resources.Requests {
			resName, unit := resourceLabels(res)
			gauge(ch, containerRequests, quantityValue(res, q), ns, name, uid, c.Name, p.Spec.NodeName, resName, unit)
		}
		for res, q := range c.Resources.Limits {
			resName, unit := resourceLabels(res)
			gauge(ch, containerLimits, quantityValue(res, q), ns, name, uid, c.Name, p.Spec.NodeName, resName, unit)
		}
	}
	for _, cs := range p.Status.ContainerStatuses {
		ch <- prometheus.MustNewConstMetric(containerRestarts, prometheus.CounterValue, float64(cs.RestartCount), ns, name, uid, cs.Name)
		if t := cs.LastTerminationState.Terminated; t != nil {
			gauge(ch, containerLastTerminated, 1, ns, name, uid, cs.Name, t.Reason)
		}
		if w := cs.State.Waiting; w != nil {
			gauge(ch, containerWaiting, 1, ns, name, uid, cs.Name, w.Reason)
		}
	}
	for _, cs := range p.Status.InitContainerStatuses {
		if w := cs.State.Waiting; w != nil {
			gauge(ch, initContainerWaiting, 1, ns, name, uid, cs.Name, w.Reason)
		}
	}
}

// podStatusReasons are the reasons kube_pod_status_reason reports, as in
// kube-state-metrics v2.21. A pod's own status.reason outside this list is
// reported as Other.
var podStatusReasons = []string{"Evicted", "NodeAffinity", "NodeLost", "OutOfcpu", "OutOfmemory", "PreemptionByScheduler",
	"SchedulingGated", "Shutdown", "TerminationByKubelet", "TopologyAffinityError", "UnexpectedAdmissionError"}

// statusReasons returns the podStatusReasons the pod, one of its conditions or
// one of its terminated containers gives, in one pass over the pod, plus
// Other for an unlisted status.reason. Like kube-state-metrics v2.20+, only
// these are reported, each as 1.
func statusReasons(p *corev1.Pod) []string {
	given := map[string]bool{p.Status.Reason: true}
	for _, c := range p.Status.Conditions {
		given[c.Reason] = true
	}
	for _, cs := range p.Status.ContainerStatuses {
		if t := cs.State.Terminated; t != nil {
			given[t.Reason] = true
		}
	}
	var out []string
	for _, r := range podStatusReasons {
		if given[r] {
			out = append(out, r)
		}
	}
	if p.Status.Reason != "" && !slices.Contains(podStatusReasons, p.Status.Reason) {
		out = append(out, "Other")
	}
	return out
}

// podDisruptionReasons are the DisruptionTarget condition reasons
// kube_pod_status_disruption_reason reports, as in kube-state-metrics v2.21.
// DeletionByTaintManager is the one Kubernetes gives a pod it evicts from an
// unreachable node.
var podDisruptionReasons = []string{"PreemptionByScheduler", "DeletionByTaintManager", "EvictionByEvictionAPI", "DeletionByPodGC", "TerminationByKubelet"}

func disruptionReason(reason string) string {
	if slices.Contains(podDisruptionReasons, reason) {
		return reason
	}
	return "Other"
}

func collectReplicaSet(ch chan<- prometheus.Metric, rs *appsv1.ReplicaSet) {
	owners(ch, replicaSetOwner, rs.OwnerReferences, rs.Namespace, rs.Name)
	gauge(ch, replicaSetSpecReplicas, replicas(rs.Spec.Replicas), rs.Namespace, rs.Name)
	gauge(ch, replicaSetReadyReplicas, float64(rs.Status.ReadyReplicas), rs.Namespace, rs.Name)
}

func collectJob(ch chan<- prometheus.Metric, j *batchv1.Job) {
	owners(ch, jobOwner, j.OwnerReferences, j.Namespace, j.Name)
}

func collectDeployment(ch chan<- prometheus.Metric, d *appsv1.Deployment) {
	gauge(ch, deploymentSpecReplicas, replicas(d.Spec.Replicas), d.Namespace, d.Name)
	gauge(ch, deploymentReplicas, float64(d.Status.Replicas), d.Namespace, d.Name)
	gauge(ch, deploymentReadyReplicas, float64(d.Status.ReadyReplicas), d.Namespace, d.Name)
	gauge(ch, deploymentAvailableReplicas, float64(d.Status.AvailableReplicas), d.Namespace, d.Name)
}

func collectHPA(ch chan<- prometheus.Metric, h *autoscalingv2.HorizontalPodAutoscaler) {
	gauge(ch, hpaMinReplicas, replicas(h.Spec.MinReplicas), h.Namespace, h.Name)
	gauge(ch, hpaMaxReplicas, float64(h.Spec.MaxReplicas), h.Namespace, h.Name)
	gauge(ch, hpaCurrentReplicas, float64(h.Status.CurrentReplicas), h.Namespace, h.Name)
	gauge(ch, hpaDesiredReplicas, float64(h.Status.DesiredReplicas), h.Namespace, h.Name)
}

func collectNode(ch chan<- prometheus.Metric, n *corev1.Node) {
	internalIP := ""
	for _, a := range n.Status.Addresses {
		if a.Type == corev1.NodeInternalIP {
			internalIP = a.Address
			break
		}
	}
	ni := n.Status.NodeInfo
	gauge(ch, nodeInfo, 1, n.Name, ni.KernelVersion, ni.OSImage, ni.ContainerRuntimeVersion, ni.KubeletVersion,
		n.Spec.ProviderID, n.Spec.PodCIDR, ni.SystemUUID, internalIP)
	for res, q := range n.Status.Allocatable {
		resName, unit := resourceLabels(res)
		gauge(ch, nodeAllocatable, quantityValue(res, q), n.Name, resName, unit)
	}
	for res, q := range n.Status.Capacity {
		resName, unit := resourceLabels(res)
		gauge(ch, nodeCapacity, quantityValue(res, q), n.Name, resName, unit)
	}
	for _, cond := range n.Status.Conditions {
		if cond.Type != corev1.NodeReady {
			continue
		}
		gauge(ch, nodeCondition, boolValue(cond.Status == corev1.ConditionTrue), n.Name, string(cond.Type), "true")
		gauge(ch, nodeCondition, boolValue(cond.Status == corev1.ConditionFalse), n.Name, string(cond.Type), "false")
		gauge(ch, nodeCondition, boolValue(cond.Status == corev1.ConditionUnknown), n.Name, string(cond.Type), "unknown")
	}
}

// replicas is a *int32 replica field, which the API server defaults to 1.
func replicas(r *int32) float64 {
	if r == nil {
		return 1
	}
	return float64(*r)
}

var invalidLabelChars = regexp.MustCompile(`[^a-zA-Z0-9_]`)

// resourceLabels is the resource and unit labels kube-state-metrics gives a
// resource: cpu in cores, memory, storage and huge pages in bytes, anything
// else (pods, GPUs, attachable volumes) as an integer count. The resource name
// is sanitised the way it does ("nvidia.com/gpu" becomes "nvidia_com_gpu").
func resourceLabels(r corev1.ResourceName) (string, string) {
	name := invalidLabelChars.ReplaceAllString(string(r), "_")
	switch {
	case r == corev1.ResourceCPU:
		return name, "core"
	case r == corev1.ResourceMemory, r == corev1.ResourceStorage, r == corev1.ResourceEphemeralStorage,
		strings.HasPrefix(string(r), corev1.ResourceHugePagesPrefix):
		return name, "byte"
	}
	return name, "integer"
}

// quantityValue is a quantity as kube-state-metrics reports it: cpu in cores
// (from millicores), everything else as its plain value.
func quantityValue(r corev1.ResourceName, q resource.Quantity) float64 {
	if r == corev1.ResourceCPU {
		return float64(q.MilliValue()) / 1000
	}
	return float64(q.Value())
}
