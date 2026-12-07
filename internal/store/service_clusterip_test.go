package store_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"q8s/internal/store"
)

const testServiceCIDR = "192.0.2.0/24"

func clusterIPStore(t *testing.T) *store.Store {
	t.Helper()
	st := newStore(t)
	if err := st.SetServiceCIDR(testServiceCIDR); err != nil {
		t.Fatalf("SetServiceCIDR: %v", err)
	}
	return st
}

func serviceObject(name string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 80}}},
	}
}

func createService(t *testing.T, st *store.Store, svc *corev1.Service) *corev1.Service {
	t.Helper()
	created, err := st.CreateService(svc)
	if err != nil {
		t.Fatalf("CreateService %s: %v", svc.Name, err)
	}
	return created
}

func serviceClusterIP(t *testing.T, st *store.Store, name string) string {
	t.Helper()
	svc, err := st.GetService("default", name)
	if err != nil {
		t.Fatalf("GetService %s: %v", name, err)
	}
	return svc.Spec.ClusterIP
}

func TestClusterIPAllocationSequence(t *testing.T) {
	st := clusterIPStore(t)
	for i, want := range []string{"192.0.2.2", "192.0.2.3", "192.0.2.4"} {
		name := "svc" + string(rune('a'+i))
		created := createService(t, st, serviceObject(name))
		if created.Spec.ClusterIP != want {
			t.Errorf("%s clusterIP = %q, want %q", name, created.Spec.ClusterIP, want)
		}
		if len(created.Spec.ClusterIPs) != 1 || created.Spec.ClusterIPs[0] != want {
			t.Errorf("%s clusterIPs = %v, want [%s]", name, created.Spec.ClusterIPs, want)
		}
	}
}

func TestClusterIPAllocationRequested(t *testing.T) {
	st := clusterIPStore(t)
	svc := serviceObject("requested")
	svc.Spec.ClusterIP = "192.0.2.10"
	created := createService(t, st, svc)
	if created.Spec.ClusterIP != "192.0.2.10" {
		t.Fatalf("requested clusterIP = %q, want 192.0.2.10", created.Spec.ClusterIP)
	}

	taken := serviceObject("taken")
	taken.Spec.ClusterIP = "192.0.2.10"
	_, err := st.CreateService(taken)
	if !errors.Is(err, store.ErrInvalidClusterIP) {
		t.Fatalf("taken address error = %v, want ErrInvalidClusterIP", err)
	}
	want := `spec.clusterIPs: Invalid value: ["192.0.2.10"]: failed to allocate IP 192.0.2.10: provided IP is already allocated`
	if err.Error() != want {
		t.Errorf("taken address error = %q, want %q", err, want)
	}

	outOfRange := serviceObject("outside")
	outOfRange.Spec.ClusterIP = "198.51.100.20"
	_, err = st.CreateService(outOfRange)
	if !errors.Is(err, store.ErrInvalidClusterIP) {
		t.Fatalf("out of range error = %v, want ErrInvalidClusterIP", err)
	}
	want = `spec.clusterIPs: Invalid value: ["198.51.100.20"]: provided IP is not in the valid range. The range of valid IPs is 192.0.2.0/24`
	if err.Error() != want {
		t.Errorf("out of range error = %q, want %q", err, want)
	}

	for _, reserved := range []string{"192.0.2.0", "192.0.2.1"} {
		svc := serviceObject("reserved-" + strings.ReplaceAll(reserved, ".", "-"))
		svc.Spec.ClusterIP = reserved
		_, err := st.CreateService(svc)
		if !errors.Is(err, store.ErrInvalidClusterIP) {
			t.Errorf("%s error = %v, want ErrInvalidClusterIP", reserved, err)
		}
	}
}

func TestClusterIPNoneAndExternalName(t *testing.T) {
	st := clusterIPStore(t)
	headless := serviceObject("headless")
	headless.Spec.ClusterIP = corev1.ClusterIPNone
	created := createService(t, st, headless)
	if created.Spec.ClusterIP != corev1.ClusterIPNone {
		t.Errorf("headless clusterIP = %q, want None", created.Spec.ClusterIP)
	}
	if len(created.Spec.ClusterIPs) != 1 || created.Spec.ClusterIPs[0] != corev1.ClusterIPNone {
		t.Errorf("headless clusterIPs = %v, want [None]", created.Spec.ClusterIPs)
	}
	if len(created.Annotations) != 0 {
		t.Errorf("headless annotations = %v, want none (q8s writes no markers)", created.Annotations)
	}

	external := serviceObject("external")
	external.Spec.Type = corev1.ServiceTypeExternalName
	external.Spec.ExternalName = "backend.example.com"
	external.Spec.ClusterIP = "192.0.2.20"
	external.Spec.ClusterIPs = []string{"192.0.2.20"}
	created = createService(t, st, external)
	if created.Spec.ClusterIP != "" {
		t.Errorf("ExternalName clusterIP = %q, want empty", created.Spec.ClusterIP)
	}
	if len(created.Spec.ClusterIPs) != 0 {
		t.Errorf("ExternalName clusterIPs = %v, want empty", created.Spec.ClusterIPs)
	}
}

func TestClusterIPUpdateImmutable(t *testing.T) {
	st := clusterIPStore(t)
	created := createService(t, st, serviceObject("svc"))
	if created.Spec.ClusterIP != "192.0.2.2" {
		t.Fatalf("clusterIP = %q, want 192.0.2.2", created.Spec.ClusterIP)
	}

	changed := created.DeepCopy()
	changed.Spec.ClusterIP = "192.0.2.9"
	changed.Spec.ClusterIPs = []string{"192.0.2.9"}
	_, err := st.UpdateService(changed)
	if !errors.Is(err, store.ErrInvalidClusterIP) {
		t.Fatalf("changed clusterIP error = %v, want ErrInvalidClusterIP", err)
	}
	want := `spec.clusterIP: Invalid value: "192.0.2.9": field is immutable`
	if err.Error() != want {
		t.Errorf("immutable error = %q, want %q", err, want)
	}
	if got := serviceClusterIP(t, st, "svc"); got != "192.0.2.2" {
		t.Errorf("stored clusterIP = %q after refused update, want 192.0.2.2", got)
	}

	toHeadless := created.DeepCopy()
	toHeadless.Spec.ClusterIP = corev1.ClusterIPNone
	toHeadless.Spec.ClusterIPs = []string{corev1.ClusterIPNone}
	_, err = st.UpdateService(toHeadless)
	if !errors.Is(err, store.ErrInvalidClusterIP) {
		t.Fatalf("ClusterIP to None error = %v, want ErrInvalidClusterIP", err)
	}
}

func TestClusterIPUpdateOmittedKeepsStoredAddress(t *testing.T) {
	st := clusterIPStore(t)
	created := createService(t, st, serviceObject("svc"))

	// A PUT that omits clusterIP and clusterIPs keeps the stored address.
	omitted := created.DeepCopy()
	omitted.Spec.ClusterIP = ""
	omitted.Spec.ClusterIPs = nil
	omitted.Labels = map[string]string{"app": "demo-app"}
	updated, err := st.UpdateService(omitted)
	if err != nil {
		t.Fatalf("UpdateService: %v", err)
	}
	if updated.Spec.ClusterIP != "192.0.2.2" {
		t.Errorf("clusterIP after omitted update = %q, want 192.0.2.2", updated.Spec.ClusterIP)
	}
	if len(updated.Spec.ClusterIPs) != 1 || updated.Spec.ClusterIPs[0] != "192.0.2.2" {
		t.Errorf("clusterIPs after omitted update = %v, want [192.0.2.2]", updated.Spec.ClusterIPs)
	}

	// A headless Service stays headless, and its marker survives a PUT that
	// does not repeat the annotations.
	headless := createService(t, st, func() *corev1.Service {
		svc := serviceObject("headless")
		svc.Spec.ClusterIP = corev1.ClusterIPNone
		return svc
	}())
	headlessUpdate := headless.DeepCopy()
	headlessUpdate.Spec.ClusterIP = ""
	headlessUpdate.Spec.ClusterIPs = nil
	headlessUpdate.Annotations = nil
	updated, err = st.UpdateService(headlessUpdate)
	if err != nil {
		t.Fatalf("UpdateService headless: %v", err)
	}
	if updated.Spec.ClusterIP != corev1.ClusterIPNone {
		t.Errorf("headless clusterIP after update = %q, want None", updated.Spec.ClusterIP)
	}
	if len(updated.Annotations) != 0 {
		t.Errorf("headless annotations after update = %v, want none", updated.Annotations)
	}
}

func TestClusterIPDeleteFreesAddress(t *testing.T) {
	st := clusterIPStore(t)
	createService(t, st, serviceObject("one"))
	createService(t, st, serviceObject("two"))
	if err := st.DeleteService("default", "one"); err != nil {
		t.Fatalf("DeleteService: %v", err)
	}
	created := createService(t, st, serviceObject("three"))
	if created.Spec.ClusterIP != "192.0.2.2" {
		t.Errorf("clusterIP after delete = %q, want the freed 192.0.2.2", created.Spec.ClusterIP)
	}
}

func TestClusterIPReloadKeepsAllocations(t *testing.T) {
	file := filepath.Join(t.TempDir(), "store.json")
	st1, err := store.Load(file)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := st1.SetServiceCIDR(testServiceCIDR); err != nil {
		t.Fatalf("SetServiceCIDR: %v", err)
	}
	createService(t, st1, serviceObject("one"))
	createService(t, st1, serviceObject("two"))
	st1.Close()

	st2, err := store.Load(file)
	if err != nil {
		t.Fatalf("Load after restart: %v", err)
	}
	t.Cleanup(st2.Close)
	if err := st2.SetServiceCIDR(testServiceCIDR); err != nil {
		t.Fatalf("SetServiceCIDR after restart: %v", err)
	}
	if got := serviceClusterIP(t, st2, "one"); got != "192.0.2.2" {
		t.Errorf("one after restart = %q, want 192.0.2.2", got)
	}
	if got := serviceClusterIP(t, st2, "two"); got != "192.0.2.3" {
		t.Errorf("two after restart = %q, want 192.0.2.3", got)
	}
	created := createService(t, st2, serviceObject("three"))
	if created.Spec.ClusterIP != "192.0.2.4" {
		t.Errorf("new service after restart = %q, want 192.0.2.4", created.Spec.ClusterIP)
	}
}

func TestClusterIPMigration(t *testing.T) {
	file := filepath.Join(t.TempDir(), "store.json")
	legacy := `{
		"resourceVersion": 7,
		"services": [
			{"metadata":{"name":"old","namespace":"default"},"spec":{"clusterIP":"None","clusterIPs":["None"],"ports":[{"port":80}]}},
			{"metadata":{"name":"headless","namespace":"default","annotations":{"q8s.io/cluster-ip-requested-none":"true"}},"spec":{"clusterIP":"None","clusterIPs":["None"],"ports":[{"port":80}]}},
			{"metadata":{"name":"external","namespace":"default"},"spec":{"type":"ExternalName","externalName":"backend.example.com","clusterIP":"None","clusterIPs":["None"]}}
		]
	}`
	if err := os.WriteFile(file, []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Load(file)
	if err != nil {
		t.Fatalf("Load legacy store: %v", err)
	}
	t.Cleanup(st.Close)
	if err := st.SetServiceCIDR(testServiceCIDR); err != nil {
		t.Fatalf("SetServiceCIDR: %v", err)
	}

	migrated, err := st.MigrateServiceClusterIPs()
	if err != nil {
		t.Fatalf("MigrateServiceClusterIPs: %v", err)
	}
	if migrated != 1 {
		t.Fatalf("migrated %d Services, want 1", migrated)
	}
	old, _ := st.GetService("default", "old")
	if old.Spec.ClusterIP != "192.0.2.2" {
		t.Errorf("migrated clusterIP = %q, want 192.0.2.2", old.Spec.ClusterIP)
	}
	if len(old.Annotations) != 0 {
		t.Errorf("migrated annotations = %v, want none", old.Annotations)
	}
	headless, _ := st.GetService("default", "headless")
	if headless.Spec.ClusterIP != corev1.ClusterIPNone {
		t.Errorf("explicit headless clusterIP = %q, want None (not migrated)", headless.Spec.ClusterIP)
	}
	if len(headless.Annotations) != 0 {
		t.Errorf("headless annotations after migration = %v, want the marker removed", headless.Annotations)
	}
	external, _ := st.GetService("default", "external")
	if external.Spec.ClusterIP != "" {
		t.Errorf("ExternalName clusterIP = %q, want empty", external.Spec.ClusterIP)
	}

	// A second start migrates nothing and keeps the address.
	migrated, err = st.MigrateServiceClusterIPs()
	if err != nil || migrated != 0 {
		t.Fatalf("second migration = %d, %v; want 0, nil", migrated, err)
	}
	if got := serviceClusterIP(t, st, "old"); got != "192.0.2.2" {
		t.Errorf("clusterIP after second migration = %q, want 192.0.2.2", got)
	}

	// A headless Service created after the migration carries no marker. The
	// migration is recorded in the store, so a restart leaves it headless.
	fresh := serviceObject("fresh-headless")
	fresh.Spec.ClusterIP = corev1.ClusterIPNone
	createService(t, st, fresh)
	st.Close()
	st3, err := store.Load(file)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	t.Cleanup(st3.Close)
	if err := st3.SetServiceCIDR(testServiceCIDR); err != nil {
		t.Fatal(err)
	}
	if migrated, err := st3.MigrateServiceClusterIPs(); err != nil || migrated != 0 {
		t.Fatalf("migration after reload = %d, %v; want 0, nil", migrated, err)
	}
	if got := serviceClusterIP(t, st3, "fresh-headless"); got != corev1.ClusterIPNone {
		t.Errorf("headless Service created after the migration = %q after reload, want None", got)
	}
}
