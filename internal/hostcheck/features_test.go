package hostcheck

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"q8s/internal/names"
)

func featureChecksByID(checks []Check) map[string]Check {
	out := make(map[string]Check, len(checks))
	for _, c := range checks {
		out[c.ID] = c
	}
	return out
}

func TestFeatureChecksAllOK(t *testing.T) {
	f := newFake(t, true)
	var dirs []string
	f.env.QuadletDryRun = func(dir string) (string, error) {
		dirs = append(dirs, dir)
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Errorf("read sample dir: %v", err)
		}
		if len(entries) == 0 {
			t.Errorf("sample dir %s is empty", dir)
		}
		return "*** generated.service ***\n[Service]\nExecStart=/usr/bin/podman run demo-app\n", nil
	}

	checks := checkFeatures(f.env)
	if len(checks) != 15 {
		t.Fatalf("got %d feature checks, want 15: %v", len(checks), checkIDs(Report{Checks: checks}))
	}
	if len(dirs) != len(checks) {
		t.Errorf("ran the generator %d times for %d checks", len(dirs), len(checks))
	}
	for _, c := range checks {
		if !strings.HasPrefix(c.ID, "feature-") {
			t.Errorf("check id %q does not start with feature-", c.ID)
		}
		if c.Status != StatusOK {
			t.Errorf("check %s status = %q, detail %q", c.ID, c.Status, c.Detail)
		}
		if c.Title == "" {
			t.Errorf("check %s has no title", c.ID)
		}
	}
	for _, dir := range dirs {
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("temp dir %s was not removed (stat err %v)", dir, err)
		}
	}

	byID := featureChecksByID(checks)
	for _, id := range []string{
		"feature-pod-init", "feature-pod-sidecar", "feature-container",
		"feature-probes", "feature-lifecycle", "feature-capabilities",
		"feature-security", "feature-userns", "feature-sysctls",
		"feature-host-network", "feature-devices", "feature-volumes",
		"feature-shm-ulimits", "feature-job", "feature-network",
	} {
		if _, ok := byID[id]; !ok {
			t.Errorf("missing check %s", id)
		}
	}
}

func TestFeatureCheckFailsForOneRejectedPod(t *testing.T) {
	f := newFake(t, true)
	podFile := names.Host(names.KindPodFile, featureNamespace, "pod-init")
	f.env.QuadletDryRun = func(dir string) (string, error) {
		if _, err := os.Stat(filepath.Join(dir, podFile)); err != nil {
			return "*** generated.service ***\n", nil
		}
		return "*** some.accepted.service ***\n[Service]\n" + fmt.Sprintf(
			"converting %q: unsupported key 'ExitPolicy' in group 'Pod' in %s\n",
			podFile, filepath.Join(dir, podFile)), nil
	}

	checks := checkFeatures(f.env)
	var failed []Check
	for _, c := range checks {
		if c.Status == StatusFail {
			failed = append(failed, c)
		}
	}
	if len(failed) != 1 || failed[0].ID != "feature-pod-init" {
		t.Fatalf("failed checks = %+v, want only feature-pod-init", failed)
	}
	c := failed[0]
	if !strings.Contains(c.Detail, "unsupported key 'ExitPolicy' in group 'Pod'") {
		t.Errorf("detail %q does not carry the generator error line", c.Detail)
	}
	if strings.Contains(c.Detail, "accepted.service") {
		t.Errorf("detail %q contains generated service output", c.Detail)
	}
	if !strings.Contains(c.Fix, "upgrade podman") || !strings.Contains(c.Fix, "report this to q8s") {
		t.Errorf("fix %q does not tell the operator what to do", c.Fix)
	}
	if c.Loss == "" {
		t.Errorf("failed feature check has no loss line")
	}
}

func TestFeatureChecksReportMissingQuadletOnce(t *testing.T) {
	f := newFake(t, true)
	f.env.QuadletDryRun = func(string) (string, error) {
		return "", ErrQuadletNotFound
	}
	checks := checkFeatures(f.env)
	if len(checks) != 1 {
		t.Fatalf("checks = %v, want one info check", checkIDs(Report{Checks: checks}))
	}
	if checks[0].ID != "features" || checks[0].Status != StatusInfo {
		t.Fatalf("check = %+v, want info features", checks[0])
	}
	if !strings.Contains(checks[0].Detail, "not found") {
		t.Errorf("detail %q should say the generator was not found", checks[0].Detail)
	}

	f.env.QuadletDryRun = func(string) (string, error) {
		return "", os.ErrNotExist
	}
	checks = checkFeatures(f.env)
	if len(checks) != 1 || checks[0].ID != "features" || checks[0].Status != StatusInfo {
		t.Fatalf("os.ErrNotExist checks = %+v, want one info features", checks)
	}

	f.env.QuadletDryRun = nil
	checks = checkFeatures(f.env)
	if len(checks) != 1 || checks[0].ID != "features" || checks[0].Status != StatusInfo {
		t.Fatalf("nil QuadletDryRun checks = %+v, want one info features", checks)
	}
}

func TestFeatureSamplesRenderAndAreSelfContained(t *testing.T) {
	f := newFake(t, true)
	samples := featureSamples(f.env)
	if len(samples) != 15 {
		t.Fatalf("got %d samples, want 15", len(samples))
	}

	for _, sample := range samples {
		t.Run(sample.id, func(t *testing.T) {
			files, err := sample.build()
			if err != nil {
				t.Fatalf("build: %v", err)
			}
			if len(files) == 0 {
				t.Fatal("sample rendered no files")
			}
			if err := featureReferencesOK(files); err != nil {
				t.Fatal(err)
			}

			dir := t.TempDir()
			if err := writeFeatureFiles(dir, files); err != nil {
				t.Fatalf("write sample: %v", err)
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatalf("read sample dir: %v", err)
			}
			onDisk := make(map[string]bool, len(entries))
			for _, entry := range entries {
				onDisk[entry.Name()] = true
			}
			for _, suffix := range []string{".network", ".volume", ".pod"} {
				for _, ref := range featureReferences(files, suffix) {
					if !onDisk[ref] {
						t.Errorf("sample references %q but the temp dir has no such file", ref)
					}
				}
			}
		})
	}
}

func TestFeatureSamplesRenderTheirOwnKeys(t *testing.T) {
	f := newFake(t, true)
	samples := make(map[string]featureSample)
	for _, sample := range featureSamples(f.env) {
		samples[sample.id] = sample
	}

	tests := []struct {
		id   string
		want []string
	}{
		{"feature-pod-init", []string{"[Pod]\n", "PodmanArgs=--exit-policy=continue", "PodmanArgs=--label="}},
		{"feature-pod-sidecar", []string{"[Pod]\n", "Restart=always"}},
		{"feature-container", []string{"Pull=always", "Environment=DEMO_MODE=production", "PublishPort=8080:8080/tcp", "PodmanArgs=--memory=134217728", "PodmanArgs=--cpus=0.5"}},
		{"feature-probes", []string{"HealthCmd=", "HealthStartupCmd=", "HealthOnFailure=kill"}},
		{"feature-lifecycle", []string{"ExecStop=-/usr/libexec/q8s hook prestop", "ExecStartPost=/usr/libexec/q8s hook poststart"}},
		{"feature-capabilities", []string{"DropCapability=ALL", "AddCapability=NET_BIND_SERVICE"}},
		{"feature-security", []string{"User=1000", "Group=1000", "GroupAdd=2000", "GroupAdd=3000", "PodmanArgs=--privileged"}},
		{"feature-userns", []string{"UserNS=auto:size=65536"}},
		{"feature-sysctls", []string{"Sysctl=net.ipv4.ping_group_range=0 2147483647"}},
		{"feature-host-network", []string{"Network=host", "PodmanArgs=--uts=host"}},
		{"feature-devices", []string{"AddDevice=/dev/null", "AddDevice=nvidia.com/gpu=all", "AddDevice=/dev/kfd", "AddDevice=/dev/dri"}},
		{"feature-volumes", []string{".volume:/data:z", "Mount=type=volume,", "subpath=archive", "subpath=work"}},
		{"feature-shm-ulimits", []string{"ShmSize=67108864", "Ulimit=memlock=-1:-1", "Ulimit=nofile=65536"}},
		{"feature-job", []string{"[Pod]\n", "PodmanArgs=--exit-policy=continue"}},
		{"feature-network", []string{"[Network]\n", "DNS="}},
	}
	for _, tc := range tests {
		t.Run(tc.id, func(t *testing.T) {
			sample, ok := samples[tc.id]
			if !ok {
				t.Fatalf("sample %s not found", tc.id)
			}
			files, err := sample.build()
			if err != nil {
				t.Fatalf("build: %v", err)
			}
			var all strings.Builder
			for _, content := range files {
				all.Write(content)
				all.WriteByte('\n')
			}
			for _, want := range tc.want {
				if !strings.Contains(all.String(), want) {
					t.Errorf("sample %s does not render %q:\n%s", tc.id, want, all.String())
				}
			}
		})
	}
}

func TestFeatureSamplesSkipUserNSWhenUnavailable(t *testing.T) {
	f := newFake(t, true)
	f.files["/etc/subuid"] = []byte("")
	f.files["/etc/subgid"] = []byte("")
	for _, sample := range featureSamples(f.env) {
		if sample.id == "feature-userns" {
			t.Fatal("userns sample emitted without the subordinate id range")
		}
	}
}
