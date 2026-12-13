package podrunner

import (
	"log/slog"
	"path"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/utils/ptr"
)

const (
	debugImageName           = "nudgebee-debug"
	openShiftSecurityVersion = "security.openshift.io/v1"
)

// rootSecurityContext returns the security context that runs the
// nudgebee-debug image as root, or nil to keep the image's own user. The image
// defaults to a non-root user, but tcpdump and nmap -sS need root. Other images
// are never changed, and OpenShift assigns the uid itself.
func (r *Runner) rootSecurityContext(image string) *corev1.SecurityContext {
	if !isDebugImage(image) || !r.knownNotOpenShift() {
		return nil
	}
	return &corev1.SecurityContext{RunAsUser: ptr.To(int64(0))}
}

func isDebugImage(image string) bool {
	name, _, _ := strings.Cut(path.Base(image), "@")
	name, _, _ = strings.Cut(name, ":")
	return name == debugImageName
}

// knownNotOpenShift is false when the lookup fails: on OpenShift a pod that asks
// for root can be refused, or admitted under the agent's privileged SCC.
func (r *Runner) knownNotOpenShift() bool {
	if cached := r.openShift.Load(); cached != nil {
		return !*cached
	}
	_, err := r.Client.Discovery().ServerResourcesForGroupVersion(openShiftSecurityVersion)
	if err != nil && !apierrors.IsNotFound(err) {
		slog.Warn("podrunner: OpenShift check failed, keeping the image's user", "err", err)
		return false
	}
	openShift := err == nil
	r.openShift.Store(&openShift)
	return !openShift
}

// refusedByAdmission reports whether the API server or an admission policy
// turned the pod down, as opposed to a name clash or a transport error.
func refusedByAdmission(err error) bool {
	return apierrors.IsForbidden(err) || apierrors.IsBadRequest(err) || apierrors.IsInvalid(err)
}
