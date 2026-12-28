package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"q8s/internal/names"
	"q8s/internal/store"
	"q8s/internal/systemd"
	"q8s/pkg/install"
)

func one38PodSpec() corev1.PodSpec {
	return corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "busybox:1.36"}}}
}

func one38Pod() *corev1.Pod {
	return &corev1.Pod{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "default"},
		Spec:       one38PodSpec(),
	}
}

func one38Deployment(spec corev1.PodSpec) *appsv1.Deployment {
	return &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "default"},
		Spec: appsv1.DeploymentSpec{
			Replicas: defaultPtr(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "demo"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "demo"}},
				Spec:       spec,
			},
		},
	}
}

func one38Post(t *testing.T, srv *Server, path string, obj interface{}) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(obj)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return reviewRequest(t, srv, http.MethodPost, path, string(body))
}

func boolValue(v bool) *bool                                    { return &v }
func int32Value(v int32) *int32                                 { return &v }
func int64Value(v int64) *int64                                 { return &v }
func podNetworkValuePtr(v corev1.PodNetwork) *corev1.PodNetwork { return &v }

func TestKubernetes138RejectedPodFields(t *testing.T) {
	locations := []string{"/api/v1/namespaces/default/pods", "/apis/apps/v1/namespaces/default/deployments"}

	ocimode := corev1.CgroupMountModeReadOnly
	ociRef := "registry.example.com/profile@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	cases := []struct {
		name   string
		mutate func(*corev1.PodSpec)
		want   string
	}{
		{
			name: "secret defaultUser",
			mutate: func(s *corev1.PodSpec) {
				s.Volumes = []corev1.Volume{{Name: "creds", VolumeSource: corev1.VolumeSource{
					Secret: &corev1.SecretVolumeSource{SecretName: "demo-creds", DefaultUser: int64Value(1000)},
				}}}
			},
			want: "file ownership of projected volumes is not supported by q8s",
		},
		{
			name: "secret item user",
			mutate: func(s *corev1.PodSpec) {
				s.Volumes = []corev1.Volume{{Name: "creds", VolumeSource: corev1.VolumeSource{
					Secret: &corev1.SecretVolumeSource{SecretName: "demo-creds", Items: []corev1.KeyToPath{{Key: "token", Path: "token", User: int64Value(1000)}}},
				}}}
			},
			want: "file ownership of projected volumes is not supported by q8s",
		},
		{
			name: "configMap defaultUser",
			mutate: func(s *corev1.PodSpec) {
				s.Volumes = []corev1.Volume{{Name: "cfg", VolumeSource: corev1.VolumeSource{
					ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "demo-cfg"}, DefaultUser: int64Value(1000)},
				}}}
			},
			want: "file ownership of projected volumes is not supported by q8s",
		},
		{
			name: "configMap item user",
			mutate: func(s *corev1.PodSpec) {
				s.Volumes = []corev1.Volume{{Name: "cfg", VolumeSource: corev1.VolumeSource{
					ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "demo-cfg"}, Items: []corev1.KeyToPath{{Key: "a", Path: "a", User: int64Value(1000)}}},
				}}}
			},
			want: "file ownership of projected volumes is not supported by q8s",
		},
		{
			name: "downwardAPI defaultUser",
			mutate: func(s *corev1.PodSpec) {
				s.Volumes = []corev1.Volume{{Name: "down", VolumeSource: corev1.VolumeSource{
					DownwardAPI: &corev1.DownwardAPIVolumeSource{DefaultUser: int64Value(1000)},
				}}}
			},
			want: "file ownership of projected volumes is not supported by q8s",
		},
		{
			name: "downwardAPI item user",
			mutate: func(s *corev1.PodSpec) {
				s.Volumes = []corev1.Volume{{Name: "down", VolumeSource: corev1.VolumeSource{
					DownwardAPI: &corev1.DownwardAPIVolumeSource{Items: []corev1.DownwardAPIVolumeFile{{
						Path: "labels", User: int64Value(1000),
						FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.labels"},
					}}},
				}}}
			},
			want: "file ownership of projected volumes is not supported by q8s",
		},
		{
			name: "projected defaultUser",
			mutate: func(s *corev1.PodSpec) {
				s.Volumes = []corev1.Volume{{Name: "proj", VolumeSource: corev1.VolumeSource{
					Projected: &corev1.ProjectedVolumeSource{DefaultUser: int64Value(1000), Sources: []corev1.VolumeProjection{{
						ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "demo-cfg"}},
					}}},
				}}}
			},
			want: "file ownership of projected volumes is not supported by q8s",
		},
		{
			name: "projected secret item user",
			mutate: func(s *corev1.PodSpec) {
				s.Volumes = []corev1.Volume{{Name: "proj", VolumeSource: corev1.VolumeSource{
					Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{{
						Secret: &corev1.SecretProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "demo-creds"}, Items: []corev1.KeyToPath{{Key: "token", Path: "token", User: int64Value(1000)}}},
					}}},
				}}}
			},
			want: "file ownership of projected volumes is not supported by q8s",
		},
		{
			name: "projected configMap item user",
			mutate: func(s *corev1.PodSpec) {
				s.Volumes = []corev1.Volume{{Name: "proj", VolumeSource: corev1.VolumeSource{
					Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{{
						ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "demo-cfg"}, Items: []corev1.KeyToPath{{Key: "a", Path: "a", User: int64Value(1000)}}},
					}}},
				}}}
			},
			want: "file ownership of projected volumes is not supported by q8s",
		},
		{
			name: "projected downwardAPI item user",
			mutate: func(s *corev1.PodSpec) {
				s.Volumes = []corev1.Volume{{Name: "proj", VolumeSource: corev1.VolumeSource{
					Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{{
						DownwardAPI: &corev1.DownwardAPIProjection{Items: []corev1.DownwardAPIVolumeFile{{
							Path: "labels", User: int64Value(1000),
							FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.labels"},
						}}},
					}}},
				}}}
			},
			want: "file ownership of projected volumes is not supported by q8s",
		},
		{
			name: "serviceAccountToken user",
			mutate: func(s *corev1.PodSpec) {
				s.Volumes = []corev1.Volume{{Name: "proj", VolumeSource: corev1.VolumeSource{
					Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{{
						ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "token", User: int64Value(1000)},
					}}},
				}}}
			},
			want: "file ownership of projected volumes is not supported by q8s",
		},
		{
			name: "clusterTrustBundle user",
			mutate: func(s *corev1.PodSpec) {
				s.Volumes = []corev1.Volume{{Name: "proj", VolumeSource: corev1.VolumeSource{
					Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{{
						ClusterTrustBundle: &corev1.ClusterTrustBundleProjection{Path: "ca.crt", User: int64Value(1000)},
					}}},
				}}}
			},
			want: "file ownership of projected volumes is not supported by q8s",
		},
		{
			name: "podCertificate user",
			mutate: func(s *corev1.PodSpec) {
				s.Volumes = []corev1.Volume{{Name: "proj", VolumeSource: corev1.VolumeSource{
					Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{{
						PodCertificate: &corev1.PodCertificateProjection{SignerName: "example.com/signer", KeyType: "ED25519", User: int64Value(1000)},
					}}},
				}}}
			},
			want: "file ownership of projected volumes is not supported by q8s",
		},
		{
			name: "container cgroupOptions",
			mutate: func(s *corev1.PodSpec) {
				s.Containers[0].SecurityContext = &corev1.SecurityContext{CgroupOptions: &corev1.CgroupOptions{MountMode: &ocimode}}
			},
			want: "cgroupOptions is not supported by q8s",
		},
		{
			name: "init cgroupOptions",
			mutate: func(s *corev1.PodSpec) {
				s.InitContainers = []corev1.Container{{Name: "init", Image: "busybox:1.36", SecurityContext: &corev1.SecurityContext{CgroupOptions: &corev1.CgroupOptions{MountMode: &ocimode}}}}
			},
			want: "cgroupOptions is not supported by q8s",
		},
		{
			name: "pod seccomp OCI type",
			mutate: func(s *corev1.PodSpec) {
				s.SecurityContext = &corev1.PodSecurityContext{SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeOCI}}
			},
			want: "OCI seccomp profiles are not supported by q8s",
		},
		{
			name: "container seccomp OCI type",
			mutate: func(s *corev1.PodSpec) {
				s.Containers[0].SecurityContext = &corev1.SecurityContext{SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeOCI}}
			},
			want: "OCI seccomp profiles are not supported by q8s",
		},
		{
			name: "container seccomp OCI ref",
			mutate: func(s *corev1.PodSpec) {
				s.Containers[0].SecurityContext = &corev1.SecurityContext{SeccompProfile: &corev1.SeccompProfile{
					Type: corev1.SeccompProfileTypeRuntimeDefault,
					OCI:  &corev1.SecurityProfileOCI{Ref: ociRef},
				}}
			},
			want: "OCI seccomp profiles are not supported by q8s",
		},
		{
			name: "evictionResponders",
			mutate: func(s *corev1.PodSpec) {
				s.EvictionResponders = []corev1.EvictionResponder{{Name: "example.com/evict", Priority: int32Value(100)}}
			},
			want: "evictionResponders is not supported by q8s",
		},
		{
			name: "invalid podNetwork",
			mutate: func(s *corev1.PodSpec) {
				s.PodNetwork = podNetworkValuePtr(corev1.PodNetwork("Bogus"))
			},
			want: "must be Default or Isolated",
		},
		{
			name: "podNetwork with hostNetwork",
			mutate: func(s *corev1.PodSpec) {
				s.HostNetwork = true
				s.PodNetwork = podNetworkValuePtr(corev1.PodNetworkDefault)
			},
			want: "podNetwork must be unset when hostNetwork is true",
		},
		{
			name: "isolated with hostPort",
			mutate: func(s *corev1.PodSpec) {
				s.PodNetwork = podNetworkValuePtr(corev1.PodNetworkIsolated)
				s.Containers[0].Ports = []corev1.ContainerPort{{ContainerPort: 8080, HostPort: 8080}}
			},
			want: "hostPort is not allowed when podNetwork is Isolated",
		},
		{
			name: "isolated with liveness httpGet",
			mutate: func(s *corev1.PodSpec) {
				s.PodNetwork = podNetworkValuePtr(corev1.PodNetworkIsolated)
				s.Containers[0].LivenessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Port: intstr.FromInt32(8080)}}}
			},
			want: "httpGet probes are not allowed when podNetwork is Isolated",
		},
		{
			name: "isolated with readiness httpGet",
			mutate: func(s *corev1.PodSpec) {
				s.PodNetwork = podNetworkValuePtr(corev1.PodNetworkIsolated)
				s.Containers[0].ReadinessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Port: intstr.FromInt32(8080)}}}
			},
			want: "httpGet probes are not allowed when podNetwork is Isolated",
		},
		{
			name: "isolated with lifecycle httpGet",
			mutate: func(s *corev1.PodSpec) {
				s.PodNetwork = podNetworkValuePtr(corev1.PodNetworkIsolated)
				s.Containers[0].Lifecycle = &corev1.Lifecycle{PreStop: &corev1.LifecycleHandler{HTTPGet: &corev1.HTTPGetAction{Port: intstr.FromInt32(8080)}}}
			},
			want: "httpGet lifecycle handlers are not allowed when podNetwork is Isolated",
		},
		{
			name: "hostCgroupNamespace true with hostUsers false",
			mutate: func(s *corev1.PodSpec) {
				s.HostUsers = boolValue(false)
				s.Containers[0].HostCgroupNamespace = boolValue(true)
			},
			want: "must not be true when spec.hostUsers is false",
		},
		{
			name: "init hostCgroupNamespace true with hostUsers false",
			mutate: func(s *corev1.PodSpec) {
				s.HostUsers = boolValue(false)
				s.InitContainers = []corev1.Container{{Name: "init", Image: "busybox:1.36", HostCgroupNamespace: boolValue(true)}}
			},
			want: "must not be true when spec.hostUsers is false",
		},
		{
			name: "bindMountOptions invalid",
			mutate: func(s *corev1.PodSpec) {
				s.Volumes = []corev1.Volume{{Name: "scratch", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
				s.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "scratch", MountPath: "/scratch", BindMountOptions: []string{"exec"}}}
			},
			want: "bindMountOptions must be one of noexec, nodev, nosuid",
		},
		{
			name: "bindMountOptions duplicate",
			mutate: func(s *corev1.PodSpec) {
				s.Volumes = []corev1.Volume{{Name: "scratch", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
				s.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "scratch", MountPath: "/scratch", BindMountOptions: []string{"noexec", "noexec"}}}
			},
			want: "Duplicate value",
		},
		{
			name: "bindMountOptions image volume",
			mutate: func(s *corev1.PodSpec) {
				s.Volumes = []corev1.Volume{{Name: "image", VolumeSource: corev1.VolumeSource{Image: &corev1.ImageVolumeSource{Reference: "example.com/demo:1", PullPolicy: corev1.PullIfNotPresent}}}}
				s.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "image", MountPath: "/image", BindMountOptions: []string{"noexec"}}}
			},
			want: "bindMountOptions is not supported with image volumes",
		},
		{
			name: "emptyDir mode out of range",
			mutate: func(s *corev1.PodSpec) {
				s.Volumes = []corev1.Volume{{Name: "scratch", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Mode: int32Value(02000)}}}}
				s.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "scratch", MountPath: "/scratch"}}
			},
			want: "must be between 0 and 01777",
		},
		{
			name: "emptyDir mode on dev shm",
			mutate: func(s *corev1.PodSpec) {
				s.Volumes = []corev1.Volume{{Name: "shm", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory, Mode: int32Value(0755)}}}}
				s.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "shm", MountPath: "/dev/shm"}}
			},
			want: "memory-backed emptyDir mounted at /dev/shm",
		},
		{
			name: "probe HTTP2",
			mutate: func(s *corev1.PodSpec) {
				proto := corev1.HTTPProtocolHTTP2
				s.Containers[0].LivenessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Port: intstr.FromInt32(8080), Protocol: &proto}}}
			},
			want: "cannot guarantee HTTP/2",
		},
		{
			name: "lifecycle HTTP2",
			mutate: func(s *corev1.PodSpec) {
				proto := corev1.HTTPProtocolHTTP2
				s.Containers[0].Lifecycle = &corev1.Lifecycle{PostStart: &corev1.LifecycleHandler{HTTPGet: &corev1.HTTPGetAction{Port: intstr.FromInt32(8080), Protocol: &proto}}}
			},
			want: "cannot guarantee HTTP/2",
		},
		{
			name: "probe unknown protocol",
			mutate: func(s *corev1.PodSpec) {
				proto := corev1.HTTPProtocol("HTTP3")
				s.Containers[0].ReadinessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Port: intstr.FromInt32(8080), Protocol: &proto}}}
			},
			want: "only HTTP1 is supported",
		},
	}

	for _, tc := range cases {
		for _, path := range locations {
			name := tc.name
			if strings.Contains(path, "deployments") {
				name += " deployment"
			} else {
				name += " pod"
			}
			t.Run(name, func(t *testing.T) {
				srv, _ := newReviewServer(t)
				spec := one38PodSpec()
				tc.mutate(&spec)
				var obj interface{} = one38Pod()
				obj.(*corev1.Pod).Spec = spec
				if strings.Contains(path, "deployments") {
					obj = one38Deployment(spec)
				}
				rec := one38Post(t, srv, path, obj)
				code, msg := reviewStatus(t, rec)
				if code != http.StatusUnprocessableEntity {
					t.Fatalf("status = %d, want 422 (body %s)", code, rec.Body.String())
				}
				if !strings.Contains(msg, tc.want) {
					t.Fatalf("message = %q, want substring %q", msg, tc.want)
				}
			})
		}
	}
}

func TestKubernetes138RejectedEphemeralField(t *testing.T) {
	pod := one38Pod()
	spec := &pod.Spec
	err := validateNewEphemeralContainer(spec, nil, 0, corev1.EphemeralContainer{
		EphemeralContainerCommon: corev1.EphemeralContainerCommon{
			Name: "debug", Image: "busybox:1.36", HostCgroupNamespace: boolValue(true),
		},
	})
	if err == nil || !strings.Contains(err.Error(), "hostCgroupNamespace") {
		t.Fatalf("ephemeral hostCgroupNamespace error = %v", err)
	}
	err = validateNewEphemeralContainer(spec, nil, 0, corev1.EphemeralContainer{
		EphemeralContainerCommon: corev1.EphemeralContainerCommon{
			Name: "debug", Image: "busybox:1.36",
			SecurityContext: &corev1.SecurityContext{CgroupOptions: &corev1.CgroupOptions{}},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "cgroupOptions") {
		t.Fatalf("ephemeral cgroupOptions error = %v", err)
	}
	err = validateNewEphemeralContainer(spec, nil, 0, corev1.EphemeralContainer{
		EphemeralContainerCommon: corev1.EphemeralContainerCommon{
			Name: "debug", Image: "busybox:1.36",
			SecurityContext: &corev1.SecurityContext{SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeOCI}},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "OCI seccomp") {
		t.Fatalf("ephemeral seccomp OCI error = %v", err)
	}
}

func TestKubernetes138SchedulingRejected(t *testing.T) {
	t.Run("deployment", func(t *testing.T) {
		srv, _ := newReviewServer(t)
		dep := one38Deployment(one38PodSpec())
		dep.Spec.Scheduling = &appsv1.DeploymentSchedulingConfiguration{}
		rec := one38Post(t, srv, "/apis/apps/v1/namespaces/default/deployments", dep)
		code, msg := reviewStatus(t, rec)
		if code != http.StatusUnprocessableEntity || !strings.Contains(msg, "scheduling is not supported by q8s") {
			t.Fatalf("status = %d message = %q", code, msg)
		}
	})
	t.Run("job", func(t *testing.T) {
		srv, _ := newReviewServer(t)
		job := &batchv1.Job{
			TypeMeta:   metav1.TypeMeta{APIVersion: "batch/v1", Kind: "Job"},
			ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "default"},
			Spec: batchv1.JobSpec{
				Scheduling: &batchv1.JobSchedulingConfiguration{},
				Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers:    []corev1.Container{{Name: "app", Image: "busybox:1.36"}},
				}},
			},
		}
		rec := one38Post(t, srv, "/apis/batch/v1/namespaces/default/jobs", job)
		code, msg := reviewStatus(t, rec)
		if code != http.StatusUnprocessableEntity || !strings.Contains(msg, "scheduling is not supported by q8s") {
			t.Fatalf("status = %d message = %q", code, msg)
		}
	})
}

func TestPodNetworkImmutableOnPodUpdate(t *testing.T) {
	srv, _ := newReviewServer(t)
	pod := one38Pod()
	pod.Spec.PodNetwork = podNetworkValuePtr(corev1.PodNetworkIsolated)
	rec := one38Post(t, srv, "/api/v1/namespaces/default/pods", pod)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d: %s", rec.Code, rec.Body.String())
	}
	rec = reviewRequest(t, srv, http.MethodPatch, "/api/v1/namespaces/default/pods/demo", `{"spec":{"podNetwork":"Default"}}`)
	code, msg := reviewStatus(t, rec)
	if code != http.StatusUnprocessableEntity || !strings.Contains(msg, "field is immutable") || !strings.Contains(msg, "spec.podNetwork") {
		t.Fatalf("patch status = %d message = %q", code, msg)
	}
}

func TestIsolatedPodHasNoPodIPOrEndpoints(t *testing.T) {
	srv, st := newReviewServer(t)
	pod := one38Pod()
	pod.Labels = map[string]string{"app": "demo"}
	pod.Spec.PodNetwork = podNetworkValuePtr(corev1.PodNetworkIsolated)
	rec := one38Post(t, srv, "/api/v1/namespaces/default/pods", pod)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d: %s", rec.Code, rec.Body.String())
	}
	var created corev1.Pod
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode pod: %v", err)
	}
	if created.Status.PodIP != "" || len(created.Status.PodIPs) != 0 {
		t.Fatalf("isolated pod status addresses = %q %v", created.Status.PodIP, created.Status.PodIPs)
	}

	svc := &corev1.Service{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "default"},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": "demo"},
			Ports:    []corev1.ServicePort{{Port: 80, TargetPort: intstr.FromInt32(8080)}},
		},
	}
	if _, err := st.CreateService(svc); err != nil {
		t.Fatalf("create service: %v", err)
	}
	endpoints := srv.derivedEndpoints("default")
	for _, ep := range endpoints {
		if ep.Name == "demo" && len(ep.Pods) != 0 {
			t.Fatalf("isolated pod appeared in endpoints: %+v", ep.Pods)
		}
	}

	// A stale address on an isolated pod is ignored by the endpoint builder.
	stale := created.DeepCopy()
	stale.Status.PodIP = "192.0.2.10"
	stale.Status.PodIPs = []corev1.PodIP{{IP: "192.0.2.10"}}
	if _, err := st.UpdatePod(stale); err != nil {
		t.Fatalf("update pod: %v", err)
	}
	for _, ep := range srv.derivedEndpoints("default") {
		if ep.Name == "demo" && len(ep.Pods) != 0 {
			t.Fatalf("isolated pod with stale address appeared in endpoints: %+v", ep.Pods)
		}
	}
}

func TestNodeRunningInUserNamespace(t *testing.T) {
	srv, _ := newReviewServer(t)
	for _, tc := range []struct {
		name string
		mode systemd.Mode
		want bool
	}{
		{"rootless", systemd.ModeRootless, true},
		{"rootful", systemd.ModeRootful, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv.config.Mode = tc.mode
			node := srv.nodeObject()
			got := node.Status.NodeInfo.RunningInUserNamespace
			if got == nil {
				t.Fatal("runningInUserNamespace is nil")
			}
			if *got != tc.want {
				t.Fatalf("runningInUserNamespace = %v, want %v", *got, tc.want)
			}
		})
	}
}

func TestHostCgroupNamespaceIsHostAccessInPodSecurity(t *testing.T) {
	srv, st := newPodSecurityTestServer(t, install.PodSecurityConfig{})
	createPodSecurityNamespace(t, st, "team", nil)
	pod := hostAccessPod("host-cgroup", "team")
	pod.Spec.Containers[0].HostCgroupNamespace = boolValue(true)
	result := srv.evaluatePodSecurity("team", &pod.ObjectMeta, &pod.Spec)
	if result.Enforce == nil {
		t.Fatal("baseline allowed hostCgroupNamespace=true")
	}
	if got := result.Enforce.forbidden(); !strings.Contains(got, "hostCgroupNamespace=true") {
		t.Fatalf("forbidden = %q, want hostCgroupNamespace=true", got)
	}
}

func TestEmptyDirModeHook(t *testing.T) {
	st := store.New()
	pod := one38Pod()
	pod.Spec.Volumes = []corev1.Volume{{
		Name:         "scratch",
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Mode: int32Value(01750)}},
	}}
	pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "scratch", MountPath: "/scratch"}}
	if _, err := st.CreatePod(pod); err != nil {
		t.Fatalf("create pod: %v", err)
	}
	mountDir := t.TempDir()
	var calls [][]string
	fakePodman := func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, append([]string(nil), args...))
		if len(args) >= 2 && args[0] == "volume" && args[1] == "inspect" {
			return []byte(mountDir + "\n"), nil
		}
		return nil, nil
	}
	srv := hookTestServer(t, st, fakeHookPeers{}, fakePodman, systemd.ModeRootful)
	target, err := srv.hookTargetForRef(names.UnitRef{Object: names.KindPod, Namespace: "default", Name: "demo"})
	if err != nil {
		t.Fatalf("hook target: %v", err)
	}
	if err := srv.ensureEmptyDirModes(context.Background(), target); err != nil {
		t.Fatalf("ensureEmptyDirModes: %v", err)
	}
	info, err := os.Stat(mountDir)
	if err != nil {
		t.Fatalf("stat mountpoint: %v", err)
	}
	if info.Mode().Perm() != 0750 || info.Mode()&os.ModeSticky == 0 {
		t.Fatalf("mountpoint mode = %v, want sticky 0750", info.Mode())
	}
	var create, inspect bool
	for _, call := range calls {
		if len(call) >= 4 && call[0] == "volume" && call[1] == "create" && call[3] == "q8s_default_demo_scratch" {
			create = true
		}
		if len(call) >= 5 && call[0] == "volume" && call[1] == "inspect" && call[4] == "q8s_default_demo_scratch" {
			inspect = true
		}
	}
	if !create || !inspect {
		t.Fatalf("podman calls = %v, want volume create and inspect", calls)
	}

	// Rootless uses podman unshare chmod on the volume mountpoint.
	calls = nil
	srv.config.Mode = systemd.ModeRootless
	if err := srv.ensureEmptyDirModes(context.Background(), target); err != nil {
		t.Fatalf("rootless ensureEmptyDirModes: %v", err)
	}
	foundChmod := false
	for _, call := range calls {
		if len(call) >= 4 && call[0] == "unshare" && call[1] == "chmod" && call[2] == "1750" && call[3] == mountDir {
			foundChmod = true
		}
	}
	if !foundChmod {
		t.Fatalf("rootless calls = %v, want unshare chmod 1750 %s", calls, mountDir)
	}
}
