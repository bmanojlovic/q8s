package podman

import (
	"encoding/json"
	"testing"
)

func TestContainerInfoHealth(t *testing.T) {
	tests := []struct {
		status string
		want   string
	}{
		{"Up 2 minutes (starting)", "starting"},
		{"Up 5 minutes (healthy)", "healthy"},
		{"Up 1 minute (unhealthy)", "unhealthy"},
		{"Exited (0) 3 minutes ago", ""},
		{"Created", ""},
	}
	for _, tt := range tests {
		c := ContainerInfo{Status: tt.status}
		if got := c.Health(); got != tt.want {
			t.Errorf("Health() for Status %q = %q, want %q", tt.status, got, tt.want)
		}
	}
}

func TestParseNetworkSubnet(t *testing.T) {
	// Shape captured from `podman network inspect --format json`. The IPv6
	// entry comes first on purpose: only the first IPv4 subnet is wanted.
	sample := []byte(`[
		{
			"name": "q8s-traefik",
			"id": "4d5e6f",
			"driver": "bridge",
			"network_interface": "podman3",
			"subnets": [
				{"subnet": "fd00:dead:beef::/64", "gateway": "fd00:dead:beef::1"},
				{"subnet": "10.89.3.0/24", "gateway": "10.89.3.1"}
			],
			"ipv6_enabled": true
		}
	]`)
	got, err := parseNetworkSubnet(sample)
	if err != nil {
		t.Fatalf("parseNetworkSubnet: %v", err)
	}
	if got != "10.89.3.0/24" {
		t.Fatalf("parseNetworkSubnet = %q, want 10.89.3.0/24", got)
	}
}

func TestParseNetworkSubnetErrors(t *testing.T) {
	if _, err := parseNetworkSubnet([]byte(`not json`)); err == nil {
		t.Fatal("expected malformed JSON to fail")
	}
	if _, err := parseNetworkSubnet([]byte(`[{"subnets":[{"subnet":"fd00::/64"}]}]`)); err == nil {
		t.Fatal("expected a network without IPv4 to fail")
	}
	if _, err := parseNetworkSubnet([]byte(`[]`)); err == nil {
		t.Fatal("expected an empty inspect result to fail")
	}
}

func TestParseNetworkDNSServers(t *testing.T) {
	sample := []byte(`[
		{
			"name": "q8s-demo",
			"network_dns_servers": ["169.254.1.1"]
		}
	]`)
	got, err := parseNetworkDNSServers(sample)
	if err != nil {
		t.Fatalf("parseNetworkDNSServers: %v", err)
	}
	if len(got) != 1 || got[0] != "169.254.1.1" {
		t.Fatalf("parseNetworkDNSServers = %v, want [169.254.1.1]", got)
	}

	empty, err := parseNetworkDNSServers([]byte(`[{"name":"q8s-demo"}]`))
	if err != nil {
		t.Fatalf("parseNetworkDNSServers without the key: %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("parseNetworkDNSServers without the key = %v, want empty", empty)
	}

	if _, err := parseNetworkDNSServers([]byte(`not json`)); err == nil {
		t.Fatal("expected malformed JSON to fail")
	}
	if _, err := parseNetworkDNSServers([]byte(`[]`)); err == nil {
		t.Fatal("expected an empty inspect result to fail")
	}
}

func TestNetworkErrorMatching(t *testing.T) {
	connected := []string{
		"Error: container abc is already connected to network q8s-default",
		"already connected",
	}
	for _, out := range connected {
		if !isAlreadyConnected(out) {
			t.Errorf("isAlreadyConnected(%q) = false", out)
		}
	}
	if isAlreadyConnected("Error: no such network") {
		t.Error("unrelated error must not count as already connected")
	}

	disconnected := []string{
		"Error: container abc is not connected to network q8s-default",
		"Error: no such network q8s-gone",
	}
	for _, out := range disconnected {
		if !isAlreadyDisconnected(out) {
			t.Errorf("isAlreadyDisconnected(%q) = false", out)
		}
	}
	if isAlreadyDisconnected("Error: permission denied") {
		t.Error("unrelated error must not count as already disconnected")
	}
}

func TestContainerInfoParsesExitTiming(t *testing.T) {
	// Shape from `podman ps --all --format json`: timestamps are unix seconds.
	sample := []byte(`[{
		"Id": "abc",
		"Names": ["/default-app"],
		"State": "exited",
		"ExitCode": 3,
		"StartedAt": 1700000000,
		"ExitedAt": 1700000060
	}]`)
	var got []ContainerInfo
	if err := json.Unmarshal(sample, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("containers = %d, want 1", len(got))
	}
	if got[0].StartedAt != 1700000000 || got[0].ExitedAt != 1700000060 {
		t.Errorf("StartedAt/ExitedAt = %d/%d, want 1700000000/1700000060", got[0].StartedAt, got[0].ExitedAt)
	}
}

func TestParseDefaultSubnetPools(t *testing.T) {
	contents := `
[network]
# default_subnet_pools = [
#   { "base" = "10.99.0.0/16", "size" = 24 },
# ]
default_subnet_pools = [
  { "base" = "10.88.0.0/16", "size" = 24 },
  { "base" = "10.89.0.0/16", "size" = 24 },
]
`
	pools, found := parseDefaultSubnetPools(contents)
	if !found {
		t.Fatal("default_subnet_pools not found")
	}
	want := []string{"10.88.0.0/16", "10.89.0.0/16"}
	if len(pools) != len(want) || pools[0] != want[0] || pools[1] != want[1] {
		t.Fatalf("pools = %v, want %v", pools, want)
	}

	pools, found = parseDefaultSubnetPools("[network]\ndefault_subnet = \"192.0.2.0/24\"\n")
	if !found || len(pools) != 1 || pools[0] != "192.0.2.0/24" {
		t.Fatalf("default_subnet = %v, found=%v", pools, found)
	}

	if _, found := parseDefaultSubnetPools("[network]\n"); found {
		t.Fatal("empty config reported a pool")
	}
}

func TestParseContainerNetworkIPs(t *testing.T) {
	out := []byte(`[
		{
			"Id": "abc",
			"NetworkSettings": {"Networks": {
				"q8s-default": {"IPAddress": "10.89.0.4"},
				"podman": {"IPAddress": "10.88.0.5"},
				"ipv6only": {"IPAddress": "2001:db8::1"}
			}}
		},
		{"Id": "no-network", "NetworkSettings": {"Networks": {}}}
	]`)
	ips, err := parseContainerNetworkIPs(out)
	if err != nil {
		t.Fatal(err)
	}
	if ips["abc"]["q8s-default"] != "10.89.0.4" || ips["abc"]["podman"] != "10.88.0.5" {
		t.Fatalf("IPv4 addresses = %+v", ips["abc"])
	}
	if _, ok := ips["abc"]["ipv6only"]; ok {
		t.Fatalf("IPv6 address was accepted: %+v", ips["abc"])
	}
	if len(ips["no-network"]) != 0 {
		t.Fatalf("container without networks = %+v", ips["no-network"])
	}
}

func TestParsePodInfraIDs(t *testing.T) {
	out := []byte(`[
		{"Name": "default_web", "InfraContainerID": "infra-1"},
		{"Name": "without-infra", "InfraContainerID": ""}
	]`)
	ids, err := parsePodInfraIDs(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 || ids["default_web"] != "infra-1" {
		t.Fatalf("infra ids = %+v", ids)
	}
}
