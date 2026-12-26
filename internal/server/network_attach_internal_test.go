package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"q8s/internal/store"
	"q8s/internal/systemd"
)

func shortenNamespaceAttachWait(t *testing.T) {
	t.Helper()
	oldPoll, oldTimeout := namespaceAttachPollInterval, namespaceAttachTimeout
	namespaceAttachPollInterval = 2 * time.Millisecond
	namespaceAttachTimeout = 2 * time.Second
	t.Cleanup(func() {
		namespaceAttachPollInterval = oldPoll
		namespaceAttachTimeout = oldTimeout
	})
}

func TestAttachNamespaceNetworkWaitsForSubnet(t *testing.T) {
	shortenNamespaceAttachWait(t)
	st := store.New()
	quadletDir := t.TempDir()
	_, ts, fake := newNetTestServer(t, st, quadletDir, t.TempDir())
	fake.subnets["q8s-default"] = "10.89.1.0/24"
	fake.subnets["q8s-a"] = "10.89.2.0/24"

	netTestCreateNamespace(t, ts, "a")
	netTestCreatePod(t, ts, "a", "traefik", map[string]string{annAttachAllNetworks: "true"})
	eventually(t, "initial attach-all quadlet", func() bool {
		raw, err := os.ReadFile(filepath.Join(quadletDir, "a_traefik.container"))
		return err == nil && netTestContainsLine(string(raw), "Network=q8s-a.network:ip=10.89.2.254")
	})

	fake.mu.Lock()
	fake.subnets["q8s-c"] = "10.89.3.0/24"
	if fake.subnetFailures == nil {
		fake.subnetFailures = make(map[string]int)
	}
	fake.subnetFailures["q8s-c"] = 2
	fake.mu.Unlock()

	netTestCreateNamespace(t, ts, "c")
	eventually(t, "attach-all quadlet pinned on new namespace", func() bool {
		raw, err := os.ReadFile(filepath.Join(quadletDir, "a_traefik.container"))
		return err == nil && netTestContainsLine(string(raw), "Network=q8s-c.network:ip=10.89.3.254")
	})
	eventually(t, "NetworkConnect with new namespace pin", func() bool {
		for _, call := range fake.connectCalls() {
			if call == (netTestCall{Network: "q8s-c", Container: "a_traefik", IP: "10.89.3.254"}) {
				return true
			}
		}
		return false
	})
}

func TestAttachNamespaceNetworkDeletedBeforeSubnetAppears(t *testing.T) {
	shortenNamespaceAttachWait(t)
	namespaceAttachTimeout = 200 * time.Millisecond
	st := store.New()
	quadletDir := t.TempDir()
	srv, ts, fake := newNetTestServer(t, st, quadletDir, t.TempDir())
	fake.subnets["q8s-default"] = "10.89.1.0/24"
	netTestCreatePod(t, ts, "default", "traefik", map[string]string{annAttachAllNetworks: "true"})

	if _, err := st.CreateNamespace(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "gone"}}); err != nil {
		t.Fatalf("CreateNamespace gone: %v", err)
	}
	srv.attachNamespaceNetwork("gone")
	eventually(t, "network ensure for gone", func() bool {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		for _, ns := range fake.ensures {
			if ns == "gone" {
				return true
			}
		}
		return false
	})
	if err := st.DeleteNamespaceWithResources("gone"); err != nil {
		t.Fatalf("DeleteNamespaceWithResources: %v", err)
	}
	fake.mu.Lock()
	fake.subnets["q8s-gone"] = "10.89.9.0/24"
	fake.mu.Unlock()
	time.Sleep(100 * time.Millisecond)

	for _, call := range fake.connectCalls() {
		if call.Network == "q8s-gone" {
			t.Fatalf("deleted namespace was still connected: %v", call)
		}
	}
	raw, err := os.ReadFile(filepath.Join(quadletDir, "default_traefik.container"))
	if err != nil {
		t.Fatalf("read quadlet: %v", err)
	}
	if netTestContains(string(raw), "q8s-gone") {
		t.Fatalf("deleted namespace appeared in quadlet:\n%s", raw)
	}
}

func recordReconcileCalls(srv *Server) (*[]string, *int) {
	var restarts []string
	reloads := 0
	srv.restartUnitHook = func(name string) { restarts = append(restarts, name) }
	srv.daemonReloadHook = func() error { reloads++; return nil }
	return &restarts, &reloads
}

func TestReconcileAttachAllNetworkLinesOnlyDoesNotRestart(t *testing.T) {
	t.Run("network only", func(t *testing.T) {
		st := store.New()
		quadletDir := t.TempDir()
		srv, ts, fake := newNetTestServer(t, st, quadletDir, t.TempDir())
		fake.subnets["q8s-default"] = "10.89.1.0/24"
		netTestCreatePod(t, ts, "default", "traefik", map[string]string{annAttachAllNetworks: "true"})
		path := filepath.Join(quadletDir, "default_traefik.container")
		original := netTestReadFile(t, path)
		stale := strings.Replace(original, "Network=q8s-default.network:ip=10.89.1.254", "Network=q8s-default.network", 1)
		if stale == original {
			t.Fatalf("rendered attach-all unit has no pinned Network= line:\n%s", original)
		}
		if err := os.WriteFile(path, []byte(stale), 0644); err != nil {
			t.Fatal(err)
		}
		srv.config.UnitState = func(string) (*systemd.UnitState, error) {
			return &systemd.UnitState{Active: "active"}, nil
		}
		restarts, reloads := recordReconcileCalls(srv)
		srv.ReconcileQuadlets()

		got := netTestReadFile(t, path)
		if !netTestContainsLine(got, "Network=q8s-default.network:ip=10.89.1.254") {
			t.Fatalf("reconcile did not restore the pinned address:\n%s", got)
		}
		if len(*restarts) != 0 {
			t.Errorf("attach-all network-only reconcile restarted units: %v", *restarts)
		}
		if *reloads == 0 {
			t.Error("attach-all network-only reconcile did not daemon-reload")
		}
	})

	t.Run("network and stop timeout", func(t *testing.T) {
		st := store.New()
		quadletDir := t.TempDir()
		srv, ts, fake := newNetTestServer(t, st, quadletDir, t.TempDir())
		fake.subnets["q8s-default"] = "10.89.1.0/24"
		netTestCreatePod(t, ts, "default", "traefik", map[string]string{annAttachAllNetworks: "true"})
		path := filepath.Join(quadletDir, "default_traefik.container")
		original := netTestReadFile(t, path)
		stale := strings.Replace(original, "Network=q8s-default.network:ip=10.89.1.254", "Network=q8s-default.network", 1)
		stale = strings.Replace(stale, "PodmanArgs=--stop-timeout=30\n", "", 1)
		stale = strings.Replace(stale, "TimeoutStopSec=45\n", "", 1)
		if stale == original {
			t.Fatalf("rendered attach-all unit has no network or stop timeout lines:\n%s", original)
		}
		if err := os.WriteFile(path, []byte(stale), 0644); err != nil {
			t.Fatal(err)
		}
		srv.config.UnitState = func(string) (*systemd.UnitState, error) {
			return &systemd.UnitState{Active: "active"}, nil
		}
		restarts, reloads := recordReconcileCalls(srv)
		srv.ReconcileQuadlets()

		got := netTestReadFile(t, path)
		if !netTestContainsLine(got, "Network=q8s-default.network:ip=10.89.1.254") ||
			!strings.Contains(got, "PodmanArgs=--stop-timeout=30\n") ||
			!strings.Contains(got, "TimeoutStopSec=45\n") {
			t.Fatalf("reconcile did not restore the network and stop timeout lines:\n%s", got)
		}
		if len(*restarts) != 0 {
			t.Errorf("attach-all network and stop timeout reconcile restarted units: %v", *restarts)
		}
		if *reloads == 0 {
			t.Error("attach-all network and stop timeout reconcile did not daemon-reload")
		}
	})
}

func TestReconcileOrdinaryPodNetworkLinesOnlyStillRestarts(t *testing.T) {
	st := store.New()
	quadletDir := t.TempDir()
	srv, ts, fake := newNetTestServer(t, st, quadletDir, t.TempDir())
	fake.subnets["q8s-default"] = "10.89.1.0/24"
	netTestCreatePod(t, ts, "default", "web", nil)
	path := filepath.Join(quadletDir, "default_web.container")
	original := netTestReadFile(t, path)
	if !strings.Contains(original, "Network=q8s-default.network:ip=") {
		t.Fatalf("rendered ordinary pod has no pinned Network= line:\n%s", original)
	}
	lines := strings.Split(original, "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, "Network=q8s-default.network:ip=") {
			lines[i] = "Network=q8s-default.network"
		}
	}
	stale := strings.Join(lines, "\n")
	if err := os.WriteFile(path, []byte(stale), 0644); err != nil {
		t.Fatal(err)
	}
	srv.config.UnitState = func(string) (*systemd.UnitState, error) {
		return &systemd.UnitState{Active: "active"}, nil
	}
	restarts, _ := recordReconcileCalls(srv)
	srv.ReconcileQuadlets()

	got := netTestReadFile(t, path)
	if got == stale || !strings.Contains(got, "Network=q8s-default.network:ip=") {
		t.Fatalf("reconcile did not restore the ordinary pod address:\n%s", got)
	}
	if !hasCall(*restarts, "default_web.service") {
		t.Errorf("ordinary pod network-only reconcile did not restart the active unit: restarts %v", *restarts)
	}
}

// TestAttachNamespaceNetworkFallsBackWithoutSubnet: a subnet that never
// appears still joins the attach-all pod, without the fixed address.
func TestAttachNamespaceNetworkFallsBackWithoutSubnet(t *testing.T) {
	shortenNamespaceAttachWait(t)
	namespaceAttachTimeout = 50 * time.Millisecond
	st := store.New()
	quadletDir := t.TempDir()
	_, ts, fake := newNetTestServer(t, st, quadletDir, t.TempDir())
	fake.subnets["q8s-a"] = "10.89.2.0/24"
	netTestCreateNamespace(t, ts, "a")
	netTestCreatePod(t, ts, "a", "traefik", map[string]string{annAttachAllNetworks: "true"})

	netTestCreateNamespace(t, ts, "never")
	eventually(t, "attach-all quadlet joined without an address", func() bool {
		raw, err := os.ReadFile(filepath.Join(quadletDir, "a_traefik.container"))
		return err == nil && netTestContainsLine(string(raw), "Network=q8s-never.network")
	})
	eventually(t, "NetworkConnect without an address", func() bool {
		for _, call := range fake.connectCalls() {
			if call == (netTestCall{Network: "q8s-never", Container: "a_traefik", IP: ""}) {
				return true
			}
		}
		return false
	})
}
