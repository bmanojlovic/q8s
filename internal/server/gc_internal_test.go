package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"q8s/internal/store"
)

func newGCTestServer(t *testing.T) (*store.Store, *Server) {
	t.Helper()
	st := store.New()
	srv := &Server{config: Config{
		Store:      st,
		QuadletDir: t.TempDir(),
		ConfigDir:  t.TempDir(),
		TraefikDir: t.TempDir(),
	}}
	return st, srv
}

func gcOldTime() metav1.Time {
	return metav1.NewTime(time.Now().Add(-time.Minute))
}

func gcDeployment(ns, name string, owners ...metav1.OwnerReference) *appsv1.Deployment {
	replicas := int32(1)
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         ns,
			CreationTimestamp: gcOldTime(),
			OwnerReferences:   owners,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "app", Image: "nginx"}},
			}},
		},
	}
}

func gcOwnerRef(apiVersion, kind, name string, uid types.UID) metav1.OwnerReference {
	return metav1.OwnerReference{APIVersion: apiVersion, Kind: kind, Name: name, UID: uid}
}

func TestGCDeletesDependentAfterOwnerDeleteThroughAPI(t *testing.T) {
	st, srv := newGCTestServer(t)
	cm, err := st.CreateConfigMap(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "cfg", Namespace: "default"},
	})
	if err != nil {
		t.Fatalf("CreateConfigMap: %v", err)
	}
	dep, err := st.CreateDeployment(gcDeployment("default", "web", gcOwnerRef("v1", "ConfigMap", cm.Name, cm.UID)))
	if err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}
	srv.generateDeploymentQuadlets(dep)
	recordPodmanCommand(t)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/namespaces/default/configmaps/cfg", nil)
	srv.handleConfigMaps(rec, req, "default", "cfg")
	if rec.Code != http.StatusOK {
		t.Fatalf("configmap delete status = %d, body %s", rec.Code, rec.Body.String())
	}

	srv.CollectGarbage(context.Background())

	if _, err := st.GetDeployment("default", "web"); err == nil {
		t.Fatal("dependent Deployment survived after its ConfigMap owner was deleted")
	}
	if _, err := st.GetPod("default", "web-0"); err == nil {
		t.Fatal("dependent Deployment replica pod survived the collected Deployment")
	}
	for _, path := range podQuadletPaths(srv.config.QuadletDir, "default", "web-0", &dep.Spec.Template.Spec) {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("quadlet %s survived the collected Deployment, stat err=%v", path, err)
		}
	}
}

func TestGCMissingOwnerOfUnknownKindIsKept(t *testing.T) {
	st, srv := newGCTestServer(t)
	if _, err := st.CreateDeployment(gcDeployment("default", "web",
		gcOwnerRef("example.com/v1", "Widget", "thing", "widget-uid"))); err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}

	srv.CollectGarbage(context.Background())

	if _, err := st.GetDeployment("default", "web"); err != nil {
		t.Fatal("dependent with an unknown owner kind was collected")
	}
}

// TestGCCustomKindNamedLikeBuiltinIsKept: a custom resource kind that reuses
// a built-in name in another group is not judged by the built-in store.
func TestGCCustomKindNamedLikeBuiltinIsKept(t *testing.T) {
	st, srv := newGCTestServer(t)
	if _, err := st.CreateDeployment(gcDeployment("default", "web",
		gcOwnerRef("example.com/v1", "Service", "thing", "custom-uid"))); err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}

	srv.CollectGarbage(context.Background())
	srv.CollectGarbage(context.Background())

	if _, err := st.GetDeployment("default", "web"); err != nil {
		t.Fatal("dependent of a custom kind named like a built-in was collected")
	}
}

func TestGCOwnerResolverCanDeclareOwnerMissing(t *testing.T) {
	st, srv := newGCTestServer(t)
	if _, err := st.CreateDeployment(gcDeployment("default", "web",
		gcOwnerRef("example.com/v1", "Widget", "thing", "widget-uid"))); err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}
	srv.AddOwnerResolver(func(apiVersion, kind, namespace, name string, uid types.UID) (bool, bool) {
		if kind == "Widget" {
			return true, false
		}
		return false, false
	})

	srv.CollectGarbage(context.Background())

	if _, err := st.GetDeployment("default", "web"); err == nil {
		t.Fatal("dependent was kept after a known resolver reported its owner missing")
	}
}

func TestGCPresentOwnerKeepsDependent(t *testing.T) {
	st, srv := newGCTestServer(t)
	cm, err := st.CreateConfigMap(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "cfg", Namespace: "default"},
	})
	if err != nil {
		t.Fatalf("CreateConfigMap: %v", err)
	}
	if _, err := st.CreateDeployment(gcDeployment("default", "web",
		gcOwnerRef("v1", "ConfigMap", cm.Name, cm.UID))); err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}

	srv.CollectGarbage(context.Background())

	if _, err := st.GetDeployment("default", "web"); err != nil {
		t.Fatal("dependent with a live owner was collected")
	}
}

func TestGCPartialOwnerLossRemovesOnlyGoneReference(t *testing.T) {
	st, srv := newGCTestServer(t)
	secret, err := st.CreateSecret(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "s", Namespace: "default"},
	})
	if err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}
	if _, err := st.CreateDeployment(gcDeployment("default", "web",
		gcOwnerRef("v1", "ConfigMap", "gone", "gone-uid"),
		gcOwnerRef("v1", "Secret", secret.Name, secret.UID))); err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}

	srv.CollectGarbage(context.Background())

	dep, err := st.GetDeployment("default", "web")
	if err != nil {
		t.Fatal("dependent with one live owner was collected")
	}
	if len(dep.OwnerReferences) != 1 {
		t.Fatalf("ownerReferences = %v, want only the live Secret", dep.OwnerReferences)
	}
	if dep.OwnerReferences[0].Kind != "Secret" || dep.OwnerReferences[0].UID != secret.UID {
		t.Fatalf("kept owner reference = %v, want the live Secret", dep.OwnerReferences[0])
	}
}

func TestOrphanPropagationKeepsDependentAndStripsReference(t *testing.T) {
	st, srv := newGCTestServer(t)
	cm, err := st.CreateConfigMap(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "cfg", Namespace: "default"},
	})
	if err != nil {
		t.Fatalf("CreateConfigMap: %v", err)
	}
	if _, err := st.CreateDeployment(gcDeployment("default", "web",
		gcOwnerRef("v1", "ConfigMap", cm.Name, cm.UID))); err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/namespaces/default/configmaps/cfg",
		strings.NewReader(`{"propagationPolicy":"Orphan"}`))
	req.Header.Set("Content-Type", "application/json")
	srv.handleConfigMaps(rec, req, "default", "cfg")
	if rec.Code != http.StatusOK {
		t.Fatalf("orphan delete status = %d, body %s", rec.Code, rec.Body.String())
	}

	if _, err := st.GetConfigMap("default", "cfg"); err == nil {
		t.Fatal("orphan delete left the owner ConfigMap in the store")
	}
	dep, err := st.GetDeployment("default", "web")
	if err != nil {
		t.Fatal("orphan delete removed the dependent Deployment")
	}
	if len(dep.OwnerReferences) != 0 {
		t.Fatalf("orphan delete kept ownerReferences %v", dep.OwnerReferences)
	}

	srv.CollectGarbage(context.Background())
	if _, err := st.GetDeployment("default", "web"); err != nil {
		t.Fatal("GC collected the orphaned dependent")
	}
}

func TestOrphanPropagationQueryParameter(t *testing.T) {
	st, srv := newGCTestServer(t)
	cm, err := st.CreateConfigMap(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "cfg", Namespace: "default"},
	})
	if err != nil {
		t.Fatalf("CreateConfigMap: %v", err)
	}
	if _, err := st.CreateDeployment(gcDeployment("default", "web",
		gcOwnerRef("v1", "ConfigMap", cm.Name, cm.UID))); err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodDelete,
		"/api/v1/namespaces/default/configmaps/cfg?propagationPolicy=Orphan", nil)
	srv.handleConfigMaps(rec, req, "default", "cfg")
	if rec.Code != http.StatusOK {
		t.Fatalf("orphan delete status = %d, body %s", rec.Code, rec.Body.String())
	}
	dep, err := st.GetDeployment("default", "web")
	if err != nil {
		t.Fatal("orphan delete removed the dependent Deployment")
	}
	if len(dep.OwnerReferences) != 0 {
		t.Fatalf("orphan delete kept ownerReferences %v", dep.OwnerReferences)
	}
}

func TestGCDoesNotCollectFreshDependentOnFirstPass(t *testing.T) {
	st, srv := newGCTestServer(t)
	replicas := int32(1)
	if _, err := st.CreateDeployment(&appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "web",
			Namespace: "default",
			OwnerReferences: []metav1.OwnerReference{
				gcOwnerRef("v1", "ConfigMap", "gone", "gone-uid"),
			},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "app", Image: "nginx"}},
			}},
		},
	}); err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}

	srv.CollectGarbage(context.Background())
	if _, err := st.GetDeployment("default", "web"); err != nil {
		t.Fatal("fresh dependent was collected on its first pass")
	}
	srv.CollectGarbage(context.Background())
	if _, err := st.GetDeployment("default", "web"); err == nil {
		t.Fatal("dependent was not collected after its owner was absent on two passes")
	}
}

func TestGCLeavesDeploymentReplicaPodsAlone(t *testing.T) {
	st, srv := newGCTestServer(t)
	dep, err := st.CreateDeployment(gcDeployment("default", "web"))
	if err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}
	srv.generateDeploymentQuadlets(dep)
	// Delete only the Deployment entry, leaving its materialized replica Pod
	// behind. That is the shape the GC must not fight.
	if err := st.DeleteDeployment("default", "web"); err != nil {
		t.Fatalf("DeleteDeployment: %v", err)
	}

	srv.CollectGarbage(context.Background())

	pod, err := st.GetPod("default", "web-0")
	if err != nil {
		t.Fatal("GC removed a Deployment replica Pod")
	}
	if len(pod.OwnerReferences) == 0 || pod.OwnerReferences[0].Kind != "Deployment" {
		t.Fatalf("replica Pod ownerReferences = %v, want its Deployment", pod.OwnerReferences)
	}
}

func TestDeleteRejectsInvalidPropagationPolicy(t *testing.T) {
	_, srv := newGCTestServer(t)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodDelete,
		"/api/v1/namespaces/default/configmaps/cfg?propagationPolicy=Sometimes", nil)
	srv.handleConfigMaps(rec, req, "default", "cfg")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid propagationPolicy status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}
