package svcnet

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func testService(namespace, name, uid, clusterIP string, serviceType corev1.ServiceType, ports ...corev1.ServicePort) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, UID: types.UID(uid)},
		Spec: corev1.ServiceSpec{
			Type:      serviceType,
			ClusterIP: clusterIP,
			Selector:  map[string]string{"app": name},
			Ports:     ports,
		},
	}
}

func testPod(namespace, name, ip string, labels map[string]string, ports ...corev1.ContainerPort) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: labels},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name:  "app",
			Image: "example.com/demo-app:1",
			Ports: ports,
		}}},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			PodIP: ip,
			Conditions: []corev1.PodCondition{{
				Type:   corev1.PodReady,
				Status: corev1.ConditionTrue,
			}},
		},
	}
}

func tcpPort(port int32, target intstr.IntOrString) corev1.ServicePort {
	return corev1.ServicePort{Name: "http", Port: port, TargetPort: target, Protocol: corev1.ProtocolTCP}
}

func TestRenderRulesetGolden(t *testing.T) {
	web := testService("default", "web", "uid-web", "192.0.2.10", corev1.ServiceTypeClusterIP, tcpPort(80, intstr.FromInt32(8080)))
	webTwo := testService("default", "web", "uid-web", "192.0.2.10", corev1.ServiceTypeClusterIP, tcpPort(80, intstr.FromInt32(8080)))
	udp := testService("default", "dns", "uid-dns", "192.0.2.11", corev1.ServiceTypeClusterIP, corev1.ServicePort{
		Name: "dns", Port: 53, TargetPort: intstr.FromInt32(5353), Protocol: corev1.ProtocolUDP,
	})
	named := testService("default", "named", "uid-named", "192.0.2.12", corev1.ServiceTypeClusterIP,
		tcpPort(80, intstr.FromString("http")))
	empty := testService("default", "empty", "uid-empty", "192.0.2.13", corev1.ServiceTypeClusterIP,
		tcpPort(80, intstr.FromInt32(8080)))
	headless := testService("default", "headless", "uid-headless", corev1.ClusterIPNone, corev1.ServiceTypeClusterIP,
		tcpPort(80, intstr.FromInt32(8080)))
	external := testService("default", "external", "uid-external", "192.0.2.14", corev1.ServiceTypeExternalName,
		tcpPort(80, intstr.FromInt32(8080)))

	webPod := testPod("default", "web-0", "10.89.0.4", map[string]string{"app": "web"},
		corev1.ContainerPort{Name: "http", ContainerPort: 8080})
	webPod2 := testPod("default", "web-1", "10.89.0.5", map[string]string{"app": "web"},
		corev1.ContainerPort{Name: "http", ContainerPort: 8080})
	namedPod := testPod("default", "named-0", "10.89.0.6", map[string]string{"app": "named"},
		corev1.ContainerPort{Name: "http", ContainerPort: 8081})

	cases := []struct {
		name     string
		services []*corev1.Service
		pods     []*corev1.Pod
		subnets  map[string]string
	}{
		{
			name:     "one backend",
			services: []*corev1.Service{web},
			pods:     []*corev1.Pod{webPod},
			subnets:  map[string]string{"default": "10.89.0.0/24"},
		},
		{
			name:     "two backends",
			services: []*corev1.Service{webTwo},
			pods:     []*corev1.Pod{webPod2, webPod},
			subnets:  map[string]string{"default": "10.89.0.0/24"},
		},
		{
			name:     "named target port",
			services: []*corev1.Service{named},
			pods:     []*corev1.Pod{namedPod},
			subnets:  map[string]string{"default": "10.89.0.0/24"},
		},
		{
			name:     "udp",
			services: []*corev1.Service{udp},
			pods: []*corev1.Pod{testPod("default", "dns-0", "10.89.0.4", map[string]string{"app": "dns"},
				corev1.ContainerPort{Name: "dns-udp", ContainerPort: 5353})},
			subnets: map[string]string{"default": "10.89.0.0/24"},
		},
		{
			name:     "no backend reject",
			services: []*corev1.Service{empty},
			pods:     nil,
			subnets:  map[string]string{"default": "10.89.0.0/24"},
		},
		{
			name:     "headless and externalname ignored",
			services: []*corev1.Service{headless, external},
			pods:     []*corev1.Pod{webPod},
			subnets:  map[string]string{"default": "10.89.0.0/24"},
		},
		{
			name:     "several namespaces",
			services: []*corev1.Service{web, testService("other", "api", "uid-api", "192.0.2.20", corev1.ServiceTypeClusterIP, tcpPort(443, intstr.FromInt32(8443)))},
			pods: []*corev1.Pod{webPod,
				testPod("other", "api-0", "10.90.0.4", map[string]string{"app": "api"},
					corev1.ContainerPort{ContainerPort: 8443})},
			subnets: map[string]string{"default": "10.89.0.0/24", "other": "10.90.0.0/24"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := Build(tc.services, tc.pods, tc.subnets, "")
			got := RenderRuleset(plan, true)
			path := filepath.Join("testdata", strings.ReplaceAll(tc.name, " ", "_")+".golden")
			if os.Getenv("UPDATE_GOLDEN") == "1" {
				if err := os.WriteFile(path, []byte(got), 0644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if got != string(want) {
				t.Fatalf("ruleset mismatch for %s:\n--- got ---\n%s\n--- want ---\n%s", tc.name, got, want)
			}
		})
	}
}

func TestBuildEndpoints(t *testing.T) {
	svc := testService("default", "web", "uid-web", "192.0.2.10", corev1.ServiceTypeClusterIP, tcpPort(80, intstr.FromString("http")))
	ready := testPod("default", "ready", "10.89.0.4", map[string]string{"app": "web"},
		corev1.ContainerPort{Name: "http", ContainerPort: 8080})
	notReady := testPod("default", "not-ready", "10.89.0.5", map[string]string{"app": "web"},
		corev1.ContainerPort{Name: "http", ContainerPort: 8080})
	notReady.Status.Conditions[0].Status = corev1.ConditionFalse
	noName := testPod("default", "no-name", "10.89.0.6", map[string]string{"app": "web"},
		corev1.ContainerPort{Name: "other", ContainerPort: 8080})
	otherNetwork := testPod("default", "other-network", "10.90.0.7", map[string]string{"app": "web"},
		corev1.ContainerPort{Name: "http", ContainerPort: 8080})

	plan := Build([]*corev1.Service{svc}, []*corev1.Pod{ready, notReady, noName, otherNetwork},
		map[string]string{"default": "10.89.0.0/24"}, "")
	ns := plan.Namespaces["default"]
	if ns == nil || len(ns.Services) != 1 || len(ns.Services[0].Ports) != 1 {
		t.Fatalf("plan = %+v, want one Service with one port", plan)
	}
	backends := ns.Services[0].Ports[0].Backends
	if len(backends) != 1 || backends[0].IP != "10.89.0.4" || backends[0].Port != 8080 {
		t.Fatalf("backends = %+v, want only the ready pod on the namespace network", backends)
	}
}

func TestBuildHostNetworkBackend(t *testing.T) {
	svc := testService("default", "web", "uid-web", "192.0.2.10", corev1.ServiceTypeClusterIP,
		tcpPort(80, intstr.FromString("http")))
	hostPod := testPod("default", "host-web", "192.0.2.50", map[string]string{"app": "web"},
		corev1.ContainerPort{Name: "http", ContainerPort: 8080})
	hostPod.Spec.HostNetwork = true
	hostPod.Spec.DNSPolicy = corev1.DNSClusterFirstWithHostNet

	for _, tc := range []struct {
		name       string
		endpoint   string
		wantIP     string
		wantPort   int32
		wantExists bool
	}{
		{name: "rootful node address", endpoint: "192.0.2.10", wantIP: "192.0.2.10", wantPort: 8080, wantExists: true},
		{name: "rootless host gateway", endpoint: "169.254.1.2", wantIP: "169.254.1.2", wantPort: 8080, wantExists: true},
		{name: "no host address", endpoint: "", wantExists: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := Build([]*corev1.Service{svc}, []*corev1.Pod{hostPod},
				map[string]string{"default": "10.89.0.0/24"}, tc.endpoint)
			ns := plan.Namespaces["default"]
			if ns == nil || len(ns.Services) != 1 || len(ns.Services[0].Ports) != 1 {
				t.Fatalf("plan = %+v, want one Service with one port", plan)
			}
			backends := ns.Services[0].Ports[0].Backends
			if !tc.wantExists {
				if len(backends) != 0 {
					t.Fatalf("backends = %+v, want none without a host endpoint address", backends)
				}
				return
			}
			if len(backends) != 1 || backends[0].IP != tc.wantIP || backends[0].Port != tc.wantPort {
				t.Fatalf("backends = %+v, want one at %s:%d from the named target port", backends, tc.wantIP, tc.wantPort)
			}
		})
	}
}

func TestLoopbackForClusterIP(t *testing.T) {
	for _, tc := range []struct {
		name        string
		clusterIP   string
		serviceCIDR string
		want        string
		ok          bool
	}{
		{name: "slash 16", clusterIP: "172.30.1.2", serviceCIDR: "172.30.0.0/16", want: "127.53.1.2", ok: true},
		{name: "slash 20", clusterIP: "192.0.2.5", serviceCIDR: "192.0.2.0/20", want: "127.53.2.5", ok: true},
		{name: "slash 12 refused", clusterIP: "172.30.1.2", serviceCIDR: "172.16.0.0/12", ok: false},
		{name: "outside the service CIDR", clusterIP: "192.0.2.10", serviceCIDR: "172.30.0.0/16", ok: false},
		{name: "invalid cluster IP", clusterIP: "not-an-ip", serviceCIDR: "172.30.0.0/16", ok: false},
		{name: "invalid service CIDR", clusterIP: "172.30.1.2", serviceCIDR: "not-a-cidr", ok: false},
		{name: "IPv6 cluster IP", clusterIP: "2001:db8::1", serviceCIDR: "172.30.0.0/16", ok: false},
		{name: "empty input", serviceCIDR: "", ok: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := LoopbackForClusterIP(tc.clusterIP, tc.serviceCIDR)
			if got != tc.want || ok != tc.ok {
				t.Fatalf("LoopbackForClusterIP(%q, %q) = %q, %v; want %q, %v",
					tc.clusterIP, tc.serviceCIDR, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestClusterIPv4AndHeadless(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"", ""},
		{"None", ""},
		{"192.0.2.10", "192.0.2.10"},
		{" 192.0.2.10 ", "192.0.2.10"},
		{"2001:db8::1", ""},
		{"not-an-ip", ""},
	} {
		if got := ClusterIPv4(tc.in); got != tc.want {
			t.Errorf("ClusterIPv4(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if HasClusterIP("") || HasClusterIP("None") || !HasClusterIP("192.0.2.10") {
		t.Error("HasClusterIP does not distinguish None/empty from a ClusterIP")
	}
}

func TestRewriteAardvark(t *testing.T) {
	oldID := DNSID("uid-old", "default", "old")
	newID := DNSID("uid-web", "default", "web")
	existing := "10.89.0.1 \n" +
		"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef 10.89.0.2  web-0.default\n" +
		oldID + " 192.0.2.9  old,old.default,old.default.svc,old.default.svc.cluster.local\n"
	records := []DNSRecord{{
		ID:    newID,
		IPv4:  "192.0.2.10",
		Names: DNSNames("default", "web"),
	}}
	got := string(RewriteAardvark([]byte(existing), records))
	if !strings.HasPrefix(got, "10.89.0.1 \n") {
		t.Fatalf("gateway line changed:\n%s", got)
	}
	if !strings.Contains(got, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef 10.89.0.2  web-0.default\n") {
		t.Fatalf("foreign line changed:\n%s", got)
	}
	if strings.Contains(got, oldID) {
		t.Fatalf("deleted Service line survived:\n%s", got)
	}
	wantLine := newID + " 192.0.2.10  web,web.default,web.default.svc,web.default.svc.cluster.local"
	if !strings.Contains(got, wantLine+"\n") {
		t.Fatalf("rewritten file = %q, want line %q", got, wantLine)
	}
	if !strings.HasSuffix(got, "\n") {
		t.Fatalf("rewritten file has no final newline: %q", got)
	}
}

func TestDNSIDStable(t *testing.T) {
	first := DNSID("uid-web", "default", "web")
	second := DNSID("uid-web", "default", "web")
	if first != second {
		t.Fatalf("DNS id is not stable: %q then %q", first, second)
	}
	if len(first) != 64 || !strings.HasPrefix(first, "q8ssvc") {
		t.Fatalf("DNS id = %q, want q8ssvc plus 58 hex characters", first)
	}
	if DNSID("uid-web", "default", "web") == DNSID("uid-other", "default", "web") {
		t.Fatal("different Service UIDs produced the same DNS id")
	}
}

// fakeRunner records commands and simulates nft, podman unshare and sysctl.
type fakeRunner struct {
	calls     []Command
	listErr   error
	applyErr  error
	applyErrs []error
	sysctlErr error
	bridgeOut string
	bridgeErr error
}

func (f *fakeRunner) Run(_ context.Context, command Command) ([]byte, error) {
	f.calls = append(f.calls, command)
	switch {
	case len(command.Args) >= 4 && command.Args[0] == "unshare" && command.Args[2] == "sh":
		return nil, f.sysctlErr
	case isPodmanNetworkInspect(command):
		return []byte(f.bridgeOut), f.bridgeErr
	case hasNftArg(command, "list"):
		return nil, f.listErr
	case hasNftArg(command, "-f"):
		if len(f.applyErrs) > 0 {
			err := f.applyErrs[0]
			f.applyErrs = f.applyErrs[1:]
			return nil, err
		}
		return nil, f.applyErr
	}
	return nil, nil
}

func isPodmanNetworkInspect(command Command) bool {
	return command.Name == "podman" && len(command.Args) >= 2 &&
		command.Args[0] == "network" && command.Args[1] == "inspect"
}

func hasNftArg(command Command, want string) bool {
	for i, arg := range command.Args {
		if arg == "nft" && i+1 < len(command.Args) && command.Args[i+1] == want {
			return true
		}
	}
	return command.Name == "nft" && len(command.Args) > 0 && command.Args[0] == want
}

func (f *fakeRunner) applies() []Command {
	var out []Command
	for _, call := range f.calls {
		if len(call.Stdin) > 0 {
			out = append(out, call)
		}
	}
	return out
}

func testPlan() *Plan {
	return Build(
		[]*corev1.Service{testService("default", "web", "uid-web", "192.0.2.10", corev1.ServiceTypeClusterIP, tcpPort(80, intstr.FromInt32(8080)))},
		[]*corev1.Pod{testPod("default", "web-0", "10.89.0.4", map[string]string{"app": "web"},
			corev1.ContainerPort{ContainerPort: 8080})},
		map[string]string{"default": "10.89.0.0/24"},
		"",
	)
}

func TestApplierRootlessAndIdempotent(t *testing.T) {
	runner := &fakeRunner{}
	applier := NewApplier(ApplierConfig{Rootless: true, Runner: runner, AardvarkDir: t.TempDir()})
	plan := testPlan()
	if err := applier.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if len(runner.applies()) != 1 {
		t.Fatalf("first apply ran %d nft transactions, want 1", len(runner.applies()))
	}
	apply := runner.applies()[0]
	if apply.Name != "podman" || strings.Join(apply.Args, " ") != "unshare --rootless-netns nft -f -" {
		t.Fatalf("rootless nft command = %s %v, want podman unshare --rootless-netns nft -f -", apply.Name, apply.Args)
	}
	if !strings.Contains(apply.Stdin, "table inet q8s") || !strings.Contains(apply.Stdin, "destroy table inet q8s") {
		t.Fatalf("nft input does not contain the q8s table:\n%s", apply.Stdin)
	}
	sysctls := 0
	for _, call := range runner.calls {
		if len(call.Args) >= 4 && call.Args[0] == "unshare" && call.Args[2] == "sh" {
			sysctls++
		}
	}
	if sysctls != 1 {
		t.Fatalf("bridge sysctls were set %d times, want once", sysctls)
	}

	if err := applier.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if len(runner.applies()) != 1 {
		t.Fatalf("unchanged plan ran another nft transaction: %d", len(runner.applies()))
	}
	sysctls = 0
	for _, call := range runner.calls {
		if len(call.Args) >= 4 && call.Args[0] == "unshare" && call.Args[2] == "sh" {
			sysctls++
		}
	}
	if sysctls != 1 {
		t.Fatalf("bridge sysctls were set %d times across two applies, want once", sysctls)
	}
}

func TestApplierRootfulUsesNft(t *testing.T) {
	runner := &fakeRunner{}
	applier := NewApplier(ApplierConfig{Runner: runner, AardvarkDir: t.TempDir()})
	if err := applier.Apply(context.Background(), testPlan()); err != nil {
		t.Fatal(err)
	}
	applies := runner.applies()
	if len(applies) != 1 || applies[0].Name != "nft" || strings.Join(applies[0].Args, " ") != "-f -" {
		t.Fatalf("rootful apply = %+v, want nft -f -", applies)
	}
	for _, call := range runner.calls {
		if len(call.Args) >= 3 && call.Args[0] == "unshare" && call.Args[2] == "sh" {
			t.Fatalf("rootful applier touched the host sysctls: %+v", call)
		}
	}
}

func TestApplierSkipsMissingRootlessNetns(t *testing.T) {
	runner := &fakeRunner{sysctlErr: errors.New("rootless netns does not exist")}
	applier := NewApplier(ApplierConfig{Rootless: true, Runner: runner, AardvarkDir: t.TempDir()})
	if err := applier.Apply(context.Background(), testPlan()); err != nil {
		t.Fatalf("missing rootless netns must be skipped silently: %v", err)
	}
	if len(runner.applies()) != 0 {
		t.Fatalf("applier ran nft without a rootless netns: %+v", runner.applies())
	}
}

func TestApplierReappliesWhenTableMissing(t *testing.T) {
	runner := &fakeRunner{listErr: errors.New("No such file or directory")}
	applier := NewApplier(ApplierConfig{Runner: runner, AardvarkDir: t.TempDir()})
	plan := testPlan()
	if err := applier.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if err := applier.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if len(runner.applies()) != 2 {
		t.Fatalf("missing table was applied %d times, want 2", len(runner.applies()))
	}
}

func TestApplierRootlessNetnsRecreatedHook(t *testing.T) {
	runner := &fakeRunner{listErr: errors.New("No such file or directory")}
	applier := NewApplier(ApplierConfig{Rootless: true, Runner: runner, AardvarkDir: t.TempDir()})
	calls := 0
	applier.SetNetnsRecreatedHook(func() { calls++ })
	plan := testPlan()
	if err := applier.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("hook ran %d times on the first apply, want 0", calls)
	}
	if err := applier.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("hook ran %d times after the table disappeared, want 1", calls)
	}
}

func TestApplierRootfulDoesNotRunNetnsRecreatedHook(t *testing.T) {
	runner := &fakeRunner{listErr: errors.New("No such file or directory")}
	applier := NewApplier(ApplierConfig{Runner: runner, AardvarkDir: t.TempDir()})
	calls := 0
	applier.SetNetnsRecreatedHook(func() { calls++ })
	plan := testPlan()
	if err := applier.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if err := applier.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("rootful applier ran the netns hook %d times, want 0", calls)
	}
}

func TestApplierDestroyFallback(t *testing.T) {
	runner := &fakeRunner{applyErrs: []error{errors.New("unknown command \"destroy\"")}}
	applier := NewApplier(ApplierConfig{Runner: runner, AardvarkDir: t.TempDir()})
	if err := applier.Apply(context.Background(), testPlan()); err != nil {
		t.Fatal(err)
	}
	applies := runner.applies()
	if len(applies) != 2 {
		t.Fatalf("destroy fallback ran %d transactions, want 2", len(applies))
	}
	if !strings.Contains(applies[1].Stdin, "add table inet q8s\ndelete table inet q8s\n") {
		t.Fatalf("fallback ruleset does not use add table + delete table:\n%s", applies[1].Stdin)
	}
}

func TestApplierRewritesAardvarkAndSignals(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "q8s-default")
	oldID := DNSID("uid-old", "default", "old")
	existing := "10.89.0.1\n" +
		"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef 10.89.0.2  web-0.default\n" +
		oldID + " 192.0.2.9  old,old.default,old.default.svc,old.default.svc.cluster.local\n"
	if err := os.WriteFile(path, []byte(existing), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "aardvark.pid"), []byte("4242\n"), 0644); err != nil {
		t.Fatal(err)
	}
	var signaled []int
	runner := &fakeRunner{}
	applier := NewApplier(ApplierConfig{
		Runner:      runner,
		AardvarkDir: dir,
		Signal: func(pid int) error {
			signaled = append(signaled, pid)
			return nil
		},
	})
	if err := applier.Apply(context.Background(), testPlan()); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(got), oldID) {
		t.Fatalf("old q8s line survived:\n%s", got)
	}
	if !strings.Contains(string(got), DNSID("uid-web", "default", "web")+" 192.0.2.10  web,web.default,web.default.svc,web.default.svc.cluster.local\n") {
		t.Fatalf("new q8s line missing:\n%s", got)
	}
	if !strings.Contains(string(got), "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef 10.89.0.2  web-0.default\n") {
		t.Fatalf("foreign line missing:\n%s", got)
	}
	if len(signaled) != 1 || signaled[0] != 4242 {
		t.Fatalf("aardvark signals = %v, want one SIGHUP to 4242", signaled)
	}

	if err := applier.Apply(context.Background(), testPlan()); err != nil {
		t.Fatal(err)
	}
	if len(signaled) != 1 {
		t.Fatalf("unchanged aardvark file was signaled again: %v", signaled)
	}
}

func TestApplierSkipsMissingAardvarkFile(t *testing.T) {
	dir := t.TempDir()
	runner := &fakeRunner{}
	applier := NewApplier(ApplierConfig{Runner: runner, AardvarkDir: dir})
	if err := applier.Apply(context.Background(), testPlan()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "q8s-default")); !os.IsNotExist(err) {
		t.Fatalf("applier created an aardvark file where none existed: %v", err)
	}
}

func TestApplyNamespaceOnlyRewritesOneFile(t *testing.T) {
	dir := t.TempDir()
	for _, ns := range []string{"default", "other"} {
		content := "10.89.0.1\n0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef 10.89.0.2  app-0." + ns + "\n"
		if err := os.WriteFile(filepath.Join(dir, "q8s-"+ns), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	runner := &fakeRunner{}
	applier := NewApplier(ApplierConfig{Runner: runner, AardvarkDir: dir})
	plan := testPlan()
	if err := applier.ApplyNamespace(context.Background(), plan, "default"); err != nil {
		t.Fatal(err)
	}
	defaultFile, _ := os.ReadFile(filepath.Join(dir, "q8s-default"))
	otherFile, _ := os.ReadFile(filepath.Join(dir, "q8s-other"))
	if !strings.Contains(string(defaultFile), "web,web.default") {
		t.Fatalf("default records missing:\n%s", defaultFile)
	}
	if strings.Contains(string(otherFile), "web,web.default") {
		t.Fatalf("namespace-scoped apply rewrote another namespace:\n%s", otherFile)
	}
}

// TestApplierRemovesAardvarkFileWithoutContainers: a file that has only the
// gateway and q8s lines belongs to a network without containers (an apply
// that raced netavark's removal wrote it back). It is removed and aardvark is
// signaled, so a new network that reuses the subnet does not inherit it.
func TestApplierRemovesAardvarkFileWithoutContainers(t *testing.T) {
	dir := t.TempDir()
	stale := filepath.Join(dir, "q8s-gone")
	q8sLine := DNSID("uid-x", "gone", "x") + " 172.30.0.9  x,x.gone,x.gone.svc,x.gone.svc.cluster.local\n"
	for path, content := range map[string]string{
		stale:                           "10.89.0.1\n" + q8sLine,
		filepath.Join(dir, "q8s-empty"): "10.89.0.1\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "aardvark.pid"), []byte("4242\n"), 0644); err != nil {
		t.Fatal(err)
	}
	signaled := 0
	applier := NewApplier(ApplierConfig{Runner: &fakeRunner{}, AardvarkDir: dir, Signal: func(int) error { signaled++; return nil }})
	if err := applier.Apply(context.Background(), testPlan()); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"q8s-gone", "q8s-empty"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Errorf("%s without containers was kept: %v", name, err)
		}
	}
	if signaled != 1 {
		t.Errorf("aardvark signals = %d, want 1", signaled)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "aardvark.lock")); err != nil {
		t.Errorf("netavark's lock file was not used: %v", err)
	}
}

func TestBuildServiceEndpoints(t *testing.T) {
	svc := testService("default", "web", "uid-web", "192.0.2.10", corev1.ServiceTypeClusterIP,
		tcpPort(80, intstr.FromString("http")))
	selectorless := testService("default", "manual", "uid-manual", "192.0.2.11", corev1.ServiceTypeClusterIP,
		tcpPort(80, intstr.FromInt32(8080)))
	selectorless.Spec.Selector = nil
	external := testService("default", "external", "uid-external", "", corev1.ServiceTypeExternalName,
		tcpPort(80, intstr.FromInt32(8080)))
	external.Spec.Selector = map[string]string{"app": "web"}

	ready := testPod("default", "ready", "10.89.0.20", map[string]string{"app": "web"},
		corev1.ContainerPort{Name: "http", ContainerPort: 8080})
	notReady := testPod("default", "not-ready", "10.89.0.21", map[string]string{"app": "web"},
		corev1.ContainerPort{Name: "http", ContainerPort: 8080})
	notReady.Status.Conditions[0].Status = corev1.ConditionFalse
	terminating := testPod("default", "terminating", "10.89.0.22", map[string]string{"app": "web"},
		corev1.ContainerPort{Name: "http", ContainerPort: 8080})
	now := metav1.Now()
	terminating.DeletionTimestamp = &now
	noAddress := testPod("default", "no-address", "", map[string]string{"app": "web"},
		corev1.ContainerPort{Name: "http", ContainerPort: 8080})
	hostNetwork := testPod("default", "host-web", "10.89.0.9", map[string]string{"app": "web"},
		corev1.ContainerPort{Name: "http", ContainerPort: 8080})
	hostNetwork.Spec.HostNetwork = true
	unresolved := testPod("default", "unresolved", "10.89.0.23", map[string]string{"app": "web"},
		corev1.ContainerPort{Name: "other", ContainerPort: 8080})

	pods := []*corev1.Pod{ready, notReady, terminating, noAddress, hostNetwork, unresolved}
	endpoints := BuildEndpoints([]*corev1.Service{svc, selectorless, external}, pods,
		map[string]string{"default": "10.89.0.0/24"}, "192.0.2.50")
	if len(endpoints) != 1 {
		t.Fatalf("endpoints = %+v, want only the Service with a selector", endpoints)
	}
	ep := endpoints[0]
	if ep.Name != "web" || len(ep.Ports) != 1 || ep.Ports[0].Name != "http" {
		t.Fatalf("endpoints = %+v", ep)
	}
	got := make(map[string]EndpointPod)
	for _, pod := range ep.Pods {
		got[pod.Pod.Name] = pod
	}
	if len(got) != 4 {
		t.Fatalf("pods = %+v, want ready, not-ready, terminating and hostNetwork", got)
	}
	if pod := got["ready"]; !pod.Ready || pod.Terminating || pod.IP != "10.89.0.20" ||
		!pod.Ports[0].Resolved || pod.Ports[0].Port != 8080 {
		t.Fatalf("ready endpoint = %+v", pod)
	}
	if pod := got["not-ready"]; pod.Ready || pod.Terminating || pod.IP != "10.89.0.21" {
		t.Fatalf("not-ready endpoint = %+v", pod)
	}
	if pod := got["terminating"]; pod.Ready || !pod.Terminating || pod.IP != "10.89.0.22" {
		t.Fatalf("terminating endpoint = %+v", pod)
	}
	if pod := got["host-web"]; !pod.Ready || pod.IP != "192.0.2.50" {
		t.Fatalf("hostNetwork endpoint = %+v, want the host endpoint address", pod)
	}
	if _, ok := got["no-address"]; ok {
		t.Fatal("a pod without an address became an endpoint")
	}
	if _, ok := got["unresolved"]; ok {
		t.Fatal("a pod whose named target port does not resolve became an endpoint")
	}

	plan := Build([]*corev1.Service{svc}, pods, map[string]string{"default": "10.89.0.0/24"}, "192.0.2.50")
	backends := plan.Namespaces["default"].Services[0].Ports[0].Backends
	if len(backends) != 2 {
		t.Fatalf("backends = %+v, want the ready pod and the hostNetwork pod", backends)
	}
}
