package server

import (
	"context"
	"crypto/tls"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"k8s.io/pod-security-admission/policy"
	"q8s/internal/cronruns"
	"q8s/internal/crstore"
	"q8s/internal/quadlet"
	"q8s/internal/store"
	"q8s/internal/svcnet"
	"q8s/internal/systemd"
	"q8s/pkg/install"
)

// Config holds server configuration.
type Config struct {
	Store      *store.Store
	CACert     []byte
	CertPEM    []byte
	KeyPEM     []byte
	QuadletDir string // Podman quadlet dir for .container/.volume/.network files
	SystemdDir string // systemd user unit dir for .timer/.service files
	ConfigDir  string // base dir for ConfigMap files: {ConfigDir}/{ns}/{cm-name}/
	TraefikDir string // Traefik dynamic config dir for Ingress routing
	// WorkloadDir is the host directory holding the per-namespace kubeconfigs
	// and the credential socket for pods that use a ServiceAccount. A pod
	// mounts only its own namespace's subdirectory and the socket directory
	// (quadlet.WorkloadMountPath and quadlet.WorkloadSockMountPath), never the
	// whole directory. Empty disables the feature.
	WorkloadDir string
	// WorkloadBinDir is the on-disk directory holding the q8s binary the
	// pods' exec credential plugin runs (<dataDir>/workload-bin).
	WorkloadBinDir string
	// WorkloadKubeconfig renders the kubeconfig for the pods of one
	// namespace (nil disables the per-namespace files).
	WorkloadKubeconfig func(namespace string) ([]byte, error)
	// DataDir is the q8s data directory. When RevokedFile is empty it is
	// used to locate revoked.json. Empty disables certificate revocation.
	DataDir string
	// CRStore holds user CustomResourceDefinitions and their objects. When
	// nil it is opened from <DataDir>/crs, or kept in memory if DataDir is
	// empty.
	CRStore *crstore.Store
	// RevokedFile overrides <DataDir>/revoked.json. Empty means derive it
	// from DataDir, and if that is empty too, revocation is disabled.
	RevokedFile string
	Mode        systemd.Mode
	Manager     *systemd.Manager
	// UnitState overrides systemd unit state lookups. Tests use it to fake the
	// init container units of a Job; nil falls back to Manager.UnitState.
	UnitState func(name string) (*systemd.UnitState, error)
	// CronRuns, when set, derives CronJob run Jobs and Pods from the systemd
	// journal. Nil disables the synthetic objects entirely.
	CronRuns *cronruns.Source
	// Port is used only for the /api discovery hint (serverAddressByClientCIDRs);
	// it doesn't affect what the server actually listens on. Defaults to 6443
	// if zero.
	Port int
	// WorkloadPeers resolves the container labels of a process connecting to
	// the workload credential socket. Nil uses the real /proc and podman
	// implementation; tests inject a fake.
	WorkloadPeers ContainerLabelResolver
	// HookPeers resolves the cgroup of a process connecting to the hook
	// socket. Nil uses the real /proc implementation; tests inject a fake.
	HookPeers HookCgroupResolver
	// HookPodman runs one podman command for a hook action. Nil runs the real
	// podman binary; tests inject a fake.
	HookPodman func(ctx context.Context, args ...string) ([]byte, error)
	// ServiceNet applies the rendered Service data plane. Nil disables the
	// data plane entirely, so tests and hosts without nft never run host
	// commands from the API server.
	ServiceNet *svcnet.Applier
	// HostGatewayIP is the address podman maps to the host in the rootless
	// network namespace. Rootless Services on hostNetwork pods use it as
	// their backend address; rootful mode uses the node InternalIP instead.
	HostGatewayIP string
	// Devices maps Kubernetes extended resource names to host device paths.
	// The node advertises one of each, a workload that requests one gets it in
	// its quadlet, and a second consumer waits until the first pod is deleted.
	Devices map[string]string
	// PodSecurity holds the cluster-wide Pod Security Admission defaults for
	// namespaces without pod-security.kubernetes.io labels.
	PodSecurity install.PodSecurityConfig
}

// Server is the k8s-compatible API server.
type Server struct {
	httpServer *http.Server
	// errorLog is shared by every TLS-terminating http.Server so handshake
	// noise from scanners is counted and summarized in one place instead of
	// filling the journal.
	errorLog *log.Logger
	config   Config
	mux      *http.ServeMux
	auth     *AuthMiddleware
	// handler is mux wrapped in the auth middleware, built once. Wrapping
	// per request allocated a new middleware closure on every call.
	handler http.Handler
	// network holds the podman network operations and the subnet cache. Its
	// ops stay nil in tests (Manager nil), so nothing can reach real podman
	// unless cmd/q8s installed the CLI-backed implementation through New.
	network *networkState
	// stopUnitHook, when set, replaces systemd stops. Tests use it to observe
	// the order of unit stops relative to quadlet file removal; nil uses
	// config.Manager.
	stopUnitHook func(name string)
	// startUnitHook, when set, observes systemd starts. It never replaces the
	// systemd call, so tests can check whether a start was requested without
	// changing which call production makes.
	startUnitHook func(name string)
	// restartUnitHook, when set, observes systemd restarts (as opposed to a
	// plain start). Like startUnitHook it never replaces the systemd call.
	restartUnitHook func(name string)
	// daemonReloadHook, enableUnitHook and disableUnitHook let tests fake the
	// remaining systemd calls the name migration and startup reconciliation
	// make. They are nil in production, where config.Manager is used.
	daemonReloadHook func() error
	enableUnitHook   func(name string) error
	disableUnitHook  func(name string) error
	// disk caches the short-lived disk pressure check for write requests.
	disk diskPressureCache
	// openapi caches /openapi/v2 merged with the installed CRDs. It is keyed
	// on the CRD store revision so custom resource writes do not rebuild it.
	openapi openapiV2Cache
	// openapiV3 caches the /openapi/v3 index and documents, likewise keyed on
	// the CRD store revision.
	openapiV3 openapiV3Cache
	// node holds the synthetic node's stable boot time and resourceVersion.
	node nodeState
	// podCIDR caches node.spec.podCIDR, refreshed when a namespace network is
	// created or deleted and at most every podCIDRRefreshInterval.
	podCIDR podCIDRCache
	// objLocks serializes writes to the same object; see objlock.go for the
	// lock order. The zero value is ready to use, so tests that build a
	// Server literal directly still get working locks.
	objLocks objectLocks
	// gc holds the owner-reference garbage collection state and pass lock.
	gc gcState
	// serviceNet coalesces Service-network applies triggered by API writes,
	// pod status changes and hook post. The applier itself serializes the
	// actual host work.
	serviceNet serviceNetState
	// hostLoopbackWarn keeps the shorter-than-/16 warning to one line per
	// server.
	hostLoopbackWarn sync.Once
	// svcProxy owns the rootless Service proxy listeners and helper lifecycle.
	svcProxy svcProxyState
	// aardvark guards the stale rootless aardvark-dns check and repair; see
	// aardvark.go.
	aardvark aardvarkState
	// pendingNetworkRemovals remembers namespace networks whose removal failed
	// because containers were still attached, so the sync loop can retry.
	pendingNetworkRemovals networkRemovalState
	// workloadCreds reuses the certificate issued per workload object; see
	// workloadCredCache in workload.go.
	workloadCreds workloadCredCache
	// leases is the in-memory coordination.k8s.io/v1 Lease store. Leases are
	// deliberately not persisted; see leases.go.
	leases leaseStore
	// podSecurity is the Pod Security Standards evaluator, built once. The
	// once lets a Server built by a test without New create it lazily.
	podSecurity     policy.Evaluator
	podSecurityOnce sync.Once
	// orphanedPVCUnits remembers volume units left running after a force
	// delete of a claim that a workload still used. When the last workload
	// goes, stopOrphanedPVCVolumeUnits has no claim UID left to derive the
	// unit name, so it uses the exact names recorded here.
	orphanedPVCUnitsMu sync.Mutex
	orphanedPVCUnits   map[string][]string
	// imagePulls holds the in-flight pre-pull for each workload key; see
	// imagepull.go. imageJustPulled holds the refs a finished pull task just
	// downloaded, consumed by the next classify for the same key.
	imagePullsMu    sync.Mutex
	imagePulls      map[string]*imagePullTask
	imageJustPulled map[string]map[string]bool
}

// maxRequestBodyBytes caps request bodies (same order of magnitude as real
// kube-apiserver's ~3MB). Without it, every handler's io.ReadAll happily
// buffers whatever an authenticated client streams until the process OOMs.
const maxRequestBodyBytes = 3 << 20

// New creates a new Server.
func New(cfg Config) (*Server, error) {
	if cfg.Store == nil {
		return nil, fmt.Errorf("store is required")
	}
	// The store owns the pod node binding: it applies this node's name and
	// InternalIP to every pod it writes or returns, derived pods included.
	cfg.Store.SetNode(nodeName(), getInternalIP())
	if err := quadlet.ValidateDevices(cfg.Devices); err != nil {
		return nil, fmt.Errorf("invalid devices: %w", err)
	}
	cfg.PodSecurity = cfg.PodSecurity.Normalized()
	if err := install.ValidatePodSecurity(cfg.PodSecurity); err != nil {
		return nil, fmt.Errorf("invalid pod security configuration: %w", err)
	}
	if len(cfg.CertPEM) == 0 || len(cfg.KeyPEM) == 0 {
		return nil, fmt.Errorf("TLS certificate and key are required")
	}
	if cfg.CRStore == nil {
		dir := ""
		if cfg.DataDir != "" {
			dir = filepath.Join(cfg.DataDir, "crs")
		}
		crStore, err := crstore.Open(dir)
		if err != nil {
			return nil, fmt.Errorf("open custom resource store: %w", err)
		}
		cfg.CRStore = crStore
	}

	revokedFile := cfg.RevokedFile
	if revokedFile == "" && cfg.DataDir != "" {
		revokedFile = filepath.Join(cfg.DataDir, "revoked.json")
	}
	auth, err := NewAuthMiddlewareWithRevocationAndStore(cfg.CACert, revokedFile, cfg.Store)
	if err != nil {
		return nil, fmt.Errorf("failed to set up client-cert auth: %w", err)
	}
	s := &Server{
		config:   cfg,
		mux:      http.NewServeMux(),
		auth:     auth,
		errorLog: newErrorLogger(os.Stderr, time.Now),
		network:  &networkState{subnets: make(map[string]string)},
	}
	if cfg.Manager != nil {
		s.network.ops = podmanNetworkOps{manager: cfg.Manager}
	}
	s.handler = auth.Handler(s.authorizeMiddleware(s.diskGuardMiddleware(s.applyMiddleware(s.watchWebSocketMiddleware(s.mux)))))

	s.setupRoutes()

	cert, err := tls.X509KeyPair(cfg.CertPEM, cfg.KeyPEM)
	if err != nil {
		return nil, fmt.Errorf("failed to load TLS cert: %w", err)
	}

	s.httpServer = &http.Server{
		Handler: s,
		TLSConfig: &tls.Config{
			Certificates: []tls.Certificate{cert},
			ClientAuth:   tls.RequireAndVerifyClientCert,
			ClientCAs:    s.auth.caCertPool,
			MinVersion:   tls.VersionTLS12,
		},
		ReadHeaderTimeout: 10 * time.Second,
		ErrorLog:          s.errorLog,
	}
	// Custom resources can own built-in objects; the garbage collector asks
	// the custom resource store about their kinds.
	s.AddOwnerResolver(cfg.CRStore.Exists)

	// A rootless apply that finds the q8s nft table missing in an existing
	// network namespace means the netns was recreated, so the helper lives in
	// a dead namespace. Restart it on the next reconcile.
	if cfg.ServiceNet != nil && cfg.Mode == systemd.ModeRootless {
		cfg.ServiceNet.SetNetnsRecreatedHook(s.svcProxyRestart)
	}

	return s, nil
}

// StartTLS starts the server with TLS on the given listeners.
func (s *Server) StartTLS(listeners []net.Listener) error {
	if len(listeners) == 0 {
		return fmt.Errorf("no listeners provided")
	}

	tlsListener := tls.NewListener(listeners[0], s.httpServer.TLSConfig)
	go func() {
		if err := s.httpServer.Serve(tlsListener); err != http.ErrServerClosed {
			fmt.Printf("HTTP server error: %v\n", err)
		}
	}()

	if len(listeners) > 1 {
		unixSrv := &http.Server{
			Handler:   s,
			TLSConfig: s.httpServer.TLSConfig,
			ErrorLog:  s.errorLog,
		}
		tlsListener2 := tls.NewListener(listeners[1], s.httpServer.TLSConfig)
		go func() {
			if err := unixSrv.Serve(tlsListener2); err != http.ErrServerClosed {
				fmt.Printf("Unix HTTP server error: %v\n", err)
			}
		}()
	}

	return nil
}

// Shutdown gracefully shuts down the server.
func (s *Server) Shutdown(ctx context.Context) error {
	s.stopSvcProxy()
	return s.httpServer.Shutdown(ctx)
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	if isUncleanAPIPath(r.URL.Path, r.URL.RawPath) {
		// ServeMux does not clean percent-encoded segments, so a path like
		// .../secrets%2F%2F can reach a handler as if it were a valid URL.
		// Refuse it before routing or authorization.
		s.respondStatus(w, http.StatusBadRequest, "BadRequest", "invalid API path %q", r.URL.Path)
		return
	}
	s.handler.ServeHTTP(w, r)
}

// isPOSTToNamedObject reports whether method is POST on a named object URL
// that is not one of the subresources that accept POST. Kubernetes answers 405
// for these requests; only the object's collection URL can create it. The
// check runs after authentication and authorization so 401 and 403 win over
// 405. attrs are the already parsed request attributes.
func isPOSTToNamedObject(method string, attrs requestAttributes) bool {
	if method != http.MethodPost || !attrs.IsResourceRequest || attrs.Name == "" {
		return false
	}
	if attrs.Subresource == "" {
		return true
	}
	return !postNamedSubresourceAllowed(attrs.Resource, attrs.Subresource)
}

// postNamedSubresourceAllowed reports whether a named object subresource takes
// POST. The review resources are not listed because they are collection URLs
// and therefore have no name to begin with.
func postNamedSubresourceAllowed(resource, subresource string) bool {
	switch subresource {
	case "exec", "attach", "portforward", "eviction":
		return resource == "pods"
	case "binding", "bindings":
		return resource == "pods" || resource == "bindings"
	default:
		return false
	}
}

// isUncleanAPIPath reports whether path is under /api/ or /apis/ and has an
// empty, "." or ".." segment, or rawPath carries an encoded slash or dot.
// A single trailing slash on an otherwise valid path is allowed.
func isUncleanAPIPath(path, rawPath string) bool {
	if !strings.HasPrefix(path, "/api/") && !strings.HasPrefix(path, "/apis/") {
		return false
	}
	lowerRaw := strings.ToLower(rawPath)
	if strings.Contains(lowerRaw, "%2f") || strings.Contains(lowerRaw, "%2e") {
		return true
	}
	_, ok := splitResourcePath(path)
	return !ok
}

// diskGuardMiddleware refuses writes while a filesystem q8s uses is low on
// space. It runs after authentication so a missing or revoked certificate is
// answered with 401 first, and only administrators see the filesystem paths
// in the message.
func (s *Server) diskGuardMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isDiskWrite(r.Method) || isStreamingSubresource(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		low, detail := s.diskPressureLow()
		if !low {
			next.ServeHTTP(w, r)
			return
		}
		if u, ok := userFromContext(r.Context()); ok && s.isAdministrator(u) {
			s.respondStatus(w, http.StatusInsufficientStorage, "InsufficientStorage",
				"q8s refuses changes: low disk space (%s); free space and retry", detail)
			return
		}
		s.respondStatus(w, http.StatusInsufficientStorage, "InsufficientStorage",
			"q8s refuses changes: low disk space; free space and retry")
	})
}

// isDiskWrite reports whether method changes stored state. DELETE is left out
// on purpose: deleting must stay possible so an operator can free space.
func isDiskWrite(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch:
		return true
	default:
		return false
	}
}

// isStreamingSubresource reports whether path is a pod exec, attach or
// portforward request. They write nothing, so the disk guard must not block
// them.
func isStreamingSubresource(path string) bool {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	for i, part := range parts {
		if part != "pods" || i+2 >= len(parts) {
			continue
		}
		switch parts[i+2] {
		case "exec", "attach", "portforward":
			return true
		}
	}
	return false
}

func (s *Server) setupRoutes() {
	// API discovery
	s.mux.HandleFunc("/api", s.handleAPIRoot)
	s.mux.HandleFunc("/api/v1", s.handleAPIV1)
	s.mux.HandleFunc("/apis", s.handleAPIsRoot)
	// User API groups are discovered and served through this fallback; the
	// fixed group routes below are more specific and keep winning.
	s.mux.HandleFunc("/apis/", s.handleCustomAPI)
	s.mux.HandleFunc("/apis/apps", s.handleAppsRoot)
	s.mux.HandleFunc("/apis/apps/v1", s.handleAppsV1)
	s.mux.HandleFunc("/apis/batch", s.handleBatchRoot)
	s.mux.HandleFunc("/apis/batch/v1", s.handleBatchV1)
	s.mux.HandleFunc("/apis/networking.k8s.io", s.handleNetworkingRoot)
	s.mux.HandleFunc("/apis/networking.k8s.io/v1", s.handleNetworkingV1)
	s.mux.HandleFunc("/apis/discovery.k8s.io", s.handleDiscoveryRoot)
	s.mux.HandleFunc("/apis/discovery.k8s.io/v1", s.handleDiscoveryV1)
	s.mux.HandleFunc("/apis/traefik.io", s.handleTraefikRoot)
	s.mux.HandleFunc("/apis/traefik.io/v1alpha1", s.handleTraefikV1Alpha1)
	s.mux.HandleFunc("/apis/rbac.authorization.k8s.io", s.handleRBACRoot)
	s.mux.HandleFunc("/apis/rbac.authorization.k8s.io/v1", s.handleRBACV1)
	s.mux.HandleFunc("/apis/authorization.k8s.io", s.handleAuthorizationRoot)
	s.mux.HandleFunc("/apis/authorization.k8s.io/v1", s.handleAuthorizationV1)
	s.mux.HandleFunc("/apis/authorization.k8s.io/v1/selfsubjectaccessreviews", s.handleSelfSubjectAccessReview)
	s.mux.HandleFunc("/apis/authorization.k8s.io/v1/selfsubjectrulesreviews", s.handleSelfSubjectRulesReview)
	s.mux.HandleFunc("/apis/authorization.k8s.io/v1/subjectaccessreviews", s.handleSubjectAccessReview)
	s.mux.HandleFunc("/apis/authentication.k8s.io", s.handleAuthenticationRoot)
	s.mux.HandleFunc("/apis/authentication.k8s.io/v1", s.handleAuthenticationV1)
	s.mux.HandleFunc("/apis/authentication.k8s.io/v1/selfsubjectreviews", s.handleSelfSubjectReview)
	s.mux.HandleFunc("/apis/apiextensions.k8s.io", s.handleAPIExtensionsRoot)
	s.mux.HandleFunc("/apis/apiextensions.k8s.io/v1", s.handleAPIExtensionsV1)
	s.mux.HandleFunc(crdPath, s.handleCRDs)
	s.mux.HandleFunc(crdPath+"/", s.handleCRDs)
	s.mux.HandleFunc("/version", s.handleVersion)
	s.mux.HandleFunc(oidcDiscoveryPath, s.handleNoServiceAccountIssuer)
	s.mux.HandleFunc(oidcJWKSPath, s.handleNoServiceAccountIssuer)
	s.mux.HandleFunc("/version/", s.handleVersion) // trailing slash for python client
	s.mux.HandleFunc("/healthz", s.handleHealthz)
	s.mux.HandleFunc("/openapi/v2", s.handleOpenAPIv2)
	s.mux.HandleFunc("/openapi/v3", s.handleOpenAPIv3)
	s.mux.HandleFunc("/openapi/v3/", s.handleOpenAPIv3)

	// Cluster-scoped resource lists (used by kubectl get -A)
	for _, res := range []string{"pods", "services", "persistentvolumeclaims", "configmaps", "secrets", "serviceaccounts", "events"} {
		res := res
		s.mux.HandleFunc("/api/v1/"+res, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			s.handleClusterList(w, r, res)
		})
	}

	// Derived Endpoints views: read-only, with a Status for every write.
	s.mux.HandleFunc("/api/v1/endpoints", func(w http.ResponseWriter, r *http.Request) {
		s.handleEndpoints(w, r, "", "")
	})

	// Nodes: single synthetic node representing the local machine
	s.mux.HandleFunc("/api/v1/nodes", s.handleNodes)
	s.mux.HandleFunc("/api/v1/nodes/", s.handleNodeGet)

	// PersistentVolumes: cluster-scoped read-only view derived from Podman
	// volumes and stored PVCs.
	s.mux.HandleFunc("/api/v1/persistentvolumes", s.handlePersistentVolumes)
	s.mux.HandleFunc("/api/v1/persistentvolumes/", s.handlePersistentVolumes)

	// Namespaced resources: /api/v1/namespaces/{ns}/...
	// Also handles /api/v1/namespaces/{ns} (GET/DELETE single namespace)
	s.mux.HandleFunc("/api/v1/namespaces/", s.handleNamespaced)

	// Cluster-scoped namespace list/create
	s.mux.HandleFunc("/api/v1/namespaces", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			s.handleNamespaceList(w, r)
		case http.MethodPost:
			s.handleNamespaceCreate(w, r)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})

	// apps/v1 cluster-wide lists. statefulsets/replicasets are
	// permanently-empty stubs: q8s has no runtime concept for them (no
	// stable identity/PVC-per-replica for StatefulSets, and ReplicaSets would
	// be hollow without Deployment instances owning real Pod objects to point
	// at — see reconcilePodmanPods for how Deployments get that instead).
	// Returning empty lists lets clients like Freelens stop erroring on them
	// instead of 404ing. DaemonSets are real: they are stored as Deployments
	// and served by handleDaemonSets.
	for _, res := range []string{"deployments", "daemonsets", "statefulsets", "replicasets"} {
		res := res
		s.mux.HandleFunc("/apis/apps/v1/"+res, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			s.handleAppsClusterList(w, r, res)
		})
	}

	// apps/v1 namespaced resources: /apis/apps/v1/namespaces/{ns}/{resource}[/{name}]
	s.mux.HandleFunc("/apis/apps/v1/namespaces/", s.handleAppsNamespaced)

	// batch/v1 cluster-wide lists
	for _, res := range []string{"jobs", "cronjobs"} {
		res := res
		s.mux.HandleFunc("/apis/batch/v1/"+res, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			s.handleBatchClusterList(w, r, res)
		})
	}

	// batch/v1 namespaced resources: /apis/batch/v1/namespaces/{ns}/jobs|cronjobs[/{name}]
	s.mux.HandleFunc("/apis/batch/v1/namespaces/", s.handleBatchNamespaced)

	// networking.k8s.io/v1 cluster-wide list
	s.mux.HandleFunc("/apis/networking.k8s.io/v1/ingresses", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleNetworkingClusterList(w, r, "ingresses")
	})

	// networking.k8s.io/v1 namespaced resources: /apis/networking.k8s.io/v1/namespaces/{ns}/ingresses[/{name}]
	s.mux.HandleFunc("/apis/networking.k8s.io/v1/namespaces/", s.handleNetworkingNamespaced)

	// discovery.k8s.io/v1 cluster-wide list
	s.mux.HandleFunc("/apis/discovery.k8s.io/v1/endpointslices", func(w http.ResponseWriter, r *http.Request) {
		s.handleEndpointSlices(w, r, "", "")
	})

	// discovery.k8s.io/v1 namespaced resources: /apis/discovery.k8s.io/v1/namespaces/{ns}/endpointslices[/{name}]
	s.mux.HandleFunc("/apis/discovery.k8s.io/v1/namespaces/", s.handleDiscoveryNamespaced)

	// traefik.io/v1alpha1 cluster-wide lists
	for _, res := range []string{"middlewares", "tlsoptions", "ingressroutetcps"} {
		res := res
		s.mux.HandleFunc("/apis/traefik.io/v1alpha1/"+res, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			s.handleTraefikClusterList(w, r, res)
		})
	}

	// traefik.io/v1alpha1 namespaced resources: /apis/traefik.io/v1alpha1/namespaces/{ns}/{resource}[/{name}]
	s.mux.HandleFunc("/apis/traefik.io/v1alpha1/namespaces/", s.handleTraefikNamespaced)

	// rbac.authorization.k8s.io/v1 cluster-wide lists for the namespaced
	// kinds. Read-only: creation happens in a namespace.
	for _, res := range []string{"roles", "rolebindings"} {
		res := res
		s.mux.HandleFunc("/apis/rbac.authorization.k8s.io/v1/"+res, func(w http.ResponseWriter, r *http.Request) {
			s.handleRBACAllNamespaced(w, r, res)
		})
	}

	// rbac.authorization.k8s.io/v1 namespaced resources: /apis/rbac.authorization.k8s.io/v1/namespaces/{ns}/{resource}[/{name}]
	s.mux.HandleFunc("/apis/rbac.authorization.k8s.io/v1/namespaces/", s.handleRBACNamespaced)

	// rbac.authorization.k8s.io/v1 cluster-scoped resources.
	s.mux.HandleFunc("/apis/rbac.authorization.k8s.io/v1/clusterroles", s.handleClusterRoles)
	s.mux.HandleFunc("/apis/rbac.authorization.k8s.io/v1/clusterroles/", s.handleClusterRoles)
	s.mux.HandleFunc("/apis/rbac.authorization.k8s.io/v1/clusterrolebindings", s.handleClusterRoleBindings)
	s.mux.HandleFunc("/apis/rbac.authorization.k8s.io/v1/clusterrolebindings/", s.handleClusterRoleBindings)

	// metrics.k8s.io API group (kubectl top nodes/pods)
	s.mux.HandleFunc("/apis/metrics.k8s.io", s.handleMetricsRoot)
	s.mux.HandleFunc("/apis/metrics.k8s.io/v1beta1", s.handleMetricsV1beta1)
	s.mux.HandleFunc("/apis/metrics.k8s.io/v1beta1/nodes", s.handleNodeMetrics)
	s.mux.HandleFunc("/apis/metrics.k8s.io/v1beta1/nodes/", s.handleNodeMetrics)
	s.mux.HandleFunc("/apis/metrics.k8s.io/v1beta1/pods", s.handlePodMetrics)
	s.mux.HandleFunc("/apis/metrics.k8s.io/v1beta1/namespaces/", s.handlePodMetrics)

	// coordination.k8s.io API group (node lease for kubectl describe node)
	s.mux.HandleFunc("/apis/coordination.k8s.io", s.handleCoordinationRoot)
	s.mux.HandleFunc("/apis/coordination.k8s.io/v1", s.handleCoordinationV1)
	s.mux.HandleFunc("/apis/coordination.k8s.io/v1/leases", s.handleLeaseCluster)
	s.mux.HandleFunc("/apis/coordination.k8s.io/v1/leases/", s.handleLeaseCluster)
	s.mux.HandleFunc("/apis/coordination.k8s.io/v1/namespaces/", s.handleLease)

	// storage.k8s.io API group (kubectl get storageclasses)
	s.mux.HandleFunc("/apis/storage.k8s.io", s.handleStorageRoot)
	s.mux.HandleFunc("/apis/storage.k8s.io/v1", s.handleStorageV1)
	s.mux.HandleFunc("/apis/storage.k8s.io/v1/storageclasses", s.handleStorageClasses)
	s.mux.HandleFunc("/apis/storage.k8s.io/v1/storageclasses/", s.handleStorageClasses)
}

// parseNamespaceResource parses a path like /api/v1/namespaces/{ns}/pods or /api/v1/namespaces/{ns}/pods/{name}
func parseNamespaceResource(path string) (namespace, resource, name string, ok bool) {
	parts := strings.TrimPrefix(path, "/api/v1/namespaces/")
	if parts == path {
		return "", "", "", false
	}
	parts = strings.TrimSuffix(parts, "/")
	if parts == "" {
		return "", "", "", false
	}

	pieces := strings.SplitN(parts, "/", 3)
	ns := pieces[0]
	if len(pieces) == 1 {
		return ns, "", "", true
	}
	resource = pieces[1]
	if len(pieces) == 2 {
		return ns, resource, "", true
	}
	return ns, resource, pieces[2], true
}

// parseBatchNamespaceResource parses /apis/batch/v1/namespaces/{ns}/{resource}[/{name}]
func parseBatchNamespaceResource(path string) (namespace, resource, name string, ok bool) {
	parts := strings.TrimPrefix(path, "/apis/batch/v1/namespaces/")
	if parts == path {
		return "", "", "", false
	}
	parts = strings.TrimSuffix(parts, "/")
	if parts == "" {
		return "", "", "", false
	}
	pieces := strings.SplitN(parts, "/", 3)
	ns := pieces[0]
	if len(pieces) == 1 {
		return ns, "", "", true
	}
	resource = pieces[1]
	if len(pieces) == 2 {
		return ns, resource, "", true
	}
	return ns, resource, pieces[2], true
}

// parseTraefikNamespaceResource parses /apis/traefik.io/v1alpha1/namespaces/{ns}/{resource}[/{name}]
func parseTraefikNamespaceResource(path string) (namespace, resource, name string, ok bool) {
	parts := strings.TrimPrefix(path, "/apis/traefik.io/v1alpha1/namespaces/")
	if parts == path {
		return "", "", "", false
	}
	parts = strings.TrimSuffix(parts, "/")
	if parts == "" {
		return "", "", "", false
	}
	pieces := strings.SplitN(parts, "/", 3)
	ns := pieces[0]
	if len(pieces) == 1 {
		return ns, "", "", true
	}
	resource = pieces[1]
	if len(pieces) == 2 {
		return ns, resource, "", true
	}
	return ns, resource, pieces[2], true
}

// parseNetworkingNamespaceResource parses /apis/networking.k8s.io/v1/namespaces/{ns}/{resource}[/{name}]
func parseNetworkingNamespaceResource(path string) (namespace, resource, name string, ok bool) {
	parts := strings.TrimPrefix(path, "/apis/networking.k8s.io/v1/namespaces/")
	if parts == path {
		return "", "", "", false
	}
	parts = strings.TrimSuffix(parts, "/")
	if parts == "" {
		return "", "", "", false
	}
	pieces := strings.SplitN(parts, "/", 3)
	ns := pieces[0]
	if len(pieces) == 1 {
		return ns, "", "", true
	}
	resource = pieces[1]
	if len(pieces) == 2 {
		return ns, resource, "", true
	}
	return ns, resource, pieces[2], true
}
