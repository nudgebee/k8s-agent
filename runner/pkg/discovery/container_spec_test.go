package discovery

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

// containerSpecContractFile is the workload `config` nudgebee-enterprise tests
// its health-check recommendations against
// (api-server/services/recommendation/testdata/agent_workload_probes.json).
// Regenerate with UPDATE_CONTRACT=1 and copy the file there. The backend and the
// app read these keys by name, so a rename here silently blanks Pod Details and
// makes every workload look as if it has no probes.
const containerSpecContractFile = "testdata/container_spec_contract.json"

// Every place a container spec states a value inline. None may leave the agent.
var plantedSecrets = []string{"inline-pass", "exec-pass", "header-pass", "query-pass"}

func probedPodSpec() corev1.PodSpec {
	return corev1.PodSpec{Containers: []corev1.Container{
		{
			Name:  "api",
			Image: "api:1.2",
			Env: []corev1.EnvVar{
				{Name: "DB_PASSWORD", Value: "inline-pass"},
				{Name: "EMPTY"},
				{Name: "API_KEY", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "api-keys"}, Key: "token"}}},
				{Name: "LOG_LEVEL", ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "api-config"}, Key: "log-level"}}},
				{Name: "POD_IP", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "status.podIP"}}},
				{Name: "MEM_LIMIT", ValueFrom: &corev1.EnvVarSource{ResourceFieldRef: &corev1.ResourceFieldSelector{Resource: "limits.memory"}}},
			},
			EnvFrom: []corev1.EnvFromSource{
				{Prefix: "APP_", ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "app-config"}}},
				{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "app-secrets"}}},
			},
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m"), corev1.ResourceMemory: resource.MustParse("32Mi")},
				Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("64Mi")},
			},
			LivenessProbe: &corev1.Probe{
				ProbeHandler:   corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"sh", "-c", "mysqladmin ping -pexec-pass"}}},
				TimeoutSeconds: 1, PeriodSeconds: 10, SuccessThreshold: 1, FailureThreshold: 3,
				TerminationGracePeriodSeconds: ptr.To(int64(20)),
			},
			ReadinessProbe: &corev1.Probe{
				ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
					Path: "/ready?token=query-pass", Port: intstr.FromString("http"), Scheme: corev1.URISchemeHTTP,
					HTTPHeaders: []corev1.HTTPHeader{{Name: "Authorization", Value: "Basic header-pass"}},
				}},
				InitialDelaySeconds: 5, TimeoutSeconds: 2, PeriodSeconds: 5, SuccessThreshold: 1, FailureThreshold: 3,
			},
		},
		{Name: "sidecar", Image: "proxy:1"},
	}}
}

func deploymentWith(name string, spec corev1.PodSpec) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "shop"},
		Spec:       appsv1.DeploymentSpec{Replicas: ptr.To(int32(1)), Template: corev1.PodTemplateSpec{Spec: spec}},
	}
}

func workloadConfig(t *testing.T, spec corev1.PodSpec) map[string]any {
	t.Helper()
	item, ok := convertDeployment(deploymentWith("api", spec))
	return configOf(t, item, ok)
}

func TestContainerSpecContract(t *testing.T) {
	got, err := json.MarshalIndent(map[string]any{
		"with_probes": workloadConfig(t, probedPodSpec()),
		"without_probes": workloadConfig(t, corev1.PodSpec{
			Containers: []corev1.Container{{Name: "web", Image: "nginx:1.27"}}}),
		"no_template": workloadConfig(t, corev1.PodSpec{}),
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	if os.Getenv("UPDATE_CONTRACT") == "1" {
		if err := os.WriteFile(containerSpecContractFile, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(containerSpecContractFile)
	if err != nil {
		t.Fatalf("read %s (regenerate with UPDATE_CONTRACT=1): %v", containerSpecContractFile, err)
	}
	if string(got) != string(want) {
		t.Errorf("container spec drifted from %s.\ngot:\n%s\nwant:\n%s", containerSpecContractFile, got, want)
	}
}

// The workload and the pod send the same containers, and neither sends a value
// that can be a secret — from the object as Kubernetes returns it, and from the
// one the informer cache holds.
func TestContainerSpec_NoInlineSecretLeavesTheAgent(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "api-1", Namespace: "shop"}, Spec: probedPodSpec()}
	rolloutTemplate, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&corev1.PodTemplateSpec{Spec: probedPodSpec()})
	if err != nil {
		t.Fatal(err)
	}
	rollout := rolloutFixture("api", "shop")
	if err := unstructured.SetNestedMap(rollout.Object, rolloutTemplate, "spec", "template"); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		obj     any
		convert func(any) (any, bool)
	}{
		"pod":        {pod, convertPod},
		"deployment": {deploymentWith("api", probedPodSpec()), convertDeployment},
		"rollout":    {rollout, newRolloutConverter(nil)},
	} {
		t.Run(name, func(t *testing.T) {
			raw, ok := tc.convert(tc.obj)
			before, err := json.Marshal(configOf(t, raw, ok)["containers"])
			if err != nil {
				t.Fatal(err)
			}
			cached, err := discoveryTransform(tc.obj)
			if err != nil {
				t.Fatal(err)
			}
			item, ok := tc.convert(cached)
			after, err := json.Marshal(configOf(t, item, ok)["containers"])
			if err != nil {
				t.Fatal(err)
			}
			if string(before) != string(after) {
				t.Errorf("the transform changed what is sent:\n before %s\n after  %s", before, after)
			}
			for _, secret := range plantedSecrets {
				if strings.Contains(string(after), secret) {
					t.Errorf("%q left the agent: %s", secret, after)
				}
			}
			for _, name := range []string{"DB_PASSWORD", "EMPTY", "API_KEY", "liveness_probe", "readiness_probe", `"cpu":"50m"`} {
				if !strings.Contains(string(after), name) {
					t.Errorf("%s missing from %s", name, after)
				}
			}
		})
	}
}

func TestProbeDict_Handlers(t *testing.T) {
	for name, tc := range map[string]struct {
		handler corev1.ProbeHandler
		key     string
		want    string
	}{
		"http":           {corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromInt32(8080), Scheme: corev1.URISchemeHTTPS}}, "http_get", `{"path":"/healthz","port":"8080","scheme":"HTTPS"}`},
		"http to a host": {corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Host: "10.0.0.7", Path: "/", Port: intstr.FromInt32(80), Scheme: corev1.URISchemeHTTP}}, "http_get", `{"host":"10.0.0.7","path":"/","port":"80","scheme":"HTTP"}`},
		"tcp":            {corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(5432)}}, "tcp_socket", `{"port":"5432"}`},
		"tcp to a host":  {corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Host: "10.0.0.7", Port: intstr.FromInt32(5432)}}, "tcp_socket", `{"host":"10.0.0.7","port":"5432"}`},
		"grpc":           {corev1.ProbeHandler{GRPC: &corev1.GRPCAction{Port: 9000, Service: ptr.To("")}}, "grpc", `{"port":9000}`},
		"grpc a service": {corev1.ProbeHandler{GRPC: &corev1.GRPCAction{Port: 9000, Service: ptr.To("ready")}}, "grpc", `{"port":9000,"service":"ready"}`},
		"command":        {corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"true"}}}, "exec", `{}`},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := json.Marshal(probeDict(&corev1.Probe{ProbeHandler: tc.handler})[tc.key])
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Errorf("%s = %s; want %s", tc.key, got, tc.want)
			}
		})
	}
}

// A workloadRef Rollout has no template of its own, so nothing is known about
// its probes. Claiming otherwise would raise "not configured" for it.
func TestProbesReported_FalseWithoutATemplate(t *testing.T) {
	u := rolloutFixture("checkout", "shop")
	unstructured.RemoveNestedField(u.Object, "spec", "template")
	item, ok := newRolloutConverter(nil)(u)
	if got := configOf(t, item, ok)["probes_reported"]; got != false {
		t.Errorf("probes_reported = %v; want false", got)
	}
}

// Env and probes are kept in the cache only for objects that are sent with them.
func TestDiscoveryTransform_DropsEnvAndProbesNobodySends(t *testing.T) {
	tpl := corev1.PodTemplateSpec{Spec: probedPodSpec()}
	rs := func(replicas *int32) *appsv1.ReplicaSet {
		return &appsv1.ReplicaSet{Spec: appsv1.ReplicaSetSpec{Replicas: replicas, Template: *tpl.DeepCopy()}}
	}
	job := &batchv1.Job{Spec: batchv1.JobSpec{Template: *tpl.DeepCopy()}}
	cron := &batchv1.CronJob{Spec: batchv1.CronJobSpec{JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{Template: *tpl.DeepCopy()}}}}
	oldRS, unsetRS, liveRS := rs(ptr.To(int32(0))), rs(nil), rs(ptr.To(int32(2)))

	for name, tc := range map[string]struct {
		obj  any
		spec *corev1.PodSpec
		kept bool
	}{
		"job":                      {job, &job.Spec.Template.Spec, false},
		"cronjob":                  {cron, &cron.Spec.JobTemplate.Spec.Template.Spec, false},
		"old replicaset":           {oldRS, &oldRS.Spec.Template.Spec, false},
		"replicaset without count": {unsetRS, &unsetRS.Spec.Template.Spec, false},
		"live replicaset":          {liveRS, &liveRS.Spec.Template.Spec, true},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := discoveryTransform(tc.obj); err != nil {
				t.Fatal(err)
			}
			c := tc.spec.Containers[0]
			if kept := c.Env != nil && c.EnvFrom != nil && c.LivenessProbe != nil && c.ReadinessProbe != nil; kept != tc.kept {
				t.Errorf("env and probes kept = %v; want %v", kept, tc.kept)
			}
			if tc.kept && c.Env[0].Value != redactedValue {
				t.Errorf("cached env value = %q; want %q", c.Env[0].Value, redactedValue)
			}
		})
	}
}
