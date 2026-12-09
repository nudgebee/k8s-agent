package vmalertrules

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func ruleCM(data string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name: "agent.rules", Namespace: "nb",
			Labels: map[string]string{LabelKey: LabelValue, "app.kubernetes.io/name": "nudgebee-agent"},
		},
		Data: map[string]string{DataKey: data},
	}
}

// A rule file written by Encode reads back as the same groups.
func TestEncodeGroupsRoundTrip(t *testing.T) {
	groups := []any{map[string]any{
		"name": "kubernetes-apps",
		"rules": []any{map[string]any{
			"alert": "X", "expr": `up{job="a"} == 0`, "for": "5m",
			"labels": map[string]any{"severity": "High"},
		}},
	}}
	data, err := Encode(groups)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Groups(ruleCM(data))
	if err != nil {
		t.Fatal(err)
	}
	g := got[0].(map[string]any)
	r := g["rules"].([]any)[0].(map[string]any)
	if g["name"] != "kubernetes-apps" || r["expr"] != `up{job="a"} == 0` || r["for"] != "5m" {
		t.Errorf("round trip = %v", got)
	}
}

func TestGroupsEmptyAndBroken(t *testing.T) {
	if g, err := Groups(ruleCM("")); err != nil || g != nil {
		t.Errorf("empty file: %v, %v", g, err)
	}
	if _, err := Groups(ruleCM("groups: [unclosed")); err == nil {
		t.Error("broken file: no error")
	}
	if data, _ := Encode(nil); data != "groups: []\n" {
		t.Errorf("Encode(nil) = %q", data)
	}
}

// The ConfigMap is reported as the PrometheusRule it stands in for: the
// collector reads metadata.name / namespace / labels and spec.groups.
func TestAsPrometheusRule(t *testing.T) {
	data, _ := Encode([]any{map[string]any{"name": "g", "rules": []any{map[string]any{"alert": "A", "expr": "1"}}}})
	item, err := AsPrometheusRule(ruleCM(data))
	if err != nil {
		t.Fatal(err)
	}
	md := item["metadata"].(map[string]any)
	if item["kind"] != "PrometheusRule" || md["name"] != "agent.rules" || md["namespace"] != "nb" {
		t.Errorf("item = %v", item)
	}
	if md["labels"].(map[string]any)["app.kubernetes.io/name"] != "nudgebee-agent" {
		t.Errorf("labels not carried: %v", md["labels"])
	}
	if len(item["spec"].(map[string]any)["groups"].([]any)) != 1 {
		t.Errorf("groups = %v", item["spec"])
	}
	if !IsRuleConfigMap(ruleCM("")) || IsRuleConfigMap(&corev1.ConfigMap{}) {
		t.Error("IsRuleConfigMap")
	}
}
