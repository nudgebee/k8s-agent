{{- /*
The default alert rule groups, as the `groups:` list of a rule file. Rendered
into the PrometheusRule (prometheus-alert-rule.yaml) for Prometheus, or into the
<release>.rules ConfigMap (vmalert.yaml) for vmalert, so both get the same rules,
except the log rule (see kubernetes-apps-logs below).
Called with (dict "root" $ "vmalert" <bool>).
*/ -}}
{{- define "nudgebee-agent.defaultRuleGroups" -}}
{{- $vmalert := .vmalert -}}
{{- with .root -}}
{{- /*
Exclusion lists come from .Values.alertmanager.defaultRuleExclusions and are
compiled into PromQL regexes here.

  namespaces  applies to every rule. On the HTTP rule it matches
              destination_workload_namespace; on the log rule it matches the
              /k8s/<namespace>/ segment of container_id. A "-<suffix>" variant
              is matched too, because PromQL !~ is fully anchored — a bare
              "nudgebee-agent" would NOT exclude "nudgebee-agent-dev".
  containers  applies to the log rule only, matched as a component name inside
              container_id. Bounded by [^a-z0-9] on both sides so "otel" does
              not also exclude "hotel-service".

alertmanager.extra_rule_exclusions appends install-specific terms to BOTH lists
without forking the defaults — e.g. environments running synthetic load or demo
apps that fail on purpose.

compact drops empty strings throughout: an empty alternation ("||" or a
trailing "|") matches EVERYTHING, which would silently disable the rules
cluster-wide.
*/ -}}
{{- $excl := (.Values.alertmanager.defaultRuleExclusions | default dict) -}}
{{- $extra := compact (.Values.alertmanager.extra_rule_exclusions | default list) -}}
{{- $nsAlt := join "|" (concat (compact ($excl.namespaces | default list)) $extra) -}}
{{- $ctrAlt := join "|" (concat (compact ($excl.containers | default list)) $extra) -}}
{{- $logMatchers := list `level=~"error|critical"` -}}
{{- if $nsAlt -}}
{{- $logMatchers = append $logMatchers (printf `container_id!~"/k8s(-cronjob)?/(%s)(-[^/]*)?/.*"` $nsAlt) -}}
{{- end -}}
{{- if $ctrAlt -}}
{{- $logMatchers = append $logMatchers (printf `container_id!~".*[^a-z0-9](%s)([^a-z0-9].*)?"` $ctrAlt) -}}
{{- end -}}
{{- $logSel := join ", " $logMatchers -}}
{{- $httpMatchers := list `destination_workload_name!="kubernetes"` -}}
{{- if $nsAlt -}}
{{- $httpMatchers = append $httpMatchers (printf `destination_workload_namespace!~"(%s)(-.*)?"` $nsAlt) -}}
{{- end -}}
{{- $httpSel := join ", " $httpMatchers -}}
{{- /*
keep_firing_for holds an alert firing through brief dips below threshold, so an
intermittently failing endpoint produces one steady alert instead of resolve/
re-fire churn (observed ~8 re-fires/hour on a single flaky endpoint without it).
OPT-IN via alertmanager.rule_keep_firing_for (default "": field omitted) —
Prometheus < 2.42 rejects rule files containing the field, so it must never be
emitted unless the install explicitly declares support. See values.yaml.
*/ -}}
{{- $keepFiringFor := .Values.alertmanager.rule_keep_firing_for -}}
- name: kubernetes-apps
  rules:
    - alert: KubeHpaMaxedOut
      expr: >-
        kube_horizontalpodautoscaler_status_current_replicas{job="kube-state-metrics"}
          ==
        kube_horizontalpodautoscaler_spec_max_replicas{job="kube-state-metrics"}
        > 1
      for: 15m
      labels:
        severity: warning
      annotations:
        description: >-
          HPA {{`{{ $labels.namespace }}`}}/{{`{{ $labels.horizontalpodautoscaler }}`}}
          has been running at max replicas for longer than 15 minutes.
        summary: HPA is running at max replicas
    # Fires when a pod has been in Terminating state for >30 minutes — that
    # is 60x the Kubernetes default terminationGracePeriodSeconds (30s), well
    # past any legitimate graceful termination. max_over_time smooths across
    # kube-state-metrics scrape gaps so the alert stays firing instead of
    # flapping on each missed scrape.
    #
    # Pods on an unreachable node are left out: they stay Terminating until
    # the node returns or is removed, and the node is the problem. Kubernetes
    # marks them with a DisruptionTarget condition, reason
    # DeletionByTaintManager (kube_pod_status_disruption_reason); NodeLost
    # (kube_pod_status_reason) is what it set before.
    - alert: KubePodStuckTerminating
      expr: |
        (time() - max_over_time(kube_pod_deletion_timestamp[20m])) > 1800
        unless on (namespace, pod)
        (
          max_over_time(kube_pod_status_reason{reason="NodeLost"}[20m]) == 1
          or
          max_over_time(kube_pod_status_disruption_reason{reason="DeletionByTaintManager"}[20m]) == 1
        )
      for: 15m
      labels:
        severity: warning
      annotations:
        summary: Pod stuck in terminating state
        description: "Pod {{`{{ $labels.namespace }}`}}/{{`{{ $labels.pod }}`}} blocked in Terminating state for over 30 minutes."
# Their own group, evaluated every 2m by vmalert: ClickHouse's Prometheus API
# reads every stored series of the metric for each evaluation, live or not (4s
# for 2M series), and the rules wait 10m before firing anyway.
- name: kubernetes-apps-http
{{- if $vmalert }}
  interval: 2m
{{- end }}
  rules:
    # Aggregated per destination workload, NOT per (container_id, method,
    # path) — request path is unbounded cardinality, so the per-path form
    # produced a separate alert per endpoint per replica.
    #
    # These two REPLACE the single ApplicationAPIFailures rule, which summed
    # 4xx and 5xx into one ratio at one threshold and one severity. Measured
    # on dev, the top firing workload was relay-server at a reported "53.7%
    # error rate" — 100% of which was 401. Zero 5xx. A server-down page for
    # an auth misconfiguration. The classes carry different meaning and
    # deserve different responses:
    #
    #   5xx  the callee is broken. Page. 5% threshold.
    #   4xx  callers are sending bad requests — auth, validation, wrong
    #        route. Real signal, but never a page: warning, 20% threshold.
    #        404 is dropped outright; scanners and probe traffic make it
    #        permanent background noise on any internet-facing workload.
    #
    # Both keep the 0.1 req/s activity floor so ratios don't blow up on
    # low-volume workloads. The floor filters the divisor, so the requests are
    # read once for both: every selector here reads the labels of all of the
    # metric's series.
    - alert: ApplicationServerErrors
      expr: |
        sum by (destination_workload_namespace, destination_workload_name) (
          rate(container_http_requests_total{ {{ $httpSel }}, status=~"5.." }[5m])
        )
        /
        (
          sum by (destination_workload_namespace, destination_workload_name) (
            rate(container_http_requests_total{ {{ $httpSel }} }[5m])
          ) > 0.1
        )
        > 0.05
      for: 10m
{{- with $keepFiringFor }}
      keep_firing_for: {{ . }}
{{- end }}
      annotations:
        summary: >-
          High 5xx rate for {{`{{ $labels.destination_workload_name }}`}}
          in {{`{{ $labels.destination_workload_namespace }}`}}
        description: >-
          HTTP 5xx rate exceeded 5% of total traffic.
          Namespace: {{`{{ $labels.destination_workload_namespace }}`}}
          Workload: {{`{{ $labels.destination_workload_name }}`}}
          Error rate: {{`{{ $value | humanizePercentage }}`}}
      labels:
        severity: critical
    - alert: ApplicationClientErrors
      expr: |
        sum by (destination_workload_namespace, destination_workload_name) (
          rate(container_http_requests_total{ {{ $httpSel }}, status=~"4..", status!="404" }[5m])
        )
        /
        (
          sum by (destination_workload_namespace, destination_workload_name) (
            rate(container_http_requests_total{ {{ $httpSel }} }[5m])
          ) > 0.1
        )
        > 0.2
      for: 10m
{{- with $keepFiringFor }}
      keep_firing_for: {{ . }}
{{- end }}
      annotations:
        summary: >-
          High 4xx rate for {{`{{ $labels.destination_workload_name }}`}}
          in {{`{{ $labels.destination_workload_namespace }}`}}
        description: >-
          HTTP 4xx rate (excluding 404) exceeded 20% of total traffic.
          Namespace: {{`{{ $labels.destination_workload_namespace }}`}}
          Workload: {{`{{ $labels.destination_workload_name }}`}}
          Error rate: {{`{{ $value | humanizePercentage }}`}}
      labels:
        severity: warning
{{- /* Left out for vmalert: through ClickHouse's Prometheus API, any query on
       container_log_messages_total reads every one of its series (container_id,
       pattern_hash and sample make them many: about 475k on a dev cluster), so
       it fails at vmalert's 300MB per-query cap whatever the range. Measured
       on ClickHouse 26.10.4; even a 5m count hit the cap. */}}
{{- if not $vmalert }}
# Its own group, evaluated every 2m rather than at the default interval: each
# evaluation reads 6h of log counts, which is the heaviest query here, and the
# rule waits 10m before firing anyway.
- name: kubernetes-apps-logs
  interval: 2m
  rules:
    # Aggregated per workload, NOT per raw series. container_log_messages_total
    # carries container_id, pattern_hash and sample, so an unaggregated rule
    # mints a separate alert for every replica AND every distinct log pattern.
    # app_id is the node-agent's workload identity (/k8s/<ns>/<workload>), so
    # summing by it collapses replicas and patterns into one alert per workload.
    #
    # Fires when the 5m error/critical count is >3x the workload's own 6h
    # average per 5m window (6h total / 72 windows), with a floor of 10 errors
    # in the 5m window so low-traffic containers can't blow the ratio up.
    #
    # The baseline is offset 5m so an ongoing spike can't inflate its own
    # baseline and silence a sustained incident. The baseline > 0 guard costs
    # a blind spot on brand-new workloads (no history yet) but is what stops
    # every cold-start error burst from firing on a +Inf ratio.
    - alert: HighErrorCriticalLogs
      expr: |
        (
          sum by (app_id) (increase(container_log_messages_total{ {{ $logSel }} }[5m]))
          /
          (
            sum by (app_id) (increase(container_log_messages_total{ {{ $logSel }} }[6h] offset 5m)) / 72
          )
          > 3
        )
        and
        sum by (app_id) (increase(container_log_messages_total{ {{ $logSel }} }[5m])) > 10
        and
        sum by (app_id) (increase(container_log_messages_total{ {{ $logSel }} }[6h] offset 5m)) > 0
      for: 10m
{{- with $keepFiringFor }}
      keep_firing_for: {{ . }}
{{- end }}
      annotations:
        summary: "Error log spike for {{`{{ $labels.app_id }}`}}"
        description: >-
          Error/critical log rate is {{`{{ printf "%.1f" $value }}`}}x higher
          than the 6h average. App: {{`{{ $labels.app_id }}`}}
      labels:
        severity: warning
{{- end }}
{{- end }}
{{- end }}
