package scanners

import (
	"fmt"
	"path"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// allowedHostPaths are the only node paths a scan Job may mount, always
// read-only. They are the paths a CIS benchmark of the node reads: kubelet,
// etcd, scheduler and controller-manager state, systemd units, Kubernetes and
// CNI config, and CNI binaries. A requested path must match one exactly (a
// trailing slash aside); "." and ".." segments are refused.
var allowedHostPaths = map[string]bool{
	"/var/lib/etcd":                    true,
	"/var/lib/kubelet":                 true,
	"/var/lib/kube-scheduler":          true,
	"/var/lib/kube-controller-manager": true,
	"/etc/systemd":                     true,
	"/lib/systemd":                     true,
	"/srv/kubernetes":                  true,
	"/etc/kubernetes":                  true,
	"/usr/local/mount-from-host/bin":   true,
	"/etc/cni/net.d":                   true,
	"/opt/cni/bin":                     true,
}

// DefaultNodeAccessImages are the image repositories that may run with node
// access when the agent is not configured otherwise (SCANNER_NODE_ACCESS_IMAGES
// unset): the CIS node benchmark image the server sends.
var DefaultNodeAccessImages = map[string]struct{}{"ghcr.io/nudgebee/kube-bench": {}}

// validatePodSettings refuses a JobSpec whose pod settings would give the scan
// pod more of the node than a scan needs. A scan request is not trusted to be
// safe just because it arrived: the pod runs on a customer node, so the agent
// decides what it may touch there.
//
// Allowed: a pinned node, running as any user inside the container, emptyDir
// volumes, and node access: hostPID and the read-only host paths in
// allowedHostPaths. Node access is allowed only to an image from
// nodeAccessImages (repository, any tag or digest), with no init containers;
// BuildJob also drops every capability of such a pod but DAC_OVERRIDE. Without that, any image
// sent with the benchmark's settings could read the kubelet's credentials and
// the volumes of every pod on the node.
//
// Refused: privileged containers, the host network, any other volume type,
// any other host path, a writable host path mount, and init containers that
// raise their own privileges, bind host ports or read Secrets/ConfigMaps
// through their environment.
//
// The error names the setting, so the caller can see what to change.
func validatePodSettings(spec JobSpec, nodeAccessImages map[string]struct{}) error {
	if spec.Privileged {
		return fmt.Errorf("privileged is not allowed")
	}
	if spec.HostNetwork {
		return fmt.Errorf("host_network is not allowed")
	}

	hostPathVolumes := map[string]bool{}
	for i, v := range spec.Volumes {
		other := v.VolumeSource
		other.EmptyDir = nil
		other.HostPath = nil
		if other != (corev1.VolumeSource{}) {
			return fmt.Errorf("volumes[%d] (%q): only emptyDir and allowed hostPath volumes are allowed", i, v.Name)
		}
		if v.HostPath == nil {
			continue
		}
		if v.EmptyDir != nil {
			return fmt.Errorf("volumes[%d] (%q): a volume may not set both emptyDir and hostPath", i, v.Name)
		}
		// The path must already be in clean form (a trailing slash aside): the
		// node resolves symlinks before "..", so a cleaned "a/link/.." can
		// name a different directory than the one checked.
		p := v.HostPath.Path
		if strings.TrimSuffix(p, "/") != path.Clean(p) || !allowedHostPaths[path.Clean(p)] {
			return fmt.Errorf("volumes[%d] (%q): hostPath %q is not allowed", i, v.Name, p)
		}
		// No type, or Directory: the *OrCreate types make the kubelet create
		// the path on the node, and the others mount sockets and devices.
		if t := v.HostPath.Type; t != nil && *t != corev1.HostPathUnset && *t != corev1.HostPathDirectory {
			return fmt.Errorf("volumes[%d] (%q): hostPath type %q is not allowed", i, v.Name, *t)
		}
		hostPathVolumes[v.Name] = true
	}

	if nodeAccess(spec) {
		if !imageAllowed(spec.Image, nodeAccessImages) {
			return fmt.Errorf("image %q may not run with host_pid or a hostPath volume: its repository is not in the agent's node access images (SCANNER_NODE_ACCESS_IMAGES)", spec.Image)
		}
		if len(spec.InitContainers) > 0 {
			return fmt.Errorf("init_containers are not allowed with host_pid or a hostPath volume")
		}
	}

	if err := checkMounts("volume_mounts", spec.VolumeMounts, hostPathVolumes); err != nil {
		return err
	}
	// Init containers never see a host path: a pod with one has none (above).
	for i, c := range spec.InitContainers {
		field := fmt.Sprintf("init_containers[%d] (%q)", i, c.Name)
		if err := checkInitContainer(field, c); err != nil {
			return err
		}
	}
	return nil
}

// checkMounts refuses a writable mount of a host path volume.
func checkMounts(field string, mounts []corev1.VolumeMount, hostPathVolumes map[string]bool) error {
	for i, m := range mounts {
		if !hostPathVolumes[m.Name] {
			continue
		}
		if !m.ReadOnly {
			return fmt.Errorf("%s[%d] (%q): a hostPath volume must be mounted readOnly", field, i, m.Name)
		}
		// BuildJob makes these mounts recursively read-only, which needs no
		// mount propagation.
		if m.MountPropagation != nil && *m.MountPropagation != corev1.MountPropagationNone {
			return fmt.Errorf("%s[%d] (%q): mountPropagation is not allowed on a hostPath volume", field, i, m.Name)
		}
	}
	return nil
}

// checkInitContainer refuses the init container settings that reach past the
// container itself. The securityContext may set only the user and group to
// run as, runAsNonRoot, readOnlyRootFilesystem, allowPrivilegeEscalation:
// false and dropped capabilities.
func checkInitContainer(field string, c corev1.Container) error {
	for i, p := range c.Ports {
		if p.HostPort != 0 || p.HostIP != "" {
			return fmt.Errorf("%s.ports[%d]: hostPort is not allowed", field, i)
		}
	}
	for _, e := range c.Env {
		if e.ValueFrom != nil {
			return fmt.Errorf("%s.env %q: valueFrom is not allowed", field, e.Name)
		}
	}
	if len(c.EnvFrom) > 0 {
		return fmt.Errorf("%s.envFrom is not allowed", field)
	}
	sc := c.SecurityContext
	if sc == nil {
		return nil
	}
	if sc.Privileged != nil && *sc.Privileged {
		return fmt.Errorf("%s.securityContext.privileged is not allowed", field)
	}
	if sc.AllowPrivilegeEscalation != nil && *sc.AllowPrivilegeEscalation {
		return fmt.Errorf("%s.securityContext.allowPrivilegeEscalation: true is not allowed", field)
	}
	if sc.Capabilities != nil && len(sc.Capabilities.Add) > 0 {
		return fmt.Errorf("%s.securityContext.capabilities.add is not allowed", field)
	}
	rest := *sc
	rest.RunAsUser = nil
	rest.RunAsGroup = nil
	rest.RunAsNonRoot = nil
	rest.ReadOnlyRootFilesystem = nil
	rest.AllowPrivilegeEscalation = nil
	rest.Privileged = nil
	rest.Capabilities = nil
	if rest != (corev1.SecurityContext{}) {
		return fmt.Errorf("%s.securityContext: only runAsUser, runAsGroup, runAsNonRoot, readOnlyRootFilesystem, allowPrivilegeEscalation: false and capabilities.drop are allowed", field)
	}
	return nil
}

// nodeAccess reports whether the spec reaches the node: hostPID or a hostPath
// volume.
func nodeAccess(spec JobSpec) bool {
	if spec.HostPID {
		return true
	}
	for _, v := range spec.Volumes {
		if v.HostPath != nil {
			return true
		}
	}
	return false
}

// imageAllowed reports whether image's repository, without tag or digest, is
// one of allowed (also compared without tag or digest, or a trailing slash).
// Repositories are compared lowercased: registry hosts are case-insensitive and
// repository paths are lowercase.
func imageAllowed(image string, allowed map[string]struct{}) bool {
	repo := imageRepository(image)
	if repo == "" {
		return false
	}
	for a := range allowed {
		if strings.TrimSuffix(imageRepository(a), "/") == repo {
			return true
		}
	}
	return false
}

// imageRepository strips the digest and tag from an image reference:
// "registry:5000/team/app:v1@sha256:..." → "registry:5000/team/app".
func imageRepository(ref string) string {
	ref = strings.ToLower(strings.TrimSpace(ref))
	if i := strings.Index(ref, "@"); i >= 0 {
		ref = ref[:i]
	}
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		ref = ref[:i]
	}
	return ref
}
