package telemetry

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

// node is a tiny builder for corev1.Node used across the table.
func node(name, providerID, kubeletVersion string, labels map[string]string) corev1.Node {
	return corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Spec:       corev1.NodeSpec{ProviderID: providerID},
		Status: corev1.NodeStatus{
			NodeInfo: corev1.NodeSystemInfo{KubeletVersion: kubeletVersion},
		},
	}
}

// startIMDSMock spins up an httptest server that mimics IMDSv2: PUT /token
// returns the token, GET /document returns an instance-identity-document JSON
// containing accountId. tokenStatus / docStatus override the response codes
// for failure-path tests.
func startIMDSMock(t *testing.T, accountID string, tokenStatus, docStatus int) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		if tokenStatus != 0 && tokenStatus >= 400 {
			http.Error(w, "boom", tokenStatus)
			return
		}
		_, _ = w.Write([]byte("test-token"))
	})
	mux.HandleFunc("/document", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		if r.Header.Get("X-aws-ec2-metadata-token") == "" {
			http.Error(w, "no token", http.StatusUnauthorized)
			return
		}
		if docStatus != 0 && docStatus >= 400 {
			http.Error(w, "boom", docStatus)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"accountId":"` + accountID + `","region":"us-east-1"}`))
	})
	srv := httptest.NewServer(mux)

	// No tag handler: the tags path 404s, as on a node without instance
	// metadata tags.
	origToken, origDoc, origTags := imdsTokenURL, imdsDocumentURL, imdsTagsURL
	imdsTokenURL = srv.URL + "/token"
	imdsDocumentURL = srv.URL + "/document"
	imdsTagsURL = srv.URL + "/tags/"
	t.Cleanup(func() {
		srv.Close()
		imdsTokenURL = origToken
		imdsDocumentURL = origDoc
		imdsTagsURL = origTags
	})
}

// noGCEMetadata points the GKE cluster-name read at a closed port, so tests
// never reach a real metadata server.
func noGCEMetadata(t *testing.T) {
	t.Helper()
	orig := gceClusterNameURL
	gceClusterNameURL = "http://127.0.0.1:1/cluster-name"
	t.Cleanup(func() { gceClusterNameURL = orig })
}

// tokenFile points the service-account token read at a file holding contents, or at a
// missing file when contents is "", so tests never read a real pod's token.
func tokenFile(t *testing.T, contents string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "token")
	if contents != "" {
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	orig := serviceAccountTokenPath
	serviceAccountTokenPath = path
	t.Cleanup(func() { serviceAccountTokenPath = orig })
}

// jwt builds an unsigned token-shaped string around payload.
func jwt(payload string) string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"RS256"}`)) + "." + enc([]byte(payload)) + ".c2ln"
}

const exampleEKSIssuer = "https://oidc.eks.us-east-1.amazonaws.com/id/EXAMPLE0123456789ABCDEF0123456789"

func TestServiceAccountTokenIssuer(t *testing.T) {
	cases := []struct {
		name  string
		token string
		want  string
	}{
		{"EKS projected token", jwt(`{"iss":"` + exampleEKSIssuer + `","sub":"system:serviceaccount:ns:sa"}`), exampleEKSIssuer},
		{"padded payload and trailing newline", strings.Split(jwt(`{"iss":"`+exampleEKSIssuer+`"}`), ".")[0] + "." +
			base64.URLEncoding.EncodeToString([]byte(`{"iss":"`+exampleEKSIssuer+`"}`)) + ".c2ln\n", exampleEKSIssuer},
		{"legacy secret token issuer", jwt(`{"iss":"kubernetes/serviceaccount"}`), ""},
		{"plain http issuer", jwt(`{"iss":"http://issuer.example"}`), ""},
		{"no issuer", jwt(`{"sub":"x"}`), ""},
		{"not a JWT", "not-a-token", ""},
		{"payload not base64", "a.%%%.c", ""},
		{"payload not JSON", "a." + base64.RawURLEncoding.EncodeToString([]byte("nope")) + ".c", ""},
		{"control character", jwt(`{"iss":"https://a.example/\u0001"}`), ""},
		{"non-ASCII character", jwt(`{"iss":"https://a.example/\u00e9"}`), ""},
		{"right-to-left override", jwt(`{"iss":"https://a.example/\u202e"}`), ""},
		{"missing file", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tokenFile(t, tc.token)
			if got := serviceAccountTokenIssuer(); got != tc.want {
				t.Fatalf("serviceAccountTokenIssuer() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDetectProvider(t *testing.T) {
	noGCEMetadata(t)
	tokenFile(t, "")
	type imdsCfg struct {
		account     string
		tokenStatus int // 0 → success
		docStatus   int // 0 → success
	}

	cases := []struct {
		name  string
		nodes []corev1.Node
		imds  *imdsCfg // non-nil → start mock
		want  ProviderInfo
	}{
		{
			name: "EKS with IMDS",
			nodes: []corev1.Node{node("ip-10-0-1-2", "aws:///us-east-1a/i-abc",
				"v1.28.2-eks-abc1234", map[string]string{
					"topology.kubernetes.io/region": "us-east-1",
					"topology.kubernetes.io/zone":   "us-east-1a",
				})},
			imds: &imdsCfg{account: "123456789012"},
			want: ProviderInfo{
				Provider: providerEKS, AccountNumber: "123456789012",
				Region: "us-east-1", Zone: "us-east-1a",
			},
		},
		{
			name: "EKS without IMDS (Fargate / hop-limit)",
			nodes: []corev1.Node{node("ip-10-0-1-2", "aws:///us-east-1a/i-abc",
				"v1.28.2-eks-abc1234", map[string]string{
					"topology.kubernetes.io/region": "us-east-1",
					"topology.kubernetes.io/zone":   "us-east-1a",
				})},
			imds: &imdsCfg{tokenStatus: http.StatusUnauthorized},
			want: ProviderInfo{
				Provider: providerEKS, AccountNumber: "",
				Region: "us-east-1", Zone: "us-east-1a",
			},
		},
		{
			name: "GKE",
			nodes: []corev1.Node{node("gke-default-pool-1", "gce://my-project/us-central1-a/instance-1",
				"v1.27.3-gke.100", map[string]string{
					"topology.kubernetes.io/region": "us-central1",
					"topology.kubernetes.io/zone":   "us-central1-a",
				})},
			want: ProviderInfo{
				Provider: providerGKE, AccountNumber: "my-project", ProjectID: "my-project",
				Region: "us-central1", Zone: "us-central1-a",
			},
		},
		{
			name: "AKS",
			nodes: []corev1.Node{node("aks-nodepool-1",
				"azure:///subscriptions/SUB-123/resourceGroups/MC_rg/providers/Microsoft.Compute/virtualMachineScaleSets/aks-vmss-1/virtualMachines/0",
				"v1.27.3", map[string]string{
					"topology.kubernetes.io/region": "westeurope",
					"topology.kubernetes.io/zone":   "westeurope-1",
				})},
			want: ProviderInfo{
				Provider: providerAKS, AccountNumber: "SUB-123", ResourceGroup: "MC_rg",
				Region: "westeurope", Zone: "westeurope-1",
			},
		},
		{
			name: "Kind via hostname",
			nodes: []corev1.Node{node("kind-control-plane", "", "v1.27.0", map[string]string{
				"kubernetes.io/hostname": "kind-control-plane",
			})},
			want: ProviderInfo{Provider: providerKind},
		},
		{
			name: "RancherDesktop via hostname",
			nodes: []corev1.Node{node("lima", "", "v1.27.0", map[string]string{
				"kubernetes.io/hostname": "lima-rancher-desktop",
			})},
			want: ProviderInfo{Provider: providerRancherDesktop},
		},
		{
			name: "Minikube via label",
			nodes: []corev1.Node{node("minikube", "", "v1.27.0", map[string]string{
				"minikube.k8s.io/name": "minikube",
			})},
			want: ProviderInfo{Provider: providerMinikube},
		},
		{
			name: "Kops via label",
			nodes: []corev1.Node{node("ip-10-0-0-1", "", "v1.27.0", map[string]string{
				"kops.k8s.io/instancegroup": "nodes",
			})},
			want: ProviderInfo{Provider: providerKops},
		},
		{
			name: "DigitalOcean via label",
			nodes: []corev1.Node{node("do-node-1", "", "v1.27.0", map[string]string{
				"doks.digitalocean.com/version": "1.27.0",
			})},
			want: ProviderInfo{Provider: providerDigitalOcean},
		},
		{
			name: "Kapsule via label",
			nodes: []corev1.Node{node("scw-node-1", "", "v1.27.0", map[string]string{
				"k8s.scaleway.com/kapsule": "1",
			})},
			want: ProviderInfo{Provider: providerKapsule},
		},
		{
			name: "Civo via label",
			nodes: []corev1.Node{node("civo-node-1", "", "v1.27.0", map[string]string{
				"kubernetes.civo.com/civo-node-size": "g3.k3s.small",
			})},
			want: ProviderInfo{Provider: providerCivo},
		},
		{
			name:  "Bare-metal — no providerID, no labels",
			nodes: []corev1.Node{node("bare", "", "v1.27.0", nil)},
			want:  ProviderInfo{Provider: providerUnknown},
		},
		{
			name:  "No nodes",
			nodes: nil,
			want:  ProviderInfo{},
		},
		{
			// Check order: AKS (substring "aks") runs before kind
			// (substring "kind"), so a providerID containing both
			// resolves to AKS.
			name: "AKS-providerID containing 'kind' resolves to AKS",
			nodes: []corev1.Node{node("aks-kind-1",
				"azure:///subscriptions/S/resourceGroups/aks-kindof/providers/...",
				"v1.27.0", nil)},
			want: ProviderInfo{Provider: providerAKS, AccountNumber: "S", ResourceGroup: "aks-kindof"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.imds != nil {
				startIMDSMock(t, tc.imds.account, tc.imds.tokenStatus, tc.imds.docStatus)
			}
			objs := make([]runtime.Object, 0, len(tc.nodes))
			for i := range tc.nodes {
				n := tc.nodes[i]
				objs = append(objs, &n)
			}
			cs := fake.NewClientset(objs...)

			got := DetectProvider(context.Background(), cs, nil)
			if got != tc.want {
				t.Errorf("DetectProvider = %+v\n          want = %+v", got, tc.want)
			}
		})
	}
}

// TestDetectProvider_TokenIssuer pins the wiring: the token's issuer reaches the
// detected ProviderInfo alongside the node-derived fields.
func TestDetectProvider_TokenIssuer(t *testing.T) {
	noGCEMetadata(t)
	startIMDSMock(t, "", http.StatusUnauthorized, 0)
	tokenFile(t, jwt(`{"iss":"`+exampleEKSIssuer+`"}`))
	n := node("ip-10-0-1-2", "aws:///us-east-1a/i-abc", "v1.28.2-eks-abc1234", map[string]string{
		"topology.kubernetes.io/region": "us-east-1",
		"topology.kubernetes.io/zone":   "us-east-1a",
	})

	got := DetectProvider(context.Background(), fake.NewClientset(&n), nil)
	want := ProviderInfo{Provider: providerEKS, Region: "us-east-1", Zone: "us-east-1a", TokenIssuer: exampleEKSIssuer}
	if got != want {
		t.Errorf("DetectProvider = %+v\n          want = %+v", got, want)
	}
}

func TestDetectProvider_NodeListError(t *testing.T) {
	cs := fake.NewClientset()
	cs.PrependReactor("list", "nodes", func(action clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("forbidden")
	})

	got := DetectProvider(context.Background(), cs, nil)
	if got != (ProviderInfo{}) {
		t.Errorf("expected zero-value ProviderInfo on list error, got %+v", got)
	}
}

func TestDetectProvider_NilClientset(t *testing.T) {
	got := DetectProvider(context.Background(), nil, nil)
	if got != (ProviderInfo{}) {
		t.Errorf("expected zero-value ProviderInfo on nil clientset, got %+v", got)
	}
}

// TestIMDSAccountID_FailureModes covers the explicit fail-silent paths.
func TestIMDSAccountID_FailureModes(t *testing.T) {
	t.Run("token endpoint 5xx", func(t *testing.T) {
		startIMDSMock(t, "", http.StatusInternalServerError, 0)
		if got := imdsAccountID(context.Background()); got != "" {
			t.Errorf("expected empty on token 500, got %q", got)
		}
	})

	t.Run("document endpoint 5xx", func(t *testing.T) {
		startIMDSMock(t, "", 0, http.StatusInternalServerError)
		if got := imdsAccountID(context.Background()); got != "" {
			t.Errorf("expected empty on document 500, got %q", got)
		}
	})

	t.Run("unreachable host", func(t *testing.T) {
		origToken, origDoc := imdsTokenURL, imdsDocumentURL
		// 127.0.0.1:1 — connect refuses immediately, well under the 2s timeout.
		imdsTokenURL = "http://127.0.0.1:1/token"
		imdsDocumentURL = "http://127.0.0.1:1/document"
		t.Cleanup(func() {
			imdsTokenURL = origToken
			imdsDocumentURL = origDoc
		})
		if got := imdsAccountID(context.Background()); got != "" {
			t.Errorf("expected empty on unreachable host, got %q", got)
		}
	})

	t.Run("malformed JSON", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("token-xyz"))
		})
		mux.HandleFunc("/document", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("not json"))
		})
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		origToken, origDoc := imdsTokenURL, imdsDocumentURL
		imdsTokenURL = srv.URL + "/token"
		imdsDocumentURL = srv.URL + "/document"
		t.Cleanup(func() {
			imdsTokenURL = origToken
			imdsDocumentURL = origDoc
		})
		if got := imdsAccountID(context.Background()); got != "" {
			t.Errorf("expected empty on malformed json, got %q", got)
		}
	})

	t.Run("happy path strips whitespace token", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("  token-xyz\n"))
		})
		mux.HandleFunc("/document", func(w http.ResponseWriter, r *http.Request) {
			if got := r.Header.Get("X-aws-ec2-metadata-token"); strings.ContainsAny(got, " \n") || got != "token-xyz" {
				http.Error(w, "bad token: "+got, http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{"accountId":"42"}`))
		})
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		origToken, origDoc := imdsTokenURL, imdsDocumentURL
		imdsTokenURL = srv.URL + "/token"
		imdsDocumentURL = srv.URL + "/document"
		t.Cleanup(func() {
			imdsTokenURL = origToken
			imdsDocumentURL = origDoc
		})
		if got := imdsAccountID(context.Background()); got != "42" {
			t.Errorf("imdsAccountID = %q; want 42", got)
		}
	})
}

// The provider's own cluster name: GKE from the node's metadata, EKS from the
// eksctl label or the EKS instance tag through IMDS, nothing on AKS.
func TestProviderClusterName(t *testing.T) {
	gke := []corev1.Node{node("gke-pool-1", "gce://my-project/us-central1-a/gke-pool-1", "v1.30.1-gke.1", nil)}
	eks := func(labels map[string]string) []corev1.Node {
		return []corev1.Node{node("ip-10-0-1-2", "aws:///us-east-1a/i-abc", "v1.30.1-eks-1", labels)}
	}

	t.Run("GKE reads the cluster-name attribute with the metadata header", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Metadata-Flavor") != "Google" {
				http.Error(w, "missing header", http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte("prod-gke\n"))
		}))
		t.Cleanup(srv.Close)
		orig := gceClusterNameURL
		gceClusterNameURL = srv.URL
		t.Cleanup(func() { gceClusterNameURL = orig })
		if got := providerClusterName(context.Background(), gke); got != "prod-gke" {
			t.Errorf("got %q, want prod-gke", got)
		}
	})

	t.Run("GKE metadata unreachable", func(t *testing.T) {
		noGCEMetadata(t)
		if got := providerClusterName(context.Background(), gke); got != "" {
			t.Errorf("got %q, want empty", got)
		}
	})

	t.Run("EKS eksctl label wins without calling IMDS", func(t *testing.T) {
		orig := imdsTokenURL
		imdsTokenURL = "http://127.0.0.1:1/token"
		t.Cleanup(func() { imdsTokenURL = orig })
		if got := providerClusterName(context.Background(), eks(map[string]string{"alpha.eksctl.io/cluster-name": "prod-eks"})); got != "prod-eks" {
			t.Errorf("got %q, want prod-eks", got)
		}
	})

	for _, key := range []string{"aws:eks:cluster-name", "eks:cluster-name"} {
		t.Run("EKS instance tag "+key, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("tok")) })
			mux.HandleFunc("/tags/"+key, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-aws-ec2-metadata-token") != "tok" {
					http.Error(w, "no token", http.StatusUnauthorized)
					return
				}
				_, _ = w.Write([]byte("prod-eks"))
			})
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)
			origToken, origTags := imdsTokenURL, imdsTagsURL
			imdsTokenURL, imdsTagsURL = srv.URL+"/token", srv.URL+"/tags/"
			t.Cleanup(func() { imdsTokenURL, imdsTagsURL = origToken, origTags })
			if got := providerClusterName(context.Background(), eks(nil)); got != "prod-eks" {
				t.Errorf("got %q, want prod-eks", got)
			}
		})
	}

	t.Run("EKS without instance metadata tags", func(t *testing.T) {
		startIMDSMock(t, "123456789012", 0, 0)
		if got := providerClusterName(context.Background(), eks(nil)); got != "" {
			t.Errorf("got %q, want empty", got)
		}
	})

	t.Run("AKS has no cluster name source", func(t *testing.T) {
		aks := []corev1.Node{node("aks-pool-1",
			"azure:///subscriptions/SUB/resourceGroups/MC_rg_c_eastus/providers/Microsoft.Compute/virtualMachineScaleSets/v/virtualMachines/0",
			"v1.30.1", nil)}
		if got := providerClusterName(context.Background(), aks); got != "" {
			t.Errorf("got %q, want empty", got)
		}
	})
}
