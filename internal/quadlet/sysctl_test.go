package quadlet_test

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"q8s/internal/quadlet"
)

func sysctlPod(hostNetwork, hostIPC bool, sysctls ...corev1.Sysctl) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "demo-app", Namespace: "default"},
		Spec: corev1.PodSpec{
			HostNetwork: hostNetwork,
			HostIPC:     hostIPC,
			SecurityContext: &corev1.PodSecurityContext{
				Sysctls: sysctls,
			},
			Containers: []corev1.Container{{Name: "main", Image: "busybox:1.36"}},
		},
	}
}

func TestValidateSysctls(t *testing.T) {
	longValue := strings.Repeat("1", 257)
	cases := []struct {
		name        string
		hostNetwork bool
		hostIPC     bool
		sysctls     []corev1.Sysctl
		wantErr     string
	}{
		{
			name:    "safe set",
			sysctls: []corev1.Sysctl{{Name: "net.ipv4.ip_local_port_range", Value: "1024 65535"}},
		},
		{
			name:    "safe kernel shm",
			sysctls: []corev1.Sysctl{{Name: "kernel.shm_rmid_forced", Value: "1"}},
		},
		{
			name:    "unsafe namespaced net",
			sysctls: []corev1.Sysctl{{Name: "net.ipv4.tcp_rmem", Value: "4096 87380 6291456"}},
		},
		{
			name:    "unsafe namespaced ipc",
			sysctls: []corev1.Sysctl{{Name: "kernel.shmmax", Value: "67108864"}},
		},
		{
			name:    "unsafe namespaced mqueue",
			sysctls: []corev1.Sysctl{{Name: "fs.mqueue.msg_max", Value: "100"}},
		},
		{
			name:    "slash separator normalised",
			sysctls: []corev1.Sysctl{{Name: "net/ipv4/tcp_syncookies", Value: "1"}},
		},
		{
			name:    "range with one space",
			sysctls: []corev1.Sysctl{{Name: "net.ipv4.ping_group_range", Value: "0 2147483647"}},
		},
		{
			name:    "empty name",
			sysctls: []corev1.Sysctl{{Name: "", Value: "1"}},
			wantErr: "name",
		},
		{
			name:    "invalid name characters",
			sysctls: []corev1.Sysctl{{Name: "net.ipv4.tcp_syncookies!", Value: "1"}},
			wantErr: "name",
		},
		{
			name:    "uppercase name",
			sysctls: []corev1.Sysctl{{Name: "net.ipv4.TCP_SYNCOOKIES", Value: "1"}},
			wantErr: "name",
		},
		{
			name:    "empty value",
			sysctls: []corev1.Sysctl{{Name: "net.ipv4.tcp_syncookies", Value: ""}},
			wantErr: "value",
		},
		{
			name:    "value with double space",
			sysctls: []corev1.Sysctl{{Name: "net.ipv4.ip_local_port_range", Value: "1024  65535"}},
			wantErr: "single spaces",
		},
		{
			name:    "value with tab",
			sysctls: []corev1.Sysctl{{Name: "net.ipv4.ip_local_port_range", Value: "1024\t65535"}},
			wantErr: "control characters",
		},
		{
			name:    "value with newline",
			sysctls: []corev1.Sysctl{{Name: "net.ipv4.tcp_syncookies", Value: "1\nkernel.panic=1"}},
			wantErr: "control characters",
		},
		{
			name:    "value with leading space",
			sysctls: []corev1.Sysctl{{Name: "net.ipv4.ip_local_port_range", Value: " 1024 65535"}},
			wantErr: "single spaces",
		},
		{
			name:    "value with trailing space",
			sysctls: []corev1.Sysctl{{Name: "net.ipv4.ip_local_port_range", Value: "1024 65535 "}},
			wantErr: "single spaces",
		},
		{
			name:    "value with quotes",
			sysctls: []corev1.Sysctl{{Name: "net.ipv4.tcp_syncookies", Value: `"1"`}},
			wantErr: "quotes",
		},
		{
			name:    "value too long",
			sysctls: []corev1.Sysctl{{Name: "net.ipv4.tcp_syncookies", Value: longValue}},
			wantErr: "256",
		},
		{
			name:    "non namespaced vm sysctl",
			sysctls: []corev1.Sysctl{{Name: "vm.swappiness", Value: "10"}},
			wantErr: "not a namespaced sysctl",
		},
		{
			name:    "non namespaced kernel sysctl",
			sysctls: []corev1.Sysctl{{Name: "kernel.panic", Value: "1"}},
			wantErr: "not a namespaced sysctl",
		},
		{
			name:        "safe net sysctl with hostNetwork",
			hostNetwork: true,
			sysctls:     []corev1.Sysctl{{Name: "net.ipv4.tcp_syncookies", Value: "1"}},
			wantErr:     "hostNetwork",
		},
		{
			name:        "unsafe net sysctl with hostNetwork",
			hostNetwork: true,
			sysctls:     []corev1.Sysctl{{Name: "net.ipv4.tcp_rmem", Value: "4096 87380 6291456"}},
			wantErr:     "hostNetwork",
		},
		{
			name:    "ipc sysctl with hostIPC",
			hostIPC: true,
			sysctls: []corev1.Sysctl{{Name: "kernel.shmmax", Value: "67108864"}},
			wantErr: "hostIPC",
		},
		{
			name:    "safe ipc sysctl with hostIPC",
			hostIPC: true,
			sysctls: []corev1.Sysctl{{Name: "kernel.shm_rmid_forced", Value: "1"}},
			wantErr: "hostIPC",
		},
		{
			name:    "mqueue sysctl with hostIPC",
			hostIPC: true,
			sysctls: []corev1.Sysctl{{Name: "fs.mqueue.msg_max", Value: "100"}},
			wantErr: "hostIPC",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := sysctlPod(tc.hostNetwork, tc.hostIPC, tc.sysctls...).Spec
			err := quadlet.ValidateSysctls(spec)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("ValidateSysctls: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("ValidateSysctls: %v, want error containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestSysctlRenderingSingleContainer(t *testing.T) {
	pod := sysctlPod(false, false,
		corev1.Sysctl{Name: "net.ipv4.ip_local_port_range", Value: "1024 65535"},
		corev1.Sysctl{Name: "net/ipv4/tcp_syncookies", Value: "1"},
	)
	out, err := quadlet.Container(pod.Name, pod, "", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("Container: %v", err)
	}
	content := string(out)
	for _, want := range []string{
		"Sysctl=net.ipv4.ip_local_port_range=1024 65535\n",
		"Sysctl=net.ipv4.tcp_syncookies=1\n",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("single-container output missing %q:\n%s", want, content)
		}
	}
	if strings.Contains(content, "PodmanArgs=--sysctl") {
		t.Errorf("single-container output used PodmanArgs for sysctls:\n%s", content)
	}
}

func TestSysctlRenderingPodShape(t *testing.T) {
	pod := sysctlPod(false, false,
		corev1.Sysctl{Name: "net.ipv4.ip_local_port_range", Value: "1024 65535"},
		corev1.Sysctl{Name: "net.ipv4.tcp_syncookies", Value: "1"},
	)
	pod.Spec.Containers = []corev1.Container{
		{Name: "web", Image: "nginx:1.25"},
		{Name: "sidecar", Image: "busybox:1.36"},
	}
	files, err := quadlet.PodUnits(pod.Name, pod, "", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("PodUnits: %v", err)
	}
	podOut := string(files["default_demo-app.pod"])
	for _, want := range []string{
		"PodmanArgs=\"--sysctl=net.ipv4.ip_local_port_range=1024 65535\"\n",
		"PodmanArgs=--sysctl=net.ipv4.tcp_syncookies=1\n",
	} {
		if !strings.Contains(podOut, want) {
			t.Errorf(".pod output missing %q:\n%s", want, podOut)
		}
	}
	for _, name := range []string{"default_demo-app_web.container", "default_demo-app_sidecar.container"} {
		content := string(files[name])
		if strings.Contains(content, "Sysctl=") || strings.Contains(content, "--sysctl") {
			t.Errorf("%s carries pod-level sysctls:\n%s", name, content)
		}
	}
}

func TestSysctlRenderingUnchangedWithoutSysctls(t *testing.T) {
	pod := sysctlPod(false, false)
	pod.Spec.SecurityContext = nil
	container, err := quadlet.Container(pod.Name, pod, "", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("Container: %v", err)
	}
	if strings.Contains(string(container), "Sysctl=") || strings.Contains(string(container), "--sysctl") {
		t.Errorf("single-container output without sysctls changed:\n%s", container)
	}

	pod.Spec.Containers = []corev1.Container{
		{Name: "web", Image: "nginx:1.25"},
		{Name: "sidecar", Image: "busybox:1.36"},
	}
	files, err := quadlet.PodUnits(pod.Name, pod, "", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("PodUnits: %v", err)
	}
	for name, content := range files {
		if strings.Contains(string(content), "Sysctl=") || strings.Contains(string(content), "--sysctl") {
			t.Errorf("%s without sysctls changed:\n%s", name, content)
		}
	}
}

func TestSysctlRenderingValidatesAgain(t *testing.T) {
	pod := sysctlPod(false, false, corev1.Sysctl{Name: "vm.swappiness", Value: "10"})
	if _, err := quadlet.Container(pod.Name, pod, "", nil, nil, "", nil); err == nil {
		t.Fatal("Container accepted a non-namespaced sysctl")
	}
	pod.Spec.Containers = []corev1.Container{
		{Name: "web", Image: "nginx:1.25"},
		{Name: "sidecar", Image: "busybox:1.36"},
	}
	if _, err := quadlet.PodUnits(pod.Name, pod, "", nil, nil, "", nil); err == nil {
		t.Fatal("PodUnits accepted a non-namespaced sysctl")
	}
}
