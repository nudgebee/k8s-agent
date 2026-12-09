package mutate

// Alert rules for vmalert, on clusters that keep their metrics in ClickHouse.
// vmalert reads rule files, so the rule actions write to rule ConfigMaps
// (pkg/vmalertrules) in the agent's namespace instead of PrometheusRules. The
// payloads and the edits are the PrometheusRule ones: a ConfigMap carries the
// name of the PrometheusRule it stands in for, and its rule file holds the
// same groups.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/util/retry"

	"github.com/nudgebee/nudgebee-agent/pkg/vmalertrules"
)

// SetAlertRulesInConfigMap makes the alert-rule actions write vmalert rule
// ConfigMaps instead of PrometheusRules.
func (m *Mutator) SetAlertRulesInConfigMap(on bool) { m.rulesInConfigMap = on }

// AlertRulesInConfigMap reports whether the alert-rule actions write rule
// ConfigMaps.
func (m *Mutator) AlertRulesInConfigMap() bool { return m.rulesInConfigMap }

// SetOwnClient sets the runner's own client, used for the rule ConfigMaps in
// the agent's namespace. nil falls back to Client.
func (m *Mutator) SetOwnClient(c kubernetes.Interface) { m.ownTyped = c }

func (m *Mutator) ruleConfigMaps() (typedcorev1.ConfigMapInterface, error) {
	if m.Namespace == "" {
		return nil, errors.New("mutate: agent namespace not configured (set INSTALLATION_NAMESPACE)")
	}
	c := m.ownTyped
	if c == nil {
		c = m.Client
	}
	if c == nil {
		return nil, errors.New("mutate: kubernetes client not configured")
	}
	return c.CoreV1().ConfigMaps(m.Namespace), nil
}

// errNoRuleConfigMap is returned when an edit that may not create the rule
// ConfigMap finds none.
var errNoRuleConfigMap = errors.New("mutate: vmalert rule ConfigMap not found")

// editRuleConfigMap applies edit to the groups of the rule ConfigMap name in the
// agent's namespace and saves the result, retrying on conflict. With create the
// ConfigMap is created when missing; without it a missing ConfigMap returns
// errNoRuleConfigMap. edit returns false to save nothing. A ConfigMap that does
// not carry the vmalert rules label is never changed. With check the result is
// checked as vmalert checks a rule file, and refused unsaved when vmalert would
// refuse it: one bad file stops vmalert loading any rule. Removing rules passes
// no check, as it cannot break a file and is how a broken one is repaired.
func (m *Mutator) editRuleConfigMap(ctx context.Context, name string, create, check bool, edit func([]any) ([]any, bool, error)) (*corev1.ConfigMap, error) {
	cms, err := m.ruleConfigMaps()
	if err != nil {
		return nil, err
	}
	var result *corev1.ConfigMap
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		existing, gerr := cms.Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(gerr) {
			if !create {
				return fmt.Errorf("%w: %s/%s", errNoRuleConfigMap, m.Namespace, name)
			}
			groups, changed, eerr := edit(nil)
			if eerr != nil || !changed {
				return eerr
			}
			if check {
				if verr := vmalertrules.Validate(groups); verr != nil {
					return verr
				}
			}
			data, eerr := vmalertrules.Encode(groups)
			if eerr != nil {
				return eerr
			}
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      name,
					Namespace: m.Namespace,
					Labels: map[string]string{
						vmalertrules.LabelKey:   vmalertrules.LabelValue,
						LegacyAlertRuleLabelKey: LegacyAlertRuleLabelValue,
					},
				},
				Data: map[string]string{vmalertrules.DataKey: data},
			}
			created, cerr := cms.Create(ctx, cm, metav1.CreateOptions{})
			if apierrors.IsAlreadyExists(cerr) {
				// Another caller created it first: retry against theirs.
				return apierrors.NewConflict(corev1.Resource("configmaps"), name, cerr)
			}
			if cerr != nil {
				return cerr
			}
			result = created
			return nil
		}
		if gerr != nil {
			return gerr
		}
		if !vmalertrules.IsRuleConfigMap(existing) {
			return fmt.Errorf("mutate: ConfigMap %s/%s does not hold vmalert rules (no %s=%s label)",
				m.Namespace, name, vmalertrules.LabelKey, vmalertrules.LabelValue)
		}
		groups, perr := vmalertrules.Groups(existing)
		if perr != nil {
			return perr
		}
		groups, changed, eerr := edit(groups)
		if eerr != nil {
			return eerr
		}
		if !changed {
			result = existing
			return nil
		}
		if check {
			if verr := vmalertrules.Validate(groups); verr != nil {
				return verr
			}
		}
		data, eerr := vmalertrules.Encode(groups)
		if eerr != nil {
			return eerr
		}
		if existing.Data == nil {
			existing.Data = map[string]string{}
		}
		existing.Data[vmalertrules.DataKey] = data
		updated, uerr := cms.Update(ctx, existing, metav1.UpdateOptions{})
		if uerr != nil {
			return uerr
		}
		result = updated
		return nil
	})
	return result, err
}

// ruleConfigMapResult is what a rule action answers: the ConfigMap shown as the
// PrometheusRule it stands in for, as the PrometheusRule path answers with the
// PrometheusRule.
func ruleConfigMapResult(cm *corev1.ConfigMap) (any, error) {
	if cm == nil {
		return map[string]any{}, nil
	}
	return vmalertrules.AsPrometheusRule(cm)
}

// ruleConfigMapNamespace refuses a rule object outside the agent's namespace:
// vmalert reads only the rule ConfigMaps there.
func (m *Mutator) ruleConfigMapNamespace(ns string) error {
	if ns != "" && ns != m.Namespace {
		return fmt.Errorf("mutate: vmalert rules live in the agent namespace %q, not %q", m.Namespace, ns)
	}
	return nil
}

func (m *Mutator) createOrReplaceAlertRuleInConfigMap(ctx context.Context, p LegacyAlertRuleParams) (any, error) {
	if p.Alert == "" || p.Expr == "" {
		return nil, errors.New("mutate: alert and expr required")
	}
	rule := legacyRule(p)
	cm, err := m.editRuleConfigMap(ctx, LegacyAlertRuleCRDName, true, true, func(groups []any) ([]any, bool, error) {
		return upsertLegacyRule(groups, p.Alert, rule), true, nil
	})
	if err != nil {
		return nil, err
	}
	return ruleConfigMapResult(cm)
}

func (m *Mutator) deleteAlertRuleInConfigMap(ctx context.Context, alert string) error {
	if alert == "" {
		return errors.New("mutate: alert name required")
	}
	_, err := m.editRuleConfigMap(ctx, LegacyAlertRuleCRDName, false, false, func(groups []any) ([]any, bool, error) {
		groups, changed := removeRulesByAlert(groups, alert)
		return groups, changed, nil
	})
	if errors.Is(err, errNoRuleConfigMap) {
		return nil // nothing to delete, as with a missing PrometheusRule
	}
	return err
}

func (m *Mutator) patchAlertRuleInConfigMap(ctx context.Context, loc AlertRuleLocator, p LegacyAlertRuleParams) (any, error) {
	if loc.Name == "" || loc.Alert == "" {
		return nil, errors.New("mutate: PrometheusRule name and alert are required")
	}
	if p.Expr == "" {
		return nil, errors.New("mutate: expr required")
	}
	if err := m.ruleConfigMapNamespace(loc.Namespace); err != nil {
		return nil, err
	}
	cm, err := m.editRuleConfigMap(ctx, loc.Name, false, true, func(groups []any) ([]any, bool, error) {
		groups, err := patchLocatedRule(groups, loc, p)
		return groups, err == nil, err
	})
	if err != nil {
		return nil, err
	}
	return ruleConfigMapResult(cm)
}

func (m *Mutator) deleteAlertRuleInConfigMapLocated(ctx context.Context, loc AlertRuleLocator) error {
	if loc.Name == "" || loc.Alert == "" {
		return errors.New("mutate: PrometheusRule name and alert are required")
	}
	if err := m.ruleConfigMapNamespace(loc.Namespace); err != nil {
		return err
	}
	_, err := m.editRuleConfigMap(ctx, loc.Name, false, false, func(groups []any) ([]any, bool, error) {
		groups, err := removeLocatedRule(groups, loc)
		return groups, err == nil, err
	})
	return err
}

// createOrReplaceRuleManifestInConfigMap stores a full PrometheusRule manifest's
// groups in the rule ConfigMap of the same name. Only LegacyAlertRuleCRDName is
// accepted: vmalert mounts that ConfigMap and the chart's own, and a rule in any
// other would be reported as a rule but never evaluated. The groups are stored as given:
// a group field only prometheus-operator understands (partial_response_strategy)
// may make vmalert refuse the file, so callers should send plain rule groups.
func (m *Mutator) createOrReplaceRuleManifestInConfigMap(ctx context.Context, rule any) (any, error) {
	body, err := json.Marshal(rule)
	if err != nil {
		return nil, fmt.Errorf("marshal: %w", err)
	}
	var manifest struct {
		Metadata struct {
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
		} `json:"metadata"`
		Spec struct {
			Groups []any `json:"groups"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(body, &manifest); err != nil {
		return nil, fmt.Errorf("unmarshal: %w", err)
	}
	if manifest.Metadata.Name == "" || manifest.Metadata.Namespace == "" {
		return nil, errors.New("mutate: rule.metadata.name and namespace are required")
	}
	if err := m.ruleConfigMapNamespace(manifest.Metadata.Namespace); err != nil {
		return nil, err
	}
	if manifest.Metadata.Name != LegacyAlertRuleCRDName {
		return nil, fmt.Errorf("mutate: vmalert evaluates rules only from ConfigMap %q, not %q", LegacyAlertRuleCRDName, manifest.Metadata.Name)
	}
	cm, err := m.editRuleConfigMap(ctx, manifest.Metadata.Name, true, true, func([]any) ([]any, bool, error) {
		return manifest.Spec.Groups, true, nil
	})
	if err != nil {
		return nil, err
	}
	return ruleConfigMapResult(cm)
}

// deleteRuleConfigMap removes a whole rule ConfigMap. Idempotent; a ConfigMap
// without the vmalert rules label is never deleted.
func (m *Mutator) deleteRuleConfigMap(ctx context.Context, namespace, name string) error {
	if namespace == "" || name == "" {
		return errors.New("mutate: namespace and name required")
	}
	if err := m.ruleConfigMapNamespace(namespace); err != nil {
		return err
	}
	cms, err := m.ruleConfigMaps()
	if err != nil {
		return err
	}
	existing, err := cms.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !vmalertrules.IsRuleConfigMap(existing) {
		return fmt.Errorf("mutate: ConfigMap %s/%s does not hold vmalert rules", namespace, name)
	}
	err = cms.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &existing.UID}})
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}
