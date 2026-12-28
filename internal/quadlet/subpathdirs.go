package quadlet

import (
	"fmt"
	"sort"

	corev1 "k8s.io/api/core/v1"

	"q8s/internal/names"
)

// NamedVolumeSubPath is one directory q8s has to create inside a named Podman
// volume before a container mounts it.
type NamedVolumeSubPath struct {
	Volume  string
	SubPath string
}

// NamedVolumeSubPaths returns the (volume, subPath) pairs the named-volume
// mounts of one container need. An empty container selects every container of
// the pod spec. owner overrides the emptyDir volume owner component; it is the
// Job or CronJob name for their single-container and pod shapes. Without an
// override the owner is derived from the pod the way the renderer derives it.
//
// The result mirrors writeContainerVolumes: only a persistentVolumeClaim that
// is a named volume and an emptyDir (or another non-bind volume source) produce
// a directory. A hostPath or a hostpath-class PVC is a bind mount and needs
// none. Pairs are unique and sorted by volume and subPath.
func NamedVolumeSubPaths(pod *corev1.Pod, container string, pvcMap map[string]*corev1.PersistentVolumeClaim, owner ...string) ([]NamedVolumeSubPath, error) {
	if pod == nil {
		return nil, fmt.Errorf("pod is required")
	}
	emptyDirOwner := emptyDirVolumeOwner(pod)
	if len(owner) > 0 && owner[0] != "" {
		emptyDirOwner = owner[0]
	}

	var mounts []namedVolumeSubPath
	found := container == ""
	for _, c := range AllContainers(&pod.Spec) {
		if container != "" && c.Name != container {
			continue
		}
		found = true
		for _, vol := range pod.Spec.Volumes {
			for _, vm := range c.VolumeMounts {
				if vm.Name != vol.Name {
					continue
				}
				subPath, err := volumeMountSubPath(vol, vm)
				if err != nil {
					return nil, err
				}
				if isEmptyDirShm(vol, vm.MountPath) {
					continue
				}
				switch {
				case vol.PersistentVolumeClaim != nil:
					if err := validateRefName("persistentVolumeClaim.claimName", vol.PersistentVolumeClaim.ClaimName); err != nil {
						return nil, err
					}
					if pvc, ok := pvcMap[vol.PersistentVolumeClaim.ClaimName]; ok {
						if mount, ok := pvcNamedVolumeSubPath(pvc, subPath); ok {
							mounts = addNamedVolumeSubPath(mounts, mount)
						}
					} else if subPath != "" {
						volumeName := names.EffectivePVCVolumeName(pod.Namespace, vol.PersistentVolumeClaim.ClaimName, "", false)
						mounts = addNamedVolumeSubPath(mounts, namedVolumeSubPath{volumeName: volumeName, volumeBase: volumeName, subPath: subPath})
					}
				case vol.ConfigMap != nil, vol.Secret != nil, vol.HostPath != nil:
					// Bind mounts, not named volumes.
				default:
					if err := validateRefName("volume.name", vol.Name); err != nil {
						return nil, err
					}
					if subPath != "" {
						volumeName := EmptyDirVolumeName(pod.Namespace, emptyDirOwner, vol.Name)
						mounts = addNamedVolumeSubPath(mounts, namedVolumeSubPath{volumeName: volumeName, subPath: subPath})
					}
				}
			}
		}
	}
	if !found {
		return nil, fmt.Errorf("container %q is not part of pod %s/%s", container, pod.Namespace, pod.Name)
	}

	sorted := make([]NamedVolumeSubPath, 0, len(mounts))
	for _, mount := range mounts {
		sorted = append(sorted, NamedVolumeSubPath{Volume: mount.volumeName, SubPath: mount.subPath})
	}
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Volume != sorted[j].Volume {
			return sorted[i].Volume < sorted[j].Volume
		}
		return sorted[i].SubPath < sorted[j].SubPath
	})
	return sorted, nil
}

// EmptyDirVolumeMode is one emptyDir named volume and the permission bits its
// directory should have. The pre hook applies the mode to the volume's
// mountpoint before the container starts.
type EmptyDirVolumeMode struct {
	Volume string
	Mode   int32
}

// EmptyDirVolumeModes returns the (volume, mode) pairs of the emptyDir volumes
// with a mode set that one container mounts. An empty container selects every
// container of the pod spec. owner overrides the emptyDir volume owner
// component, matching NamedVolumeSubPaths. Pairs are unique and sorted by
// volume name.
func EmptyDirVolumeModes(pod *corev1.Pod, container string, owner ...string) ([]EmptyDirVolumeMode, error) {
	if pod == nil {
		return nil, fmt.Errorf("pod is required")
	}
	if err := ValidateEmptyDirModes(&pod.Spec); err != nil {
		return nil, err
	}
	emptyDirOwner := emptyDirVolumeOwner(pod)
	if len(owner) > 0 && owner[0] != "" {
		emptyDirOwner = owner[0]
	}
	found := container == ""
	seen := make(map[string]bool)
	var modes []EmptyDirVolumeMode
	for _, c := range AllContainers(&pod.Spec) {
		if container != "" && c.Name != container {
			continue
		}
		found = true
		for _, vol := range pod.Spec.Volumes {
			if vol.EmptyDir == nil || vol.EmptyDir.Mode == nil {
				continue
			}
			for _, vm := range c.VolumeMounts {
				if vm.Name != vol.Name || isEmptyDirShm(vol, vm.MountPath) {
					continue
				}
				volumeName := EmptyDirVolumeName(pod.Namespace, emptyDirOwner, vol.Name)
				if seen[volumeName] {
					continue
				}
				seen[volumeName] = true
				modes = append(modes, EmptyDirVolumeMode{Volume: volumeName, Mode: *vol.EmptyDir.Mode})
			}
		}
	}
	if !found {
		return nil, fmt.Errorf("container %q is not part of pod %s/%s", container, pod.Namespace, pod.Name)
	}
	sort.SliceStable(modes, func(i, j int) bool { return modes[i].Volume < modes[j].Volume })
	return modes, nil
}
