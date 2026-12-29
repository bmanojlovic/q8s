package server

import (
	"reflect"
	"sort"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"q8s/internal/store"
)

func TestTCPBackendAddressesFollowIngressBackendRules(t *testing.T) {
	st := store.New()
	s := &Server{config: Config{Store: st}}
	if _, err := st.CreateService(&corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "mail", Namespace: "default"},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": "mail"},
			Ports: []corev1.ServicePort{{
				Name:       "smtp",
				Port:       25,
				TargetPort: intstr.FromInt32(2525),
			}},
		},
	}); err != nil {
		t.Fatal(err)
	}

	pods := []*corev1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "mail-0", Namespace: "default", Labels: map[string]string{"app": "mail"}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: "mail", Image: "stalwart",
				Ports: []corev1.ContainerPort{{ContainerPort: 2525}},
			}}},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "mail-host", Namespace: "default", Labels: map[string]string{"app": "mail"}},
			Spec: corev1.PodSpec{
				HostNetwork: true,
				Containers: []corev1.Container{{
					Name: "mail", Image: "stalwart",
					Ports: []corev1.ContainerPort{{ContainerPort: 2525, HostPort: 20025, HostIP: "127.25.0.1"}},
				}},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "mail-terminal", Namespace: "default", Labels: map[string]string{"app": "mail"}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: "mail", Image: "stalwart",
				Ports: []corev1.ContainerPort{{ContainerPort: 2525}},
			}}},
		},
	}
	for _, pod := range pods {
		if _, err := st.CreatePod(pod); err != nil {
			t.Fatal(err)
		}
	}
	markPodReady(t, st, "default", "mail-0")
	markPodReady(t, st, "default", "mail-host")
	st.UpdatePodPhase("default", "mail-terminal", corev1.PodFailed, "")

	got := s.tcpBackendAddresses("default", "mail", 0, "smtp")
	want := []string{"mail-0.default:2525", "127.25.0.1:20025"}
	sort.Strings(got)
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("tcp backends = %v, want %v", got, want)
	}
}

func TestTCPBackendAddressesExternalName(t *testing.T) {
	st := store.New()
	s := &Server{config: Config{Store: st}}
	for name, ext := range map[string]string{"v4": "192.0.2.10", "dns": "backend.example.com", "v6": "2001:db8::10"} {
		if _, err := st.CreateService(&corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "edge"},
			Spec: corev1.ServiceSpec{
				Type:         corev1.ServiceTypeExternalName,
				ExternalName: ext,
				Ports:        []corev1.ServicePort{{Name: "https", Port: 443}},
			},
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		svc, portName string
		port          int32
		want          []string
	}{
		{"v4", "", 443, []string{"192.0.2.10:443"}},
		{"dns", "https", 0, []string{"backend.example.com:443"}},
		{"v6", "", 8443, []string{"[2001:db8::10]:8443"}},
		{"v4", "missing", 0, nil},
	} {
		if got := s.tcpBackendAddresses("edge", tc.svc, tc.port, tc.portName); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s port %d/%q: got %v, want %v", tc.svc, tc.port, tc.portName, got, tc.want)
		}
	}
}
