package podrunner

import (
	"context"
	"errors"
	"strings"
	"testing"

	"k8s.io/client-go/kubernetes/fake"
)

func fakeOf(t *testing.T, r *Runner) *fake.Clientset {
	t.Helper()
	cs, ok := r.Client.(*fake.Clientset)
	if !ok {
		t.Fatalf("client is %T", r.Client)
	}
	return cs
}

// scopedRunner returns a test Runner with two declared scoped identities: ops
// (allowScripts, ServiceAccount team-ops) and kube-only (no allowScripts).
// mints counts Mint calls; mintErr, when set, fails them.
func scopedRunner(mintErr error) (r *Runner, mints *[]string) {
	r, _ = newTestRunner(nil)
	mints = &[]string{}
	r.Scoped = &Scoped{
		ServiceAccount: func(name string) (string, error) {
			switch name {
			case "ops":
				return "team-ops", nil
			case "kube-only":
				return "rel-scoped-kube-only", nil
			}
			return "", errors.New("scoped identity not declared on this agent")
		},
		AllowScripts: map[string]struct{}{"ops": {}},
		Mint: func(_ context.Context, name string) error {
			*mints = append(*mints, name)
			return mintErr
		},
	}
	return r, mints
}

func TestHandleScoped_RunsThePodAsTheIdentityInTheReleaseNamespace(t *testing.T) {
	r, mints := scopedRunner(nil)
	out, err := r.HandleScoped(context.Background(), map[string]any{
		"image": "bitnami/kubectl:1.31", "command": "kubectl auth whoami",
		ScopedIdentityParam: "ops", "env_variables": map[string]any{"REGION": "eu"},
	})
	if err != nil {
		t.Fatalf("HandleScoped: %v", err)
	}
	if m, _ := out.(map[string]any); m["success"] != true {
		t.Fatalf("response = %v, want success", out)
	}
	if strings.Join(*mints, ",") != "ops" {
		t.Fatalf("mints = %v, want one for ops before the pod", *mints)
	}
	pod := createdPod(t, fakeOf(t, r))
	if pod.Namespace != "nb-agent" {
		t.Errorf("namespace = %q, want the release namespace", pod.Namespace)
	}
	if pod.Spec.ServiceAccountName != "team-ops" {
		t.Errorf("serviceAccountName = %q, want team-ops", pod.Spec.ServiceAccountName)
	}
	if m := pod.Spec.AutomountServiceAccountToken; m == nil || !*m {
		t.Errorf("automountServiceAccountToken = %v, want true", m)
	}
	c := pod.Spec.Containers[0]
	if c.Image != "bitnami/kubectl:1.31" {
		t.Errorf("image = %q", c.Image)
	}
	if len(c.EnvFrom) != 0 {
		t.Errorf("envFrom = %v, want none", c.EnvFrom)
	}
	if len(c.Env) != 1 || c.Env[0].Name != "REGION" || c.Env[0].Value != "eu" {
		t.Errorf("env = %v, want REGION=eu only", c.Env)
	}
}

func TestHandleScoped_Refusals(t *testing.T) {
	cases := []struct {
		name     string
		params   map[string]any
		mintErr  error
		wantCode int
		wantMsg  string
		wantMint bool
	}{
		{"no identity", map[string]any{}, nil, 400, "is required", false},
		{"non-string identity", map[string]any{ScopedIdentityParam: true}, nil, 400, "is required", false},
		{"namespace param", map[string]any{ScopedIdentityParam: "ops", "namespace": "shop"}, nil, 400, "namespace is not accepted", false},
		{"secret param", map[string]any{ScopedIdentityParam: "ops", "secret": "nb/creds"}, nil, 400, "secret is not accepted", false},
		{"cluster_access param", map[string]any{ScopedIdentityParam: "ops", "cluster_access": "write"}, nil, 400, "cluster_access is not accepted", false},
		{"wait over 24 hours", map[string]any{ScopedIdentityParam: "ops", "wait_threshold": 1441.0}, nil, 400, "wait_threshold is over the maximum", false},
		{"undeclared identity", map[string]any{ScopedIdentityParam: "nope"}, nil, 403, "not declared", false},
		{"identity without allowScripts", map[string]any{ScopedIdentityParam: "kube-only"}, nil, 403, "does not allow scripts", false},
		{"mint fails", map[string]any{ScopedIdentityParam: "ops"}, errors.New("serviceaccounts \"team-ops\" not found"), 403, "not found", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, mints := scopedRunner(tc.mintErr)
			p := map[string]any{"image": "busybox:1.36", "command": "echo hi"}
			for k, v := range tc.params {
				p[k] = v
			}
			out, err := r.HandleScoped(context.Background(), p)
			f := refusal(t, out, err)
			m := f.Body
			if f.Status != tc.wantCode || m["success"] != false || m["error_code"] != tc.wantCode {
				t.Fatalf("failure = %d %v; want %d with success=false error_code=%d", f.Status, m, tc.wantCode, tc.wantCode)
			}
			if msg, _ := m["msg"].(string); !strings.Contains(msg, tc.wantMsg) {
				t.Errorf("msg = %q, want it to contain %q", msg, tc.wantMsg)
			}
			if (len(*mints) > 0) != tc.wantMint {
				t.Errorf("mints = %v, want minted=%v", *mints, tc.wantMint)
			}
			if podCreated(fakeOf(t, r)) {
				t.Error("a pod was created for a refused request")
			}
		})
	}
}

func TestHandleScoped_EmptyOptionalParamsAreNotRefused(t *testing.T) {
	r, _ := scopedRunner(nil)
	out, _ := r.HandleScoped(context.Background(), map[string]any{
		"image": "busybox:1.36", "command": "echo hi", ScopedIdentityParam: "ops",
		"namespace": "", "secret": nil,
	})
	if m, _ := out.(map[string]any); m["success"] != true {
		t.Fatalf("response = %v, want success", out)
	}
}

func TestHandleScoped_NotSetUpRefuses(t *testing.T) {
	r, cs := newTestRunner(nil)
	out, err := r.HandleScoped(context.Background(), map[string]any{
		"image": "busybox:1.36", "command": "echo hi", ScopedIdentityParam: "ops",
	})
	if f := refusal(t, out, err); f.Status != 403 || f.Body["success"] != false || f.Body["error_code"] != 403 {
		t.Fatalf("failure = %d %v, want a 403 refusal", f.Status, f.Body)
	}
	if podCreated(cs) {
		t.Error("a pod was created")
	}
}
