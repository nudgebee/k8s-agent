package discovery

import (
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// redactedValue stands in for anything a container spec states inline that can
// be a credential. It is the marker k8s-collector writes over inline env values
// (nudgebee-enterprise, app/utils/k8s_config_redaction.py), so a value redacted
// here and one redacted there read the same.
const redactedValue = "[redacted]"

// containerDicts is what discovery sends for the containers of a pod or of a
// workload's pod template. The backend stores it as meta.config.containers.
//
// A field the container does not set is left out, never sent as null: backends
// up to this change read the presence of liveness_probe as "configured".
//
// Nothing in it may carry a secret. The spec states four things inline that
// can: env values, and a probe's command, HTTP headers and URL query. Names and
// references (which Secret, which key) are sent; those values are not.
func containerDicts(containers []corev1.Container) []map[string]any {
	out := make([]map[string]any, 0, len(containers))
	for i := range containers {
		c := &containers[i]
		entry := map[string]any{
			"name":  c.Name,
			"image": c.Image,
		}
		// Resource requests/limits feed the right-sizing engine's "allocated"
		// baseline. Emit raw k8s quantity strings (e.g. "500m", "2Gi"), only
		// the keys that are set, to match the format the collector consumes.
		if res := resourceRequirementsDict(c.Resources); res != nil {
			entry["resources"] = res
		}
		if len(c.Env) > 0 {
			entry["env"] = envDicts(c.Env)
		}
		if len(c.EnvFrom) > 0 {
			entry["env_from"] = envFromDicts(c.EnvFrom)
		}
		if c.LivenessProbe != nil {
			entry["liveness_probe"] = probeDict(c.LivenessProbe)
		}
		if c.ReadinessProbe != nil {
			entry["readiness_probe"] = probeDict(c.ReadinessProbe)
		}
		out = append(out, entry)
	}
	return out
}

// envDicts lists each variable's name with either where its value comes from
// (value_from) or, for an inline value, redactedValue. An empty inline value is
// sent as it is.
func envDicts(env []corev1.EnvVar) []map[string]any {
	out := make([]map[string]any, 0, len(env))
	for i := range env {
		e := &env[i]
		entry := map[string]any{"name": e.Name}
		if e.ValueFrom != nil {
			entry["value_from"] = envSourceDict(e.ValueFrom)
		} else {
			entry["value"] = redactEnvValue(e.Value)
		}
		out = append(out, entry)
	}
	return out
}

func redactEnvValue(v string) string {
	if v == "" {
		return ""
	}
	return redactedValue
}

func envSourceDict(s *corev1.EnvVarSource) map[string]any {
	switch {
	case s.SecretKeyRef != nil:
		return map[string]any{"secret_key_ref": map[string]any{"name": s.SecretKeyRef.Name, "key": s.SecretKeyRef.Key}}
	case s.ConfigMapKeyRef != nil:
		return map[string]any{"config_map_key_ref": map[string]any{"name": s.ConfigMapKeyRef.Name, "key": s.ConfigMapKeyRef.Key}}
	case s.FieldRef != nil:
		return map[string]any{"field_ref": map[string]any{"field_path": s.FieldRef.FieldPath}}
	case s.ResourceFieldRef != nil:
		return map[string]any{"resource_field_ref": map[string]any{"resource": s.ResourceFieldRef.Resource}}
	case s.FileKeyRef != nil:
		return map[string]any{"file_key_ref": map[string]any{"path": s.FileKeyRef.Path, "key": s.FileKeyRef.Key}}
	}
	return map[string]any{}
}

func envFromDicts(sources []corev1.EnvFromSource) []map[string]any {
	out := make([]map[string]any, 0, len(sources))
	for i := range sources {
		s := &sources[i]
		entry := map[string]any{}
		if s.Prefix != "" {
			entry["prefix"] = s.Prefix
		}
		if s.ConfigMapRef != nil {
			entry["config_map_ref"] = map[string]any{"name": s.ConfigMapRef.Name}
		}
		if s.SecretRef != nil {
			entry["secret_ref"] = map[string]any{"name": s.SecretRef.Name}
		}
		out = append(out, entry)
	}
	return out
}

// probeDict sends a probe's timings and what it checks. A command is reported
// only as `exec: {}` and HTTP headers not at all, because both are common places
// for a password (`mysqladmin ping -psecret`, an Authorization header).
func probeDict(p *corev1.Probe) map[string]any {
	out := map[string]any{
		"initial_delay_seconds": p.InitialDelaySeconds,
		"timeout_seconds":       p.TimeoutSeconds,
		"period_seconds":        p.PeriodSeconds,
		"success_threshold":     p.SuccessThreshold,
		"failure_threshold":     p.FailureThreshold,
	}
	if p.TerminationGracePeriodSeconds != nil {
		out["termination_grace_period_seconds"] = *p.TerminationGracePeriodSeconds
	}
	switch {
	case p.HTTPGet != nil:
		http := map[string]any{
			"path":   redactQuery(p.HTTPGet.Path),
			"port":   p.HTTPGet.Port.String(),
			"scheme": string(p.HTTPGet.Scheme),
		}
		if p.HTTPGet.Host != "" {
			http["host"] = p.HTTPGet.Host
		}
		out["http_get"] = http
	case p.TCPSocket != nil:
		tcp := map[string]any{"port": p.TCPSocket.Port.String()}
		if p.TCPSocket.Host != "" {
			tcp["host"] = p.TCPSocket.Host
		}
		out["tcp_socket"] = tcp
	case p.GRPC != nil:
		grpc := map[string]any{"port": p.GRPC.Port}
		if p.GRPC.Service != nil && *p.GRPC.Service != "" {
			grpc["service"] = *p.GRPC.Service
		}
		out["grpc"] = grpc
	case p.Exec != nil:
		out["exec"] = map[string]any{}
	}
	return out
}

// redactQuery hides a probe path's query string, where a token can be.
func redactQuery(path string) string {
	if base, query, found := strings.Cut(path, "?"); found && query != "" {
		return base + "?" + redactedValue
	}
	return path
}
