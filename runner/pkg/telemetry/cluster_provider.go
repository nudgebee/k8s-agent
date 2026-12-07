package telemetry

// Cluster-provider detection: six-step provider classification chain
// followed by providerID parsing for region/zone/account/project/resource-group.
//
// Design notes:
//
//   - Detection runs once at startup (called from cmd/agent/main.go) and the
//     resulting ProviderInfo is cached in telemetry.Service for the agent's
//     lifetime. Region/zone/account/project are stable per cluster lifetime, so
//     periodic re-detection would just be wasted work + IMDS traffic.
//
//   - For AWS the providerID has no account number (just `aws:///<az>/<id>`)
//     so we hit IMDSv2 once. On Fargate, hop-limit-blocked, or non-AWS clusters
//     IMDS is unreachable; the helper returns "" and the backend skips the
//     empty value in its UPSERT.
//
//   - This file does not import kubernetes/fake — testability comes from the
//     `kubernetes.Interface` parameter on DetectProvider plus package-level
//     `var`s for the IMDS endpoints.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// ProviderInfo is the cached detection result, populated once at agent startup
// and read on every telemetry tick. Empty fields are treated as "unknown" by
type ProviderInfo struct {
	Provider      string
	AccountNumber string
	Region        string
	Zone          string
	ProjectID     string
	ResourceGroup string
	// ClusterName is the cluster's own name at the provider (GKE, EKS), which
	// can differ from the name chosen at install (CLUSTER_NAME). The backend
	// links the cluster to its managed cluster by it. "" when unknown.
	ClusterName string
	// TokenIssuer is the issuer (`iss`) of the agent's own service-account token.
	// On EKS it is the cluster's OIDC issuer, unique per cluster and readable on
	// every node type (Fargate included) without IMDS; the backend links an EKS
	// cluster to its managed cluster by it. "" when the token can't be read.
	TokenIssuer string
}

// Cluster-provider type names (string-equivalent of the ClusterProviderType enum).
const (
	providerGKE            = "GKE"
	providerAKS            = "AKS"
	providerEKS            = "EKS"
	providerKind           = "Kind"
	providerMinikube       = "Minikube"
	providerRancherDesktop = "RancherDesktop"
	providerKapsule        = "Kapsule"
	providerKops           = "Kops"
	providerDigitalOcean   = "DigitalOcean"
	providerCivo           = "Civo"
	providerUnknown        = "Unknown"
)

// hostnameMatch — `kubernetes.io/hostname` label regex → provider. Order
// matters: first match wins, so we use a slice.
var hostnameMatch = []struct {
	provider string
	pattern  *regexp.Regexp
}{
	{providerKind, regexp.MustCompile(`.*kind.*`)},
	{providerRancherDesktop, regexp.MustCompile(`.*rancher-desktop.*`)},
}

// nodeLabelMatch — provider-unique label key. Order mirrors Python's NODE_LABELS
// dict-iteration order (insertion order in 3.7+).
var nodeLabelMatch = []struct {
	provider string
	label    string
}{
	{providerMinikube, "minikube.k8s.io/name"},
	{providerDigitalOcean, "doks.digitalocean.com/version"},
	{providerKops, "kops.k8s.io/instancegroup"},
	{providerKapsule, "k8s.scaleway.com/kapsule"},
	{providerCivo, "kubernetes.civo.com/civo-node-size"},
}

// IMDSv2 endpoints — vars (not consts) so tests can override.
//
// https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/instancedata-data-retrieval.html
var (
	imdsTokenURL    = "http://169.254.169.254/latest/api/token"
	imdsDocumentURL = "http://169.254.169.254/latest/dynamic/instance-identity/document"
	imdsTimeout     = 2 * time.Second

	// imdsTagsURL lists the instance's tags; IMDS serves it only when the
	// instance (its node group's launch template) enables instance metadata tags.
	imdsTagsURL = "http://169.254.169.254/latest/meta-data/tags/instance/"

	// gceClusterNameURL is the attribute GKE sets on every node VM. The Workload
	// Identity metadata server serves it too.
	gceClusterNameURL = "http://metadata.google.internal/computeMetadata/v1/instance/attributes/cluster-name"

	// serviceAccountTokenPath is the token Kubernetes mounts into the agent's pod
	// (the one client-go's in-cluster config uses).
	serviceAccountTokenPath = "/var/run/secrets/kubernetes.io/serviceaccount/token"
)

var azureProviderIDRE = regexp.MustCompile(`(?i)/subscriptions/([^/]+)/resourceGroups/([^/]+)/`)

// DetectProvider does a single Nodes().List(), runs the detection chain,
// parses metadata, and (for AWS) hits IMDSv2. Returns zero-value ProviderInfo
// on any error — caller treats empty fields as unknown.
func DetectProvider(ctx context.Context, cs kubernetes.Interface, logger *slog.Logger) ProviderInfo {
	if logger == nil {
		logger = slog.Default()
	}
	if cs == nil {
		return ProviderInfo{}
	}
	list, err := cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		logger.Warn("cluster provider detection: node list failed", "err", err)
		return ProviderInfo{}
	}
	nodes := list.Items
	if len(nodes) == 0 {
		return ProviderInfo{}
	}
	info := ProviderInfo{Provider: findClusterProvider(nodes)}
	info.Region, info.Zone, info.AccountNumber, info.ProjectID, info.ResourceGroup = parseProviderMetadata(ctx, nodes)
	info.ClusterName = providerClusterName(ctx, nodes)
	info.TokenIssuer = serviceAccountTokenIssuer()
	return info
}

// serviceAccountTokenIssuer returns the `iss` claim of the agent's service-account
// token, read from the token's payload without verifying it: the agent is naming
// the cluster it runs in, not authenticating anyone. "" when the file is missing,
// the token is not a JWT, or the issuer is not an https URL.
func serviceAccountTokenIssuer() string {
	raw, err := os.ReadFile(serviceAccountTokenPath)
	if err != nil || len(raw) > 64<<10 {
		return ""
	}
	parts := strings.Split(strings.TrimSpace(string(raw)), ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return ""
	}
	var claims struct {
		Iss string `json:"iss"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return ""
	}
	iss := claims.Iss
	if !strings.HasPrefix(iss, "https://") || len(iss) > 512 || strings.ContainsFunc(iss, func(r rune) bool { return r < 0x21 || r == 0x7f }) {
		return ""
	}
	return iss
}

// findClusterProvider runs the 6-step classification chain on the node list.
func findClusterProvider(nodes []corev1.Node) string {
	if p := detectProviderFromHostname(nodes); p != providerUnknown {
		return p
	}
	if isInProviderID(nodes, "aks") {
		return providerAKS
	}
	if isInKubeletVersion(nodes, "gke") {
		return providerGKE
	}
	if isInKubeletVersion(nodes, "eks") {
		return providerEKS
	}
	if isInProviderID(nodes, "kind") {
		return providerKind
	}
	return detectProviderFromNodeLabels(nodes)
}

func detectProviderFromHostname(nodes []corev1.Node) string {
	for _, n := range nodes {
		host, ok := n.Labels["kubernetes.io/hostname"]
		if !ok || host == "" {
			continue
		}
		for _, hm := range hostnameMatch {
			if hm.pattern.MatchString(host) {
				return hm.provider
			}
		}
	}
	return providerUnknown
}

func detectProviderFromNodeLabels(nodes []corev1.Node) string {
	if len(nodes) == 0 {
		return providerUnknown
	}
	for _, lm := range nodeLabelMatch {
		if _, ok := nodes[0].Labels[lm.label]; ok {
			return lm.provider
		}
	}
	return providerUnknown
}

// isInProviderID returns true when nodes[0].Spec.ProviderID contains the substring.
// Mirrors `_is_str_in_cluster_provider`.
func isInProviderID(nodes []corev1.Node, sub string) bool {
	if len(nodes) == 0 {
		return false
	}
	return strings.Contains(nodes[0].Spec.ProviderID, sub)
}

// isInKubeletVersion returns true when nodes[0].Status.NodeInfo.KubeletVersion
// contains the substring. Mirrors `_is_detect_cluster_from_kubelet_version`.
func isInKubeletVersion(nodes []corev1.Node, sub string) bool {
	if len(nodes) == 0 {
		return false
	}
	return strings.Contains(nodes[0].Status.NodeInfo.KubeletVersion, sub)
}

// parseProviderMetadata extracts region, zone, account, project, resource-group
// from nodes[0]. Mirrors `_parse_provider_metadata`. Returns empty strings for
// fields that don't apply to the detected cloud.
func parseProviderMetadata(ctx context.Context, nodes []corev1.Node) (region, zone, account, project, rg string) {
	if len(nodes) == 0 {
		return
	}
	labels := nodes[0].Labels
	region = labels["topology.kubernetes.io/region"]
	zone = labels["topology.kubernetes.io/zone"]

	pid := nodes[0].Spec.ProviderID
	switch {
	case strings.HasPrefix(pid, "aws://"):
		account = imdsAccountID(ctx)
	case strings.HasPrefix(pid, "gce://"):
		// gce://<project>/<zone>/<instance>
		parts := strings.Split(strings.TrimPrefix(pid, "gce://"), "/")
		if len(parts) >= 3 {
			project = parts[0]
			account = parts[0]
		}
	case strings.HasPrefix(pid, "azure://"):
		if m := azureProviderIDRE.FindStringSubmatch(pid); len(m) == 3 {
			account = m[1]
			rg = m[2]
		}
	}
	return
}

// providerClusterName returns the cluster's own name at the cloud provider,
// or "" when this cloud offers no way to read it from inside the cluster:
//   - GKE: the cluster-name attribute in the node's metadata;
//   - EKS: the eksctl node label, else the aws:eks:cluster-name tag (legacy
//     eks:cluster-name) that EKS puts on node instances, read through IMDS;
//   - AKS tags its nodes with no cluster name. The backend matches the node
//     resource group (ResourceGroup) to the AKS cluster instead.
func providerClusterName(ctx context.Context, nodes []corev1.Node) string {
	if len(nodes) == 0 {
		return ""
	}
	pid := nodes[0].Spec.ProviderID
	switch {
	case strings.HasPrefix(pid, "gce://"):
		return gceClusterName(ctx)
	case strings.HasPrefix(pid, "aws://"):
		if name := nodes[0].Labels["alpha.eksctl.io/cluster-name"]; name != "" {
			return name
		}
		return imdsEKSClusterName(ctx)
	}
	return ""
}

// gceClusterName reads the node's cluster-name metadata attribute. "" on any
// error — fail-silent, like the IMDS reads.
func gceClusterName(ctx context.Context) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, gceClusterNameURL, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("Metadata-Flavor", "Google")
	return fetchSmall(&http.Client{Timeout: imdsTimeout}, req)
}

// imdsEKSClusterName reads the instance's EKS cluster tag through IMDSv2. ""
// when instance metadata tags are off (404), off AWS, or on any error.
func imdsEKSClusterName(ctx context.Context) string {
	client := &http.Client{Timeout: imdsTimeout}
	token := imdsToken(ctx, client)
	if token == "" {
		return ""
	}
	for _, key := range []string{"aws:eks:cluster-name", "eks:cluster-name"} {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, imdsTagsURL+key, nil)
		if err != nil {
			return ""
		}
		req.Header.Set("X-aws-ec2-metadata-token", token)
		if name := fetchSmall(client, req); name != "" {
			return name
		}
	}
	return ""
}

// fetchSmall sends req and returns the trimmed body (up to 4 KiB) of a
// successful response, or "" for an error or a status >= 400.
func fetchSmall(client *http.Client, req *http.Request) string {
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return ""
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// imdsToken gets an IMDSv2 session token, or "" when IMDS is unreachable or
// refuses (Fargate, hop-limit blocked, non-AWS, network policy).
func imdsToken(ctx context.Context, client *http.Client) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, imdsTokenURL, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("X-aws-ec2-metadata-token-ttl-seconds", "60")
	return fetchSmall(client, req)
}

// imdsAccountID hits IMDSv2 to read the EC2 instance identity document and
// returns the accountId. Returns "" on any error (Fargate, hop-limit blocked,
// non-AWS, network policy, etc.) — fail-silent.
func imdsAccountID(ctx context.Context) string {
	client := &http.Client{Timeout: imdsTimeout}
	token := imdsToken(ctx, client)
	if token == "" {
		return ""
	}

	docReq, err := http.NewRequestWithContext(ctx, http.MethodGet, imdsDocumentURL, nil)
	if err != nil {
		return ""
	}
	docReq.Header.Set("X-aws-ec2-metadata-token", token)
	docResp, err := client.Do(docReq)
	if err != nil {
		return ""
	}
	defer func() { _ = docResp.Body.Close() }()
	if docResp.StatusCode >= 400 {
		return ""
	}
	var doc struct {
		AccountID string `json:"accountId"`
	}
	if err := json.NewDecoder(io.LimitReader(docResp.Body, 64<<10)).Decode(&doc); err != nil {
		return ""
	}
	return doc.AccountID
}
