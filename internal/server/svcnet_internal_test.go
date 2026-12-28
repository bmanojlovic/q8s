package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"

	"q8s/internal/quadlet"
	"q8s/internal/store"
	"q8s/internal/svcnet"
)

type svcNetTestRunner struct {
	mu      sync.Mutex
	applies int
}

func (r *svcNetTestRunner) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.applies
}

func (r *svcNetTestRunner) Run(_ context.Context, command svcnet.Command) ([]byte, error) {
	for i, arg := range command.Args {
		if filepath.Base(arg) == "nft" && i+1 < len(command.Args) && command.Args[i+1] == "-f" {
			r.mu.Lock()
			r.applies++
			r.mu.Unlock()
		}
	}
	if filepath.Base(command.Name) == "nft" && len(command.Args) > 0 && command.Args[0] == "-f" {
		r.mu.Lock()
		r.applies++
		r.mu.Unlock()
	}
	return nil, nil
}

func aliasTestService(ns, name, clusterIP string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, UID: types.UID("uid-" + name)},
		Spec: corev1.ServiceSpec{
			ClusterIP: clusterIP,
			Selector:  map[string]string{"app": "web"},
			Ports: []corev1.ServicePort{{
				Name: "http", Port: 80, TargetPort: intstr.FromInt32(8080), Protocol: corev1.ProtocolTCP,
			}},
		},
	}
}

// TestServiceAliasesOnlyForHeadlessServices: a headless Service keeps its pod
// NetworkAlias, while a Service with a ClusterIP relies on the synthetic
// aardvark record and must not also resolve to a backend pod.
func TestServiceAliasesOnlyForHeadlessServices(t *testing.T) {
	st := store.New()
	s := &Server{config: Config{Store: st}}
	if _, err := st.CreateService(aliasTestService("default", "headless", corev1.ClusterIPNone)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateService(aliasTestService("default", "clusterip", "172.30.0.10")); err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "web-0", Namespace: "default", Labels: map[string]string{"app": "web"}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "app", Image: "example.com/demo-app:1",
		}}},
	}
	aliases := s.matchingServiceAliases("default", pod.Labels)
	if len(aliases) != 1 || aliases[0] != "headless" {
		t.Fatalf("matchingServiceAliases = %v, want only the headless Service", aliases)
	}
	files, err := podQuadletFiles(pod.Name, pod, "", aliases, nil, "", nil, nil, quadlet.WorkloadMount{})
	if err != nil {
		t.Fatal(err)
	}
	var rendered string
	for _, content := range files {
		rendered += string(content)
	}
	if !strings.Contains(rendered, "NetworkAlias=headless\n") {
		t.Fatalf("headless alias missing from pod quadlet:\n%s", rendered)
	}
	if strings.Contains(rendered, "NetworkAlias=clusterip\n") {
		t.Fatalf("ClusterIP Service alias rendered into pod quadlet:\n%s", rendered)
	}
}

// TestHookPostAppliesServiceNetwork: the post hook has a best-effort action
// that renders the data plane and rewrites the pod namespace's aardvark file.
func TestHookPostAppliesServiceNetwork(t *testing.T) {
	st := store.New()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "default", Labels: map[string]string{"app": "web"}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "app", Image: "example.com/demo-app:1",
		}}},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			PodIP: "10.89.0.4",
			Conditions: []corev1.PodCondition{{
				Type: corev1.PodReady, Status: corev1.ConditionTrue,
			}},
		},
	}
	if _, err := st.CreatePod(pod); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateService(aliasTestService("default", "web", "172.30.0.10")); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "q8s-default"), []byte("10.89.0.1\n0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef 10.89.0.4  web-0.default\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runner := &svcNetTestRunner{}
	applier := svcnet.NewApplier(svcnet.ApplierConfig{
		Runner:      runner,
		AardvarkDir: dir,
		Signal:      func(int) error { return nil },
	})
	s := &Server{config: Config{Store: st, ServiceNet: applier}}

	actions := s.hookActions(hookPhasePost)
	if len(actions) != 1 || actions[0].name != "service-network" || actions[0].required {
		t.Fatalf("post hook actions = %+v, want one best-effort service-network action", actions)
	}
	if err := s.runHookActions(hookPhasePost, hookTarget{Namespace: "default", Name: "app", Pod: pod}); err != nil {
		t.Fatalf("post hook service-network action failed: %v", err)
	}
	// The hook only schedules the apply, so a slow apply never keeps the
	// unit in ExecStartPost; the debounced apply follows shortly.
	if n := runner.count(); n != 0 {
		t.Fatalf("post hook applied synchronously (%d nft transactions)", n)
	}
	// The DNS records are written after the nft transaction; wait for them.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if b, _ := os.ReadFile(filepath.Join(dir, "q8s-default")); strings.Contains(string(b), "web,web.default") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if n := runner.count(); n != 1 {
		t.Fatalf("post hook ran %d nft transactions, want 1", n)
	}
	content, err := os.ReadFile(filepath.Join(dir, "q8s-default"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "web,web.default,web.default.svc,web.default.svc.cluster.local") {
		t.Fatalf("post hook did not write the Service record:\n%s", content)
	}
}
