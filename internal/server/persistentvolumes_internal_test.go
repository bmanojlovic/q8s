package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"q8s/internal/quadlet"
)

type pvFakePodman struct {
	volumes []podmanVolumeInfo
	rmErr   map[string]error
	calls   []string
}

func installFakePVPodman(t *testing.T, fake *pvFakePodman) *pvFakePodman {
	t.Helper()
	old := podmanCommand
	podmanCommand = func(ctx context.Context, args ...string) ([]byte, error) {
		fake.calls = append(fake.calls, strings.Join(args, " "))
		if len(args) < 2 || args[0] != "volume" {
			return nil, fmt.Errorf("unexpected podman call %v", args)
		}
		switch args[1] {
		case "ls":
			return json.Marshal(fake.volumes)
		case "inspect":
			name := args[len(args)-1]
			for _, vol := range fake.volumes {
				if vol.Name == name {
					return json.Marshal([]podmanVolumeInfo{vol})
				}
			}
			return nil, fmt.Errorf("Error: no such volume %s", name)
		case "rm":
			name := args[len(args)-1]
			if fake.rmErr != nil {
				if err := fake.rmErr[name]; err != nil {
					return nil, err
				}
			}
			return []byte(name + "\n"), nil
		default:
			return nil, fmt.Errorf("unexpected podman volume call %v", args)
		}
	}
	t.Cleanup(func() { podmanCommand = old })
	return fake
}

func pvcAPICall(t *testing.T, srv *Server, method, path string, body interface{}, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(data)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func TestPVCStaticBindingRules(t *testing.T) {
	const (
		ns     = "demo"
		claim  = "data"
		target = "demo_data_12345678"
	)
	managed := map[string]string{"app.kubernetes.io/managed-by": "q8s"}
	tests := []struct {
		name       string
		volName    string
		volume     *podmanVolumeInfo
		existing   *corev1.PersistentVolumeClaim
		wantStatus int
	}{
		{
			name:       "same namespace unused managed volume",
			volName:    target,
			volume:     &podmanVolumeInfo{Name: target, Labels: managed},
			wantStatus: http.StatusCreated,
		},
		{
			name:       "legacy name of this claim",
			volName:    "demo-data",
			volume:     &podmanVolumeInfo{Name: "demo-data", Labels: managed},
			wantStatus: http.StatusCreated,
		},
		{
			name:    "same namespace label does not widen the name rules",
			volName: "retained-volume",
			volume: &podmanVolumeInfo{Name: "retained-volume", Labels: map[string]string{
				"app.kubernetes.io/managed-by": "q8s",
				quadlet.ClaimNamespaceLabel:    ns,
			}},
			wantStatus: http.StatusUnprocessableEntity,
		},
		{
			name:       "another namespace volume",
			volName:    "other_data_12345678",
			volume:     &podmanVolumeInfo{Name: "other_data_12345678", Labels: managed},
			wantStatus: http.StatusUnprocessableEntity,
		},
		{
			name:    "unmanaged volume",
			volName: target,
			volume: &podmanVolumeInfo{Name: target, Labels: map[string]string{
				"app.kubernetes.io/managed-by": "someone-else",
			}},
			wantStatus: http.StatusUnprocessableEntity,
		},
		{
			name:       "missing volume",
			volName:    target,
			wantStatus: http.StatusUnprocessableEntity,
		},
		{
			name:    "volume used by another claim",
			volName: target,
			volume:  &podmanVolumeInfo{Name: target, Labels: managed},
			existing: &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "taken", Namespace: ns},
				Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: target},
			},
			wantStatus: http.StatusUnprocessableEntity,
		},
		{
			name:       "emptyDir name",
			volName:    "q8s_demo_app_data",
			volume:     &podmanVolumeInfo{Name: "q8s_demo_app_data", Labels: managed},
			wantStatus: http.StatusUnprocessableEntity,
		},
		{
			name:    "label belongs to another namespace",
			volName: "retained-volume",
			volume: &podmanVolumeInfo{Name: "retained-volume", Labels: map[string]string{
				"app.kubernetes.io/managed-by": "q8s",
				quadlet.ClaimNamespaceLabel:    "other",
			}},
			wantStatus: http.StatusUnprocessableEntity,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv, st := newReviewServer(t)
			if _, err := st.CreateNamespace(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
				t.Fatalf("CreateNamespace: %v", err)
			}
			if tc.existing != nil {
				if _, err := st.CreatePVC(tc.existing); err != nil {
					t.Fatalf("CreatePVC existing: %v", err)
				}
			}
			fake := &pvFakePodman{}
			if tc.volume != nil {
				fake.volumes = append(fake.volumes, *tc.volume)
			}
			installFakePVPodman(t, fake)
			pvc := &corev1.PersistentVolumeClaim{
				TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "PersistentVolumeClaim"},
				ObjectMeta: metav1.ObjectMeta{Name: claim, Namespace: ns},
				Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: tc.volName},
			}
			rec := pvcAPICall(t, srv, http.MethodPost, "/api/v1/namespaces/"+ns+"/persistentvolumeclaims", pvc, nil)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.wantStatus == http.StatusCreated {
				var created corev1.PersistentVolumeClaim
				if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
					t.Fatalf("decode created: %v", err)
				}
				if created.Spec.VolumeName != tc.volName {
					t.Fatalf("volumeName = %q, want %q", created.Spec.VolumeName, tc.volName)
				}
				return
			}
			var status metav1.Status
			if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
				t.Fatalf("decode status: %v", err)
			}
			if status.Reason != metav1.StatusReason("Invalid") {
				t.Fatalf("reason = %q, want Invalid", status.Reason)
			}
			wantPrefix := fmt.Sprintf("PersistentVolumeClaim %q is invalid: spec.volumeName: Invalid value: %q: ", claim, tc.volName)
			if !strings.HasPrefix(status.Message, wantPrefix) {
				t.Fatalf("message = %q, want prefix %q", status.Message, wantPrefix)
			}
		})
	}
}

func TestPVCStaticBindingRendersBoundVolume(t *testing.T) {
	const ns, claim = "demo", "data"
	srv, st := newReviewServer(t)
	if _, err := st.CreateNamespace(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
		t.Fatalf("CreateNamespace: %v", err)
	}
	vol := &podmanVolumeInfo{Name: "demo_old_1234abcd", Labels: map[string]string{
		"app.kubernetes.io/managed-by": "q8s",
		quadlet.ClaimNamespaceLabel:    ns,
	}}
	installFakePVPodman(t, &pvFakePodman{volumes: []podmanVolumeInfo{*vol}})
	pvc := &corev1.PersistentVolumeClaim{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "PersistentVolumeClaim"},
		ObjectMeta: metav1.ObjectMeta{Name: claim, Namespace: ns},
		Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: vol.Name},
	}
	rec := pvcAPICall(t, srv, http.MethodPost, "/api/v1/namespaces/"+ns+"/persistentvolumeclaims", pvc, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d: %s", rec.Code, rec.Body.String())
	}
	created, err := st.GetPVC(ns, claim)
	if err != nil {
		t.Fatalf("GetPVC: %v", err)
	}
	content, err := quadlet.Volume(created)
	if err != nil {
		t.Fatalf("Volume: %v", err)
	}
	if !strings.Contains(string(content), "VolumeName=demo_old_1234abcd\n") {
		t.Fatalf("rendered volume did not keep the static binding:\n%s", content)
	}
}

func TestDryRunPVCUIDAndStaticBinding(t *testing.T) {
	const ns, claim = "demo", "data"
	srv, st := newReviewServer(t)
	if _, err := st.CreateNamespace(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
		t.Fatalf("CreateNamespace: %v", err)
	}
	installFakePVPodman(t, &pvFakePodman{})
	pvc := &corev1.PersistentVolumeClaim{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "PersistentVolumeClaim"},
		ObjectMeta: metav1.ObjectMeta{Name: claim, Namespace: ns},
	}
	rec := pvcAPICall(t, srv, http.MethodPost, "/api/v1/namespaces/"+ns+"/persistentvolumeclaims?dryRun=All", pvc, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("dry-run status = %d: %s", rec.Code, rec.Body.String())
	}
	var got corev1.PersistentVolumeClaim
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode dry-run PVC: %v", err)
	}
	if got.UID == "" {
		t.Fatal("dry-run PVC has no UID")
	}
	if want := quadlet.PVCVolumeNameWithUID(ns, claim, string(got.UID)); got.Spec.VolumeName != want {
		t.Fatalf("dry-run volumeName = %q, want %q", got.Spec.VolumeName, want)
	}
	if _, err := st.GetPVC(ns, claim); err == nil {
		t.Fatal("dry-run stored the PVC")
	}
}

func TestPersistentVolumeListGetAndTable(t *testing.T) {
	const ns, claim = "demo", "data"
	srv, st := newReviewServer(t)
	if _, err := st.CreateNamespace(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
		t.Fatalf("CreateNamespace: %v", err)
	}
	q := resource.MustParse("1Gi")
	created, err := st.CreatePVC(&corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: claim, Namespace: ns},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: q}},
		},
	})
	if err != nil {
		t.Fatalf("CreatePVC: %v", err)
	}
	createdTime := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	labeledTime := time.Date(2025, 2, 3, 4, 5, 6, 0, time.UTC)
	managed := map[string]string{"app.kubernetes.io/managed-by": "q8s"}
	unlabeledName := "demo_orphan_12345678"
	volumes := []podmanVolumeInfo{
		{Name: created.Spec.VolumeName, Labels: managed, CreatedAt: createdTime.Format(time.RFC3339)},
		{Name: "retained-volume", Labels: map[string]string{
			"app.kubernetes.io/managed-by": "q8s",
			quadlet.ClaimNamespaceLabel:    ns,
			quadlet.ClaimNameLabel:         "old",
			quadlet.ClaimUIDLabel:          "old-uid",
		}, CreatedAt: labeledTime.Format(time.RFC3339)},
		{Name: unlabeledName, Labels: managed, CreatedAt: labeledTime.Format(time.RFC3339)},
		{Name: "q8s_demo_app_data", Labels: managed},
		{Name: "demo_unmanaged_12345678", Labels: map[string]string{"app.kubernetes.io/managed-by": "other"}},
		{Name: "custom-volume", Labels: managed},
	}
	installFakePVPodman(t, &pvFakePodman{volumes: volumes})

	rec := pvcAPICall(t, srv, http.MethodGet, "/api/v1/persistentvolumes", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d: %s", rec.Code, rec.Body.String())
	}
	var list corev1.PersistentVolumeList
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode PV list: %v", err)
	}
	if len(list.Items) != 3 {
		t.Fatalf("PV list items = %d, want 3: %+v", len(list.Items), list.Items)
	}
	byName := map[string]corev1.PersistentVolume{}
	for _, pv := range list.Items {
		byName[pv.Name] = pv
	}
	bound, ok := byName[created.Spec.VolumeName]
	if !ok {
		t.Fatalf("bound volume %q missing from list", created.Spec.VolumeName)
	}
	if bound.Status.Phase != corev1.VolumeBound {
		t.Errorf("bound phase = %q", bound.Status.Phase)
	}
	if bound.Spec.ClaimRef == nil || bound.Spec.ClaimRef.Namespace != ns || bound.Spec.ClaimRef.Name != claim || bound.Spec.ClaimRef.UID != created.UID {
		t.Errorf("bound claimRef = %+v", bound.Spec.ClaimRef)
	}
	if bound.Spec.StorageClassName != quadlet.StorageClassStandard {
		t.Errorf("bound storageClass = %q", bound.Spec.StorageClassName)
	}
	if len(bound.Spec.AccessModes) != 1 || bound.Spec.AccessModes[0] != corev1.ReadWriteOnce {
		t.Errorf("bound accessModes = %v", bound.Spec.AccessModes)
	}
	if got := bound.Spec.Capacity[corev1.ResourceStorage]; got.String() != "1Gi" {
		t.Errorf("bound capacity = %s, want 1Gi", got.String())
	}
	if bound.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimRetain {
		t.Errorf("bound reclaimPolicy = %q", bound.Spec.PersistentVolumeReclaimPolicy)
	}
	if !bound.CreationTimestamp.Time.Equal(createdTime) {
		t.Errorf("bound creationTimestamp = %v, want %v", bound.CreationTimestamp.Time, createdTime)
	}

	labeled, ok := byName["retained-volume"]
	if !ok {
		t.Fatal("labeled released volume missing")
	}
	if labeled.Status.Phase != corev1.VolumeReleased {
		t.Errorf("labeled phase = %q", labeled.Status.Phase)
	}
	if labeled.Spec.ClaimRef == nil || labeled.Spec.ClaimRef.Namespace != ns || labeled.Spec.ClaimRef.Name != "old" || labeled.Spec.ClaimRef.UID != "old-uid" {
		t.Errorf("labeled claimRef = %+v", labeled.Spec.ClaimRef)
	}
	if labeled.Spec.Capacity != nil {
		t.Errorf("released capacity = %v, want omitted", labeled.Spec.Capacity)
	}
	if len(labeled.Spec.AccessModes) != 1 || labeled.Spec.AccessModes[0] != corev1.ReadWriteOnce {
		t.Errorf("released accessModes = %v", labeled.Spec.AccessModes)
	}
	if labeled.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimRetain {
		t.Errorf("labeled reclaimPolicy = %q", labeled.Spec.PersistentVolumeReclaimPolicy)
	}
	if !labeled.CreationTimestamp.Time.Equal(labeledTime) {
		t.Errorf("labeled creationTimestamp = %v, want %v", labeled.CreationTimestamp.Time, labeledTime)
	}

	orphan, ok := byName[unlabeledName]
	if !ok {
		t.Fatal("unlabeled released volume missing")
	}
	if orphan.Status.Phase != corev1.VolumeReleased {
		t.Errorf("orphan phase = %q", orphan.Status.Phase)
	}
	if orphan.Spec.ClaimRef == nil || orphan.Spec.ClaimRef.Namespace != ns || orphan.Spec.ClaimRef.Name != "orphan" {
		t.Errorf("orphan claimRef = %+v", orphan.Spec.ClaimRef)
	}

	rec = pvcAPICall(t, srv, http.MethodGet, "/api/v1/persistentvolumes/"+created.Spec.VolumeName, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get status = %d: %s", rec.Code, rec.Body.String())
	}
	var single corev1.PersistentVolume
	if err := json.Unmarshal(rec.Body.Bytes(), &single); err != nil {
		t.Fatalf("decode PV: %v", err)
	}
	if single.Name != created.Spec.VolumeName || single.Status.Phase != corev1.VolumeBound {
		t.Fatalf("single PV = %+v", single)
	}
	rec = pvcAPICall(t, srv, http.MethodGet, "/api/v1/persistentvolumes/nope", nil, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown get status = %d, want 404", rec.Code)
	}

	rec = pvcAPICall(t, srv, http.MethodGet, "/api/v1/persistentvolumes", nil, map[string]string{"Accept": "application/json;as=Table;v=v1;g=meta.k8s.io"})
	if rec.Code != http.StatusOK {
		t.Fatalf("table status = %d: %s", rec.Code, rec.Body.String())
	}
	var tbl table
	if err := json.Unmarshal(rec.Body.Bytes(), &tbl); err != nil {
		t.Fatalf("decode table: %v", err)
	}
	wantCols := []string{"Name", "Capacity", "Access Modes", "Reclaim Policy", "Status", "Claim", "StorageClass"}
	if len(tbl.ColumnDefinitions) < len(wantCols) {
		t.Fatalf("table columns = %+v", tbl.ColumnDefinitions)
	}
	for i, want := range wantCols {
		if tbl.ColumnDefinitions[i].Name != want {
			t.Fatalf("column %d = %q, want %q", i, tbl.ColumnDefinitions[i].Name, want)
		}
	}
	if len(tbl.Rows) != 3 {
		t.Fatalf("table rows = %d, want 3", len(tbl.Rows))
	}
	for _, row := range tbl.Rows {
		if row.Object.Metadata.Name != created.Spec.VolumeName {
			continue
		}
		if got := row.Cells[1]; got != "1Gi" {
			t.Errorf("table capacity = %v, want 1Gi", got)
		}
		if got := row.Cells[2]; got != "RWO" {
			t.Errorf("table access modes = %v, want RWO", got)
		}
		if got := row.Cells[3]; got != "Retain" {
			t.Errorf("table reclaim policy = %v, want Retain", got)
		}
		if got := row.Cells[4]; got != "Bound" {
			t.Errorf("table status = %v, want Bound", got)
		}
		if got := row.Cells[5]; got != ns+"/"+claim {
			t.Errorf("table claim = %v, want %s/%s", got, ns, claim)
		}
		if got := row.Cells[6]; got != quadlet.StorageClassStandard {
			t.Errorf("table storageClass = %v, want standard", got)
		}
	}
}

func TestPersistentVolumeDelete(t *testing.T) {
	const ns = "demo"
	managed := map[string]string{"app.kubernetes.io/managed-by": "q8s"}
	boundName := "demo_bound_12345678"
	releasedName := "demo_released_12345678"
	inUseName := "demo_inuse_12345678"
	tests := []struct {
		name       string
		volName    string
		fake       *pvFakePodman
		wantStatus int
		wantReason string
		wantRM     string
	}{
		{
			name:    "released runs podman volume rm",
			volName: releasedName,
			fake: &pvFakePodman{volumes: []podmanVolumeInfo{
				{Name: releasedName, Labels: managed},
			}},
			wantStatus: http.StatusOK,
			wantRM:     "volume rm " + releasedName,
		},
		{
			name:    "bound is conflict",
			volName: boundName,
			fake: &pvFakePodman{volumes: []podmanVolumeInfo{
				{Name: boundName, Labels: managed},
			}},
			wantStatus: http.StatusConflict,
			wantReason: "Conflict",
		},
		{
			name:    "in use is conflict",
			volName: inUseName,
			fake: &pvFakePodman{
				volumes: []podmanVolumeInfo{{Name: inUseName, Labels: managed}},
				rmErr:   map[string]error{inUseName: errors.New("Error: volume " + inUseName + " is in use")},
			},
			wantStatus: http.StatusConflict,
			wantReason: "Conflict",
			wantRM:     "volume rm " + inUseName,
		},
		{
			name:       "unknown name is not found",
			volName:    "missing-volume",
			fake:       &pvFakePodman{},
			wantStatus: http.StatusNotFound,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv, st := newReviewServer(t)
			if _, err := st.CreateNamespace(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
				t.Fatalf("CreateNamespace: %v", err)
			}
			boundPVC := &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "bound", Namespace: ns},
				Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: boundName},
			}
			if _, err := st.CreatePVC(boundPVC); err != nil {
				t.Fatalf("CreatePVC: %v", err)
			}
			// A Released volume needs to be in the podman list for Delete.
			if tc.fake != nil && tc.volName != boundName {
				// Ensure it is visible as a PVC volume (name parses or label).
			}
			installFakePVPodman(t, tc.fake)
			rec := pvcAPICall(t, srv, http.MethodDelete, "/api/v1/persistentvolumes/"+tc.volName, nil, nil)
			if rec.Code != tc.wantStatus {
				t.Fatalf("delete status = %d, want %d: %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.wantReason != "" {
				var status metav1.Status
				if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
					t.Fatalf("decode status: %v", err)
				}
				if string(status.Reason) != tc.wantReason {
					t.Fatalf("reason = %q, want %q", status.Reason, tc.wantReason)
				}
			}
			if tc.wantStatus == http.StatusOK {
				var pv corev1.PersistentVolume
				if err := json.Unmarshal(rec.Body.Bytes(), &pv); err != nil {
					t.Fatalf("decode deleted PV: %v", err)
				}
				if pv.Name != tc.volName || pv.Status.Phase != corev1.VolumeReleased {
					t.Fatalf("delete returned %+v", pv)
				}
			}
			var gotRM []string
			for _, call := range tc.fake.calls {
				if strings.HasPrefix(call, "volume rm") {
					gotRM = append(gotRM, call)
				}
				if strings.Contains(call, "--force") {
					t.Errorf("PV delete used --force: %q", call)
				}
			}
			if tc.wantRM == "" {
				if len(gotRM) != 0 {
					t.Errorf("unexpected podman rm calls: %v", gotRM)
				}
			} else if len(gotRM) != 1 || gotRM[0] != tc.wantRM {
				t.Errorf("podman rm calls = %v, want [%q]", gotRM, tc.wantRM)
			}
		})
	}
}

func TestPersistentVolumeMethodNotAllowed(t *testing.T) {
	srv, _ := newReviewServer(t)
	installFakePVPodman(t, &pvFakePodman{})
	cases := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/v1/persistentvolumes"},
		{http.MethodPut, "/api/v1/persistentvolumes/demo_data_12345678"},
		{http.MethodPatch, "/api/v1/persistentvolumes/demo_data_12345678"},
		{http.MethodGet, "/api/v1/persistentvolumes?watch=true"},
		{http.MethodGet, "/api/v1/persistentvolumes/demo_data_12345678?watch=true"},
		{http.MethodDelete, "/api/v1/persistentvolumes"},
	}
	for _, tc := range cases {
		rec := pvcAPICall(t, srv, tc.method, tc.path, nil, nil)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s %s: status = %d, want 405", tc.method, tc.path, rec.Code)
			continue
		}
		var status metav1.Status
		if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
			t.Fatalf("%s %s: decode status: %v", tc.method, tc.path, err)
		}
		if status.Reason != metav1.StatusReason("MethodNotAllowed") {
			t.Errorf("%s %s: reason = %q, want MethodNotAllowed", tc.method, tc.path, status.Reason)
		}
	}
}

func TestPVCCreateAfterDeleteGetsNewUIDVolume(t *testing.T) {
	const ns, claim = "demo", "data"
	srv, st := newReviewServer(t)
	if _, err := st.CreateNamespace(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
		t.Fatalf("CreateNamespace: %v", err)
	}
	makeBody := func() *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "PersistentVolumeClaim"},
			ObjectMeta: metav1.ObjectMeta{Name: claim, Namespace: ns},
		}
	}
	rec := pvcAPICall(t, srv, http.MethodPost, "/api/v1/namespaces/"+ns+"/persistentvolumeclaims", makeBody(), nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("first create status = %d: %s", rec.Code, rec.Body.String())
	}
	var first corev1.PersistentVolumeClaim
	if err := json.Unmarshal(rec.Body.Bytes(), &first); err != nil {
		t.Fatalf("decode first: %v", err)
	}
	rec = pvcAPICall(t, srv, http.MethodDelete, "/api/v1/namespaces/"+ns+"/persistentvolumeclaims/"+claim, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete status = %d: %s", rec.Code, rec.Body.String())
	}
	rec = pvcAPICall(t, srv, http.MethodPost, "/api/v1/namespaces/"+ns+"/persistentvolumeclaims", makeBody(), nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("second create status = %d: %s", rec.Code, rec.Body.String())
	}
	var second corev1.PersistentVolumeClaim
	if err := json.Unmarshal(rec.Body.Bytes(), &second); err != nil {
		t.Fatalf("decode second: %v", err)
	}
	for _, created := range []corev1.PersistentVolumeClaim{first, second} {
		want := quadlet.PVCVolumeNameWithUID(ns, claim, string(created.UID))
		if created.Spec.VolumeName != want {
			t.Errorf("volumeName = %q, want %q", created.Spec.VolumeName, want)
		}
	}
	if first.Spec.VolumeName == second.Spec.VolumeName {
		t.Fatalf("recreated claim reused volume name %q", first.Spec.VolumeName)
	}
}

func TestReconcileUnboundPVCUsesUIDForm(t *testing.T) {
	const ns, claim = "demo", "data"
	srv, st := newReviewServer(t)
	if _, err := st.CreateNamespace(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
		t.Fatalf("CreateNamespace: %v", err)
	}
	created, err := st.CreatePVC(&corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: claim, Namespace: ns},
	})
	if err != nil {
		t.Fatalf("CreatePVC: %v", err)
	}
	unbound := created.DeepCopy()
	unbound.Status = corev1.PersistentVolumeClaimStatus{}
	unbound.Spec.StorageClassName = nil
	unbound.Spec.VolumeName = ""
	if _, err := st.UpdatePVC(unbound); err != nil {
		t.Fatalf("UpdatePVC: %v", err)
	}
	srv.ReconcileQuadlets()
	got, err := st.GetPVC(ns, claim)
	if err != nil {
		t.Fatalf("GetPVC: %v", err)
	}
	want := quadlet.PVCVolumeNameWithUID(ns, claim, string(got.UID))
	if got.Spec.VolumeName != want {
		t.Fatalf("reconciled volumeName = %q, want %q", got.Spec.VolumeName, want)
	}
}
