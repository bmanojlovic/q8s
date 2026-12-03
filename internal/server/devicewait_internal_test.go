package server

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"q8s/internal/store"
)

const (
	deviceTestResource = "example.com/ttyUSB0"
	deviceTestPath     = "/dev/ttyUSB0"
)

func deviceServer(t *testing.T) (*store.Store, *Server) {
	t.Helper()
	st, srv := newReplicaTestServer(t)
	srv.config.Devices = map[string]string{deviceTestResource: deviceTestPath}
	return st, srv
}

func deviceTestPod(name, quantity string) *corev1.Pod {
	list := corev1.ResourceList{}
	if quantity != "" {
		list[corev1.ResourceName(deviceTestResource)] = resource.MustParse(quantity)
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name:      "app",
			Image:     "demo-app:1",
			Resources: corev1.ResourceRequirements{Limits: list},
		}}},
	}
}

func assertDeviceWait(t *testing.T, pod *corev1.Pod, resourceName string) {
	t.Helper()
	if pod.Status.Phase != corev1.PodPending {
		t.Fatalf("pod %s phase = %q, want Pending", pod.Name, pod.Status.Phase)
	}
	name, ok := deviceWaitFromPod(pod)
	if !ok {
		t.Fatalf("pod %s carries no device wait marker: %+v", pod.Name, pod.Status.Conditions)
	}
	if string(name) != resourceName {
		t.Fatalf("pod %s waits for %q, want %q", pod.Name, name, resourceName)
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodScheduled {
			if c.Reason != "Unschedulable" {
				t.Fatalf("PodScheduled reason = %q, want Unschedulable", c.Reason)
			}
			if c.Message != "0/1 nodes are available: 1 Insufficient "+resourceName+"." {
				t.Fatalf("PodScheduled message = %q", c.Message)
			}
		}
	}
}

func TestNodeAdvertisesConfiguredDevices(t *testing.T) {
	_, srv := deviceServer(t)
	node := srv.nodeObject()
	for _, list := range []corev1.ResourceList{node.Status.Capacity, node.Status.Allocatable} {
		quantity, ok := list[corev1.ResourceName(deviceTestResource)]
		if !ok {
			t.Fatalf("node status is missing %s: %v", deviceTestResource, list)
		}
		if quantity.CmpInt64(1) != 0 {
			t.Fatalf("%s quantity = %s, want 1", deviceTestResource, quantity.String())
		}
	}
}

func TestUnknownDeviceLeavesPodUnschedulable(t *testing.T) {
	st, srv := deviceServer(t)
	var starts []string
	srv.startUnitHook = func(name string) { starts = append(starts, name) }

	pod := deviceTestPod("radio", "1")
	pod.Spec.Containers[0].Resources.Limits = corev1.ResourceList{
		corev1.ResourceName("example.com/unknown"): resource.MustParse("1"),
	}
	postPodDirect(t, srv, pod)

	if fileExists(t, filepath.Join(srv.config.QuadletDir, "default_radio.container")) {
		t.Fatal("a pod requesting an unknown device was rendered")
	}
	stored, err := st.GetPod("default", "radio")
	if err != nil {
		t.Fatalf("GetPod: %v", err)
	}
	assertDeviceWait(t, stored, "example.com/unknown")
	if len(starts) != 0 {
		t.Fatalf("a pod requesting an unknown device was started: %v", starts)
	}
}

func TestOverQuantityDeviceLeavesPodUnschedulable(t *testing.T) {
	st, srv := deviceServer(t)
	postPodDirect(t, srv, deviceTestPod("radio", "2"))

	if fileExists(t, filepath.Join(srv.config.QuadletDir, "default_radio.container")) {
		t.Fatal("a pod requesting two devices was rendered")
	}
	stored, err := st.GetPod("default", "radio")
	if err != nil {
		t.Fatalf("GetPod: %v", err)
	}
	assertDeviceWait(t, stored, deviceTestResource)
}

func TestSecondConsumerWaitsUntilFirstPodIsDeleted(t *testing.T) {
	st, srv := deviceServer(t)
	var starts []string
	srv.startUnitHook = func(name string) { starts = append(starts, name) }

	postPodDirect(t, srv, deviceTestPod("first", "1"))
	firstPath := filepath.Join(srv.config.QuadletDir, "default_first.container")
	if !fileExists(t, firstPath) {
		t.Fatal("the first pod was not rendered")
	}
	content, err := os.ReadFile(firstPath)
	if err != nil {
		t.Fatalf("read first unit: %v", err)
	}
	if !strings.Contains(string(content), "AddDevice="+deviceTestPath+"\n") {
		t.Fatalf("first unit has no AddDevice:\n%s", content)
	}
	if want := []string{"default_first.service"}; !reflect.DeepEqual(starts, want) {
		t.Fatalf("starts = %v, want %v", starts, want)
	}

	postPodDirect(t, srv, deviceTestPod("second", "1"))
	secondPath := filepath.Join(srv.config.QuadletDir, "default_second.container")
	if fileExists(t, secondPath) {
		t.Fatal("the second consumer was rendered while the first pod held the device")
	}
	assertDeviceWait(t, cwGetPod(t, st, "default", "second"), deviceTestResource)
	if want := []string{"default_first.service"}; !reflect.DeepEqual(starts, want) {
		t.Fatalf("starts = %v, want %v", starts, want)
	}

	if err := st.DeletePod("default", "first"); err != nil {
		t.Fatalf("DeletePod first: %v", err)
	}
	srv.StartPodsWaitingForClaims()

	if !fileExists(t, secondPath) {
		t.Fatal("the second consumer was not rendered after the first pod was deleted")
	}
	content, err = os.ReadFile(secondPath)
	if err != nil {
		t.Fatalf("read second unit: %v", err)
	}
	if !strings.Contains(string(content), "AddDevice="+deviceTestPath+"\n") {
		t.Fatalf("second unit has no AddDevice:\n%s", content)
	}
	second := cwGetPod(t, st, "default", "second")
	if podWaitingForDevice(second) {
		t.Fatalf("second pod kept its device wait marker: %+v", second.Status.Conditions)
	}
	if want := []string{"default_first.service", "default_second.service"}; !reflect.DeepEqual(starts, want) {
		t.Fatalf("starts = %v, want %v", starts, want)
	}

	// A later pass must not restart the now-rendered pod.
	srv.StartPodsWaitingForClaims()
	if !reflect.DeepEqual(starts, []string{"default_first.service", "default_second.service"}) {
		t.Fatalf("a second wait pass started units again: %v", starts)
	}
}

func TestDeploymentReplicaRequestsOneDevice(t *testing.T) {
	st, srv := deviceServer(t)
	var starts []string
	srv.startUnitHook = func(name string) { starts = append(starts, name) }
	replicas := int32(2)
	dep, err := st.CreateDeployment(&appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "radio", Namespace: "default"},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "radio"}},
				Spec:       deviceTestPod("unused", "1").Spec,
			},
		},
	})
	if err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}
	srv.generateDeploymentQuadlets(dep)

	firstPath := filepath.Join(srv.config.QuadletDir, "default_radio-0.container")
	if !fileExists(t, firstPath) {
		t.Fatal("replica 0 was not rendered")
	}
	content, err := os.ReadFile(firstPath)
	if err != nil {
		t.Fatalf("read replica 0 unit: %v", err)
	}
	if !strings.Contains(string(content), "AddDevice="+deviceTestPath+"\n") {
		t.Fatalf("replica 0 has no AddDevice:\n%s", content)
	}
	secondPath := filepath.Join(srv.config.QuadletDir, "default_radio-1.container")
	if fileExists(t, secondPath) {
		t.Fatal("replica 1 was rendered while replica 0 held the device")
	}
	assertDeviceWait(t, cwGetPod(t, st, "default", "radio-1"), deviceTestResource)
	if want := []string{"default_radio-0.service"}; !reflect.DeepEqual(starts, want) {
		t.Fatalf("starts = %v, want %v", starts, want)
	}
}

func TestStatusSyncPreservesDeviceWaitMarker(t *testing.T) {
	st, srv := deviceServer(t)
	// Fill the device first so the second pod waits.
	postPodDirect(t, srv, deviceTestPod("other", "1"))
	postPodDirect(t, srv, deviceTestPod("radio", "1"))

	st.UpdatePodPhase("default", "radio", corev1.PodPending, "")
	pod := cwGetPod(t, st, "default", "radio")
	name, ok := deviceWaitFromPod(pod)
	if !ok || string(name) != deviceTestResource {
		t.Fatalf("status sync overwrote the device wait marker: %+v", pod.Status.Conditions)
	}
}
