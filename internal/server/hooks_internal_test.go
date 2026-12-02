package server

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"q8s/internal/names"
	"q8s/internal/store"
	"q8s/internal/systemd"
)

func TestUnitNameFromCgroup(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    string
		wantErr string
	}{
		{
			name:    "user slice",
			content: "0::/user.slice/user-1000.slice/user@1000.service/app.slice/default_app.service\n",
			want:    "default_app.service",
		},
		{
			name:    "delegated control process",
			content: "0::/user.slice/user-1000.slice/user@1000.service/app.slice/demo_duo-0.service/.control\n",
			want:    "demo_duo-0.service",
		},
		{
			name:    "system slice control process",
			content: "0::/system.slice/demo_web-0.service/.control\n",
			want:    "demo_web-0.service",
		},
		{
			name:    "system slice",
			content: "0::/system.slice/default_app.service\n",
			want:    "default_app.service",
		},
		{
			name:    "cgroup v1 multi line",
			content: "1:name=systemd:/user.slice/user-1000.slice/user@1000.service/app.slice/default_app.service\n0::/user.slice/user-1000.slice/user@1000.service/app.slice/default_app.service\n",
			want:    "default_app.service",
		},
		{
			name:    "unit whose name contains libpod",
			content: "0::/user.slice/user-1000.slice/user@1000.service/app.slice/default_libpod-web.service\n",
			want:    "default_libpod-web.service",
		},
		{
			name:    "libpod scope",
			content: "0::/user.slice/user-1000.slice/user@1000.service/user.slice/libpod-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef.scope\n",
			wantErr: "container",
		},
		{
			name:    "libpod scope below a service",
			content: "0::/system.slice/default_app.service/libpod-payload-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\n",
			wantErr: "container",
		},
		{
			name:    "scope but not a service",
			content: "0::/user.slice/user-1000.slice/session-3.scope\n",
			wantErr: "not a .service",
		},
		{
			name:    "no cgroup path",
			content: "garbage\n",
			wantErr: "does not name",
		},
		{
			name:    "root cgroup",
			content: "0::/\n",
			wantErr: "does not name",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := unitNameFromCgroup(tc.content)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("unitNameFromCgroup(%q) = %q, %v; want an error containing %q", tc.content, got, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unitNameFromCgroup(%q): %v", tc.content, err)
			}
			if got != tc.want {
				t.Fatalf("unitNameFromCgroup(%q) = %q, want %q", tc.content, got, tc.want)
			}
		})
	}
}

type fakeHookPeers struct {
	cgroup string
	err    error
}

func (f fakeHookPeers) CgroupForPID(int) (string, error) {
	return f.cgroup, f.err
}

func addHookPod(t *testing.T, st *store.Store, ns, name string) *corev1.Pod {
	t.Helper()
	pod := &corev1.Pod{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:  "app",
				Image: "example.com/app:latest",
				VolumeMounts: []corev1.VolumeMount{{
					Name:      "scratch",
					MountPath: "/scratch",
					SubPath:   "logs",
				}},
			}},
			Volumes: []corev1.Volume{{
				Name:         "scratch",
				VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
			}},
		},
	}
	if _, err := st.CreatePod(pod); err != nil {
		t.Fatalf("create pod: %v", err)
	}
	return pod
}

func hookTestServer(t *testing.T, st *store.Store, peers HookCgroupResolver, podman func(context.Context, ...string) ([]byte, error), mode systemd.Mode) *Server {
	t.Helper()
	srv, _ := workloadTestServer(t, st, nil)
	srv.config.HookPeers = peers
	srv.config.HookPodman = podman
	srv.config.Mode = mode
	return srv
}

func waitForSocket(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("socket %s did not appear", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestHookSocketSubPathActionAndRefusals(t *testing.T) {
	st := store.New()
	addHookPod(t, st, "default", "app")
	mountDir := t.TempDir()
	var calls [][]string
	podman := func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, append([]string(nil), args...))
		if len(args) >= 3 && args[0] == "volume" && args[1] == "inspect" {
			return []byte(mountDir + "\n"), nil
		}
		return nil, nil
	}
	srv := hookTestServer(t, st, fakeHookPeers{
		cgroup: "0::/user.slice/user-1000.slice/user@1000.service/app.slice/default_app.service\n",
	}, podman, systemd.ModeRootful)

	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- srv.ServeHookSocket(ctx, dir) }()
	socketPath := filepath.Join(dir, hookSocketName)
	waitForSocket(t, socketPath)

	info, err := os.Stat(socketPath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Fatalf("hook socket mode = %o, want 0600", perm)
	}

	if err := FetchHook(socketPath, hookPhasePre); err != nil {
		t.Fatalf("FetchHook(pre): %v", err)
	}
	wantDir := filepath.Join(mountDir, "logs")
	if info, err := os.Stat(wantDir); err != nil || !info.IsDir() {
		t.Fatalf("subPath directory %s was not created: %v", wantDir, err)
	}
	var create, inspect bool
	for _, call := range calls {
		if len(call) >= 4 && call[0] == "volume" && call[1] == "create" && call[3] == "q8s_default_app_scratch" {
			create = true
		}
		if len(call) >= 5 && call[0] == "volume" && call[1] == "inspect" && call[4] == "q8s_default_app_scratch" {
			inspect = true
		}
	}
	if !create || !inspect {
		t.Fatalf("podman calls = %v, want volume create and inspect of the emptyDir volume", calls)
	}

	if err := FetchHook(socketPath, hookPhasePost); err != nil {
		t.Fatalf("FetchHook(post): %v", err)
	}

	// Unknown unit: the cgroup names a service q8s did not generate.
	srv.config.HookPeers = fakeHookPeers{cgroup: "0::/system.slice/not_a_q8s_unit.service\n"}
	err = FetchHook(socketPath, hookPhasePre)
	var failure *HookFailure
	if !errors.As(err, &failure) || !strings.Contains(failure.Reason, "not a q8s generated") {
		t.Fatalf("unknown unit hook error = %v, want a FAIL for a non-q8s unit", err)
	}

	// A generated unit whose object was deleted is refused as well.
	srv.config.HookPeers = fakeHookPeers{cgroup: "0::/system.slice/default_missing.service\n"}
	err = FetchHook(socketPath, hookPhasePre)
	if !errors.As(err, &failure) || !strings.Contains(failure.Reason, "not found") {
		t.Fatalf("deleted object hook error = %v, want a FAIL for a missing object", err)
	}

	// Container caller: a libpod scope is refused before any name lookup.
	srv.config.HookPeers = fakeHookPeers{cgroup: "0::/user.slice/user-1000.slice/user@1000.service/user.slice/libpod-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef.scope\n"}
	err = FetchHook(socketPath, hookPhasePre)
	if !errors.As(err, &failure) || !strings.Contains(failure.Reason, "container") {
		t.Fatalf("container hook error = %v, want a FAIL for a container caller", err)
	}

	// Action failure is a FAIL answer, not a dropped connection.
	srv.config.HookPeers = fakeHookPeers{cgroup: "0::/system.slice/default_app.service\n"}
	srv.config.HookPodman = func(_ context.Context, args ...string) ([]byte, error) {
		if len(args) >= 2 && args[0] == "volume" && args[1] == "create" {
			return nil, errors.New("podman unavailable")
		}
		return nil, nil
	}
	err = FetchHook(socketPath, hookPhasePre)
	if !errors.As(err, &failure) || !strings.Contains(failure.Reason, "podman unavailable") {
		t.Fatalf("action failure hook error = %v, want a FAIL with the action reason", err)
	}

	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("ServeHookSocket returned %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ServeHookSocket did not stop after context cancellation")
	}
	if _, err := os.Stat(socketPath); !os.IsNotExist(err) {
		t.Fatalf("socket %s survived shutdown: %v", socketPath, err)
	}
}

// TestHookSocketCompactedUnitName covers a unit name q8s had to truncate: the
// name cannot be parsed back, so the server has to find the stored object that
// renders it.
func TestHookSocketCompactedUnitName(t *testing.T) {
	st := store.New()
	longName := strings.Repeat("p", 253)
	addHookPod(t, st, "default", longName)
	unit := names.Host(names.KindPodService, "default", longName)
	if _, ok := names.ReverseUnit(unit); ok {
		t.Fatalf("test unit %q was not compacted", unit)
	}
	mountDir := t.TempDir()
	podman := func(_ context.Context, args ...string) ([]byte, error) {
		if len(args) >= 3 && args[0] == "volume" && args[1] == "inspect" {
			return []byte(mountDir + "\n"), nil
		}
		return nil, nil
	}
	srv := hookTestServer(t, st, fakeHookPeers{cgroup: "0::/system.slice/" + unit + "\n"}, podman, systemd.ModeRootful)

	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go srv.ServeHookSocket(ctx, dir)
	socketPath := filepath.Join(dir, hookSocketName)
	waitForSocket(t, socketPath)
	if err := FetchHook(socketPath, hookPhasePre); err != nil {
		t.Fatalf("FetchHook(pre) for compacted unit: %v", err)
	}
	if _, err := os.Stat(filepath.Join(mountDir, "logs")); err != nil {
		t.Fatalf("subPath directory for compacted unit was not created: %v", err)
	}
}

func TestServeHookListenerUnix(t *testing.T) {
	st := store.New()
	addHookPod(t, st, "default", "app")
	srv := hookTestServer(t, st, fakeHookPeers{
		cgroup: "0::/system.slice/default_app.service\n",
	}, nil, systemd.ModeRootful)

	socketPath := filepath.Join(t.TempDir(), hookSocketName)
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(socketPath, 0777); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- srv.ServeHookListener(ctx, ln) }()

	deadline := time.Now().Add(3 * time.Second)
	for {
		info, err := os.Stat(socketPath)
		if err == nil && info.Mode().Perm() == 0600 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("activated hook socket mode was not set to 0600: %v, %v", info, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := FetchHook(socketPath, hookPhasePost); err != nil {
		t.Fatalf("FetchHook(post) on an activated listener: %v", err)
	}
	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("ServeHookListener returned %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ServeHookListener did not stop after context cancellation")
	}
}

func TestServeHookListenerRejectsTCP(t *testing.T) {
	st := store.New()
	srv := hookTestServer(t, st, fakeHookPeers{}, nil, systemd.ModeRootful)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.ServeHookListener(context.Background(), ln); err == nil {
		t.Fatal("ServeHookListener accepted a TCP listener")
	}
}

func TestFetchHookUnreachable(t *testing.T) {
	err := FetchHook(filepath.Join(t.TempDir(), hookSocketName), hookPhasePre)
	if !errors.Is(err, ErrHookUnreachable) {
		t.Fatalf("FetchHook on a missing socket = %v, want ErrHookUnreachable", err)
	}
	var failure *HookFailure
	if errors.As(err, &failure) {
		t.Fatalf("unreachable socket was reported as a FAIL answer: %v", err)
	}
}

func TestRefuseSymlinkComponents(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "a", "b"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc", filepath.Join(root, "evil")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "file"), nil, 0644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		sub string
		ok  bool
	}{
		{"a/b/c", true},
		{"new/dir", true},
		{"evil/x", false},
		{"evil", false},
		{"file/x", false},
	} {
		err := refuseSymlinkComponents(root, tc.sub)
		if (err == nil) != tc.ok {
			t.Errorf("subPath %q: err = %v, want ok=%v", tc.sub, err, tc.ok)
		}
	}
}
