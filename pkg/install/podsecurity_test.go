package install

import (
	"os"
	"strings"
	"testing"

	"k8s.io/pod-security-admission/api"
)

func TestPodSecurityConfigNormalizedDefaults(t *testing.T) {
	got := PodSecurityConfig{}.Normalized()
	want := DefaultPodSecurity()
	if got != want {
		t.Fatalf("Normalized() = %+v, want %+v", got, want)
	}
}

func TestPodSecurityConfigWarnAndAuditDefaultPrivileged(t *testing.T) {
	got := PodSecurityConfig{Enforce: "restricted"}.Normalized()
	if got.Warn != "privileged" || got.Audit != "privileged" {
		t.Fatalf("warn/audit = %q/%q, want privileged for both", got.Warn, got.Audit)
	}
	if got.EnforceVersion != api.VersionLatest || got.WarnVersion != api.VersionLatest || got.AuditVersion != api.VersionLatest {
		t.Fatalf("versions = %q/%q/%q, want latest", got.EnforceVersion, got.WarnVersion, got.AuditVersion)
	}

	explicit := PodSecurityConfig{
		Enforce:        "privileged",
		EnforceVersion: "v1.30",
		Warn:           "baseline",
		Audit:          "restricted",
	}.Normalized()
	if explicit.Warn != "baseline" || explicit.Audit != "restricted" {
		t.Fatalf("explicit warn/audit changed: %+v", explicit)
	}
	if explicit.WarnVersion != "v1.30" || explicit.AuditVersion != "v1.30" {
		t.Fatalf("versions = %q/%q, want the enforce version", explicit.WarnVersion, explicit.AuditVersion)
	}
}

func TestMergePodSecurity(t *testing.T) {
	fresh := mergePodSecurity(PodSecurityConfig{}, PodSecurityConfig{Enforce: "restricted"})
	if fresh.Enforce != "restricted" || fresh.Warn != "privileged" || fresh.Audit != "privileged" {
		t.Fatalf("fresh install with the flag = %+v, want restricted enforce and privileged warn/audit", fresh)
	}

	explicit := mergePodSecurity(
		PodSecurityConfig{Enforce: "baseline", Warn: "baseline", Audit: "restricted"},
		PodSecurityConfig{Enforce: "restricted"},
	)
	if explicit.Warn != "baseline" {
		t.Fatalf("explicit warn = %q, want baseline", explicit.Warn)
	}
	if explicit.Audit != "restricted" || explicit.Enforce != "restricted" {
		t.Fatalf("merged = %+v, want restricted enforce and the explicit audit", explicit)
	}
}

func TestValidatePodSecurity(t *testing.T) {
	if err := ValidatePodSecurity(DefaultPodSecurity()); err != nil {
		t.Fatalf("defaults rejected: %v", err)
	}
	cases := []struct {
		name   string
		config PodSecurityConfig
		want   string
	}{
		{
			name:   "bad enforce level",
			config: PodSecurityConfig{Enforce: "strict", EnforceVersion: "latest", Warn: "baseline", WarnVersion: "latest", Audit: "baseline", AuditVersion: "latest"},
			want:   "podSecurity.enforce",
		},
		{
			name:   "bad warn version",
			config: PodSecurityConfig{Enforce: "baseline", EnforceVersion: "latest", Warn: "baseline", WarnVersion: "1.30", Audit: "baseline", AuditVersion: "latest"},
			want:   "podSecurity.warnVersion",
		},
		{
			name:   "bad audit level",
			config: PodSecurityConfig{Enforce: "baseline", EnforceVersion: "latest", Warn: "baseline", WarnVersion: "latest", Audit: "none", AuditVersion: "latest"},
			want:   "podSecurity.audit",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidatePodSecurity(tc.config)
			if err == nil {
				t.Fatal("ValidatePodSecurity accepted an invalid configuration")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not name %q", err, tc.want)
			}
		})
	}
}

func TestPodSecurityPolicyMapping(t *testing.T) {
	policy := PodSecurityConfig{Enforce: "restricted", EnforceVersion: "v1.30"}.PodSecurityPolicy()
	if policy.Enforce.Level != api.LevelRestricted || policy.Enforce.String() != "restricted:v1.30" {
		t.Fatalf("enforce = %s, want restricted:v1.30", policy.Enforce.String())
	}
	if policy.Warn.Level != api.LevelPrivileged || policy.Audit.Level != api.LevelPrivileged {
		t.Fatalf("warn/audit = %s/%s, want privileged", policy.Warn.String(), policy.Audit.String())
	}
}

func TestLoadConfigPodSecurity(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(ConfigPath(dir), []byte(`{"podSecurity":{"enforce":"privileged"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(dir)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	normalized := cfg.PodSecurity.Normalized()
	if normalized.Enforce != "privileged" || normalized.Warn != "privileged" || normalized.Audit != "privileged" {
		t.Fatalf("podSecurity = %+v, want privileged for all three", normalized)
	}
	if cfg.PodSecurity.Warn != "" {
		t.Fatalf("LoadConfig normalized the stored section: %+v", cfg.PodSecurity)
	}

	dir = t.TempDir()
	if err := os.WriteFile(ConfigPath(dir), []byte(`{"podSecurity":{"enforce":"nope"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(dir); err == nil {
		t.Fatal("LoadConfig accepted an invalid podSecurity level")
	}

	dir = t.TempDir()
	cfg, err = LoadConfig(dir)
	if err != nil {
		t.Fatalf("LoadConfig without a config file: %v", err)
	}
	if got := cfg.PodSecurity.Normalized(); got != DefaultPodSecurity() {
		t.Fatalf("missing config file: normalized = %+v, want the defaults", got)
	}
}
