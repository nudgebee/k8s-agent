package scanners

import (
	"context"
	"errors"
	"fmt"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	maxEgressTargets = 8
	maxEgressPorts   = 10
	namespaceNameKey = "kubernetes.io/metadata.name"
	// nodeLocalDNSCIDR is NodeLocal DNSCache's default address.
	nodeLocalDNSCIDR = "169.254.20.10/32"
)

// EgressTarget is a set of pods a scan Job may connect to: pods matching
// PodSelector in Namespace, on Ports over TCP. Ports are the pods' own ports
// (a Service's targetPort), because a NetworkPolicy sees traffic after the
// Service has forwarded it to a pod.
type EgressTarget struct {
	Namespace   string            `json:"namespace"`
	PodSelector map[string]string `json:"pod_selector"`
	Ports       []int32           `json:"ports"`
}

// validateEgress refuses targets a NetworkPolicy would read more widely than
// asked: an empty selector matches every pod in the namespace, and a target
// with no ports allows every port.
func validateEgress(targets []EgressTarget) error {
	if len(targets) > maxEgressTargets {
		return fmt.Errorf("egress_to: at most %d targets", maxEgressTargets)
	}
	for i, t := range targets {
		if errs := validation.IsDNS1123Label(t.Namespace); len(errs) > 0 {
			return fmt.Errorf("egress_to[%d].namespace %q: %v", i, t.Namespace, errs)
		}
		if len(t.PodSelector) == 0 {
			return fmt.Errorf("egress_to[%d].pod_selector is required", i)
		}
		for k, v := range t.PodSelector {
			if errs := validation.IsQualifiedName(k); len(errs) > 0 {
				return fmt.Errorf("egress_to[%d].pod_selector key %q: %v", i, k, errs)
			}
			if errs := validation.IsValidLabelValue(v); len(errs) > 0 {
				return fmt.Errorf("egress_to[%d].pod_selector value %q: %v", i, v, errs)
			}
		}
		if len(t.Ports) == 0 || len(t.Ports) > maxEgressPorts {
			return fmt.Errorf("egress_to[%d].ports: between 1 and %d ports", i, maxEgressPorts)
		}
		for _, p := range t.Ports {
			if p < 1 || p > 65535 {
				return fmt.Errorf("egress_to[%d].ports: %d is not a port", i, p)
			}
		}
	}
	return nil
}

// egressPolicyName is the name of the NetworkPolicy that confines a Job.
func egressPolicyName(jobName string) string {
	return jobName + "-egress"
}

// buildEgressPolicy allows the Job's pod to reach the targets and the cluster's
// DNS, and nothing else: no other pod, no node, no address outside
// the cluster. Ingress is left alone.
func (r *Runner) buildEgressPolicy(targets []EgressTarget, job *batchv1.Job) *networkingv1.NetworkPolicy {
	tcp, udp := corev1.ProtocolTCP, corev1.ProtocolUDP
	dns := intstr.FromInt32(53)
	rules := make([]networkingv1.NetworkPolicyEgressRule, 0, len(targets)+2)
	for _, t := range targets {
		ports := make([]networkingv1.NetworkPolicyPort, 0, len(t.Ports))
		for _, p := range t.Ports {
			port := intstr.FromInt32(p)
			ports = append(ports, networkingv1.NetworkPolicyPort{Protocol: &tcp, Port: &port})
		}
		rules = append(rules, networkingv1.NetworkPolicyEgressRule{
			To: []networkingv1.NetworkPolicyPeer{{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{namespaceNameKey: t.Namespace}},
				PodSelector:       &metav1.LabelSelector{MatchLabels: t.PodSelector},
			}},
			Ports: ports,
		})
	}
	// DNS goes to the cluster's DNS pods only: CoreDNS/kube-dns (k8s-app=kube-dns
	// on every major distribution) and OpenShift's DNS pods, which listen on 5353,
	// plus NodeLocal DNSCache's link-local address. Without a match the scan
	// cannot resolve its target and fails, which is closed, not open.
	anyNamespace := &metav1.LabelSelector{}
	openshiftDNS := intstr.FromInt32(5353)
	rules = append(rules,
		networkingv1.NetworkPolicyEgressRule{
			To: []networkingv1.NetworkPolicyPeer{
				{NamespaceSelector: anyNamespace, PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"k8s-app": "kube-dns"}}},
				{IPBlock: &networkingv1.IPBlock{CIDR: nodeLocalDNSCIDR}},
			},
			Ports: []networkingv1.NetworkPolicyPort{{Protocol: &udp, Port: &dns}, {Protocol: &tcp, Port: &dns}},
		},
		networkingv1.NetworkPolicyEgressRule{
			To: []networkingv1.NetworkPolicyPeer{{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{namespaceNameKey: "openshift-dns"}},
				PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"dns.operator.openshift.io/daemonset-dns": "default"}},
			}},
			Ports: []networkingv1.NetworkPolicyPort{{Protocol: &udp, Port: &openshiftDNS}, {Protocol: &tcp, Port: &openshiftDNS}},
		},
	)
	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      egressPolicyName(job.Name),
			Namespace: r.Namespace,
			Labels: map[string]string{
				managedByLabel:    managedByValue,
				orchestratorLabel: orchestratorValue,
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "batch/v1",
				Kind:       "Job",
				Name:       job.Name,
				UID:        job.UID,
			}},
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{jobNameSelectorLabel: job.Name}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
			Egress:      rules,
		},
	}
}

// createEgressPolicy creates the Job's NetworkPolicy, owned by the Job so it is
// deleted with it. Unlike the pull-secret copies this is not best effort: a
// Job asked to be confined never starts unconfined.
func (r *Runner) createEgressPolicy(ctx context.Context, targets []EgressTarget, job *batchv1.Job) error {
	if job.UID == "" {
		return errors.New("job has no UID to own its NetworkPolicy")
	}
	_, err := r.Client.NetworkingV1().NetworkPolicies(r.Namespace).Create(ctx, r.buildEgressPolicy(targets, job), metav1.CreateOptions{})
	return err
}
