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
	"k8s.io/apimachinery/pkg/api/equality"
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

// nodeBuiltinLabels returns the labels q8s itself puts on the synthetic node.
// A user may add labels but never change or remove one of these; the merge in
// nodeLabels applies them last so they always win.
func nodeBuiltinLabels() map[string]string {
	return map[string]string{
		"kubernetes.io/hostname":           nodeName(),
		"kubernetes.io/os":                 runtime.GOOS,
		"kubernetes.io/arch":               runtime.GOARCH,
		"node.kubernetes.io/instance-type": "q8s",
	}
}

// nodeLabels returns the labels of the synthetic node: the user-managed labels
// from the store merged with the built-in labels, which win on any conflict.
// Callers that need the labels for scheduling use this helper rather than
// rebuilding the node.
func (s *Server) nodeLabels() map[string]string {
	labels := make(map[string]string)
	if s.config.Store != nil {
		for k, v := range s.config.Store.NodeLabels() {
			labels[k] = v
		}
	}
	for k, v := range nodeBuiltinLabels() {
		labels[k] = v
	}
	return labels
}

// nodeAnnotations returns the user-managed annotations of the synthetic node.
func (s *Server) nodeAnnotations() map[string]string {
	if s.config.Store == nil {
		return nil
	}
	return s.config.Store.NodeAnnotations()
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
			"labels":            s.nodeLabels(),
			"annotations":       s.nodeAnnotations(),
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

	fieldSel, err := parseFieldSelector(r.URL.Query().Get("fieldSelector"), "Node")
	if err != nil {
		s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", err.Error())
		return
	}
	node := s.nodeObject()
	matched := fieldSel.matches(node)
	if isTableRequest(r) {
		if !matched {
			encodeTable(w, newTable(node.ResourceVersion, nodeColumns))
			return
		}
		encodeTable(w, nodeToTable(node, node.ResourceVersion))
		return
	}
	items := []corev1.Node{}
	if matched {
		items = append(items, *node)
	}
	encode(w, &corev1.NodeList{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "NodeList"},
		ListMeta: metav1.ListMeta{ResourceVersion: node.ResourceVersion},
		Items:    items,
	}, http.StatusOK)
}

// nodeMetadataOnlyMessage is the rejection for a node write that changes
// anything outside metadata.labels and metadata.annotations.
const nodeMetadataOnlyMessage = "only metadata.labels and metadata.annotations of a node can be changed"

// handleNodeGet handles /api/v1/nodes/{name}: GET returns the single synthetic
// node if the name matches the hostname, 404 otherwise. PATCH and PUT update
// only its labels and annotations. A watch on the named object is the same
// stream as the collection watch, restricted to that name.
func (s *Server) handleNodeGet(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/api/v1/nodes/")
	name = strings.TrimSuffix(name, "/")

	hostname, _ := os.Hostname()
	if name != hostname {
		http.Error(w, fmt.Sprintf(`{"kind":"Status","apiVersion":"v1","status":"Failure","message":"nodes %q not found","reason":"NotFound","code":404}`, name), http.StatusNotFound)
		return
	}
	switch r.Method {
	case http.MethodGet:
		if watchRequested(r) {
			s.serveNodeWatch(w, r, name)
			return
		}
		encode(w, s.nodeObject(), http.StatusOK)
	case http.MethodPatch, http.MethodPut:
		s.handleNodeWrite(w, r, name)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleNodeWrite applies a PATCH or PUT to the synthetic node. Only
// metadata.labels and metadata.annotations are taken from the result; a
// change to a built-in label or to spec/status is refused with 422, and a PUT
// carrying a stale resourceVersion is refused with 409.
func (s *Server) handleNodeWrite(w http.ResponseWriter, r *http.Request, name string) {
	dry, ok := s.dryRunWrite(w, r)
	if !ok {
		return
	}
	unlock := s.lockObject("Node", "", name)
	defer unlock()

	current := s.nodeObject()
	body, ok := s.readBody(w, r)
	if !ok {
		return
	}

	var desired *corev1.Node
	var labelsPresent, annotationsPresent bool
	if r.Method == http.MethodPut {
		var raw map[string]interface{}
		if err := json.Unmarshal(body, &raw); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", err.Error())
			return
		}
		var updated corev1.Node
		if err := json.Unmarshal(body, &updated); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", err.Error())
			return
		}
		if !s.objectIdentityMatchesURL(w, &updated, "", name) {
			return
		}
		if updated.ResourceVersion != "" && updated.ResourceVersion != current.ResourceVersion {
			s.respondStatus(w, http.StatusConflict, "Conflict",
				"the object has been modified; please apply your changes to the latest version and try again")
			return
		}
		_, hasSpec := raw["spec"]
		_, hasStatus := raw["status"]
		if hasSpec && !equality.Semantic.DeepEqual(current.Spec, updated.Spec) {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", nodeMetadataOnlyMessage)
			return
		}
		// As in Kubernetes, a PUT of the main resource ignores status: it
		// changes only through the status subresource. The node status is
		// live (heartbeat, free memory), so a body read a moment ago would
		// otherwise be refused at random.
		desired = current.DeepCopy()
		if meta, ok := raw["metadata"].(map[string]interface{}); ok {
			_, labelsPresent = meta["labels"]
			_, annotationsPresent = meta["annotations"]
		}
		if labelsPresent {
			desired.Labels = updated.Labels
			// A PUT that carries only metadata may omit the built-in labels;
			// those are restored so a small label update works. A PUT of a
			// whole node (it has spec or status) is a replacement, so leaving
			// a built-in label out is a removal and is refused below.
			if !hasSpec && !hasStatus {
				for k, v := range nodeBuiltinLabels() {
					if _, ok := desired.Labels[k]; !ok {
						if desired.Labels == nil {
							desired.Labels = make(map[string]string, len(nodeBuiltinLabels()))
						}
						desired.Labels[k] = v
					}
				}
			}
		}
		if annotationsPresent {
			desired.Annotations = updated.Annotations
		}
	} else {
		existing, err := json.Marshal(current)
		if err != nil {
			s.respondStatus(w, http.StatusInternalServerError, "InternalError", "%s", err.Error())
			return
		}
		var base map[string]interface{}
		if err := json.Unmarshal(existing, &base); err != nil {
			s.respondStatus(w, http.StatusInternalServerError, "InternalError", "%s", err.Error())
			return
		}
		if isJSONPatch(r) {
			var ops []map[string]interface{}
			if err := json.Unmarshal(body, &ops); err != nil {
				s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", err.Error())
				return
			}
			if err := applyJSONPatch(base, ops); err != nil {
				s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", err.Error())
				return
			}
		} else {
			var overlay map[string]interface{}
			if err := json.Unmarshal(body, &overlay); err != nil {
				s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", err.Error())
				return
			}
			applyPatchOverlay(r, base, overlay)
		}
		merged, err := json.Marshal(base)
		if err != nil {
			s.respondStatus(w, http.StatusInternalServerError, "InternalError", "%s", err.Error())
			return
		}
		var patched corev1.Node
		if err := json.Unmarshal(merged, &patched); err != nil {
			s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", err.Error())
			return
		}
		patched.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Node"}
		if !s.objectIdentityMatchesURL(w, &patched, "", name) {
			return
		}
		if !equality.Semantic.DeepEqual(current.Spec, patched.Spec) || !equality.Semantic.DeepEqual(current.Status, patched.Status) {
			s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", nodeMetadataOnlyMessage)
			return
		}
		desired = &patched
		labelsPresent, annotationsPresent = true, true
	}

	if !labelsPresent {
		desired.Labels = current.Labels
	}
	if !annotationsPresent {
		desired.Annotations = current.Annotations
	}
	if msg := nodeBuiltinLabelChange(current.Labels, desired.Labels); msg != "" {
		s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", msg)
		return
	}

	// Store only the labels the user owns. The built-in labels are added back
	// by nodeDocument, so they cannot be lost or overridden in store.json.
	builtin := nodeBuiltinLabels()
	userLabels := make(map[string]string, len(desired.Labels))
	for k, v := range desired.Labels {
		if _, ok := builtin[k]; ok {
			continue
		}
		userLabels[k] = v
	}
	if err := validateLabels("metadata.labels", userLabels); err != nil {
		s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
		return
	}
	if err := validateAnnotations("metadata.annotations", desired.Annotations); err != nil {
		s.respondStatus(w, http.StatusUnprocessableEntity, "Invalid", "%s", err.Error())
		return
	}
	if dry {
		encode(w, desired, http.StatusOK)
		return
	}
	if s.config.Store == nil {
		s.respondStatus(w, http.StatusInternalServerError, "InternalError", "node metadata store is not configured")
		return
	}
	if err := s.config.Store.SetNodeMetadata(userLabels, desired.Annotations); err != nil {
		s.respondStoreError(w, err, http.StatusInternalServerError, "InternalError")
		return
	}
	// DaemonSet replicas are a pure function of the node labels, so a label
	// write is one of the three inputs that recomputes them. It runs after the
	// store save succeeded and applies changes through the Deployment scale
	// path.
	s.syncDaemonSetReplicas()
	encode(w, s.nodeObject(), http.StatusOK)
}

// nodeBuiltinLabelChange reports the first built-in label a write would change
// or remove, with the message Kubernetes-style clients expect. An empty result
// means every built-in label is unchanged.
func nodeBuiltinLabelChange(current, desired map[string]string) string {
	for k, v := range nodeBuiltinLabels() {
		currentValue, hadCurrent := current[k]
		if !hadCurrent {
			currentValue = v
		}
		desiredValue, ok := desired[k]
		if !ok || desiredValue != currentValue {
			return fmt.Sprintf("label %q is managed by q8s", k)
		}
	}
	return ""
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
	fieldSel, err := parseFieldSelector(q.Get("fieldSelector"), "Node")
	if err != nil {
		s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", err.Error())
		return
	}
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
		return fieldSel.matches(node)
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
