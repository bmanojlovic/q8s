package server

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"q8s/internal/cronruns"
	"q8s/internal/store"
)

func decodeCreatedPod(t *testing.T, resp *http.Response) *corev1.Pod {
	t.Helper()
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create pod: status %d", resp.StatusCode)
	}
	var pod corev1.Pod
	if err := json.NewDecoder(resp.Body).Decode(&pod); err != nil {
		t.Fatalf("decode created pod: %v", err)
	}
	return &pod
}

func TestPodCarriesNodeNameAndHostIP(t *testing.T) {
	st := store.New()
	_, ts, fake := newNetTestServer(t, st, t.TempDir(), t.TempDir())
	fake.subnets["q8s-default"] = "192.0.2.0/24"

	pod := decodeCreatedPod(t, netTestRequest(t, http.MethodPost, ts.URL+"/api/v1/namespaces/default/pods",
		podIPTestBody("default", "demo-app", false, podIPTestContainer("app"))))
	if pod.Spec.NodeName != nodeName() {
		t.Fatalf("created nodeName = %q, want %q", pod.Spec.NodeName, nodeName())
	}
	if pod.Status.PodIP == "" {
		t.Fatal("created pod has no podIP")
	}
	if pod.Status.HostIP != getInternalIP() {
		t.Fatalf("created hostIP = %q, want %q", pod.Status.HostIP, getInternalIP())
	}
	if len(pod.Status.HostIPs) != 1 || pod.Status.HostIPs[0].IP != getInternalIP() {
		t.Fatalf("created hostIPs = %+v, want one entry %q", pod.Status.HostIPs, getInternalIP())
	}

	resp := netTestRequest(t, http.MethodGet, ts.URL+"/api/v1/namespaces/default/pods", nil)
	defer resp.Body.Close()
	var list corev1.PodList
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatalf("decode pod list: %v", err)
	}
	if len(list.Items) != 1 || list.Items[0].Spec.NodeName != nodeName() || list.Items[0].Status.HostIP != getInternalIP() {
		t.Fatalf("pod list binding = %+v", list.Items)
	}
}

func TestHostNetworkPodHostIPEqualsPodIP(t *testing.T) {
	st := store.New()
	_, ts, _ := newNetTestServer(t, st, t.TempDir(), t.TempDir())

	pod := decodeCreatedPod(t, netTestRequest(t, http.MethodPost, ts.URL+"/api/v1/namespaces/default/pods",
		podIPTestBody("default", "host-web", true, podIPTestContainer("app"))))
	if pod.Spec.NodeName != nodeName() {
		t.Fatalf("nodeName = %q, want %q", pod.Spec.NodeName, nodeName())
	}
	if pod.Status.PodIP != getInternalIP() || pod.Status.HostIP != getInternalIP() {
		t.Fatalf("hostNetwork podIP/hostIP = %q / %q, want %q", pod.Status.PodIP, pod.Status.HostIP, getInternalIP())
	}
}

func TestUnschedulableDevicePodHasNoNodeBinding(t *testing.T) {
	st := store.New()
	_, ts, fake := newNetTestServer(t, st, t.TempDir(), t.TempDir())
	fake.subnets["q8s-default"] = "192.0.2.0/24"

	pod := podIPTestBody("default", "radio", false, podIPTestContainer("app"))
	pod.Spec.Containers[0].Resources = corev1.ResourceRequirements{
		Limits: corev1.ResourceList{corev1.ResourceName("example.com/device"): resource.MustParse("1")},
	}
	resp := netTestRequest(t, http.MethodPost, ts.URL+"/api/v1/namespaces/default/pods", pod)
	var created corev1.Pod
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		resp.Body.Close()
		t.Fatalf("decode created pod: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create pod: status %d", resp.StatusCode)
	}
	if created.Spec.NodeName != "" || created.Status.HostIP != "" {
		t.Fatalf("create response kept a node binding: nodeName=%q hostIP=%q", created.Spec.NodeName, created.Status.HostIP)
	}

	stored, err := st.GetPod("default", "radio")
	if err != nil {
		t.Fatalf("GetPod: %v", err)
	}
	if !podWaitingForDevice(stored) {
		t.Fatalf("pod is not waiting for its device: %+v", stored.Status.Conditions)
	}
	if stored.Spec.NodeName != "" || stored.Status.HostIP != "" || len(stored.Status.HostIPs) != 0 {
		t.Fatalf("unschedulable pod kept a node binding: nodeName=%q hostIP=%q hostIPs=%+v",
			stored.Spec.NodeName, stored.Status.HostIP, stored.Status.HostIPs)
	}
}

func TestDerivedJobAndCronRunPodsCarryNodeBinding(t *testing.T) {
	st := store.New()
	srv, _, _ := newNetTestServer(t, st, t.TempDir(), t.TempDir())

	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "default", UID: "job-uid",
			CreationTimestamp: metav1.NewTime(time.Unix(1700000000, 0).UTC())},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: podIPTestBody("default", "demo", false, podIPTestContainer("app")).Spec}},
	}
	jobPod := srv.jobPodObjectFor(job, nil)
	if jobPod.Spec.NodeName != nodeName() || jobPod.Status.HostIP != getInternalIP() {
		t.Fatalf("Job pod binding = nodeName %q hostIP %q", jobPod.Spec.NodeName, jobPod.Status.HostIP)
	}
	if len(jobPod.Status.HostIPs) != 1 || jobPod.Status.HostIPs[0].IP != getInternalIP() {
		t.Fatalf("Job pod hostIPs = %+v", jobPod.Status.HostIPs)
	}

	jobWaiting := job.DeepCopy()
	jobWaiting.Status.Conditions = []batchv1.JobCondition{{
		Type: batchv1.JobConditionType(corev1.PodScheduled), Status: corev1.ConditionFalse,
		Reason: "Unschedulable", Message: "0/1 nodes are available: 1 Insufficient example.com/device.",
	}}
	waitingPod := srv.jobPodObjectFor(jobWaiting, nil)
	if waitingPod.Spec.NodeName != "" || waitingPod.Status.HostIP != "" {
		t.Fatalf("unschedulable Job pod kept a binding: nodeName %q hostIP %q", waitingPod.Spec.NodeName, waitingPod.Status.HostIP)
	}

	cj := &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "cron", Namespace: "default", UID: "cron-uid"},
		Spec: batchv1.CronJobSpec{JobTemplate: batchv1.JobTemplateSpec{
			Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{
				Spec: podIPTestBody("default", "cron", false, podIPTestContainer("app")).Spec,
			}},
		}},
	}
	run := cronruns.Run{InvocationID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Start: time.Unix(1700000000, 0).UTC(), State: cronruns.StateRunning}
	obj := srv.cronRunObjectFor(cj, run, "cron-28333333")
	if obj.pod.Spec.NodeName != nodeName() || obj.pod.Status.HostIP != getInternalIP() {
		t.Fatalf("CronJob run pod binding = nodeName %q hostIP %q", obj.pod.Spec.NodeName, obj.pod.Status.HostIP)
	}
}

func TestPodTableNodeColumn(t *testing.T) {
	tbl := podsToTable([]*corev1.Pod{{
		ObjectMeta: metav1.ObjectMeta{Name: "demo-app"},
		Spec:       corev1.PodSpec{NodeName: "node-1", Containers: []corev1.Container{{Name: "app"}}},
	}}, "1")
	def := tbl.ColumnDefinitions[len(tbl.ColumnDefinitions)-1]
	if def.Name != "Node" || def.Priority != 1 {
		t.Fatalf("last pod column = %+v, want Node with priority 1", def)
	}
	if got := tbl.Rows[0].Cells[len(tbl.Rows[0].Cells)-1]; got != "node-1" {
		t.Fatalf("NODE cell = %v, want node-1", got)
	}
	ip := tbl.ColumnDefinitions[len(tbl.ColumnDefinitions)-2]
	if ip.Name != "IP" || ip.Priority != 1 {
		t.Fatalf("pod column before Node = %+v, want IP with priority 1", ip)
	}
	if got := tbl.Rows[0].Cells[len(tbl.Rows[0].Cells)-2]; got != "<none>" {
		t.Fatalf("IP cell without a pod IP = %v, want <none>", got)
	}
}
