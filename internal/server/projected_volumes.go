package server

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"q8s/internal/fsutil"
	"q8s/internal/quadlet"
)

// projectedVolumeTarget is one workload spec plus the generated workload name
// its projected volume directories are keyed by.
type projectedVolumeTarget struct {
	namespace string
	workload  string
	spec      *corev1.PodSpec
}

// ensureDir creates path with mode and also fixes the mode of an existing
// directory, because MkdirAll leaves one alone.
func ensureDir(path string, mode os.FileMode) error {
	if err := os.MkdirAll(path, mode); err != nil {
		return err
	}
	return os.Chmod(path, mode)
}

// ensureSecretParents creates the Secret base and namespace directories 0700.
// Only the per-object and per-workload directories below them are world
// traversable, so other host users cannot reach Secret files.
func ensureSecretParents(secretDir, namespace string) error {
	if err := ensureDir(secretDir, 0700); err != nil {
		return err
	}
	return ensureDir(filepath.Join(secretDir, namespace), 0700)
}

// ensureSubdir creates every component of rel below root with mode and also
// fixes the mode of an existing component. MkdirAll alone would let the
// process umask decide, which could leave an items subdirectory unreadable to
// the container user.
func ensureSubdir(root, rel string, mode os.FileMode) error {
	current := root
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." {
			continue
		}
		current = filepath.Join(current, part)
		if err := ensureDir(current, mode); err != nil {
			return err
		}
	}
	return nil
}

// projectedVolumeTargets returns every stored workload in the form the
// renderer and the projected-volume writer agree on. Deployment replicas are
// represented by their generated instance names; a stored instance Pod is
// skipped so it is not written twice.
func (s *Server) projectedVolumeTargets() []projectedVolumeTarget {
	var out []projectedVolumeTarget
	for _, dep := range s.config.Store.AllDeployments() {
		for i := int32(0); i < deploymentReplicas(dep); i++ {
			out = append(out, projectedVolumeTarget{
				namespace: dep.Namespace,
				workload:  quadlet.DeploymentInstanceName(dep.Name, i),
				spec:      &dep.Spec.Template.Spec,
			})
		}
	}
	for _, pod := range s.config.Store.AllPods() {
		if isDeploymentOwned(pod) {
			continue
		}
		out = append(out, projectedVolumeTarget{namespace: pod.Namespace, workload: pod.Name, spec: &pod.Spec})
	}
	for _, job := range s.config.Store.AllJobs() {
		out = append(out, projectedVolumeTarget{
			namespace: job.Namespace,
			workload:  quadlet.JobEnvBaseName(job.Name),
			spec:      &job.Spec.Template.Spec,
		})
	}
	for _, cj := range s.config.Store.AllCronJobs() {
		out = append(out, projectedVolumeTarget{
			namespace: cj.Namespace,
			workload:  quadlet.CronJobEnvBaseName(cj.Name),
			spec:      &cj.Spec.JobTemplate.Spec.Template.Spec,
		})
	}
	return out
}

// RestoreProjectedVolumes rewrites every projected Secret and ConfigMap
// volume directory for every stored workload. Like RestoreEnvFiles it runs on
// startup before READY, because the directories live below the tmpfs runtime
// directory and are wiped on reboot or restart.
func (s *Server) RestoreProjectedVolumes() {
	if s.config.ConfigDir == "" {
		return
	}
	for _, target := range s.projectedVolumeTargets() {
		s.writeWorkloadProjectedVolumes(target.namespace, target.workload, target.spec)
	}
}

// writeWorkloadProjectedVolumes writes every projected Secret or ConfigMap
// volume of one workload. Shared volumes are left to writeSecretFiles and
// writeConfigMapFiles.
func (s *Server) writeWorkloadProjectedVolumes(namespace, workload string, spec *corev1.PodSpec) {
	if s.config.ConfigDir == "" || spec == nil {
		return
	}
	for i := range spec.Volumes {
		s.writeProjectedVolume(namespace, workload, &spec.Volumes[i])
	}
}

// refreshProjectedVolumes rewrites the projected directories of every
// workload that references the named Secret (source "Secret") or ConfigMap
// (source "ConfigMap"), after its content changed.
func (s *Server) refreshProjectedVolumes(source, namespace, name string) {
	if s.config.ConfigDir == "" {
		return
	}
	for _, target := range s.projectedVolumeTargets() {
		if target.namespace != namespace {
			continue
		}
		for i := range target.spec.Volumes {
			vol := &target.spec.Volumes[i]
			if !volumeReferences(vol, source, name) {
				continue
			}
			s.writeProjectedVolume(namespace, target.workload, vol)
		}
	}
}

// volumeReferences reports whether vol reads the named Secret or ConfigMap.
func volumeReferences(vol *corev1.Volume, source, name string) bool {
	switch source {
	case "Secret":
		return vol.Secret != nil && vol.Secret.SecretName == name
	case "ConfigMap":
		return vol.ConfigMap != nil && vol.ConfigMap.Name == name
	default:
		return false
	}
}

// writeProjectedVolume materializes one projected volume below its
// per-workload directory. A missing source object is treated like the shared
// directory path is today: nothing is written, and the mount stays empty. A
// missing key listed in items is skipped the same way; there is no separate
// optional handling to invent here.
func (s *Server) writeProjectedVolume(namespace, workload string, vol *corev1.Volume) {
	if s.config.ConfigDir == "" {
		return
	}
	dir, projected := quadlet.VolumeHostDir(s.config.ConfigDir, namespace, workload, vol)
	if !projected {
		return
	}
	data, ok := s.projectedVolumeData(namespace, vol)
	if !ok {
		return
	}
	if vol.Secret != nil {
		if err := ensureSecretParents(s.secretBaseDir(), namespace); err != nil {
			fmt.Printf("projected secret dir %s/%s: %v\n", namespace, workload, err)
			return
		}
	} else {
		if err := os.MkdirAll(filepath.Join(s.config.ConfigDir, namespace), 0755); err != nil {
			fmt.Printf("projected configmap dir %s/%s: %v\n", namespace, workload, err)
			return
		}
	}
	// From _vol down every directory is 0755, so a non-root container user
	// can traverse to the projected files.
	for _, d := range []string{filepath.Dir(filepath.Dir(dir)), filepath.Dir(dir), dir} {
		if err := ensureDir(d, 0755); err != nil {
			fmt.Printf("projected volume dir %s: %v\n", d, err)
			return
		}
	}

	items := quadlet.ProjectedVolumeItems(vol)
	if len(items) == 0 {
		// A projected volume without items projects every key at its own
		// name, all with the volume's effective mode.
		keys := make([]string, 0, len(data))
		for key := range data {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		mode := quadlet.ProjectedVolumeDefaultMode(vol)
		for _, key := range keys {
			items = append(items, quadlet.ProjectedVolumeItem{Key: key, Path: key, Mode: mode})
		}
	}

	live := make(map[string]bool)
	for _, item := range items {
		value, ok := data[item.Key]
		if !ok {
			continue
		}
		rel, err := quadlet.ProjectedVolumeItemPath(item.Path)
		if err != nil {
			fmt.Printf("projected volume %s: %v\n", dir, err)
			continue
		}
		target := filepath.Join(dir, filepath.FromSlash(rel))
		if relDir := filepath.Dir(filepath.FromSlash(rel)); relDir != "." {
			if err := ensureSubdir(dir, filepath.ToSlash(relDir), 0755); err != nil {
				fmt.Printf("projected volume subdir %s: %v\n", filepath.Dir(target), err)
				continue
			}
		}
		if err := fsutil.WriteFileAtomic(target, value, item.Mode); err != nil {
			fmt.Printf("write projected volume %s: %v\n", target, err)
			continue
		}
		live[target] = true
	}
	removeStaleProjectedFiles(dir, live)
}

// projectedVolumeData returns the Secret or ConfigMap payload a volume
// projects. ok is false when the source object does not exist.
func (s *Server) projectedVolumeData(namespace string, vol *corev1.Volume) (map[string][]byte, bool) {
	if vol.Secret != nil {
		sec, err := s.config.Store.GetSecret(namespace, vol.Secret.SecretName)
		if err != nil {
			return nil, false
		}
		data := make(map[string][]byte, len(sec.Data)+len(sec.StringData))
		for k, v := range sec.Data {
			data[k] = v
		}
		for k, v := range sec.StringData {
			if _, exists := data[k]; !exists {
				data[k] = []byte(v)
			}
		}
		return data, true
	}
	if vol.ConfigMap != nil {
		cm, err := s.config.Store.GetConfigMap(namespace, vol.ConfigMap.Name)
		if err != nil {
			return nil, false
		}
		data := make(map[string][]byte, len(cm.Data)+len(cm.BinaryData))
		for k, v := range cm.Data {
			data[k] = []byte(v)
		}
		for k, v := range cm.BinaryData {
			data[k] = v
		}
		return data, true
	}
	return nil, false
}

// removeStaleProjectedFiles deletes files below a projected volume that no
// current item names, then prunes the directories left empty. It mirrors
// removeStaleSecretFiles, including leaving hidden files alone so an atomic
// write's temporary file is never mistaken for an item.
func removeStaleProjectedFiles(dir string, live map[string]bool) {
	var dirs []string
	_ = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() {
			if path != dir {
				dirs = append(dirs, path)
			}
			return nil
		}
		if live[path] || strings.HasPrefix(entry.Name(), ".") {
			return nil
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			fmt.Printf("remove projected file %s: %v\n", path, err)
		}
		return nil
	})
	// Deepest first, so a removed file's now-empty parents go too.
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i]) > len(dirs[j]) })
	for _, d := range dirs {
		_ = os.Remove(d)
	}
}

// removeProjectedVolumes removes every projected directory a deleted workload
// owns, in both the Secret and ConfigMap trees.
func (s *Server) removeProjectedVolumes(namespace, workload string) {
	if workload == "" {
		return
	}
	if secretDir := s.secretBaseDir(); secretDir != "" {
		dir := filepath.Join(secretDir, namespace, "_vol", workload)
		if err := os.RemoveAll(dir); err != nil {
			fmt.Printf("remove projected secret dir %s: %v\n", dir, err)
		}
	}
	if s.config.ConfigDir != "" {
		dir := filepath.Join(s.config.ConfigDir, namespace, "_vol", workload)
		if err := os.RemoveAll(dir); err != nil {
			fmt.Printf("remove projected configmap dir %s: %v\n", dir, err)
		}
	}
}
