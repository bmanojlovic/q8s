package quadlet

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func hostAccessBoolPtr(v bool) *bool { return &v }

func TestHostAccessReasons(t *testing.T) {
	base := corev1.PodSpec{
		Containers: []corev1.Container{{Name: "main", Image: "nginx:1.25"}},
	}
	if got := HostAccessReasons(base, nil); len(got) != 0 {
		t.Fatalf("reasons = %v, want none", got)
	}

	cases := []struct {
		name        string
		spec        func(corev1.PodSpec) corev1.PodSpec
		annotations map[string]string
		want        string
	}{
		{
			name: "privileged container",
			spec: func(spec corev1.PodSpec) corev1.PodSpec {
				spec.Containers[0].SecurityContext = &corev1.SecurityContext{Privileged: hostAccessBoolPtr(true)}
				return spec
			},
			want: "spec.containers[0].securityContext.privileged",
		},
		{
			name: "privileged init container",
			spec: func(spec corev1.PodSpec) corev1.PodSpec {
				spec.InitContainers = []corev1.Container{{
					Name:            "init",
					Image:           "busybox",
					SecurityContext: &corev1.SecurityContext{Privileged: hostAccessBoolPtr(true)},
				}}
				return spec
			},
			want: "spec.initContainers[0].securityContext.privileged",
		},
		{
			name: "hostPID",
			spec: func(spec corev1.PodSpec) corev1.PodSpec {
				spec.HostPID = true
				return spec
			},
			want: "spec.hostPID",
		},
		{
			name: "hostIPC",
			spec: func(spec corev1.PodSpec) corev1.PodSpec {
				spec.HostIPC = true
				return spec
			},
			want: "spec.hostIPC",
		},
		{
			name: "hostNetwork",
			spec: func(spec corev1.PodSpec) corev1.PodSpec {
				spec.HostNetwork = true
				return spec
			},
			want: "spec.hostNetwork",
		},
		{
			name: "hostPath volume",
			spec: func(spec corev1.PodSpec) corev1.PodSpec {
				spec.Volumes = []corev1.Volume{{
					Name:         "host-root",
					VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/"}},
				}}
				return spec
			},
			want: "spec.volumes[0].hostPath",
		},
		{
			name: "hostUsers true",
			spec: func(spec corev1.PodSpec) corev1.PodSpec {
				spec.HostUsers = hostAccessBoolPtr(true)
				return spec
			},
			want: "spec.hostUsers",
		},
		{
			name: "unsafe net sysctl",
			spec: func(spec corev1.PodSpec) corev1.PodSpec {
				spec.SecurityContext = &corev1.PodSecurityContext{
					Sysctls: []corev1.Sysctl{{Name: "net.ipv4.tcp_rmem", Value: "4096 87380 6291456"}},
				}
				return spec
			},
			want: "spec.securityContext.sysctls[0]",
		},
		{
			name: "unsafe ipc sysctl with slash name",
			spec: func(spec corev1.PodSpec) corev1.PodSpec {
				spec.SecurityContext = &corev1.PodSecurityContext{
					Sysctls: []corev1.Sysctl{{Name: "kernel/shmmax", Value: "67108864"}},
				}
				return spec
			},
			want: "spec.securityContext.sysctls[0]",
		},
		{
			name:        "attach-all-networks true",
			annotations: map[string]string{AnnotationAttachAllNetworks: "true"},
			want:        "attach-all-networks",
		},
		{
			name:        "attach-all-networks 1",
			annotations: map[string]string{AnnotationAttachAllNetworks: "1"},
			want:        "attach-all-networks",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := *base.DeepCopy()
			if tc.spec != nil {
				spec = tc.spec(spec)
			}
			got := HostAccessReasons(spec, tc.annotations)
			if len(got) != 1 || got[0] != tc.want {
				t.Fatalf("reasons = %v, want [%s]", got, tc.want)
			}
		})
	}

	if got := HostAccessReasons(base, map[string]string{AnnotationAttachAllNetworks: "false"}); len(got) != 0 {
		t.Fatalf("attach-all-networks false produced reasons %v", got)
	}
	safe := *base.DeepCopy()
	safe.SecurityContext = &corev1.PodSecurityContext{
		Sysctls: []corev1.Sysctl{
			{Name: "net.ipv4.tcp_syncookies", Value: "1"},
			{Name: "kernel.shm_rmid_forced", Value: "1"},
		},
	}
	if got := HostAccessReasons(safe, nil); len(got) != 0 {
		t.Fatalf("safe sysctls produced reasons %v", got)
	}
	if got := HostAccessReasons(base, map[string]string{AnnotationAttachAllNetworks: "sometimes"}); len(got) != 0 {
		t.Fatalf("invalid attach-all-networks produced reasons %v", got)
	}
}

func TestHostAccessReasonsListsEveryHostPathVolume(t *testing.T) {
	spec := corev1.PodSpec{
		Containers: []corev1.Container{{Name: "main", Image: "busybox:1.36"}},
		Volumes: []corev1.Volume{
			{Name: "config", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			{Name: "host-root", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/"}}},
			{Name: "host-srv", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/srv"}}},
		},
	}
	got := HostAccessReasons(spec, nil)
	want := []string{"spec.volumes[1].hostPath", "spec.volumes[2].hostPath"}
	if len(got) != len(want) {
		t.Fatalf("reasons = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("reasons = %v, want %v", got, want)
		}
	}
}
