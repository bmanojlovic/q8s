package server

import (
	"q8s/internal/podman"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"q8s/internal/store"
)

func TestSmallestCoveringIPv4CIDR(t *testing.T) {
	cases := []struct {
		name    string
		subnets []string
		want    string
	}{
		{"one", []string{"10.89.1.0/24"}, "10.89.1.0/24"},
		{"same /22 range", []string{"10.89.0.0/24", "10.89.3.0/24"}, "10.89.0.0/22"},
		{"gap stays in prefix", []string{"10.89.0.0/24", "10.89.4.0/24"}, "10.89.0.0/21"},
		{"two halves", []string{"192.0.2.0/25", "192.0.2.128/25"}, "192.0.2.0/24"},
		{"unrelated", []string{"10.89.0.0/24", "192.0.2.0/24"}, "0.0.0.0/0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := smallestCoveringIPv4CIDR(tc.subnets); got != tc.want {
				t.Fatalf("smallestCoveringIPv4CIDR(%v) = %q, want %q", tc.subnets, got, tc.want)
			}
		})
	}
}

func TestFirstPoolCovering(t *testing.T) {
	subnets := []string{"10.89.0.0/24", "10.89.3.0/24"}
	if got := firstPoolCovering([]string{"10.88.0.0/16", "10.89.0.0/16"}, subnets); got != "10.89.0.0/16" {
		t.Fatalf("firstPoolCovering = %q, want the first covering pool", got)
	}
	if got := firstPoolCovering([]string{"10.88.0.0/16", "not-a-cidr"}, subnets); got != "" {
		t.Fatalf("firstPoolCovering = %q, want no covering pool", got)
	}
	if got := firstPoolCovering([]string{"10.89.0.0/24"}, subnets); got != "" {
		t.Fatalf("firstPoolCovering = %q, want a /24 not to cover a /22 range", got)
	}
}

func TestNodePodCIDRFromNamespaceNetworks(t *testing.T) {
	st := store.New()
	if _, err := st.CreateNamespace(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "demo"}}); err != nil {
		t.Fatalf("CreateNamespace default: %v", err)
	}
	fake := &fakeNetTestOps{subnets: map[string]string{"q8s-demo": "10.89.0.0/24"}}
	s := &Server{
		config:  Config{Store: st, QuadletDir: t.TempDir()},
		network: &networkState{ops: fake, subnets: map[string]string{}},
	}

	if got := s.nodePodCIDR(); got != "10.89.0.0/24" {
		t.Fatalf("nodePodCIDR = %q, want 10.89.0.0/24", got)
	}
	spec := s.nodeSpec()
	if spec["podCIDR"] != "10.89.0.0/24" {
		t.Errorf("spec.podCIDR = %v", spec["podCIDR"])
	}
	cidrs, _ := spec["podCIDRs"].([]string)
	if len(cidrs) != 1 || cidrs[0] != "10.89.0.0/24" {
		t.Errorf("spec.podCIDRs = %v", spec["podCIDRs"])
	}

	// A new namespace is picked up when the cache is invalidated (the
	// namespace create/delete paths do this), and only then.
	if _, err := st.CreateNamespace(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "other"}}); err != nil {
		t.Fatalf("CreateNamespace other: %v", err)
	}
	fake.subnets["q8s-other"] = "10.89.3.0/24"
	if got := s.nodePodCIDR(); got != "10.89.0.0/24" {
		t.Fatalf("cached nodePodCIDR = %q, want the old value before invalidation", got)
	}
	s.invalidatePodCIDR()
	if got := s.nodePodCIDR(); got != "10.89.0.0/22" {
		t.Fatalf("nodePodCIDR after invalidation = %q, want 10.89.0.0/22", got)
	}
}

func TestNodePodCIDRPrefersConfiguredPool(t *testing.T) {
	st := store.New()
	if _, err := st.CreateNamespace(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "demo"}}); err != nil {
		t.Fatalf("CreateNamespace: %v", err)
	}
	fake := &fakeNetTestOps{
		subnets: map[string]string{"q8s-demo": "10.89.3.0/24"},
		pools:   []string{"10.88.0.0/16", "10.89.0.0/16"},
	}
	s := &Server{
		config:  Config{Store: st, QuadletDir: t.TempDir()},
		network: &networkState{ops: fake, subnets: map[string]string{}},
	}
	if got := s.nodePodCIDR(); got != "10.89.0.0/16" {
		t.Fatalf("nodePodCIDR = %q, want the covering pool 10.89.0.0/16", got)
	}
}

func TestNodePodCIDREmptyWithoutNamespaceNetworks(t *testing.T) {
	st := store.New()
	s := &Server{
		config:  Config{Store: st, QuadletDir: t.TempDir()},
		network: &networkState{ops: &fakeNetTestOps{subnets: map[string]string{}}, subnets: map[string]string{}},
	}
	if got := s.nodePodCIDR(); got != "" {
		t.Fatalf("nodePodCIDR = %q, want empty", got)
	}
	spec := s.nodeSpec()
	if _, ok := spec["podCIDR"]; ok {
		t.Errorf("spec.podCIDR is set without a namespace network: %v", spec)
	}
	if _, ok := spec["podCIDRs"]; ok {
		t.Errorf("spec.podCIDRs is set without a namespace network: %v", spec)
	}
}

func TestPodCIDRCacheExpires(t *testing.T) {
	st := store.New()
	if _, err := st.CreateNamespace(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "demo"}}); err != nil {
		t.Fatalf("CreateNamespace: %v", err)
	}
	fake := &fakeNetTestOps{subnets: map[string]string{"q8s-demo": "10.89.0.0/24"}}
	s := &Server{
		config:  Config{Store: st, QuadletDir: t.TempDir()},
		network: &networkState{ops: fake, subnets: map[string]string{}},
	}
	if got := s.nodePodCIDR(); got != "10.89.0.0/24" {
		t.Fatalf("nodePodCIDR = %q", got)
	}
	s.podCIDR.mu.Lock()
	s.podCIDR.expires = time.Now().Add(-time.Second)
	s.podCIDR.mu.Unlock()
	fake.subnets["q8s-demo"] = "10.89.7.0/24"
	fake.mu.Lock()
	// Forget the per-namespace subnet cache so the refresh can see the new
	// value, as a network re-created out of band would.
	s.network.subnets = map[string]string{}
	fake.mu.Unlock()
	if got := s.nodePodCIDR(); got != "10.89.7.0/24" {
		t.Fatalf("nodePodCIDR after expiry = %q, want 10.89.7.0/24", got)
	}
}

// TestPodCIDRStableWithBuiltinPools: with no pool in containers.conf the
// built-in podman pools apply, so the reported CIDR does not change when
// namespace networks come and go.
func TestPodCIDRStableWithBuiltinPools(t *testing.T) {
	pools := podman.BuiltinSubnetPools()
	for _, subnets := range [][]string{
		{"10.89.2.0/24"},
		{"10.89.2.0/24", "10.89.106.0/24"},
		{"10.89.0.0/24", "10.89.7.0/24", "10.89.200.0/24"},
	} {
		if got := firstPoolCovering(pools, subnets); got != "10.89.0.0/16" {
			t.Fatalf("subnets %v: pod CIDR %q, want 10.89.0.0/16", subnets, got)
		}
	}
}
