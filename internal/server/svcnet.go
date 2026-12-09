package server

import (
	"context"
	"fmt"
	"sync"
	"time"

	"q8s/internal/svcnet"
)

// serviceNetworkDebounce collapses the burst of Service, pod and hook events
// one change produces into one apply. The applier still compares the rendered
// state, so a scheduled pass that finds nothing to do is cheap.
const serviceNetworkDebounce = 200 * time.Millisecond

// serviceNetState holds the pending Service-network work of one Server.
type serviceNetState struct {
	mu      sync.Mutex
	timer   *time.Timer
	full    bool
	pending map[string]bool
}

// serviceNetworkPlan builds the complete desired state from the store. A
// namespace network whose subnet cannot be looked up (not created yet, or a
// test server without podman) contributes no masquerade rule; its Services
// still get DNS records and DNAT entries.
func (s *Server) serviceNetworkPlan() *svcnet.Plan {
	if s.config.Store == nil {
		return &svcnet.Plan{Namespaces: map[string]*svcnet.Namespace{}}
	}
	services := s.config.Store.AllServices()
	subnets := make(map[string]string)
	seen := make(map[string]bool)
	for _, svc := range services {
		if svc == nil || seen[svc.Namespace] {
			continue
		}
		if svcnet.ClusterIPv4(svc.Spec.ClusterIP) == "" {
			continue
		}
		seen[svc.Namespace] = true
		if subnet, err := s.subnetForNamespace(svc.Namespace); err == nil {
			subnets[svc.Namespace] = subnet
		}
	}
	return svcnet.Build(services, s.config.Store.AllPods(), subnets, s.hostNetworkEndpointAddress())
}

// ApplyServiceNetwork renders and applies the complete data plane now. It is
// called once on startup after the namespace networks and pod statuses exist,
// and by tests.
func (s *Server) ApplyServiceNetwork(ctx context.Context) {
	if s.config.ServiceNet == nil {
		return
	}
	if err := s.config.ServiceNet.Apply(ctx, s.serviceNetworkPlan()); err != nil {
		fmt.Printf("service network: %v\n", err)
	}
}

// SyncServiceNetwork schedules the cheap periodic data-plane pass the sync
// loop runs. The applier compares the rendered text and the aardvark files and
// touches the host only when something changed or the nft table disappeared
// (a recreated netns). The rootless Service proxy is diffed from the store on
// the same pass; it opens nothing when the desired set is unchanged.
// CheckStaleAardvark looks for an aardvark-dns process from an older rootless
// netns and repairs it in the background.
func (s *Server) SyncServiceNetwork() {
	s.scheduleServiceNetwork("")
	s.SyncServiceProxy()
	s.CheckStaleAardvark()
}

// serviceNetworkChanged schedules an apply after a Service write or a pod
// status change. An empty namespace means every namespace.
func (s *Server) serviceNetworkChanged(namespace string) {
	s.svcProxyChanged()
	s.scheduleServiceNetwork(namespace)
}

func (s *Server) scheduleServiceNetwork(namespace string) {
	if s.config.ServiceNet == nil {
		return
	}
	s.serviceNet.mu.Lock()
	defer s.serviceNet.mu.Unlock()
	if namespace == "" {
		s.serviceNet.full = true
	} else {
		if s.serviceNet.pending == nil {
			s.serviceNet.pending = make(map[string]bool)
		}
		s.serviceNet.pending[namespace] = true
	}
	if s.serviceNet.timer != nil {
		return
	}
	s.serviceNet.timer = time.AfterFunc(serviceNetworkDebounce, s.flushServiceNetwork)
}

func (s *Server) flushServiceNetwork() {
	s.serviceNet.mu.Lock()
	full := s.serviceNet.full
	namespaces := make([]string, 0, len(s.serviceNet.pending))
	for ns := range s.serviceNet.pending {
		namespaces = append(namespaces, ns)
	}
	s.serviceNet.pending = nil
	s.serviceNet.full = false
	s.serviceNet.timer = nil
	s.serviceNet.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if full || len(namespaces) != 1 {
		s.ApplyServiceNetwork(ctx)
		return
	}
	s.applyServiceNetworkNamespace(ctx, namespaces[0])
}

// applyServiceNetworkNamespace applies the global ruleset but only rewrites
// one namespace's aardvark file. It is the post-hook path: a pod start only
// has to refresh its own namespace, and the periodic sync pass is the safety
// net.
func (s *Server) applyServiceNetworkNamespace(ctx context.Context, namespace string) {
	if s.config.ServiceNet == nil {
		return
	}
	if err := s.config.ServiceNet.ApplyNamespace(ctx, s.serviceNetworkPlan(), namespace); err != nil {
		fmt.Printf("service network: %s: %v\n", namespace, err)
	}
}
