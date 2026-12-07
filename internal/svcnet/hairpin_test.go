package svcnet

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// hairpinTree creates <sys>/<bridge>/brif/<port>/hairpin_mode with the given
// content. An empty content creates the port directory without the file.
func hairpinTree(t *testing.T, sysClassNet, bridge string, ports map[string]string) {
	t.Helper()
	for port, content := range ports {
		dir := filepath.Join(sysClassNet, bridge, "brif", port)
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if content == "" {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, "hairpin_mode"), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
}

func hairpinValue(t *testing.T, sysClassNet, bridge, port string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(sysClassNet, bridge, "brif", port, "hairpin_mode"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestApplierRootfulSetsBridgeHairpin(t *testing.T) {
	sysClassNet := t.TempDir()
	hairpinTree(t, sysClassNet, "podman1", map[string]string{
		"veth-a": "0\n",
		"veth-b": "1\n",
		"veth-c": "0\n",
		"veth-d": "",
	})
	hairpinTree(t, sysClassNet, "podman2", map[string]string{"veth-other": "0\n"})
	old := time.Unix(1000000, 0)
	alreadySet := filepath.Join(sysClassNet, "podman1", "brif", "veth-b", "hairpin_mode")
	if err := os.Chtimes(alreadySet, old, old); err != nil {
		t.Fatal(err)
	}

	runner := &fakeRunner{bridgeOut: "podman1\n"}
	applier := NewApplier(ApplierConfig{
		Runner:      runner,
		AardvarkDir: t.TempDir(),
		SysClassNet: sysClassNet,
	})
	if err := applier.ApplyNamespace(context.Background(), testPlan(), "default"); err != nil {
		t.Fatal(err)
	}

	for _, port := range []string{"veth-a", "veth-b", "veth-c"} {
		if got := strings.TrimSpace(hairpinValue(t, sysClassNet, "podman1", port)); got != "1" {
			t.Errorf("hairpin_mode of %s = %q, want 1", port, got)
		}
	}
	info, err := os.Stat(alreadySet)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(old) {
		t.Errorf("port already at 1 was rewritten (mtime %v, want %v)", info.ModTime(), old)
	}
	if _, err := os.Stat(filepath.Join(sysClassNet, "podman1", "brif", "veth-d", "hairpin_mode")); !os.IsNotExist(err) {
		t.Errorf("a port without hairpin_mode file had one created: %v", err)
	}
	if got := strings.TrimSpace(hairpinValue(t, sysClassNet, "podman2", "veth-other")); got != "0" {
		t.Errorf("hairpin_mode of a non-q8s bridge = %q, want untouched 0", got)
	}

	inspections := 0
	for _, call := range runner.calls {
		if isPodmanNetworkInspect(call) {
			inspections++
			if got := strings.Join(call.Args, " "); got != "network inspect q8s-default --format {{.NetworkInterface}}" {
				t.Errorf("bridge lookup = %q", got)
			}
		}
	}
	if inspections != 1 {
		t.Errorf("bridge lookups = %d, want 1", inspections)
	}
}

func TestApplierRootfulFullApplySetsBridgeHairpin(t *testing.T) {
	sysClassNet := t.TempDir()
	hairpinTree(t, sysClassNet, "podman1", map[string]string{"veth-a": "0\n"})
	runner := &fakeRunner{bridgeOut: "podman1\n"}
	applier := NewApplier(ApplierConfig{
		Runner:      runner,
		AardvarkDir: t.TempDir(),
		SysClassNet: sysClassNet,
	})
	if err := applier.Apply(context.Background(), testPlan()); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(hairpinValue(t, sysClassNet, "podman1", "veth-a")); got != "1" {
		t.Fatalf("hairpin_mode = %q, want 1", got)
	}
}

func TestApplierRootfulIgnoresMissingBridge(t *testing.T) {
	tests := []struct {
		name      string
		setup     func(t *testing.T, sysClassNet string)
		bridgeOut string
		bridgeErr error
	}{
		{
			name:      "no bridge directory",
			bridgeOut: "podman1\n",
		},
		{
			name: "no brif directory",
			setup: func(t *testing.T, sysClassNet string) {
				if err := os.MkdirAll(filepath.Join(sysClassNet, "podman1"), 0755); err != nil {
					t.Fatal(err)
				}
			},
			bridgeOut: "podman1\n",
		},
		{
			name: "port without hairpin_mode",
			setup: func(t *testing.T, sysClassNet string) {
				hairpinTree(t, sysClassNet, "podman1", map[string]string{"veth-a": ""})
			},
			bridgeOut: "podman1\n",
		},
		{
			name:      "podman cannot inspect the network",
			bridgeErr: errors.New("network q8s-default not found"),
		},
		{
			name:      "podman reports no interface",
			bridgeOut: "\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sysClassNet := t.TempDir()
			if tc.setup != nil {
				tc.setup(t, sysClassNet)
			}
			runner := &fakeRunner{bridgeOut: tc.bridgeOut, bridgeErr: tc.bridgeErr}
			applier := NewApplier(ApplierConfig{
				Runner:      runner,
				AardvarkDir: t.TempDir(),
				SysClassNet: sysClassNet,
			})
			if err := applier.ApplyNamespace(context.Background(), testPlan(), "default"); err != nil {
				t.Fatalf("missing bridge or hairpin file must not be an error: %v", err)
			}
			if _, err := os.Stat(filepath.Join(sysClassNet, "podman1", "brif", "veth-a", "hairpin_mode")); tc.name == "port without hairpin_mode" && !os.IsNotExist(err) {
				t.Errorf("a hairpin_mode file was created where none existed: %v", err)
			}
		})
	}
}

func TestApplierRootlessDoesNotSetBridgeHairpin(t *testing.T) {
	sysClassNet := t.TempDir()
	hairpinTree(t, sysClassNet, "podman1", map[string]string{"veth-a": "0\n"})
	runner := &fakeRunner{bridgeOut: "podman1\n"}
	applier := NewApplier(ApplierConfig{
		Rootless:    true,
		Runner:      runner,
		AardvarkDir: t.TempDir(),
		SysClassNet: sysClassNet,
	})
	if err := applier.ApplyNamespace(context.Background(), testPlan(), "default"); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(hairpinValue(t, sysClassNet, "podman1", "veth-a")); got != "0" {
		t.Errorf("rootless apply changed hairpin_mode to %q", got)
	}
	for _, call := range runner.calls {
		if isPodmanNetworkInspect(call) {
			t.Errorf("rootless apply looked up a bridge: %+v", call)
		}
	}
}
