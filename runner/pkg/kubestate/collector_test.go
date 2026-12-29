package kubestate

import (
	"bytes"
	"context"
	"log/slog"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
)

func ptr[T any](v T) *T { return &v }

// gather runs the collector over objs and returns "name{labels} value" lines.
func gather(t *testing.T, objs ...runtime.Object) map[string]float64 {
	t.Helper()
	f := informers.NewSharedInformerFactory(fake.NewSimpleClientset(objs...), 0)
	c := New(f, nil)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	f.Start(ctx.Done())
	f.WaitForCacheSync(ctx.Done())
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(c)
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]float64{}
	for _, mf := range mfs {
		for _, m := range mf.Metric {
			var lv []string
			for _, l := range m.Label {
				lv = append(lv, l.GetName()+"="+l.GetValue())
			}
			sort.Strings(lv)
			v := m.GetGauge().GetValue()
			if m.Counter != nil {
				v = m.GetCounter().GetValue()
			}
			out[mf.GetName()+"{"+strings.Join(lv, ",")+"}"] = v
		}
	}
	return out
}

func expect(t *testing.T, got map[string]float64, series string, want float64) {
	t.Helper()
	// Labels in any order, as gather sorts them.
	open := strings.IndexByte(series, '{')
	lv := strings.Split(strings.TrimSuffix(series[open+1:], "}"), ",")
	sort.Strings(lv)
	series = series[:open+1] + strings.Join(lv, ",") + "}"
	v, ok := got[series]
	if !ok {
		var near []string
		name := series[:strings.IndexByte(series, '{')]
		for k := range got {
			if strings.HasPrefix(k, name+"{") {
				near = append(near, k)
			}
		}
		sort.Strings(near)
		t.Errorf("missing %s; have:\n  %s", series, strings.Join(near, "\n  "))
		return
	}
	if v != want {
		t.Errorf("%s = %v, want %v", series, v, want)
	}
}

func TestPodSeries(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "web-7d9-abc", UID: "u1",
			OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "web-7d9", Controller: ptr(true)}}},
		Spec: corev1.PodSpec{NodeName: "node-a", PriorityClassName: "high",
			Containers: []corev1.Container{{Name: "app", Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
				Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("256Mi"), "nvidia.com/gpu": resource.MustParse("1")},
			}}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, HostIP: "192.0.2.10", PodIP: "198.51.100.7",
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			ContainerStatuses: []corev1.ContainerStatus{{Name: "app", RestartCount: 3,
				LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "OOMKilled"}}}},
		},
	}
	got := gather(t, pod)
	base := "namespace=ns,pod=web-7d9-abc,uid=u1"
	expect(t, got, "kube_pod_info{created_by_kind=ReplicaSet,created_by_name=web-7d9,host_ip=192.0.2.10,host_network=false,namespace=ns,node=node-a,pod=web-7d9-abc,pod_ip=198.51.100.7,priority_class=high,uid=u1}", 1)
	expect(t, got, "kube_pod_owner{namespace=ns,owner_is_controller=true,owner_kind=ReplicaSet,owner_name=web-7d9,pod=web-7d9-abc,uid=u1}", 1)
	expect(t, got, "kube_pod_status_phase{"+base+",phase=Running}", 1)
	expect(t, got, "kube_pod_status_phase{"+base+",phase=Pending}", 0)
	expect(t, got, "kube_pod_status_ready{condition=true,"+base+"}", 1)
	expect(t, got, "kube_pod_status_ready{condition=false,"+base+"}", 0)
	expect(t, got, "kube_pod_container_resource_requests{container=app,namespace=ns,node=node-a,pod=web-7d9-abc,resource=cpu,uid=u1,unit=core}", 0.25)
	expect(t, got, "kube_pod_container_resource_requests{container=app,namespace=ns,node=node-a,pod=web-7d9-abc,resource=memory,uid=u1,unit=byte}", 128*1024*1024)
	expect(t, got, "kube_pod_container_resource_limits{container=app,namespace=ns,node=node-a,pod=web-7d9-abc,resource=memory,uid=u1,unit=byte}", 256*1024*1024)
	expect(t, got, "kube_pod_container_resource_limits{container=app,namespace=ns,node=node-a,pod=web-7d9-abc,resource=nvidia_com_gpu,uid=u1,unit=integer}", 1)
	expect(t, got, "kube_pod_container_status_restarts_total{container=app,"+base+"}", 3)
	expect(t, got, "kube_pod_container_status_last_terminated_reason{container=app,"+base+",reason=OOMKilled}", 1)
	if _, ok := got["kube_pod_container_resource_limits{container=app,namespace=ns,node=node-a,pod=web-7d9-abc,resource=cpu,uid=u1,unit=core}"]; ok {
		t.Error("cpu limit reported, but none is set")
	}
}

// The series the default KubePodStuckTerminating rule reads: a deletion time
// for a pod being deleted, and reason series (1 only) for the reasons that
// exclude a pod from it, named as kube-state-metrics v2.21 names them.
func TestPodDeletionAndStatusReason(t *testing.T) {
	deleted := metav1.Unix(1_700_000_000, 0)
	zero := metav1.Time{}
	terminated := func(reason string) corev1.ContainerState {
		return corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: reason}}
	}
	disruption := func(reason string) corev1.PodCondition {
		return corev1.PodCondition{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue, Reason: reason}
	}
	pods := []runtime.Object{
		// The pod the rule alerts on: being deleted, no excluding reason.
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "stuck", UID: "u1", DeletionTimestamp: &deleted},
			Status: corev1.PodStatus{Phase: corev1.PodRunning}},
		// Evicted from an unreachable node, as Kubernetes does it now: a
		// disruption reason, not a status reason.
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "tainted", UID: "u2", DeletionTimestamp: &deleted},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{disruption("DeletionByTaintManager")}}},
		// The reason older Kubernetes set on the pod itself.
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "lost", UID: "u3"},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, Reason: "NodeLost"}},
		// Reasons from a terminated container count; init and ephemeral
		// containers don't, as in kube-state-metrics.
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "containers", UID: "u4"},
			Status: corev1.PodStatus{Phase: corev1.PodFailed,
				ContainerStatuses:          []corev1.ContainerStatus{{Name: "app", State: terminated("OutOfmemory")}},
				InitContainerStatuses:      []corev1.ContainerStatus{{Name: "init", State: terminated("UnexpectedAdmissionError")}},
				EphemeralContainerStatuses: []corev1.ContainerStatus{{Name: "debug", State: terminated("Shutdown")}}}},
		// A zero deletion time is no deletion.
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "zero", UID: "u5", DeletionTimestamp: &zero},
			Status: corev1.PodStatus{Phase: corev1.PodRunning}},
		// An unlisted status reason and an unlisted disruption reason are Other.
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "odd", UID: "u6"},
			Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "SomethingNew", Conditions: []corev1.PodCondition{disruption("SomethingElse")}}},
	}
	got := gather(t, pods...)

	expect(t, got, "kube_pod_deletion_timestamp{namespace=ns,pod=stuck,uid=u1}", 1_700_000_000)
	expect(t, got, "kube_pod_deletion_timestamp{namespace=ns,pod=tainted,uid=u2}", 1_700_000_000)
	expect(t, got, "kube_pod_status_disruption_reason{namespace=ns,pod=tainted,reason=DeletionByTaintManager,uid=u2}", 1)
	expect(t, got, "kube_pod_status_reason{namespace=ns,pod=lost,reason=NodeLost,uid=u3}", 1)
	expect(t, got, "kube_pod_status_reason{namespace=ns,pod=containers,reason=OutOfmemory,uid=u4}", 1)
	expect(t, got, "kube_pod_status_reason{namespace=ns,pod=odd,reason=Other,uid=u6}", 1)
	expect(t, got, "kube_pod_status_disruption_reason{namespace=ns,pod=odd,reason=Other,uid=u6}", 1)

	var reasons, disruptions []string
	for k := range got {
		switch {
		case strings.HasPrefix(k, "kube_pod_status_reason{"):
			reasons = append(reasons, k)
		case strings.HasPrefix(k, "kube_pod_status_disruption_reason{"):
			disruptions = append(disruptions, k)
		}
		if strings.HasPrefix(k, "kube_pod_deletion_timestamp{") && (strings.Contains(k, "pod=zero") || strings.Contains(k, "pod=lost")) {
			t.Errorf("deletion time reported for a pod not being deleted: %s", k)
		}
	}
	// Only reasons a pod gives are reported: none for the stuck pod, none
	// from init or ephemeral containers, and DeletionByTaintManager only as
	// a disruption reason.
	if len(reasons) != 3 {
		t.Errorf("want 3 status reason series, got %d: %v", len(reasons), reasons)
	}
	if len(disruptions) != 2 {
		t.Errorf("want 2 disruption reason series, got %d: %v", len(disruptions), disruptions)
	}
}

// One series per waiting container, with the reason Kubernetes gives, and none
// for a running or terminated one.
func TestContainerWaitingReason(t *testing.T) {
	waiting := func(reason string) corev1.ContainerState {
		return corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason}}
	}
	running := corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	done := corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "Completed"}}
	pods := []runtime.Object{
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "crash", UID: "u1"},
			Status: corev1.PodStatus{Phase: corev1.PodRunning,
				InitContainerStatuses: []corev1.ContainerStatus{{Name: "setup", State: done}},
				ContainerStatuses:     []corev1.ContainerStatus{{Name: "app", State: waiting("CrashLoopBackOff")}, {Name: "proxy", State: running}}}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "init", UID: "u2"},
			Status: corev1.PodStatus{Phase: corev1.PodPending,
				InitContainerStatuses: []corev1.ContainerStatus{{Name: "setup", State: waiting("CrashLoopBackOff")}},
				ContainerStatuses:     []corev1.ContainerStatus{{Name: "app", State: waiting("PodInitializing")}}}},
		// A reason not in any list is reported as it is.
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "odd", UID: "u3"},
			Status: corev1.PodStatus{Phase: corev1.PodPending, ContainerStatuses: []corev1.ContainerStatus{{Name: "app", State: waiting("SomethingNew")}}}},
	}
	got := gather(t, pods...)
	expect(t, got, "kube_pod_container_status_waiting_reason{container=app,namespace=ns,pod=crash,reason=CrashLoopBackOff,uid=u1}", 1)
	expect(t, got, "kube_pod_container_status_waiting_reason{container=app,namespace=ns,pod=init,reason=PodInitializing,uid=u2}", 1)
	expect(t, got, "kube_pod_container_status_waiting_reason{container=app,namespace=ns,pod=odd,reason=SomethingNew,uid=u3}", 1)
	expect(t, got, "kube_pod_init_container_status_waiting_reason{container=setup,namespace=ns,pod=init,reason=CrashLoopBackOff,uid=u2}", 1)
	var series []string
	for k := range got {
		if strings.Contains(k, "_waiting_reason{") {
			series = append(series, k)
		}
	}
	if len(series) != 4 {
		t.Errorf("want 4 waiting series, got %d: %v", len(series), series)
	}
}

// Only the Ready condition, with all three statuses, as in kube-state-metrics.
func TestNodeReadyCondition(t *testing.T) {
	node := func(name string, ready corev1.ConditionStatus) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{
			{Type: corev1.NodeMemoryPressure, Status: corev1.ConditionFalse}, {Type: corev1.NodeReady, Status: ready}}}}
	}
	got := gather(t, node("up", corev1.ConditionTrue), node("down", corev1.ConditionFalse), node("lost", corev1.ConditionUnknown))
	for name, status := range map[string]string{"up": "true", "down": "false", "lost": "unknown"} {
		for _, s := range []string{"true", "false", "unknown"} {
			expect(t, got, "kube_node_status_condition{condition=Ready,node="+name+",status="+s+"}", boolValue(s == status))
		}
	}
	for k := range got {
		if strings.HasPrefix(k, "kube_node_status_condition{") && !strings.Contains(k, "condition=Ready") {
			t.Errorf("condition other than Ready reported: %s", k)
		}
	}
}

// The version says the pod and node series are there, so it waits for both.
func TestVersionWaitsForPodsAndNodes(t *testing.T) {
	expect(t, gather(t), "kube_nudgebee_state_version{}", stateVersion)

	for _, unsynced := range []string{"pods", "nodes"} {
		t.Run(unsynced+" not synced", func(t *testing.T) {
			f := informers.NewSharedInformerFactory(fake.NewSimpleClientset(), 0)
			c := New(f, nil)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f.Start(ctx.Done())
			f.WaitForCacheSync(ctx.Done())
			c.synced[unsynced] = func() bool { return false }
			reg := prometheus.NewRegistry()
			reg.MustRegister(c)
			mfs, err := reg.Gather()
			if err != nil {
				t.Fatal(err)
			}
			for _, mf := range mfs {
				if mf.GetName() == "kube_nudgebee_state_version" {
					t.Errorf("version published while %s has not synced", unsynced)
				}
			}
		})
	}

	// Pods finish syncing in the middle of a scrape: it has no pod series, so
	// it must not have the version either.
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "p", UID: "u"}}
	f := informers.NewSharedInformerFactory(fake.NewSimpleClientset(pod), 0)
	c := New(f, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.Start(ctx.Done())
	f.WaitForCacheSync(ctx.Done())
	asked := 0
	c.synced["pods"] = func() bool { asked++; return asked > 1 }
	reg := prometheus.NewRegistry()
	reg.MustRegister(c)
	for scrape, want := range []bool{false, true} {
		mfs, err := reg.Gather()
		if err != nil {
			t.Fatal(err)
		}
		names := map[string]bool{}
		for _, mf := range mfs {
			names[mf.GetName()] = true
		}
		if names["kube_pod_info"] != want || names["kube_nudgebee_state_version"] != want {
			t.Errorf("scrape %d: pod series %v, version %v, want both %v", scrape, names["kube_pod_info"], names["kube_nudgebee_state_version"], want)
		}
	}
}

func TestOwnersAndWorkloads(t *testing.T) {
	rs := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "web-7d9",
			OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: "web", Controller: ptr(true)}}},
		Spec:   appsv1.ReplicaSetSpec{Replicas: ptr(int32(3))},
		Status: appsv1.ReplicaSetStatus{ReadyReplicas: 2},
	}
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "nightly-123",
		OwnerReferences: []metav1.OwnerReference{{Kind: "CronJob", Name: "nightly", Controller: ptr(true)}}}}
	bare := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "bare", UID: "u2"}}
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "web"},
		Status: appsv1.DeploymentStatus{Replicas: 3, ReadyReplicas: 2, AvailableReplicas: 2}}
	sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "db"},
		Spec: appsv1.StatefulSetSpec{Replicas: ptr(int32(2))}, Status: appsv1.StatefulSetStatus{ReadyReplicas: 1}}
	ds := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "agent"},
		Status: appsv1.DaemonSetStatus{DesiredNumberScheduled: 4, NumberReady: 3}}
	hpa := &autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "web"},
		Spec:   autoscalingv2.HorizontalPodAutoscalerSpec{MaxReplicas: 10},
		Status: autoscalingv2.HorizontalPodAutoscalerStatus{CurrentReplicas: 3, DesiredReplicas: 4}}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"},
		Spec: corev1.NodeSpec{ProviderID: "cloud://node-a", PodCIDR: "10.0.0.0/24"},
		Status: corev1.NodeStatus{
			Addresses:   []corev1.NodeAddress{{Type: corev1.NodeExternalIP, Address: "203.0.113.5"}, {Type: corev1.NodeInternalIP, Address: "192.0.2.10"}},
			NodeInfo:    corev1.NodeSystemInfo{KernelVersion: "6.1", OSImage: "os", ContainerRuntimeVersion: "containerd://2", KubeletVersion: "v1.35.0", SystemUUID: "sys"},
			Allocatable: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("3920m"), corev1.ResourceMemory: resource.MustParse("12Gi"), corev1.ResourcePods: resource.MustParse("110"), "hugepages-2Mi": resource.MustParse("0")},
			Capacity:    corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourceEphemeralStorage: resource.MustParse("100Gi")},
		}}
	got := gather(t, rs, job, bare, dep, sts, ds, hpa, node)

	expect(t, got, "kube_replicaset_owner{namespace=ns,owner_is_controller=true,owner_kind=Deployment,owner_name=web,replicaset=web-7d9}", 1)
	expect(t, got, "kube_replicaset_spec_replicas{namespace=ns,replicaset=web-7d9}", 3)
	expect(t, got, "kube_replicaset_status_ready_replicas{namespace=ns,replicaset=web-7d9}", 2)
	expect(t, got, "kube_job_owner{job_name=nightly-123,namespace=ns,owner_is_controller=true,owner_kind=CronJob,owner_name=nightly}", 1)
	expect(t, got, "kube_pod_owner{namespace=ns,owner_is_controller=,owner_kind=,owner_name=,pod=bare,uid=u2}", 1)
	// No phase reported yet: no phase series, as kube-state-metrics.
	for k := range got {
		if strings.HasPrefix(k, "kube_pod_status_phase{") && strings.Contains(k, "pod=bare") {
			t.Errorf("phase series for a pod with no phase: %s", k)
		}
	}
	expect(t, got, "kube_deployment_spec_replicas{deployment=web,namespace=ns}", 1) // nil spec.replicas defaults to 1
	expect(t, got, "kube_deployment_status_replicas_ready{deployment=web,namespace=ns}", 2)
	expect(t, got, "kube_deployment_status_replicas_available{deployment=web,namespace=ns}", 2)
	expect(t, got, "kube_statefulset_replicas{namespace=ns,statefulset=db}", 2)
	expect(t, got, "kube_statefulset_status_replicas_ready{namespace=ns,statefulset=db}", 1)
	expect(t, got, "kube_daemonset_status_desired_number_scheduled{daemonset=agent,namespace=ns}", 4)
	expect(t, got, "kube_daemonset_status_number_ready{daemonset=agent,namespace=ns}", 3)
	expect(t, got, "kube_horizontalpodautoscaler_spec_min_replicas{horizontalpodautoscaler=web,namespace=ns}", 1)
	expect(t, got, "kube_horizontalpodautoscaler_spec_max_replicas{horizontalpodautoscaler=web,namespace=ns}", 10)
	expect(t, got, "kube_horizontalpodautoscaler_status_desired_replicas{horizontalpodautoscaler=web,namespace=ns}", 4)
	expect(t, got, "kube_node_info{container_runtime_version=containerd://2,internal_ip=192.0.2.10,kernel_version=6.1,kubelet_version=v1.35.0,node=node-a,os_image=os,pod_cidr=10.0.0.0/24,provider_id=cloud://node-a,system_uuid=sys}", 1)
	expect(t, got, "kube_node_status_allocatable{node=node-a,resource=cpu,unit=core}", 3.92)
	expect(t, got, "kube_node_status_allocatable{node=node-a,resource=memory,unit=byte}", 12*1024*1024*1024)
	expect(t, got, "kube_node_status_allocatable{node=node-a,resource=pods,unit=integer}", 110)
	expect(t, got, "kube_node_status_allocatable{node=node-a,resource=hugepages_2Mi,unit=byte}", 0)
	expect(t, got, "kube_node_status_capacity{node=node-a,resource=ephemeral_storage,unit=byte}", 100*1024*1024*1024)
}

func TestNothingBeforeSync(t *testing.T) {
	f := informers.NewSharedInformerFactory(fake.NewSimpleClientset(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "p"}}), 0)
	c := New(f, nil) // never started, so never synced
	reg := prometheus.NewRegistry()
	reg.MustRegister(c)
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	if len(mfs) != 0 {
		t.Errorf("gathered %d families before the cache synced", len(mfs))
	}
}

func TestUnsyncedInformerBlanksOnlyItsFamilies(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "p", UID: "u"}}
	hpa := &autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "h"}, Spec: autoscalingv2.HorizontalPodAutoscalerSpec{MaxReplicas: 3}}
	f := informers.NewSharedInformerFactory(fake.NewSimpleClientset(pod, hpa), 0)
	var logs bytes.Buffer
	c := New(f, slog.New(slog.NewTextHandler(&logs, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.Start(ctx.Done())
	f.WaitForCacheSync(ctx.Done())
	// The HPA watch never synced (no autoscaling/v2, or forbidden), long ago.
	c.synced["horizontalpodautoscalers"] = func() bool { return false }
	c.started = time.Now().Add(-10 * time.Minute)

	reg := prometheus.NewRegistry()
	reg.MustRegister(c)
	for range 2 {
		mfs, err := reg.Gather()
		if err != nil {
			t.Fatal(err)
		}
		names := map[string]bool{}
		for _, mf := range mfs {
			names[mf.GetName()] = true
		}
		if !names["kube_pod_info"] {
			t.Error("pod series missing while only the HPA informer is unsynced")
		}
		if names["kube_horizontalpodautoscaler_spec_max_replicas"] {
			t.Error("HPA series served from an unsynced informer")
		}
	}
	if n := strings.Count(logs.String(), "informer has not synced"); n != 1 {
		t.Errorf("logged %d warnings, want 1:\n%s", n, logs.String())
	}
	if !strings.Contains(logs.String(), "resource=horizontalpodautoscalers") {
		t.Errorf("warning does not name the resource:\n%s", logs.String())
	}
}
