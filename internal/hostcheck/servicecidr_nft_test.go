package hostcheck

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setServiceCIDRConfig(t *testing.T, f *fake, cidr string) {
	t.Helper()
	f.files[filepath.Join(f.env.Dirs.Data, "config.json")] = []byte(`{"serviceCIDR":"` + cidr + `"}`)
}

func TestServiceCIDRCheckRejectsPoolOverlap(t *testing.T) {
	f := newFake(t, false)
	setServiceCIDRConfig(t, f, "10.96.0.0/16")
	c := getCheck(t, Run(f.env), "service-cidr")
	if c.Status != StatusFail {
		t.Fatalf("status = %q, want fail (detail %q)", c.Status, c.Detail)
	}
	if !strings.Contains(c.Detail, "overlaps podman subnet pool") {
		t.Errorf("detail = %q, want the overlapping pool", c.Detail)
	}
}

func TestServiceCIDRCheckRejectsNamespaceNetworkOverlap(t *testing.T) {
	f := newFake(t, false)
	setServiceCIDRConfig(t, f, "192.0.2.0/24")
	f.setCmd("q8s-demo\n", nil, "podman", "network", "ls", "--filter", managedByNetworkFilter, "--format", "{{.Name}}")
	f.env.NetworkSubnet = func(name string) (string, error) {
		if name == "q8s-demo" {
			return "192.0.2.128/25", nil
		}
		return "", os.ErrNotExist
	}
	c := getCheck(t, Run(f.env), "service-cidr")
	if c.Status != StatusFail {
		t.Fatalf("status = %q, want fail (detail %q)", c.Status, c.Detail)
	}
	if !strings.Contains(c.Detail, "overlaps the subnet 192.0.2.128/25 of podman network q8s-demo") {
		t.Errorf("detail = %q, want the overlapping namespace network", c.Detail)
	}
}

func TestServiceCIDRCheckAcceptsFreeRange(t *testing.T) {
	f := newFake(t, false)
	setServiceCIDRConfig(t, f, "192.0.2.0/24")
	f.setCmd("q8s-demo\n", nil, "podman", "network", "ls", "--filter", managedByNetworkFilter, "--format", "{{.Name}}")
	f.env.NetworkSubnet = func(string) (string, error) {
		return "198.51.100.0/24", nil
	}
	c := getCheck(t, Run(f.env), "service-cidr")
	if c.Status != StatusOK {
		t.Fatalf("status = %q, want ok (detail %q)", c.Status, c.Detail)
	}
	if !strings.Contains(c.Detail, "192.0.2.0/24") {
		t.Errorf("detail = %q, want the configured CIDR", c.Detail)
	}
}

func TestServiceCIDRCheckUsesDefaultWhenConfigIsAbsent(t *testing.T) {
	f := newFake(t, false)
	c := getCheck(t, Run(f.env), "service-cidr")
	if c.Status != StatusOK {
		t.Fatalf("status = %q, want ok (detail %q)", c.Status, c.Detail)
	}
	if !strings.Contains(c.Detail, "172.30.0.0/16") {
		t.Errorf("detail = %q, want the default CIDR", c.Detail)
	}
}

func TestServiceCIDRCheckRejectsInvalidConfigValue(t *testing.T) {
	f := newFake(t, false)
	setServiceCIDRConfig(t, f, "fd00::/64")
	c := getCheck(t, Run(f.env), "service-cidr")
	if c.Status != StatusFail {
		t.Fatalf("status = %q, want fail (detail %q)", c.Status, c.Detail)
	}
	if !strings.Contains(c.Detail, "only IPv4 is supported") {
		t.Errorf("detail = %q, want the IPv6 rejection", c.Detail)
	}
}

func TestNFTCheckAvailable(t *testing.T) {
	f := newFake(t, false)
	c := getCheck(t, Run(f.env), "nft")
	if c.Status != StatusOK {
		t.Fatalf("status = %q, want ok (detail %q)", c.Status, c.Detail)
	}
	if !strings.Contains(c.Detail, "nftables v1.0.9") {
		t.Errorf("detail = %q, want the nft version", c.Detail)
	}
}

func TestNFTCheckFallsBackToRootlessNetns(t *testing.T) {
	f := newFake(t, false)
	f.setCmd("", fmt.Errorf("exec: nft: not found"), "nft", "--version")
	f.setCmd("nftables v1.0.9\n", nil, "podman", "unshare", "--rootless-netns", "nft", "--version")
	c := getCheck(t, Run(f.env), "nft")
	if c.Status != StatusOK {
		t.Fatalf("status = %q, want ok (detail %q)", c.Status, c.Detail)
	}
}

func TestNFTCheckMissing(t *testing.T) {
	f := newFake(t, false)
	f.setCmd("", fmt.Errorf("exec: nft: not found"), "nft", "--version")
	f.setCmd("", fmt.Errorf("exec: nft: not found"), "podman", "unshare", "--rootless-netns", "nft", "--version")
	c := getCheck(t, Run(f.env), "nft")
	if c.Status != StatusFail {
		t.Fatalf("status = %q, want fail (detail %q)", c.Status, c.Detail)
	}
	if !strings.Contains(c.Fix, "nftables") {
		t.Errorf("fix = %q, want the install hint", c.Fix)
	}
}
