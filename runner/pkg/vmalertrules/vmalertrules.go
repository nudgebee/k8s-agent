// Package vmalertrules reads and writes the alert rules vmalert evaluates on
// clusters that keep their metrics in ClickHouse instead of Prometheus.
//
// vmalert reads rule files, not PrometheusRule objects. The rules live in
// ConfigMaps in the agent's namespace, each holding one rule file under DataKey
// in the PrometheusRule spec's own format (`groups: [...]`), and the chart
// mounts every such ConfigMap into vmalert. The ConfigMaps are named like the
// PrometheusRules they stand in for: the runner's own is
// "nudgebee-prometheus.rules", the chart's defaults "<release>.rules".
package vmalertrules

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"
)

const (
	// LabelKey marks a ConfigMap that holds vmalert rules. The runner edits only
	// ConfigMaps carrying it and reports only those as alert rules.
	LabelKey   = "nudgebee.io/vmalert-rules"
	LabelValue = "true"

	// DataKey is the ConfigMap key holding the rule file.
	DataKey = "rules.yaml"
)

// IsRuleConfigMap reports whether cm holds vmalert rules.
func IsRuleConfigMap(cm *corev1.ConfigMap) bool {
	return cm != nil && cm.Labels[LabelKey] == LabelValue
}

// Groups returns the rule groups of a rule ConfigMap, nil when it has none.
func Groups(cm *corev1.ConfigMap) ([]any, error) {
	raw := cm.Data[DataKey]
	if raw == "" {
		return nil, nil
	}
	var file struct {
		Groups []any `json:"groups"`
	}
	if err := yaml.Unmarshal([]byte(raw), &file); err != nil {
		return nil, fmt.Errorf("vmalertrules: parse %s/%s %s: %w", cm.Namespace, cm.Name, DataKey, err)
	}
	return file.Groups, nil
}

// Encode renders groups as a rule file.
func Encode(groups []any) (string, error) {
	if groups == nil {
		groups = []any{}
	}
	out, err := yaml.Marshal(map[string]any{"groups": groups})
	if err != nil {
		return "", fmt.Errorf("vmalertrules: encode: %w", err)
	}
	return string(out), nil
}

// AsPrometheusRule presents a rule ConfigMap as the PrometheusRule it stands in
// for: same name, namespace, labels and annotations, its groups as spec.groups.
// The collector stores alert rules from PrometheusRules, and the backend edits
// a rule by naming the object it came from, so reporting the ConfigMap in this
// shape needs no change on either side.
func AsPrometheusRule(cm *corev1.ConfigMap) (map[string]any, error) {
	groups, err := Groups(cm)
	if err != nil {
		return nil, err
	}
	if groups == nil {
		groups = []any{}
	}
	metadata := map[string]any{
		"name":      cm.Name,
		"namespace": cm.Namespace,
	}
	if len(cm.Labels) > 0 {
		labels := make(map[string]any, len(cm.Labels))
		for k, v := range cm.Labels {
			labels[k] = v
		}
		metadata["labels"] = labels
	}
	if len(cm.Annotations) > 0 {
		annotations := make(map[string]any, len(cm.Annotations))
		for k, v := range cm.Annotations {
			annotations[k] = v
		}
		metadata["annotations"] = annotations
	}
	return map[string]any{
		"apiVersion": "monitoring.coreos.com/v1",
		"kind":       "PrometheusRule",
		"metadata":   metadata,
		"spec":       map[string]any{"groups": groups},
	}, nil
}
