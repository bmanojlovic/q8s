package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func TestEnsureHostPathVolumesCreatesOnlyOrCreateTypes(t *testing.T) {
	dir := t.TempDir()
	dirOrCreate := corev1.HostPathDirectoryOrCreate
	fileOrCreate := corev1.HostPathFileOrCreate
	directory := corev1.HostPathDirectory
	pod := &corev1.Pod{Spec: corev1.PodSpec{
		Containers: []corev1.Container{{Name: "app", VolumeMounts: []corev1.VolumeMount{
			{Name: "d", MountPath: "/d"}, {Name: "f", MountPath: "/f"}, {Name: "plain", MountPath: "/p"},
		}}, {Name: "other", VolumeMounts: []corev1.VolumeMount{{Name: "o", MountPath: "/o"}}}},
		Volumes: []corev1.Volume{
			{Name: "d", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: filepath.Join(dir, "run/prep"), Type: &dirOrCreate}}},
			{Name: "f", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: filepath.Join(dir, "etc/sub/file.conf"), Type: &fileOrCreate}}},
			{Name: "plain", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: filepath.Join(dir, "plain"), Type: &directory}}},
			{Name: "o", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: filepath.Join(dir, "other"), Type: &dirOrCreate}}},
		},
	}}
	if err := ensureHostPathVolumes(context.Background(), hookTarget{Pod: pod, Container: "app"}); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(dir, "run/prep")); err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o755 {
		t.Fatalf("DirectoryOrCreate: %v %v", fi, err)
	}
	if fi, err := os.Stat(filepath.Join(dir, "etc/sub/file.conf")); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("FileOrCreate: %v %v", fi, err)
	}
	for _, p := range []string{"plain", "other"} {
		if _, err := os.Stat(filepath.Join(dir, p)); !os.IsNotExist(err) {
			t.Fatalf("%s was created: %v", p, err)
		}
	}
	// An existing file is left as it is.
	if err := os.WriteFile(filepath.Join(dir, "etc/sub/file.conf"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ensureHostPathVolumes(context.Background(), hookTarget{Pod: pod, Container: "app"}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "etc/sub/file.conf")); string(b) != "keep" {
		t.Fatalf("existing file changed: %q", b)
	}
}
