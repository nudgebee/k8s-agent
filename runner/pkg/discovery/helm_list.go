package discovery

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// HelmReleaseMeta is what list_helm_releases returns for one release: chart
// identification and status, decoded inside the agent. The release Secret also
// holds the rendered manifests and the user-supplied values, credentials
// included; none of that leaves the agent.
type HelmReleaseMeta struct {
	Name         string `json:"name"`
	Namespace    string `json:"namespace"`
	Revision     int    `json:"revision"`
	Status       string `json:"status"`
	ChartName    string `json:"chart_name"`
	ChartVersion string `json:"chart_version"`
	AppVersion   string `json:"app_version"`
	KubeVersion  string `json:"kube_version"`
	LastDeployed string `json:"last_deployed,omitempty"`

	// The fields below let a caller work out where a chart comes from and
	// whether it is deprecated, without the release's values or manifest.
	Home              string           `json:"home,omitempty"`
	Sources           []string         `json:"sources,omitempty"`
	Deprecated        bool             `json:"deprecated,omitempty"`
	Dependencies      []HelmDependency `json:"dependencies,omitempty"`
	DependenciesTotal int              `json:"dependencies_total,omitempty"`
	// Annotations keeps only artifacthub.io/images,
	// artifacthub.io/containsSecurityUpdates, artifacthub.io/prerelease and
	// org.opencontainers.image.source.
	Annotations map[string]string `json:"annotations,omitempty"`
	// Images are the container images in the release's pod specs.
	Images      []string `json:"images,omitempty"`
	ImagesTotal int      `json:"images_total,omitempty"`

	// Source is "secrets" (read from the release Secret) or "labels"
	// (derived from object labels when Secrets cannot be listed).
	Source string `json:"source,omitempty"`
	// ChartsSeen lists the chart labels on a labels-derived release's
	// objects. When there is more than one (an umbrella chart) ChartName is
	// left empty: the parent chart cannot be read from labels.
	ChartsSeen      []string `json:"charts_seen,omitempty"`
	AppVersionLabel string   `json:"app_version_label,omitempty"`
	InstanceLabel   string   `json:"instance_label,omitempty"`
}

// HelmDependency is one entry of a chart's dependencies.
type HelmDependency struct {
	Name       string `json:"name"`
	Version    string `json:"version,omitempty"`
	Repository string `json:"repository,omitempty"`
}

// helmListPageSize bounds the size of each list call: a release Secret
// carries the gzipped manifests and can run to hundreds of KiB.
const helmListPageSize = 50

// ErrHelmReleaseDiscoveryDisabled is returned when the agent's RBAC does not
// grant the cluster-wide secrets list this needs (runner.helmReleaseDiscovery).
var ErrHelmReleaseDiscoveryDisabled = errors.New("helm release discovery is not enabled on this agent (chart value runner.helmReleaseDiscovery): it needs cluster-wide list on secrets")

// ListHelmReleases returns the latest revision of every Helm v3 release in
// namespace ("" for all namespaces), sorted by namespace then name. Secrets
// that are not decodable Helm releases are skipped.
//
// The newest revision is picked from Helm's "version" label, so only that
// revision's blob is kept and fully decoded; a Secret without the label is
// decoded to learn its revision.
func ListHelmReleases(ctx context.Context, cs kubernetes.Interface, namespace string) ([]HelmReleaseMeta, error) {
	// Only the newest blob of each release is kept until the listing ends,
	// so memory is one page plus one release blob per release.
	type best struct {
		revision  int
		name      string
		namespace string
		secret    *corev1.Secret // Type, Namespace and Data["release"] only
	}
	latest := map[string]best{}
	opts := metav1.ListOptions{LabelSelector: HelmReleaseSelector().String(), Limit: helmListPageSize}
	for {
		page, err := cs.CoreV1().Secrets(namespace).List(ctx, opts)
		if apierrors.IsForbidden(err) {
			return nil, ErrHelmReleaseDiscoveryDisabled
		}
		if err != nil {
			return nil, fmt.Errorf("list helm release secrets: %w", err)
		}
		for i := range page.Items {
			sec := page.Items[i]
			if sec.Type != "helm.sh/release.v1" {
				continue
			}
			name, rev, ok := releaseIdentity(&sec)
			if !ok {
				continue
			}
			key := sec.Namespace + "/" + name
			if cur, seen := latest[key]; !seen || rev > cur.revision {
				slim := &corev1.Secret{Type: sec.Type, Data: map[string][]byte{"release": sec.Data["release"]}}
				slim.Namespace = sec.Namespace
				latest[key] = best{revision: rev, name: name, namespace: sec.Namespace, secret: slim}
			}
		}
		if page.Continue == "" {
			break
		}
		opts.Continue = page.Continue
	}

	out := make([]HelmReleaseMeta, 0, len(latest))
	for _, b := range latest {
		if m, ok := helmReleaseMeta(b.secret); ok {
			out = append(out, m)
			continue
		}
		// The newest revision does not decode: fall back to the newest one
		// that does, so a corrupt blob does not hide the release.
		if m, ok := newestDecodable(ctx, cs, b.namespace, b.name, b.revision); ok {
			out = append(out, m)
		}
	}
	sortReleaseMeta(out)
	return out, nil
}

// newestDecodable lists one release's revision Secrets and returns the
// newest revision below skip that decodes.
func newestDecodable(ctx context.Context, cs kubernetes.Interface, namespace, name string, skip int) (HelmReleaseMeta, bool) {
	sel := HelmReleaseSelector().String() + ",name=" + name
	list, err := cs.CoreV1().Secrets(namespace).List(ctx, metav1.ListOptions{LabelSelector: sel})
	if err != nil {
		return HelmReleaseMeta{}, false
	}
	var found HelmReleaseMeta
	ok := false
	for i := range list.Items {
		sec := &list.Items[i]
		_, rev, idOK := releaseIdentity(sec)
		if !idOK || rev >= skip || (ok && rev <= found.Revision) {
			continue
		}
		if m, mOK := helmReleaseMeta(sec); mOK {
			found, ok = m, true
		}
	}
	return found, ok
}

// releaseIdentity reads a release Secret's name and revision from Helm's
// labels, decoding the blob only when the labels lack them.
func releaseIdentity(s *corev1.Secret) (string, int, bool) {
	if name := s.Labels["name"]; name != "" {
		if rev, err := strconv.Atoi(s.Labels["version"]); err == nil {
			return name, rev, true
		}
	}
	raw, ok := s.Data["release"]
	if !ok {
		return "", 0, false
	}
	rel, err := decodeHelmRelease(raw)
	if err != nil || rel.Name == "" {
		return "", 0, false
	}
	return rel.Name, rel.Version, true
}

func sortReleaseMeta(out []HelmReleaseMeta) {
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Name < out[j].Name
	})
}

func helmReleaseMeta(s *corev1.Secret) (HelmReleaseMeta, bool) {
	if s.Type != "helm.sh/release.v1" {
		return HelmReleaseMeta{}, false
	}
	raw, ok := s.Data["release"]
	if !ok {
		return HelmReleaseMeta{}, false
	}
	var rel helmReleaseDetail
	// A blob that decodes to an empty object (e.g. JSON `null`) names no release.
	if err := decodeHelmReleaseInto(raw, &rel); err != nil || rel.Name == "" {
		return HelmReleaseMeta{}, false
	}
	ns := rel.Namespace
	if ns == "" {
		ns = s.Namespace
	}
	md := rel.Chart.Metadata
	m := HelmReleaseMeta{
		Name:         rel.Name,
		Namespace:    ns,
		Revision:     rel.Version,
		Status:       rel.Info.Status,
		ChartName:    md.Name,
		ChartVersion: md.Version,
		AppVersion:   md.AppVersion,
		KubeVersion:  md.KubeVersion,
		LastDeployed: rel.Info.LastDeployed,
		Home:         cleanURL(md.Home),
		Deprecated:   md.Deprecated,
		Annotations:  helmChartAnnotations(md.Annotations),
		Source:       "secrets",
	}
	for _, src := range md.Sources {
		if c := cleanURL(src); c != "" {
			m.Sources = append(m.Sources, c)
		}
	}
	m.Sources, _ = capped(m.Sources, maxReleaseSources)
	for _, d := range md.Dependencies {
		m.Dependencies = append(m.Dependencies, HelmDependency{Name: d.Name, Version: d.Version, Repository: cleanURL(d.Repository)})
	}
	if len(m.Dependencies) > maxReleaseDeps {
		m.DependenciesTotal = len(m.Dependencies)
		m.Dependencies = m.Dependencies[:maxReleaseDeps]
	}
	m.Images, m.ImagesTotal = capped(imagesFromManifest(rel.Manifest), maxReleaseImages)
	return m, true
}
