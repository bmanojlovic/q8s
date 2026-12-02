package quadlet_test

import (
	"bytes"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"q8s/internal/quadlet"
)

// ephemeralContainerForTest is the entry a plain kubectl debug sends.
func ephemeralContainerForTest(name string) corev1.EphemeralContainer {
	return corev1.EphemeralContainer{
		EphemeralContainerCommon: corev1.EphemeralContainerCommon{
			Name:  name,
			Image: "busybox:1.36",
		},
		TargetContainerName: "web",
	}
}

// TestEphemeralContainersDoNotChangeSingleContainerRender pins the rule that
// spec.ephemeralContainers is invisible to every quadlet renderer: adding one
// must neither rewrite a file nor change its template hash.
func TestEphemeralContainersDoNotChangeSingleContainerRender(t *testing.T) {
	pod := simplePod("default", "web", "nginx:latest")
	before, err := quadlet.Container(pod.Name, pod, "", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("Container: %v", err)
	}

	withDebug := pod.DeepCopy()
	withDebug.Spec.EphemeralContainers = []corev1.EphemeralContainer{ephemeralContainerForTest("debugger")}
	after, err := quadlet.Container(withDebug.Name, withDebug, "", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("Container with ephemeral containers: %v", err)
	}

	if !bytes.Equal(before, after) {
		t.Fatalf("ephemeral containers changed the rendered container:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	if got, want := labelValue(string(after), quadlet.TemplateHashLabel), labelValue(string(before), quadlet.TemplateHashLabel); got != want {
		t.Fatalf("template hash changed from %q to %q", want, got)
	}
}

// TestEphemeralContainersDoNotChangePodShapeRender is the same rule for the
// Podman pod shape: the .pod file and every member unit stay byte-identical.
func TestEphemeralContainersDoNotChangePodShapeRender(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: "web", Image: "nginx:latest"},
				{Name: "sidecar", Image: "busybox:1.36"},
			},
		},
	}
	before, err := quadlet.PodUnits(pod.Name, pod, "", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("PodUnits: %v", err)
	}

	withDebug := pod.DeepCopy()
	withDebug.Spec.EphemeralContainers = []corev1.EphemeralContainer{ephemeralContainerForTest("debugger")}
	after, err := quadlet.PodUnits(withDebug.Name, withDebug, "", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("PodUnits with ephemeral containers: %v", err)
	}

	if len(before) != len(after) {
		t.Fatalf("ephemeral containers changed the file set: %d files before, %d after", len(before), len(after))
	}
	for name, want := range before {
		got, ok := after[name]
		if !ok {
			t.Fatalf("ephemeral containers removed file %s", name)
		}
		if !bytes.Equal(want, got) {
			t.Fatalf("ephemeral containers changed %s:\nbefore:\n%s\nafter:\n%s", name, want, got)
		}
	}
}
