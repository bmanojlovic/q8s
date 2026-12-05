package server

import "testing"

func TestQ8sBuildMetadata(t *testing.T) {
	const sha = "2317581abcdef0123456789"
	for _, tc := range []struct {
		version  string
		modified bool
		want     string
	}{
		{"v0.18.3", false, "q8s.0.18.3"},
		{"v0.18.3-6-g2317581", false, "q8s.0.18.3-dev.2317581"},
		{"v0.18.3-6-g2317581-dirty", false, "q8s.0.18.3-dev.2317581.dirty"},
		{"v0.18.3", true, "q8s.0.18.3.dirty"},
		{"dev", false, "q8s.dev.2317581"},
		{"2317581", false, "q8s.2317581"},
	} {
		if got := q8sBuildMetadata(tc.version, sha, tc.modified); got != tc.want {
			t.Errorf("q8sBuildMetadata(%q, modified=%v) = %q, want %q", tc.version, tc.modified, got, tc.want)
		}
	}
}

func TestVersionInfoCarriesBuildMetadata(t *testing.T) {
	old := BuildVersion
	BuildVersion = "v0.18.3"
	defer func() { BuildVersion = old }()
	info := getVersionInfo()
	if want := "+q8s.0.18.3"; len(info.GitVersion) < len(want) || info.GitVersion[len(info.GitVersion)-len(want):] != want {
		t.Fatalf("GitVersion = %q, want suffix %q", info.GitVersion, want)
	}
	if info.GitCommit == "q8s" || info.GitCommit == "" {
		t.Fatalf("GitCommit = %q, want the VCS revision or unknown", info.GitCommit)
	}
}
