package mutate

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func newRevertMutator(live map[string]any) (*Mutator, *dynamicfake.FakeDynamicClient) {
	dyn := dynamicfake.NewSimpleDynamicClient(workloadScheme(), &unstructured.Unstructured{Object: live})
	m := New(fake.NewClientset(), "", nil)
	m.SetDynamic(dyn)
	return m, dyn
}

func updatesSent(dyn *dynamicfake.FakeDynamicClient) []*unstructured.Unstructured {
	var out []*unstructured.Unstructured
	for _, a := range dyn.Actions() {
		if u, ok := a.(k8stesting.UpdateAction); ok {
			out = append(out, u.GetObject().(*unstructured.Unstructured))
		}
	}
	return out
}

// Both actions that take revert_paths refuse a path to a field that identifies
// the object, in every spelling a path can have, whether it writes or removes.
func TestRevert_RefusesIdentityPaths(t *testing.T) {
	paths := []string{
		"metadata.name", "metadata.namespace", "metadata.uid", "metadata.resourceVersion",
		"kind", "apiVersion", "metadata",
		".metadata.name", "Deployment.metadata.name", "Deployment.kind",
		"metadata['name']", `["metadata"]["name"]`, "metadata..name", "['kind']",
		"metadata.name.x",
	}
	for _, action := range []string{"revert_workload", "replace_workload"} {
		for _, path := range paths {
			for _, old := range []any{"other", nil} {
				m, dyn := newRevertMutator(livePodSpecObject())
				_, err := Handlers(m)[action](context.Background(), map[string]any{
					"kind": "Deployment", "name": "web", "namespace": "shop",
					"revert_paths": []any{
						map[string]any{"path": "spec.replicas", "old": float64(2)},
						map[string]any{"path": path, "old": old},
					},
				})
				if err == nil || !strings.Contains(err.Error(), "cannot change which object") {
					t.Errorf("%s %q old=%v: err = %v; want it refused", action, path, old, err)
				}
				if n := len(updatesSent(dyn)); n != 0 {
					t.Errorf("%s %q old=%v: sent %d updates; want none", action, path, old, n)
				}
			}
		}
	}
}

// The same field names elsewhere are ordinary fields a change can touch.
func TestRevert_AllowsSameNamesElsewhere(t *testing.T) {
	for _, path := range []string{
		"metadata.annotations.name",
		"metadata.annotations.kind",
		"metadata.labels.app.kubernetes.io/name",
		"spec.template.metadata.name",
		"spec.template.spec.containers[0].name",
		"spec.template.spec.volumeClaimTemplate.kind",
	} {
		m, dyn := newRevertMutator(livePodSpecObject())
		_, err := m.RevertWorkload(context.Background(), "Deployment", "shop", "web",
			[]RevertEntry{{Path: path, Old: "before", HasOld: true}})
		if err != nil {
			t.Errorf("%q: %v", path, err)
		}
		if n := len(updatesSent(dyn)); n != 1 {
			t.Errorf("%q: sent %d updates; want 1", path, n)
		}
	}
}

// Whatever the object in hand says, the update goes to the requested workload.
func TestRevertWorkload_UpdatesTheRequestedObject(t *testing.T) {
	m, dyn := newRevertMutator(livePodSpecObject())
	dyn.PrependReactor("get", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
		o := livePodSpecObject()
		o["kind"], o["apiVersion"] = "Other", "other/v1"
		o["metadata"] = map[string]any{"name": "other", "namespace": "elsewhere"}
		return true, &unstructured.Unstructured{Object: o}, nil
	})
	_, err := m.RevertWorkload(context.Background(), "deployment", "shop", "web",
		[]RevertEntry{{Path: "spec.replicas", Old: float64(2), HasOld: true}})
	if err != nil {
		t.Fatal(err)
	}
	sent := updatesSent(dyn)
	if len(sent) != 1 {
		t.Fatalf("sent %d updates; want 1", len(sent))
	}
	u := sent[0]
	got := []string{u.GetAPIVersion(), u.GetKind(), u.GetNamespace(), u.GetName()}
	want := []string{"apps/v1", "Deployment", "shop", "web"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("updated %v; want %v", got, want)
		}
	}
}
