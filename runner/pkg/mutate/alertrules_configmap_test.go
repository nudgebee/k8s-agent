package mutate

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/nudgebee/nudgebee-agent/pkg/vmalertrules"
)

const testNS = "nudgebee-agent"

func cmMutator(t *testing.T, objs ...runtime.Object) (*Mutator, *fake.Clientset) {
	t.Helper()
	cs := fake.NewClientset(objs...)
	m := New(cs, "", nil)
	m.SetNamespace(testNS)
	m.SetAlertRulesInConfigMap(true)
	return m, cs
}

func chartRulesCM(t *testing.T) *corev1.ConfigMap {
	t.Helper()
	data, err := vmalertrules.Encode([]any{map[string]any{
		"name": "kubernetes-apps",
		"rules": []any{map[string]any{
			"alert": "KubeHpaMaxedOut", "expr": "a > 1", "for": "15m",
			"labels": map[string]any{"severity": "warning"},
		}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "nudgebee-agent.rules", Namespace: testNS,
			Labels: map[string]string{vmalertrules.LabelKey: vmalertrules.LabelValue}},
		Data: map[string]string{vmalertrules.DataKey: data},
	}
}

func rulesOf(t *testing.T, cs *fake.Clientset, name string) []map[string]any {
	t.Helper()
	cm, err := cs.CoreV1().ConfigMaps(testNS).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	groups, err := vmalertrules.Groups(cm)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, g := range groups {
		for _, r := range g.(map[string]any)["rules"].([]any) {
			out = append(out, r.(map[string]any))
		}
	}
	return out
}

// The first rule creates the runner's ConfigMap, labelled for vmalert, with the
// rule in the legacy group; the next replaces it in place or appends.
func TestCreateOrReplaceAlertRule_ConfigMap(t *testing.T) {
	m, cs := cmMutator(t)
	ctx := context.Background()
	p := LegacyAlertRuleParams{Alert: "HighRestarts", Expr: "x > 3", Duration: "5m",
		Labels: map[string]any{"severity": "High"}, Annotations: map[string]any{"summary": "s"}}
	if _, err := m.CreateOrReplaceAlertRule(ctx, p); err != nil {
		t.Fatal(err)
	}
	cm, err := cs.CoreV1().ConfigMaps(testNS).Get(ctx, LegacyAlertRuleCRDName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !vmalertrules.IsRuleConfigMap(cm) || !strings.Contains(cm.Data[vmalertrules.DataKey], "name: "+LegacyAlertRuleGroupName) {
		t.Fatalf("created ConfigMap = %+v", cm)
	}

	p.Expr = "x > 5"
	if _, err := m.CreateOrReplaceAlertRule(ctx, p); err != nil {
		t.Fatal(err)
	}
	if _, err := m.CreateOrReplaceAlertRule(ctx, LegacyAlertRuleParams{Alert: "Other", Expr: "y"}); err != nil {
		t.Fatal(err)
	}
	rules := rulesOf(t, cs, LegacyAlertRuleCRDName)
	if len(rules) != 2 || rules[0]["expr"] != "x > 5" || rules[0]["for"] != "5m" || rules[1]["alert"] != "Other" {
		t.Errorf("rules = %v", rules)
	}
}

func TestDeleteAlertRule_ConfigMap(t *testing.T) {
	m, cs := cmMutator(t)
	ctx := context.Background()
	// Nothing written yet: a delete is a no-op, as with a missing PrometheusRule.
	if err := m.DeleteAlertRule(ctx, "Absent"); err != nil {
		t.Fatalf("delete with no ConfigMap: %v", err)
	}
	for _, a := range []string{"A", "B"} {
		if _, err := m.CreateOrReplaceAlertRule(ctx, LegacyAlertRuleParams{Alert: a, Expr: "1"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.DeleteAlertRule(ctx, "A"); err != nil {
		t.Fatal(err)
	}
	if rules := rulesOf(t, cs, LegacyAlertRuleCRDName); len(rules) != 1 || rules[0]["alert"] != "B" {
		t.Errorf("rules = %v", rules)
	}
}

// Editing a chart default rule by locator changes only its expr and `for`, in
// the ConfigMap the locator names.
func TestPatchAndDeleteLocated_ConfigMap(t *testing.T) {
	m, cs := cmMutator(t, chartRulesCM(t))
	ctx := context.Background()
	loc := AlertRuleLocator{Namespace: testNS, Name: "nudgebee-agent.rules", Group: "kubernetes-apps", Alert: "KubeHpaMaxedOut"}
	if _, err := m.PatchAlertRuleInCR(ctx, loc, LegacyAlertRuleParams{Expr: "a > 2", Duration: "20m"}); err != nil {
		t.Fatal(err)
	}
	r := rulesOf(t, cs, "nudgebee-agent.rules")[0]
	if r["expr"] != "a > 2" || r["for"] != "20m" || r["labels"].(map[string]any)["severity"] != "warning" {
		t.Errorf("patched rule = %v", r)
	}
	if err := m.DeleteAlertRuleInCR(ctx, loc); err != nil {
		t.Fatal(err)
	}
	if rules := rulesOf(t, cs, "nudgebee-agent.rules"); len(rules) != 0 {
		t.Errorf("rules after delete = %v", rules)
	}
	// Absent rule with a group: added back with the full rule.
	if _, err := m.PatchAlertRuleInCR(ctx, loc, LegacyAlertRuleParams{Expr: "a > 3", Labels: map[string]any{"severity": "warning"}}); err != nil {
		t.Fatal(err)
	}
	if rules := rulesOf(t, cs, "nudgebee-agent.rules"); len(rules) != 1 || rules[0]["expr"] != "a > 3" {
		t.Errorf("rules after re-add = %v", rules)
	}
	if err := m.DeleteAlertRuleInCR(ctx, AlertRuleLocator{Name: "nudgebee-agent.rules", Alert: "Nope"}); !errors.Is(err, ErrAlertRuleNotFound) {
		t.Errorf("delete unknown rule: %v", err)
	}
}

// The runner never edits a ConfigMap without the vmalert label, one that does
// not exist (for a located edit), or one outside the agent's namespace.
func TestRuleConfigMap_Refusals(t *testing.T) {
	plain := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "app-config", Namespace: testNS},
		Data: map[string]string{"k": "v"}}
	m, cs := cmMutator(t, plain)
	ctx := context.Background()
	p := LegacyAlertRuleParams{Expr: "1"}

	if _, err := m.PatchAlertRuleInCR(ctx, AlertRuleLocator{Name: "app-config", Group: "g", Alert: "A"}, p); err == nil || !strings.Contains(err.Error(), "does not hold vmalert rules") {
		t.Errorf("unlabelled ConfigMap: %v", err)
	}
	if err := m.DeletePrometheusRule(ctx, testNS, "app-config"); err == nil {
		t.Error("deleted an unlabelled ConfigMap")
	}
	if cm, _ := cs.CoreV1().ConfigMaps(testNS).Get(ctx, "app-config", metav1.GetOptions{}); cm.Data["k"] != "v" {
		t.Error("unlabelled ConfigMap changed")
	}
	if _, err := m.PatchAlertRuleInCR(ctx, AlertRuleLocator{Name: "missing.rules", Group: "g", Alert: "A"}, p); !errors.Is(err, errNoRuleConfigMap) {
		t.Errorf("missing ConfigMap: %v", err)
	}
	if _, err := m.PatchAlertRuleInCR(ctx, AlertRuleLocator{Namespace: "other", Name: "x.rules", Group: "g", Alert: "A"}, p); err == nil {
		t.Error("edited outside the agent namespace")
	}
}

// delete_cr removes a whole rule ConfigMap; a full manifest replaces its groups,
// and only in the ConfigMap vmalert mounts.
func TestManifestAndDeleteCR_ConfigMap(t *testing.T) {
	m, cs := cmMutator(t)
	ctx := context.Background()
	manifest := func(name string) map[string]any {
		return map[string]any{
			"metadata": map[string]any{"name": name, "namespace": testNS},
			"spec":     map[string]any{"groups": []any{map[string]any{"name": "g", "rules": []any{map[string]any{"alert": "A", "expr": "1"}}}}},
		}
	}
	if _, err := m.CreateOrReplacePrometheusRule(ctx, manifest("custom.rules")); err == nil || !strings.Contains(err.Error(), "only from ConfigMap") {
		t.Errorf("custom.rules, which vmalert does not mount: %v", err)
	}
	if _, err := cs.CoreV1().ConfigMaps(testNS).Get(ctx, "custom.rules", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("custom.rules was created: %v", err)
	}
	if _, err := m.CreateOrReplacePrometheusRule(ctx, manifest(LegacyAlertRuleCRDName)); err != nil {
		t.Fatal(err)
	}
	if rules := rulesOf(t, cs, LegacyAlertRuleCRDName); len(rules) != 1 {
		t.Fatalf("rules = %v", rules)
	}
	if err := m.DeletePrometheusRule(ctx, testNS, LegacyAlertRuleCRDName); err != nil {
		t.Fatal(err)
	}
	if _, err := cs.CoreV1().ConfigMaps(testNS).Get(ctx, LegacyAlertRuleCRDName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("ConfigMap still there: %v", err)
	}
	if err := m.DeletePrometheusRule(ctx, testNS, LegacyAlertRuleCRDName); err != nil {
		t.Errorf("second delete: %v", err)
	}
}

// Two writers racing: the update that loses with a conflict is retried against
// the fresh ConfigMap, so neither rule is lost.
func TestCreateOrReplaceAlertRule_ConfigMapConflictRetry(t *testing.T) {
	m, cs := cmMutator(t)
	ctx := context.Background()
	if _, err := m.CreateOrReplaceAlertRule(ctx, LegacyAlertRuleParams{Alert: "A", Expr: "1"}); err != nil {
		t.Fatal(err)
	}
	conflicts := 1
	cs.PrependReactor("update", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		if conflicts > 0 {
			conflicts--
			return true, nil, apierrors.NewConflict(corev1.Resource("configmaps"), LegacyAlertRuleCRDName, errors.New("stale"))
		}
		return false, nil, nil
	})
	if _, err := m.CreateOrReplaceAlertRule(ctx, LegacyAlertRuleParams{Alert: "B", Expr: "2"}); err != nil {
		t.Fatal(err)
	}
	if rules := rulesOf(t, cs, LegacyAlertRuleCRDName); len(rules) != 2 {
		t.Errorf("rules = %v", rules)
	}
}

// With vmalert the two rule actions are offered without the dynamic client
// PrometheusRules need; without it they are not.
func TestHandlers_RuleActionsInConfigMapMode(t *testing.T) {
	m, _ := cmMutator(t)
	hs := Handlers(m)
	for _, a := range []string{"create_or_replace_alert_rule", "delete_alert_rule"} {
		if _, ok := hs[a]; !ok {
			t.Errorf("%s not registered", a)
		}
	}
	if _, ok := hs["create_workload"]; ok {
		t.Error("create_workload registered without a dynamic client")
	}
	m.SetAlertRulesInConfigMap(false)
	if _, ok := Handlers(m)["create_or_replace_alert_rule"]; ok {
		t.Error("rule action registered with neither a dynamic client nor vmalert")
	}
}

// A rule vmalert would refuse is refused with vmalert's reason and nothing is
// saved: one bad file stops vmalert loading every rule.
func TestRuleConfigMap_RefusesWhatVMAlertRefuses(t *testing.T) {
	ctx := context.Background()
	m, cs := cmMutator(t, chartRulesCM(t))
	if _, err := m.CreateOrReplaceAlertRule(ctx, LegacyAlertRuleParams{Alert: "Good", Expr: "up == 0"}); err != nil {
		t.Fatal(err)
	}

	_, err := m.CreateOrReplaceAlertRule(ctx, LegacyAlertRuleParams{Alert: "Bad", Expr: "rate(up[5m]"})
	if err == nil || !strings.Contains(err.Error(), "vmalert would refuse") {
		t.Fatalf("bad expression: want a refusal, got %v", err)
	}
	_, err = m.CreateOrReplaceAlertRule(ctx, LegacyAlertRuleParams{Alert: "BadTpl", Expr: "up == 0",
		Annotations: map[string]any{"summary": "{{ humanise $value }}"}})
	if err == nil || !strings.Contains(err.Error(), "humanise") {
		t.Fatalf("bad template: want a refusal, got %v", err)
	}
	if got := rulesOf(t, cs, LegacyAlertRuleCRDName); len(got) != 1 || got[0]["alert"] != "Good" {
		t.Fatalf("refused rules were saved: %v", got)
	}

	// No new ConfigMap for a first rule that is refused.
	m2, cs2 := cmMutator(t)
	if _, err := m2.CreateOrReplaceAlertRule(ctx, LegacyAlertRuleParams{Alert: "Bad", Expr: "sum("}); err == nil {
		t.Fatal("bad first rule accepted")
	}
	if _, err := cs2.CoreV1().ConfigMaps(testNS).Get(ctx, LegacyAlertRuleCRDName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("ConfigMap created for a refused rule: %v", err)
	}

	// Editing a default rule into one vmalert would refuse is refused too.
	loc := AlertRuleLocator{Name: "nudgebee-agent.rules", Namespace: testNS, Group: "kubernetes-apps", Alert: "KubeHpaMaxedOut"}
	if _, err := m.PatchAlertRuleInCR(ctx, loc, LegacyAlertRuleParams{Expr: "a >", Duration: "20m"}); err == nil {
		t.Fatal("bad edit of a default rule accepted")
	}
	if got := rulesOf(t, cs, "nudgebee-agent.rules"); got[0]["expr"] != "a > 1" {
		t.Fatalf("refused edit was saved: %v", got)
	}
}

// A file that is already broken (edited by hand) can still have rules removed:
// removing cannot break a file, and is how a broken one is repaired.
func TestRuleConfigMap_DeleteFromBrokenFile(t *testing.T) {
	ctx := context.Background()
	data, err := vmalertrules.Encode([]any{map[string]any{"name": "g", "rules": []any{
		map[string]any{"alert": "Broken", "expr": "rate(up[5m]"},
		map[string]any{"alert": "Fine", "expr": "up == 0"},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	m, cs := cmMutator(t, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: LegacyAlertRuleCRDName, Namespace: testNS,
			Labels: map[string]string{vmalertrules.LabelKey: vmalertrules.LabelValue}},
		Data: map[string]string{vmalertrules.DataKey: data},
	})
	if err := m.DeleteAlertRule(ctx, "Broken"); err != nil {
		t.Fatalf("removing the broken rule: %v", err)
	}
	if got := rulesOf(t, cs, LegacyAlertRuleCRDName); len(got) != 1 || got[0]["alert"] != "Fine" {
		t.Fatalf("after removal: %v", got)
	}
}
