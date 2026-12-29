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
// its projected volume directories are keyed by, and the downward API facts
// its downwardAPI files resolve from.
type projectedVolumeTarget struct {
	namespace string
	workload  string
	spec      *corev1.PodSpec
	facts     downwardEnvFacts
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
			pod := s.materializeDeploymentInstance(dep, i)
			out = append(out, projectedVolumeTarget{
				namespace: dep.Namespace,
				workload:  quadlet.DeploymentInstanceName(dep.Name, i),
				spec:      &pod.Spec,
				facts:     s.downwardEnvFactsForPod(pod),
			})
		}
	}
	for _, pod := range s.config.Store.AllPods() {
		if isDeploymentOwned(pod) {
			continue
		}
		out = append(out, projectedVolumeTarget{namespace: pod.Namespace, workload: pod.Name, spec: &pod.Spec, facts: s.downwardEnvFactsForPod(pod)})
	}
	for _, job := range s.config.Store.AllJobs() {
		out = append(out, projectedVolumeTarget{
			namespace: job.Namespace,
			workload:  quadlet.JobEnvBaseName(job.Name),
			spec:      &job.Spec.Template.Spec,
			facts:     downwardEnvFactsForJob(job),
		})
	}
	for _, cj := range s.config.Store.AllCronJobs() {
		out = append(out, projectedVolumeTarget{
			namespace: cj.Namespace,
			workload:  quadlet.CronJobEnvBaseName(cj.Name),
			spec:      &cj.Spec.JobTemplate.Spec.Template.Spec,
			facts:     downwardEnvFactsForCronJob(cj),
		})
	}
	return out
}

// RestoreProjectedVolumes rewrites every projected Secret and ConfigMap
// volume directory for every stored workload. Like RestoreEnvFiles it runs on
// startup before READY, because the directories live below the tmpfs runtime
// directory and are wiped on reboot or restart. It also rewrites the virtual
// kube-root-ca.crt ConfigMap files of every namespace, so a changed CA
// certificate reaches plain configMap volumes on the next start.
func (s *Server) RestoreProjectedVolumes() {
	if s.config.ConfigDir == "" {
		return
	}
	for _, ns := range s.config.Store.Namespaces() {
		s.writeRootCAConfigMapFiles(ns.Name)
	}
	for _, target := range s.projectedVolumeTargets() {
		s.writeWorkloadProjectedVolumes(target.namespace, target.workload, target.spec, target.facts)
	}
}

// writeWorkloadProjectedVolumes writes every projected, downwardAPI, Secret
// or ConfigMap volume of one workload. Shared Secret and ConfigMap volumes are
// left to writeSecretFiles and writeConfigMapFiles, except for the virtual
// kube-root-ca.crt ConfigMap, whose files the server owns.
func (s *Server) writeWorkloadProjectedVolumes(namespace, workload string, spec *corev1.PodSpec, facts downwardEnvFacts) {
	if s.config.ConfigDir == "" || spec == nil {
		return
	}
	for i := range spec.Volumes {
		vol := &spec.Volumes[i]
		if vol.ConfigMap != nil && vol.ConfigMap.Name == kubeRootCAName {
			s.writeRootCAConfigMapFiles(namespace)
		}
		s.writeProjectedVolume(namespace, workload, spec, vol, facts)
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
			s.writeProjectedVolume(namespace, target.workload, target.spec, vol, target.facts)
		}
	}
}

// refreshDownwardAPIVolumesForPod rewrites the downwardAPI files of a stored
// Pod after its labels or annotations changed. It writes only volumes that
// project downwardAPI data and does not re-render or restart the Pod's units,
// so a label or annotation update is visible in the mounted files immediately.
func (s *Server) refreshDownwardAPIVolumesForPod(pod *corev1.Pod) {
	if s.config.ConfigDir == "" || pod == nil {
		return
	}
	facts := s.downwardEnvFactsForPod(pod)
	for i := range pod.Spec.Volumes {
		vol := &pod.Spec.Volumes[i]
		if !volumeProjectsDownwardAPI(vol) {
			continue
		}
		s.writeProjectedVolume(pod.Namespace, pod.Name, &pod.Spec, vol, facts)
	}
}

// volumeProjectsDownwardAPI reports whether vol contains a downwardAPI source.
func volumeProjectsDownwardAPI(vol *corev1.Volume) bool {
	if vol == nil {
		return false
	}
	if vol.DownwardAPI != nil {
		return true
	}
	if vol.Projected == nil {
		return false
	}
	for i := range vol.Projected.Sources {
		if vol.Projected.Sources[i].DownwardAPI != nil {
			return true
		}
	}
	return false
}

// volumeReferences reports whether vol reads the named Secret or ConfigMap,
// either as a plain volume or through a projected source.
func volumeReferences(vol *corev1.Volume, source, name string) bool {
	switch source {
	case "Secret":
		if vol.Secret != nil && vol.Secret.SecretName == name {
			return true
		}
		if vol.Projected != nil {
			for i := range vol.Projected.Sources {
				if secret := vol.Projected.Sources[i].Secret; secret != nil && secret.Name == name {
					return true
				}
			}
		}
	case "ConfigMap":
		if vol.ConfigMap != nil && vol.ConfigMap.Name == name {
			return true
		}
		if vol.Projected != nil {
			for i := range vol.Projected.Sources {
				if configMap := vol.Projected.Sources[i].ConfigMap; configMap != nil && configMap.Name == name {
					return true
				}
			}
		}
	}
	return false
}

// writeProjectedVolume materializes one projected volume below its
// per-workload directory. A missing source object is treated like the shared
// directory path is today: nothing is written, and the mount stays empty. A
// missing key listed in items is skipped the same way; there is no separate
// optional handling to invent here.
func (s *Server) writeProjectedVolume(namespace, workload string, spec *corev1.PodSpec, vol *corev1.Volume, facts downwardEnvFacts) {
	if s.config.ConfigDir == "" {
		return
	}
	if vol.Projected != nil || vol.DownwardAPI != nil {
		s.writeMultiSourceProjectedVolume(namespace, workload, spec, vol, facts)
		return
	}
	dir, projected := quadlet.VolumeHostDirForSpec(s.config.ConfigDir, namespace, workload, vol, spec)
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
		// name, all with the volume's effective mode and defaultUser.
		keys := make([]string, 0, len(data))
		for key := range data {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		mode := quadlet.ProjectedVolumeDefaultMode(vol)
		var defaultUser *int64
		if vol.Secret != nil {
			defaultUser = vol.Secret.DefaultUser
		} else if vol.ConfigMap != nil {
			defaultUser = vol.ConfigMap.DefaultUser
		}
		for _, key := range keys {
			items = append(items, quadlet.ProjectedVolumeItem{Key: key, Path: key, Mode: mode, User: defaultUser})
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
		if item.User != nil {
			s.applyProjectedFileOwner(target, *item.User)
		}
		live[target] = true
	}
	removeStaleProjectedFiles(dir, live)
	s.applyProjectedFSGroup(spec, dir)
}

// projectedVolumeFile is one file of a multi-source projected or downwardAPI
// volume, before it is written below the volume directory.
type projectedVolumeFile struct {
	data []byte
	mode os.FileMode
	user *int64
}

// writeMultiSourceProjectedVolume materializes a projected or downwardAPI
// volume. All sources merge into one directory; a later source wins when two
// sources name the same path, like Kubernetes. When any source is a Secret
// the directory follows the Secret permission rules.
func (s *Server) writeMultiSourceProjectedVolume(namespace, workload string, spec *corev1.PodSpec, vol *corev1.Volume, facts downwardEnvFacts) {
	dir, projected := quadlet.VolumeHostDirForSpec(s.config.ConfigDir, namespace, workload, vol, spec)
	if !projected {
		return
	}
	if quadlet.VolumeProjectsSecret(vol) {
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

	files := s.projectedVolumeFiles(namespace, spec, vol, facts)
	paths := make([]string, 0, len(files))
	for rel := range files {
		paths = append(paths, rel)
	}
	sort.Strings(paths)

	live := make(map[string]bool, len(paths))
	for _, rel := range paths {
		file := files[rel]
		target := filepath.Join(dir, filepath.FromSlash(rel))
		if relDir := filepath.Dir(filepath.FromSlash(rel)); relDir != "." {
			if err := ensureSubdir(dir, filepath.ToSlash(relDir), 0755); err != nil {
				fmt.Printf("projected volume subdir %s: %v\n", filepath.Dir(target), err)
				continue
			}
		}
		if err := fsutil.WriteFileAtomic(target, file.data, file.mode); err != nil {
			fmt.Printf("write projected volume %s: %v\n", target, err)
			continue
		}
		if file.user != nil {
			s.applyProjectedFileOwner(target, *file.user)
		}
		live[target] = true
	}
	removeStaleProjectedFiles(dir, live)
	s.applyProjectedFSGroup(spec, dir)
}

// projectedVolumeFiles builds the merged file plan of a projected or
// downwardAPI volume. Sources are applied in order, so a later source wins on
// a path collision. A serviceAccountToken source deliberately contributes no
// file: it only opts the pod in to the q8s workload credentials.
func (s *Server) projectedVolumeFiles(namespace string, spec *corev1.PodSpec, vol *corev1.Volume, facts downwardEnvFacts) map[string]projectedVolumeFile {
	files := make(map[string]projectedVolumeFile)
	mode := quadlet.ProjectedVolumeDefaultMode(vol)
	switch {
	case vol.DownwardAPI != nil:
		addDownwardAPIProjectionFiles(files, vol.DownwardAPI.Items, mode, vol.DownwardAPI.DefaultUser, spec, facts)
	case vol.Projected != nil:
		for i := range vol.Projected.Sources {
			source := &vol.Projected.Sources[i]
			switch {
			case source.Secret != nil:
				data, ok := s.secretData(namespace, source.Secret.Name)
				if !ok {
					continue
				}
				addKeyToPathFiles(files, data, source.Secret.Items, mode, vol.Projected.DefaultUser)
			case source.ConfigMap != nil:
				data, ok := s.configMapData(namespace, source.ConfigMap.Name)
				if !ok {
					continue
				}
				addKeyToPathFiles(files, data, source.ConfigMap.Items, mode, vol.Projected.DefaultUser)
			case source.DownwardAPI != nil:
				addDownwardAPIProjectionFiles(files, source.DownwardAPI.Items, mode, vol.Projected.DefaultUser, spec, facts)
			case source.ServiceAccountToken != nil:
				// Deliberate deviation from Kubernetes: q8s issues no bearer
				// token and writes no token file. This source is the pod's
				// opt-in to the workload mount and KUBECONFIG.
			default:
				// clusterTrustBundle and podCertificate are rejected by
				// validation; a stored legacy object contributes no file.
			}
		}
	}
	return files
}

// addKeyToPathFiles projects Secret or ConfigMap data into files. Without
// items every key becomes a file of its own name, as in Kubernetes.
func addKeyToPathFiles(files map[string]projectedVolumeFile, data map[string][]byte, items []corev1.KeyToPath, defaultMode os.FileMode, defaultUser *int64) {
	if len(items) == 0 {
		keys := make([]string, 0, len(data))
		for key := range data {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			rel, err := quadlet.ProjectedVolumeItemPath(key)
			if err != nil {
				continue
			}
			files[rel] = projectedVolumeFile{data: data[key], mode: defaultMode, user: defaultUser}
		}
		return
	}
	for _, item := range items {
		value, ok := data[item.Key]
		if !ok {
			continue
		}
		rel, err := quadlet.ProjectedVolumeItemPath(item.Path)
		if err != nil {
			continue
		}
		itemMode := defaultMode
		if item.Mode != nil {
			itemMode = os.FileMode(*item.Mode) & 0777
		}
		user := defaultUser
		if item.User != nil {
			user = item.User
		}
		files[rel] = projectedVolumeFile{data: value, mode: itemMode, user: user}
	}
}

// addDownwardAPIProjectionFiles resolves downwardAPI items from the same
// facts the env valueFrom.fieldRef code uses, so env and volume can never
// disagree. spec is needed for resourceFieldRef.
func addDownwardAPIProjectionFiles(files map[string]projectedVolumeFile, items []corev1.DownwardAPIVolumeFile, defaultMode os.FileMode, defaultUser *int64, spec *corev1.PodSpec, facts downwardEnvFacts) {
	for i := range items {
		item := &items[i]
		rel, err := quadlet.ProjectedVolumeItemPath(item.Path)
		if err != nil {
			continue
		}
		var value []byte
		switch {
		case item.FieldRef != nil:
			switch item.FieldRef.FieldPath {
			case downwardFieldMetadataLabelsMap:
				value = downwardMapFile(facts.labels)
			case downwardFieldMetadataAnnotationsMap:
				value = downwardMapFile(facts.annotations)
			default:
				resolved, err := downwardFieldRefValue(facts, item.FieldRef)
				if err != nil {
					continue
				}
				value = []byte(resolved)
			}
		case item.ResourceFieldRef != nil:
			resolved, err := downwardResourceFieldRefValue(spec, "", item.ResourceFieldRef)
			if err != nil {
				continue
			}
			value = []byte(resolved)
		default:
			continue
		}
		itemMode := defaultMode
		if item.Mode != nil {
			itemMode = os.FileMode(*item.Mode) & 0777
		}
		user := defaultUser
		if item.User != nil {
			user = item.User
		}
		files[rel] = projectedVolumeFile{data: value, mode: itemMode, user: user}
	}
}

// projectedVolumeData returns the Secret or ConfigMap payload a plain volume
// projects. ok is false when the source object does not exist.
func (s *Server) projectedVolumeData(namespace string, vol *corev1.Volume) (map[string][]byte, bool) {
	if vol.Secret != nil {
		return s.secretData(namespace, vol.Secret.SecretName)
	}
	if vol.ConfigMap != nil {
		return s.configMapData(namespace, vol.ConfigMap.Name)
	}
	return nil, false
}

// secretData returns a Secret's Data plus StringData the way the existing
// projected Secret path always has.
func (s *Server) secretData(namespace, name string) (map[string][]byte, bool) {
	sec, err := s.config.Store.GetSecret(namespace, name)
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
