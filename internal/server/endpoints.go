//lint:file-ignore SA1019 q8s serves core/v1 Endpoints on purpose: clients such as external-dns still read them.

package server

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"

	"q8s/internal/svcnet"
)

// endpointSliceManagedBy is the managed-by label value the upstream
// EndpointSlice controller uses.
const endpointSliceManagedBy = "endpointslice-controller.k8s.io"

// uuidNameSpaceOID is the RFC 4122 name-based UUID namespace for DNS names.
// The derived UIDs are UUID v5 values in that namespace, so they stay stable
// for the lifetime of the Service.
var uuidNameSpaceOID = [16]byte{
	0x6b, 0xa7, 0xb8, 0x12, 0x9d, 0xad, 0x11, 0xd1,
	0x80, 0xb4, 0x00, 0xc0, 0x4f, 0xd4, 0x30, 0xc8,
}

// derivedEndpoints builds the endpoint state for the Services of one
// namespace, or of every namespace when ns is empty. The address and target
// port decisions come from svcnet, the same code that renders the DNAT plan.
func (s *Server) derivedEndpoints(ns string) []svcnet.Endpoints {
	if s.config.Store == nil {
		return nil
	}
	var services []*corev1.Service
	if ns == "" {
		services = s.config.Store.AllServices()
	} else {
		services = s.config.Store.Services(ns)
	}
	return svcnet.BuildEndpoints(services, s.config.Store.AllPods(), s.endpointSubnets(services), s.hostNetworkEndpointAddress())
}

// endpointSubnets looks up the namespace network subnet the way the Service
// data plane does. A lookup failure leaves the subnet empty, and podIPv4 then
// accepts any IPv4 pod address.
func (s *Server) endpointSubnets(services []*corev1.Service) map[string]string {
	subnets := make(map[string]string)
	seen := make(map[string]bool)
	for _, svc := range services {
		if svc == nil || svc.Spec.Type == corev1.ServiceTypeExternalName || len(svc.Spec.Selector) == 0 {
			continue
		}
		if seen[svc.Namespace] {
			continue
		}
		seen[svc.Namespace] = true
		if subnet, err := s.subnetForNamespace(svc.Namespace); err == nil {
			subnets[svc.Namespace] = subnet
		}
	}
	return subnets
}

// endpointsObjects returns the derived Endpoints views for one namespace, or
// every namespace when ns is empty. Every object carries rv, the current
// store resourceVersion.
func (s *Server) endpointsObjects(ns, rv string) []*corev1.Endpoints {
	derived := s.derivedEndpoints(ns)
	objects := make([]*corev1.Endpoints, 0, len(derived))
	for _, ep := range derived {
		objects = append(objects, endpointsObject(ep, rv))
	}
	sort.SliceStable(objects, func(i, j int) bool {
		if objects[i].Namespace != objects[j].Namespace {
			return objects[i].Namespace < objects[j].Namespace
		}
		return objects[i].Name < objects[j].Name
	})
	return objects
}

// endpointSlicesObjects returns the derived EndpointSlice views for one
// namespace, or every namespace when ns is empty.
func (s *Server) endpointSlicesObjects(ns, rv string) []*discoveryv1.EndpointSlice {
	derived := s.derivedEndpoints(ns)
	objects := make([]*discoveryv1.EndpointSlice, 0, len(derived))
	for _, ep := range derived {
		objects = append(objects, endpointSliceObject(ep, rv))
	}
	sort.SliceStable(objects, func(i, j int) bool {
		if objects[i].Namespace != objects[j].Namespace {
			return objects[i].Namespace < objects[j].Namespace
		}
		return objects[i].Name < objects[j].Name
	})
	return objects
}

func endpointsObject(ep svcnet.Endpoints, rv string) *corev1.Endpoints {
	return &corev1.Endpoints{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Endpoints"},
		ObjectMeta: metav1.ObjectMeta{
			Name:              ep.Name,
			Namespace:         ep.Namespace,
			UID:               derivedUID("Endpoints", ep.UID, ep.Namespace, ep.Name),
			ResourceVersion:   rv,
			CreationTimestamp: ep.CreationTimestamp,
			Labels:            copyStringMap(ep.Labels),
		},
		Subsets: endpointsSubsets(ep),
	}
}

// endpointsSubsets groups addresses by their identical resolved port set, as
// the Endpoints controller does. A pod whose named target port did not
// resolve simply does not appear for that port.
func endpointsSubsets(ep svcnet.Endpoints) []corev1.EndpointSubset {
	if len(ep.Pods) == 0 {
		return nil
	}
	type group struct {
		ports     []svcnet.EndpointPort
		addresses []corev1.EndpointAddress
		notReady  []corev1.EndpointAddress
	}
	groups := make(map[string]*group)
	for _, pod := range ep.Pods {
		resolved := resolvedEndpointPorts(pod)
		key := endpointPortsKey(resolved)
		g := groups[key]
		if g == nil {
			g = &group{ports: resolved}
			groups[key] = g
		}
		address := endpointsAddress(pod, ep.Name)
		if pod.Ready {
			g.addresses = append(g.addresses, address)
		} else {
			g.notReady = append(g.notReady, address)
		}
	}
	keys := make([]string, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	subsets := make([]corev1.EndpointSubset, 0, len(keys))
	for _, key := range keys {
		g := groups[key]
		subset := corev1.EndpointSubset{}
		if len(g.addresses) > 0 {
			subset.Addresses = g.addresses
		}
		if len(g.notReady) > 0 {
			subset.NotReadyAddresses = g.notReady
		}
		subset.Ports = coreEndpointPorts(g.ports)
		subsets = append(subsets, subset)
	}
	return subsets
}

func resolvedEndpointPorts(pod svcnet.EndpointPod) []svcnet.EndpointPort {
	ports := make([]svcnet.EndpointPort, 0, len(pod.Ports))
	for _, port := range pod.Ports {
		if port.Resolved {
			ports = append(ports, port)
		}
	}
	return ports
}

func coreEndpointPorts(ports []svcnet.EndpointPort) []corev1.EndpointPort {
	out := make([]corev1.EndpointPort, 0, len(ports))
	for _, port := range ports {
		out = append(out, corev1.EndpointPort{
			Name:     port.Name,
			Port:     port.Port,
			Protocol: corev1.Protocol(strings.ToUpper(port.Protocol)),
		})
	}
	return out
}

// endpointPortsKey is a canonical key for a set of resolved ports. Two pods
// share an Endpoints subset exactly when their keys are equal.
func endpointPortsKey(ports []svcnet.EndpointPort) string {
	parts := make([]string, 0, len(ports))
	for _, port := range ports {
		parts = append(parts, port.Name+"/"+port.Protocol+"/"+strconv.Itoa(int(port.Port)))
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

func endpointsAddress(pod svcnet.EndpointPod, serviceName string) corev1.EndpointAddress {
	address := corev1.EndpointAddress{IP: pod.IP}
	if pod.Pod == nil {
		return address
	}
	if pod.Pod.Spec.Hostname != "" && pod.Pod.Spec.Subdomain == serviceName {
		address.Hostname = pod.Pod.Spec.Hostname
	}
	if pod.Pod.Spec.NodeName != "" {
		nodeName := pod.Pod.Spec.NodeName
		address.NodeName = &nodeName
	}
	address.TargetRef = &corev1.ObjectReference{
		Kind:      "Pod",
		Namespace: pod.Pod.Namespace,
		Name:      pod.Pod.Name,
		UID:       pod.Pod.UID,
	}
	return address
}

func endpointSliceObject(ep svcnet.Endpoints, rv string) *discoveryv1.EndpointSlice {
	slice := &discoveryv1.EndpointSlice{
		TypeMeta: metav1.TypeMeta{APIVersion: "discovery.k8s.io/v1", Kind: "EndpointSlice"},
		ObjectMeta: metav1.ObjectMeta{
			Name:              endpointSliceName(ep),
			Namespace:         ep.Namespace,
			UID:               derivedUID("EndpointSlice", ep.UID, ep.Namespace, ep.Name),
			ResourceVersion:   rv,
			CreationTimestamp: ep.CreationTimestamp,
			Labels: map[string]string{
				discoveryv1.LabelServiceName: ep.Name,
				discoveryv1.LabelManagedBy:   endpointSliceManagedBy,
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "v1",
				Kind:       "Service",
				Name:       ep.Name,
				UID:        types.UID(ep.UID),
				Controller: boolPtr(true),
			}},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports:       endpointSlicePorts(ep),
		Endpoints:   make([]discoveryv1.Endpoint, 0, len(ep.Pods)),
	}
	for _, pod := range ep.Pods {
		endpoint := discoveryv1.Endpoint{
			Addresses: []string{pod.IP},
			Conditions: discoveryv1.EndpointConditions{
				Ready:       boolPtr(pod.Ready),
				Serving:     boolPtr(pod.Ready),
				Terminating: boolPtr(pod.Terminating),
			},
		}
		if pod.Pod != nil {
			if pod.Pod.Spec.Hostname != "" && pod.Pod.Spec.Subdomain == ep.Name {
				hostname := pod.Pod.Spec.Hostname
				endpoint.Hostname = &hostname
			}
			if pod.Pod.Spec.NodeName != "" {
				nodeName := pod.Pod.Spec.NodeName
				endpoint.NodeName = &nodeName
			}
			endpoint.TargetRef = &corev1.ObjectReference{
				Kind:      "Pod",
				Namespace: pod.Pod.Namespace,
				Name:      pod.Pod.Name,
				UID:       pod.Pod.UID,
			}
		}
		slice.Endpoints = append(slice.Endpoints, endpoint)
	}
	return slice
}

// endpointSlicePorts is the slice-level port list. With at least one pod it
// mirrors the first pod's resolved ports; without pods a numeric target port
// is used where one is known.
func endpointSlicePorts(ep svcnet.Endpoints) []discoveryv1.EndpointPort {
	if len(ep.Pods) > 0 {
		return endpointSlicePodPorts(ep.Pods[0])
	}
	ports := make([]discoveryv1.EndpointPort, 0, len(ep.Ports))
	for _, servicePort := range ep.Ports {
		port := discoveryv1.EndpointPort{
			Name:     stringPtr(servicePort.Name),
			Protocol: protocolPtr(servicePort.Protocol),
		}
		if target, ok := serviceTargetPort(servicePort); ok {
			port.Port = &target
		}
		ports = append(ports, port)
	}
	return ports
}

func endpointSlicePodPorts(pod svcnet.EndpointPod) []discoveryv1.EndpointPort {
	ports := make([]discoveryv1.EndpointPort, 0, len(pod.Ports))
	for _, resolved := range pod.Ports {
		if !resolved.Resolved {
			continue
		}
		target := resolved.Port
		ports = append(ports, discoveryv1.EndpointPort{
			Name:     stringPtr(resolved.Name),
			Port:     &target,
			Protocol: protocolPtr(resolved.Protocol),
		})
	}
	return ports
}

// serviceTargetPort resolves a numeric target port without a pod. A named
// target port cannot be resolved without a pod, so its port stays unset.
func serviceTargetPort(sp svcnet.ServicePort) (int32, bool) {
	switch sp.TargetPort.Type {
	case intstr.Int:
		if sp.TargetPort.IntVal == 0 {
			if sp.Port < 1 || sp.Port > 65535 {
				return 0, false
			}
			return sp.Port, true
		}
		if sp.TargetPort.IntVal < 1 || sp.TargetPort.IntVal > 65535 {
			return 0, false
		}
		return sp.TargetPort.IntVal, true
	default:
		if sp.TargetPort.StrVal == "" {
			if sp.Port < 1 || sp.Port > 65535 {
				return 0, false
			}
			return sp.Port, true
		}
		return 0, false
	}
}

func endpointSliceName(ep svcnet.Endpoints) string {
	seed := ep.UID
	if seed == "" {
		seed = ep.Namespace + "/" + ep.Name
	}
	sum := sha256.Sum256([]byte("endpointslice/" + seed))
	return ep.Name + "-" + hex.EncodeToString(sum[:])[:5]
}

// derivedUID returns a UUID v5 derived from the Service UID and the kind of
// the derived object, so it is stable across requests and unique per kind.
func derivedUID(kind, serviceUID, namespace, name string) types.UID {
	seed := serviceUID
	if seed == "" {
		seed = namespace + "/" + name
	}
	hash := sha1.New()
	hash.Write(uuidNameSpaceOID[:])
	hash.Write([]byte(seed + "/" + kind))
	sum := hash.Sum(nil)[:16]
	sum[6] = (sum[6] & 0x0f) | 0x50 // version 5
	sum[8] = (sum[8] & 0x3f) | 0x80 // RFC 4122 variant
	return types.UID(fmt.Sprintf("%x-%x-%x-%x-%x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16]))
}

func protocolPtr(protocol string) *corev1.Protocol {
	value := corev1.Protocol(strings.ToUpper(protocol))
	return &value
}

func stringPtr(value string) *string {
	return &value
}

func copyStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

// respondReadOnlyView answers every write to a derived view with 405.
func (s *Server) respondReadOnlyView(w http.ResponseWriter, resource string) {
	s.respondStatus(w, http.StatusMethodNotAllowed, "MethodNotAllowed",
		"%s is a read-only view derived from Services in q8s; writes are not supported", resource)
}

func (s *Server) handleEndpoints(w http.ResponseWriter, r *http.Request, ns, name string) {
	if r.Method != http.MethodGet {
		s.respondReadOnlyView(w, "endpoints")
		return
	}
	if name != "" {
		rv := s.rv()
		for _, object := range s.endpointsObjects(ns, rv) {
			if object.Name != name {
				continue
			}
			if isTableRequest(r) {
				encodeTable(w, endpointsToTable([]*corev1.Endpoints{object}, rv))
				return
			}
			encode(w, object, http.StatusOK)
			return
		}
		s.respondStatus(w, http.StatusNotFound, "NotFound", "endpoints %q not found", name)
		return
	}
	respondDerivedList(w, r, s, func() []*corev1.Endpoints { return s.endpointsObjects(ns, s.rv()) }, endpointsToTable,
		func(items []corev1.Endpoints) *corev1.EndpointsList {
			return &corev1.EndpointsList{
				TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "EndpointsList"},
				ListMeta: metav1.ListMeta{ResourceVersion: s.rv()},
				Items:    items,
			}
		})
}

func (s *Server) handleEndpointSlices(w http.ResponseWriter, r *http.Request, ns, name string) {
	if r.Method != http.MethodGet {
		s.respondReadOnlyView(w, "endpointslices")
		return
	}
	if name != "" {
		rv := s.rv()
		for _, object := range s.endpointSlicesObjects(ns, rv) {
			if object.Name != name {
				continue
			}
			if isTableRequest(r) {
				encodeTable(w, endpointSlicesToTable([]*discoveryv1.EndpointSlice{object}, rv))
				return
			}
			encode(w, object, http.StatusOK)
			return
		}
		s.respondStatus(w, http.StatusNotFound, "NotFound", "endpointslices %q not found", name)
		return
	}
	respondDerivedList(w, r, s, func() []*discoveryv1.EndpointSlice { return s.endpointSlicesObjects(ns, s.rv()) }, endpointSlicesToTable,
		func(items []discoveryv1.EndpointSlice) *discoveryv1.EndpointSliceList {
			return &discoveryv1.EndpointSliceList{
				TypeMeta: metav1.TypeMeta{APIVersion: "discovery.k8s.io/v1", Kind: "EndpointSliceList"},
				ListMeta: metav1.ListMeta{ResourceVersion: s.rv()},
				Items:    items,
			}
		})
}

// parseDiscoveryNamespaceResource parses
// /apis/discovery.k8s.io/v1/namespaces/{ns}/{resource}[/{name}].
func parseDiscoveryNamespaceResource(path string) (namespace, resource, name string, ok bool) {
	parts := strings.TrimPrefix(path, "/apis/discovery.k8s.io/v1/namespaces/")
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

func (s *Server) handleDiscoveryNamespaced(w http.ResponseWriter, r *http.Request) {
	ns, resource, name, ok := parseDiscoveryNamespaceResource(r.URL.Path)
	if !ok {
		s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", "invalid discovery namespace resource path")
		return
	}
	switch resource {
	case "endpointslices":
		s.handleEndpointSlices(w, r, ns, name)
	default:
		s.respondStatus(w, http.StatusNotFound, "NotFound", "%s", fmt.Sprintf("resource %q not found", resource))
	}
}
