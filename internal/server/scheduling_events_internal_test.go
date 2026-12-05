package server

import (
	"net/http/httptest"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func failedSchedulingEvents(st interface{ Events(string) []*corev1.Event }, pod string) int {
	n := 0
	for _, ev := range st.Events("default") {
		if ev.InvolvedObject.Name == pod && ev.Reason == "FailedScheduling" && ev.Type == corev1.EventTypeWarning {
			n++
		}
	}
	return n
}

func TestFailedSchedulingEventOncePerWait(t *testing.T) {
	st, srv := newReplicaTestServer(t)
	srv.startUnitHook = func(string) {}
	ports := []corev1.ContainerPort{{ContainerPort: 8080}}
	postPodDirect(t, srv, hostPortWaitPod("first", true, ports...))
	postPodDirect(t, srv, hostPortWaitPod("second", true, ports...))
	if got := failedSchedulingEvents(st, "second"); got != 1 {
		t.Fatalf("FailedScheduling events after the first mark = %d, want 1", got)
	}
	// Retry passes that find the port still taken leave the condition as it
	// is and must not add events.
	srv.StartPodsWaitingForDevices()
	srv.StartPodsWaitingForDevices()
	if got := failedSchedulingEvents(st, "second"); got != 1 {
		t.Fatalf("FailedScheduling events after retry passes = %d, want 1", got)
	}
	for _, ev := range st.Events("default") {
		if ev.Reason == "FailedScheduling" && ev.Message != wantHostPortWaitMessage {
			t.Fatalf("event message = %q", ev.Message)
		}
	}
}

func TestNodeSelectorNotEnforcedWarning(t *testing.T) {
	_, srv := newReplicaTestServer(t)
	rec := httptest.NewRecorder()
	srv.warnNodeSelectorNotEnforced(rec, &corev1.PodSpec{NodeSelector: map[string]string{"example.com/gpu": "true"}})
	if got := rec.Header().Get("Warning"); !strings.Contains(got, "q8s starts the pod anyway") {
		t.Fatalf("Warning header = %q", got)
	}
	for _, spec := range []*corev1.PodSpec{
		{},
		{NodeSelector: map[string]string{"kubernetes.io/os": "linux"}},
	} {
		rec = httptest.NewRecorder()
		srv.warnNodeSelectorNotEnforced(rec, spec)
		if got := rec.Header().Get("Warning"); got != "" {
			t.Fatalf("unexpected Warning %q for %+v", got, spec.NodeSelector)
		}
	}
}

func TestEventInvolvedObjectFilter(t *testing.T) {
	terms := eventInvolvedObjectFilter("involvedObject.name=b,involvedObject.namespace=default,involvedObject.kind=Pod,involvedObject.uid=x")
	if len(terms) != 3 {
		t.Fatalf("terms = %v", terms)
	}
	b := &corev1.Event{InvolvedObject: corev1.ObjectReference{Kind: "Pod", Namespace: "default", Name: "b"}}
	a := &corev1.Event{InvolvedObject: corev1.ObjectReference{Kind: "Pod", Namespace: "default", Name: "a"}}
	if !eventMatchesInvolved(b, terms) || eventMatchesInvolved(a, terms) {
		t.Fatal("filter does not select by involved object")
	}
}
