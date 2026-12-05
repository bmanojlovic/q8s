package server

import (
	"net/http"
	"path/filepath"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"q8s/internal/quadlet"
	"q8s/internal/store"
)

const wantHostPortWaitMessage = "0/1 nodes are available: 1 node(s) didn't have free ports for the requested pod ports."

func hostPortWaitPod(name string, hostNetwork bool, ports ...corev1.ContainerPort) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: corev1.PodSpec{
			HostNetwork: hostNetwork,
			Containers: []corev1.Container{{
				Name:  "app",
				Image: "demo-app:1",
				Ports: ports,
			}},
		},
	}
}

func hostPortWaitDeploymentBody(name string, replicas int) map[string]interface{} {
	return map[string]interface{}{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   map[string]interface{}{"name": name, "namespace": "default"},
		"spec": map[string]interface{}{
			"replicas": replicas,
			"selector": map[string]interface{}{"matchLabels": map[string]interface{}{"app": name}},
			"template": map[string]interface{}{
				"metadata": map[string]interface{}{"labels": map[string]interface{}{"app": name}},
				"spec": map[string]interface{}{
					"hostNetwork": true,
					"containers": []interface{}{map[string]interface{}{
						"name":  "app",
						"image": "demo-app:1",
						"ports": []interface{}{map[string]interface{}{"containerPort": 8080}},
					}},
				},
			},
		},
	}
}

func assertHostPortWait(t *testing.T, pod *corev1.Pod) {
	t.Helper()
	if pod.Status.Phase != corev1.PodPending {
		t.Fatalf("pod %s phase = %q, want Pending", pod.Name, pod.Status.Phase)
	}
	if !podWaitingForHostPort(pod) {
		t.Fatalf("pod %s carries no host port wait marker: %+v", pod.Name, pod.Status.Conditions)
	}
	found := false
	for _, c := range pod.Status.Conditions {
		if c.Type != corev1.PodScheduled {
			continue
		}
		found = true
		if c.Status != corev1.ConditionFalse {
			t.Fatalf("pod %s PodScheduled status = %q, want False", pod.Name, c.Status)
		}
		if c.Reason != "Unschedulable" {
			t.Fatalf("pod %s PodScheduled reason = %q, want Unschedulable", pod.Name, c.Reason)
		}
		if c.Message != wantHostPortWaitMessage {
			t.Fatalf("pod %s PodScheduled message = %q, want %q", pod.Name, c.Message, wantHostPortWaitMessage)
		}
	}
	if !found {
		t.Fatalf("pod %s has no PodScheduled condition: %+v", pod.Name, pod.Status.Conditions)
	}
}

func assertNoHostPortWait(t *testing.T, pod *corev1.Pod) {
	t.Helper()
	if podWaitingForHostPort(pod) {
		t.Fatalf("pod %s unexpectedly waits for a host port: %+v", pod.Name, pod.Status.Conditions)
	}
}

func assertPodScheduledTrue(t *testing.T, pod *corev1.Pod) {
	t.Helper()
	for _, c := range pod.Status.Conditions {
		if c.Type != corev1.PodScheduled {
			continue
		}
		if c.Status != corev1.ConditionTrue {
			t.Fatalf("pod %s PodScheduled status = %q, want True", pod.Name, c.Status)
		}
		return
	}
	t.Fatalf("pod %s has no PodScheduled condition: %+v", pod.Name, pod.Status.Conditions)
}

func TestPodHostPortClaims(t *testing.T) {
	spec := &corev1.PodSpec{
		HostNetwork: true,
		InitContainers: []corev1.Container{{Ports: []corev1.ContainerPort{
			{ContainerPort: 9090},
		}}},
		Containers: []corev1.Container{{Ports: []corev1.ContainerPort{
			{ContainerPort: 8080},
			{ContainerPort: 8081, HostPort: 18081, HostIP: "192.0.2.10", Protocol: corev1.ProtocolUDP},
			{ContainerPort: 8082, Protocol: corev1.ProtocolUDP},
		}}},
	}
	want := []hostPortClaim{
		{Port: 9090, Proto: "TCP", Kind: "containerPort"},
		{Port: 8080, Proto: "TCP", Kind: "containerPort"},
		{Port: 18081, Addr: "192.0.2.10", Proto: "UDP", Kind: "hostPort"},
		{Port: 8082, Proto: "UDP", Kind: "containerPort"},
	}
	if got := podHostPortClaims(spec); !reflect.DeepEqual(got, want) {
		t.Fatalf("podHostPortClaims = %+v, want %+v", got, want)
	}

	plain := &corev1.PodSpec{Containers: []corev1.Container{{Ports: []corev1.ContainerPort{
		{ContainerPort: 8080},
	}}}}
	if got := podHostPortClaims(plain); len(got) != 0 {
		t.Fatalf("a non-hostNetwork containerPort produced claims: %+v", got)
	}
}

func TestPodWaitingForHostPortRecognisesOnlyItsMessage(t *testing.T) {
	condition := func(status corev1.ConditionStatus, reason, message string) corev1.PodCondition {
		return corev1.PodCondition{Type: corev1.PodScheduled, Status: status, Reason: reason, Message: message}
	}
	cases := []struct {
		name string
		cond corev1.PodCondition
		want bool
	}{
		{name: "host port wait", cond: condition(corev1.ConditionFalse, "Unschedulable", wantHostPortWaitMessage), want: true},
		{name: "device wait", cond: condition(corev1.ConditionFalse, "Unschedulable", deviceWaitMessage(deviceTestResource))},
		{name: "foreign unschedulable", cond: condition(corev1.ConditionFalse, "Unschedulable", "0/1 nodes are available: 1 node(s) had untolerated taint.")},
		{name: "wrong status", cond: condition(corev1.ConditionTrue, "Unschedulable", wantHostPortWaitMessage)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pod := &corev1.Pod{Status: corev1.PodStatus{Conditions: []corev1.PodCondition{tc.cond}}}
			if got := podWaitingForHostPort(pod); got != tc.want {
				t.Fatalf("podWaitingForHostPort = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestHostPortWaitUntilPortIsFree(t *testing.T) {
	cases := []struct {
		name        string
		hostNetwork bool
		ports       []corev1.ContainerPort
	}{
		{
			name:        "hostNetwork containerPort",
			hostNetwork: true,
			ports:       []corev1.ContainerPort{{ContainerPort: 8080}},
		},
		{
			name:  "explicit hostPort",
			ports: []corev1.ContainerPort{{ContainerPort: 8080, HostPort: 8080}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, srv := newReplicaTestServer(t)
			var starts []string
			srv.startUnitHook = func(name string) { starts = append(starts, name) }

			postPodDirect(t, srv, hostPortWaitPod("first", tc.hostNetwork, tc.ports...))
			firstPath := filepath.Join(srv.config.QuadletDir, "default_first.container")
			if !fileExists(t, firstPath) {
				t.Fatal("the first pod was not rendered")
			}
			if want := []string{"default_first.service"}; !reflect.DeepEqual(starts, want) {
				t.Fatalf("starts = %v, want %v", starts, want)
			}

			postPodDirect(t, srv, hostPortWaitPod("second", tc.hostNetwork, tc.ports...))
			secondPath := filepath.Join(srv.config.QuadletDir, "default_second.container")
			if fileExists(t, secondPath) {
				t.Fatal("the second pod was rendered while the first held the port")
			}
			assertHostPortWait(t, cwGetPod(t, st, "default", "second"))
			if want := []string{"default_first.service"}; !reflect.DeepEqual(starts, want) {
				t.Fatalf("starts = %v, want %v", starts, want)
			}

			if err := st.DeletePod("default", "first"); err != nil {
				t.Fatalf("DeletePod first: %v", err)
			}
			srv.StartPodsWaitingForClaims()
			if !fileExists(t, secondPath) {
				t.Fatal("the second pod was not rendered after the first was deleted")
			}
			second := cwGetPod(t, st, "default", "second")
			assertNoHostPortWait(t, second)
			assertPodScheduledTrue(t, second)
			if want := []string{"default_first.service", "default_second.service"}; !reflect.DeepEqual(starts, want) {
				t.Fatalf("starts = %v, want %v", starts, want)
			}

			// A later pass must not restart the now-rendered pod.
			srv.StartPodsWaitingForClaims()
			if want := []string{"default_first.service", "default_second.service"}; !reflect.DeepEqual(starts, want) {
				t.Fatalf("a second wait pass started units again: %v", starts)
			}
		})
	}
}

func TestHostPortNoConflictAcrossProtocolOrAddress(t *testing.T) {
	cases := []struct {
		name   string
		first  corev1.ContainerPort
		second corev1.ContainerPort
	}{
		{
			name:   "different protocol",
			first:  corev1.ContainerPort{ContainerPort: 8080, HostPort: 8080, Protocol: corev1.ProtocolTCP},
			second: corev1.ContainerPort{ContainerPort: 8080, HostPort: 8080, Protocol: corev1.ProtocolUDP},
		},
		{
			name:   "different hostIP",
			first:  corev1.ContainerPort{ContainerPort: 8080, HostPort: 8080, HostIP: "192.0.2.10", Protocol: corev1.ProtocolTCP},
			second: corev1.ContainerPort{ContainerPort: 8080, HostPort: 8080, HostIP: "192.0.2.11", Protocol: corev1.ProtocolTCP},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, srv := newReplicaTestServer(t)
			postPodDirect(t, srv, hostPortWaitPod("first", false, tc.first))
			postPodDirect(t, srv, hostPortWaitPod("second", false, tc.second))
			if !fileExists(t, filepath.Join(srv.config.QuadletDir, "default_second.container")) {
				t.Fatal("the second pod was not rendered although its claim does not overlap")
			}
			assertNoHostPortWait(t, cwGetPod(t, st, "default", "second"))
		})
	}
}

func TestFinishedPodDoesNotHoldHostPort(t *testing.T) {
	for _, phase := range []corev1.PodPhase{corev1.PodSucceeded, corev1.PodFailed} {
		t.Run(string(phase), func(t *testing.T) {
			st, srv := newReplicaTestServer(t)
			port := corev1.ContainerPort{ContainerPort: 8080, HostPort: 8080}
			postPodDirect(t, srv, hostPortWaitPod("finished", false, port))
			st.UpdatePodPhase("default", "finished", phase, "")

			postPodDirect(t, srv, hostPortWaitPod("next", false, port))
			if !fileExists(t, filepath.Join(srv.config.QuadletDir, "default_next.container")) {
				t.Fatalf("a %s pod kept the next pod from starting", phase)
			}
			assertNoHostPortWait(t, cwGetPod(t, st, "default", "next"))
		})
	}
}

func TestDeviceWaitingPodDoesNotHoldHostPort(t *testing.T) {
	st, srv := newReplicaTestServer(t)
	srv.config.Devices = map[string]string{deviceTestResource: deviceTestPath}
	port := corev1.ContainerPort{ContainerPort: 8080, HostPort: 8080}

	blocker := hostPortWaitPod("blocker", false, port)
	blocker.Spec.Containers[0].Resources.Limits = corev1.ResourceList{
		corev1.ResourceName("example.com/unknown"): resource.MustParse("1"),
	}
	postPodDirect(t, srv, blocker)
	blockerStored := cwGetPod(t, st, "default", "blocker")
	if !podWaitingForDevice(blockerStored) {
		t.Fatalf("blocker does not carry the device wait marker: %+v", blockerStored.Status.Conditions)
	}

	postPodDirect(t, srv, hostPortWaitPod("next", false, port))
	if !fileExists(t, filepath.Join(srv.config.QuadletDir, "default_next.container")) {
		t.Fatal("a device-waiting pod kept the next pod from starting")
	}
	assertNoHostPortWait(t, cwGetPod(t, st, "default", "next"))
}

func TestHostPortPodDoesNotConflictWithItself(t *testing.T) {
	st, srv := newReplicaTestServer(t)
	postPodDirect(t, srv, hostPortWaitPod("web", false, corev1.ContainerPort{ContainerPort: 8080, HostPort: 8080}))

	stored := cwGetPod(t, st, "default", "web")
	if !srv.deployPodQuadlet(stored, false) {
		t.Fatal("re-rendering the pod under its own name failed")
	}
	assertNoHostPortWait(t, cwGetPod(t, st, "default", "web"))
}

func TestHostNetworkDeploymentsWithZeroReplicasCoexist(t *testing.T) {
	st := store.New()
	_, ts, _ := newNetTestServer(t, st, t.TempDir(), t.TempDir())
	url := ts.URL + "/apis/apps/v1/namespaces/default/deployments"

	for _, name := range []string{"llm-a", "llm-b"} {
		hostPortRequireStatus(t, netTestRequest(t, http.MethodPost, url, hostPortWaitDeploymentBody(name, 0)), http.StatusCreated)
	}

	for _, name := range []string{"llm-a", "llm-b"} {
		patch := map[string]interface{}{"spec": map[string]interface{}{"replicas": 1}}
		hostPortRequireStatus(t, netTestRequest(t, http.MethodPatch, url+"/"+name, patch), http.StatusOK)
	}

	var waiting []string
	for _, pod := range st.AllPods() {
		if podWaitingForHostPort(pod) {
			waiting = append(waiting, pod.Name)
			assertHostPortWait(t, pod)
		}
	}
	if len(waiting) != 1 {
		t.Fatalf("pods waiting for the host port = %v, want exactly one", waiting)
	}
}

func TestDeploymentSiblingReplicasCompeteForHostPort(t *testing.T) {
	st := store.New()
	_, ts, _ := newNetTestServer(t, st, t.TempDir(), t.TempDir())
	url := ts.URL + "/apis/apps/v1/namespaces/default/deployments"
	hostPortRequireStatus(t, netTestRequest(t, http.MethodPost, url, hostPortWaitDeploymentBody("llm", 2)), http.StatusCreated)

	waiting, running := 0, 0
	for _, pod := range st.AllPods() {
		if podWaitingForHostPort(pod) {
			waiting++
			assertHostPortWait(t, pod)
			continue
		}
		running++
		assertNoHostPortWait(t, pod)
	}
	if waiting != 1 || running != 1 {
		t.Fatalf("replicas waiting/running = %d/%d, want 1/1", waiting, running)
	}
}

func TestWriteTimeIgnoresHostNetworkContainerPortClaims(t *testing.T) {
	st := store.New()
	_, ts, _ := newNetTestServer(t, st, t.TempDir(), t.TempDir())
	url := ts.URL + "/apis/apps/v1/namespaces/default/deployments"

	hostPortRequireStatus(t, netTestRequest(t, http.MethodPost, url, hostPortWaitDeploymentBody("llm-a", 0)), http.StatusCreated)

	socket := hostPortPodBody("default", "traefik", map[string]string{
		quadlet.AnnotationSocketActivation: "web=8080",
	}, nil)
	hostPortRequireStatus(t, netTestRequest(t, http.MethodPost, ts.URL+"/api/v1/namespaces/default/pods", socket), http.StatusCreated)
}

func TestStatusSyncPreservesHostPortWaitMarker(t *testing.T) {
	st, srv := newReplicaTestServer(t)
	port := corev1.ContainerPort{ContainerPort: 8080, HostPort: 8080}
	postPodDirect(t, srv, hostPortWaitPod("first", false, port))
	postPodDirect(t, srv, hostPortWaitPod("second", false, port))

	st.UpdatePodPhase("default", "second", corev1.PodPending, "")
	assertHostPortWait(t, cwGetPod(t, st, "default", "second"))
}
