package quadlet

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Extended resource names use the Kubernetes qualified-name syntax and must
// be domain prefixed. The reserved namespaces below are never extended
// resources: Kubernetes uses them for its own resources and for the
// requests.<resource> form of a native resource.
const (
	kubernetesResourceNamespace = "kubernetes.io"
	requestsResourcePrefix      = "requests."
)

// ValidateDeviceName checks an extended resource name from the q8s devices
// configuration. Only domain-prefixed names are accepted, and the reserved
// Kubernetes namespaces and the requests. prefix are refused.
func ValidateDeviceName(name string) error {
	if name == "" {
		return fmt.Errorf("device resource name must not be empty")
	}
	if strings.HasPrefix(name, requestsResourcePrefix) {
		return fmt.Errorf("device resource name %q must not use the reserved %s prefix", name, requestsResourcePrefix)
	}
	if msgs := validation.IsQualifiedName(name); len(msgs) > 0 {
		return fmt.Errorf("device resource name %q is not a valid Kubernetes resource name: %s", name, strings.Join(msgs, "; "))
	}
	parts := strings.Split(name, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return fmt.Errorf("device resource name %q must be a domain-prefixed name like example.com/device", name)
	}
	namespace := parts[0]
	if namespace == kubernetesResourceNamespace || strings.HasSuffix(namespace, "."+kubernetesResourceNamespace) {
		return fmt.Errorf("device resource name %q must not use the reserved %s namespace", name, namespace)
	}
	return nil
}

// ValidateDevicePath checks a host device path from the q8s devices
// configuration. The path is written into AddDevice=, so a newline, colon,
// whitespace or control character could corrupt the generated unit file.
func ValidateDevicePath(path string) error {
	if path == "" {
		return fmt.Errorf("device path must not be empty")
	}
	if !filepath.IsAbs(path) {
		return fmt.Errorf("device path %q must be absolute", path)
	}
	if !strings.HasPrefix(path, "/dev/") {
		return fmt.Errorf("device path %q must be below /dev/", path)
	}
	if filepath.Clean(path) != path {
		return fmt.Errorf("device path %q must be a clean path", path)
	}
	for _, r := range path {
		if r == ':' || unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("device path %q must not contain whitespace, ':' or control characters", path)
		}
	}
	return nil
}

// ValidateDevices checks every entry of the devices configuration. Entries are
// visited in name order so an invalid configuration always reports the same
// first error.
func ValidateDevices(devices map[string]string) error {
	names := make([]string, 0, len(devices))
	for name := range devices {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := ValidateDeviceName(name); err != nil {
			return err
		}
		if err := ValidateDevicePath(devices[name]); err != nil {
			return fmt.Errorf("device %q: %w", name, err)
		}
	}
	return nil
}

// containerRequestsDevice reports whether the container asks for exactly one
// of the named device. Kubernetes requires requests and limits to be equal for
// an extended resource; when only one of them is present it still counts.
func containerRequestsDevice(resources corev1.ResourceRequirements, name corev1.ResourceName) bool {
	limit, hasLimit := resources.Limits[name]
	request, hasRequest := resources.Requests[name]
	if !hasLimit && !hasRequest {
		return false
	}
	if hasLimit && limit.CmpInt64(1) != 0 {
		return false
	}
	if hasRequest && request.CmpInt64(1) != 0 {
		return false
	}
	return true
}

// writeDeviceResources emits AddDevice= for every configured device the
// container requests. nvidia.com/gpu keeps its CDI handling in writeGPUDevice
// and is never treated as a configured host device. The configured names are
// sorted so the generated unit is stable.
func writeDeviceResources(b *strings.Builder, resources corev1.ResourceRequirements, devices map[string]string) error {
	writeGPUDevice(b, resources.Limits)
	if len(devices) == 0 {
		return nil
	}
	names := make([]string, 0, len(devices))
	for name := range devices {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if corev1.ResourceName(name) == GPULimitResource {
			continue
		}
		if !containerRequestsDevice(resources, corev1.ResourceName(name)) {
			continue
		}
		path := devices[name]
		if err := ValidateDevicePath(path); err != nil {
			return fmt.Errorf("device %q: %w", name, err)
		}
		b.WriteString(fmt.Sprintf("AddDevice=%s\n", path))
	}
	return nil
}
