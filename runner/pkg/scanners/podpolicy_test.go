package scanners

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// The node benchmark scan as the server sends it: hostPID and eleven read-only
// host paths, two of them with a trailing slash.
const nodeBenchmarkSpecJSON = `{
  "name_prefix": "kube-bench-scan",
  "image": "ghcr.io/nudgebee/kube-bench:v0.16.0-nb2",
  "args": ["--json"],
  "host_pid": true,
  "volumes": [
    {"name": "var-lib-etcd", "hostPath": {"path": "/var/lib/etcd"}},
    {"name": "var-lib-kubelet", "hostPath": {"path": "/var/lib/kubelet"}},
    {"name": "var-lib-kube-scheduler", "hostPath": {"path": "/var/lib/kube-scheduler"}},
    {"name": "var-lib-kube-controller-manager", "hostPath": {"path": "/var/lib/kube-controller-manager"}},
    {"name": "etc-systemd", "hostPath": {"path": "/etc/systemd"}},
    {"name": "lib-systemd", "hostPath": {"path": "/lib/systemd"}},
    {"name": "srv-kubernetes", "hostPath": {"path": "/srv/kubernetes"}},
    {"name": "etc-kubernetes", "hostPath": {"path": "/etc/kubernetes"}},
    {"name": "usr-bin", "hostPath": {"path": "/usr/local/mount-from-host/bin"}},
    {"name": "etc-cni-netd", "hostPath": {"path": "/etc/cni/net.d/"}},
    {"name": "opt-cni-bin", "hostPath": {"path": "/opt/cni/bin/"}}
  ],
  "volume_mounts": [
    {"name": "var-lib-etcd", "mountPath": "/var/lib/etcd", "readOnly": true},
    {"name": "var-lib-kubelet", "mountPath": "/var/lib/kubelet", "readOnly": true},
    {"name": "var-lib-kube-scheduler", "mountPath": "/var/lib/kube-scheduler", "readOnly": true},
    {"name": "var-lib-kube-controller-manager", "mountPath": "/var/lib/kube-controller-manager", "readOnly": true},
    {"name": "etc-systemd", "mountPath": "/etc/systemd", "readOnly": true},
    {"name": "lib-systemd", "mountPath": "/lib/systemd", "readOnly": true},
    {"name": "srv-kubernetes", "mountPath": "/srv/kubernetes", "readOnly": true},
    {"name": "etc-kubernetes", "mountPath": "/etc/kubernetes", "readOnly": true},
    {"name": "usr-bin", "mountPath": "/usr/local/mount-from-host/bin", "readOnly": true},
    {"name": "etc-cni-netd", "mountPath": "/etc/cni/net.d/", "readOnly": true},
    {"name": "opt-cni-bin", "mountPath": "/opt/cni/bin/", "readOnly": true}
  ]
}`

// The image scan as the server sends it: the target image as root, pinned to a
// node, an init container staging the scanner binary, emptyDir volumes only.
const imageScanSpecJSON = `{
  "name_prefix": "trivy-image-scan",
  "image": "registry.example.com/app:v1",
  "image_pull_policy": "IfNotPresent",
  "node_name": "node-7",
  "command": ["/var/scan/trivy"],
  "args": ["rootfs", "--scanners", "vuln", "/"],
  "run_as_user": 0,
  "no_api_access": true,
  "init_containers": [{
    "name": "trivy-get-binary",
    "image": "ghcr.io/example/trivy:0.58.0",
    "imagePullPolicy": "IfNotPresent",
    "command": ["sh", "-c", "cp -v /usr/local/bin/trivy /var/scan/trivy"],
    "env": [{"name": "TRIVY_SKIP_VERSION_CHECK", "value": "true"}],
    "volumeMounts": [
      {"name": "scan-volume", "mountPath": "/var/scan"},
      {"name": "tmp-volume", "mountPath": "/tmp"}
    ]
  }],
  "volumes": [
    {"name": "scan-volume", "emptyDir": {}},
    {"name": "tmp-volume", "emptyDir": {}}
  ],
  "volume_mounts": [
    {"name": "scan-volume", "mountPath": "/var/scan"},
    {"name": "tmp-volume", "mountPath": "/tmp"}
  ]
}`

func specFromJSON(t *testing.T, raw string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestScheduleJob_AcceptsTheScansTheServerSends(t *testing.T) {
	for name, raw := range map[string]string{
		"node benchmark": nodeBenchmarkSpecJSON,
		"image scan":     imageScanSpecJSON,
		"no node access": `{"name_prefix": "popeye-scan", "image": "derailed/popeye:v0.21.5"}`,
	} {
		t.Run(name, func(t *testing.T) {
			r := NewRunner(fake.NewClientset(), "default", "scanner-sa")
			out, err := r.handleScheduleJob(context.Background(), map[string]any{"spec": specFromJSON(t, raw)})
			if err != nil {
				t.Fatalf("refused: %v", err)
			}
			if out.(map[string]any)["success"] != true {
				t.Fatalf("not scheduled: %+v", out)
			}
		})
	}
}

func TestScheduleJob_RefusesNodeAccessItDoesNotNeed(t *testing.T) {
	cases := []struct {
		name string
		base string
		edit func(spec map[string]any)
		want string
	}{
		{"privileged", imageScanSpecJSON, func(s map[string]any) { s["privileged"] = true }, "privileged"},
		{"host network", nodeBenchmarkSpecJSON, func(s map[string]any) { s["host_network"] = true }, "host_network"},
		{"host root", nodeBenchmarkSpecJSON, func(s map[string]any) {
			s["volumes"] = append(s["volumes"].([]any), map[string]any{"name": "root", "hostPath": map[string]any{"path": "/"}})
			s["volume_mounts"] = append(s["volume_mounts"].([]any), map[string]any{"name": "root", "mountPath": "/host", "readOnly": true})
		}, `hostPath "/"`},
		{"listed path climbed out of", nodeBenchmarkSpecJSON, func(s map[string]any) {
			s["volumes"].([]any)[0].(map[string]any)["hostPath"] = map[string]any{"path": "/var/lib/etcd/../../.."}
		}, "is not allowed"},
		{"dot-dot that cleans to a listed path", nodeBenchmarkSpecJSON, func(s map[string]any) {
			s["volumes"].([]any)[7].(map[string]any)["hostPath"] = map[string]any{"path": "/etc/kubernetes/link/.."}
		}, "is not allowed"},
		{"host path type that creates", nodeBenchmarkSpecJSON, func(s map[string]any) {
			s["volumes"].([]any)[10].(map[string]any)["hostPath"] = map[string]any{"path": "/opt/cni/bin/", "type": "DirectoryOrCreate"}
		}, "type"},
		{"host path type socket", nodeBenchmarkSpecJSON, func(s map[string]any) {
			s["volumes"].([]any)[10].(map[string]any)["hostPath"] = map[string]any{"path": "/opt/cni/bin/", "type": "Socket"}
		}, "type"},
		{"host_pid with the allowed image and an init container", nodeBenchmarkSpecJSON, func(s map[string]any) {
			delete(s, "volumes")
			delete(s, "volume_mounts")
			s["init_containers"] = []any{map[string]any{"name": "init", "image": "busybox:1"}}
		}, "init_containers are not allowed"},
		{"relative host path", nodeBenchmarkSpecJSON, func(s map[string]any) {
			s["volumes"].([]any)[7].(map[string]any)["hostPath"] = map[string]any{"path": "etc/kubernetes"}
		}, "is not allowed"},
		{"host mount propagation", nodeBenchmarkSpecJSON, func(s map[string]any) {
			s["volume_mounts"].([]any)[1].(map[string]any)["mountPropagation"] = "HostToContainer"
		}, "mountPropagation"},
		{"writable host mount", nodeBenchmarkSpecJSON, func(s map[string]any) {
			s["volume_mounts"].([]any)[1].(map[string]any)["readOnly"] = false
		}, "readOnly"},
		{"init container on a node-access pod", nodeBenchmarkSpecJSON, func(s map[string]any) {
			s["init_containers"] = []any{map[string]any{
				"name": "init", "image": "busybox:1",
				"volumeMounts": []any{map[string]any{"name": "etc-kubernetes", "mountPath": "/k"}},
			}}
		}, "init_containers are not allowed"},
		{"node access with another image", nodeBenchmarkSpecJSON, func(s map[string]any) {
			s["image"] = "registry.example.com/tools:1"
		}, "may not run with host_pid"},
		{"node access with a lookalike repository", nodeBenchmarkSpecJSON, func(s map[string]any) {
			s["image"] = "ghcr.io/nudgebee/kube-bench-extra:1"
		}, "may not run with host_pid"},
		{"host_pid alone with another image", imageScanSpecJSON, func(s map[string]any) {
			s["host_pid"] = true
		}, "may not run with host_pid"},
		{"one host path with another image", imageScanSpecJSON, func(s map[string]any) {
			delete(s, "init_containers")
			s["volumes"] = append(s["volumes"].([]any), map[string]any{"name": "k", "hostPath": map[string]any{"path": "/etc/kubernetes"}})
			s["volume_mounts"] = append(s["volume_mounts"].([]any), map[string]any{"name": "k", "mountPath": "/k", "readOnly": true})
		}, "may not run with host_pid"},
		{"secret volume", imageScanSpecJSON, func(s map[string]any) {
			s["volumes"] = append(s["volumes"].([]any), map[string]any{"name": "s", "secret": map[string]any{"secretName": "agent-token"}})
		}, "only emptyDir"},
		{"emptyDir and hostPath on one volume", imageScanSpecJSON, func(s map[string]any) {
			s["volumes"].([]any)[0].(map[string]any)["hostPath"] = map[string]any{"path": "/etc/kubernetes"}
		}, "both"},
		{"privileged init container", imageScanSpecJSON, func(s map[string]any) {
			initContainer(s)["securityContext"] = map[string]any{"privileged": true}
		}, "privileged"},
		{"init container escalation", imageScanSpecJSON, func(s map[string]any) {
			initContainer(s)["securityContext"] = map[string]any{"allowPrivilegeEscalation": true}
		}, "allowPrivilegeEscalation"},
		{"init container capabilities", imageScanSpecJSON, func(s map[string]any) {
			initContainer(s)["securityContext"] = map[string]any{"capabilities": map[string]any{"add": []any{"SYS_ADMIN"}}}
		}, "capabilities.add"},
		{"init container SELinux type", imageScanSpecJSON, func(s map[string]any) {
			initContainer(s)["securityContext"] = map[string]any{"seLinuxOptions": map[string]any{"type": "spc_t"}}
		}, "securityContext"},
		{"init container host port", imageScanSpecJSON, func(s map[string]any) {
			initContainer(s)["ports"] = []any{map[string]any{"containerPort": 80, "hostPort": 80}}
		}, "hostPort"},
		{"init container reads a Secret", imageScanSpecJSON, func(s map[string]any) {
			initContainer(s)["env"] = []any{map[string]any{"name": "T", "valueFrom": map[string]any{
				"secretKeyRef": map[string]any{"name": "agent-token", "key": "token"}}}}
		}, "valueFrom"},
		{"init container envFrom", imageScanSpecJSON, func(s map[string]any) {
			initContainer(s)["envFrom"] = []any{map[string]any{"secretRef": map[string]any{"name": "agent-token"}}}
		}, "envFrom"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cs := fake.NewClientset()
			r := NewRunner(cs, "default", "scanner-sa")
			spec := specFromJSON(t, tc.base)
			tc.edit(spec)
			_, err := r.handleScheduleJob(context.Background(), map[string]any{"spec": spec})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v; want a refusal containing %q", err, tc.want)
			}
			jobs, _ := cs.BatchV1().Jobs("default").List(context.Background(), metav1.ListOptions{})
			if len(jobs.Items) != 0 {
				t.Errorf("refused spec still created %d Job(s)", len(jobs.Items))
			}
		})
	}
}

func TestScheduleJob_AllowsHarmlessInitContainerSecurityContext(t *testing.T) {
	spec := specFromJSON(t, imageScanSpecJSON)
	initContainer(spec)["securityContext"] = map[string]any{
		"runAsUser":                0,
		"runAsNonRoot":             false,
		"readOnlyRootFilesystem":   true,
		"allowPrivilegeEscalation": false,
		"capabilities":             map[string]any{"drop": []any{"ALL"}},
	}
	r := NewRunner(fake.NewClientset(), "default", "scanner-sa")
	if _, err := r.handleScheduleJob(context.Background(), map[string]any{"spec": spec}); err != nil {
		t.Fatalf("refused: %v", err)
	}
}

func initContainer(spec map[string]any) map[string]any {
	return spec["init_containers"].([]any)[0].(map[string]any)
}

func TestBuildJob_HostPathMountsAreRecursivelyReadOnly(t *testing.T) {
	var spec JobSpec
	if err := json.Unmarshal([]byte(nodeBenchmarkSpecJSON), &spec); err != nil {
		t.Fatal(err)
	}
	spec.Volumes = append(spec.Volumes, corev1.Volume{Name: "scratch", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
	spec.VolumeMounts = append(spec.VolumeMounts, corev1.VolumeMount{Name: "scratch", MountPath: "/scratch"})
	spec.InitContainers = []corev1.Container{{Name: "init", Image: "busybox:1", VolumeMounts: []corev1.VolumeMount{
		{Name: "etc-kubernetes", MountPath: "/k", ReadOnly: true},
	}}}
	job := NewRunner(fake.NewClientset(), "ns", "sa").BuildJob(spec, "kb-1", "u")
	ps := job.Spec.Template.Spec
	mounts := append(append([]corev1.VolumeMount{}, ps.Containers[0].VolumeMounts...), ps.InitContainers[0].VolumeMounts...)
	for _, m := range mounts {
		rro := m.RecursiveReadOnly != nil && *m.RecursiveReadOnly == corev1.RecursiveReadOnlyIfPossible
		if want := m.Name != "scratch"; rro != want {
			t.Errorf("mount %q: recursive read-only = %v, want %v", m.Name, rro, want)
		}
	}
	if spec.VolumeMounts[0].RecursiveReadOnly != nil || spec.InitContainers[0].VolumeMounts[0].RecursiveReadOnly != nil {
		t.Error("BuildJob changed the caller's JobSpec")
	}
}

func TestValidatePodSettings_NodeAccessImages(t *testing.T) {
	var spec JobSpec
	if err := json.Unmarshal([]byte(nodeBenchmarkSpecJSON), &spec); err != nil {
		t.Fatal(err)
	}
	mirror := map[string]struct{}{"mirror.example.com:5000/sec/kube-bench": {}}
	for image, allowed := range map[string]map[string]struct{}{
		"ghcr.io/nudgebee/kube-bench":                    DefaultNodeAccessImages,
		"ghcr.io/nudgebee/kube-bench@sha256:0123abcd":    DefaultNodeAccessImages,
		"ghcr.io/nudgebee/kube-bench:v1@sha256:0123abcd": DefaultNodeAccessImages,
		"mirror.example.com:5000/sec/kube-bench:v0.16.0": mirror,
		"mirror.example.com:5000/sec/kube-bench":         {"mirror.example.com:5000/sec/kube-bench:pinned-tag": {}},
		"Mirror.Example.com:5000/sec/kube-bench:v1":      {"mirror.example.com:5000/sec/kube-bench/": {}},
	} {
		spec.Image = image
		if err := validatePodSettings(spec, allowed); err != nil {
			t.Errorf("%s: refused: %v", image, err)
		}
	}
	for image, allowed := range map[string]map[string]struct{}{
		"ghcr.io/nudgebee/kube-bench:v1":               nil, // SCANNER_NODE_ACCESS_IMAGES set empty
		"mirror.example.com:5000/sec/kube-bench":       DefaultNodeAccessImages,
		"ghcr.io/nudgebee/kube-bench:v1@x":             mirror,
		"":                                             {"": {}},
		"mirror.example.com:5000/sec":                  mirror,
		"mirror.example.com:5000/sec/kube-bench/extra": mirror,
	} {
		spec.Image = image
		if err := validatePodSettings(spec, allowed); err == nil {
			t.Errorf("%q with %v: accepted, want refusal", image, allowed)
		}
	}
}

func TestBuildJob_NodeAccessDropsCapabilities(t *testing.T) {
	r := NewRunner(fake.NewClientset(), "ns", "sa")
	var bench, image JobSpec
	if err := json.Unmarshal([]byte(nodeBenchmarkSpecJSON), &bench); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(imageScanSpecJSON), &image); err != nil {
		t.Fatal(err)
	}
	sc := r.BuildJob(bench, "kb-1", "u").Spec.Template.Spec.Containers[0].SecurityContext
	if sc == nil || sc.Capabilities == nil ||
		!reflect.DeepEqual(sc.Capabilities.Drop, []corev1.Capability{"ALL"}) ||
		!reflect.DeepEqual(sc.Capabilities.Add, []corev1.Capability{"DAC_OVERRIDE"}) ||
		sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation {
		t.Errorf("node benchmark securityContext = %+v; want drop ALL, add DAC_OVERRIDE only, no escalation", sc)
	}
	sc = r.BuildJob(image, "img-1", "u").Spec.Template.Spec.Containers[0].SecurityContext
	if sc == nil || sc.Capabilities != nil || sc.RunAsUser == nil || *sc.RunAsUser != 0 {
		t.Errorf("image scan securityContext = %+v; want runAsUser 0 and default capabilities", sc)
	}
}

func TestValidatePodSettings_HostPathDirectoryTypeAllowed(t *testing.T) {
	var spec JobSpec
	if err := json.Unmarshal([]byte(nodeBenchmarkSpecJSON), &spec); err != nil {
		t.Fatal(err)
	}
	dir := corev1.HostPathDirectory
	spec.Volumes[0].HostPath.Type = &dir
	if err := validatePodSettings(spec, DefaultNodeAccessImages); err != nil {
		t.Fatalf("refused: %v", err)
	}
}
