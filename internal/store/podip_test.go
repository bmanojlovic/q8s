package store_test

import (
	"errors"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"q8s/internal/quadlet"
	"q8s/internal/store"
)

func podIPTestPod(ns, name, ip string) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app", Image: "example.com/demo-app:1"}},
		},
	}
	if ip != "" {
		pod.Status.PodIP = ip
		pod.Status.PodIPs = []corev1.PodIP{{IP: ip}}
	}
	return pod
}

func TestAssignPodIPAllocatesTopDownAndSkipsReserved(t *testing.T) {
	st := store.New()
	for _, name := range []string{"one", "two", "three"} {
		if _, err := st.CreatePod(podIPTestPod("demo", name, "")); err != nil {
			t.Fatalf("CreatePod %s: %v", name, err)
		}
	}
	order := []struct {
		name string
		want string
	}{
		{"one", "192.0.2.253"},
		{"two", "192.0.2.252"},
		{"three", "192.0.2.251"},
	}
	for _, step := range order {
		name, want := step.name, step.want
		got, err := st.AssignPodIP("demo", name, "192.0.2.0/24", "")
		if err != nil {
			t.Fatalf("AssignPodIP %s: %v", name, err)
		}
		if got != want {
			t.Errorf("AssignPodIP %s = %q, want %q", name, got, want)
		}
		pod, err := st.GetPod("demo", name)
		if err != nil {
			t.Fatal(err)
		}
		if pod.Status.PodIP != want || len(pod.Status.PodIPs) != 1 || pod.Status.PodIPs[0].IP != want {
			t.Errorf("stored %s podIP = %q / %+v, want %q", name, pod.Status.PodIP, pod.Status.PodIPs, want)
		}
	}
}

func TestAssignPodIPSkipsGatewayBroadcastAndLastUsable(t *testing.T) {
	st := store.New()
	// A /29 has hosts .1 (gateway) through .6 (last usable, Traefik's pin).
	// Only .2 through .5 may be handed to pods, highest first.
	for i := 0; i < 4; i++ {
		name := []string{"a", "b", "c", "d"}[i]
		if _, err := st.CreatePod(podIPTestPod("demo", name, "")); err != nil {
			t.Fatalf("CreatePod %s: %v", name, err)
		}
	}
	want := []string{"192.0.2.5", "192.0.2.4", "192.0.2.3", "192.0.2.2"}
	for i, name := range []string{"a", "b", "c", "d"} {
		got, err := st.AssignPodIP("demo", name, "192.0.2.0/29", "")
		if err != nil {
			t.Fatalf("AssignPodIP %s: %v", name, err)
		}
		if got != want[i] {
			t.Errorf("AssignPodIP %s = %q, want %q", name, got, want[i])
		}
	}
	if _, err := st.CreatePod(podIPTestPod("demo", "e", "")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AssignPodIP("demo", "e", "192.0.2.0/29", ""); !errors.Is(err, store.ErrPodIPRangeFull) {
		t.Fatalf("AssignPodIP on a full /29 = %v, want ErrPodIPRangeFull", err)
	}
}

func TestAssignPodIPPrefersCurrentAddress(t *testing.T) {
	st := store.New()
	if _, err := st.CreatePod(podIPTestPod("demo", "app", "192.0.2.200")); err != nil {
		t.Fatal(err)
	}
	got, err := st.AssignPodIP("demo", "app", "192.0.2.0/24", "192.0.2.200")
	if err != nil {
		t.Fatal(err)
	}
	if got != "192.0.2.200" {
		t.Fatalf("AssignPodIP kept %q, want the current address 192.0.2.200", got)
	}
}

func TestAssignPodIPRejectsReservedAndUsedPreferredAddress(t *testing.T) {
	for _, preferred := range []string{"192.0.2.0", "192.0.2.1", "192.0.2.254", "192.0.2.255", "198.51.100.7", ""} {
		st := store.New()
		if _, err := st.CreatePod(podIPTestPod("demo", "app", preferred)); err != nil {
			t.Fatal(err)
		}
		got, err := st.AssignPodIP("demo", "app", "192.0.2.0/24", preferred)
		if err != nil {
			t.Fatalf("AssignPodIP preference %q: %v", preferred, err)
		}
		if got != "192.0.2.253" {
			t.Errorf("AssignPodIP preference %q = %q, want the top free address 192.0.2.253", preferred, got)
		}
	}

	st := store.New()
	if _, err := st.CreatePod(podIPTestPod("demo", "taken", "192.0.2.253")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreatePod(podIPTestPod("demo", "app", "")); err != nil {
		t.Fatal(err)
	}
	got, err := st.AssignPodIP("demo", "app", "192.0.2.0/24", "192.0.2.253")
	if err != nil {
		t.Fatal(err)
	}
	if got != "192.0.2.252" {
		t.Fatalf("AssignPodIP reused another pod's address: %q", got)
	}
}

func TestAssignPodIPIsPerNamespace(t *testing.T) {
	st := store.New()
	if _, err := st.CreatePod(podIPTestPod("a", "app", "")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreatePod(podIPTestPod("b", "app", "")); err != nil {
		t.Fatal(err)
	}
	for _, ns := range []string{"a", "b"} {
		got, err := st.AssignPodIP(ns, "app", "192.0.2.0/24", "")
		if err != nil {
			t.Fatalf("AssignPodIP %s: %v", ns, err)
		}
		if got != "192.0.2.253" {
			t.Errorf("AssignPodIP %s = %q, want 192.0.2.253", ns, got)
		}
	}
}

func TestAssignPodIPReleaseOnDeleteAndReuse(t *testing.T) {
	st := store.New()
	if _, err := st.CreatePod(podIPTestPod("demo", "one", "")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreatePod(podIPTestPod("demo", "two", "")); err != nil {
		t.Fatal(err)
	}
	first, err := st.AssignPodIP("demo", "one", "192.0.2.0/24", "")
	if err != nil {
		t.Fatal(err)
	}
	second, err := st.AssignPodIP("demo", "two", "192.0.2.0/24", "")
	if err != nil {
		t.Fatal(err)
	}
	if first != "192.0.2.253" || second != "192.0.2.252" {
		t.Fatalf("allocated %q and %q, want 192.0.2.253 and 192.0.2.252", first, second)
	}
	if err := st.DeletePod("demo", "one"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreatePod(podIPTestPod("demo", "three", "")); err != nil {
		t.Fatal(err)
	}
	got, err := st.AssignPodIP("demo", "three", "192.0.2.0/24", "")
	if err != nil {
		t.Fatal(err)
	}
	if got != first {
		t.Fatalf("address of a deleted pod was not reused: got %q, want %q", got, first)
	}
}

func TestAssignPodIPFullSubnet(t *testing.T) {
	st := store.New()
	if _, err := st.CreatePod(podIPTestPod("demo", "app", "")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AssignPodIP("demo", "app", "192.0.2.0/30", ""); !errors.Is(err, store.ErrPodIPRangeFull) {
		t.Fatalf("AssignPodIP on a /30 = %v, want ErrPodIPRangeFull", err)
	}
	pod, err := st.GetPod("demo", "app")
	if err != nil {
		t.Fatal(err)
	}
	if pod.Status.PodIP != "" {
		t.Fatalf("full-subnet pod got address %q, want none", pod.Status.PodIP)
	}
}

func TestAssignPodIPRejectsMalformedSubnet(t *testing.T) {
	st := store.New()
	if _, err := st.CreatePod(podIPTestPod("demo", "app", "")); err != nil {
		t.Fatal(err)
	}
	for _, subnet := range []string{"", "not-a-cidr", "fd00::/64", "192.0.2.0/31"} {
		if _, err := st.AssignPodIP("demo", "app", subnet, ""); err == nil {
			t.Errorf("AssignPodIP accepted subnet %q", subnet)
		}
	}
}

func TestUpdatePodIP(t *testing.T) {
	st := store.New()
	pod, err := st.CreatePod(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "default"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "example.com/demo-app:1"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	st.UpdatePodIP("default", "app", "10.89.0.4")
	got, err := st.GetPod("default", "app")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.PodIP != "10.89.0.4" || len(got.Status.PodIPs) != 1 || got.Status.PodIPs[0].IP != "10.89.0.4" {
		t.Fatalf("pod IP = %q / %+v, want 10.89.0.4", got.Status.PodIP, got.Status.PodIPs)
	}
	if got.ResourceVersion == pod.ResourceVersion {
		t.Fatal("setting the pod IP did not advance resourceVersion")
	}
	rv := got.ResourceVersion
	st.UpdatePodIP("default", "app", "10.89.0.4")
	got, _ = st.GetPod("default", "app")
	if got.ResourceVersion != rv {
		t.Fatalf("unchanged pod IP advanced resourceVersion from %s to %s", rv, got.ResourceVersion)
	}
	st.UpdatePodIP("default", "app", "")
	got, _ = st.GetPod("default", "app")
	if got.Status.PodIP != "10.89.0.4" {
		t.Fatalf("empty observation cleared pod IP: %q", got.Status.PodIP)
	}
}

func TestUpdatePodIPLeavesAnAllocatedAddressAlone(t *testing.T) {
	st := store.New()
	pod, err := st.CreatePod(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "default"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "example.com/demo-app:1"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AssignPodIP("default", "app", "192.0.2.0/24", ""); err != nil {
		t.Fatalf("AssignPodIP: %v", err)
	}
	allocated, err := st.GetPod("default", "app")
	if err != nil {
		t.Fatal(err)
	}
	if allocated.Status.PodIP != "192.0.2.253" {
		t.Fatalf("allocated podIP = %q, want 192.0.2.253", allocated.Status.PodIP)
	}
	if pod.ResourceVersion == allocated.ResourceVersion {
		t.Fatal("allocation did not advance resourceVersion")
	}
	st.UpdatePodIP("default", "app", "10.89.0.4")
	got, err := st.GetPod("default", "app")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.PodIP != "192.0.2.253" || len(got.Status.PodIPs) != 1 || got.Status.PodIPs[0].IP != "192.0.2.253" {
		t.Fatalf("observation overwrote the fixed pod IP: %q / %+v", got.Status.PodIP, got.Status.PodIPs)
	}
	if got.ResourceVersion != allocated.ResourceVersion {
		t.Fatalf("ignored observation advanced resourceVersion from %s to %s", allocated.ResourceVersion, got.ResourceVersion)
	}
}

func TestPodIPSurvivesDeploymentTemplateChange(t *testing.T) {
	st := store.New()
	pod := podIPTestPod("default", "web-0", "")
	pod.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: "web"}}
	if _, err := st.CreatePod(pod); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AssignPodIP("default", "web-0", "192.0.2.0/24", ""); err != nil {
		t.Fatal(err)
	}
	updated := podIPTestPod("default", "web-0", "")
	updated.OwnerReferences = pod.OwnerReferences
	updated.Spec.Containers[0].Image = "example.com/demo-app:2"
	st.SyncPodTemplate(updated)
	got, err := st.GetPod("default", "web-0")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.PodIP != "192.0.2.253" {
		t.Fatalf("template sync changed podIP to %q", got.Status.PodIP)
	}

	st.ResetPodForRestart("default", "web-0")
	got, err = st.GetPod("default", "web-0")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != corev1.PodPending {
		t.Fatalf("phase after restart reset = %q, want Pending", got.Status.Phase)
	}
	if got.Status.PodIP != "192.0.2.253" || len(got.Status.PodIPs) != 1 || got.Status.PodIPs[0].IP != "192.0.2.253" {
		t.Fatalf("instance replacement dropped the pod IP: %q / %+v", got.Status.PodIP, got.Status.PodIPs)
	}
}

func jobIPTestJob(ns, name string) *batchv1.Job {
	one := int32(1)
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: batchv1.JobSpec{
			Completions: &one,
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "example.com/demo-app:1"}}},
			},
		},
	}
}

func TestAssignJobPodIPIsUniqueWithPodsAndJobs(t *testing.T) {
	st := store.New()
	if _, err := st.CreatePod(podIPTestPod("demo", "pod", "")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateJob(jobIPTestJob("demo", "job")); err != nil {
		t.Fatal(err)
	}
	podIP, err := st.AssignPodIP("demo", "pod", "192.0.2.0/24", "")
	if err != nil {
		t.Fatal(err)
	}
	jobIP, err := st.AssignJobPodIP("demo", "job", "192.0.2.0/24", "")
	if err != nil {
		t.Fatal(err)
	}
	if podIP == jobIP {
		t.Fatalf("pod and Job got the same address %q", podIP)
	}
	if podIP != "192.0.2.253" || jobIP != "192.0.2.252" {
		t.Fatalf("addresses = pod %q, job %q, want 192.0.2.253 and 192.0.2.252", podIP, jobIP)
	}
	job, err := st.GetJob("demo", "job")
	if err != nil {
		t.Fatal(err)
	}
	if job.Annotations[quadlet.AnnotationPodIP] != "192.0.2.252" {
		t.Fatalf("job annotation = %q, want 192.0.2.252", job.Annotations[quadlet.AnnotationPodIP])
	}
	if err := st.DeleteJob("demo", "job"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateJob(jobIPTestJob("demo", "job2")); err != nil {
		t.Fatal(err)
	}
	reused, err := st.AssignJobPodIP("demo", "job2", "192.0.2.0/24", "")
	if err != nil {
		t.Fatal(err)
	}
	if reused != "192.0.2.252" {
		t.Fatalf("deleted Job address was not reused: got %q", reused)
	}
}
