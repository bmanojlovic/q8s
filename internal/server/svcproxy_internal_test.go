package server

import (
	"net"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"q8s/internal/store"
	"q8s/internal/systemd"
)

func svcProxyTestService(namespace, name, clusterIP string, ports ...corev1.ServicePort) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: corev1.ServiceSpec{
			ClusterIP: clusterIP,
			Ports:     ports,
		},
	}
}

func TestSvcProxyDesiredSet(t *testing.T) {
	st := store.New()
	if err := st.SetServiceCIDR("172.30.0.0/16"); err != nil {
		t.Fatal(err)
	}
	hostPod := hostNetworkServiceTestPod("host-web", corev1.DNSClusterFirstWithHostNet)
	if _, err := st.CreatePod(hostPod); err != nil {
		t.Fatal(err)
	}
	plain := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "plain", Namespace: "other"},
		Spec: corev1.PodSpec{
			DNSPolicy:  corev1.DNSClusterFirstWithHostNet,
			Containers: []corev1.Container{{Name: "app", Image: "example.com/demo-app:1"}},
		},
	}
	if _, err := st.CreatePod(plain); err != nil {
		t.Fatal(err)
	}
	replicas := int32(1)
	if _, err := st.CreateDeployment(&appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "edge", Namespace: "depns"},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Template: corev1.PodTemplateSpec{
				Spec: hostNetworkServiceTestPod("edge", corev1.DNSClusterFirstWithHostNet).Spec,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	services := []*corev1.Service{
		svcProxyTestService("default", "web", "172.30.1.10",
			corev1.ServicePort{Name: "http", Port: 80, TargetPort: intstr.FromInt32(8080), Protocol: corev1.ProtocolTCP},
			corev1.ServicePort{Name: "dns", Port: 53, TargetPort: intstr.FromInt32(5353), Protocol: corev1.ProtocolUDP},
			corev1.ServicePort{Name: "metrics", Port: 9090, TargetPort: intstr.FromInt32(9090)},
		),
		svcProxyTestService("default", "headless", corev1.ClusterIPNone,
			corev1.ServicePort{Port: 81, TargetPort: intstr.FromInt32(8081), Protocol: corev1.ProtocolTCP},
		),
		svcProxyTestService("other", "other", "172.30.2.10",
			corev1.ServicePort{Port: 80, TargetPort: intstr.FromInt32(8080), Protocol: corev1.ProtocolTCP},
		),
		svcProxyTestService("depns", "api", "172.30.3.10",
			corev1.ServicePort{Port: 8443, TargetPort: intstr.FromInt32(8443), Protocol: corev1.ProtocolTCP},
		),
	}
	for _, svc := range services {
		if _, err := st.CreateService(svc); err != nil {
			t.Fatal(err)
		}
	}

	s := &Server{config: Config{Store: st, Mode: systemd.ModeRootless}}
	desired := s.svcProxyDesired()

	for _, key := range []string{"default/web/80", "default/web/9090", "depns/api/8443"} {
		if _, ok := desired[key]; !ok {
			t.Fatalf("desired set is missing %q: %+v", key, desired)
		}
	}
	for _, key := range []string{"default/web/53", "default/headless/81", "other/other/80"} {
		if _, ok := desired[key]; ok {
			t.Fatalf("desired set contains %q, want it skipped", key)
		}
	}
	if got, want := desired["default/web/80"], (svcProxyTarget{
		Key: "default/web/80", Namespace: "default", Service: "web", Port: 80,
		Listen: "127.53.1.10:80", Target: "172.30.1.10:80",
	}); got != want {
		t.Fatalf("default/web/80 = %+v, want %+v", got, want)
	}
}

type fakeSvcProxyHelper struct {
	adds    map[string]string
	removes []string
}

func (f *fakeSvcProxyHelper) Add(key, target string, fd int) error {
	if fd < 0 {
		return os.ErrInvalid
	}
	if f.adds == nil {
		f.adds = make(map[string]string)
	}
	f.adds[key] = target
	return nil
}

func (f *fakeSvcProxyHelper) Remove(key string) error {
	f.removes = append(f.removes, key)
	delete(f.adds, key)
	return nil
}

func TestSvcProxyListenersDiff(t *testing.T) {
	var byAddress = make(map[string]net.Listener)
	listen := func(network, address string) (net.Listener, error) {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err == nil {
			byAddress[address] = ln
		}
		return ln, err
	}
	listeners := newSvcProxyListeners(listen, nil, nil)
	defer listeners.closeAll()
	helper := &fakeSvcProxyHelper{}

	a := svcProxyTarget{Key: "default/a/80", Listen: "127.53.1.1:80", Target: "172.30.1.1:80"}
	b := svcProxyTarget{Key: "default/b/81", Listen: "127.53.1.2:81", Target: "172.30.1.2:81"}
	desired := map[string]svcProxyTarget{a.Key: a, b.Key: b}
	if err := listeners.apply(desired, helper); err != nil {
		t.Fatal(err)
	}
	if len(helper.adds) != 2 || helper.adds[a.Key] != a.Target || helper.adds[b.Key] != b.Target {
		t.Fatalf("adds = %+v, want both targets", helper.adds)
	}

	if err := listeners.apply(map[string]svcProxyTarget{a.Key: a}, helper); err != nil {
		t.Fatal(err)
	}
	if len(helper.removes) != 1 || helper.removes[0] != b.Key {
		t.Fatalf("removes = %v, want [%s]", helper.removes, b.Key)
	}
	if len(helper.adds) != 1 || helper.adds[a.Key] != a.Target {
		t.Fatalf("adds after remove = %+v, want only %s", helper.adds, a.Key)
	}
	if _, ok := byAddress[b.Listen]; !ok {
		t.Fatal("listener b was never created")
	}
	if conn, err := net.Dial("tcp", listenersAddress(byAddress[b.Listen].Addr())); err == nil {
		conn.Close()
		t.Fatalf("removed listener %s still accepts connections", b.Listen)
	}

	// A changed target on the same key must remove the old helper listener
	// and add the new one.
	a2 := a
	a2.Target = "172.30.1.99:80"
	if err := listeners.apply(map[string]svcProxyTarget{a.Key: a2}, helper); err != nil {
		t.Fatal(err)
	}
	if len(helper.removes) != 2 || helper.removes[1] != a.Key {
		t.Fatalf("removes = %v, want a second remove of %s", helper.removes, a.Key)
	}
	if helper.adds[a.Key] != a2.Target {
		t.Fatalf("add after target change = %q, want %q", helper.adds[a.Key], a2.Target)
	}
}

func listenersAddress(addr net.Addr) string {
	return addr.String()
}

func TestSvcProxyBindEACCESRecordsEventOnce(t *testing.T) {
	st := store.New()
	if _, err := st.CreateService(svcProxyTestService("default", "web", "172.30.1.10",
		corev1.ServicePort{Name: "https", Port: 443, TargetPort: intstr.FromInt32(8443), Protocol: corev1.ProtocolTCP},
	)); err != nil {
		t.Fatal(err)
	}
	s := &Server{config: Config{Store: st}}
	listen := func(network, address string) (net.Listener, error) {
		return nil, &net.OpError{
			Op:  "listen",
			Net: network,
			Err: &os.SyscallError{Syscall: "bind", Err: syscall.EACCES},
		}
	}
	listeners := newSvcProxyListeners(listen, nil, s.svcProxyBindFailed)
	target := svcProxyTarget{
		Key: "default/web/443", Namespace: "default", Service: "web", Port: 443,
		Listen: "127.53.1.10:443", Target: "172.30.1.10:443",
	}
	if err := listeners.apply(map[string]svcProxyTarget{target.Key: target}, nil); err != nil {
		t.Fatal(err)
	}
	if err := listeners.apply(map[string]svcProxyTarget{target.Key: target}, nil); err != nil {
		t.Fatal(err)
	}

	var events []*corev1.Event
	for _, ev := range st.AllEvents() {
		if ev.Reason == "HostProxyBindFailed" {
			events = append(events, ev)
		}
	}
	if len(events) != 1 {
		t.Fatalf("HostProxyBindFailed events = %d, want exactly one", len(events))
	}
	ev := events[0]
	if ev.Type != corev1.EventTypeWarning || ev.InvolvedObject.Kind != "Service" || ev.InvolvedObject.Name != "web" {
		t.Fatalf("event = %+v, want a Warning on Service web", ev)
	}
	for _, want := range []string{"port 443", "net.ipv4.ip_unprivileged_port_start", "127.53.1.10:443"} {
		if !strings.Contains(ev.Message, want) {
			t.Fatalf("event message %q does not mention %q", ev.Message, want)
		}
	}
}

// A workload's hostPort listens on all addresses, and a hostNetwork pod's
// containerPort is a host listener too. A proxy listener on either port would
// keep that pod from starting, so the port is not proxied.
func TestSvcProxyDesiredSkipsHostPortAndHostNetworkContainerPortClaims(t *testing.T) {
	st := store.New()
	if err := st.SetServiceCIDR("172.30.0.0/16"); err != nil {
		t.Fatal(err)
	}
	// hostNetworkServiceTestPod declares containerPort 8080 without a hostPort.
	if _, err := st.CreatePod(hostNetworkServiceTestPod("host-web", corev1.DNSClusterFirstWithHostNet)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreatePod(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "default"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "app", Image: "example.com/demo-app:1",
			Ports: []corev1.ContainerPort{{ContainerPort: 8123, HostPort: 8123}},
		}}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateService(svcProxyTestService("default", "app", "172.30.1.20",
		corev1.ServicePort{Name: "http", Port: 8123, TargetPort: intstr.FromInt32(8123), Protocol: corev1.ProtocolTCP},
		corev1.ServicePort{Name: "alt", Port: 8080, TargetPort: intstr.FromInt32(8080), Protocol: corev1.ProtocolTCP},
		corev1.ServicePort{Name: "other", Port: 9090, TargetPort: intstr.FromInt32(8123), Protocol: corev1.ProtocolTCP},
	)); err != nil {
		t.Fatal(err)
	}
	s := &Server{config: Config{Store: st, Mode: systemd.ModeRootless}}
	desired := s.svcProxyDesired()
	if _, ok := desired["default/app/8123"]; ok {
		t.Fatalf("desired set proxies hostPort 8123: %+v", desired)
	}
	if _, ok := desired["default/app/8080"]; ok {
		t.Fatalf("desired set proxies the hostNetwork containerPort 8080: %+v", desired)
	}
	if _, ok := desired["default/app/9090"]; !ok {
		t.Fatalf("desired set is missing default/app/9090: %+v", desired)
	}
}

func TestSvcProxyHelperArgv(t *testing.T) {
	const uid = 1000
	runDir := "/run/user/1000/containers/networks"
	netnsUp := map[string][]byte{
		runDir + "/rootless-netns/rootless-netns-conn.pid": []byte("200\n"),
		"/proc/200/stat":                      []byte("200 (pasta) S 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 500 0 0\n"),
		"/run/user/1000/libpod/tmp/pause.pid": []byte("77\n"),
	}
	reader := func(files map[string][]byte) func(string) ([]byte, error) {
		return func(path string) ([]byte, error) {
			if data, ok := files[path]; ok {
				return data, nil
			}
			return nil, os.ErrNotExist
		}
	}
	found := func(string) (string, error) { return "/usr/bin/nsenter", nil }
	missing := func(string) (string, error) { return "", exec.ErrNotFound }
	fallback := "podman unshare --rootless-netns /bin/q8s svc-proxy --socket /s"

	got := strings.Join(svcProxyHelperArgv("/bin/q8s", "/s", uid, reader(netnsUp), found), " ")
	want := "/usr/bin/nsenter --target 77 --user --mount -- /usr/bin/nsenter --net=" +
		runDir + "/rootless-netns/rootless-netns /bin/q8s svc-proxy --socket /s"
	if got != want {
		t.Fatalf("netns up:\n got %s\nwant %s", got, want)
	}
	if got := strings.Join(svcProxyHelperArgv("/bin/q8s", "/s", uid, reader(netnsUp), missing), " "); got != fallback {
		t.Fatalf("no nsenter: got %s", got)
	}
	noPasta := map[string][]byte{"/run/user/1000/libpod/tmp/pause.pid": []byte("77\n")}
	if got := strings.Join(svcProxyHelperArgv("/bin/q8s", "/s", uid, reader(noPasta), found), " "); got != fallback {
		t.Fatalf("no netns: got %s", got)
	}
	noPause := map[string][]byte{}
	for k, v := range netnsUp {
		noPause[k] = v
	}
	delete(noPause, "/run/user/1000/libpod/tmp/pause.pid")
	if got := strings.Join(svcProxyHelperArgv("/bin/q8s", "/s", uid, reader(noPause), found), " "); got != fallback {
		t.Fatalf("no pause pid: got %s", got)
	}
}
