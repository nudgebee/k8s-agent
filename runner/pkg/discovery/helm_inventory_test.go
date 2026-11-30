package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const inventorySentinel = "SENTINEL-SECRET-VALUE-9f2c"

const inventoryManifest = `---
apiVersion: v1
kind: Secret
metadata:
  name: app-creds
stringData:
  password: ` + inventorySentinel + `
---
apiVersion: apps/v1
kind: Deployment
spec:
  template:
    spec:
      initContainers:
        - image: docker.io/library/busybox:1.36
      containers:
        - image: ghcr.io/example/app:2.1.0
          env:
            - name: TOKEN
              value: ` + inventorySentinel + `
---
apiVersion: example.com/v1
kind: Foo
spec:
  containers:
    - image: not-a-pod
`

func detailedSecret(t *testing.T, rev int, withVersionLabel bool) *corev1.Secret {
	t.Helper()
	blob := encodeHelmRelease(t, map[string]any{
		"name": "app", "namespace": "prod", "version": rev,
		"info": map[string]any{"status": "deployed", "last_deployed": ""},
		"chart": map[string]any{"metadata": map[string]any{
			"name": "app", "version": fmt.Sprintf("2.%d.0", rev), "appVersion": "2.1", "kubeVersion": ">=1.25.0-0",
			"home":       "https://user:" + inventorySentinel + "@charts.example.com/app?token=" + inventorySentinel,
			"sources":    []string{"https://github.com/example/app#readme"},
			"deprecated": true,
			"annotations": map[string]string{
				"artifacthub.io/images":           "- image: ghcr.io/example/app:2.1.0",
				"org.opencontainers.image.source": "https://t:" + inventorySentinel + "@github.com/example/app",
				"artifacthub.io/changes":          "- fixed " + inventorySentinel,
				"internal/owner":                  inventorySentinel,
			},
			"dependencies": []map[string]any{
				{"name": "redis", "version": "17.x", "repository": "oci://registry-1.docker.io/bitnamicharts"},
				{"name": "lib", "repository": "ci:" + inventorySentinel + "@charts.example.com/private?key=" + inventorySentinel},
			},
		}},
		"config":   map[string]any{"password": inventorySentinel},
		"manifest": inventoryManifest,
	})
	labels := map[string]string{"owner": "helm", "name": "app"}
	if withVersionLabel {
		labels["version"] = fmt.Sprint(rev)
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("sh.helm.release.v1.app.v%d", rev), Namespace: "prod", Labels: labels},
		Type:       "helm.sh/release.v1",
		Data:       map[string][]byte{"release": blob},
	}
}

func TestListHelmReleases_DetailsWithoutSecrets(t *testing.T) {
	cs := fake.NewSimpleClientset(detailedSecret(t, 3, true), detailedSecret(t, 7, true), detailedSecret(t, 5, false))
	got, err := ListHelmReleases(context.Background(), cs, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d releases, want 1", len(got))
	}
	m := got[0]
	if m.Revision != 7 || m.ChartVersion != "2.7.0" || !m.Deprecated || m.Source != "secrets" {
		t.Errorf("latest revision = %+v", m)
	}
	if m.Home != "https://charts.example.com/app" || !reflect.DeepEqual(m.Sources, []string{"https://github.com/example/app"}) {
		t.Errorf("home/sources = %q %q", m.Home, m.Sources)
	}
	wantDeps := []HelmDependency{
		{Name: "redis", Version: "17.x", Repository: "oci://registry-1.docker.io/bitnamicharts"},
		{Name: "lib", Repository: "charts.example.com/private"},
	}
	if !reflect.DeepEqual(m.Dependencies, wantDeps) {
		t.Errorf("dependencies = %+v", m.Dependencies)
	}
	wantAnn := map[string]string{"artifacthub.io/images": "- image: ghcr.io/example/app:2.1.0", "org.opencontainers.image.source": "https://github.com/example/app"}
	if !reflect.DeepEqual(m.Annotations, wantAnn) {
		t.Errorf("annotations = %v", m.Annotations)
	}
	if !reflect.DeepEqual(m.Images, []string{"docker.io/library/busybox:1.36", "ghcr.io/example/app:2.1.0"}) {
		t.Errorf("images = %v (a custom resource's containers must not count)", m.Images)
	}
	b, _ := json.Marshal(got)
	if strings.Contains(string(b), inventorySentinel) {
		t.Errorf("values, manifest, Secret data, URL credentials or free-text annotations leaked: %s", b)
	}
}

func helmLabelled(name, ns, release, chart string) metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Name: name, Namespace: ns,
		Labels:      map[string]string{chartLabel: chart},
		Annotations: map[string]string{releaseNameAnnotation: release, releaseNamespaceAnnotation: ns},
	}
}

func TestListHelmReleasesFromLabels(t *testing.T) {
	redis := helmLabelled("redis", "data", "redis", "redis-17.11.8")
	redis.Labels[appVersionLabel] = "7.0.12"
	redis.Labels[instanceLabel] = "redis"
	cs := fake.NewSimpleClientset(
		&appsv1.StatefulSet{ObjectMeta: redis, Spec: appsv1.StatefulSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Image: "docker.io/bitnami/redis:7.0.12"}}}}}},
		&appsv1.Deployment{ObjectMeta: helmLabelled("api", "platform", "platform", "api-1.2.0")},
		&batchv1.CronJob{ObjectMeta: helmLabelled("worker", "platform", "platform", "worker-1.2.0")},
		&batchv1.Job{ObjectMeta: helmLabelled("migrate", "platform", "migrations", "migrations-0.1"), Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Image: "ghcr.io/example/migrations:0.1"}}}}}},
	)
	got, err := ListHelmReleasesFromLabels(context.Background(), cs, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("got %+v", got)
	}
	r, mig, umb := got[0], got[1], got[2] // data/redis, platform/migrations, platform/platform
	if r.ChartName != "redis" || r.ChartVersion != "17.11.8" || r.AppVersionLabel != "7.0.12" || r.InstanceLabel != "redis" || r.Source != "labels" || r.Status != "unknown" {
		t.Errorf("redis = %+v", r)
	}
	if mig.ChartName != "migrations" || mig.ChartVersion != "0.1" || !reflect.DeepEqual(mig.Images, []string{"ghcr.io/example/migrations:0.1"}) {
		t.Errorf("job-only release = %+v", mig)
	}
	if umb.ChartName != "" || !reflect.DeepEqual(umb.ChartsSeen, []string{"api-1.2.0", "worker-1.2.0"}) {
		t.Errorf("umbrella must not guess a parent: %+v", umb)
	}
}

func TestListHelmReleasesFromLabels_NothingListable(t *testing.T) {
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("list", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{}, "", errors.New("rbac"))
	})
	if _, err := ListHelmReleasesFromLabels(context.Background(), cs, ""); err == nil {
		t.Fatal("want an error when no kind can be listed")
	}
}

func TestCleanURL(t *testing.T) {
	for in, want := range map[string]string{
		"":                                       "",
		"https://u:p@charts.example.com/x?t=1#f": "https://charts.example.com/x",
		"oci://u:p@registry.example.com/charts":  "oci://registry.example.com/charts",
		"user:pass@host/x":                       "host/x",
		"https://user:pa#ss@host/x":              "https://host/x",
		"https://user:pa?ss@host/x?y=1":          "https://host/x",
		"file://../sub":                          "file://../sub",
		"@stable":                                "@stable",
		"alias:stable?x=1":                       "alias:stable",
		"https://u:pa/ss@h.example.com/x":        "https://h.example.com/x",
		"@u:p@h.example.com":                     "h.example.com",
		"https://u:p@h:8443/x?a=1#f":             "https://h:8443/x",
	} {
		if got := cleanURL(in); got != want {
			t.Errorf("cleanURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSplitChartLabel(t *testing.T) {
	for in, want := range map[string][2]string{
		"redis-17.11.8":                {"redis", "17.11.8"},
		"kube-prometheus-stack-68.4.4": {"kube-prometheus-stack", "68.4.4"},
		"nudgebee-agent-0.1.33-rc-11":  {"nudgebee-agent", "0.1.33-rc-11"},
		"cert-manager-v1.13.1":         {"cert-manager", "v1.13.1"},
		"docs-0.1":                     {"docs", "0.1"},
		"app-1.0.0_build.1":            {"app", "1.0.0+build.1"},
	} {
		n, v, ok := splitChartLabel(in)
		if !ok || n != want[0] || v != want[1] {
			t.Errorf("splitChartLabel(%q) = %q %q %v, want %v", in, n, v, ok, want)
		}
	}
	if _, _, ok := splitChartLabel("foo-2-bar"); ok {
		t.Error("foo-2-bar has no version")
	}
}

func TestListHelmReleases_FallsBackToOlderRevisionWhenNewestDoesNotDecode(t *testing.T) {
	broken := detailedSecret(t, 9, true)
	broken.Data["release"] = []byte("not a release blob")
	cs := fake.NewSimpleClientset(detailedSecret(t, 3, true), detailedSecret(t, 7, true), broken)
	got, err := ListHelmReleases(context.Background(), cs, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Revision != 7 {
		t.Fatalf("got %+v; want revision 7 when revision 9 cannot be decoded", got)
	}
}

func TestTruncateUTF8(t *testing.T) {
	s := strings.Repeat("é", 10) // 2 bytes each
	if got := truncateUTF8(s, 5); got != "éé" {
		t.Errorf("truncateUTF8 = %q, want two whole characters", got)
	}
	if got := truncateUTF8("abc", 10); got != "abc" {
		t.Errorf("short string changed: %q", got)
	}
}

func TestPodImagesIncludesEveryContainerKind(t *testing.T) {
	spec := corev1.PodSpec{
		InitContainers:      []corev1.Container{{Image: "init:1"}},
		Containers:          []corev1.Container{{Image: "app:1"}},
		EphemeralContainers: []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Image: "debug:1"}}},
	}
	if got := podImages(spec); !reflect.DeepEqual(got, []string{"init:1", "app:1", "debug:1"}) {
		t.Errorf("podImages = %v", got)
	}
}
