package store_test

import (
	"regexp"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"q8s/internal/quadlet"
	"q8s/internal/store"
)

func TestPVCCreateTwiceGetsDistinctUIDVolumeNames(t *testing.T) {
	st := store.New()
	makeClaim := func() *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: "demo"}}
	}
	first, err := st.CreatePVC(makeClaim())
	if err != nil {
		t.Fatalf("CreatePVC first: %v", err)
	}
	wantFirst := quadlet.PVCVolumeNameWithUID("demo", "data", string(first.UID))
	if first.Spec.VolumeName != wantFirst {
		t.Fatalf("first volumeName = %q, want %q", first.Spec.VolumeName, wantFirst)
	}
	if !regexp.MustCompile(`^demo_data_[0-9a-f]{8}$`).MatchString(first.Spec.VolumeName) {
		t.Fatalf("first volumeName = %q, want demo_data_<uid8>", first.Spec.VolumeName)
	}
	if err := st.DeletePVC("demo", "data"); err != nil {
		t.Fatalf("DeletePVC: %v", err)
	}
	second, err := st.CreatePVC(makeClaim())
	if err != nil {
		t.Fatalf("CreatePVC second: %v", err)
	}
	wantSecond := quadlet.PVCVolumeNameWithUID("demo", "data", string(second.UID))
	if second.Spec.VolumeName != wantSecond {
		t.Fatalf("second volumeName = %q, want %q", second.Spec.VolumeName, wantSecond)
	}
	if first.Spec.VolumeName == second.Spec.VolumeName {
		t.Fatalf("recreated claim reused volume name %q", first.Spec.VolumeName)
	}
	if strings.Count(second.Spec.VolumeName, "_") != 2 {
		t.Fatalf("second volumeName %q does not have the UID form", second.Spec.VolumeName)
	}
}

func TestPVCPreExistingPlainNameIsKept(t *testing.T) {
	st := store.New()
	legacy := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: "demo"},
		Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: "demo_data"},
	}
	created, err := st.CreatePVC(legacy)
	if err != nil {
		t.Fatalf("CreatePVC: %v", err)
	}
	if created.Spec.VolumeName != "demo_data" {
		t.Fatalf("volumeName = %q, want demo_data", created.Spec.VolumeName)
	}
	got, err := st.GetPVC("demo", "data")
	if err != nil {
		t.Fatalf("GetPVC: %v", err)
	}
	if got.Spec.VolumeName != "demo_data" {
		t.Fatalf("stored volumeName = %q, want demo_data", got.Spec.VolumeName)
	}
}

func TestCreatePVCRefusesVolumeBoundToAnotherClaim(t *testing.T) {
	s := store.New()
	first, err := s.CreatePVC(&corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "demo"}})
	if err != nil {
		t.Fatalf("CreatePVC a: %v", err)
	}
	_, err = s.CreatePVC(&corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "demo"},
		Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: first.Spec.VolumeName},
	})
	if err == nil {
		t.Fatal("second claim bound the volume of the first")
	}
}
