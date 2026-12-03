package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"q8s/internal/names"
	"q8s/internal/quadlet"
	"q8s/internal/store"
)

func podIPTestBody(ns, name string, hostNetwork bool, containers ...corev1.Container) *corev1.Pod {
	return &corev1.Pod{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: corev1.PodSpec{
			HostNetwork: hostNetwork,
			Containers:  containers,
		},
	}
}

func podIPTestContainer(name string) corev1.Container {
	return corev1.Container{Name: name, Image: "example.com/demo-app:1"}
}

func podIPTestPost(t *testing.T, ts *httptest.Server, pod *corev1.Pod) *corev1.Pod {
	t.Helper()
	resp := netTestRequest(t, http.MethodPost, ts.URL+"/api/v1/namespaces/"+pod.Namespace+"/pods", pod)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create pod %s/%s: status %d", pod.Namespace, pod.Name, resp.StatusCode)
	}
	var created corev1.Pod
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		t.Fatalf("decode created pod: %v", err)
	}
	return &created
}

func TestPodGetsFixedIPAtCreate(t *testing.T) {
	st := store.New()
	quadletDir := t.TempDir()
	srv, ts, fake := newNetTestServer(t, st, quadletDir, t.TempDir())
	fake.subnets["q8s-default"] = "192.0.2.0/24"

	first := podIPTestPost(t, ts, podIPTestBody("default", "one", false, podIPTestContainer("one")))
	if first.Status.PodIP != "192.0.2.253" || len(first.Status.PodIPs) != 1 || first.Status.PodIPs[0].IP != "192.0.2.253" {
		t.Fatalf("created podIP = %q / %+v, want 192.0.2.253", first.Status.PodIP, first.Status.PodIPs)
	}
	content := netTestReadFile(t, filepath.Join(quadletDir, names.Host(names.KindPodContainerFile, "default", "one", "")))
	if !netTestContainsLine(content, "Network=q8s-default.network:ip=192.0.2.253") {
		t.Fatalf("single-container pod missing its fixed Network= line:\n%s", content)
	}

	second := podIPTestPost(t, ts, podIPTestBody("default", "two", false, podIPTestContainer("two")))
	if second.Status.PodIP != "192.0.2.252" {
		t.Fatalf("second podIP = %q, want 192.0.2.252", second.Status.PodIP)
	}
	if second.Status.PodIP == first.Status.PodIP {
		t.Fatal("two pods got the same address")
	}

	// The observation never replaces an allocated address.
	st.UpdatePodIP("default", "one", "10.89.0.9")
	got, err := st.GetPod("default", "one")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.PodIP != "192.0.2.253" {
		t.Fatalf("observation replaced the fixed podIP with %q", got.Status.PodIP)
	}

	// networkAttachments is the rendering seam: an allocated pod pins its own
	// network, a pod without an address keeps today's plain nil list.
	plain := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "plain", Namespace: "default"}}
	if got := srv.networkAttachments(plain); got != nil {
		t.Fatalf("pod without an address: %v, want nil", got)
	}
	attachments := srv.networkAttachments(got)
	if len(attachments) != 1 || attachments[0].Namespace != "default" || attachments[0].IP != "192.0.2.253" {
		t.Fatalf("attachments = %+v, want default/192.0.2.253", attachments)
	}
}

func TestPodShapeRendersFixedIPOnPodUnit(t *testing.T) {
	st := store.New()
	quadletDir := t.TempDir()
	_, ts, fake := newNetTestServer(t, st, quadletDir, t.TempDir())
	fake.subnets["q8s-default"] = "192.0.2.0/24"

	created := podIPTestPost(t, ts, podIPTestBody("default", "multi", false,
		podIPTestContainer("app"), podIPTestContainer("helper")))
	if created.Status.PodIP != "192.0.2.253" {
		t.Fatalf("podIP = %q, want 192.0.2.253", created.Status.PodIP)
	}
	podFile := netTestReadFile(t, filepath.Join(quadletDir, names.Host(names.KindPodFile, "default", "multi")))
	if !netTestContainsLine(podFile, "Network=q8s-default.network:ip=192.0.2.253") {
		t.Fatalf("pod-shape unit missing its fixed Network= line:\n%s", podFile)
	}
	appFile := netTestReadFile(t, filepath.Join(quadletDir, names.Host(names.KindPodContainerFile, "default", "multi", "app")))
	if netTestContains(appFile, "Network=") {
		t.Fatalf("pod member must not carry a Network= line:\n%s", appFile)
	}
}

func TestFullNamespaceSubnetKeepsPodPending(t *testing.T) {
	st := store.New()
	quadletDir := t.TempDir()
	_, ts, fake := newNetTestServer(t, st, quadletDir, t.TempDir())
	// A /30 has only the gateway (.1) and Traefik's pinned last usable (.2):
	// no address is left for a pod.
	fake.subnets["q8s-default"] = "192.0.2.0/30"

	created := podIPTestPost(t, ts, podIPTestBody("default", "full", false, podIPTestContainer("full")))
	if created.Status.PodIP != "" {
		t.Fatalf("pod on a full subnet got address %q", created.Status.PodIP)
	}
	if created.Status.Phase != corev1.PodPending {
		t.Fatalf("phase = %q, want Pending", created.Status.Phase)
	}
	found := false
	for _, cond := range created.Status.Conditions {
		if cond.Type == corev1.PodScheduled && cond.Status == corev1.ConditionFalse && cond.Reason == podIPWaitReason {
			if strings.Contains(cond.Message, "no free address in subnet 192.0.2.0/30") {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("conditions = %+v, want Unschedulable with the full-subnet message", created.Status.Conditions)
	}
	if _, err := os.Stat(filepath.Join(quadletDir, names.Host(names.KindPodContainerFile, "default", "full", ""))); !os.IsNotExist(err) {
		t.Fatalf("full-subnet pod got a unit file, err=%v", err)
	}
}

func TestHostNetworkPodIPIsNodeAddress(t *testing.T) {
	st := store.New()
	quadletDir := t.TempDir()
	_, ts, fake := newNetTestServer(t, st, quadletDir, t.TempDir())
	fake.subnets["q8s-default"] = "192.0.2.0/24"

	created := podIPTestPost(t, ts, podIPTestBody("default", "hostnet", true, podIPTestContainer("hostnet")))
	nodeIP := getInternalIP()
	if nodeIP == "" {
		t.Skip("host has no non-loopback IPv4 address")
	}
	if created.Status.PodIP != nodeIP {
		t.Fatalf("hostNetwork podIP = %q, want the node InternalIP %q", created.Status.PodIP, nodeIP)
	}
	content := netTestReadFile(t, filepath.Join(quadletDir, names.Host(names.KindPodContainerFile, "default", "hostnet", "")))
	if !netTestContainsLine(content, "Network=host") {
		t.Fatalf("hostNetwork pod lost Network=host:\n%s", content)
	}
}

func TestAllocatePodIPsPrefersRunningAddress(t *testing.T) {
	st := store.New()
	srv, _, fake := newNetTestServer(t, st, t.TempDir(), t.TempDir())
	fake.subnets["q8s-default"] = "192.0.2.0/24"

	running := podIPTestBody("default", "running", false, podIPTestContainer("running"))
	running.Status.PodIP = "192.0.2.77"
	running.Status.PodIPs = []corev1.PodIP{{IP: "192.0.2.77"}}
	if _, err := st.CreatePod(running); err != nil {
		t.Fatal(err)
	}
	reserved := podIPTestBody("default", "reserved", false, podIPTestContainer("reserved"))
	reserved.Status.PodIP = "192.0.2.254"
	reserved.Status.PodIPs = []corev1.PodIP{{IP: "192.0.2.254"}}
	if _, err := st.CreatePod(reserved); err != nil {
		t.Fatal(err)
	}
	fresh := podIPTestBody("default", "fresh", false, podIPTestContainer("fresh"))
	if _, err := st.CreatePod(fresh); err != nil {
		t.Fatal(err)
	}
	hostnet := podIPTestBody("default", "hostnet", true, podIPTestContainer("hostnet"))
	if _, err := st.CreatePod(hostnet); err != nil {
		t.Fatal(err)
	}

	srv.AllocatePodIPs()

	gotRunning, _ := st.GetPod("default", "running")
	if gotRunning.Status.PodIP != "192.0.2.77" {
		t.Fatalf("running pod moved from 192.0.2.77 to %q", gotRunning.Status.PodIP)
	}
	gotReserved, _ := st.GetPod("default", "reserved")
	gotFresh, _ := st.GetPod("default", "fresh")
	got := map[string]bool{gotReserved.Status.PodIP: true, gotFresh.Status.PodIP: true}
	if !got["192.0.2.253"] || !got["192.0.2.252"] {
		t.Fatalf("new addresses = reserved %q, fresh %q, want 192.0.2.253 and 192.0.2.252", gotReserved.Status.PodIP, gotFresh.Status.PodIP)
	}
	gotHost, _ := st.GetPod("default", "hostnet")
	if nodeIP := getInternalIP(); nodeIP != "" && gotHost.Status.PodIP != nodeIP {
		t.Fatalf("hostNetwork podIP = %q, want the node InternalIP %q", gotHost.Status.PodIP, nodeIP)
	}
}

func jobIPTestBody(ns, name string) *batchv1.Job {
	one := int32(1)
	return &batchv1.Job{
		TypeMeta:   metav1.TypeMeta{APIVersion: "batch/v1", Kind: "Job"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: batchv1.JobSpec{
			Completions: &one,
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers:    []corev1.Container{podIPTestContainer(name)},
				},
			},
		},
	}
}

func TestJobRunGetsFixedIP(t *testing.T) {
	st := store.New()
	quadletDir := t.TempDir()
	_, ts, fake := newNetTestServer(t, st, quadletDir, t.TempDir())
	fake.subnets["q8s-default"] = "192.0.2.0/24"

	// A bare pod takes the top address first, so the Job must get the next one.
	podIPTestPost(t, ts, podIPTestBody("default", "pod", false, podIPTestContainer("pod")))

	job := jobIPTestBody("default", "task")
	resp := netTestRequest(t, http.MethodPost, ts.URL+"/apis/batch/v1/namespaces/default/jobs", job)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create job: status %d", resp.StatusCode)
	}
	var created batchv1.Job
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}
	if got := created.Annotations[quadlet.AnnotationPodIP]; got != "192.0.2.252" {
		t.Fatalf("job address annotation = %q, want 192.0.2.252", got)
	}
	content := netTestReadFile(t, filepath.Join(quadletDir, names.Host(names.KindJobFile, "default", "task")))
	if !netTestContainsLine(content, "Network=q8s-default.network:ip=192.0.2.252") {
		t.Fatalf("job unit missing its fixed Network= line:\n%s", content)
	}

	podResp := netTestRequest(t, http.MethodGet, ts.URL+"/api/v1/namespaces/default/pods/task-run", nil)
	defer podResp.Body.Close()
	if podResp.StatusCode != http.StatusOK {
		t.Fatalf("get derived job pod: status %d", podResp.StatusCode)
	}
	var derived corev1.Pod
	if err := json.NewDecoder(podResp.Body).Decode(&derived); err != nil {
		t.Fatal(err)
	}
	if derived.Status.PodIP != "192.0.2.252" {
		t.Fatalf("derived job podIP = %q, want 192.0.2.252", derived.Status.PodIP)
	}
}

func TestJobOnFullSubnetStaysUnschedulable(t *testing.T) {
	st := store.New()
	quadletDir := t.TempDir()
	_, ts, fake := newNetTestServer(t, st, quadletDir, t.TempDir())
	fake.subnets["q8s-default"] = "192.0.2.0/30"

	resp := netTestRequest(t, http.MethodPost, ts.URL+"/apis/batch/v1/namespaces/default/jobs", jobIPTestBody("default", "fulljob"))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create job: status %d", resp.StatusCode)
	}
	var created batchv1.Job
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}
	if created.Annotations[quadlet.AnnotationPodIP] != "" {
		t.Fatalf("full-subnet job got address %q", created.Annotations[quadlet.AnnotationPodIP])
	}
	if !jobWaitingForIP(&created) {
		t.Fatalf("job conditions = %+v, want the full-subnet marker", created.Status.Conditions)
	}
	if _, err := os.Stat(filepath.Join(quadletDir, names.Host(names.KindJobFile, "default", "fulljob"))); !os.IsNotExist(err) {
		t.Fatalf("full-subnet job got a unit file, err=%v", err)
	}

	podResp := netTestRequest(t, http.MethodGet, ts.URL+"/api/v1/namespaces/default/pods/fulljob-run", nil)
	defer podResp.Body.Close()
	if podResp.StatusCode != http.StatusOK {
		t.Fatalf("get derived job pod: status %d", podResp.StatusCode)
	}
	var derived corev1.Pod
	if err := json.NewDecoder(podResp.Body).Decode(&derived); err != nil {
		t.Fatal(err)
	}
	if derived.Status.Phase != corev1.PodPending {
		t.Fatalf("derived job pod phase = %q, want Pending", derived.Status.Phase)
	}
	if !podWaitingForIP(&derived) {
		t.Fatalf("derived job pod conditions = %+v, want PodScheduled False", derived.Status.Conditions)
	}
}

func TestJobPodShapeRendersFixedIPOnPodUnit(t *testing.T) {
	st := store.New()
	quadletDir := t.TempDir()
	_, ts, fake := newNetTestServer(t, st, quadletDir, t.TempDir())
	fake.subnets["q8s-default"] = "192.0.2.0/24"

	job := jobIPTestBody("default", "shapejob")
	job.Spec.Template.Spec.InitContainers = []corev1.Container{{Name: "init", Image: "example.com/demo-app:1"}}
	resp := netTestRequest(t, http.MethodPost, ts.URL+"/apis/batch/v1/namespaces/default/jobs", job)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create job: status %d", resp.StatusCode)
	}
	podFile := netTestReadFile(t, filepath.Join(quadletDir, names.Host(names.KindJobPodFile, "default", "shapejob")))
	if !netTestContainsLine(podFile, "Network=q8s-default.network:ip=192.0.2.253") {
		t.Fatalf("job pod-shape unit missing its fixed Network= line:\n%s", podFile)
	}
}
