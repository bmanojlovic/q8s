package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"q8s/internal/quadlet"
	"q8s/internal/store"
	"q8s/internal/systemd"
)

func TestRootlessFSGroupAndOwnerArgv(t *testing.T) {
	var calls [][]string
	srv := &Server{config: Config{
		Mode: systemd.ModeRootless,
		HookPodman: func(_ context.Context, args ...string) ([]byte, error) {
			calls = append(calls, append([]string(nil), args...))
			return nil, nil
		},
	}}
	previous := quadlet.HookBinary()
	if err := quadlet.SetHookBinary("/usr/libexec/q8s"); err != nil {
		t.Fatalf("SetHookBinary: %v", err)
	}
	t.Cleanup(func() {
		if previous == "" {
			_ = quadlet.SetHookBinary("")
		} else {
			_ = quadlet.SetHookBinary(previous)
		}
	})
	dir := t.TempDir()
	want := []string{"unshare", "/usr/libexec/q8s", "volume-ownership", "--gid", "12345", "--kind", "read-only", "--policy", "Always", "--", dir}
	if err := srv.applyFSGroupVolume(context.Background(), dir, 12345, true, corev1.FSGroupChangeAlways); err != nil {
		t.Fatalf("applyFSGroupVolume: %v", err)
	}
	if len(calls) != 1 || strings.Join(calls[0], "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("rootless fsGroup calls = %v, want exactly %v", calls, want)
	}

	calls = nil
	want = []string{"unshare", "/usr/libexec/q8s", "volume-ownership", "--gid", "12345", "--kind", "writable", "--policy", "OnRootMismatch", "--", dir}
	if err := srv.applyFSGroupVolume(context.Background(), dir, 12345, false, corev1.FSGroupChangeOnRootMismatch); err != nil {
		t.Fatalf("applyFSGroupVolume writable: %v", err)
	}
	if len(calls) != 1 || strings.Join(calls[0], "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("rootless writable calls = %v, want exactly %v", calls, want)
	}

	calls = nil
	file := filepath.Join(dir, "token")
	want = []string{"unshare", "chown", "-h", "--", "10001", file}
	if err := srv.applyFileOwner(context.Background(), file, 10001); err != nil {
		t.Fatalf("applyFileOwner: %v", err)
	}
	if len(calls) != 1 || strings.Join(calls[0], "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("rootless owner calls = %v, want exactly %v", calls, want)
	}
}

func TestEnsureVolumeFSGroupsHook(t *testing.T) {
	st := store.New()
	standard, err := st.CreatePVC(&corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: "default"},
	})
	if err != nil {
		t.Fatalf("create standard PVC: %v", err)
	}
	hostPathPVC, err := st.CreatePVC(&corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "hostdata", Namespace: "default"},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: func() *string { c := quadlet.StorageClassHostPath; return &c }(),
		},
	})
	if err != nil {
		t.Fatalf("create hostpath PVC: %v", err)
	}

	emptyDir := t.TempDir()
	pvcDir := t.TempDir()
	hostPathPVCDir := t.TempDir()
	genericHostDir := t.TempDir()
	hostPathPVC.Annotations = map[string]string{quadlet.AnnotationHostPath: hostPathPVCDir}
	// Store the annotation after CreatePVC for the simple fake store; GetPVC
	// returns a copy of the stored object, so update it.
	if _, err := st.UpdatePVC(hostPathPVC); err != nil {
		t.Fatalf("annotate hostpath PVC: %v", err)
	}
	for _, dir := range []string{emptyDir, pvcDir, hostPathPVCDir, genericHostDir} {
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "file"), []byte("alice"), 0600); err != nil {
			t.Fatal(err)
		}
	}

	gid := int64(os.Getgid())
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "default"},
		Spec: corev1.PodSpec{
			SecurityContext: &corev1.PodSecurityContext{FSGroup: &gid},
			Containers: []corev1.Container{{
				Name:  "app",
				Image: "busybox:1.36",
				VolumeMounts: []corev1.VolumeMount{
					{Name: "scratch", MountPath: "/scratch"},
					{Name: "data", MountPath: "/data"},
					{Name: "hostdata", MountPath: "/hostdata"},
					{Name: "host", MountPath: "/host"},
				},
			}},
			Volumes: []corev1.Volume{
				{Name: "scratch", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data"}}},
				{Name: "hostdata", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "hostdata"}}},
				{Name: "host", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: genericHostDir}}},
			},
		},
	}
	emptyDirVolume := quadlet.EmptyDirVolumeName("default", "demo", "scratch")
	standardVolume := quadlet.EffectivePVCVolumeName(standard)
	var created []string
	srv := &Server{config: Config{
		Store: st,
		Mode:  systemd.ModeRootful,
		HookPodman: func(_ context.Context, args ...string) ([]byte, error) {
			if len(args) >= 2 && args[0] == "volume" && args[1] == "create" {
				created = append(created, args[len(args)-1])
				return nil, nil
			}
			if len(args) >= 5 && args[0] == "volume" && args[1] == "inspect" {
				switch args[4] {
				case emptyDirVolume:
					return []byte(emptyDir + "\n"), nil
				case standardVolume:
					return []byte(pvcDir + "\n"), nil
				}
			}
			t.Fatalf("unexpected podman call %v", args)
			return nil, nil
		},
	}}
	target := hookTarget{Namespace: "default", Name: "demo", Container: "app", Pod: pod}
	if err := srv.ensureVolumeFSGroups(context.Background(), target); err != nil {
		t.Fatalf("ensureVolumeFSGroups: %v", err)
	}
	if len(created) != 1 || created[0] != emptyDirVolume {
		t.Fatalf("volume creates = %v, want only emptyDir %s", created, emptyDirVolume)
	}
	check := func(path string, want os.FileMode) {
		t.Helper()
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		got := info.Mode() & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
		if got != want {
			t.Errorf("%s mode = %v, want %v", path, got, want)
		}
		st := info.Sys().(*syscall.Stat_t)
		if int64(st.Gid) != gid {
			t.Errorf("%s gid = %d, want %d", path, st.Gid, gid)
		}
	}
	for _, dir := range []string{emptyDir, pvcDir, hostPathPVCDir} {
		check(dir, 0770|os.ModeSetgid)
		check(filepath.Join(dir, "file"), 0660)
	}
	// A hostPath volume is never modified by fsGroup.
	info, err := os.Lstat(filepath.Join(genericHostDir, "file"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("hostPath file mode = %o, want 0600", info.Mode().Perm())
	}
}

// An fsGroup pod's emptyDir is created with the fsGroup as its gid option, so
// Podman does not chown the fresh volume root to the container user on the
// first mount; the first pre-start action does it, before any plain create.
func TestFSGroupEmptyDirCreatedWithGIDOption(t *testing.T) {
	var calls [][]string
	srv := &Server{config: Config{
		Mode: systemd.ModeRootless,
		HookPodman: func(_ context.Context, args ...string) ([]byte, error) {
			calls = append(calls, append([]string(nil), args...))
			return nil, nil
		},
	}}
	fsGroup := int64(2000)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "demo-app", Namespace: "default"},
		Spec: corev1.PodSpec{
			SecurityContext: &corev1.PodSecurityContext{FSGroup: &fsGroup},
			Containers: []corev1.Container{{Name: "c", Image: "demo", VolumeMounts: []corev1.VolumeMount{
				{Name: "cache", MountPath: "/cache"}, {Name: "conf", MountPath: "/conf"},
			}}},
			Volumes: []corev1.Volume{
				{Name: "cache", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				{Name: "unused", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				{Name: "conf", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "conf"}}}},
			},
		},
	}
	target := hookTarget{Namespace: "default", Name: "demo-app", Container: "c", Pod: pod}
	if err := srv.ensureFSGroupEmptyDirVolumes(context.Background(), target); err != nil {
		t.Fatal(err)
	}
	want := []string{"volume", "create", "--ignore", "--opt", "o=gid=2000", quadlet.EmptyDirVolumeName("default", quadlet.EmptyDirVolumeOwner(pod), "cache")}
	if len(calls) != 2 || strings.Join(calls[0], "\x00") != strings.Join(want, "\x00") || calls[1][1] != "inspect" {
		t.Fatalf("calls = %v, want %v then an inspect", calls, want)
	}
	if actions := srv.hookActions(hookPhasePre); actions[0].name != "fs-group-empty-dirs" {
		t.Fatalf("first pre action = %s, want fs-group-empty-dirs", actions[0].name)
	}

	calls = nil
	pod.Spec.SecurityContext = nil
	if err := srv.ensureFSGroupEmptyDirVolumes(context.Background(), target); err != nil || len(calls) != 0 {
		t.Fatalf("without fsGroup: err=%v calls=%v", err, calls)
	}
}

// An emptyDir created without the gid option that Podman would still chown
// (NeedsChown, empty) is removed and created again with the option; a
// non-empty one, or one that already has the option, is left alone.
func TestFSGroupEmptyDirRecreatedWhenPodmanWouldChown(t *testing.T) {
	fsGroup := int64(2000)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "demo-app", Namespace: "default"},
		Spec: corev1.PodSpec{
			SecurityContext: &corev1.PodSecurityContext{FSGroup: &fsGroup},
			Containers:      []corev1.Container{{Name: "c", Image: "demo", VolumeMounts: []corev1.VolumeMount{{Name: "cache", MountPath: "/cache"}}}},
			Volumes:         []corev1.Volume{{Name: "cache", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
		},
	}
	name := quadlet.EmptyDirVolumeName("default", quadlet.EmptyDirVolumeOwner(pod), "cache")
	for _, tc := range []struct {
		desc, inspect string
		fill          bool
		wantRm        bool
	}{
		{"empty, needs chown, no option", "true  %s", false, true},
		{"has content", "true  %s", true, false},
		{"created with gid option", "true gid=2000 %s", false, false},
		{"already chowned", "false  %s", false, false},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			dir := t.TempDir()
			if tc.fill {
				if err := os.WriteFile(filepath.Join(dir, "data"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var calls []string
			srv := &Server{config: Config{
				Mode: systemd.ModeRootless,
				HookPodman: func(_ context.Context, args ...string) ([]byte, error) {
					calls = append(calls, strings.Join(args[:2], " "))
					if args[1] == "inspect" {
						return []byte(strings.Replace(tc.inspect, "%s", dir, 1) + "\n"), nil
					}
					return nil, nil
				},
			}}
			if err := srv.ensureFSGroupEmptyDirVolumes(context.Background(), hookTarget{Namespace: "default", Name: "demo-app", Container: "c", Pod: pod}); err != nil {
				t.Fatal(err)
			}
			want := []string{"volume create", "volume inspect"}
			if tc.wantRm {
				want = append(want, "volume rm", "volume create")
			}
			if strings.Join(calls, ",") != strings.Join(want, ",") {
				t.Fatalf("%s: calls = %v, want %v", name, calls, want)
			}
		})
	}
}
