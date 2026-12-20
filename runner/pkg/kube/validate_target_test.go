package kube

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

// newRecordingClient returns a Client backed by a real dynamic client, which
// builds the request path as it does in a cluster (the fake one does not), and
// the paths the API server was asked for.
func newRecordingClient(t *testing.T) (*Client, *[]string) {
	t.Helper()
	paths := []string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"List","metadata":{},"items":[]}`))
	}))
	t.Cleanup(srv.Close)
	dyn, err := dynamic.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return NewClient(dyn, nil), &paths
}

func TestReadHandlers_RefuseUnsafeTarget(t *testing.T) {
	bad := []string{"a/b", "../b", "a/../b", "/b", "..", "a..b", ".", "a%2fb"}
	for _, action := range []string{"get_resource", "get_resource_yaml", "list_resource_names"} {
		for _, param := range []string{"resource_type", "group", "version", "namespace", "name"} {
			values := []any{}
			for _, b := range bad {
				values = append(values, b)
				switch param {
				case "resource_type":
					values = append(values, "pods,"+b)
				case "namespace", "name":
					values = append(values, []any{b}, []any{"ok", b})
				}
			}
			for _, v := range values {
				c, paths := newRecordingClient(t)
				p := map[string]any{"version": "v1", "resource_type": "pods", param: v}
				_, err := Handlers(c, nil, "acct")[action](context.Background(), p)
				if err == nil || !strings.Contains(err.Error(), "invalid "+param) {
					t.Errorf("%s %s=%v: err = %v; want it refused", action, param, v, err)
				}
				if len(*paths) != 0 {
					t.Errorf("%s %s=%v: reached the API server: %v", action, param, v, *paths)
				}
			}
		}
	}
}

func TestReadHandlers_AllowRealTargets(t *testing.T) {
	tests := []struct {
		name   string
		params map[string]any
		want   string
	}{
		{"core", map[string]any{"version": "v1", "resource_type": "pods", "namespace": "shop"}, "/api/v1/namespaces/shop/pods"},
		{"dotted group", map[string]any{"group": "rbac.authorization.k8s.io", "version": "v1", "resource_type": "clusterroles", "name": "system:node"}, "/apis/rbac.authorization.k8s.io/v1/clusterroles"},
		{"dotted name", map[string]any{"group": "apiextensions.k8s.io", "version": "v1", "resource_type": "customresourcedefinitions", "name": "rollouts.argoproj.io"}, "/apis/apiextensions.k8s.io/v1/customresourcedefinitions"},
		{"kind", map[string]any{"kind": "Deployment", "name": "web", "namespace": "shop"}, "/apis/apps/v1/namespaces/shop/deployments"},
		{"lists", map[string]any{"version": "v1", "resource_type": "pods", "namespace": []any{"a", "b"}, "name": []any{"x", "y"}}, "/api/v1/pods"},
	}
	for _, tc := range tests {
		for _, action := range []string{"get_resource", "get_resource_yaml", "list_resource_names"} {
			c, paths := newRecordingClient(t)
			if _, err := Handlers(c, nil, "acct")[action](context.Background(), tc.params); err != nil {
				t.Errorf("%s %s: %v", action, tc.name, err)
			}
			if len(*paths) != 1 || (*paths)[0] != tc.want {
				t.Errorf("%s %s: asked for %v; want %s", action, tc.name, *paths, tc.want)
			}
		}
	}
}
