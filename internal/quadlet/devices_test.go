package quadlet_test

import (
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"q8s/internal/quadlet"
)

const (
	testDeviceResource = "example.com/ttyUSB0"
	testDevicePath     = "/dev/ttyUSB0"
)

func devicePod(limits, requests corev1.ResourceList) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "radio", Namespace: "default"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name:      "app",
			Image:     "demo-app:1",
			Resources: corev1.ResourceRequirements{Limits: limits, Requests: requests},
		}}},
	}
}

func deviceQuantity(value string) corev1.ResourceList {
	return corev1.ResourceList{
		corev1.ResourceName(testDeviceResource): resource.MustParse(value),
	}
}

func TestContainerWithDevicesAddsConfiguredDevice(t *testing.T) {
	pod := devicePod(deviceQuantity("1"), nil)
	out, err := quadlet.ContainerWithDevices(pod.Name, pod, "", nil, nil, "", nil,
		map[string]string{testDeviceResource: testDevicePath})
	if err != nil {
		t.Fatalf("ContainerWithDevices: %v", err)
	}
	if !strings.Contains(string(out), "AddDevice="+testDevicePath+"\n") {
		t.Fatalf("rendered unit has no AddDevice:\n%s", out)
	}
}

func TestContainerWithDevicesUsesRequestsOnly(t *testing.T) {
	pod := devicePod(nil, deviceQuantity("1"))
	out, err := quadlet.ContainerWithDevices(pod.Name, pod, "", nil, nil, "", nil,
		map[string]string{testDeviceResource: testDevicePath})
	if err != nil {
		t.Fatalf("ContainerWithDevices: %v", err)
	}
	if !strings.Contains(string(out), "AddDevice="+testDevicePath+"\n") {
		t.Fatalf("a requests-only device was not rendered:\n%s", out)
	}
}

func TestContainerWithoutDeviceRequestRendersNoAddDevice(t *testing.T) {
	for _, tc := range []struct {
		name    string
		limits  corev1.ResourceList
		devices map[string]string
	}{
		{name: "no request", devices: map[string]string{testDeviceResource: testDevicePath}},
		{name: "unconfigured", limits: deviceQuantity("1")},
		{name: "quantity two", limits: deviceQuantity("2"), devices: map[string]string{testDeviceResource: testDevicePath}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := devicePod(tc.limits, nil)
			out, err := quadlet.ContainerWithDevices(pod.Name, pod, "", nil, nil, "", nil, tc.devices)
			if err != nil {
				t.Fatalf("ContainerWithDevices: %v", err)
			}
			if strings.Contains(string(out), "AddDevice=") {
				t.Fatalf("rendered an AddDevice for %s:\n%s", tc.name, out)
			}
		})
	}
}

func TestGPUDeviceStillRendersUnchanged(t *testing.T) {
	pod := devicePod(corev1.ResourceList{
		quadlet.GPULimitResource: resource.MustParse("1"),
	}, nil)
	old, err := quadlet.Container(pod.Name, pod, "", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("Container: %v", err)
	}
	withDevices, err := quadlet.ContainerWithDevices(pod.Name, pod, "", nil, nil, "", nil,
		map[string]string{string(quadlet.GPULimitResource): "/dev/not-a-gpu"})
	if err != nil {
		t.Fatalf("ContainerWithDevices: %v", err)
	}
	if string(old) != string(withDevices) {
		t.Fatalf("GPU render changed when a device map was passed:\nold:\n%s\nnew:\n%s", old, withDevices)
	}
	if !strings.Contains(string(withDevices), "AddDevice=nvidia.com/gpu=all\n") {
		t.Fatalf("GPU AddDevice is missing:\n%s", withDevices)
	}
}

func TestPodUnitsWithDevicesRendersInitAndAppContainers(t *testing.T) {
	device := deviceQuantity("1")
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "radio", Namespace: "default"},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{
				Name: "prepare", Image: "demo-app:1",
				Resources: corev1.ResourceRequirements{Limits: device},
			}},
			Containers: []corev1.Container{{
				Name: "app", Image: "demo-app:1",
				Resources: corev1.ResourceRequirements{Limits: device},
			}},
		},
	}
	files, err := quadlet.PodUnitsWithDevices(pod.Name, pod, "", nil, nil, "", nil,
		map[string]string{testDeviceResource: testDevicePath})
	if err != nil {
		t.Fatalf("PodUnitsWithDevices: %v", err)
	}
	for _, name := range []string{"default_radio_prepare.container", "default_radio_app.container"} {
		content := string(files[name])
		if !strings.Contains(content, "AddDevice="+testDevicePath+"\n") {
			t.Errorf("%s has no AddDevice:\n%s", name, content)
		}
	}
}

func TestJobAndCronJobRenderConfiguredDevice(t *testing.T) {
	device := deviceQuantity("1")
	devices := map[string]string{testDeviceResource: testDevicePath}
	spec := corev1.PodSpec{Containers: []corev1.Container{{
		Name: "app", Image: "demo-app:1",
		Resources: corev1.ResourceRequirements{Limits: device},
	}}}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "once", Namespace: "default"},
		Spec:       batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: spec}},
	}
	out, err := quadlet.JobContainerWithDevices(job.Name, job, "", nil, "", devices)
	if err != nil {
		t.Fatalf("JobContainerWithDevices: %v", err)
	}
	if !strings.Contains(string(out), "AddDevice="+testDevicePath+"\n") {
		t.Fatalf("Job unit has no AddDevice:\n%s", out)
	}

	cj := &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: "default"},
		Spec: batchv1.CronJobSpec{JobTemplate: batchv1.JobTemplateSpec{
			Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: spec}},
		}},
	}
	out, err = quadlet.CronContainerWithDevices(cj.Name, cj, "", nil, "", devices)
	if err != nil {
		t.Fatalf("CronContainerWithDevices: %v", err)
	}
	if !strings.Contains(string(out), "AddDevice="+testDevicePath+"\n") {
		t.Fatalf("CronJob unit has no AddDevice:\n%s", out)
	}
}

func TestValidateDevices(t *testing.T) {
	good := map[string]string{
		"example.com/ttyUSB0":     "/dev/ttyUSB0",
		"smarter-devices/ttyACM0": "/dev/serial/by-id/zigbee-stick",
	}
	if err := quadlet.ValidateDevices(good); err != nil {
		t.Fatalf("valid devices rejected: %v", err)
	}
	for _, tc := range []struct {
		name    string
		devices map[string]string
	}{
		{name: "no domain", devices: map[string]string{"ttyUSB0": "/dev/ttyUSB0"}},
		{name: "empty name", devices: map[string]string{"": "/dev/ttyUSB0"}},
		{name: "kubernetes namespace", devices: map[string]string{"kubernetes.io/ttyUSB0": "/dev/ttyUSB0"}},
		{name: "sub kubernetes namespace", devices: map[string]string{"demo.kubernetes.io/ttyUSB0": "/dev/ttyUSB0"}},
		{name: "requests prefix", devices: map[string]string{"requests.example.com/ttyUSB0": "/dev/ttyUSB0"}},
		{name: "relative path", devices: map[string]string{"example.com/ttyUSB0": "dev/ttyUSB0"}},
		{name: "outside dev", devices: map[string]string{"example.com/ttyUSB0": "/etc/passwd"}},
		{name: "not clean", devices: map[string]string{"example.com/ttyUSB0": "/dev/../dev/ttyUSB0"}},
		{name: "newline", devices: map[string]string{"example.com/ttyUSB0": "/dev/ttyUSB0\nAddDevice=/dev/sda"}},
		{name: "colon", devices: map[string]string{"example.com/ttyUSB0": "/dev/tty:USB0"}},
		{name: "space", devices: map[string]string{"example.com/ttyUSB0": "/dev/tty USB0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := quadlet.ValidateDevices(tc.devices); err == nil {
				t.Fatalf("invalid devices accepted: %v", tc.devices)
			}
		})
	}
}
