package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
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
				Name: "http", Port: 80, TargetPort: intstr.FromInt32(8080), Protocol: corev1.ProtocolTCP,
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
				Port: 80, TargetPort: intstr.FromInt32(8080), Protocol: corev1.ProtocolTCP,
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

func installHostsUpdateHooks(t *testing.T, srv *Server, hostsPath string) (*[]string, *[]string, *[]string, *int) {
	t.Helper()
	var starts, restarts, stops []string
	reloads := 0
	srv.startUnitHook = func(name string) { starts = append(starts, name) }
	srv.restartUnitHook = func(name string) { restarts = append(restarts, name) }
	srv.stopUnitHook = func(name string) { stops = append(stops, name) }
	srv.daemonReloadHook = func() error { reloads++; return nil }
	var hostCalls []string
	oldHosts := containerHostsPath
	containerHostsPath = func(container string) (string, error) {
		hostCalls = append(hostCalls, container)
		return hostsPath, nil
	}
	t.Cleanup(func() { containerHostsPath = oldHosts })
	return &starts, &restarts, &stops, &reloads
}

func TestRewriteHostsFileInPlace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hosts")
	original := "192.0.2.1 host.example.com\n" +
		"192.0.2.10 web\n" +
		"192.0.2.10 web.default\n" +
		"198.51.100.7 keep.example.com alias.example.com\n" +
		"# keep comment\n"
	if err := os.WriteFile(path, []byte(original), 0644); err != nil {
		t.Fatal(err)
	}
	beforeInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	beforeIno := beforeInfo.Sys().(*syscall.Stat_t).Ino
	removed := []hostAliasPair{
		{IP: "192.0.2.10", Name: "web"},
		{IP: "198.51.100.7", Name: "alias.example.com"},
	}
	added := []hostAliasPair{
		{IP: "192.0.2.20", Name: "api.example.com"},
		{IP: "2001:db8::1", Name: "v6.example.com"},
		{IP: "198.51.100.7", Name: "keep.example.com"},
	}
	if err := rewriteHostsFile(path, removed, added); err != nil {
		t.Fatalf("rewriteHostsFile: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := "192.0.2.1 host.example.com\n" +
		"192.0.2.10 web.default\n" +
		"198.51.100.7 keep.example.com alias.example.com\n" +
		"# keep comment\n" +
		"192.0.2.20\tapi.example.com\n" +
		"2001:db8::1\tv6.example.com\n"
	if string(got) != want {
		t.Fatalf("hosts file =\n%q\nwant:\n%q", got, want)
	}
	afterInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	afterIno := afterInfo.Sys().(*syscall.Stat_t).Ino
	if beforeIno != afterIno {
		t.Fatalf("hosts file inode changed from %d to %d", beforeIno, afterIno)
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

	hostsPath := filepath.Join(t.TempDir(), "hosts")
	if err := os.WriteFile(hostsPath, []byte("192.0.2.1 host.example.com\n"), 0644); err != nil {
		t.Fatal(err)
	}
	starts, restarts, stops, reloads := installHostsUpdateHooks(t, srv, hostsPath)
	var hostCalls []string
	oldHosts := containerHostsPath
	containerHostsPath = func(container string) (string, error) {
		hostCalls = append(hostCalls, container)
		return hostsPath, nil
	}
	t.Cleanup(func() { containerHostsPath = oldHosts })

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
	if len(*restarts) != 0 {
		t.Fatalf("created Service restarted the hostNetwork pod, restarts %v", *restarts)
	}
	if len(*starts) != 0 {
		t.Fatalf("created Service started the hostNetwork pod, starts %v", *starts)
	}
	if len(*stops) != 0 {
		t.Fatalf("created Service stopped the hostNetwork pod, stops %v", *stops)
	}
	if *reloads == 0 {
		t.Fatal("created Service did not daemon-reload after rewriting the unit")
	}
	wantContainer := names.Host(names.KindPodContainer, "default", "host-web", "")
	if len(hostCalls) != 1 || hostCalls[0] != wantContainer {
		t.Fatalf("hosts update hooks = %v, want one call for %q", hostCalls, wantContainer)
	}
	hostsData, err := os.ReadFile(hostsPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"127.53.1.10\tweb",
		"127.53.1.10\tweb.default",
		"127.53.1.10\tweb.default.svc",
		"127.53.1.10\tweb.default.svc.cluster.local",
	} {
		if !strings.Contains(string(hostsData), line+"\n") {
			t.Fatalf("created Service did not add %q to hosts:\n%s", line, hostsData)
		}
	}

	*starts, *restarts, *stops, hostCalls = nil, nil, nil, nil
	*reloads = 0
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
	if len(*restarts) != 0 || len(*starts) != 0 || len(*stops) != 0 {
		t.Fatalf("deleted Service touched units: stops %v starts %v restarts %v", *stops, *starts, *restarts)
	}
	if *reloads == 0 {
		t.Fatal("deleted Service did not daemon-reload after rewriting the unit")
	}
	if len(hostCalls) != 1 || hostCalls[0] != wantContainer {
		t.Fatalf("delete hosts update hooks = %v, want one call for %q", hostCalls, wantContainer)
	}
	hostsData, err = os.ReadFile(hostsPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(hostsData) != "192.0.2.1 host.example.com\n" {
		t.Fatalf("deleted Service did not remove its hosts entries:\n%s", hostsData)
	}
}

func hostNetworkDeploymentForServiceTest() *appsv1.Deployment {
	one := int32(1)
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "hostdep", Namespace: "default"},
		Spec: appsv1.DeploymentSpec{
			Replicas: &one,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "web"}},
				Spec: corev1.PodSpec{
					HostNetwork: true,
					DNSPolicy:   corev1.DNSClusterFirstWithHostNet,
					Containers: []corev1.Container{{
						Name:  "app",
						Image: "example.com/demo-app:1",
						Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: 8080}},
					}},
				},
			},
		},
	}
}

func TestServiceCreateAndDeleteRerenderHostNetworkDeployment(t *testing.T) {
	st := store.New()
	if err := st.SetServiceCIDR("172.30.0.0/16"); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	srv := &Server{config: Config{
		Store: st, QuadletDir: dir, Mode: systemd.ModeRootless, HostGatewayIP: "169.254.1.2",
	}}
	created, err := st.CreateDeployment(hostNetworkDeploymentForServiceTest())
	if err != nil {
		t.Fatal(err)
	}
	srv.generateDeploymentQuadlets(created)
	path := filepath.Join(dir, names.Host(names.KindPodContainerFile, "default", "hostdep-0", ""))

	hostsPath := filepath.Join(t.TempDir(), "hosts")
	if err := os.WriteFile(hostsPath, []byte("192.0.2.1 host.example.com\n"), 0644); err != nil {
		t.Fatal(err)
	}
	starts, restarts, stops, reloads := installHostsUpdateHooks(t, srv, hostsPath)
	var hostCalls []string
	oldHosts := containerHostsPath
	containerHostsPath = func(container string) (string, error) {
		hostCalls = append(hostCalls, container)
		return hostsPath, nil
	}
	t.Cleanup(func() { containerHostsPath = oldHosts })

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
	if !strings.Contains(string(after), "AddHost=web:127.53.1.10\n") {
		t.Fatalf("created Service did not rewrite the instance unit:\n%s", after)
	}
	if len(*restarts) != 0 || len(*starts) != 0 || len(*stops) != 0 {
		t.Fatalf("created Service touched instance units: stops %v starts %v restarts %v", *stops, *starts, *restarts)
	}
	if *reloads == 0 {
		t.Fatal("created Service did not daemon-reload the instance")
	}
	wantContainer := names.Host(names.KindPodContainer, "default", "hostdep-0", "")
	if len(hostCalls) != 1 || hostCalls[0] != wantContainer {
		t.Fatalf("hosts update hooks = %v, want one call for %q", hostCalls, wantContainer)
	}
	hostsData, err := os.ReadFile(hostsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(hostsData), "127.53.1.10\tweb\n") {
		t.Fatalf("created Service did not update the instance hosts file:\n%s", hostsData)
	}

	*starts, *restarts, *stops, hostCalls = nil, nil, nil, nil
	*reloads = 0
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
		t.Fatalf("deleted Service left AddHost entries in the instance unit:\n%s", after)
	}
	if len(*restarts) != 0 || len(*starts) != 0 || len(*stops) != 0 {
		t.Fatalf("deleted Service touched instance units: stops %v starts %v restarts %v", *stops, *starts, *restarts)
	}
	if len(hostCalls) != 1 || hostCalls[0] != wantContainer {
		t.Fatalf("delete hosts update hooks = %v, want one call for %q", hostCalls, wantContainer)
	}
	hostsData, err = os.ReadFile(hostsPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(hostsData) != "192.0.2.1 host.example.com\n" {
		t.Fatalf("deleted Service did not remove the instance hosts entries:\n%s", hostsData)
	}
}

func TestHostNetworkDeploymentTemplateEnvChangeStillRestarts(t *testing.T) {
	st := store.New()
	if err := st.SetServiceCIDR("172.30.0.0/16"); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	srv := &Server{config: Config{
		Store: st, QuadletDir: dir, Mode: systemd.ModeRootless, HostGatewayIP: "169.254.1.2",
	}}
	created, err := st.CreateDeployment(hostNetworkDeploymentForServiceTest())
	if err != nil {
		t.Fatal(err)
	}
	srv.generateDeploymentQuadlets(created)

	hostsPath := filepath.Join(t.TempDir(), "hosts")
	if err := os.WriteFile(hostsPath, []byte("192.0.2.1 host.example.com\n"), 0644); err != nil {
		t.Fatal(err)
	}
	starts, restarts, stops, _ := installHostsUpdateHooks(t, srv, hostsPath)
	var hostCalls []string
	oldHosts := containerHostsPath
	containerHostsPath = func(container string) (string, error) {
		hostCalls = append(hostCalls, container)
		return hostsPath, nil
	}
	t.Cleanup(func() { containerHostsPath = oldHosts })

	rec := patchDeploymentBody(t, srv, "hostdep",
		`{"spec":{"template":{"spec":{"containers":[{"name":"app","image":"example.com/demo-app:1","env":[{"name":"FOO","value":"bar"}]}]}}}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch status = %d, body %s", rec.Code, rec.Body.String())
	}
	content := readQuadletFile(t, srv.config.QuadletDir, "default_hostdep-0.container")
	if !strings.Contains(content, "FOO=bar") {
		t.Fatalf("env change was not written:\n%s", content)
	}
	unit := names.Host(names.KindPodService, "default", "hostdep-0")
	if !hasCall(*stops, unit) || !hasCall(*starts, unit) {
		t.Fatalf("template env change did not replace the instance: stops %v starts %v restarts %v", *stops, *starts, *restarts)
	}
	if len(hostCalls) != 0 {
		t.Fatalf("template env change updated hosts instead of restarting: %v", hostCalls)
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
