//lint:file-ignore SA1019 q8s serves core/v1 Endpoints on purpose: clients such as external-dns still read them.

package server_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"q8s/internal/store"
)

func endpointTestService(t *testing.T, st *store.Store, ns, name, clusterIP string, serviceType corev1.ServiceType, selector, labels map[string]string, ports ...corev1.ServicePort) *corev1.Service {
	t.Helper()
	svc, err := st.CreateService(&corev1.Service{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ns,
			Labels:    labels,
		},
		Spec: corev1.ServiceSpec{
			Type:      serviceType,
			ClusterIP: clusterIP,
			Selector:  selector,
			Ports:     ports,
		},
	})
	if err != nil {
		t.Fatalf("CreateService %s: %v", name, err)
	}
	return svc
}

func endpointTestPod(t *testing.T, st *store.Store, ns, name, ip string, labels map[string]string, ready bool, ports ...corev1.ContainerPort) *corev1.Pod {
	t.Helper()
	status := corev1.ConditionTrue
	if !ready {
		status = corev1.ConditionFalse
	}
	pod, err := st.CreatePod(&corev1.Pod{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ns,
			Labels:    labels,
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:  "app",
				Image: "example.com/demo-app:1",
				Ports: ports,
			}},
		},
		Status: corev1.PodStatus{
			Phase:  corev1.PodRunning,
			PodIP:  ip,
			PodIPs: []corev1.PodIP{{IP: ip}},
			Conditions: []corev1.PodCondition{{
				Type:   corev1.PodReady,
				Status: status,
			}},
		},
	})
	if err != nil {
		t.Fatalf("CreatePod %s: %v", name, err)
	}
	return pod
}

func decodeTyped[T any](t *testing.T, resp *http.Response) T {
	t.Helper()
	defer resp.Body.Close()
	var out T
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	return out
}

func subsetPort(subset corev1.EndpointSubset, name string) (corev1.EndpointPort, bool) {
	for _, port := range subset.Ports {
		if port.Name == name {
			return port, true
		}
	}
	return corev1.EndpointPort{}, false
}

func TestEndpointsAndEndpointSlicesDeriveFromService(t *testing.T) {
	ts, st := newTestServer(t)
	webLabels := map[string]string{"example.com/role": "web"}
	endpointTestService(t, st, "default", "web", "", corev1.ServiceTypeClusterIP,
		map[string]string{"app": "web"}, webLabels,
		corev1.ServicePort{Name: "http", Port: 80, TargetPort: intstr.FromString("http"), Protocol: corev1.ProtocolTCP},
		corev1.ServicePort{Name: "metrics", Port: 9090, TargetPort: intstr.FromInt(9090), Protocol: corev1.ProtocolTCP},
	)
	pods := []*corev1.Pod{
		endpointTestPod(t, st, "default", "web-0", "192.0.2.10", map[string]string{"app": "web"}, true,
			corev1.ContainerPort{Name: "http", ContainerPort: 8080}),
		endpointTestPod(t, st, "default", "web-1", "192.0.2.11", map[string]string{"app": "web"}, true,
			corev1.ContainerPort{Name: "http", ContainerPort: 8080}),
		endpointTestPod(t, st, "default", "web-2", "192.0.2.12", map[string]string{"app": "web"}, false,
			corev1.ContainerPort{Name: "http", ContainerPort: 8080}),
		endpointTestPod(t, st, "default", "web-3", "192.0.2.13", map[string]string{"app": "web"}, true,
			corev1.ContainerPort{Name: "http", ContainerPort: 8081}),
	}

	resp := get(t, ts.URL+"/api/v1/namespaces/default/endpoints/web")
	assertStatus(t, resp, http.StatusOK)
	endpoints := decodeTyped[corev1.Endpoints](t, resp)
	if endpoints.Kind != "Endpoints" || endpoints.Name != "web" || endpoints.Namespace != "default" {
		t.Fatalf("endpoints identity = %s %s/%s", endpoints.Kind, endpoints.Namespace, endpoints.Name)
	}
	if endpoints.ResourceVersion == "" {
		t.Fatal("endpoints has no resourceVersion")
	}
	if endpoints.UID == "" {
		t.Fatal("endpoints has no uid")
	}
	if endpoints.Labels["example.com/role"] != "web" {
		t.Fatalf("endpoints labels = %v, want the Service labels", endpoints.Labels)
	}
	if len(endpoints.Subsets) != 2 {
		t.Fatalf("subsets = %+v, want two port groups", endpoints.Subsets)
	}

	var group8080, group8081 *corev1.EndpointSubset
	for i := range endpoints.Subsets {
		port, ok := subsetPort(endpoints.Subsets[i], "http")
		if !ok {
			continue
		}
		switch port.Port {
		case 8080:
			group8080 = &endpoints.Subsets[i]
		case 8081:
			group8081 = &endpoints.Subsets[i]
		}
	}
	if group8080 == nil || group8081 == nil {
		t.Fatalf("subsets = %+v, want groups for target ports 8080 and 8081", endpoints.Subsets)
	}
	if len(group8080.Addresses) != 2 || len(group8080.NotReadyAddresses) != 1 {
		t.Fatalf("8080 group addresses = %+v notReady = %+v", group8080.Addresses, group8080.NotReadyAddresses)
	}
	if group8080.Addresses[0].IP != "192.0.2.10" || group8080.Addresses[1].IP != "192.0.2.11" {
		t.Fatalf("8080 ready addresses = %+v", group8080.Addresses)
	}
	if group8080.NotReadyAddresses[0].IP != "192.0.2.12" {
		t.Fatalf("8080 not-ready addresses = %+v", group8080.NotReadyAddresses)
	}
	metrics, ok := subsetPort(*group8080, "metrics")
	if !ok || metrics.Port != 9090 {
		t.Fatalf("8080 group ports = %+v, want metrics 9090", group8080.Ports)
	}
	if len(group8081.Addresses) != 1 || group8081.Addresses[0].IP != "192.0.2.13" {
		t.Fatalf("8081 group = %+v", group8081)
	}
	address := group8080.Addresses[0]
	if address.TargetRef == nil || address.TargetRef.Kind != "Pod" || address.TargetRef.Name != "web-0" || address.TargetRef.UID == "" {
		t.Fatalf("targetRef = %+v", address.TargetRef)
	}
	if address.NodeName == nil || *address.NodeName != pods[0].Spec.NodeName {
		t.Fatalf("nodeName = %v, want %q", address.NodeName, pods[0].Spec.NodeName)
	}

	// The list metadata carries the current store resourceVersion.
	resp = get(t, ts.URL+"/api/v1/namespaces/default/endpoints")
	assertStatus(t, resp, http.StatusOK)
	endpointList := decodeTyped[corev1.EndpointsList](t, resp)
	wantRV := strconv.FormatInt(int64(st.ResourceVersion()), 10)
	if endpointList.ResourceVersion != wantRV {
		t.Fatalf("list resourceVersion = %q, want %q", endpointList.ResourceVersion, wantRV)
	}
	if len(endpointList.Items) != 1 {
		t.Fatalf("endpoints list = %+v, want one item", endpointList.Items)
	}

	resp = get(t, ts.URL+"/apis/discovery.k8s.io/v1/namespaces/default/endpointslices")
	assertStatus(t, resp, http.StatusOK)
	sliceList := decodeTyped[discoveryv1.EndpointSliceList](t, resp)
	if sliceList.Kind != "EndpointSliceList" || sliceList.ResourceVersion != wantRV {
		t.Fatalf("slice list metadata = %s rv %q, want rv %q", sliceList.Kind, sliceList.ResourceVersion, wantRV)
	}
	if len(sliceList.Items) != 1 {
		t.Fatalf("slice list = %+v, want one item", sliceList.Items)
	}
	slice := sliceList.Items[0]
	if slice.AddressType != discoveryv1.AddressTypeIPv4 {
		t.Fatalf("addressType = %q", slice.AddressType)
	}
	if slice.Labels[discoveryv1.LabelServiceName] != "web" {
		t.Fatalf("service-name label = %q", slice.Labels[discoveryv1.LabelServiceName])
	}
	if slice.Labels[discoveryv1.LabelManagedBy] != "endpointslice-controller.k8s.io" {
		t.Fatalf("managed-by label = %q", slice.Labels[discoveryv1.LabelManagedBy])
	}
	if len(slice.OwnerReferences) != 1 || slice.OwnerReferences[0].Kind != "Service" ||
		slice.OwnerReferences[0].Name != "web" || slice.OwnerReferences[0].Controller == nil || !*slice.OwnerReferences[0].Controller {
		t.Fatalf("ownerReferences = %+v", slice.OwnerReferences)
	}
	if !regexp.MustCompile(`^web-[a-z0-9]{5}$`).MatchString(slice.Name) {
		t.Fatalf("slice name = %q, want web- plus five lowercase alphanumerics", slice.Name)
	}
	httpPort := discoveryv1.EndpointPort{}
	for _, port := range slice.Ports {
		if port.Name != nil && *port.Name == "http" {
			httpPort = port
		}
	}
	if httpPort.Port == nil || *httpPort.Port != 8080 {
		t.Fatalf("slice ports = %+v, want resolved named target port 8080", slice.Ports)
	}
	conditions := map[string]discoveryv1.EndpointConditions{}
	for _, endpoint := range slice.Endpoints {
		for _, address := range endpoint.Addresses {
			conditions[address] = endpoint.Conditions
		}
	}
	if c := conditions["192.0.2.10"]; c.Ready == nil || !*c.Ready || c.Serving == nil || !*c.Serving || c.Terminating == nil || *c.Terminating {
		t.Fatalf("ready conditions = %+v", c)
	}
	if c := conditions["192.0.2.12"]; c.Ready == nil || *c.Ready || c.Serving == nil || *c.Serving || c.Terminating == nil || *c.Terminating {
		t.Fatalf("not-ready conditions = %+v", c)
	}

	// kubectl table output for both views.
	resp = getWithAccept(t, ts.URL+"/api/v1/namespaces/default/endpoints", "application/json;as=Table;v=v1;g=meta.k8s.io, application/json")
	assertStatus(t, resp, http.StatusOK)
	endpointTable := decodeBody(t, resp)
	if cols := tableColumnNames(t, endpointTable); strings.Join(cols, ",") != "Name,Endpoints,Age" {
		t.Fatalf("endpoints table columns = %v", cols)
	}
	resp = getWithAccept(t, ts.URL+"/apis/discovery.k8s.io/v1/namespaces/default/endpointslices", "application/json;as=Table;v=v1;g=meta.k8s.io, application/json")
	assertStatus(t, resp, http.StatusOK)
	sliceTable := decodeBody(t, resp)
	if cols := tableColumnNames(t, sliceTable); strings.Join(cols, ",") != "Name,AddressType,Ports,Endpoints,Age" {
		t.Fatalf("slice table columns = %v", cols)
	}
}

func TestEndpointsViewsSkipSelectorlessAndExternalName(t *testing.T) {
	ts, st := newTestServer(t)
	endpointTestService(t, st, "default", "manual", "", corev1.ServiceTypeClusterIP, nil, nil,
		corev1.ServicePort{Name: "http", Port: 80, TargetPort: intstr.FromInt(8080), Protocol: corev1.ProtocolTCP})
	endpointTestService(t, st, "default", "external", "", corev1.ServiceTypeExternalName,
		map[string]string{"app": "external"}, nil,
		corev1.ServicePort{Name: "http", Port: 80, TargetPort: intstr.FromInt(8080), Protocol: corev1.ProtocolTCP})
	endpointTestService(t, st, "default", "headless", corev1.ClusterIPNone, corev1.ServiceTypeClusterIP,
		map[string]string{"app": "headless"}, nil,
		corev1.ServicePort{Name: "http", Port: 80, TargetPort: intstr.FromInt(8080), Protocol: corev1.ProtocolTCP})
	endpointTestPod(t, st, "default", "headless-0", "192.0.2.20", map[string]string{"app": "headless"}, true,
		corev1.ContainerPort{Name: "http", ContainerPort: 8080})

	for _, name := range []string{"manual", "external"} {
		resp := get(t, ts.URL+"/api/v1/namespaces/default/endpoints/"+name)
		assertStatus(t, resp, http.StatusNotFound)
		resp.Body.Close()
		resp = get(t, ts.URL+"/apis/discovery.k8s.io/v1/namespaces/default/endpointslices/"+name)
		assertStatus(t, resp, http.StatusNotFound)
		resp.Body.Close()
	}

	resp := get(t, ts.URL+"/api/v1/namespaces/default/endpoints/headless")
	assertStatus(t, resp, http.StatusOK)
	endpoints := decodeTyped[corev1.Endpoints](t, resp)
	if len(endpoints.Subsets) != 1 || len(endpoints.Subsets[0].Addresses) != 1 ||
		endpoints.Subsets[0].Addresses[0].IP != "192.0.2.20" {
		t.Fatalf("headless endpoints = %+v", endpoints.Subsets)
	}

	resp = get(t, ts.URL+"/apis/discovery.k8s.io/v1/namespaces/default/endpointslices")
	assertStatus(t, resp, http.StatusOK)
	slices := decodeTyped[discoveryv1.EndpointSliceList](t, resp)
	if len(slices.Items) != 1 || slices.Items[0].Labels[discoveryv1.LabelServiceName] != "headless" {
		t.Fatalf("headless slice list = %+v", slices.Items)
	}
}

func TestEndpointsViewsAreDeterministic(t *testing.T) {
	ts, st := newTestServer(t)
	endpointTestService(t, st, "default", "stable", "", corev1.ServiceTypeClusterIP,
		map[string]string{"app": "stable"}, nil,
		corev1.ServicePort{Name: "http", Port: 80, TargetPort: intstr.FromInt(8080), Protocol: corev1.ProtocolTCP})
	endpointTestPod(t, st, "default", "stable-0", "192.0.2.30", map[string]string{"app": "stable"}, true,
		corev1.ContainerPort{Name: "http", ContainerPort: 8080})

	resp := get(t, ts.URL+"/apis/discovery.k8s.io/v1/namespaces/default/endpointslices")
	assertStatus(t, resp, http.StatusOK)
	first := decodeTyped[discoveryv1.EndpointSliceList](t, resp)
	if len(first.Items) != 1 {
		t.Fatalf("slice list = %+v", first.Items)
	}
	name := first.Items[0].Name
	uid := first.Items[0].UID

	resp = get(t, ts.URL+"/api/v1/namespaces/default/endpoints/stable")
	assertStatus(t, resp, http.StatusOK)
	endpointsFirst := decodeTyped[corev1.Endpoints](t, resp)

	// An unrelated store write changes the resourceVersion but not the
	// derived identity or content.
	if _, err := st.CreateConfigMap(&corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: "default"},
	}); err != nil {
		t.Fatalf("CreateConfigMap: %v", err)
	}

	resp = get(t, ts.URL+"/apis/discovery.k8s.io/v1/namespaces/default/endpointslices/"+name)
	assertStatus(t, resp, http.StatusOK)
	slice := decodeTyped[discoveryv1.EndpointSlice](t, resp)
	if slice.Name != name || slice.UID != uid {
		t.Fatalf("slice identity changed: %q/%q, want %q/%q", slice.Name, slice.UID, name, uid)
	}
	if slice.ResourceVersion != strconv.FormatInt(int64(st.ResourceVersion()), 10) {
		t.Fatalf("slice resourceVersion = %q, want the current store version", slice.ResourceVersion)
	}

	resp = get(t, ts.URL+"/api/v1/namespaces/default/endpoints/stable")
	assertStatus(t, resp, http.StatusOK)
	endpointsSecond := decodeTyped[corev1.Endpoints](t, resp)
	if endpointsSecond.UID != endpointsFirst.UID || endpointsSecond.Name != endpointsFirst.Name {
		t.Fatalf("endpoints identity changed: %q/%q, want %q/%q", endpointsSecond.Name, endpointsSecond.UID, endpointsFirst.Name, endpointsFirst.UID)
	}
}

func TestEndpointSliceLabelSelector(t *testing.T) {
	ts, st := newTestServer(t)
	for i, name := range []string{"alpha", "beta"} {
		endpointTestService(t, st, "default", name, "", corev1.ServiceTypeClusterIP,
			map[string]string{"app": name}, nil,
			corev1.ServicePort{Name: "http", Port: 80, TargetPort: intstr.FromInt(8080), Protocol: corev1.ProtocolTCP})
		ip := []string{"192.0.2.41", "192.0.2.42"}[i]
		endpointTestPod(t, st, "default", name+"-0", ip, map[string]string{"app": name}, true,
			corev1.ContainerPort{Name: "http", ContainerPort: 8080})
	}

	selector := url.QueryEscape("kubernetes.io/service-name=alpha")
	resp := get(t, ts.URL+"/apis/discovery.k8s.io/v1/endpointslices?labelSelector="+selector)
	assertStatus(t, resp, http.StatusOK)
	slices := decodeTyped[discoveryv1.EndpointSliceList](t, resp)
	if len(slices.Items) != 1 {
		t.Fatalf("filtered slice list = %+v, want only alpha", slices.Items)
	}
	if got := slices.Items[0].Labels[discoveryv1.LabelServiceName]; got != "alpha" {
		t.Fatalf("filtered slice service-name = %q", got)
	}

	resp = get(t, ts.URL+"/api/v1/endpoints?fieldSelector=metadata.name%3Dbeta")
	assertStatus(t, resp, http.StatusOK)
	endpoints := decodeTyped[corev1.EndpointsList](t, resp)
	if len(endpoints.Items) != 1 || endpoints.Items[0].Name != "beta" {
		t.Fatalf("field-selected endpoints = %+v", endpoints.Items)
	}
}

func TestEndpointsViewsRejectWrites(t *testing.T) {
	ts, _ := newTestServer(t)
	cases := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/v1/namespaces/default/endpoints"},
		{http.MethodPut, "/api/v1/namespaces/default/endpoints/web"},
		{http.MethodPatch, "/api/v1/namespaces/default/endpoints/web"},
		{http.MethodDelete, "/api/v1/namespaces/default/endpoints/web"},
		{http.MethodDelete, "/api/v1/namespaces/default/endpoints"},
		{http.MethodPost, "/api/v1/endpoints"},
		{http.MethodPost, "/apis/discovery.k8s.io/v1/namespaces/default/endpointslices"},
		{http.MethodPut, "/apis/discovery.k8s.io/v1/namespaces/default/endpointslices/web-abc12"},
		{http.MethodDelete, "/apis/discovery.k8s.io/v1/namespaces/default/endpointslices"},
		{http.MethodPost, "/apis/discovery.k8s.io/v1/endpointslices"},
	}
	for _, tc := range cases {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			resp := do(t, tc.method, ts.URL+tc.path, map[string]interface{}{})
			if resp.StatusCode != http.StatusMethodNotAllowed {
				body, _ := json.Marshal(decodeBody(t, resp))
				t.Fatalf("status = %d, want 405: %s", resp.StatusCode, body)
			}
			body := decodeBody(t, resp)
			if body["kind"] != "Status" {
				t.Fatalf("body kind = %v, want Status", body["kind"])
			}
			message, _ := body["message"].(string)
			if !strings.Contains(message, "read-only view derived from Services") {
				t.Fatalf("message = %q", message)
			}
		})
	}
}

func expectNoWatchEvent(t *testing.T, events <-chan watchTestEvent, wait time.Duration) {
	t.Helper()
	select {
	case ev, ok := <-events:
		if !ok {
			t.Fatal("watch stream closed")
		}
		t.Fatalf("unexpected watch event %s: %v", ev.Type, ev.Object["metadata"])
	case <-time.After(wait):
	}
}

func watchObjectName(ev watchTestEvent) string {
	meta, _ := ev.Object["metadata"].(map[string]interface{})
	name, _ := meta["name"].(string)
	return name
}

func TestEndpointsWatchUsesContentNotResourceVersion(t *testing.T) {
	ts, st := newTestServer(t)
	endpointTestService(t, st, "default", "web", "", corev1.ServiceTypeClusterIP,
		map[string]string{"app": "web"}, nil,
		corev1.ServicePort{Name: "http", Port: 80, TargetPort: intstr.FromInt(8080), Protocol: corev1.ProtocolTCP})
	endpointTestPod(t, st, "default", "web-0", "192.0.2.10", map[string]string{"app": "web"}, true,
		corev1.ContainerPort{Name: "http", ContainerPort: 8080})
	endpointTestPod(t, st, "default", "web-1", "192.0.2.11", map[string]string{"app": "web"}, false,
		corev1.ContainerPort{Name: "http", ContainerPort: 8080})

	endpointEvents := startWatch(t, ts.URL+"/api/v1/namespaces/default/endpoints?watch=true", "")
	sliceEvents := startWatch(t, ts.URL+"/apis/discovery.k8s.io/v1/namespaces/default/endpointslices?watch=true", "")
	time.Sleep(200 * time.Millisecond)

	// An unrelated change wakes serveWatch but must not produce an event.
	if _, err := st.CreateConfigMap(&corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: "default"},
	}); err != nil {
		t.Fatalf("CreateConfigMap: %v", err)
	}
	expectNoWatchEvent(t, endpointEvents, 300*time.Millisecond)
	expectNoWatchEvent(t, sliceEvents, 300*time.Millisecond)

	markPodReady(t, st, "default", "web-1")
	if ev := nextWatchEvent(t, endpointEvents); ev.Type != "MODIFIED" || watchObjectName(ev) != "web" {
		t.Fatalf("endpoints event = %s %v, want MODIFIED web", ev.Type, watchObjectName(ev))
	}
	if ev := nextWatchEvent(t, sliceEvents); ev.Type != "MODIFIED" || !strings.HasPrefix(watchObjectName(ev), "web-") {
		t.Fatalf("slice event = %s %v, want MODIFIED web-*", ev.Type, watchObjectName(ev))
	}

	// Delete a pod that is not the newest store object: a watch keyed on the
	// maximum member resourceVersion would miss this change.
	first, err := st.GetPod("default", "web-0")
	if err != nil {
		t.Fatal(err)
	}
	second, err := st.GetPod("default", "web-1")
	if err != nil {
		t.Fatal(err)
	}
	firstRV, _ := strconv.Atoi(first.ResourceVersion)
	secondRV, _ := strconv.Atoi(second.ResourceVersion)
	victim := "web-0"
	if firstRV > secondRV {
		victim = "web-1"
	}
	if err := st.DeletePod("default", victim); err != nil {
		t.Fatalf("DeletePod: %v", err)
	}
	if ev := nextWatchEvent(t, endpointEvents); ev.Type != "MODIFIED" || watchObjectName(ev) != "web" {
		t.Fatalf("endpoints delete event = %s %v, want MODIFIED web", ev.Type, watchObjectName(ev))
	}
	if ev := nextWatchEvent(t, sliceEvents); ev.Type != "MODIFIED" || !strings.HasPrefix(watchObjectName(ev), "web-") {
		t.Fatalf("slice delete event = %s %v, want MODIFIED web-*", ev.Type, watchObjectName(ev))
	}

	if err := st.DeleteService("default", "web"); err != nil {
		t.Fatalf("DeleteService: %v", err)
	}
	if ev := nextWatchEvent(t, endpointEvents); ev.Type != "DELETED" || watchObjectName(ev) != "web" {
		t.Fatalf("endpoints delete event = %s %v, want DELETED web", ev.Type, watchObjectName(ev))
	}
	if ev := nextWatchEvent(t, sliceEvents); ev.Type != "DELETED" || !strings.HasPrefix(watchObjectName(ev), "web-") {
		t.Fatalf("slice delete event = %s %v, want DELETED web-*", ev.Type, watchObjectName(ev))
	}
}
