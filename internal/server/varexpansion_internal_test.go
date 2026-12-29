package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"q8s/internal/names"
	"q8s/internal/quadlet"
)

func varTestPod(ns, name string, c corev1.Container) *corev1.Pod {
	if c.Name == "" {
		c.Name = "app"
	}
	if c.Image == "" {
		c.Image = "example.com/demo:1"
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{c}},
	}
}

func renderResolvedPod(t *testing.T, srv *Server, pod *corev1.Pod) (string, string, *quadlet.SecretArgsRender) {
	t.Helper()
	resolved, envFile, secretArgs, err := srv.resolveEnvFrom(pod)
	if err != nil {
		t.Fatalf("resolveEnvFrom: %v", err)
	}
	content, err := quadlet.ContainerWithDevices(resolved.Name, resolved, srv.config.ConfigDir, nil, nil, envFile, nil, srv.config.Devices, srv.workloadMountWithSecretArgs(resolved.Namespace, &resolved.Spec, secretArgs))
	if err != nil {
		t.Fatalf("ContainerWithDevices: %v", err)
	}
	return string(content), envFile, secretArgs
}

func TestEnvExpansionOrderingAndSecretTaint(t *testing.T) {
	srv, _ := newEnvRefreshTestServer(t)
	createEnvTestConfigMap(t, srv.config.Store, "default", "cfg", map[string]string{
		"BASE": "base",
	})
	createEnvTestSecret(t, srv.config.Store, "default", "creds", map[string]string{
		"SECRET": "s3cr3t",
	})
	pod := varTestPod("default", "env-order", corev1.Container{
		EnvFrom: []corev1.EnvFromSource{
			{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "cfg"}}},
			{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "creds"}}},
		},
		Env: []corev1.EnvVar{
			{Name: "A", Value: "$(BASE)-a"},
			{Name: "B", Value: "$(A)-$(LATE)"},
			{Name: "LATE", Value: "late"},
			{Name: "VISIBLE", Value: "$(BASE)"},
			{Name: "TAINTED", Value: "pre-$(SECRET)-post"},
			{Name: "TAINTED2", Value: "$(TAINTED)-2"},
			{Name: "ESCAPED", Value: "$$(SECRET)"},
			{Name: "FROM_CM", ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "cfg"}, Key: "BASE",
			}}},
			{Name: "FROM_SEC", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "creds"}, Key: "SECRET",
			}}},
		},
	})
	unit, envFile, _ := renderResolvedPod(t, srv, pod)
	if strings.Contains(unit, "s3cr3t") {
		t.Fatalf("secret value leaked into unit:\n%s", unit)
	}
	for _, want := range []string{
		"Environment=A=base-a\n",
		"Environment=\"B=base-a-$$(LATE)\"\n",
		"Environment=LATE=late\n",
		"Environment=VISIBLE=base\n",
		"Environment=FROM_CM=base\n",
		`Environment="ESCAPED=$$(SECRET)"` + "\n",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("unit missing %q:\n%s", want, unit)
		}
	}
	for _, bad := range []string{"Environment=TAINTED=", "Environment=TAINTED2=", "Environment=FROM_SEC=", "Environment=SECRET="} {
		if strings.Contains(unit, bad) {
			t.Errorf("secret-derived env %q stayed in unit:\n%s", bad, unit)
		}
	}
	if envFile == "" {
		t.Fatal("expected env file")
	}
	content, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatalf("read env file: %v", err)
	}
	for _, want := range []string{
		"SECRET=s3cr3t\n",
		"TAINTED=pre-s3cr3t-post\n",
		"TAINTED2=pre-s3cr3t-post-2\n",
		"FROM_SEC=s3cr3t\n",
	} {
		if !strings.Contains(string(content), want) {
			t.Errorf("env file missing %q:\n%s", want, content)
		}
	}
	if strings.Contains(string(content), "ESCAPED=") || strings.Contains(string(content), "A=") {
		t.Errorf("non-secret env leaked into env file:\n%s", content)
	}
}

func TestSecretArgsRenderAndEnvFile(t *testing.T) {
	srv, _ := newEnvRefreshTestServer(t)
	secretValue := `pre "quoted" \ slash $HOME ${X} %n 'single'`
	createEnvTestSecret(t, srv.config.Store, "default", "creds", map[string]string{"TOKEN": secretValue})
	pod := varTestPod("default", "secret-args", corev1.Container{
		Command: []string{"/bin/demo", "--token=$(TOKEN)"},
		Args:    []string{"$(TOKEN)", "pre-$(TOKEN)-post", "$(PLAIN)-$(TOKEN)", "$HOME-$(TOKEN)"},
		Env: []corev1.EnvVar{
			{Name: "TOKEN", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "creds"}, Key: "TOKEN",
			}}},
			{Name: "PLAIN", Value: "plain"},
		},
	})
	unit, envFile, secretArgs := renderResolvedPod(t, srv, pod)
	if strings.Contains(unit, secretValue) || strings.Contains(unit, "pre \\\"quoted\\\"") {
		t.Fatalf("secret value leaked into unit:\n%s", unit)
	}
	for _, want := range []string{
		"Entrypoint=/bin/demo\n",
		"Exec=--token=${Q8S_ARG_0} ${Q8S_ARG_0} pre-${Q8S_ARG_0}-post plain-${Q8S_ARG_0} \"$$HOME-${Q8S_ARG_0}\"\n",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("unit missing %q:\n%s", want, unit)
		}
	}
	serviceIdx := strings.Index(unit, "\n[Service]\n")
	if serviceIdx < 0 {
		t.Fatalf("unit has no [Service] section:\n%s", unit)
	}
	service := unit[serviceIdx:]
	argsFile := filepath.Join(filepath.Dir(envFile), quadlet.ArgsEnvFileName("secret-args"))
	if !strings.Contains(service, "EnvironmentFile="+argsFile+"\n") {
		t.Errorf("unit [Service] missing args EnvironmentFile %s:\n%s", argsFile, unit)
	}
	if secretArgs == nil || secretArgs.File != argsFile {
		t.Errorf("secret args render = %+v, want file %s", secretArgs, argsFile)
	}
	info, err := os.Stat(argsFile)
	if err != nil {
		t.Fatalf("stat args env file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Fatalf("args env mode = %o, want 0600", perm)
	}
	data, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read args env file: %v", err)
	}
	wantArgs := "Q8S_ARG_0=\"pre \\\"quoted\\\" \\\\ slash $HOME ${X} %n 'single'\"\n"
	if string(data) != wantArgs {
		t.Errorf("args env content = %q, want %q", data, wantArgs)
	}
	envData, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatalf("read env file: %v", err)
	}
	if !strings.Contains(string(envData), "TOKEN="+secretValue+"\n") {
		t.Errorf("env file missing raw secret value:\n%s", envData)
	}
}

func TestSecretArgsOnlyArgsKeepsJSONEntrypoint(t *testing.T) {
	srv, _ := newEnvRefreshTestServer(t)
	createEnvTestSecret(t, srv.config.Store, "default", "creds", map[string]string{"TOKEN": "secret"})
	pod := varTestPod("default", "args-only-secret", corev1.Container{
		Command: []string{"/bin/my tool"},
		Args:    []string{"$(TOKEN)"},
		Env: []corev1.EnvVar{{Name: "TOKEN", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: "creds"}, Key: "TOKEN",
		}}}},
	})
	unit, _, _ := renderResolvedPod(t, srv, pod)
	if !strings.Contains(unit, `Entrypoint=["/bin/my tool"]`+"\n") {
		t.Errorf("command without secret refs did not keep JSON Entrypoint:\n%s", unit)
	}
	if !strings.Contains(unit, "Exec=${Q8S_ARG_0}\n") {
		t.Errorf("args secret ref missing from Exec=:\n%s", unit)
	}
}

func TestSecretArgsCommandValidation(t *testing.T) {
	srv, _ := newEnvRefreshTestServer(t)
	createEnvTestSecret(t, srv.config.Store, "default", "creds", map[string]string{"TOKEN": "secret"})
	secretRef := corev1.EnvVar{Name: "TOKEN", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: "creds"}, Key: "TOKEN",
	}}}
	t.Run("executable references secret", func(t *testing.T) {
		pod := varTestPod("default", "bad-command", corev1.Container{
			Command: []string{"$(TOKEN)", "arg"},
			Env:     []corev1.EnvVar{secretRef},
		})
		err := srv.validateCommandSecretRefs("default", "spec", &pod.Spec, downwardEnvFacts{})
		want := "spec.containers[0].command[0]: Unsupported value: the executable must not reference a Secret-derived variable on q8s"
		if err == nil || err.Error() != want {
			t.Fatalf("error = %v, want %q", err, want)
		}
	})
	t.Run("executable cannot be plain entrypoint", func(t *testing.T) {
		pod := varTestPod("default", "bad-entrypoint", corev1.Container{
			Command: []string{"/bin/my tool", "$(TOKEN)"},
			Env:     []corev1.EnvVar{secretRef},
		})
		err := srv.validateCommandSecretRefs("default", "spec", &pod.Spec, downwardEnvFacts{})
		if err == nil || !strings.HasPrefix(err.Error(), "spec.containers[0].command[0]: Unsupported value:") {
			t.Fatalf("error = %v, want command[0] unsupported value", err)
		}
	})
	t.Run("invalid args env value rejected without value leak", func(t *testing.T) {
		createEnvTestSecret(t, srv.config.Store, "default", "bad", map[string]string{"TOKEN": "line1\nline2"})
		pod := varTestPod("default", "bad-args-env", corev1.Container{
			Args: []string{"$(TOKEN)"},
			Env: []corev1.EnvVar{{Name: "TOKEN", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "bad"}, Key: "TOKEN",
			}}}},
		})
		_, _, _, err := srv.resolveEnvFrom(pod)
		if err == nil || !strings.Contains(err.Error(), "TOKEN") || !strings.Contains(err.Error(), "control characters") {
			t.Fatalf("error = %v, want control character error naming TOKEN", err)
		}
		if strings.Contains(err.Error(), "line1") || strings.Contains(err.Error(), "line2") {
			t.Fatalf("error leaked secret value: %v", err)
		}
	})
}

func TestArgsEnvRemovedWhenNoSecretReferences(t *testing.T) {
	srv, _ := newEnvRefreshTestServer(t)
	createEnvTestSecret(t, srv.config.Store, "default", "creds", map[string]string{"TOKEN": "secret"})
	pod := varTestPod("default", "remove-args-env", corev1.Container{
		Args: []string{"$(TOKEN)"},
		Env: []corev1.EnvVar{{Name: "TOKEN", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: "creds"}, Key: "TOKEN",
		}}}},
	})
	_, envFile, _ := renderResolvedPod(t, srv, pod)
	argsPath := filepath.Join(filepath.Dir(envFile), quadlet.ArgsEnvFileName("remove-args-env"))
	if _, err := os.Stat(argsPath); err != nil {
		t.Fatalf("args env file missing: %v", err)
	}
	// A pod with a plain env value creates no args env file.
	plain := varTestPod("default", "plain-only", corev1.Container{
		Args: []string{"$(PLAIN)"},
		Env:  []corev1.EnvVar{{Name: "PLAIN", Value: "value"}},
	})
	plainUnit, plainEnv, _ := renderResolvedPod(t, srv, plain)
	if plainEnv != "" {
		t.Fatalf("plain pod unexpectedly created env file %s", plainEnv)
	}
	if strings.Contains(plainUnit, "EnvironmentFile=") {
		t.Fatalf("plain pod unexpectedly has EnvironmentFile:\n%s", plainUnit)
	}
	// Rewriting the workload without a secret reference removes the stale
	// args file.
	updated := varTestPod("default", "remove-args-env", corev1.Container{
		Args: []string{"$(PLAIN)"},
		Env:  []corev1.EnvVar{{Name: "PLAIN", Value: "value"}},
	})
	renderResolvedPod(t, srv, updated)
	if _, err := os.Stat(argsPath); !os.IsNotExist(err) {
		t.Fatalf("stale args env file still exists, err=%v", err)
	}
}

func TestRemoveEnvFileRemovesArgsEnv(t *testing.T) {
	srv, _ := newEnvRefreshTestServer(t)
	srv.config.ConfigDir = filepath.Join(t.TempDir(), "configmaps")
	createEnvTestSecret(t, srv.config.Store, "default", "creds", map[string]string{"TOKEN": "secret"})
	pod := varTestPod("default", "gone-args", corev1.Container{
		Args: []string{"$(TOKEN)"},
		Env: []corev1.EnvVar{{Name: "TOKEN", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: "creds"}, Key: "TOKEN",
		}}}},
	})
	_, envFile, _ := renderResolvedPod(t, srv, pod)
	argsPath := filepath.Join(filepath.Dir(envFile), quadlet.ArgsEnvFileName("gone-args"))
	srv.removeEnvFile("default", "gone-args")
	for _, path := range []string{envFile, argsPath} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("file %s still exists after removeEnvFile, err=%v", path, err)
		}
	}
}

func TestDeletingJobRemovesArgsEnvFile(t *testing.T) {
	srv, _ := newEnvRefreshTestServer(t)
	createEnvTestSecret(t, srv.config.Store, "default", "creds", map[string]string{"TOKEN": "secret"})
	// Exercise the Job env path through resolveWorkloadEnv's base naming.
	spec := corev1.PodSpec{
		RestartPolicy: corev1.RestartPolicyNever,
		Containers: []corev1.Container{{
			Name:  "worker",
			Image: "example.com/demo:1",
			Args:  []string{"$(TOKEN)"},
			Env: []corev1.EnvVar{{Name: "TOKEN", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "creds"}, Key: "TOKEN",
			}}}},
		}},
	}
	base := quadlet.JobEnvBaseName("once")
	envFile, secretArgs, err := srv.resolveWorkloadEnv("default", base, "spec.template.spec", &spec, downwardEnvFacts{})
	if err != nil {
		t.Fatalf("resolveWorkloadEnv: %v", err)
	}
	if envFile == "" || secretArgs == nil || secretArgs.File == "" {
		t.Fatalf("expected both env files, got envFile=%q secretArgs=%+v", envFile, secretArgs)
	}
	argsPath := filepath.Join(filepath.Dir(envFile), quadlet.ArgsEnvFileName(base))
	if secretArgs.File != argsPath {
		t.Fatalf("args file = %q, want %q", secretArgs.File, argsPath)
	}
	if _, err := os.Stat(argsPath); err != nil {
		t.Fatalf("stat args file: %v", err)
	}
}

func TestSecretArgsJobAndCronServiceEnv(t *testing.T) {
	srv, _ := newEnvRefreshTestServer(t)
	createEnvTestSecret(t, srv.config.Store, "default", "creds", map[string]string{"TOKEN": "secret"})
	secretEnv := []corev1.EnvVar{{Name: "TOKEN", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: "creds"}, Key: "TOKEN",
	}}}}

	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "once", Namespace: "default"},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Containers: []corev1.Container{{
				Name: "worker", Image: "example.com/demo:1",
				Args: []string{"$(TOKEN)"}, Env: secretEnv,
			}},
		}}},
	}
	resolvedJob, envFile, secretArgs, err := srv.resolvedJobEnv(job)
	if err != nil {
		t.Fatalf("resolvedJobEnv: %v", err)
	}
	jobFiles, err := quadlet.JobUnitsWithDevices(resolvedJob.Name, resolvedJob, "", nil, envFile, nil, srv.workloadMountWithSecretArgs("default", &resolvedJob.Spec.Template.Spec, secretArgs))
	if err != nil {
		t.Fatalf("JobUnitsWithDevices: %v", err)
	}
	jobUnit := string(jobFiles[names.Host(names.KindJobFile, "default", "once")])
	if !strings.Contains(jobUnit, "Exec=${Q8S_ARG_0}\n") || !strings.Contains(jobUnit, "[Service]\nEnvironmentFile="+secretArgs.File+"\n") {
		t.Errorf("job unit missing secret arg service env:\n%s", jobUnit)
	}

	cj := &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: "default"},
		Spec: batchv1.CronJobSpec{Schedule: "0 * * * *", JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				Containers: []corev1.Container{{
					Name: "task", Image: "example.com/demo:1",
					Args: []string{"$(TOKEN)"}, Env: secretEnv,
				}},
			}},
		}}},
	}
	resolvedCron, envFile, secretArgs, err := srv.resolvedCronJobEnv(cj)
	if err != nil {
		t.Fatalf("resolvedCronJobEnv: %v", err)
	}
	cronFiles, err := quadlet.CronJobUnitsWithDevices(resolvedCron.Name, resolvedCron, "", nil, envFile, nil, srv.workloadMountWithSecretArgs("default", &resolvedCron.Spec.JobTemplate.Spec.Template.Spec, secretArgs))
	if err != nil {
		t.Fatalf("CronJobUnitsWithDevices: %v", err)
	}
	cronUnit := string(cronFiles[names.Host(names.KindCronJobFile, "default", "nightly")])
	if !strings.Contains(cronUnit, "Exec=${Q8S_ARG_0}\n") || !strings.Contains(cronUnit, "[Service]\nEnvironmentFile="+secretArgs.File+"\n") {
		t.Errorf("cronjob unit missing secret arg service env:\n%s", cronUnit)
	}
}

func TestSecretArgsMultiContainerPlans(t *testing.T) {
	srv, _ := newEnvRefreshTestServer(t)
	createEnvTestSecret(t, srv.config.Store, "default", "creds", map[string]string{"ONE": "one", "TWO": "two"})
	secretEnv := func(key string) []corev1.EnvVar {
		return []corev1.EnvVar{{Name: "TOKEN", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: "creds"}, Key: key,
		}}}}
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "multi", Namespace: "default"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{
			{Name: "app", Image: "example.com/demo:1", Args: []string{"$(TOKEN)"}, Env: secretEnv("ONE")},
			{Name: "side", Image: "example.com/demo:1", Args: []string{"pre-$(TOKEN)"}, Env: secretEnv("TWO")},
			{Name: "plain", Image: "example.com/demo:1", Args: []string{"$(PLAIN)"}, Env: []corev1.EnvVar{{Name: "PLAIN", Value: "v"}}},
		}},
	}
	resolved, envFile, secretArgs, err := srv.resolveEnvFrom(pod)
	if err != nil {
		t.Fatalf("resolveEnvFrom: %v", err)
	}
	files, err := quadlet.PodUnitsWithDevices(resolved.Name, resolved, "", nil, nil, envFile, nil, nil, srv.workloadMountWithSecretArgs("default", &resolved.Spec, secretArgs))
	if err != nil {
		t.Fatalf("PodUnitsWithDevices: %v", err)
	}
	appUnit := string(files[names.Host(names.KindPodContainerFile, "default", "multi", "app")])
	sideUnit := string(files[names.Host(names.KindPodContainerFile, "default", "multi", "side")])
	plainUnit := string(files[names.Host(names.KindPodContainerFile, "default", "multi", "plain")])
	if !strings.Contains(appUnit, "Exec=${Q8S_ARG_0}\n") || !strings.Contains(appUnit, "[Service]\nEnvironmentFile="+secretArgs.File+"\n") {
		t.Errorf("app unit did not get Q8S_ARG_0 service env:\n%s", appUnit)
	}
	if !strings.Contains(sideUnit, "Exec=pre-${Q8S_ARG_1}\n") || !strings.Contains(sideUnit, "[Service]\nEnvironmentFile="+secretArgs.File+"\n") {
		t.Errorf("side unit did not get Q8S_ARG_1 service env:\n%s", sideUnit)
	}
	if strings.Contains(plainUnit, "EnvironmentFile="+secretArgs.File) || strings.Contains(plainUnit, "Q8S_ARG_") {
		t.Errorf("plain unit unexpectedly references args env:\n%s", plainUnit)
	}
	argsData, err := os.ReadFile(secretArgs.File)
	if err != nil {
		t.Fatalf("read args env: %v", err)
	}
	want := "Q8S_ARG_0=\"one\"\nQ8S_ARG_1=\"two\"\n"
	if string(argsData) != want {
		t.Errorf("args env = %q, want %q", argsData, want)
	}
}
