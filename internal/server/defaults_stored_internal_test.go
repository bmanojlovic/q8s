package server

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"q8s/internal/store"
)

// TestDefaultStoredObjects: objects stored by an older q8s, without the API
// defaults, get them at startup, as kube-apiserver defaults on read. A second
// pass changes nothing.
func TestDefaultStoredObjects(t *testing.T) {
	st := store.New()
	s := &Server{config: Config{Store: st}}
	if _, err := st.CreateService(&corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "supervisor", Namespace: "default"},
		Spec:       corev1.ServiceSpec{Selector: map[string]string{"app": "x"}, Ports: []corev1.ServicePort{{Port: 80}}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateDeployment(&appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "web"}},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "demo-app:1"}}},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreatePod(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "solo", Namespace: "default"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "demo-app:1"}}},
	}); err != nil {
		t.Fatal(err)
	}

	s.DefaultStoredObjects()

	svc, _ := st.GetService("default", "supervisor")
	if svc.Spec.SessionAffinity != corev1.ServiceAffinityNone || svc.Spec.InternalTrafficPolicy == nil {
		t.Fatalf("service not defaulted: %+v", svc.Spec)
	}
	dep, _ := st.GetDeployment("default", "web")
	if dep.Spec.ProgressDeadlineSeconds == nil || *dep.Spec.ProgressDeadlineSeconds != 600 ||
		dep.Spec.Template.Spec.DNSPolicy != corev1.DNSClusterFirst {
		t.Fatalf("deployment not defaulted: %+v", dep.Spec)
	}
	pod, _ := st.GetPod("default", "solo")
	if pod.Spec.DNSPolicy != corev1.DNSClusterFirst || pod.Spec.Containers[0].TerminationMessagePath == "" {
		t.Fatalf("pod not defaulted: %+v", pod.Spec)
	}

	rv := st.ResourceVersion()
	s.DefaultStoredObjects()
	if got := st.ResourceVersion(); got != rv {
		t.Fatalf("second pass changed objects: rv %d -> %d", rv, got)
	}
}
