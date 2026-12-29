package server

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func pendingNetworkEntries(srv *Server) map[string]string {
	st := &srv.pendingNetworkRemovals
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make(map[string]string, len(st.pending))
	for network, ns := range st.pending {
		out[network] = ns
	}
	return out
}

func waitNetworkRetryIdle(t *testing.T, srv *Server) {
	t.Helper()
	eventually(t, "pending network removal retry to finish", func() bool {
		st := &srv.pendingNetworkRemovals
		st.mu.Lock()
		defer st.mu.Unlock()
		return !st.running
	})
}

func TestRetryPendingNetworkRemovalSucceeds(t *testing.T) {
	srv, _ := namespaceNetworkServer(t, "demo")

	var calls atomic.Int32
	var fail atomic.Bool
	fail.Store(true)
	old := podmanCommand
	podmanCommand = func(ctx context.Context, args ...string) ([]byte, error) {
		if len(args) == 3 && args[0] == "network" && args[1] == "rm" {
			calls.Add(1)
			if fail.Load() {
				return nil, errors.New("Error: network q8s-demo has associated containers: network is being used")
			}
		}
		return nil, nil
	}
	t.Cleanup(func() { podmanCommand = old })

	if err := srv.config.Store.DeleteNamespaceWithResources("demo"); err != nil {
		t.Fatalf("DeleteNamespaceWithResources: %v", err)
	}
	srv.removeNamespaceNetwork("demo")
	pending := pendingNetworkEntries(srv)
	if pending["q8s-demo"] != "demo" {
		t.Fatalf("pending networks after failed removal = %v, want q8s-demo -> demo", pending)
	}

	fail.Store(false)
	srv.RetryPendingNetworkRemovals()
	waitNetworkRetryIdle(t, srv)

	if pending := pendingNetworkEntries(srv); len(pending) != 0 {
		t.Fatalf("pending networks after successful retry = %v, want empty", pending)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("network rm calls = %d, want 2", got)
	}
}

func TestRetryPendingNetworkRemovalStaysPendingAndRunsOnce(t *testing.T) {
	srv, _ := namespaceNetworkServer(t, "demo")

	var calls atomic.Int32
	entered := make(chan struct{}, 4)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	old := podmanCommand
	podmanCommand = func(ctx context.Context, args ...string) ([]byte, error) {
		if len(args) == 3 && args[0] == "network" && args[1] == "rm" {
			n := calls.Add(1)
			if n == 1 {
				return nil, errors.New("Error: network q8s-demo is being used")
			}
			entered <- struct{}{}
			<-release
			return nil, errors.New("Error: network q8s-demo has associated containers: network is being used")
		}
		return nil, nil
	}
	t.Cleanup(func() {
		unblock()
		podmanCommand = old
	})

	if err := srv.config.Store.DeleteNamespaceWithResources("demo"); err != nil {
		t.Fatalf("DeleteNamespaceWithResources: %v", err)
	}
	srv.removeNamespaceNetwork("demo")
	srv.RetryPendingNetworkRemovals()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("retry did not invoke podman network rm")
	}

	srv.RetryPendingNetworkRemovals()
	srv.RetryPendingNetworkRemovals()
	select {
	case <-entered:
		t.Fatal("a second retry started while the first was still running")
	case <-time.After(50 * time.Millisecond):
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("network rm calls while retry in flight = %d, want 2", got)
	}

	unblock()
	waitNetworkRetryIdle(t, srv)

	if pending := pendingNetworkEntries(srv); pending["q8s-demo"] != "demo" {
		t.Fatalf("pending networks after still-in-use retry = %v, want q8s-demo -> demo", pending)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("network rm calls after retry = %d, want 2", got)
	}
}

func TestRetryPendingNetworkRemovalSkipsRecreatedNamespace(t *testing.T) {
	srv, _ := namespaceNetworkServer(t, "demo")

	var calls atomic.Int32
	old := podmanCommand
	podmanCommand = func(ctx context.Context, args ...string) ([]byte, error) {
		if len(args) == 3 && args[0] == "network" && args[1] == "rm" {
			calls.Add(1)
			if calls.Load() == 1 {
				return nil, errors.New("Error: network q8s-demo is being used")
			}
		}
		return nil, nil
	}
	t.Cleanup(func() { podmanCommand = old })

	if err := srv.config.Store.DeleteNamespaceWithResources("demo"); err != nil {
		t.Fatalf("DeleteNamespaceWithResources: %v", err)
	}
	srv.removeNamespaceNetwork("demo")
	if _, err := srv.config.Store.CreateNamespace(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "demo"},
	}); err != nil {
		t.Fatalf("CreateNamespace: %v", err)
	}

	srv.RetryPendingNetworkRemovals()
	waitNetworkRetryIdle(t, srv)

	if pending := pendingNetworkEntries(srv); len(pending) != 0 {
		t.Fatalf("pending networks after namespace recreate = %v, want empty", pending)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("network rm calls = %d, want only the initial failed call", got)
	}
}

func TestRetryPendingNetworkRemovalSkipsNamespaceWithWorkloads(t *testing.T) {
	srv, _ := namespaceNetworkServer(t, "demo")

	var calls atomic.Int32
	old := podmanCommand
	podmanCommand = func(ctx context.Context, args ...string) ([]byte, error) {
		if len(args) == 3 && args[0] == "network" && args[1] == "rm" {
			if calls.Add(1) == 1 {
				return nil, errors.New("Error: network q8s-demo is being used")
			}
		}
		return nil, nil
	}
	t.Cleanup(func() { podmanCommand = old })

	if err := srv.config.Store.DeleteNamespaceWithResources("demo"); err != nil {
		t.Fatalf("DeleteNamespaceWithResources: %v", err)
	}
	srv.removeNamespaceNetwork("demo")
	// A workload written into the namespace without a Namespace object owns
	// the network again.
	srv.config.Store.CreatePod(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "demo"}})

	srv.RetryPendingNetworkRemovals()
	waitNetworkRetryIdle(t, srv)

	if pending := pendingNetworkEntries(srv); len(pending) != 0 {
		t.Fatalf("pending networks with a workload in the namespace = %v, want empty", pending)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("network rm calls = %d, want only the initial failed call", got)
	}
}

func TestRetryPendingNetworkRemovalDropsNotFound(t *testing.T) {
	srv, _ := namespaceNetworkServer(t, "demo")

	var calls atomic.Int32
	old := podmanCommand
	podmanCommand = func(ctx context.Context, args ...string) ([]byte, error) {
		if len(args) == 3 && args[0] == "network" && args[1] == "rm" {
			n := calls.Add(1)
			if n == 1 {
				return nil, errors.New("Error: network q8s-demo is being used")
			}
			return nil, errors.New("Error: network q8s-demo: network not found")
		}
		return nil, nil
	}
	t.Cleanup(func() { podmanCommand = old })

	if err := srv.config.Store.DeleteNamespaceWithResources("demo"); err != nil {
		t.Fatalf("DeleteNamespaceWithResources: %v", err)
	}
	srv.removeNamespaceNetwork("demo")
	srv.RetryPendingNetworkRemovals()
	waitNetworkRetryIdle(t, srv)

	if pending := pendingNetworkEntries(srv); len(pending) != 0 {
		t.Fatalf("pending networks after not-found retry = %v, want empty", pending)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("network rm calls = %d, want 2", got)
	}
}

func TestGenerateNamespaceNetworkDropsPendingRemoval(t *testing.T) {
	srv, _ := namespaceNetworkServer(t, "demo")

	old := podmanCommand
	podmanCommand = func(ctx context.Context, args ...string) ([]byte, error) {
		if len(args) == 3 && args[0] == "network" && args[1] == "rm" {
			return nil, errors.New("Error: network q8s-demo is being used")
		}
		return nil, nil
	}
	t.Cleanup(func() { podmanCommand = old })

	srv.removeNamespaceNetwork("demo")
	if pending := pendingNetworkEntries(srv); len(pending) != 1 {
		t.Fatalf("pending networks after failed removal = %v, want one entry", pending)
	}
	srv.generateNamespaceNetwork("demo")
	if pending := pendingNetworkEntries(srv); len(pending) != 0 {
		t.Fatalf("pending networks after generating network again = %v, want empty", pending)
	}
}

func TestRetryPendingNetworkRemovalLogsOtherErrorsOncePerText(t *testing.T) {
	srv, _ := namespaceNetworkServer(t, "demo")

	var calls atomic.Int32
	currentErr := errors.New("Error: network q8s-demo is being used")
	old := podmanCommand
	podmanCommand = func(ctx context.Context, args ...string) ([]byte, error) {
		if len(args) == 3 && args[0] == "network" && args[1] == "rm" {
			if calls.Add(1) == 1 {
				return nil, errors.New("Error: network q8s-demo is being used")
			}
			return nil, currentErr
		}
		return nil, nil
	}
	t.Cleanup(func() { podmanCommand = old })

	oldStdout := os.Stdout
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stdout = writer
	defer func() {
		os.Stdout = oldStdout
		writer.Close()
		reader.Close()
	}()

	if err := srv.config.Store.DeleteNamespaceWithResources("demo"); err != nil {
		t.Fatalf("DeleteNamespaceWithResources: %v", err)
	}
	srv.removeNamespaceNetwork("demo")

	currentErr = errors.New("Error: permission denied")
	srv.RetryPendingNetworkRemovals()
	waitNetworkRetryIdle(t, srv)
	srv.RetryPendingNetworkRemovals()
	waitNetworkRetryIdle(t, srv)

	currentErr = errors.New("Error: input/output timeout")
	srv.RetryPendingNetworkRemovals()
	waitNetworkRetryIdle(t, srv)

	writer.Close()
	os.Stdout = oldStdout
	out, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read captured log: %v", err)
	}
	logged := string(out)
	if got := strings.Count(logged, "permission denied"); got != 1 {
		t.Fatalf("same error logged %d times, want 1; output: %q", got, logged)
	}
	if got := strings.Count(logged, "input/output timeout"); got != 1 {
		t.Fatalf("distinct error logged %d times, want 1; output: %q", got, logged)
	}
	if pending := pendingNetworkEntries(srv); pending["q8s-demo"] != "demo" {
		t.Fatalf("pending networks after other errors = %v, want q8s-demo -> demo", pending)
	}
}
