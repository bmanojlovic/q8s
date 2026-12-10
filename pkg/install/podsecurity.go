package install

import (
	"fmt"

	"k8s.io/pod-security-admission/api"
)

// PodSecurityConfig holds the cluster-wide Pod Security Admission defaults.
// A namespace label overrides the matching default; a namespace without the
// label, and a namespace without any label at all, uses these values.
type PodSecurityConfig struct {
	Enforce        string `json:"enforce,omitempty"`
	EnforceVersion string `json:"enforceVersion,omitempty"`
	Warn           string `json:"warn,omitempty"`
	WarnVersion    string `json:"warnVersion,omitempty"`
	Audit          string `json:"audit,omitempty"`
	AuditVersion   string `json:"auditVersion,omitempty"`
}

// DefaultPodSecurity returns the Kubernetes-flavoured defaults q8s uses when
// no podSecurity section is configured: baseline for enforce, privileged
// (no checks) for warn and audit as in the Kubernetes AdmissionConfiguration
// defaults, with the latest policy version. A namespace that sets only the
// enforce label gets warn raised to it by the upstream helper; a namespace
// labelled privileged is not warned about the baseline default.
func DefaultPodSecurity() PodSecurityConfig {
	return PodSecurityConfig{
		Enforce:        string(api.LevelBaseline),
		EnforceVersion: api.VersionLatest,
		Warn:           string(api.LevelPrivileged),
		WarnVersion:    api.VersionLatest,
		Audit:          string(api.LevelPrivileged),
		AuditVersion:   api.VersionLatest,
	}
}

// Normalized fills the unset fields: an empty enforce level defaults to
// baseline, an empty warn or audit level to privileged (the Kubernetes
// default; enforce violations of a workload template are still returned as
// Warnings), and an empty version to latest.
func (c PodSecurityConfig) Normalized() PodSecurityConfig {
	if c.Enforce == "" {
		c.Enforce = string(api.LevelBaseline)
	}
	if c.Warn == "" {
		c.Warn = string(api.LevelPrivileged)
	}
	if c.Audit == "" {
		c.Audit = string(api.LevelPrivileged)
	}
	if c.EnforceVersion == "" {
		c.EnforceVersion = api.VersionLatest
	}
	if c.WarnVersion == "" {
		c.WarnVersion = c.EnforceVersion
	}
	if c.AuditVersion == "" {
		c.AuditVersion = c.EnforceVersion
	}
	return c
}

// PodSecurityPolicy returns the normalized configuration as the policy value
// the evaluator takes its defaults from.
func (c PodSecurityConfig) PodSecurityPolicy() api.Policy {
	n := c.Normalized()
	levelVersion := func(level, version string) api.LevelVersion {
		parsedLevel, err := api.ParseLevel(level)
		if err != nil {
			parsedLevel = api.LevelBaseline
		}
		parsedVersion, err := api.ParseVersion(version)
		if err != nil {
			parsedVersion = api.LatestVersion()
		}
		return api.LevelVersion{Level: parsedLevel, Version: parsedVersion}
	}
	return api.Policy{
		Enforce: levelVersion(n.Enforce, n.EnforceVersion),
		Warn:    levelVersion(n.Warn, n.WarnVersion),
		Audit:   levelVersion(n.Audit, n.AuditVersion),
	}
}

// mergePodSecurity applies the non-empty fields of update on top of existing
// and normalizes the result. `q8s install --pod-security-default` sets only
// enforce, so warn and audit follow it unless config.json set them explicitly.
func mergePodSecurity(existing, update PodSecurityConfig) PodSecurityConfig {
	merged := existing
	set := func(target *string, value string) {
		if value != "" {
			*target = value
		}
	}
	set(&merged.Enforce, update.Enforce)
	set(&merged.EnforceVersion, update.EnforceVersion)
	set(&merged.Warn, update.Warn)
	set(&merged.WarnVersion, update.WarnVersion)
	set(&merged.Audit, update.Audit)
	set(&merged.AuditVersion, update.AuditVersion)
	return merged.Normalized()
}

// ValidatePodSecurity checks every level and version. It is called when the
// configuration is loaded, so a bad value stops the server at startup with a
// message that names the field.
func ValidatePodSecurity(c PodSecurityConfig) error {
	levels := []struct {
		field string
		value string
	}{
		{"podSecurity.enforce", c.Enforce},
		{"podSecurity.warn", c.Warn},
		{"podSecurity.audit", c.Audit},
	}
	for _, l := range levels {
		if _, err := api.ParseLevel(l.value); err != nil {
			return fmt.Errorf("%s: %q: %w", l.field, l.value, err)
		}
	}
	versions := []struct {
		field string
		value string
	}{
		{"podSecurity.enforceVersion", c.EnforceVersion},
		{"podSecurity.warnVersion", c.WarnVersion},
		{"podSecurity.auditVersion", c.AuditVersion},
	}
	for _, v := range versions {
		if _, err := api.ParseVersion(v.value); err != nil {
			return fmt.Errorf("%s: %q: %w", v.field, v.value, err)
		}
	}
	return nil
}
