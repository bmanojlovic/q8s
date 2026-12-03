package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"q8s/internal/names"
	"q8s/internal/store"
	"q8s/internal/systemd"
)

func hostNetworkServiceTestPod(name string, policy corev1.DNSPolicy) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			Labels:    map[string]string{"app": "web"},
		},
		Spec: corev1.PodSpec{
			HostNetwork: true,
			DNSPolicy:   policy,
			Containers: []corev1.Container{{
				Name:  "app",
				Image: "example.com/demo-app:1",
				Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: 8080}},
			}},
		},
	}
}

func TestHostAliasesForClusterFirstWithHostNet(t *testing.T) {
	st := store.New()
	if err := st.SetServiceCIDR("172.30.0.0/16"); err != nil {
		t.Fatal(err)
	}
	web := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec: corev1.ServiceSpec{
			ClusterIP: "172.30.1.10",
			Selector:  map[string]string{"app": "web"},
			Ports: []corev1.ServicePort{{
				Name: "http", Port: 80, TargetPort: intstr.FromInt(8080), Protocol: corev1.ProtocolTCP,
			}},
		},
	}
	headless := web.DeepCopy()
	headless.Name = "headless"
	headless.Spec.ClusterIP = corev1.ClusterIPNone
	for _, svc := range []*corev1.Service{web, headless} {
		if _, err := st.CreateService(svc); err != nil {
			t.Fatal(err)
		}
	}

	s := &Server{config: Config{Store: st, Mode: systemd.ModeRootless, HostGatewayIP: "169.254.1.2"}}
	aliases := s.hostAliasesFor("default", &hostNetworkServiceTestPod("host-web", corev1.DNSClusterFirstWithHostNet).Spec)
	if len(aliases) != 1 {
		t.Fatalf("aliases = %+v, want one entry for the Service with a ClusterIP", aliases)
	}
	wantNames := []string{"web", "web.default", "web.default.svc", "web.default.svc.cluster.local"}
	if aliases[0].IP != "127.53.1.10" || len(aliases[0].Names) != len(wantNames) {
		t.Fatalf("alias = %+v, want 127.53.1.10 with %v", aliases[0], wantNames)
	}
	for i, want := range wantNames {
		if aliases[0].Names[i] != want {
			t.Fatalf("alias names = %v, want %v", aliases[0].Names, wantNames)
		}
	}

	for _, tc := range []struct {
		name string
		spec corev1.PodSpec
	}{
		{name: "other dnsPolicy", spec: hostNetworkServiceTestPod("host-web", corev1.DNSClusterFirst).Spec},
		{name: "non hostNetwork", spec: func() corev1.PodSpec {
			pod := hostNetworkServiceTestPod("web", corev1.DNSClusterFirstWithHostNet)
			pod.Spec.HostNetwork = false
			return pod.Spec
		}()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if aliases := s.hostAliasesFor("default", &tc.spec); len(aliases) != 0 {
				t.Fatalf("aliases = %+v, want none", aliases)
			}
		})
	}
}

func TestServiceNetworkPlanUsesHostGatewayForHostNetworkBackend(t *testing.T) {
	st := store.New()
	if err := st.SetServiceCIDR("172.30.0.0/16"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateService(&corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec: corev1.ServiceSpec{
			ClusterIP: "172.30.1.10",
			Selector:  map[string]string{"app": "web"},
			Ports: []corev1.ServicePort{{
				Name: "http", Port: 80, TargetPort: intstr.FromString("http"), Protocol: corev1.ProtocolTCP,
			}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	pod := hostNetworkServiceTestPod("host-web", corev1.DNSClusterFirstWithHostNet)
	pod.Status = corev1.PodStatus{
		Phase: corev1.PodRunning,
		PodIP: "192.0.2.50",
		Conditions: []corev1.PodCondition{{
			Type: corev1.PodReady, Status: corev1.ConditionTrue,
		}},
	}
	if _, err := st.CreatePod(pod); err != nil {
		t.Fatal(err)
	}
	s := &Server{config: Config{Store: st, Mode: systemd.ModeRootless, HostGatewayIP: "169.254.1.2"}}
	plan := s.serviceNetworkPlan()
	ns := plan.Namespaces["default"]
	if ns == nil || len(ns.Services) != 1 || len(ns.Services[0].Ports) != 1 {
		t.Fatalf("plan = %+v, want one Service with one port", plan)
	}
	backends := ns.Services[0].Ports[0].Backends
	if len(backends) != 1 || backends[0].IP != "169.254.1.2" || backends[0].Port != 8080 {
		t.Fatalf("backends = %+v, want one at the rootless host gateway on the named port", backends)
	}
}

func TestHostAliasesForShortServiceCIDR(t *testing.T) {
	st := store.New()
	if err := st.SetServiceCIDR("172.16.0.0/12"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateService(&corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec: corev1.ServiceSpec{
			ClusterIP: "172.30.1.10",
			Ports: []corev1.ServicePort{{
				Port: 80, TargetPort: intstr.FromInt(8080), Protocol: corev1.ProtocolTCP,
			}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	s := &Server{config: Config{Store: st, Mode: systemd.ModeRootless, HostGatewayIP: "169.254.1.2"}}
	pod := hostNetworkServiceTestPod("host-web", corev1.DNSClusterFirstWithHostNet)
	if aliases := s.hostAliasesFor("default", &pod.Spec); len(aliases) != 0 {
		t.Fatalf("aliases = %+v, want none for a service CIDR shorter than /16", aliases)
	}
}

func serviceNetworkBody(name, clusterIP string) map[string]interface{} {
	return map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Service",
		"metadata":   map[string]interface{}{"name": name, "namespace": "default"},
		"spec": map[string]interface{}{
			"type":      "ClusterIP",
			"clusterIP": clusterIP,
			"selector":  map[string]string{"app": "web"},
			"ports": []interface{}{
				map[string]interface{}{"name": "http", "port": 80, "targetPort": 8080, "protocol": "TCP"},
			},
		},
	}
}

func TestServiceCreateAndDeleteRerenderHostNetworkPod(t *testing.T) {
	st := store.New()
	if err := st.SetServiceCIDR("172.30.0.0/16"); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	srv := &Server{config: Config{
		Store: st, QuadletDir: dir, Mode: systemd.ModeRootless, HostGatewayIP: "169.254.1.2",
	}}
	pod := hostNetworkServiceTestPod("host-web", corev1.DNSClusterFirstWithHostNet)
	created, err := st.CreatePod(pod)
	if err != nil {
		t.Fatal(err)
	}
	if !srv.generatePodQuadlet(created) {
		t.Fatal("initial hostNetwork pod quadlet was not generated")
	}
	path := filepath.Join(dir, names.Host(names.KindPodContainerFile, "default", "host-web", ""))
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(before), "AddHost=") {
		t.Fatalf("pod without a Service already has AddHost entries:\n%s", before)
	}

	var restarts []string
	srv.restartUnitHook = func(name string) { restarts = append(restarts, name) }

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/namespaces/default/services",
		strings.NewReader(mustJSON(t, serviceNetworkBody("web", "172.30.1.10"))))
	srv.handleServices(rec, req, "default", "")
	if rec.Code != http.StatusCreated {
		t.Fatalf("service create status = %d, body %s", rec.Code, rec.Body.String())
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"AddHost=web:127.53.1.10",
		"AddHost=web.default:127.53.1.10",
		"AddHost=web.default.svc:127.53.1.10",
		"AddHost=web.default.svc.cluster.local:127.53.1.10",
	} {
		if !strings.Contains(string(after), line+"\n") {
			t.Fatalf("created Service did not add %q:\n%s", line, after)
		}
	}
	if !hasCall(restarts, names.Host(names.KindPodService, "default", "host-web")) {
		t.Fatalf("created Service did not restart the hostNetwork pod, restarts %v", restarts)
	}

	restarts = nil
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/namespaces/default/services/web", nil)
	srv.handleServices(rec, req, "default", "web")
	if rec.Code != http.StatusOK {
		t.Fatalf("service delete status = %d, body %s", rec.Code, rec.Body.String())
	}
	after, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(after), "AddHost=") {
		t.Fatalf("deleted Service left AddHost entries:\n%s", after)
	}
	if !hasCall(restarts, names.Host(names.KindPodService, "default", "host-web")) {
		t.Fatalf("deleted Service did not restart the hostNetwork pod, restarts %v", restarts)
	}
}

func mustJSON(t *testing.T, value interface{}) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
