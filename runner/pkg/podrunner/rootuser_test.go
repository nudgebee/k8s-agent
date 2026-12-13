package podrunner

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"
)

const testDebugImage = "ghcr.io/nudgebee/nudgebee-debug:0.4.0"

// createdUsers runs one script and returns the runAsUser of every pod create
// attempt; -1 means the pod left the user to the image.
func createdUsers(t *testing.T, r *Runner, image string, refuse func(*corev1.Pod) error) []int64 {
	t.Helper()
	cs, ok := r.Client.(interface {
		PrependReactor(verb, resource string, reaction k8stesting.ReactionFunc)
	})
	if !ok {
		t.Fatalf("client is not a fake: %T", r.Client)
	}
	users := []int64{}
	cs.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		pod := a.(k8stesting.CreateAction).GetObject().(*corev1.Pod)
		user := int64(-1)
		if sc := pod.Spec.Containers[0].SecurityContext; sc != nil && sc.RunAsUser != nil {
			user = *sc.RunAsUser
		}
		users = append(users, user)
		if refuse != nil {
			if err := refuse(pod); err != nil {
				return true, nil, err
			}
		}
		return false, nil, nil
	})
	if _, err := r.Handle(context.Background(), map[string]any{"image": image, "command": "true"}); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	return users
}

func assertUsers(t *testing.T, got []int64, want ...int64) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("pod create attempts = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("pod create attempts = %v, want %v", got, want)
		}
	}
}

func TestHandle_DebugImageRunsAsRootOffOpenShift(t *testing.T) {
	r, _ := newTestRunner(nil)
	assertUsers(t, createdUsers(t, r, testDebugImage, nil), 0)
}

func TestHandle_OtherImagesKeepTheirUser(t *testing.T) {
	for _, image := range []string{"bash:5", "example.com/nudgebee-debug/tool:1", "example.com/my-nudgebee-debug:1"} {
		r, _ := newTestRunner(nil)
		assertUsers(t, createdUsers(t, r, image, nil), -1)
	}
}

func TestHandle_DebugImageKeepsItsUserOnOpenShift(t *testing.T) {
	r, cs := newTestRunner(nil)
	cs.Resources = []*metav1.APIResourceList{{GroupVersion: openShiftSecurityVersion}}
	assertUsers(t, createdUsers(t, r, testDebugImage, nil), -1)
}

func TestHandle_FailedOpenShiftCheckKeepsUserAndIsNotCached(t *testing.T) {
	r, cs := newTestRunner(nil)
	failing := true
	cs.PrependReactor("get", "resource", func(k8stesting.Action) (bool, runtime.Object, error) {
		if failing {
			return true, nil, errors.New("api server unavailable")
		}
		return false, nil, nil
	})
	if r.rootSecurityContext(testDebugImage) != nil {
		t.Fatal("asked for root although the OpenShift check failed")
	}
	failing = false
	if r.rootSecurityContext(testDebugImage) == nil {
		t.Fatal("the failed check was cached")
	}
}

func TestHandle_RootRefusedByPolicyRetriesWithImageUser(t *testing.T) {
	r, _ := newTestRunner(nil)
	got := createdUsers(t, r, testDebugImage, func(pod *corev1.Pod) error {
		if pod.Spec.Containers[0].SecurityContext != nil {
			return apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, pod.Name, errors.New("running as root is not allowed"))
		}
		return nil
	})
	assertUsers(t, got, 0, -1)
}

func TestHandle_OtherCreateErrorsAreNotRetried(t *testing.T) {
	r, _ := newTestRunner(nil)
	got := createdUsers(t, r, testDebugImage, func(pod *corev1.Pod) error {
		return apierrors.NewAlreadyExists(schema.GroupResource{Resource: "pods"}, pod.Name)
	})
	assertUsers(t, got, 0)
}

func TestIsDebugImage(t *testing.T) {
	for image, want := range map[string]bool{
		"nudgebee-debug": true,
		"registry.nudgebee.com:5000/nudgebee-debug:0.4.0":  true,
		"ghcr.io/nudgebee/nudgebee-debug@sha256:abc":       true,
		"ghcr.io/nudgebee/nudgebee-debug:0.4.0@sha256:abc": true,
		"ghcr.io/nudgebee/nudgebee-debugger:0.4.0":         false,
		"": false,
	} {
		if got := isDebugImage(image); got != want {
			t.Errorf("isDebugImage(%q) = %v, want %v", image, got, want)
		}
	}
}
