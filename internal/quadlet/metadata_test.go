package quadlet

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const metadataTestContainer = `[Container]
Image=busybox:1
ContainerName=default_pod
Label=io.kubernetes.pod.name=pod
Label=io.kubernetes.pod.namespace=default
Label=example.com/tier=backend
Label=io.kubernetes.container.name=app
Label=app.kubernetes.io/managed-by=q8s

[Service]
Restart=always
`

func TestUserMetadataOnly(t *testing.T) {
	for _, tc := range []struct {
		name string
		old  string
		new  string
		want bool
	}{
		{
			name: "label value",
			old:  metadataTestContainer,
			new:  strings.Replace(metadataTestContainer, "Label=example.com/tier=backend", "Label=example.com/tier=frontend", 1),
			want: true,
		},
		{
			name: "label added",
			old:  metadataTestContainer,
			new:  strings.Replace(metadataTestContainer, "Label=example.com/tier=backend\n", "Label=example.com/tier=backend\nLabel=example.com/team=core\n", 1),
			want: true,
		},
		{
			name: "label removed",
			old:  metadataTestContainer,
			new:  strings.Replace(metadataTestContainer, "Label=example.com/tier=backend\n", "", 1),
			want: true,
		},
		{
			name: "image",
			old:  metadataTestContainer,
			new:  strings.Replace(metadataTestContainer, "Image=busybox:1", "Image=busybox:2", 1),
			want: false,
		},
		{
			name: "identity label",
			old:  metadataTestContainer,
			new:  strings.Replace(metadataTestContainer, "io.kubernetes.pod.name=pod", "io.kubernetes.pod.name=other", 1),
			want: false,
		},
		{
			name: "managed by",
			old:  metadataTestContainer,
			new:  strings.Replace(metadataTestContainer, "Label=app.kubernetes.io/managed-by=q8s", "Label=app.kubernetes.io/managed-by=other", 1),
			want: false,
		},
		{
			name: "identical",
			old:  metadataTestContainer,
			new:  metadataTestContainer,
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := UserMetadataOnly([]byte(tc.old), []byte(tc.new)); got != tc.want {
				t.Fatalf("UserMetadataOnly = %v, want %v\nold:\n%s\nnew:\n%s", got, tc.want, tc.old, tc.new)
			}
		})
	}
}

func TestUserMetadataOnlyPodLabels(t *testing.T) {
	// A .pod carries its labels as PodmanArgs=--label= lines, so the same
	// rule has to see through the PodmanArgs form.
	podFile := "[Pod]\nPodName=default_pod\n" +
		"PodmanArgs=--label=io.kubernetes.pod.name=pod\n" +
		"PodmanArgs=--label=io.kubernetes.pod.namespace=default\n" +
		"PodmanArgs=--label=example.com/tier=backend\n" +
		"PodmanArgs=--label=q8s.io/containers=app,sidecar\n" +
		"\n[Unit]\nDescription=Pod pod\n"
	changed := strings.Replace(podFile, "example.com/tier=backend", "example.com/tier=frontend", 1)
	if !UserMetadataOnly([]byte(podFile), []byte(changed)) {
		t.Fatalf("PodmanArgs label change was not metadata-only:\nold:\n%s\nnew:\n%s", podFile, changed)
	}
	// q8s.io/containers is not a user label: a change there alters the pod.
	containersChanged := strings.Replace(podFile, "q8s.io/containers=app,sidecar", "q8s.io/containers=app", 1)
	if UserMetadataOnly([]byte(podFile), []byte(containersChanged)) {
		t.Fatal("q8s.io/containers change was treated as user metadata")
	}
}

func TestUserMetadataOnlyAnnotations(t *testing.T) {
	withAnnotation := metadataTestContainer + "Annotation=example.com/build=1\nAnnotation=q8s.io/ulimits=nofile=1024\nAnnotation=kubectl.kubernetes.io/restartedAt=2026-01-01T00:00:00Z\n"
	for _, tc := range []struct {
		name string
		old  string
		new  string
		want bool
	}{
		{
			name: "plain user annotation",
			old:  withAnnotation,
			new:  strings.Replace(withAnnotation, "Annotation=example.com/build=1", "Annotation=example.com/build=2", 1),
			want: true,
		},
		{
			name: "q8s annotation",
			old:  withAnnotation,
			new:  strings.Replace(withAnnotation, "Annotation=q8s.io/ulimits=nofile=1024", "Annotation=q8s.io/ulimits=nofile=2048", 1),
			want: false,
		},
		{
			name: "rollout restart annotation",
			old:  withAnnotation,
			new:  strings.Replace(withAnnotation, "Annotation=kubectl.kubernetes.io/restartedAt=2026-01-01T00:00:00Z", "Annotation=kubectl.kubernetes.io/restartedAt=2026-01-02T00:00:00Z", 1),
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := UserMetadataOnly([]byte(tc.old), []byte(tc.new)); got != tc.want {
				t.Fatalf("UserMetadataOnly = %v, want %v", got, tc.want)
			}
		})
	}
}

// A label change must not change any non-user line, the template hash
// included: otherwise the metadata-only comparison would never match.
func TestTemplateHashIgnoresUserLabels(t *testing.T) {
	render := func(labelValue string) string {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod",
				Namespace: "default",
				Labels:    map[string]string{"example.com/tier": labelValue},
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "busybox:1"}}},
		}
		content, err := Container("pod", pod, "", nil, nil, "", nil)
		if err != nil {
			t.Fatalf("Container: %v", err)
		}
		return string(content)
	}
	first := render("backend")
	second := render("frontend")
	if first == second {
		t.Fatal("the rendered unit does not carry the user label")
	}
	if got, want := templateHashLine(first), templateHashLine(second); got != want || got == "" {
		t.Fatalf("template hash changed with a user label: %q then %q", got, want)
	}
	if got, want := string(StripUserMetadata([]byte(first))), string(StripUserMetadata([]byte(second))); got != want {
		t.Fatalf("a user label change altered a non-user line:\nfirst:\n%s\nsecond:\n%s", first, second)
	}
}

func templateHashLine(content string) string {
	prefix := "Label=" + TemplateHashLabel + "="
	for _, line := range strings.Split(content, "\n") {
		if strings.HasPrefix(line, prefix) {
			return line
		}
	}
	return ""
}

// TestUserMetadataOnlyIgnoresTemplateHash covers the upgrade from a q8s that
// hashed user labels: only the hash line and nothing else differs.
func TestUserMetadataOnlyIgnoresTemplateHash(t *testing.T) {
	old := []byte("[Container]\nImage=example.com/app:1\nLabel=app=web\nLabel=" + TemplateHashLabel + "=aaaaaaaaaaaa\n")
	upd := []byte("[Container]\nImage=example.com/app:1\nLabel=app=web\nLabel=" + TemplateHashLabel + "=bbbbbbbbbbbb\n")
	if !UserMetadataOnly(old, upd) {
		t.Fatal("a template-hash-only difference must not restart the unit")
	}
	img := []byte("[Container]\nImage=example.com/app:2\nLabel=app=web\nLabel=" + TemplateHashLabel + "=bbbbbbbbbbbb\n")
	if UserMetadataOnly(old, img) {
		t.Fatal("an image change must still restart")
	}
}
