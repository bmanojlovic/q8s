package server

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"q8s/internal/quadlet"
	"q8s/internal/volumeown"
)

// podFSGroup returns the pod's fsGroup when set and its effective
// fsGroupChangePolicy (Always when unset).
func podFSGroup(spec *corev1.PodSpec) (int64, corev1.PodFSGroupChangePolicy, bool) {
	if spec == nil || spec.SecurityContext == nil || spec.SecurityContext.FSGroup == nil {
		return 0, "", false
	}
	policy := corev1.FSGroupChangeAlways
	if spec.SecurityContext.FSGroupChangePolicy != nil {
		policy = *spec.SecurityContext.FSGroupChangePolicy
	}
	return *spec.SecurityContext.FSGroup, policy, true
}

// volumeOwnershipBinary is the q8s executable the rootless helper runs inside
// `podman unshare`. The unit renderer records the installed binary path in
// quadlet.HookBinary; tests and render-only callers fall back to the current
// process executable.
func volumeOwnershipBinary() (string, error) {
	if p := quadlet.HookBinary(); p != "" {
		return p, nil
	}
	p, err := os.Executable()
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("q8s executable path %q is not absolute", p)
	}
	return p, nil
}

// applyFSGroupVolume applies fsGroup gid and the kubelet mode bits to one
// volume directory. Rootful (including a rootful UserNS=auto pod, whose
// volumes are idmapped) can chown/chmod directly because host ids are the
// container ids. Rootless runs the hidden q8s volume-ownership subcommand
// inside `podman unshare`, where gid resolves to the mapped subgid.
func (s *Server) applyFSGroupVolume(ctx context.Context, path string, gid int64, readOnly bool, policy corev1.PodFSGroupChangePolicy) error {
	if path == "" || !filepath.IsAbs(path) {
		return fmt.Errorf("volume path %q is not absolute", path)
	}
	if gid < 0 {
		return fmt.Errorf("fsGroup %d is out of range", gid)
	}
	policy, err := volumeown.NormalizePolicy(policy)
	if err != nil {
		return err
	}
	kind := "writable"
	if readOnly {
		kind = "read-only"
	}
	if s.hookRootless() {
		exe, err := volumeOwnershipBinary()
		if err != nil {
			return err
		}
		_, err = s.hookPodman(ctx, "unshare", exe, "volume-ownership",
			"--gid", strconv.FormatInt(gid, 10),
			"--kind", kind,
			"--policy", string(policy),
			"--", path)
		if err != nil {
			return fmt.Errorf("apply fsGroup %d to %s: %w", gid, path, err)
		}
		return nil
	}
	if err := volumeown.Apply(path, gid, readOnly, policy); err != nil {
		return fmt.Errorf("apply fsGroup %d to %s: %w", gid, path, err)
	}
	return nil
}

// applyFileOwner sets the owner uid of one projected file and leaves its
// group unchanged. Rootless must chown inside the user namespace so the uid
// maps to the container uid and not a host uid.
func (s *Server) applyFileOwner(ctx context.Context, path string, uid int64) error {
	if path == "" || !filepath.IsAbs(path) {
		return fmt.Errorf("file path %q is not absolute", path)
	}
	if uid < 0 {
		return fmt.Errorf("file owner uid %d is out of range", uid)
	}
	if s.hookRootless() {
		if _, err := s.hookPodman(ctx, "unshare", "chown", "-h", "--", strconv.FormatInt(uid, 10), path); err != nil {
			return fmt.Errorf("chown %s to %d: %w", path, uid, err)
		}
		return nil
	}
	if err := os.Lchown(path, int(uid), -1); err != nil {
		return fmt.Errorf("chown %s to %d: %w", path, uid, err)
	}
	return nil
}

// applyProjectedFileOwner sets one projected file's owner uid under a bounded
// context. A failure is logged like a projected write failure.
func (s *Server) applyProjectedFileOwner(path string, uid int64) {
	ctx, cancel := context.WithTimeout(context.Background(), hookTimeout)
	defer cancel()
	if err := s.applyFileOwner(ctx, path, uid); err != nil {
		fmt.Printf("projected volume owner %s: %v\n", path, err)
	}
}

// applyProjectedFSGroup applies the pod's fsGroup to a projected volume
// directory after a write. Projected files are replaced atomically on refresh,
// so the walk runs after every write; fsGroupChangePolicy has no effect on
// ephemeral Secret/ConfigMap files in Kubernetes either.
func (s *Server) applyProjectedFSGroup(spec *corev1.PodSpec, dir string) {
	gid, _, ok := podFSGroup(spec)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), hookTimeout)
	defer cancel()
	if err := s.applyFSGroupVolume(ctx, dir, gid, true, corev1.FSGroupChangeAlways); err != nil {
		fmt.Printf("projected volume fsGroup %s: %v\n", dir, err)
	}
}

// ensureFSGroupEmptyDirVolumes creates the emptyDir volumes of an fsGroup pod
// with the fsGroup as the volume's gid option, before any other pre-start
// action creates them. Podman chowns a fresh named volume to the container's
// uid:gid on its first mount unless the volume was created with uid or gid
// options, which would undo the fsGroup group on the volume root. An existing
// volume is left as it is (--ignore).
func (s *Server) ensureFSGroupEmptyDirVolumes(ctx context.Context, target hookTarget) error {
	if target.Pod == nil {
		return nil
	}
	gid, _, ok := podFSGroup(&target.Pod.Spec)
	if !ok {
		return nil
	}
	mounted, err := target.mountedVolumes()
	if err != nil {
		return err
	}
	owner := target.emptyDirOwner
	if owner == "" {
		owner = quadlet.EmptyDirVolumeOwner(target.Pod)
	}
	for i := range target.Pod.Spec.Volumes {
		vol := &target.Pod.Spec.Volumes[i]
		if vol.EmptyDir == nil || !mounted[vol.Name] {
			continue
		}
		name := quadlet.EmptyDirVolumeName(target.Namespace, owner, vol.Name)
		if err := s.createFSGroupEmptyDir(ctx, name, gid); err != nil {
			return err
		}
		if s.emptyDirStillChowned(ctx, name) {
			// Created without the gid option (by an older q8s, or before the
			// pod had an fsGroup) and still empty: Podman keeps NeedsChown on
			// an empty volume and chowns its root to the container's uid and
			// primary gid on every mount, undoing the fsGroup. An empty
			// volume holds nothing, so recreate it with the option. A volume
			// still mounted by another container of the pod refuses the rm;
			// it is retried on the next start.
			if _, err := s.hookPodman(ctx, "volume", "rm", name); err != nil {
				fmt.Printf("fsGroup emptyDir %s: recreate: %v\n", name, err)
				continue
			}
			if err := s.createFSGroupEmptyDir(ctx, name, gid); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Server) createFSGroupEmptyDir(ctx context.Context, name string, gid int64) error {
	if _, err := s.hookPodman(ctx, "volume", "create", "--ignore", "--opt", "o=gid="+strconv.FormatInt(gid, 10), name); err != nil {
		return fmt.Errorf("create volume %s: %w", name, err)
	}
	return nil
}

// emptyDirStillChowned reports whether Podman would still chown the volume
// root on the next mount: NeedsChown is set, no uid/gid option was given and
// the volume is empty (Podman clears NeedsChown itself once a volume has
// content). Any error reading the state answers false, leaving the volume
// alone.
func (s *Server) emptyDirStillChowned(ctx context.Context, name string) bool {
	out, err := s.hookPodman(ctx, "volume", "inspect", "--format", "{{.NeedsChown}} {{index .Options \"o\"}} {{.Mountpoint}}", name)
	if err != nil {
		return false
	}
	fields := strings.SplitN(strings.TrimSpace(string(out)), " ", 3)
	if len(fields) != 3 || fields[0] != "true" || strings.Contains(fields[1], "gid=") || strings.Contains(fields[1], "uid=") {
		return false
	}
	mountpoint := fields[2]
	if !filepath.IsAbs(mountpoint) {
		return false
	}
	entries, err := os.ReadDir(mountpoint)
	return err == nil && len(entries) == 0
}

// ensureVolumeFSGroups applies the pod's fsGroup to every emptyDir and PVC
// volume source the unit's container mounts. hostPath volumes are never
// touched, matching Kubernetes; a hostpath-class PVC is a PVC and is touched.
// This runs in the pre-start hook after the volumes exist and their emptyDir
// modes are set.
func (s *Server) ensureVolumeFSGroups(ctx context.Context, target hookTarget) error {
	if target.Pod == nil {
		return nil
	}
	gid, policy, ok := podFSGroup(&target.Pod.Spec)
	if !ok {
		return nil
	}
	mounted, err := target.mountedVolumes()
	if err != nil {
		return err
	}
	emptyDirOwner := target.emptyDirOwner
	if emptyDirOwner == "" {
		emptyDirOwner = quadlet.EmptyDirVolumeOwner(target.Pod)
	}
	type volumeJob struct {
		sortKey  string
		volume   string // Podman named volume, empty for a hostpath PVC
		path     string // host path for a hostpath PVC
		emptyDir bool
	}
	var jobs []volumeJob
	seen := make(map[string]bool)
	for i := range target.Pod.Spec.Volumes {
		vol := &target.Pod.Spec.Volumes[i]
		if !mounted[vol.Name] {
			continue
		}
		var job volumeJob
		switch {
		case vol.EmptyDir != nil:
			volumeName := quadlet.EmptyDirVolumeName(target.Namespace, emptyDirOwner, vol.Name)
			job = volumeJob{sortKey: volumeName, volume: volumeName, emptyDir: true}
		case vol.PersistentVolumeClaim != nil:
			pvc, err := s.config.Store.GetPVC(target.Namespace, vol.PersistentVolumeClaim.ClaimName)
			if err != nil {
				continue
			}
			if pvcStorageClass(pvc) == quadlet.StorageClassHostPath {
				hostPath, ok := pvc.Annotations[quadlet.AnnotationHostPath]
				if !ok || hostPath == "" {
					return fmt.Errorf("PVC %s/%s uses storageClass %q but is missing annotation %s",
						pvc.Namespace, pvc.Name, quadlet.StorageClassHostPath, quadlet.AnnotationHostPath)
				}
				job = volumeJob{sortKey: hostPath, path: hostPath}
			} else {
				volumeName := quadlet.EffectivePVCVolumeName(pvc)
				job = volumeJob{sortKey: volumeName, volume: volumeName}
			}
		default:
			// Secret, ConfigMap, projected, downwardAPI and hostPath are not
			// set up here: the writer owns projected files and hostPath is
			// deliberately left alone.
			continue
		}
		if seen[job.sortKey] {
			continue
		}
		seen[job.sortKey] = true
		jobs = append(jobs, job)
	}
	sort.SliceStable(jobs, func(i, j int) bool { return jobs[i].sortKey < jobs[j].sortKey })
	for _, job := range jobs {
		if job.path != "" {
			if err := s.applyFSGroupVolume(ctx, job.path, gid, false, policy); err != nil {
				return err
			}
			continue
		}
		if job.volume == "" {
			continue
		}
		if job.emptyDir {
			if _, err := s.hookPodman(ctx, "volume", "create", "--ignore", job.volume); err != nil {
				return fmt.Errorf("create volume %s: %w", job.volume, err)
			}
		}
		out, err := s.hookPodman(ctx, "volume", "inspect", "--format", "{{.Mountpoint}}", job.volume)
		if err != nil {
			return fmt.Errorf("inspect volume %s: %w", job.volume, err)
		}
		mountpoint := strings.TrimSpace(string(out))
		if mountpoint == "" {
			return fmt.Errorf("volume %s has no mountpoint", job.volume)
		}
		if !filepath.IsAbs(mountpoint) {
			return fmt.Errorf("volume %s mountpoint %q is not absolute", job.volume, mountpoint)
		}
		if err := s.applyFSGroupVolume(ctx, mountpoint, gid, false, policy); err != nil {
			return err
		}
	}
	return nil
}

// mountedVolumes returns the volume names of the pod the target container
// actually mounts, skipping the memory-backed emptyDir at /dev/shm because it
// is rendered as ShmSize rather than a volume mount. An empty target container
// selects every container of the pod spec like EmptyDirVolumeModes.
func (t hookTarget) mountedVolumes() (map[string]bool, error) {
	if t.Pod == nil {
		return nil, nil
	}
	found := t.Container == ""
	mounted := make(map[string]bool)
	for _, c := range quadlet.AllContainers(&t.Pod.Spec) {
		if t.Container != "" && c.Name != t.Container {
			continue
		}
		found = true
		for _, vm := range c.VolumeMounts {
			for i := range t.Pod.Spec.Volumes {
				vol := &t.Pod.Spec.Volumes[i]
				if vol.Name != vm.Name {
					continue
				}
				if vol.EmptyDir != nil && vol.EmptyDir.Medium == corev1.StorageMediumMemory && vm.MountPath == "/dev/shm" {
					continue
				}
				mounted[vol.Name] = true
			}
		}
	}
	if !found {
		return nil, fmt.Errorf("container %q is not part of pod %s/%s", t.Container, t.Namespace, t.Name)
	}
	return mounted, nil
}
