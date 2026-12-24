package quadlet_test

import (
	"reflect"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"q8s/internal/quadlet"
)

func addHostLines(content string) []string {
	var lines []string
	for _, line := range strings.Split(content, "\n") {
		if strings.HasPrefix(line, "AddHost=") {
			lines = append(lines, line)
		}
	}
	return lines
}

func assertAddHostLines(t *testing.T, content string, want []string) {
	t.Helper()
	got := addHostLines(content)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("AddHost lines = %#v, want %#v\ncontent:\n%s", got, want, content)
	}
}

func TestContainerRendersUserHostAliasesInOrder(t *testing.T) {
	pod := simplePod("default", "app", "example.com/app:1")
	pod.Spec.HostAliases = []corev1.HostAlias{
		{IP: "192.0.2.10", Hostnames: []string{"web.example.com", "api.example.com"}},
		{IP: "2001:db8::1", Hostnames: []string{"db.example.com"}},
	}

	out := mustContainer(t, pod, "")
	assertAddHostLines(t, out, []string{
		"AddHost=web.example.com:192.0.2.10",
		"AddHost=api.example.com:192.0.2.10",
		"AddHost=db.example.com:2001:db8::1",
	})
}

func TestContainerRendersIPv6HostAliases(t *testing.T) {
	for _, ip := range []string{"::1", "2001:db8::1"} {
		t.Run(ip, func(t *testing.T) {
			pod := simplePod("default", "app", "example.com/app:1")
			pod.Spec.HostAliases = []corev1.HostAlias{{IP: ip, Hostnames: []string{"db.example.com"}}}

			out := mustContainer(t, pod, "")
			assertAddHostLines(t, out, []string{"AddHost=db.example.com:" + ip})
		})
	}
}

func TestDeploymentTemplateRendersUserHostAliases(t *testing.T) {
	pod := simplePod("default", "dep-0", "example.com/app:1")
	pod.OwnerReferences = []metav1.OwnerReference{{Kind: "Deployment", Name: "dep", APIVersion: "apps/v1"}}
	pod.Spec.HostAliases = []corev1.HostAlias{{IP: "192.0.2.20", Hostnames: []string{"dep.example.com"}}}

	out := mustContainer(t, pod, "")
	assertAddHostLines(t, out, []string{"AddHost=dep.example.com:192.0.2.20"})
}

func TestJobContainerRendersUserHostAliases(t *testing.T) {
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "job", Namespace: "default"},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			HostAliases: []corev1.HostAlias{
				{IP: "192.0.2.30", Hostnames: []string{"job.example.com", "job-api.example.com"}},
				{IP: "2001:db8::30", Hostnames: []string{"job-db.example.com"}},
			},
			Containers: []corev1.Container{{Name: "worker", Image: "example.com/worker:1"}},
		}}},
	}

	b, err := quadlet.JobContainer(job.Name, job, "", nil, "")
	if err != nil {
		t.Fatalf("JobContainer: %v", err)
	}
	assertAddHostLines(t, string(b), []string{
		"AddHost=job.example.com:192.0.2.30",
		"AddHost=job-api.example.com:192.0.2.30",
		"AddHost=job-db.example.com:2001:db8::30",
	})
}

func TestCronJobContainerRendersUserHostAliases(t *testing.T) {
	cj := &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "cron", Namespace: "default"},
		Spec: batchv1.CronJobSpec{
			Schedule: "0 3 * * *",
			JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{
				Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
					HostAliases: []corev1.HostAlias{{IP: "192.0.2.40", Hostnames: []string{"cron.example.com"}}},
					Containers:  []corev1.Container{{Name: "task", Image: "example.com/task:1"}},
				}},
			}},
		},
	}

	b, err := quadlet.CronContainer(cj.Name, cj, "", nil, "")
	if err != nil {
		t.Fatalf("CronContainer: %v", err)
	}
	assertAddHostLines(t, string(b), []string{"AddHost=cron.example.com:192.0.2.40"})
}

func TestPodUnitsRendersUserHostAliasesOnlyOnPod(t *testing.T) {
	pod := simplePod("default", "app", "example.com/app:1")
	pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{Name: "side", Image: "example.com/side:1"})
	pod.Spec.HostAliases = []corev1.HostAlias{
		{IP: "192.0.2.50", Hostnames: []string{"app.example.com", "app-api.example.com"}},
		{IP: "2001:db8::50", Hostnames: []string{"app-db.example.com"}},
	}

	files, err := quadlet.PodUnits(pod.Name, pod, "", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("PodUnits: %v", err)
	}
	podContent, ok := files["default_app.pod"]
	if !ok {
		t.Fatalf("PodUnits did not render default_app.pod: %v", files)
	}
	assertAddHostLines(t, string(podContent), []string{
		"AddHost=app.example.com:192.0.2.50",
		"AddHost=app-api.example.com:192.0.2.50",
		"AddHost=app-db.example.com:2001:db8::50",
	})
	for name, content := range files {
		if strings.HasSuffix(name, ".container") && strings.Contains(string(content), "AddHost=") {
			t.Fatalf("%s must not carry the pod's AddHost lines:\n%s", name, content)
		}
	}
}

func TestUserHostAliasesComeBeforeInternalAliases(t *testing.T) {
	pod := simplePod("default", "hostnet", "example.com/app:1")
	pod.Spec.HostNetwork = true
	pod.Spec.DNSPolicy = corev1.DNSClusterFirstWithHostNet
	pod.Spec.HostAliases = []corev1.HostAlias{{
		IP:        "192.0.2.60",
		Hostnames: []string{"web", "custom.example.com"},
	}}
	internal := quadlet.WorkloadMount{HostAliases: []quadlet.HostAlias{{
		IP:    "127.53.1.10",
		Names: []string{"web", "web.default"},
	}}}

	out, err := quadlet.Container(pod.Name, pod, "", nil, nil, "", nil, internal)
	if err != nil {
		t.Fatalf("Container: %v", err)
	}
	// The duplicate "web" keeps both lines, and the user's line comes first.
	assertAddHostLines(t, string(out), []string{
		"AddHost=web:192.0.2.60",
		"AddHost=custom.example.com:192.0.2.60",
		"AddHost=web:127.53.1.10",
		"AddHost=web.default:127.53.1.10",
	})
}

func TestPodUnitsHostNetworkCarriesUserThenInternalAliasesOnPod(t *testing.T) {
	pod := simplePod("default", "hostnet", "example.com/app:1")
	pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{Name: "side", Image: "example.com/side:1"})
	pod.Spec.HostNetwork = true
	pod.Spec.DNSPolicy = corev1.DNSClusterFirstWithHostNet
	pod.Spec.HostAliases = []corev1.HostAlias{{IP: "192.0.2.70", Hostnames: []string{"web"}}}
	internal := quadlet.WorkloadMount{HostAliases: []quadlet.HostAlias{{
		IP:    "127.53.1.10",
		Names: []string{"web", "web.default"},
	}}}

	files, err := quadlet.PodUnits(pod.Name, pod, "", nil, nil, "", nil, internal)
	if err != nil {
		t.Fatalf("PodUnits: %v", err)
	}
	assertAddHostLines(t, string(files["default_hostnet.pod"]), []string{
		"AddHost=web:192.0.2.70",
		"AddHost=web:127.53.1.10",
		"AddHost=web.default:127.53.1.10",
	})
	for name, content := range files {
		if strings.HasSuffix(name, ".container") && strings.Contains(string(content), "AddHost=") {
			t.Fatalf("%s must not carry AddHost lines when the pod has user aliases:\n%s", name, content)
		}
	}
}

func TestEmptyUserHostAliasesRenderNothing(t *testing.T) {
	pod := simplePod("default", "app", "example.com/app:1")
	before := mustContainer(t, pod, "")

	pod.Spec.HostAliases = []corev1.HostAlias{}
	after := mustContainer(t, pod, "")
	if before != after {
		t.Fatalf("empty hostAliases changed the rendered unit:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	if strings.Contains(after, "AddHost=") {
		t.Fatalf("empty hostAliases rendered an AddHost line:\n%s", after)
	}

	shaped := simplePod("default", "app", "example.com/app:1")
	shaped.Spec.Containers = append(shaped.Spec.Containers, corev1.Container{Name: "side", Image: "example.com/side:1"})
	beforeFiles, err := quadlet.PodUnits(shaped.Name, shaped, "", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("PodUnits: %v", err)
	}
	shaped.Spec.HostAliases = []corev1.HostAlias{}
	afterFiles, err := quadlet.PodUnits(shaped.Name, shaped, "", nil, nil, "", nil)
	if err != nil {
		t.Fatalf("PodUnits: %v", err)
	}
	if !reflect.DeepEqual(beforeFiles, afterFiles) {
		t.Fatalf("empty hostAliases changed the pod files:\nbefore: %#v\nafter: %#v", beforeFiles, afterFiles)
	}
}

func TestContainerRejectsInvalidUserHostAliases(t *testing.T) {
	for _, tc := range []struct {
		name  string
		alias corev1.HostAlias
	}{
		{name: "bad IP", alias: corev1.HostAlias{IP: "not-an-ip", Hostnames: []string{"app.example.com"}}},
		{name: "empty IP", alias: corev1.HostAlias{IP: "", Hostnames: []string{"app.example.com"}}},
		{name: "IP with zone", alias: corev1.HostAlias{IP: "fe80::1%eth0", Hostnames: []string{"app.example.com"}}},
		{name: "IP with whitespace", alias: corev1.HostAlias{IP: " 192.0.2.1", Hostnames: []string{"app.example.com"}}},
		{name: "no hostnames", alias: corev1.HostAlias{IP: "192.0.2.1"}},
		{name: "empty hostname", alias: corev1.HostAlias{IP: "192.0.2.1", Hostnames: []string{""}}},
		{name: "uppercase hostname", alias: corev1.HostAlias{IP: "192.0.2.1", Hostnames: []string{"App.Example.com"}}},
		{name: "newline hostname", alias: corev1.HostAlias{IP: "192.0.2.1", Hostnames: []string{"app.example.com\n[Service]\nExecStartPre=/bin/evil"}}},
		{name: "equals hostname", alias: corev1.HostAlias{IP: "192.0.2.1", Hostnames: []string{"app.example.com=evil"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := simplePod("default", "app", "example.com/app:1")
			pod.Spec.HostAliases = []corev1.HostAlias{tc.alias}
			if out, err := quadlet.Container(pod.Name, pod, "", nil, nil, "", nil); err == nil {
				t.Fatalf("Container accepted %+v:\n%s", tc.alias, out)
			}
		})
	}
}

func TestHostAliasesOnly(t *testing.T) {
	const base = "[Container]\nImage=example.com/app:1\nAddHost=web:192.0.2.10\nLabel=q8s.io/template-hash=aaaaaaaaaaaa\n"
	for _, tc := range []struct {
		name string
		old  string
		new  string
		want bool
	}{
		{
			name: "AddHost added",
			old:  "[Container]\nImage=example.com/app:1\nLabel=q8s.io/template-hash=aaaaaaaaaaaa\n",
			new:  base,
			want: true,
		},
		{
			name: "AddHost changed",
			old:  base,
			new:  strings.Replace(base, "AddHost=web:192.0.2.10", "AddHost=web:192.0.2.20", 1),
			want: true,
		},
		{
			name: "AddHost removed",
			old:  base,
			new:  "[Container]\nImage=example.com/app:1\nLabel=q8s.io/template-hash=aaaaaaaaaaaa\n",
			want: true,
		},
		{
			name: "another line changed",
			old:  base,
			new:  strings.Replace(base, "Image=example.com/app:1", "Image=example.com/app:2", 1),
			want: false,
		},
		{
			name: "template hash changed",
			old:  "[Container]\nImage=example.com/app:1\nAddHost=web:192.0.2.10\nLabel=q8s.io/template-hash=aaaaaaaaaaaa\n",
			new:  "[Container]\nImage=example.com/app:1\nAddHost=web:192.0.2.20\nLabel=q8s.io/template-hash=bbbbbbbbbbbb\n",
			want: false,
		},
		{
			name: "identical",
			old:  base,
			new:  base,
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := quadlet.HostAliasesOnly([]byte(tc.old), []byte(tc.new)); got != tc.want {
				t.Fatalf("HostAliasesOnly = %v, want %v\nold:\n%s\nnew:\n%s", got, tc.want, tc.old, tc.new)
			}
		})
	}
}

func TestAddHostEntriesIPv6(t *testing.T) {
	content := []byte("Image=example.com/app:1\n" +
		"AddHost=web:192.0.2.10\n" +
		"AddHost=db.example.com:2001:db8::1\n" +
		"AddHost=loopback:2001:db8::2\n")
	got := quadlet.AddHostEntries(content)
	want := []quadlet.AddHostEntry{
		{IP: "192.0.2.10", Name: "web"},
		{IP: "2001:db8::1", Name: "db.example.com"},
		{IP: "2001:db8::2", Name: "loopback"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("AddHostEntries = %#v, want %#v", got, want)
	}
}

func TestTemplateHashIgnoresServiceHostAliasesButNotUserAliases(t *testing.T) {
	pod := simplePod("default", "hostnet", "example.com/app:1")
	pod.Spec.HostNetwork = true
	pod.Spec.DNSPolicy = corev1.DNSClusterFirstWithHostNet
	hashOf := func(out string) string {
		for _, line := range strings.Split(out, "\n") {
			if strings.HasPrefix(line, "Label=q8s.io/template-hash=") {
				return line
			}
		}
		return ""
	}
	render := func(aliasIP string) string {
		out, err := quadlet.Container(pod.Name, pod, "", nil, nil, "", nil, quadlet.WorkloadMount{
			HostAliases: []quadlet.HostAlias{{IP: aliasIP, Names: []string{"web"}}},
		})
		if err != nil {
			t.Fatalf("Container: %v", err)
		}
		return string(out)
	}
	first := render("192.0.2.10")
	second := render("192.0.2.20")
	if first == second {
		t.Fatal("service alias change did not change the rendered unit")
	}
	if hashOf(first) == "" || hashOf(first) != hashOf(second) {
		t.Fatalf("service alias change changed the template hash: %q then %q", hashOf(first), hashOf(second))
	}

	pod.Spec.HostAliases = []corev1.HostAlias{{IP: "192.0.2.30", Hostnames: []string{"user.example.com"}}}
	userFirst := render("192.0.2.10")
	pod.Spec.HostAliases = []corev1.HostAlias{{IP: "192.0.2.31", Hostnames: []string{"user.example.com"}}}
	userSecond := render("192.0.2.10")
	if hashOf(userFirst) == hashOf(userSecond) {
		t.Fatalf("template hostAliases change kept template hash %q", hashOf(userFirst))
	}
}
