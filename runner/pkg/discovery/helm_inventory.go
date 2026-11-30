package discovery

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/yaml"
)

// Caps keep one release's entry small however large its chart is; a capped
// list reports its original length in the matching *_total field.
const (
	maxReleaseImages     = 50
	maxReleaseSources    = 10
	maxReleaseDeps       = 50
	maxReleaseChartsSeen = 20

	chartLabel                 = "helm.sh/chart"
	legacyChartLabel           = "chart"
	appVersionLabel            = "app.kubernetes.io/version"
	instanceLabel              = "app.kubernetes.io/instance"
	releaseNameAnnotation      = "meta.helm.sh/release-name"
	releaseNamespaceAnnotation = "meta.helm.sh/release-namespace"
	labelListPageSize          = 500
)

// helmChartAnnotations returns the few Chart.yaml annotations that identify a
// chart's images, security fixes, prerelease state and source repository.
// Free-text annotations (change logs, links) are dropped.
func helmChartAnnotations(in map[string]string) map[string]string {
	out := map[string]string{}
	for _, k := range []string{"artifacthub.io/images", "artifacthub.io/containsSecurityUpdates", "artifacthub.io/prerelease"} {
		if v, ok := in[k]; ok {
			out[k] = truncateUTF8(v, 8192)
		}
	}
	if v := cleanURL(in["org.opencontainers.image.source"]); v != "" {
		out["org.opencontainers.image.source"] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// cleanURL removes credentials, query and fragment from a URL-like value.
// It works on the text rather than url.Parse, so it also cleans values
// url.Parse rejects (a "#" or "?" inside a password) or misreads (schemeless
// "user:pass@host/x"): everything up to the last "@" of the authority goes
// first, then anything from the first "?" or "#". Repository aliases
// ("@stable", "alias:stable") keep their form.
func cleanURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "@") && !strings.Contains(raw[1:], "@") {
		return cutQueryFragment(raw)
	}
	scheme, rest := "", raw
	if i := strings.Index(raw, "://"); i >= 0 {
		scheme, rest = raw[:i+3], raw[i+3:]
	}
	authority, path := rest, ""
	if i := strings.Index(rest, "/"); i >= 0 {
		authority, path = rest[:i], rest[i:]
	}
	if at := strings.LastIndex(authority, "@"); at >= 0 {
		authority = authority[at+1:]
	} else if at := strings.LastIndex(rest, "@"); at > 0 && strings.Contains(rest[:at], ":") {
		// A "/" (invalid but seen) inside a password ends the authority above
		// before the "@": treat everything up to the last "@" as credentials.
		// A port before a path that holds "@" is misread the same way; that
		// loses the host but never leaks anything.
		return cutQueryFragment(scheme + rest[at+1:])
	}
	return cutQueryFragment(scheme + authority + path)
}

// truncateUTF8 cuts s to at most n bytes without splitting a character.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func cutQueryFragment(s string) string {
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		return s[:i]
	}
	return s
}

// capped returns at most n items and, when it cut the list, the original
// length (0 otherwise, so the total field is omitted).
func capped(items []string, n int) ([]string, int) {
	if len(items) <= n {
		return items, 0
	}
	return items[:n], len(items)
}

// imagesFromManifest returns the container images in the pod specs of a
// rendered Helm manifest, deduplicated and sorted.
func imagesFromManifest(manifest string) []string {
	if strings.TrimSpace(manifest) == "" {
		return nil
	}
	set := map[string]bool{}
	rd := k8syaml.NewYAMLReader(bufio.NewReader(strings.NewReader(manifest)))
	for {
		doc, err := rd.Read()
		if errors.Is(err, io.EOF) || err != nil {
			break
		}
		var obj map[string]any
		if err := yaml.Unmarshal(doc, &obj); err != nil || obj == nil {
			continue
		}
		collectImages(obj, set)
	}
	return sortedKeys(set)
}

// collectImages records images from the pod spec of a workload object: a
// Pod's spec, spec.template.spec (Deployment, StatefulSet, DaemonSet,
// ReplicaSet, Job and look-alikes) or spec.jobTemplate.spec.template.spec
// (CronJob). A List is walked item by item; other objects, such as custom
// resources with their own "containers" field, are ignored.
func collectImages(obj map[string]any, set map[string]bool) {
	if items, ok := obj["items"].([]any); ok && strings.HasSuffix(asString(obj["kind"]), "List") {
		for _, it := range items {
			if m, ok := it.(map[string]any); ok {
				collectImages(m, set)
			}
		}
		return
	}
	var spec map[string]any
	if asString(obj["kind"]) == "Pod" {
		spec = mapPath(obj, "spec")
	} else if s := mapPath(obj, "spec", "template", "spec"); s != nil {
		spec = s
	} else {
		spec = mapPath(obj, "spec", "jobTemplate", "spec", "template", "spec")
	}
	if spec == nil {
		return
	}
	for _, key := range []string{"initContainers", "containers", "ephemeralContainers"} {
		list, _ := spec[key].([]any)
		for _, c := range list {
			if cm, ok := c.(map[string]any); ok {
				if img := asString(cm["image"]); img != "" {
					set[img] = true
				}
			}
		}
	}
}

func mapPath(m map[string]any, keys ...string) map[string]any {
	cur := m
	for _, k := range keys {
		next, ok := cur[k].(map[string]any)
		if !ok {
			return nil
		}
		cur = next
	}
	return cur
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func sortedKeys(set map[string]bool) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// labelledObject is one object carrying a Helm chart label.
type labelledObject struct {
	Namespace   string
	Labels      map[string]string
	Annotations map[string]string
	Images      []string
}

type labelLister struct {
	kind string
	list func(ctx context.Context, ns string, o metav1.ListOptions) ([]labelledObject, string, error)
}

func podImages(spec corev1.PodSpec) []string {
	var out []string
	for _, cs := range [][]corev1.Container{spec.InitContainers, spec.Containers} {
		for _, c := range cs {
			if c.Image != "" {
				out = append(out, c.Image)
			}
		}
	}
	// Same kinds as the manifest path (collectImages).
	for _, c := range spec.EphemeralContainers {
		if c.Image != "" {
			out = append(out, c.Image)
		}
	}
	return out
}

func labelled(m metav1.ObjectMeta, images []string) labelledObject {
	return labelledObject{Namespace: m.Namespace, Labels: m.Labels, Annotations: m.Annotations, Images: images}
}

func labelListers(cs kubernetes.Interface) []labelLister {
	return []labelLister{
		{"deployments", func(ctx context.Context, ns string, o metav1.ListOptions) ([]labelledObject, string, error) {
			l, err := cs.AppsV1().Deployments(ns).List(ctx, o)
			if err != nil {
				return nil, "", err
			}
			out := make([]labelledObject, len(l.Items))
			for i := range l.Items {
				out[i] = labelled(l.Items[i].ObjectMeta, podImages(l.Items[i].Spec.Template.Spec))
			}
			return out, l.Continue, nil
		}},
		{"statefulsets", func(ctx context.Context, ns string, o metav1.ListOptions) ([]labelledObject, string, error) {
			l, err := cs.AppsV1().StatefulSets(ns).List(ctx, o)
			if err != nil {
				return nil, "", err
			}
			out := make([]labelledObject, len(l.Items))
			for i := range l.Items {
				out[i] = labelled(l.Items[i].ObjectMeta, podImages(l.Items[i].Spec.Template.Spec))
			}
			return out, l.Continue, nil
		}},
		{"daemonsets", func(ctx context.Context, ns string, o metav1.ListOptions) ([]labelledObject, string, error) {
			l, err := cs.AppsV1().DaemonSets(ns).List(ctx, o)
			if err != nil {
				return nil, "", err
			}
			out := make([]labelledObject, len(l.Items))
			for i := range l.Items {
				out[i] = labelled(l.Items[i].ObjectMeta, podImages(l.Items[i].Spec.Template.Spec))
			}
			return out, l.Continue, nil
		}},
		{"cronjobs", func(ctx context.Context, ns string, o metav1.ListOptions) ([]labelledObject, string, error) {
			l, err := cs.BatchV1().CronJobs(ns).List(ctx, o)
			if err != nil {
				return nil, "", err
			}
			out := make([]labelledObject, len(l.Items))
			for i := range l.Items {
				out[i] = labelled(l.Items[i].ObjectMeta, podImages(l.Items[i].Spec.JobTemplate.Spec.Template.Spec))
			}
			return out, l.Continue, nil
		}},
		{"jobs", func(ctx context.Context, ns string, o metav1.ListOptions) ([]labelledObject, string, error) {
			l, err := cs.BatchV1().Jobs(ns).List(ctx, o)
			if err != nil {
				return nil, "", err
			}
			out := make([]labelledObject, len(l.Items))
			for i := range l.Items {
				out[i] = labelled(l.Items[i].ObjectMeta, podImages(l.Items[i].Spec.Template.Spec))
			}
			return out, l.Continue, nil
		}},
		{"services", func(ctx context.Context, ns string, o metav1.ListOptions) ([]labelledObject, string, error) {
			l, err := cs.CoreV1().Services(ns).List(ctx, o)
			if err != nil {
				return nil, "", err
			}
			out := make([]labelledObject, len(l.Items))
			for i := range l.Items {
				out[i] = labelled(l.Items[i].ObjectMeta, nil)
			}
			return out, l.Continue, nil
		}},
		{"configmaps", func(ctx context.Context, ns string, o metav1.ListOptions) ([]labelledObject, string, error) {
			l, err := cs.CoreV1().ConfigMaps(ns).List(ctx, o)
			if err != nil {
				return nil, "", err
			}
			out := make([]labelledObject, len(l.Items))
			for i := range l.Items {
				out[i] = labelled(l.Items[i].ObjectMeta, nil)
			}
			return out, l.Continue, nil
		}},
	}
}

// ListHelmReleasesFromLabels derives the installed releases from the
// helm.sh/chart (or older "chart") label and the meta.helm.sh/release-*
// annotations on workloads, cronjobs, jobs, services and configmaps, so it
// needs no Secrets access. A release whose objects carry several chart labels
// (an umbrella chart) is kept with every label in ChartsSeen and ChartName
// empty. Releases made only of hook Jobs or custom resources are not visible
// this way. Kinds the caller may not list are skipped; it fails only when no
// kind can be listed.
func ListHelmReleasesFromLabels(ctx context.Context, cs kubernetes.Interface, namespace string) ([]HelmReleaseMeta, error) {
	var objects []labelledObject
	listers := labelListers(cs)
	selectors := []string{chartLabel, legacyChartLabel + ",!" + chartLabel}
	failed := 0
	var lastErr error
	for _, l := range listers {
		for _, sel := range selectors {
			opts := metav1.ListOptions{LabelSelector: sel, Limit: labelListPageSize}
			for {
				items, cont, err := l.list(ctx, namespace, opts)
				if err != nil {
					failed++
					lastErr = err
					break
				}
				objects = append(objects, items...)
				if cont == "" {
					break
				}
				opts.Continue = cont
			}
		}
	}
	if failed == len(listers)*len(selectors) {
		reason := "error"
		if r := apierrors.ReasonForError(lastErr); r != metav1.StatusReasonUnknown {
			reason = string(r)
		}
		return nil, fmt.Errorf("list helm-labelled objects: no kind could be listed (%s)", reason)
	}
	return groupLabelled(objects), nil
}

type releaseKey struct{ namespace, name string }

type labelGroup struct {
	charts, appVersions, instances, images map[string]bool
}

func groupLabelled(objects []labelledObject) []HelmReleaseMeta {
	groups := map[releaseKey]*labelGroup{}
	for _, o := range objects {
		name := o.Annotations[releaseNameAnnotation]
		chartValue := o.Labels[chartLabel]
		if chartValue == "" {
			chartValue = o.Labels[legacyChartLabel]
		}
		if name == "" || chartValue == "" {
			continue
		}
		ns := o.Annotations[releaseNamespaceAnnotation]
		if ns == "" {
			ns = o.Namespace
		}
		k := releaseKey{ns, name}
		g := groups[k]
		if g == nil {
			g = &labelGroup{charts: map[string]bool{}, appVersions: map[string]bool{}, instances: map[string]bool{}, images: map[string]bool{}}
			groups[k] = g
		}
		g.charts[chartValue] = true
		if v := o.Labels[appVersionLabel]; v != "" {
			g.appVersions[v] = true
		}
		if v := o.Labels[instanceLabel]; v != "" {
			g.instances[v] = true
		}
		for _, img := range o.Images {
			g.images[img] = true
		}
	}
	out := make([]HelmReleaseMeta, 0, len(groups))
	for k, g := range groups {
		m := HelmReleaseMeta{Name: k.name, Namespace: k.namespace, Status: "unknown", Source: "labels"}
		charts := sortedKeys(g.charts)
		m.ChartsSeen, _ = capped(charts, maxReleaseChartsSeen)
		if len(charts) == 1 {
			if name, ver, ok := splitChartLabel(charts[0]); ok {
				m.ChartName, m.ChartVersion = name, ver
			}
		}
		if len(g.appVersions) == 1 {
			m.AppVersionLabel = sortedKeys(g.appVersions)[0]
		}
		if len(g.instances) == 1 {
			m.InstanceLabel = sortedKeys(g.instances)[0]
		}
		m.Images, m.ImagesTotal = capped(sortedKeys(g.images), maxReleaseImages)
		out = append(out, m)
	}
	sortReleaseMeta(out)
	return out
}

var (
	strictSemver = regexp.MustCompile(`^v?(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$`)
	shortVersion = regexp.MustCompile(`^v?\d+\.\d+([-+][0-9A-Za-z.+-]*)?$`)
)

// splitChartLabel splits a helm.sh/chart value ("<name>-<version>", with "+"
// written as "_") into chart name and version. Both parts may contain "-",
// so it takes the leftmost "-" after which the rest is a semantic version
// (x.y.z); failing that a shorter "x.y" version, which Helm tolerates.
func splitChartLabel(value string) (string, string, bool) {
	for _, re := range []*regexp.Regexp{strictSemver, shortVersion} {
		for i := 1; i < len(value); i++ {
			if value[i] != '-' {
				continue
			}
			v := strings.ReplaceAll(value[i+1:], "_", "+")
			if re.MatchString(v) {
				return value[:i], v, true
			}
		}
	}
	return "", "", false
}
