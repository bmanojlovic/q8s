package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"

	"q8s/internal/names"
	"q8s/internal/quadlet"
)

const (
	podmanVolumeManagedByKey = "app.kubernetes.io/managed-by"
	podmanVolumeManagedByVal = "q8s"

	podmanVolumeTimeout = 10 * time.Second
)

// podmanVolumeInfo is the subset of `podman volume inspect` and
// `podman volume ls --format json` this server needs.
type podmanVolumeInfo struct {
	Name      string            `json:"Name"`
	Labels    map[string]string `json:"Labels"`
	CreatedAt string            `json:"CreatedAt"`
}

// inspectPodmanVolume looks up one Podman volume. Tests replace podmanCommand
// to fake the answer without reaching a real podman.
func inspectPodmanVolume(ctx context.Context, name string) (*podmanVolumeInfo, error) {
	out, err := podmanCommand(ctx, "volume", "inspect", name)
	if err != nil {
		return nil, err
	}
	var list []podmanVolumeInfo
	if err := json.Unmarshal(out, &list); err == nil {
		if len(list) == 0 {
			return nil, fmt.Errorf("volume %q not found", name)
		}
		if list[0].Name == "" {
			list[0].Name = name
		}
		return &list[0], nil
	}
	var one podmanVolumeInfo
	if err := json.Unmarshal(out, &one); err != nil {
		return nil, err
	}
	if one.Name == "" {
		one.Name = name
	}
	return &one, nil
}

// listPodmanVolumes returns every Podman volume with its labels and creation
// time. The managed-by filter is applied in Go so a fake command returning all
// volumes works the same way as podman's own filter.
func listPodmanVolumes(ctx context.Context) ([]podmanVolumeInfo, error) {
	out, err := podmanCommand(ctx, "volume", "ls", "--format", "json")
	if err != nil {
		return nil, err
	}
	if len(strings.TrimSpace(string(out))) == 0 {
		return nil, nil
	}
	var volumes []podmanVolumeInfo
	if err := json.Unmarshal(out, &volumes); err != nil {
		return nil, err
	}
	return volumes, nil
}

// staticPVCBindingError applies the create-time rules for a claim whose
// client set spec.volumeName. It returns "" when the binding is allowed, or
// the reason to place in the 422 Invalid status.
func (s *Server) staticPVCBindingError(pvc *corev1.PersistentVolumeClaim) string {
	if pvc == nil || pvc.Spec.VolumeName == "" || pvcStorageClass(pvc) == quadlet.StorageClassHostPath {
		return ""
	}
	name := pvc.Spec.VolumeName
	ctx, cancel := context.WithTimeout(context.Background(), podmanVolumeTimeout)
	defer cancel()
	vol, err := inspectPodmanVolume(ctx, name)
	if err != nil {
		return "volume not found"
	}
	if vol.Labels[podmanVolumeManagedByKey] != podmanVolumeManagedByVal {
		return "volume is not managed by q8s"
	}
	if names.IsEmptyDirVolumeName(name) {
		return "volume is an emptyDir volume"
	}
	// The name rules apply to every volume, labeled or not: the renderer
	// trusts a stored spec.volumeName only when it passes the same rules
	// (names.effectivePVCName), so a label alone must never widen them.
	if claimNamespace := vol.Labels[quadlet.ClaimNamespaceLabel]; claimNamespace != "" && claimNamespace != pvc.Namespace {
		return fmt.Sprintf("volume belongs to namespace %q, not %q", claimNamespace, pvc.Namespace)
	}
	if !names.StaticPVCVolumeNameAllowed(pvc.Namespace, pvc.Name, name) {
		if strings.HasPrefix(name, "q8s_") {
			return "volume is an emptyDir volume or belongs to another namespace"
		}
		return fmt.Sprintf("volume does not belong to namespace %q", pvc.Namespace)
	}
	for _, other := range s.config.Store.AllPVCs() {
		if other.Namespace == pvc.Namespace && other.Name == pvc.Name {
			continue
		}
		if other.Spec.VolumeName == name {
			return fmt.Sprintf("volume is already bound to PersistentVolumeClaim %q", other.Namespace+"/"+other.Name)
		}
	}
	return ""
}

func orphanedPVCUnitKey(ns, claim string) string {
	return ns + "\x00" + claim
}

func (s *Server) rememberOrphanedPVCUnit(ns, claim, unit string) {
	s.orphanedPVCUnitsMu.Lock()
	defer s.orphanedPVCUnitsMu.Unlock()
	if s.orphanedPVCUnits == nil {
		s.orphanedPVCUnits = make(map[string][]string)
	}
	key := orphanedPVCUnitKey(ns, claim)
	for _, existing := range s.orphanedPVCUnits[key] {
		if existing == unit {
			return
		}
	}
	s.orphanedPVCUnits[key] = append(s.orphanedPVCUnits[key], unit)
}

func (s *Server) takeOrphanedPVCUnits(ns, claim string) []string {
	s.orphanedPVCUnitsMu.Lock()
	defer s.orphanedPVCUnitsMu.Unlock()
	key := orphanedPVCUnitKey(ns, claim)
	units := s.orphanedPVCUnits[key]
	delete(s.orphanedPVCUnits, key)
	return units
}
