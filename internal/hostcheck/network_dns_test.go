package hostcheck

import (
	"fmt"
	"strings"
	"testing"

	"q8s/internal/quadlet"
)

func networkDNSTestEnv(t *testing.T, networks []string, servers map[string][]string) Env {
	t.Helper()
	env := Env{
		Command: func(name string, args ...string) ([]byte, error) {
			if name != "podman" {
				return nil, fmt.Errorf("unexpected command: %s %v", name, args)
			}
			if strings.Join(args, " ") == "network ls --filter "+managedByNetworkFilter+" --format {{.Name}}" {
				return []byte(strings.Join(networks, "\n") + "\n"), nil
			}
			return nil, fmt.Errorf("unexpected command: %s %v", name, args)
		},
		NetworkDNS: func(name string) ([]string, error) {
			servers, ok := servers[name]
			if !ok {
				return nil, fmt.Errorf("no such network %s", name)
			}
			return servers, nil
		},
	}
	return env
}

func TestNetworkDNSCheckOKWithForwarder(t *testing.T) {
	env := networkDNSTestEnv(t, []string{"q8s-demo"}, map[string][]string{
		"q8s-demo": {quadlet.RootlessDNSForward},
	})
	c := checkNetworkDNS(env)
	if c.Status != StatusOK {
		t.Fatalf("status = %q, want ok (detail %q)", c.Status, c.Detail)
	}
	if !strings.Contains(c.Detail, "q8s-demo") {
		t.Errorf("detail %q does not name q8s-demo", c.Detail)
	}
}

func TestNetworkDNSCheckWarnsWithoutDNSServer(t *testing.T) {
	env := networkDNSTestEnv(t, []string{"q8s-demo", "q8s-current"}, map[string][]string{
		"q8s-demo":    {},
		"q8s-current": {quadlet.RootlessDNSForward},
	})
	c := checkNetworkDNS(env)
	if c.Status != StatusWarn {
		t.Fatalf("status = %q, want warn (detail %q)", c.Status, c.Detail)
	}
	if !strings.Contains(c.Detail, "no DNS server") || !strings.Contains(c.Detail, "q8s-demo") {
		t.Errorf("detail %q does not report the network without DNS", c.Detail)
	}
	if strings.Contains(c.Detail, "q8s-current") {
		t.Errorf("detail %q reports the network that already has DNS", c.Detail)
	}
	wantFix := "podman network update --dns-add " + quadlet.RootlessDNSForward + " q8s-demo"
	if !strings.Contains(c.Fix, wantFix) {
		t.Errorf("fix %q does not contain %q", c.Fix, wantFix)
	}
	if !strings.Contains(c.Loss, "q8s restart") {
		t.Errorf("loss %q does not mention that a q8s restart applies the forwarder", c.Loss)
	}
}

func TestNetworkDNSCheckSkipsWhenInspectFails(t *testing.T) {
	env := networkDNSTestEnv(t, []string{"q8s-gone"}, nil)
	c := checkNetworkDNS(env)
	if c.Status != StatusInfo {
		t.Fatalf("status = %q, want info (detail %q)", c.Status, c.Detail)
	}
	if !strings.Contains(c.Detail, "skipped:") {
		t.Errorf("detail %q should start with a skipped reason", c.Detail)
	}
}

func TestNetworkDNSCheckNoNetworks(t *testing.T) {
	env := networkDNSTestEnv(t, nil, nil)
	c := checkNetworkDNS(env)
	if c.Status != StatusOK {
		t.Fatalf("status = %q, want ok (detail %q)", c.Status, c.Detail)
	}
}

func TestNetworkDNSCheckParsesInspectOutput(t *testing.T) {
	env := Env{
		Command: func(name string, args ...string) ([]byte, error) {
			switch strings.Join(args, " ") {
			case "network ls --filter " + managedByNetworkFilter + " --format {{.Name}}":
				return []byte("q8s-demo\n"), nil
			case "network inspect --format json q8s-demo":
				return []byte(`[{"name":"q8s-demo","network_dns_servers":["169.254.1.1"]}]`), nil
			}
			return nil, fmt.Errorf("unexpected command: %s %v", name, args)
		},
	}
	if c := checkNetworkDNS(env); c.Status != StatusOK {
		t.Fatalf("status = %q, want ok (detail %q)", c.Status, c.Detail)
	}
}
