package server

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

// networkRemovalState remembers namespace networks whose podman rm failed
// because containers were still joined to them. The periodic sync loop retries
// them until they can be removed.
type networkRemovalState struct {
	mu      sync.Mutex
	pending map[string]string // network name -> namespace
	lastErr map[string]string // network name -> last logged retry error
	running bool
}

// rememberPendingNetworkRemoval records a network whose removal failed.
func (s *Server) rememberPendingNetworkRemoval(network, ns string) {
	st := &s.pendingNetworkRemovals
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.pending == nil {
		st.pending = make(map[string]string)
	}
	if st.lastErr == nil {
		st.lastErr = make(map[string]string)
	}
	if _, exists := st.pending[network]; !exists {
		delete(st.lastErr, network)
	}
	st.pending[network] = ns
}

// forgetPendingNetworkRemoval drops one network from the retry set.
func (s *Server) forgetPendingNetworkRemoval(network string) {
	st := &s.pendingNetworkRemovals
	st.mu.Lock()
	delete(st.pending, network)
	delete(st.lastErr, network)
	st.mu.Unlock()
}

// retryRemovePendingNetwork retries one pending removal under the shared
// Namespace lock, so a concurrent namespace create cannot race the store check.
func (s *Server) retryRemovePendingNetwork(network, ns string) {
	unlock := s.lockObjectShared("Namespace", "", ns)
	defer unlock()

	// The namespace is in use again: created anew, or workloads written into
	// it without a Namespace object. Its network belongs to them now.
	if _, err := s.config.Store.GetNamespace(ns); err == nil || s.namespaceHasWorkloads(ns) {
		s.forgetPendingNetworkRemoval(network)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	_, err := podmanCommand(ctx, "network", "rm", network)
	cancel()
	if err == nil {
		s.forgetPendingNetworkRemoval(network)
		fmt.Printf("remove network %s: removed on retry\n", network)
		return
	}
	if podmanNetworkNotFound(err) {
		s.forgetPendingNetworkRemoval(network)
		return
	}
	if podmanNetworkInUse(err) {
		return
	}

	st := &s.pendingNetworkRemovals
	st.mu.Lock()
	logErr := false
	if st.pending[network] == ns {
		if st.lastErr == nil {
			st.lastErr = make(map[string]string)
		}
		if st.lastErr[network] != err.Error() {
			st.lastErr[network] = err.Error()
			logErr = true
		}
	}
	st.mu.Unlock()
	if logErr {
		fmt.Printf("retry remove network %s: %v\n", network, err)
	}
}

// namespaceHasWorkloads reports whether the store holds any Pod, Deployment,
// Job or CronJob in ns.
func (s *Server) namespaceHasWorkloads(ns string) bool {
	st := s.config.Store
	return len(st.Pods(ns)) > 0 || len(st.Deployments(ns)) > 0 ||
		len(st.Jobs(ns)) > 0 || len(st.CronJobs(ns)) > 0
}

// RetryPendingNetworkRemovals is the sync-loop pass that retries namespace
// networks whose removal failed while containers were still attached. It is
// cheap and non-blocking: an empty set returns at once, and at most one retry
// goroutine runs at a time.
func (s *Server) RetryPendingNetworkRemovals() {
	st := &s.pendingNetworkRemovals
	st.mu.Lock()
	if st.running || len(st.pending) == 0 {
		st.mu.Unlock()
		return
	}
	st.running = true
	pending := make(map[string]string, len(st.pending))
	for network, ns := range st.pending {
		pending[network] = ns
	}
	st.mu.Unlock()

	go func() {
		defer func() {
			st.mu.Lock()
			st.running = false
			st.mu.Unlock()
		}()
		for network, ns := range pending {
			s.retryRemovePendingNetwork(network, ns)
		}
	}()
}

// podmanNetworkInUse reports whether podman refused to remove a network because
// containers are still attached to it.
func podmanNetworkInUse(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "in use") ||
		strings.Contains(msg, "being used") ||
		strings.Contains(msg, "associated container") ||
		strings.Contains(msg, "is used by")
}
