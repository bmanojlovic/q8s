package server

import (
	"net/http"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"q8s/internal/store"
)

func internalEndpointService(t *testing.T, st *store.Store, ns, name string, selector map[string]string) *corev1.Service {
	t.Helper()
	svc, err := st.CreateService(&corev1.Service{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: corev1.ServiceSpec{
			Selector: selector,
			Ports: []corev1.ServicePort{{
				Name:       "http",
				Port:       80,
				TargetPort: intstr.FromInt32(8080),
				Protocol:   corev1.ProtocolTCP,
			}},
		},
	})
	if err != nil {
		t.Fatalf("CreateService: %v", err)
	}
	return svc
}

func internalEndpointPod(t *testing.T, st *store.Store, ns, name, ip string, labels map[string]string) *corev1.Pod {
	t.Helper()
	pod, err := st.CreatePod(&corev1.Pod{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: labels},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app", Image: "example.com/demo-app:1"}},
		},
		Status: corev1.PodStatus{
			Phase:  corev1.PodPending,
			PodIP:  ip,
			PodIPs: []corev1.PodIP{{IP: ip}},
		},
	})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	return pod
}

// TestWatchEndpointSlicesWebSocket: the EndpointSlice view works over the
// generic WebSocket watch transport.
func TestWatchEndpointSlicesWebSocket(t *testing.T) {
	ts, st := newWatchWSTestServer(t)
	internalEndpointService(t, st, "default", "web", map[string]string{"app": "web"})
	internalEndpointPod(t, st, "default", "web-0", "192.0.2.10", map[string]string{"app": "web"})

	c := dialWatchWS(t, ts, "/apis/discovery.k8s.io/v1/namespaces/default/endpointslices?watch=true")
	c.expectSwitchingProtocols()
	time.Sleep(150 * time.Millisecond)

	markPodReady(t, st, "default", "web-0")
	ev := c.readEvent()
	if ev.Type != "MODIFIED" {
		t.Fatalf("event type = %q, want MODIFIED", ev.Type)
	}
	if got := ev.Object["kind"]; got != "EndpointSlice" {
		t.Fatalf("event object kind = %v, want EndpointSlice", got)
	}
	if name := objectName(t, ev); !strings.HasPrefix(name, "web-") {
		t.Fatalf("event object name = %q, want web-*", name)
	}
}

// TestEndpointsRBAC: endpoints and endpointslices use normal authorization.
// The built-in view ClusterRole grants both, and a user without a binding is
// refused.
func TestEndpointsRBAC(t *testing.T) {
	ca := newTestCA(t)
	ts, srv, st := newEnforceTestServer(t, ca)
	internalEndpointService(t, st, "default", "web", map[string]string{"app": "web"})
	internalEndpointPod(t, st, "default", "web-0", "192.0.2.10", map[string]string{"app": "web"})

	alice := tlsClient(ca.issue(t, "alice", nil))
	requireStatus(t, doAs(t, alice, http.MethodGet, ts.URL+"/api/v1/namespaces/default/endpoints", nil), http.StatusForbidden)
	requireStatus(t, doAs(t, alice, http.MethodGet, ts.URL+"/apis/discovery.k8s.io/v1/namespaces/default/endpointslices", nil), http.StatusForbidden)

	createClusterRoleBindingForTest(t, srv, "alice-view", "view",
		rbacv1.Subject{Kind: "User", Name: "alice"})
	requireStatus(t, doAs(t, alice, http.MethodGet, ts.URL+"/api/v1/namespaces/default/endpoints", nil), http.StatusOK)
	requireStatus(t, doAs(t, alice, http.MethodGet, ts.URL+"/apis/discovery.k8s.io/v1/namespaces/default/endpointslices", nil), http.StatusOK)
}
