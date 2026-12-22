package server

import (
	"context"
	"net/http"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"q8s/internal/names"
	"q8s/internal/quadlet"
)

// handlePersistentVolumes serves the cluster-scoped read-only
// PersistentVolume view at /api/v1/persistentvolumes[/{name}]. Nothing is
// stored: every request derives the objects from Podman volumes and stored
// PVCs. Only GET (get/list) and DELETE are allowed.
func (s *Server) handlePersistentVolumes(w http.ResponseWriter, r *http.Request) {
	name := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/persistentvolumes"), "/")
	if strings.Contains(name, "/") {
		s.respondStatus(w, http.StatusNotFound, "NotFound", "persistentvolumes %q not found", name)
		return
	}
	if watchRequested(r) && r.Method == http.MethodGet {
		s.persistentVolumeMethodNotAllowed(w)
		return
	}
	switch r.Method {
	case http.MethodGet:
		if name == "" {
			s.listPersistentVolumesResponse(w, r)
			return
		}
		s.getPersistentVolumeResponse(w, r, name)
	case http.MethodDelete:
		if name == "" {
			s.persistentVolumeMethodNotAllowed(w)
			return
		}
		s.deletePersistentVolumeResponse(w, name)
	default:
		s.persistentVolumeMethodNotAllowed(w)
	}
}

func (s *Server) persistentVolumeMethodNotAllowed(w http.ResponseWriter) {
	s.respondStatus(w, http.StatusMethodNotAllowed, "MethodNotAllowed",
		"the server does not allow this method on the requested resource")
}

func (s *Server) listPersistentVolumesResponse(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), podmanVolumeTimeout)
	defer cancel()
	pvs, err := s.listPersistentVolumes(ctx)
	if err != nil {
		s.respondStatus(w, http.StatusInternalServerError, "InternalError", "list Podman volumes: %v", err)
		return
	}
	rv := s.rv()
	for _, pv := range pvs {
		pv.ResourceVersion = rv
	}
	if isTableRequest(r) {
		encodeTable(w, persistentVolumesToTable(pvs, rv))
		return
	}
	items := make([]corev1.PersistentVolume, len(pvs))
	for i, pv := range pvs {
		items[i] = *pv
	}
	encode(w, &corev1.PersistentVolumeList{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PersistentVolumeList"},
		ListMeta: metav1.ListMeta{ResourceVersion: rv},
		Items:    items,
	}, http.StatusOK)
}

func (s *Server) getPersistentVolumeResponse(w http.ResponseWriter, r *http.Request, name string) {
	ctx, cancel := context.WithTimeout(r.Context(), podmanVolumeTimeout)
	defer cancel()
	pvs, err := s.listPersistentVolumes(ctx)
	if err != nil {
		s.respondStatus(w, http.StatusInternalServerError, "InternalError", "list Podman volumes: %v", err)
		return
	}
	for _, pv := range pvs {
		if pv.Name != name {
			continue
		}
		rv := s.rv()
		pv.ResourceVersion = rv
		if isTableRequest(r) {
			encodeTable(w, persistentVolumesToTable([]*corev1.PersistentVolume{pv}, rv))
			return
		}
		encode(w, pv, http.StatusOK)
		return
	}
	s.respondStatus(w, http.StatusNotFound, "NotFound", "persistentvolumes %q not found", name)
}

func (s *Server) deletePersistentVolumeResponse(w http.ResponseWriter, name string) {
	ctx, cancel := context.WithTimeout(context.Background(), podmanVolumeTimeout)
	defer cancel()
	pvs, err := s.listPersistentVolumes(ctx)
	if err != nil {
		s.respondStatus(w, http.StatusInternalServerError, "InternalError", "list Podman volumes: %v", err)
		return
	}
	var target *corev1.PersistentVolume
	for _, pv := range pvs {
		if pv.Name == name {
			target = pv
			break
		}
	}
	if target == nil {
		s.respondStatus(w, http.StatusNotFound, "NotFound", "persistentvolumes %q not found", name)
		return
	}
	if target.Status.Phase == corev1.VolumeBound && target.Spec.ClaimRef != nil {
		s.respondStatus(w, http.StatusConflict, "Conflict",
			"persistentvolume %q is bound to PersistentVolumeClaim %q; delete the claim first",
			name, target.Spec.ClaimRef.Namespace+"/"+target.Spec.ClaimRef.Name)
		return
	}
	_, err = podmanCommand(ctx, "volume", "rm", name)
	if err != nil {
		lower := strings.ToLower(err.Error())
		if strings.Contains(lower, "in use") || strings.Contains(lower, "being used") {
			s.respondStatus(w, http.StatusConflict, "Conflict", "%v", err)
			return
		}
		if strings.Contains(lower, "no such volume") || strings.Contains(lower, "not found") {
			s.respondStatus(w, http.StatusNotFound, "NotFound", "persistentvolumes %q not found", name)
			return
		}
		s.respondStatus(w, http.StatusInternalServerError, "InternalError", "remove Podman volume %q: %v", name, err)
		return
	}
	target.ResourceVersion = s.rv()
	encode(w, target, http.StatusOK)
}

// listPersistentVolumes derives one PV per managed Podman PVC volume. A
// volume is a PVC volume when a stored PVC names it in spec.volumeName, when
// it carries q8s.io/claim-namespace, or when its name has the unambiguous PVC
// name shape. EmptyDir volumes are never included.
func (s *Server) listPersistentVolumes(ctx context.Context) ([]*corev1.PersistentVolume, error) {
	volumes, err := listPodmanVolumes(ctx)
	if err != nil {
		return nil, err
	}
	pvcs := s.config.Store.AllPVCs()
	sort.Slice(pvcs, func(i, j int) bool {
		if pvcs[i].Namespace != pvcs[j].Namespace {
			return pvcs[i].Namespace < pvcs[j].Namespace
		}
		return pvcs[i].Name < pvcs[j].Name
	})
	bound := make(map[string]*corev1.PersistentVolumeClaim)
	for _, pvc := range pvcs {
		if pvc.Spec.VolumeName == "" {
			continue
		}
		if _, exists := bound[pvc.Spec.VolumeName]; !exists {
			bound[pvc.Spec.VolumeName] = pvc
		}
	}
	var pvs []*corev1.PersistentVolume
	for _, vol := range volumes {
		if vol.Labels[podmanVolumeManagedByKey] != podmanVolumeManagedByVal {
			continue
		}
		if names.IsEmptyDirVolumeName(vol.Name) {
			continue
		}
		pvc := bound[vol.Name]
		if pvc == nil {
			if vol.Labels[quadlet.ClaimNamespaceLabel] != "" {
				// A labeled volume is a PVC volume.
			} else if _, _, ok := names.ParsePVCVolumeName(vol.Name); !ok {
				continue
			}
		}
		pvs = append(pvs, persistentVolumeObject(vol, pvc))
	}
	sort.Slice(pvs, func(i, j int) bool { return pvs[i].Name < pvs[j].Name })
	return pvs, nil
}

func persistentVolumeObject(vol podmanVolumeInfo, pvc *corev1.PersistentVolumeClaim) *corev1.PersistentVolume {
	pv := &corev1.PersistentVolume{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PersistentVolume"},
		ObjectMeta: metav1.ObjectMeta{
			Name:              vol.Name,
			CreationTimestamp: parsePodmanVolumeTime(vol.CreatedAt),
		},
		Spec: corev1.PersistentVolumeSpec{
			PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimRetain,
			AccessModes:                   []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
		},
		Status: corev1.PersistentVolumeStatus{Phase: corev1.VolumeReleased},
	}
	if pvc != nil {
		pv.Status.Phase = corev1.VolumeBound
		pv.Spec.ClaimRef = &corev1.ObjectReference{
			Kind:      "PersistentVolumeClaim",
			Namespace: pvc.Namespace,
			Name:      pvc.Name,
			UID:       pvc.UID,
		}
		if pvc.Spec.StorageClassName != nil {
			pv.Spec.StorageClassName = *pvc.Spec.StorageClassName
		}
		pv.Spec.AccessModes = append([]corev1.PersistentVolumeAccessMode(nil), pvc.Spec.AccessModes...)
		if q, ok := pvc.Spec.Resources.Requests[corev1.ResourceStorage]; ok {
			pv.Spec.Capacity = corev1.ResourceList{corev1.ResourceStorage: q.DeepCopy()}
		}
		return pv
	}
	pv.Spec.ClaimRef = releasedPVCClaimRef(vol)
	return pv
}

func releasedPVCClaimRef(vol podmanVolumeInfo) *corev1.ObjectReference {
	ns := vol.Labels[quadlet.ClaimNamespaceLabel]
	name := vol.Labels[quadlet.ClaimNameLabel]
	if ns != "" && name != "" {
		return &corev1.ObjectReference{
			Kind:      "PersistentVolumeClaim",
			Namespace: ns,
			Name:      name,
			UID:       types.UID(vol.Labels[quadlet.ClaimUIDLabel]),
		}
	}
	if namespace, claim, ok := names.ParsePVCVolumeName(vol.Name); ok {
		return &corev1.ObjectReference{
			Kind:      "PersistentVolumeClaim",
			Namespace: namespace,
			Name:      claim,
		}
	}
	return nil
}

func parsePodmanVolumeTime(value string) metav1.Time {
	value = strings.TrimSpace(value)
	if value == "" {
		return metav1.Time{}
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		"2006-01-02 15:04:05.999999999 -0700 MST",
		"2006-01-02 15:04:05 -0700 MST",
	} {
		if t, err := time.Parse(layout, value); err == nil {
			return metav1.NewTime(t)
		}
	}
	return metav1.Time{}
}

var persistentVolumeColumns = []columnDef{
	{Name: "Name", Type: "string", Format: "name", Description: "PersistentVolume name", Priority: 0},
	{Name: "Capacity", Type: "string", Description: "PersistentVolume capacity", Priority: 0},
	{Name: "Access Modes", Type: "string", Description: "PersistentVolume access modes", Priority: 0},
	{Name: "Reclaim Policy", Type: "string", Description: "PersistentVolume reclaim policy", Priority: 0},
	{Name: "Status", Type: "string", Description: "PersistentVolume status", Priority: 0},
	{Name: "Claim", Type: "string", Description: "PersistentVolume claim", Priority: 0},
	{Name: "StorageClass", Type: "string", Description: "PersistentVolume storage class", Priority: 0},
	{Name: "VolumeAttributesClass", Type: "string", Description: "PersistentVolume volume attributes class", Priority: 0},
	{Name: "Reason", Type: "string", Description: "PersistentVolume reason", Priority: 0},
	{Name: "Age", Type: "string", Description: "Time since creation", Priority: 0},
}

func persistentVolumesToTable(pvs []*corev1.PersistentVolume, rv string) *table {
	t := newTable(rv, persistentVolumeColumns)
	for _, pv := range pvs {
		capacity := ""
		if q, ok := pv.Spec.Capacity[corev1.ResourceStorage]; ok {
			capacity = q.String()
		}
		claim := ""
		if pv.Spec.ClaimRef != nil {
			claim = pv.Spec.ClaimRef.Namespace + "/" + pv.Spec.ClaimRef.Name
		}
		attrsClass := ""
		if pv.Spec.VolumeAttributesClassName != nil {
			attrsClass = *pv.Spec.VolumeAttributesClassName
		}
		t.Rows = append(t.Rows, tableRow{
			Cells: []interface{}{
				pv.Name,
				capacity,
				persistentVolumeAccessModesCell(pv.Spec.AccessModes),
				string(pv.Spec.PersistentVolumeReclaimPolicy),
				string(pv.Status.Phase),
				claim,
				pv.Spec.StorageClassName,
				attrsClass,
				pv.Status.Reason,
				age(pv.CreationTimestamp.Time),
			},
			Object: partialMeta{Kind: "PersistentVolume", APIVersion: "v1", Metadata: pv.ObjectMeta},
		})
	}
	return t
}

func persistentVolumeAccessModesCell(modes []corev1.PersistentVolumeAccessMode) string {
	parts := make([]string, len(modes))
	for i, mode := range modes {
		switch mode {
		case corev1.ReadWriteOnce:
			parts[i] = "RWO"
		case corev1.ReadOnlyMany:
			parts[i] = "ROX"
		case corev1.ReadWriteMany:
			parts[i] = "RWX"
		case corev1.ReadWriteOncePod:
			parts[i] = "RWOP"
		default:
			parts[i] = string(mode)
		}
	}
	return strings.Join(parts, ",")
}
