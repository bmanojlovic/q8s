package server

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"q8s/internal/store"
)

// TestNodePortPublishIsRenderOnly: as in Kubernetes, a NodePort Service never
// shows up in the stored pod spec as a hostPort. q8s adds the publish only to
// the pod it renders (instance 0). Before, the stored instance carried it, so
// a later update of the same Service collided with its own nodePort.
func TestNodePortPublishIsRenderOnly(t *testing.T) {
	st := store.New()
	s := &Server{config: Config{Store: st}}
	nodePort := int32(store.NodePortMin + 314)
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "brain", Namespace: "default"},
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeNodePort,
			Selector: map[string]string{"app": "brain"},
			Ports:    []corev1.ServicePort{{Port: 13131, TargetPort: intstr.FromInt32(13131), NodePort: nodePort}},
		},
	}
	if _, err := st.CreateService(svc); err != nil {
		t.Fatal(err)
	}
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "brain", Namespace: "default"},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "brain"}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: "c", Image: "demo-app:1", Ports: []corev1.ContainerPort{{ContainerPort: 13131}},
			}}},
		}},
	}
	stored := s.materializeDeploymentInstance(dep, 0)
	for _, cp := range stored.Spec.Containers[0].Ports {
		if cp.HostPort != 0 {
			t.Fatalf("stored instance carries a hostPort: %+v", stored.Spec.Containers[0].Ports)
		}
	}
	rendered := s.instanceRenderPod(stored, 0)
	found := false
	for _, cp := range rendered.Spec.Containers[0].Ports {
		if cp.ContainerPort == 13131 && cp.HostPort == nodePort {
			found = true
		}
	}
	if !found {
		t.Fatalf("rendered instance 0 lacks the nodePort publish: %+v", rendered.Spec.Containers[0].Ports)
	}
	if len(stored.Spec.Containers[0].Ports) != 1 {
		t.Fatal("rendering mutated the stored pod")
	}
	if r1 := s.instanceRenderPod(s.materializeDeploymentInstance(dep, 1), 1); len(r1.Spec.Containers[0].Ports) != 1 {
		t.Fatalf("instance 1 got a publish: %+v", r1.Spec.Containers[0].Ports)
	}
	// With the stored pod clean, the Service no longer collides with itself.
	if _, err := st.CreatePod(stored); err != nil {
		t.Fatal(err)
	}
	if port, pod, conflict := s.serviceNodePortConflict(svc); conflict {
		t.Fatalf("Service collides with its own nodePort %d on %s", port, pod)
	}
}
