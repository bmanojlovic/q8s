package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apiruntime "k8s.io/apimachinery/pkg/runtime"
)

// nodeWatchRefreshInterval bounds how often an active node watch rebuilds the
// synthetic node to look for changes. The node has no kubelet pushing updates,
// so a watch has to poll; the ticker exists only while at least one watch is
// open, which keeps an idle server from doing this work.
var nodeWatchRefreshInterval = 10 * time.Second

// nodeWatchBookmarkInterval is how often an allowWatchBookmarks watch sends a
// BOOKMARK carrying the node's current resourceVersion.
var nodeWatchBookmarkInterval = time.Minute

// nodeHeartbeatStep is the granularity of the node conditions' heartbeat.
const nodeHeartbeatStep = 5 * time.Minute

// nodeState keeps the synthetic node's boot time and resourceVersion. The boot
// time is computed once: getBootTime() derives it from a whole-second uptime,
// so recomputing it would make creationTimestamp and the condition heartbeat
// move on their own and give every read a new resourceVersion.
type nodeState struct {
	bootOnce sync.Once
	bootTime time.Time

	mu              sync.Mutex
	initialized     bool
	resourceVersion uint64
	contentHash     string
}

func (s *Server) nodeBootTime() time.Time {
	s.node.bootOnce.Do(func() {
		s.node.bootTime = getBootTime()
	})
	return s.node.bootTime
}

// nodeObject builds the Node a GET would return and assigns it a stable
// resourceVersion. The version advances exactly when the content changes:
// contentHash is a hash of the object without its resourceVersion, and the
// version is a monotonic counter bumped only when that hash differs.
func (s *Server) nodeObject() *corev1.Node {
	doc := s.nodeDocument()
	raw, err := json.Marshal(doc)
	if err != nil {
		return &corev1.Node{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Node"}}
	}
	var node corev1.Node
	if err := json.Unmarshal(raw, &node); err != nil {
		return &corev1.Node{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Node"}}
	}
	node.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Node"}

	content, err := json.Marshal(&node)
	if err != nil {
		content = raw
	}
	sum := sha256.Sum256(content)
	hash := hex.EncodeToString(sum[:])

	s.node.mu.Lock()
	if !s.node.initialized {
		s.node.initialized = true
		s.node.resourceVersion = 1
		s.node.contentHash = hash
	} else if s.node.contentHash != hash {
		s.node.resourceVersion++
		s.node.contentHash = hash
	}
	rv := s.node.resourceVersion
	s.node.mu.Unlock()

	node.ResourceVersion = strconv.FormatUint(rv, 10)
	return &node
}

// nodeName is the name of the single synthetic node: the local hostname,
// verbatim (no lowercasing, as the kubelet uses it).
func nodeName() string {
	hostname, _ := os.Hostname()
	return hostname
}

// nodeDocument builds the JSON shape of the single synthetic node representing
// the local machine. Hostname, OS, architecture, and kernel version are read
// from the system at request time; kubelet version mirrors the API server
// version.
func (s *Server) nodeDocument() map[string]interface{} {
	hostname := nodeName()
	var uts unix.Utsname
	_ = unix.Uname(&uts)

	kernelVersion := unix.ByteSliceToString(uts.Release[:])
	osImage := getOSImage()
	machineArch := unix.ByteSliceToString(uts.Machine[:])
	architecture := runtime.GOARCH

	vInfo := getVersionInfo()
	kubeletVersion := vInfo.GitVersion
	containerRuntime := "podman://" + getPodmanVersion()
	// The heartbeat is the boot time rather than the current time. q8s has no
	// kubelet heartbeat to report, and a timestamp that moves on every read
	// would change resourceVersion without any real node status change.
	bootTime := s.nodeBootTime()
	// Like the kubelet's status report (every 5 minutes), the heartbeat
	// moves in 5-minute steps: recent enough for tools that judge staleness,
	// stable enough that an unchanged node keeps its resourceVersion.
	heartbeat := time.Now().UTC().Truncate(nodeHeartbeatStep).Format(time.RFC3339)
	internalIP := getInternalIP()

	capacity := map[string]string{
		"cpu":               fmt.Sprintf("%d", runtime.NumCPU()),
		"memory":            getMemoryCapacity(),
		"ephemeral-storage": getEphemeralStorage(),
		"pods":              "110",
	}
	allocatable := map[string]string{
		"cpu":               fmt.Sprintf("%d", runtime.NumCPU()),
		"memory":            getMemoryCapacity(),
		"ephemeral-storage": getEphemeralStorageAvailable(),
		"pods":              "110",
	}
	// Every configured device is an extended resource with a quantity of one.
	// The scheduler admits a single consumer per device, so both capacity and
	// allocatable advertise the same one.
	for name := range s.config.Devices {
		capacity[name] = "1"
		allocatable[name] = "1"
	}

	return map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Node",
		"metadata": map[string]interface{}{
			"name":              hostname,
			"uid":               "q8s-node-" + hostname,
			"creationTimestamp": bootTime.Format(time.RFC3339),
			"labels": map[string]string{
				"kubernetes.io/hostname":           hostname,
				"kubernetes.io/os":                 runtime.GOOS,
				"kubernetes.io/arch":               architecture,
				"node.kubernetes.io/instance-type": "q8s",
			},
		},
		"spec": s.nodeSpec(),
		"status": map[string]interface{}{
			"conditions": []map[string]interface{}{
				{
					"type":               "Ready",
					"status":             "True",
					"lastHeartbeatTime":  heartbeat,
					"lastTransitionTime": bootTime.Format(time.RFC3339),
					"reason":             "KubeletReady",
					"message":            "q8s node is always ready",
				},
				{
					"type":               "MemoryPressure",
					"status":             "False",
					"lastHeartbeatTime":  heartbeat,
					"lastTransitionTime": bootTime.Format(time.RFC3339),
					"reason":             "KubeletHasSufficientMemory",
					"message":            "q8s has sufficient memory available",
				},
				s.diskPressureCondition(bootTime, bootTime),
				{
					"type":               "PIDPressure",
					"status":             "False",
					"lastHeartbeatTime":  heartbeat,
					"lastTransitionTime": bootTime.Format(time.RFC3339),
					"reason":             "KubeletHasSufficientPID",
					"message":            "q8s has sufficient PID available",
				},
			},
			"addresses": []map[string]string{
				{"type": "Hostname", "address": hostname},
				{"type": "InternalIP", "address": internalIP},
			},
			"nodeInfo": map[string]string{
				"machineID":               getMachineID(),
				"systemUUID":              getMachineID(),
				"bootID":                  getBootID(),
				"kernelVersion":           kernelVersion,
				"osImage":                 osImage,
				"containerRuntimeVersion": containerRuntime,
				"kubeletVersion":          kubeletVersion,
				"kubeProxyVersion":        kubeletVersion,
				"operatingSystem":         runtime.GOOS,
				"architecture":            machineArch,
			},
			"capacity":    capacity,
			"allocatable": allocatable,
		},
	}
}

// nodeToTable renders one Node row for kubectl. It is used for both the plain
// table list and Table watch events.
func nodeToTable(node *corev1.Node, rv string) *table {
	status := "Unknown"
	for _, c := range node.Status.Conditions {
		if c.Type == corev1.NodeReady {
			if c.Status == corev1.ConditionTrue {
				status = "Ready"
			} else {
				status = "NotReady"
			}
			break
		}
	}
	internalIP := "<none>"
	for _, addr := range node.Status.Addresses {
		if addr.Type == corev1.NodeInternalIP {
			internalIP = addr.Address
			break
		}
	}
	t := newTable(rv, nodeColumns)
	t.Rows = append(t.Rows, tableRow{
		Cells: []interface{}{
			node.Name,
			status,
			"<none>",
			age(node.CreationTimestamp.Time),
			node.Status.NodeInfo.KubeletVersion,
			internalIP,
			"<none>",
			node.Status.NodeInfo.OSImage,
			node.Status.NodeInfo.KernelVersion,
			node.Status.NodeInfo.ContainerRuntimeVersion,
		},
		Object: partialMeta{Kind: "Node", APIVersion: "v1", Metadata: node.ObjectMeta},
	})
	return t
}

// handleNodes returns a NodeList with a single synthetic node representing the
// local machine, or a watch stream for it.
func (s *Server) handleNodes(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if watchRequested(r) {
		s.serveNodeWatch(w, r, "")
		return
	}

	node := s.nodeObject()
	if isTableRequest(r) {
		encodeTable(w, nodeToTable(node, node.ResourceVersion))
		return
	}
	encode(w, &corev1.NodeList{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "NodeList"},
		ListMeta: metav1.ListMeta{ResourceVersion: node.ResourceVersion},
		Items:    []corev1.Node{*node},
	}, http.StatusOK)
}

// handleNodeGet handles GET /api/v1/nodes/{name}: the single synthetic node if
// the name matches the hostname, 404 otherwise. A watch on the named object is
// the same stream as the collection watch, restricted to that name.
func (s *Server) handleNodeGet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/api/v1/nodes/")
	name = strings.TrimSuffix(name, "/")

	hostname, _ := os.Hostname()
	if name != hostname {
		http.Error(w, fmt.Sprintf(`{"kind":"Status","apiVersion":"v1","status":"Failure","message":"nodes %q not found","reason":"NotFound","code":404}`, name), http.StatusNotFound)
		return
	}
	if watchRequested(r) {
		s.serveNodeWatch(w, r, name)
		return
	}
	encode(w, s.nodeObject(), http.StatusOK)
}

// serveNodeWatch streams ADDED/MODIFIED/DELETED events for the one synthetic
// node. A snapshot is rebuilt on a short ticker while the watch is open,
// because node status comes from the host and not from Store.Changed. A
// resourceVersion=0 or sendInitialEvents=true watch starts with ADDED, as the
// generic built-in watch does; sendInitialEvents ends with the annotated
// BOOKMARK that the watch-list protocol expects.
func (s *Server) serveNodeWatch(w http.ResponseWriter, r *http.Request, name string) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		s.respondStatus(w, http.StatusInternalServerError, "InternalError", "streaming not supported")
		return
	}

	q := r.URL.Query()
	if values, ok := q["resourceVersion"]; ok && len(values) > 0 && values[0] != "" {
		if _, err := strconv.ParseUint(values[0], 10, 64); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "BadRequest", "invalid resourceVersion %q", values[0])
			return
		}
	}
	var timeout time.Duration
	if value := q.Get("timeoutSeconds"); value != "" {
		seconds, err := strconv.Atoi(value)
		if err != nil || seconds < 0 {
			s.respondStatus(w, http.StatusBadRequest, "BadRequest", "invalid timeoutSeconds %q", value)
			return
		}
		timeout = time.Duration(seconds) * time.Second
	}
	allowBookmarks := false
	if value := q.Get("allowWatchBookmarks"); value != "" {
		allowBookmarks, _ = strconv.ParseBool(value)
	}
	sendInitial := q.Get("sendInitialEvents") == "true"
	startWithInitial := q.Get("resourceVersion") == "0" || sendInitial
	fieldReqs := parseFieldSelector(q.Get("fieldSelector"))
	tableWatch := isTableRequest(r)

	initial := s.nodeObject()
	if name != "" && initial.Name != name {
		http.Error(w, fmt.Sprintf(`{"kind":"Status","apiVersion":"v1","status":"Failure","message":"nodes %q not found","reason":"NotFound","code":404}`, name), http.StatusNotFound)
		return
	}
	matches := func(node *corev1.Node) bool {
		if name != "" && node.Name != name {
			return false
		}
		return matchesFields(node, fieldReqs)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	enc := json.NewEncoder(w)
	wroteColumns := false
	write := func(evType string, node *corev1.Node) bool {
		var raw []byte
		var err error
		if tableWatch {
			t := nodeToTable(node, node.ResourceVersion)
			if wroteColumns {
				t.ColumnDefinitions = nil
			}
			raw, err = json.Marshal(t)
		} else {
			raw, err = json.Marshal(node)
		}
		if err != nil {
			return false
		}
		if err := enc.Encode(metav1.WatchEvent{Type: evType, Object: apiruntime.RawExtension{Raw: raw}}); err != nil {
			return false
		}
		if tableWatch {
			wroteColumns = true
		}
		flusher.Flush()
		return true
	}
	writeBookmark := func(rv string, annotations map[string]string) bool {
		meta := map[string]interface{}{"resourceVersion": rv}
		if len(annotations) > 0 {
			meta["annotations"] = annotations
		}
		raw, _ := json.Marshal(map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Node",
			"metadata":   meta,
		})
		if err := enc.Encode(metav1.WatchEvent{Type: "BOOKMARK", Object: apiruntime.RawExtension{Raw: raw}}); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	seen := false
	lastRV := initial.ResourceVersion
	if matches(initial) {
		seen = true
		if startWithInitial {
			if !write("ADDED", initial) {
				return
			}
		}
	}
	if sendInitial && !tableWatch {
		if !writeBookmark(lastRV, map[string]string{"k8s.io/initial-events-end": "true"}) {
			return
		}
	}

	// refresh rebuilds the node and emits any change since the previous
	// snapshot. seen tracks whether a matching node has already been reported,
	// so a node that starts matching is ADDED rather than MODIFIED.
	prevRV := ""
	if seen {
		prevRV = initial.ResourceVersion
	}
	refresh := func() bool {
		node := s.nodeObject()
		lastRV = node.ResourceVersion
		if !matches(node) {
			if seen {
				if !write("DELETED", node) {
					return false
				}
				seen = false
				prevRV = ""
			}
			return true
		}
		if seen && prevRV == node.ResourceVersion {
			return true
		}
		evType := "ADDED"
		if seen {
			evType = "MODIFIED"
		}
		if !write(evType, node) {
			return false
		}
		seen = true
		prevRV = node.ResourceVersion
		return true
	}

	refreshTicker := time.NewTicker(nodeWatchRefreshInterval)
	defer refreshTicker.Stop()
	var bookmarkC <-chan time.Time
	if allowBookmarks && !tableWatch {
		bookmarkTicker := time.NewTicker(nodeWatchBookmarkInterval)
		defer bookmarkTicker.Stop()
		bookmarkC = bookmarkTicker.C
	}
	var timeoutC <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		timeoutC = timer.C
	}

	for {
		var changed <-chan struct{}
		if s.config.Store != nil {
			changed = s.config.Store.Changed()
		}
		select {
		case <-r.Context().Done():
			return
		case <-timeoutC:
			return
		case <-changed:
			if !refresh() {
				return
			}
		case <-refreshTicker.C:
			if !refresh() {
				return
			}
		case <-bookmarkC:
			if !refresh() {
				return
			}
			if !writeBookmark(lastRV, nil) {
				return
			}
		}
	}
}
