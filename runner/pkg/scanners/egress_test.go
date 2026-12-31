package scanners

import (
	"context"
	"errors"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// clientWithUIDs gives created Jobs a UID, as the API server does; the fake
// clientset leaves it empty.
func clientWithUIDs() *fake.Clientset {
	cs := fake.NewClientset()
	cs.PrependReactor("create", "jobs", func(a k8stesting.Action) (bool, runtime.Object, error) {
		job := a.(k8stesting.CreateAction).GetObject().(*batchv1.Job)
		job.UID = types.UID("uid-" + job.Name)
		return false, nil, nil
	})
	return cs
}

var webTarget = EgressTarget{Namespace: "shop", PodSelector: map[string]string{"app": "web"}, Ports: []int32{8080}}

func scheduleConfined(r *Runner, targets []EgressTarget) (map[string]any, error) {
	out, err := r.handleScheduleJob(context.Background(), map[string]any{
		"spec": JobSpec{NamePrefix: "nuclei-scan", Image: "ghcr.io/nudgebee/nuclei:v3", EgressTo: targets},
	})
	if err != nil {
		return nil, err
	}
	return out.(map[string]any), nil
}

func TestScheduleJob_EgressCreatesOwnedPolicyAndStartsJob(t *testing.T) {
	cs := clientWithUIDs()
	r := NewRunner(cs, "nb", "scanner-sa")
	out, err := scheduleConfined(r, []EgressTarget{webTarget})
	if err != nil {
		t.Fatalf("schedule: %v", err)
	}
	jobName := out["job_name"].(string)

	job, err := cs.BatchV1().Jobs("nb").Get(context.Background(), jobName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if job.Spec.Suspend != nil && *job.Spec.Suspend {
		t.Error("job still suspended after its policy was created")
	}

	np, err := cs.NetworkingV1().NetworkPolicies("nb").Get(context.Background(), egressPolicyName(jobName), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get policy: %v", err)
	}
	if len(np.OwnerReferences) != 1 || np.OwnerReferences[0].Kind != "Job" || np.OwnerReferences[0].UID != job.UID {
		t.Errorf("policy not owned by the job: %+v", np.OwnerReferences)
	}
	if got := np.Spec.PodSelector.MatchLabels[jobNameSelectorLabel]; got != jobName {
		t.Errorf("policy selects %q, want the job's pod %q", got, jobName)
	}
	if len(np.Spec.PolicyTypes) != 1 || np.Spec.PolicyTypes[0] != networkingv1.PolicyTypeEgress {
		t.Errorf("policy types = %v, want Egress only", np.Spec.PolicyTypes)
	}
	if len(np.Spec.Egress) != 3 {
		t.Fatalf("egress rules = %d, want the target and two DNS rules", len(np.Spec.Egress))
	}
	target := np.Spec.Egress[0]
	peer := target.To[0]
	if peer.NamespaceSelector.MatchLabels[namespaceNameKey] != "shop" || peer.PodSelector.MatchLabels["app"] != "web" {
		t.Errorf("target peer = %+v", peer)
	}
	if len(target.Ports) != 1 || target.Ports[0].Port.IntValue() != 8080 || *target.Ports[0].Protocol != corev1.ProtocolTCP {
		t.Errorf("target ports = %+v", target.Ports)
	}
	for _, rule := range np.Spec.Egress[1:] {
		for _, to := range rule.To {
			if to.IPBlock != nil && to.IPBlock.CIDR != nodeLocalDNSCIDR {
				t.Errorf("DNS rule opens address block %s", to.IPBlock.CIDR)
			}
			if to.IPBlock == nil && (to.PodSelector == nil || len(to.PodSelector.MatchLabels) == 0) {
				t.Errorf("DNS rule reaches every pod: %+v", to)
			}
		}
		for _, p := range rule.Ports {
			if v := p.Port.IntValue(); v != 53 && v != 5353 {
				t.Errorf("DNS rule opens port %d", v)
			}
		}
	}
}

func TestScheduleJob_EgressPolicyFailureDeletesJob(t *testing.T) {
	cs := clientWithUIDs()
	cs.PrependReactor("create", "networkpolicies", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("forbidden")
	})
	r := NewRunner(cs, "nb", "scanner-sa")
	if _, err := scheduleConfined(r, []EgressTarget{webTarget}); err == nil || !strings.Contains(err.Error(), "confine egress") {
		t.Fatalf("err = %v, want a confine egress failure", err)
	}
	jobs, _ := cs.BatchV1().Jobs("nb").List(context.Background(), metav1.ListOptions{})
	if len(jobs.Items) != 0 {
		t.Errorf("unconfined job left behind: %d jobs", len(jobs.Items))
	}
}

func TestScheduleJob_NoEgressLeavesJobAsBefore(t *testing.T) {
	cs := clientWithUIDs()
	r := NewRunner(cs, "nb", "scanner-sa")
	out, err := scheduleConfined(r, nil)
	if err != nil {
		t.Fatalf("schedule: %v", err)
	}
	job, _ := cs.BatchV1().Jobs("nb").Get(context.Background(), out["job_name"].(string), metav1.GetOptions{})
	if job.Spec.Suspend != nil {
		t.Errorf("job without egress_to was suspended")
	}
	nps, _ := cs.NetworkingV1().NetworkPolicies("nb").List(context.Background(), metav1.ListOptions{})
	if len(nps.Items) != 0 {
		t.Errorf("policy created for a job that asked for none")
	}
}

func TestValidateEgress_RefusesWideTargets(t *testing.T) {
	cases := map[string]EgressTarget{
		"empty selector":  {Namespace: "shop", Ports: []int32{80}},
		"no ports":        {Namespace: "shop", PodSelector: map[string]string{"app": "web"}},
		"bad namespace":   {Namespace: "Shop_1", PodSelector: map[string]string{"app": "web"}, Ports: []int32{80}},
		"bad port":        {Namespace: "shop", PodSelector: map[string]string{"app": "web"}, Ports: []int32{70000}},
		"bad label value": {Namespace: "shop", PodSelector: map[string]string{"app": "a b"}, Ports: []int32{80}},
	}
	for name, tc := range cases {
		if err := validateEgress([]EgressTarget{tc}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	many := make([]EgressTarget, maxEgressTargets+1)
	for i := range many {
		many[i] = webTarget
	}
	if err := validateEgress(many); err == nil {
		t.Error("too many targets accepted")
	}
	if err := validateEgress([]EgressTarget{webTarget}); err != nil {
		t.Errorf("valid target refused: %v", err)
	}
}

func TestScheduleJob_InvalidEgressCreatesNothing(t *testing.T) {
	cs := clientWithUIDs()
	r := NewRunner(cs, "nb", "scanner-sa")
	if _, err := scheduleConfined(r, []EgressTarget{{Namespace: "shop", Ports: []int32{80}}}); err == nil {
		t.Fatal("invalid egress accepted")
	}
	jobs, _ := cs.BatchV1().Jobs("nb").List(context.Background(), metav1.ListOptions{})
	if len(jobs.Items) != 0 {
		t.Errorf("job created despite invalid egress")
	}
}
