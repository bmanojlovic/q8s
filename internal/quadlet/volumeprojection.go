package quadlet

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// defaultProjectedVolumeMode is the file mode Kubernetes applies to a Secret
// or ConfigMap volume when neither items[].mode nor defaultMode says
// otherwise. It is also the mode that lets a volume keep the shared object
// directory (API default 420).
const defaultProjectedVolumeMode os.FileMode = 0644

// ProjectedVolumeItem is one file a projected per-workload volume writes.
type ProjectedVolumeItem struct {
	// Key is the Secret or ConfigMap data key.
	Key string
	// Path is the relative path below the projected directory.
	Path string
	// Mode is the file mode: the item mode, else defaultMode, else 0644.
	Mode os.FileMode
	// User is the optional owner uid: the item user, else defaultUser.
	User *int64
}

// volumeProjectionSource returns the items, defaultMode and defaultUser of a
// Secret or ConfigMap volume source. ok is false for every other volume type.
func volumeProjectionSource(vol *corev1.Volume) (items []corev1.KeyToPath, defaultMode *int32, defaultUser *int64, ok bool) {
	if vol == nil {
		return nil, nil, nil, false
	}
	switch {
	case vol.Secret != nil:
		return vol.Secret.Items, vol.Secret.DefaultMode, vol.Secret.DefaultUser, true
	case vol.ConfigMap != nil:
		return vol.ConfigMap.Items, vol.ConfigMap.DefaultMode, vol.ConfigMap.DefaultUser, true
	default:
		return nil, nil, nil, false
	}
}

// volumeHasExplicitUser reports whether a Secret or ConfigMap volume sets
// defaultUser or an item user. Such a volume needs its own per-workload
// directory because the owner uid belongs to one pod, not to the shared object.
func volumeHasExplicitUser(vol *corev1.Volume) bool {
	items, _, defaultUser, ok := volumeProjectionSource(vol)
	if !ok {
		return false
	}
	if defaultUser != nil {
		return true
	}
	for i := range items {
		if items[i].User != nil {
			return true
		}
	}
	return false
}

// volumeProjectedMode returns the effective mode of a projected volume: its
// defaultMode, else 0644.
func volumeProjectedMode(vol *corev1.Volume) os.FileMode {
	if vol != nil {
		switch {
		case vol.Projected != nil && vol.Projected.DefaultMode != nil:
			return os.FileMode(*vol.Projected.DefaultMode) & 0777
		case vol.Projected != nil:
			return defaultProjectedVolumeMode
		case vol.DownwardAPI != nil && vol.DownwardAPI.DefaultMode != nil:
			return os.FileMode(*vol.DownwardAPI.DefaultMode) & 0777
		case vol.DownwardAPI != nil:
			return defaultProjectedVolumeMode
		}
	}
	_, defaultMode, _, _ := volumeProjectionSource(vol)
	if defaultMode != nil {
		return os.FileMode(*defaultMode) & 0777
	}
	return defaultProjectedVolumeMode
}

// VolumeUsesProjection reports whether a volume needs its own projected
// directory. A projected or downwardAPI volume always does, because all its
// sources must merge into one directory. A Secret or ConfigMap volume needs
// one when it lists items, or its effective defaultMode is not 0644, or an
// item carries a mode; a plain volume keeps the shared per-object directory
// so existing Volume= lines and mounted pods do not change.
func VolumeUsesProjection(vol *corev1.Volume) bool {
	if vol == nil {
		return false
	}
	if vol.Projected != nil || vol.DownwardAPI != nil {
		return true
	}
	items, defaultMode, _, ok := volumeProjectionSource(vol)
	if !ok {
		return false
	}
	if len(items) > 0 || volumeHasExplicitUser(vol) {
		return true
	}
	if defaultMode != nil && os.FileMode(*defaultMode)&0777 != defaultProjectedVolumeMode {
		return true
	}
	return false
}

// VolumeUsesProjectionForSpec is VolumeUsesProjection plus the pod-level
// fsGroup rule: a plain Secret or ConfigMap volume in a pod with fsGroup gets
// a per-workload copy, because its group ownership and mode bits cannot be
// shared with another pod using a different fsGroup.
func VolumeUsesProjectionForSpec(vol *corev1.Volume, spec *corev1.PodSpec) bool {
	if VolumeUsesProjection(vol) {
		return true
	}
	if spec == nil || spec.SecurityContext == nil || spec.SecurityContext.FSGroup == nil {
		return false
	}
	_, _, _, ok := volumeProjectionSource(vol)
	return ok
}

// VolumeProjectsSecret reports whether a volume reads a Secret, either as a
// plain Secret volume or through a projected source. Such a volume follows
// the Secret directory permissions (0700 base and namespace directories)
// even when ConfigMap or downwardAPI sources share the same directory.
func VolumeProjectsSecret(vol *corev1.Volume) bool {
	if vol == nil {
		return false
	}
	if vol.Secret != nil {
		return true
	}
	if vol.Projected == nil {
		return false
	}
	for i := range vol.Projected.Sources {
		if vol.Projected.Sources[i].Secret != nil {
			return true
		}
	}
	return false
}

// VolumeHostDir returns the host directory a Secret, ConfigMap, projected or
// downwardAPI volume is bind-mounted from, and whether that directory is the
// projected per-workload one. It is the single place that decides shared
// versus projected, so the pod, Job and CronJob renderers and the server that
// writes the files agree.
//
// The shared directory keeps its historic path:
//
//	<configDir>/<namespace>/<object>
//	<secretDir>/<namespace>/<object>
//
// A projected volume lives at:
//
//	<base>/<namespace>/_vol/<workload>/<volume name>
//
// where base is configDir, or the sibling secrets directory when the volume
// contains a Secret (plain or projected), and workload is the generated
// pod/instance/job/cronjob name the rendered unit belongs to.
func VolumeHostDir(configDir, namespace, workload string, vol *corev1.Volume) (string, bool) {
	return VolumeHostDirForSpec(configDir, namespace, workload, vol, nil)
}

// VolumeHostDirForSpec is VolumeHostDir with the pod spec, so an fsGroup pod
// gets its own per-workload Secret or ConfigMap directory.
func VolumeHostDirForSpec(configDir, namespace, workload string, vol *corev1.Volume, spec *corev1.PodSpec) (string, bool) {
	if vol == nil || configDir == "" {
		return "", false
	}
	name := ""
	secret := VolumeProjectsSecret(vol)
	switch {
	case vol.Secret != nil:
		name = vol.Secret.SecretName
	case vol.ConfigMap != nil:
		name = vol.ConfigMap.Name
	case vol.Projected != nil, vol.DownwardAPI != nil:
		// A projected or downwardAPI volume always has its own per-workload
		// directory; there is no shared object directory to fall back to.
	default:
		return "", false
	}
	base := configDir
	if secret {
		base = filepath.Join(filepath.Dir(configDir), "secrets")
	}
	if !VolumeUsesProjectionForSpec(vol, spec) || workload == "" {
		if name == "" {
			return "", false
		}
		if secret {
			return filepath.Join(base, namespace, name), false
		}
		// Keep the historic ConfigMap rendering byte-identical, including
		// any trailing slash in configDir.
		return fmt.Sprintf("%s/%s/%s", base, namespace, name), false
	}
	// namespace, workload and the volume name are path elements: refuse
	// anything that is not a plain label rather than build a path that
	// could leave the workload's directory.
	if validateRefName("namespace", namespace) != nil || !safePathElement(workload) || validateRefName("volume.name", vol.Name) != nil {
		return "", false
	}
	return filepath.Join(base, namespace, "_vol", workload, vol.Name), true
}

// ProjectedVolumeDefaultMode returns the effective file mode of a projected,
// downwardAPI or per-workload Secret/ConfigMap volume: its defaultMode, else
// 0644.
func ProjectedVolumeDefaultMode(vol *corev1.Volume) os.FileMode {
	return volumeProjectedMode(vol)
}

// ProjectedVolumeItems returns the files a plain Secret or ConfigMap volume
// materializes, in item order. The caller must only use it when
// VolumeUsesProjection is true; the result is empty otherwise. A projected or
// downwardAPI volume merges several sources, so the server builds its file
// plan from the individual sources instead.
func ProjectedVolumeItems(vol *corev1.Volume) []ProjectedVolumeItem {
	items, _, defaultUser, ok := volumeProjectionSource(vol)
	if !ok {
		return nil
	}
	mode := volumeProjectedMode(vol)
	out := make([]ProjectedVolumeItem, 0, len(items))
	for _, item := range items {
		itemMode := mode
		if item.Mode != nil {
			itemMode = os.FileMode(*item.Mode) & 0777
		}
		user := defaultUser
		if item.User != nil {
			user = item.User
		}
		out = append(out, ProjectedVolumeItem{Key: item.Key, Path: item.Path, Mode: itemMode, User: user})
	}
	return out
}

// ProjectedVolumeItemPath validates an items[].path and returns its cleaned
// relative form. Kubernetes rejects an empty or absolute path and any path
// that escapes the volume directory; the writer refuses them too, because a
// stored object can predate admission validation.
func ProjectedVolumeItemPath(value string) (string, error) {
	if value == "" {
		return "", fmt.Errorf("items[].path must not be empty")
	}
	if filepath.IsAbs(value) || strings.HasPrefix(value, "/") {
		return "", fmt.Errorf("items[].path %q must be relative", value)
	}
	for _, part := range strings.Split(value, "/") {
		if part == ".." {
			return "", fmt.Errorf("items[].path %q must not contain a .. element", value)
		}
	}
	cleaned := path.Clean(value)
	if cleaned == "." || cleaned == "" || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("items[].path %q is invalid", value)
	}
	return cleaned, nil
}

// volumeSourcePath appends a validated subPath to a bind-mount source. An
// empty subPath keeps the source byte-identical. subPath is relative and clean
// (ValidateSubPath), so filepath.Join cannot leave the source directory.
func volumeSourcePath(source, subPath string) string {
	if subPath == "" {
		return source
	}
	return filepath.Join(source, subPath)
}

// writeVolumeSourceLine emits the bind mount for a Secret or ConfigMap
// volume. Shared volumes keep their historic directory; projected volumes
// point at the per-workload directory. Both come from VolumeHostDir. A
// subPath selects one entry below that directory, exactly as Kubernetes
// resolves a ConfigMap or Secret subPath below the volume root.
func writeVolumeSourceLine(b *strings.Builder, configDir, namespace, workload string, vol *corev1.Volume, mountPath, subPath string, userNS bool, bindOptions []string, spec *corev1.PodSpec) {
	if ValidateBindMountOptions("mount bindMountOptions", bindOptions) != nil {
		return
	}
	dir, _ := VolumeHostDirForSpec(configDir, namespace, workload, vol, spec)
	if dir == "" {
		return
	}
	b.WriteString(fmt.Sprintf("Volume=%s:%s%s\n", volumeSourcePath(dir, subPath), mountPath, volumeOptions(true, "z", userNS, bindOptions)))
}

// safePathElementRE matches a generated workload name (it may carry the "_"
// and "__job" parts of the generated names): one path element, never "." or
// "..", no separator.
var safePathElementRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func safePathElement(value string) bool {
	return len(value) <= 253 && safePathElementRE.MatchString(value) && !strings.Contains(value, "..")
}

// validateProjectedVolumeName refuses a Secret or ConfigMap volume whose name
// cannot be a path element of its projected directory. The renderers call it
// so such a volume fails the render instead of silently losing its mount.
func validateProjectedVolumeName(vol *corev1.Volume, specs ...*corev1.PodSpec) error {
	var spec *corev1.PodSpec
	if len(specs) > 0 {
		spec = specs[0]
	}
	if !VolumeUsesProjectionForSpec(vol, spec) {
		return nil
	}
	return validateRefName("volume.name", vol.Name)
}
