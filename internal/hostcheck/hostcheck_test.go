package hostcheck

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"q8s/internal/quadlet"
	"q8s/internal/store"
)

var testNow = time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)

type cmdResult struct {
	out string
	err error
}

type fake struct {
	files     map[string][]byte
	cmds      map[string]cmdResult
	fs        map[string]string
	writable  map[string]bool
	diskFree  map[string][2]uint64
	lingerOn  bool
	lingerErr error
	env       Env
}

func cmdKey(name string, args ...string) string {
	return strings.Join(append([]string{name}, args...), " ")
}

func (f *fake) setCmd(out string, err error, name string, args ...string) {
	f.cmds[cmdKey(name, args...)] = cmdResult{out: out, err: err}
}

func newFake(t *testing.T, rootful bool) *fake {
	t.Helper()
	f := &fake{}
	var dirs Dirs
	if rootful {
		dirs = Dirs{
			Data:    "/etc/q8s",
			Quadlet: "/etc/containers/systemd",
			Config:  "/run/q8s/configmaps",
			Secret:  "/run/q8s/secrets",
			Systemd: "/etc/systemd/system",
			Traefik: "/etc/q8s/traefik",
		}
	} else {
		dirs = Dirs{
			Data:    "/home/alice/.local/share/q8s",
			Quadlet: "/home/alice/.config/containers/systemd",
			Config:  "/run/user/1000/q8s/configmaps",
			Secret:  "/run/user/1000/q8s/secrets",
			Systemd: "/home/alice/.config/systemd/user",
			Traefik: "/home/alice/.local/share/q8s/traefik",
		}
	}

	f.files = map[string][]byte{
		dirs.Data + "/certs/server.crt": makeCert(t, testNow.Add(365*24*time.Hour)),
	}
	if rootful {
		f.files["/etc/subuid"] = []byte("containers:2147483647:2147483648\n")
		f.files["/etc/subgid"] = []byte("containers:2147483647:2147483648\n")
		f.files["/sys/fs/cgroup/cgroup.controllers"] = []byte("cpu memory pids\n")
	} else {
		f.files["/etc/subuid"] = []byte("alice:100000:65536\n")
		f.files["/etc/subgid"] = []byte("alice:100000:65536\n")
		f.files["/sys/fs/cgroup/user.slice/user-1000.slice/user@1000.service/cgroup.controllers"] = []byte("cpu memory pids\n")
	}

	f.cmds = make(map[string]cmdResult)
	f.setCmd("5.8.2\n", nil, "podman", "version", "--format", "{{.Client.Version}}")
	f.setCmd("/var/lib/containers/storage\n", nil, "podman", "info", "--format", "{{.Store.GraphRoot}}")
	f.setCmd("pasta\n", nil, "podman", "info", "--format", "{{.Host.RootlessNetworkCmd}}")
	f.setCmd("", nil, "podman", "network", "ls", "--filter", managedByNetworkFilter, "--format", "{{.Name}}")
	f.setCmd("nftables v1.0.9\n", nil, "nft", "--version")

	f.fs = map[string]string{
		"/var/lib/containers/storage": "ext4",
		dirs.Data:                     "ext4",
		dirs.Traefik:                  "ext4",
	}
	if rootful {
		f.fs["/run/q8s"] = "ext4"
	} else {
		f.fs["/run/user/1000/q8s"] = "ext4"
	}
	f.writable = map[string]bool{dirs.Traefik: true}
	f.diskFree = make(map[string][2]uint64)
	f.lingerOn = true

	f.env = Env{
		Rootful: rootful,
		UID:     1000,
		User:    "alice",
		Kernel:  "6.12.0-160100.8-default",
		ReadFile: func(path string) ([]byte, error) {
			data, ok := f.files[path]
			if !ok {
				return nil, os.ErrNotExist
			}
			return data, nil
		},
		ReadDir: func(string) ([]os.DirEntry, error) { return nil, os.ErrNotExist },
		Command: func(name string, args ...string) ([]byte, error) {
			key := cmdKey(name, args...)
			r, ok := f.cmds[key]
			if !ok {
				return nil, fmt.Errorf("unexpected command: %s", key)
			}
			// systemctl is-active writes the state to stdout and exits
			// non-zero for an inactive unit, so keep the output on error.
			return []byte(r.out), r.err
		},
		FSType: func(path string) (string, error) {
			fs, ok := f.fs[path]
			if !ok {
				return "", os.ErrNotExist
			}
			return fs, nil
		},
		Writable: func(path string) bool {
			return f.writable[path]
		},
		DiskFree: func(path string) (uint64, uint64, error) {
			if v, ok := f.diskFree[path]; ok {
				return v[0], v[1], nil
			}
			return 10 << 30, 100 << 20, nil
		},
		Linger: func() (bool, error) {
			return f.lingerOn, f.lingerErr
		},
		Now:  testNow,
		Dirs: dirs,
	}
	return f
}

func makeCert(t *testing.T, notAfter time.Time) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "q8s"},
		NotBefore:    testNow.Add(-48 * time.Hour),
		NotAfter:     notAfter,
		DNSNames:     []string{"localhost", "q8s"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func getCheck(t *testing.T, r Report, id string) Check {
	t.Helper()
	for _, c := range r.Checks {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("check %q not found in %v", id, checkIDs(r))
	return Check{}
}

func checkIDs(r Report) []string {
	ids := make([]string, 0, len(r.Checks))
	for _, c := range r.Checks {
		ids = append(ids, c.ID)
	}
	return ids
}

func TestUserNamespaceCheck(t *testing.T) {
	tests := []struct {
		name     string
		rootful  bool
		subuid   string
		subgid   string
		want     Status
		wantFix  string
		wantGain bool
		wantLoss bool
	}{
		{
			name:     "rootful with containers in both files",
			rootful:  true,
			subuid:   "containers:2147483647:2147483648\n",
			subgid:   "containers:2147483647:2147483648\n",
			want:     StatusOK,
			wantGain: true,
		},
		{
			name:     "rootful without containers",
			rootful:  true,
			subuid:   "",
			subgid:   "",
			want:     StatusWarn,
			wantFix:  "q8s serve adds it on its next start",
			wantLoss: true,
		},
		{
			name:     "rootful present in subuid but missing in subgid",
			rootful:  true,
			subuid:   "containers:2147483647:2147483648\n",
			subgid:   "# no containers here\n",
			want:     StatusWarn,
			wantFix:  ">> /etc/subgid",
			wantLoss: true,
		},
		{
			name:     "rootful count too small",
			rootful:  true,
			subuid:   "containers:100000:1000\n",
			subgid:   "containers:100000:1000\n",
			want:     StatusWarn,
			wantFix:  "replace the 'containers' lines",
			wantLoss: true,
		},
		{
			name:     "rootful comments and blank lines are ignored",
			rootful:  true,
			subuid:   "\n# a comment\n\ncontainers:2147483647:2147483648\n",
			subgid:   "# another comment\ncontainers:2147483647:2147483648\n",
			want:     StatusOK,
			wantGain: true,
		},
		{
			name:     "rootless matched by name",
			rootful:  false,
			subuid:   "alice:100000:65536\n",
			subgid:   "alice:100000:65536\n",
			want:     StatusOK,
			wantGain: true,
		},
		{
			name:     "rootless matched by numeric uid",
			rootful:  false,
			subuid:   "1000:100000:65536\n",
			subgid:   "1000:100000:65536\n",
			want:     StatusOK,
			wantGain: true,
		},
		{
			name:     "rootless missing entry",
			rootful:  false,
			subuid:   "",
			subgid:   "",
			want:     StatusFail,
			wantFix:  "usermod --add-subuids",
			wantLoss: true,
		},
		{
			name:     "rootless count too small",
			rootful:  false,
			subuid:   "alice:100000:1000\n",
			subgid:   "alice:100000:1000\n",
			want:     StatusFail,
			wantFix:  "usermod --add-subuids",
			wantLoss: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t, tc.rootful)
			f.files["/etc/subuid"] = []byte(tc.subuid)
			f.files["/etc/subgid"] = []byte(tc.subgid)
			c := getCheck(t, Run(f.env), "userns")
			if c.Status != tc.want {
				t.Fatalf("status = %q, want %q (detail %q)", c.Status, tc.want, c.Detail)
			}
			if tc.wantFix != "" && !strings.Contains(c.Fix, tc.wantFix) {
				t.Errorf("fix %q does not contain %q", c.Fix, tc.wantFix)
			}
			if tc.wantGain && c.Gain == "" {
				t.Errorf("expected a gain line")
			}
			if tc.wantLoss && c.Loss == "" {
				t.Errorf("expected a loss line")
			}
		})
	}
}

func TestUserNamespaceDetailNamesMissingFile(t *testing.T) {
	f := newFake(t, true)
	f.files["/etc/subuid"] = []byte("containers:2147483647:2147483648\n")
	f.files["/etc/subgid"] = []byte("")
	c := getCheck(t, Run(f.env), "userns")
	if !strings.Contains(c.Detail, "/etc/subgid") {
		t.Errorf("detail %q should name /etc/subgid", c.Detail)
	}
	if strings.Contains(c.Detail, "/etc/subuid") {
		t.Errorf("detail %q should not name /etc/subuid", c.Detail)
	}
}

func TestUserNSAvailable(t *testing.T) {
	t.Run("rootful with containers", func(t *testing.T) {
		if !UserNSAvailable(newFake(t, true).env) {
			t.Fatal("expected userns to be available")
		}
	})
	t.Run("rootful missing subgid", func(t *testing.T) {
		f := newFake(t, true)
		f.files["/etc/subgid"] = []byte("")
		if UserNSAvailable(f.env) {
			t.Fatal("expected userns to be unavailable")
		}
	})
	t.Run("rootful count too small", func(t *testing.T) {
		f := newFake(t, true)
		f.files["/etc/subuid"] = []byte("containers:1000:1000\n")
		if UserNSAvailable(f.env) {
			t.Fatal("expected userns to be unavailable")
		}
	})
	t.Run("rootless is always false here", func(t *testing.T) {
		if UserNSAvailable(newFake(t, false).env) {
			t.Fatal("rootless should not report userns auto as available")
		}
	})
}

func TestIDMapCheck(t *testing.T) {
	tests := []struct {
		name    string
		rootful bool
		kernel  string
		fs      map[string]string
		want    Status
	}{
		{
			name:    "rootless not needed",
			rootful: false,
			kernel:  "6.12.0-default",
			want:    StatusInfo,
		},
		{
			name:    "6.12 ext4 and tmpfs",
			rootful: true,
			kernel:  "6.12.0-160100.8-default",
			fs: map[string]string{
				"/var/lib/containers/storage": "ext4",
				"/etc/q8s":                    "ext4",
				"/run/q8s":                    "tmpfs",
				"/etc/q8s/traefik":            "tmpfs",
			},
			want: StatusOK,
		},
		{
			name:    "kernel 6.1 with tmpfs",
			rootful: true,
			kernel:  "6.1.0-default",
			fs: map[string]string{
				"/var/lib/containers/storage": "ext4",
				"/etc/q8s":                    "ext4",
				"/run/q8s":                    "tmpfs",
				"/etc/q8s/traefik":            "tmpfs",
			},
			want: StatusWarn,
		},
		{
			name:    "overlay path",
			rootful: true,
			kernel:  "6.12.0-default",
			fs: map[string]string{
				"/var/lib/containers/storage": "ext4",
				"/etc/q8s":                    "overlay",
				"/run/q8s":                    "ext4",
				"/etc/q8s/traefik":            "ext4",
			},
			want: StatusWarn,
		},
		{
			name:    "unknown filesystem",
			rootful: true,
			kernel:  "6.12.0-default",
			fs: map[string]string{
				"/var/lib/containers/storage": "other:0x1234",
				"/etc/q8s":                    "ext4",
				"/run/q8s":                    "ext4",
				"/etc/q8s/traefik":            "ext4",
			},
			want: StatusWarn,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t, tc.rootful)
			f.env.Kernel = tc.kernel
			if tc.fs != nil {
				f.fs = tc.fs
			}
			c := getCheck(t, Run(f.env), "idmap")
			if c.Status != tc.want {
				t.Fatalf("status = %q, want %q (detail %q)", c.Status, tc.want, c.Detail)
			}
			if tc.want == StatusOK && !strings.Contains(c.Detail, "=") {
				t.Errorf("detail %q should list path=fstype entries", c.Detail)
			}
		})
	}
}

func TestPodmanCheck(t *testing.T) {
	tests := []struct {
		name    string
		version string
		missing bool
		want    Status
	}{
		{name: "podman 5.8.2", version: "5.8.2", want: StatusOK},
		{name: "podman 5.0.0", version: "5.0.0", want: StatusOK},
		{name: "podman 4.9", version: "4.9.3", want: StatusFail},
		{name: "podman missing", missing: true, want: StatusFail},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t, true)
			key := cmdKey("podman", "version", "--format", "{{.Client.Version}}")
			if tc.missing {
				delete(f.cmds, key)
			} else {
				f.setCmd(tc.version+"\n", nil, "podman", "version", "--format", "{{.Client.Version}}")
			}
			r := Run(f.env)
			c := getCheck(t, r, "podman")
			if c.Status != tc.want {
				t.Fatalf("status = %q, want %q", c.Status, tc.want)
			}
			if !tc.missing && !strings.Contains(c.Detail, tc.version) {
				t.Errorf("detail %q should contain version %q", c.Detail, tc.version)
			}
			if !tc.missing && r.Podman != tc.version {
				t.Errorf("report podman = %q, want %q", r.Podman, tc.version)
			}
		})
	}
}

func TestCgroupsCheck(t *testing.T) {
	tests := []struct {
		name         string
		rootful      bool
		controllers  string
		unreadable   bool
		want         Status
		wantDetail   string
		wantLossPart string
	}{
		{
			name:        "all delegated",
			rootful:     false,
			controllers: "cpu memory pids\n",
			want:        StatusOK,
		},
		{
			name:         "missing memory",
			rootful:      false,
			controllers:  "cpu pids\n",
			want:         StatusWarn,
			wantDetail:   "memory",
			wantLossPart: "memory",
		},
		{
			name:       "cgroup v2 missing",
			rootful:    false,
			unreadable: true,
			want:       StatusWarn,
			wantDetail: "cgroup v2 not detected",
		},
		{
			name:         "rootful missing cpu",
			rootful:      true,
			controllers:  "memory pids\n",
			want:         StatusWarn,
			wantDetail:   "cpu",
			wantLossPart: "cpu",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t, tc.rootful)
			var path string
			if tc.rootful {
				path = "/sys/fs/cgroup/cgroup.controllers"
			} else {
				path = "/sys/fs/cgroup/user.slice/user-1000.slice/user@1000.service/cgroup.controllers"
			}
			if tc.unreadable {
				delete(f.files, path)
			} else {
				f.files[path] = []byte(tc.controllers)
			}
			c := getCheck(t, Run(f.env), "cgroups")
			if c.Status != tc.want {
				t.Fatalf("status = %q, want %q (detail %q)", c.Status, tc.want, c.Detail)
			}
			if tc.wantDetail != "" && !strings.Contains(c.Detail, tc.wantDetail) {
				t.Errorf("detail %q should contain %q", c.Detail, tc.wantDetail)
			}
			if tc.wantLossPart != "" && !strings.Contains(c.Loss, tc.wantLossPart) {
				t.Errorf("loss %q should contain %q", c.Loss, tc.wantLossPart)
			}
		})
	}
}

func TestCertificatesCheck(t *testing.T) {
	tests := []struct {
		name     string
		notAfter time.Time
		missing  bool
		want     Status
	}{
		{name: "expired", notAfter: testNow.Add(-24 * time.Hour), want: StatusFail},
		{name: "expires in 10 days", notAfter: testNow.Add(10 * 24 * time.Hour), want: StatusWarn},
		{name: "valid for a year", notAfter: testNow.Add(365 * 24 * time.Hour), want: StatusOK},
		{name: "missing", missing: true, want: StatusFail},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t, true)
			path := f.env.Dirs.Data + "/certs/server.crt"
			if tc.missing {
				delete(f.files, path)
			} else {
				f.files[path] = makeCert(t, tc.notAfter)
			}
			r := Run(f.env)
			c := getCheck(t, r, "certificates")
			if c.Status != tc.want {
				t.Fatalf("status = %q, want %q (detail %q)", c.Status, tc.want, c.Detail)
			}
			if tc.want == StatusWarn && !strings.Contains(c.Fix, "q8s install") {
				t.Errorf("fix %q should point at q8s install", c.Fix)
			}
			if !tc.missing && !strings.Contains(c.Detail, tc.notAfter.UTC().Format(time.RFC3339)) {
				t.Errorf("detail %q should contain not-after %q", c.Detail, tc.notAfter.UTC().Format(time.RFC3339))
			}
		})
	}
}

func TestLingerCheck(t *testing.T) {
	t.Run("enabled", func(t *testing.T) {
		f := newFake(t, false)
		c := getCheck(t, Run(f.env), "linger")
		if c.Status != StatusOK {
			t.Fatalf("status = %q, want ok", c.Status)
		}
	})
	t.Run("disabled", func(t *testing.T) {
		f := newFake(t, false)
		f.lingerOn = false
		c := getCheck(t, Run(f.env), "linger")
		if c.Status != StatusWarn {
			t.Fatalf("status = %q, want warn", c.Status)
		}
		if !strings.Contains(c.Fix, "sudo loginctl enable-linger alice") {
			t.Errorf("fix %q should enable linger", c.Fix)
		}
	})
	t.Run("loginctl unavailable", func(t *testing.T) {
		f := newFake(t, false)
		f.lingerErr = fmt.Errorf("no loginctl")
		c := getCheck(t, Run(f.env), "linger")
		if c.Status != StatusInfo {
			t.Fatalf("status = %q, want info", c.Status)
		}
		if !strings.Contains(c.Detail, "unknown") {
			t.Errorf("detail %q should say unknown", c.Detail)
		}
	})
}

func TestFirewallReloadCheck(t *testing.T) {
	notActive := fmt.Errorf("exit status 3")

	t.Run("firewalld not active", func(t *testing.T) {
		f := newFake(t, true)
		f.setCmd("inactive\n", notActive, "systemctl", "is-active", "firewalld.service")
		c := getCheck(t, Run(f.env), "firewall-reload")
		if c.Status != StatusOK || c.Detail != "firewalld is not active" {
			t.Fatalf("check = %+v, want ok with firewalld not active", c)
		}
	})
	t.Run("reload service active", func(t *testing.T) {
		f := newFake(t, true)
		f.setCmd("active\n", nil, "systemctl", "is-active", "firewalld.service")
		f.setCmd("active\n", nil, "systemctl", "is-active", "netavark-firewalld-reload.service")
		c := getCheck(t, Run(f.env), "firewall-reload")
		if c.Status != StatusOK {
			t.Fatalf("status = %q, want ok", c.Status)
		}
		if !strings.Contains(c.Detail, "netavark-firewalld-reload.service is active") {
			t.Errorf("detail %q should name the active reload service", c.Detail)
		}
	})
	t.Run("unit installed but not active", func(t *testing.T) {
		f := newFake(t, true)
		f.setCmd("active\n", nil, "systemctl", "is-active", "firewalld.service")
		f.setCmd("inactive\n", notActive, "systemctl", "is-active", "netavark-firewalld-reload.service")
		f.setCmd("netavark-firewalld-reload.service disabled\n", nil, "systemctl", "list-unit-files", "--no-legend", "netavark-firewalld-reload.service")
		c := getCheck(t, Run(f.env), "firewall-reload")
		if c.Status != StatusWarn {
			t.Fatalf("status = %q, want warn", c.Status)
		}
		if !strings.Contains(c.Detail, "pod networking breaks on firewall-cmd --reload") {
			t.Errorf("detail %q should describe the breakage", c.Detail)
		}
		if !strings.Contains(c.Loss, "bridge networking and DNS") || !strings.Contains(c.Loss, "podman network reload --all") {
			t.Errorf("loss %q should explain the loss and the manual fix", c.Loss)
		}
		if !strings.Contains(c.Fix, "sudo systemctl enable --now netavark-firewalld-reload.service") {
			t.Errorf("fix %q should enable the unit", c.Fix)
		}
	})
	t.Run("unit not installed", func(t *testing.T) {
		f := newFake(t, true)
		f.setCmd("active\n", nil, "systemctl", "is-active", "firewalld.service")
		f.setCmd("inactive\n", notActive, "systemctl", "is-active", "netavark-firewalld-reload.service")
		f.setCmd("", nil, "systemctl", "list-unit-files", "--no-legend", "netavark-firewalld-reload.service")
		c := getCheck(t, Run(f.env), "firewall-reload")
		if c.Status != StatusWarn {
			t.Fatalf("status = %q, want warn", c.Status)
		}
		if !strings.Contains(c.Detail, "not installed") {
			t.Errorf("detail %q should say the unit is missing", c.Detail)
		}
		if !strings.Contains(c.Fix, "podman network reload --all") || !strings.Contains(c.Fix, "not installed") {
			t.Errorf("fix %q should point at the manual reload", c.Fix)
		}
	})
	t.Run("systemctl unavailable", func(t *testing.T) {
		f := newFake(t, true)
		f.setCmd("", fmt.Errorf("exec: systemctl: not found"), "systemctl", "is-active", "firewalld.service")
		c := getCheck(t, Run(f.env), "firewall-reload")
		if c.Status != StatusInfo || c.Detail != "unknown" {
			t.Fatalf("check = %+v, want info with unknown detail", c)
		}
	})
}

func TestCheckOrderAndRootfulSkipsLinger(t *testing.T) {
	rootful := newFake(t, true)
	got := checkIDs(Run(rootful.env))
	want := []string{"podman", "kernel", "userns", "idmap", "cgroups", "network", "service-cidr", "nft", "firewall-reload", "certificates", "traefik-dir", "disk", "volumes", "networks", "env-files", "hook-binary", "legacy-names", "features"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("rootful check ids = %v, want %v", got, want)
	}

	rootless := newFake(t, false)
	got = checkIDs(Run(rootless.env))
	want = []string{"podman", "kernel", "userns", "idmap", "linger", "cgroups", "network", "service-cidr", "nft", "hostnetwork-proxy", "certificates", "traefik-dir", "disk", "volumes", "networks", "network-dns", "aardvark-dns", "env-files", "hook-binary", "legacy-names", "features"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("rootless check ids = %v, want %v", got, want)
	}
}

func TestTraefikDirCheck(t *testing.T) {
	t.Run("exists and writable", func(t *testing.T) {
		f := newFake(t, true)
		c := getCheck(t, Run(f.env), "traefik-dir")
		if c.Status != StatusOK {
			t.Fatalf("status = %q, want ok", c.Status)
		}
	})
	t.Run("missing", func(t *testing.T) {
		f := newFake(t, true)
		delete(f.fs, f.env.Dirs.Traefik)
		c := getCheck(t, Run(f.env), "traefik-dir")
		if c.Status != StatusInfo {
			t.Fatalf("status = %q, want info (detail %q)", c.Status, c.Detail)
		}
	})
	t.Run("not writable", func(t *testing.T) {
		f := newFake(t, true)
		f.writable[f.env.Dirs.Traefik] = false
		c := getCheck(t, Run(f.env), "traefik-dir")
		if c.Status != StatusFail {
			t.Fatalf("status = %q, want fail", c.Status)
		}
		if !strings.Contains(c.Loss, "Ingress changes cannot be written") {
			t.Errorf("loss %q should explain the failure", c.Loss)
		}
	})
}

func TestDiskSpaceCheck(t *testing.T) {
	t.Run("enough free", func(t *testing.T) {
		f := newFake(t, true)
		c := getCheck(t, Run(f.env), "disk")
		if c.Status != StatusOK {
			t.Fatalf("status = %q, want ok (detail %q)", c.Status, c.Detail)
		}
		if !strings.Contains(c.Detail, f.env.Dirs.Quadlet) {
			t.Errorf("detail %q should mention the quadlet dir", c.Detail)
		}
	})
	t.Run("low data dir", func(t *testing.T) {
		f := newFake(t, true)
		f.diskFree[f.env.Dirs.Data] = [2]uint64{10 << 20, 100 << 20}
		c := getCheck(t, Run(f.env), "disk")
		if c.Status != StatusWarn {
			t.Fatalf("status = %q, want warn", c.Status)
		}
		if !strings.Contains(c.Fix, f.env.Dirs.Data) {
			t.Errorf("fix %q should name the low path", c.Fix)
		}
	})
	t.Run("no statfs", func(t *testing.T) {
		f := newFake(t, true)
		f.env.DiskFree = nil
		c := getCheck(t, Run(f.env), "disk")
		if c.Status != StatusInfo {
			t.Fatalf("status = %q, want info", c.Status)
		}
	})
	t.Run("statfs unavailable", func(t *testing.T) {
		f := newFake(t, true)
		f.env.DiskFree = func(string) (uint64, uint64, error) {
			return 0, 0, fmt.Errorf("boom")
		}
		c := getCheck(t, Run(f.env), "disk")
		if c.Status != StatusInfo {
			t.Fatalf("status = %q, want info when no path could be checked", c.Status)
		}
	})
}

func TestNetworkCheckAndSummary(t *testing.T) {
	rootful := newFake(t, true)
	r := Run(rootful.env)
	c := getCheck(t, r, "network")
	if c.Status != StatusOK {
		t.Fatalf("rootful network status = %q, want ok", c.Status)
	}
	if !strings.Contains(summaryText(r, "networking"), "kernel NAT") {
		t.Errorf("rootful networking summary = %q", summaryText(r, "networking"))
	}

	rootless := newFake(t, false)
	r = Run(rootless.env)
	c = getCheck(t, r, "network")
	if c.Status != StatusInfo || c.Detail != "pasta" {
		t.Fatalf("rootless network = %+v, want info with pasta", c)
	}
	if !strings.Contains(summaryText(r, "networking"), "pasta") {
		t.Errorf("rootless networking summary = %q", summaryText(r, "networking"))
	}
}

func summaryText(r Report, topic string) string {
	for _, s := range r.Summary {
		if s.Topic == topic {
			return s.Text
		}
	}
	return ""
}

func TestExitCode(t *testing.T) {
	tests := []struct {
		name   string
		checks []Check
		want   int
	}{
		{name: "all ok and info", checks: []Check{{Status: StatusOK}, {Status: StatusInfo}}, want: 0},
		{name: "one warn", checks: []Check{{Status: StatusOK}, {Status: StatusWarn}}, want: 1},
		{name: "one fail", checks: []Check{{Status: StatusWarn}, {Status: StatusFail}}, want: 2},
		{name: "no checks", checks: nil, want: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExitCode(Report{Checks: tc.checks}); got != tc.want {
				t.Errorf("ExitCode = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestJSONRoundTrip(t *testing.T) {
	f := newFake(t, true)
	original := Run(f.env)
	data, err := json.MarshalIndent(original, "", "  ")
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got Report
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !reflect.DeepEqual(original, got) {
		t.Fatalf("round trip mismatch:\noriginal: %+v\ngot:      %+v", original, got)
	}
}

func TestRenderText(t *testing.T) {
	f := newFake(t, true)
	delete(f.files, "/etc/subuid")
	delete(f.files, "/etc/subgid")
	r := Run(f.env)

	var buf bytes.Buffer
	RenderText(&buf, r)
	out := buf.String()

	for _, want := range []string{
		"q8s doctor: rootful, podman 5.8.2",
		"[warn] userns",
		"lose: container uids are host uids",
		"fix:  q8s serve adds it on its next start (or by hand: echo containers:2147483647:2147483648 >> /etc/subuid",
		"\nsummary\n",
		"  isolation",
		"  certificates",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output does not contain %q:\n%s", want, out)
		}
	}
}

func TestRenderTextHidesGainOnWarn(t *testing.T) {
	r := Report{
		Mode:   "rootful",
		Podman: "5.8.2",
		Kernel: "6.12.0",
		Checks: []Check{{
			ID:     "userns",
			Status: StatusWarn,
			Detail: "broken",
			Gain:   "should not be printed",
			Loss:   "the loss",
			Fix:    "the fix",
		}},
	}
	var buf bytes.Buffer
	RenderText(&buf, r)
	out := buf.String()
	if strings.Contains(out, "gain:") {
		t.Errorf("warn check should not print a gain line:\n%s", out)
	}
	if !strings.Contains(out, "lose: the loss") || !strings.Contains(out, "fix:  the fix") {
		t.Errorf("warn check should print loss and fix lines:\n%s", out)
	}
}

func TestKernelVersionParsing(t *testing.T) {
	tests := []struct {
		release string
		major   int
		minor   int
		ok      bool
	}{
		{"6.12.0-160100.8-default", 6, 12, true},
		{"6.1.0-default", 6, 1, true},
		{"5.12", 5, 12, true},
		{"weird", 0, 0, false},
	}
	for _, tc := range tests {
		major, minor, ok := parseKernelVersion(tc.release)
		if major != tc.major || minor != tc.minor || ok != tc.ok {
			t.Errorf("parseKernelVersion(%q) = (%d, %d, %v), want (%d, %d, %v)",
				tc.release, major, minor, ok, tc.major, tc.minor, tc.ok)
		}
	}
}

// Rootless pods share the user's single subordinate range, so the summary must
// not promise per-pod isolation the way the rootful 'containers' range does.
func TestIsolationSummary(t *testing.T) {
	if got := summaryText(Run(newFake(t, true).env), "isolation"); got != "own uid range per pod" {
		t.Errorf("rootful isolation = %q", got)
	}
	got := summaryText(Run(newFake(t, false).env), "isolation")
	if !strings.Contains(got, "shared by all pods") {
		t.Errorf("rootless isolation = %q, want shared range", got)
	}
}

func TestHookBinaryCheck(t *testing.T) {
	t.Run("missing binary", func(t *testing.T) {
		f := newFake(t, true)
		dir := t.TempDir()
		f.env.Dirs.Quadlet = dir
		unit := filepath.Join(dir, "default_app.container")
		f.files[unit] = []byte(quadlet.ManagedByLabel + "\n[Service]\n" +
			"ExecStartPre=/usr/local/bin/q8s hook pre\n" +
			"ExecStartPost=/usr/local/bin/q8s hook post\n")
		if err := os.WriteFile(unit, f.files[unit], 0644); err != nil {
			t.Fatal(err)
		}
		f.env.ReadDir = os.ReadDir
		f.env.Stat = func(path string) (os.FileInfo, error) {
			return nil, os.ErrNotExist
		}
		c := getCheck(t, Run(f.env), "hook-binary")
		if c.Status != StatusWarn {
			t.Fatalf("status = %q, want warn: %+v", c.Status, c)
		}
		for _, want := range []string{"/usr/local/bin/q8s", "default_app.container", "q8s install"} {
			if !strings.Contains(c.Detail+c.Fix, want) {
				t.Errorf("report %q/%q is missing %q", c.Detail, c.Fix, want)
			}
		}
	})

	t.Run("binary exists", func(t *testing.T) {
		f := newFake(t, true)
		dir := t.TempDir()
		f.env.Dirs.Quadlet = dir
		unit := filepath.Join(dir, "default_app.container")
		f.files[unit] = []byte(quadlet.ManagedByLabel + "\n[Service]\nExecStartPre=/usr/local/bin/q8s hook pre\n")
		if err := os.WriteFile(unit, f.files[unit], 0644); err != nil {
			t.Fatal(err)
		}
		f.env.ReadDir = os.ReadDir
		info, err := os.Stat(unit)
		if err != nil {
			t.Fatal(err)
		}
		f.env.Stat = func(path string) (os.FileInfo, error) {
			if path == "/usr/local/bin/q8s" {
				return info, nil
			}
			return nil, os.ErrNotExist
		}
		c := getCheck(t, Run(f.env), "hook-binary")
		if c.Status != StatusOK {
			t.Fatalf("status = %q, want ok: %+v", c.Status, c)
		}
	})

	t.Run("unit without hooks", func(t *testing.T) {
		f := newFake(t, true)
		dir := t.TempDir()
		f.env.Dirs.Quadlet = dir
		unit := filepath.Join(dir, "default_app.container")
		f.files[unit] = []byte(quadlet.ManagedByLabel + "\n[Service]\nRestart=always\n")
		if err := os.WriteFile(unit, f.files[unit], 0644); err != nil {
			t.Fatal(err)
		}
		f.env.ReadDir = os.ReadDir
		c := getCheck(t, Run(f.env), "hook-binary")
		if c.Status != StatusOK {
			t.Fatalf("status = %q, want ok: %+v", c.Status, c)
		}
	})
}

func hostNetworkProxyStore(t *testing.T, port int32, protocol corev1.Protocol, headless bool) []byte {
	t.Helper()
	dir := t.TempDir()
	file := filepath.Join(dir, "store.json")
	st, err := store.Load(file)
	if err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "host-app", Namespace: "default"},
		Spec: corev1.PodSpec{
			HostNetwork: true,
			DNSPolicy:   corev1.DNSClusterFirstWithHostNet,
			Containers:  []corev1.Container{{Name: "app", Image: "example.com/demo-app:1"}},
		},
	}
	if _, err := st.CreatePod(pod); err != nil {
		t.Fatal(err)
	}
	clusterIP := "172.30.1.10"
	if headless {
		clusterIP = corev1.ClusterIPNone
	}
	if _, err := st.CreateService(&corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec: corev1.ServiceSpec{
			ClusterIP: clusterIP,
			Ports: []corev1.ServicePort{{
				Name: "http", Port: port, TargetPort: intstr.FromInt32(8080), Protocol: protocol,
			}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestHostNetworkProxyPortCheck(t *testing.T) {
	tests := []struct {
		name     string
		port     int32
		protocol corev1.Protocol
		headless bool
		want     Status
	}{
		{name: "privileged port", port: 80, protocol: corev1.ProtocolTCP, want: StatusWarn},
		{name: "unprivileged port", port: 8080, protocol: corev1.ProtocolTCP, want: StatusOK},
		{name: "udp is not proxied", port: 53, protocol: corev1.ProtocolUDP, want: StatusOK},
		{name: "headless has no proxy", port: 80, protocol: corev1.ProtocolTCP, headless: true, want: StatusOK},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t, false)
			f.files[filepath.Join(f.env.Dirs.Data, "store.json")] = hostNetworkProxyStore(t, tc.port, tc.protocol, tc.headless)
			f.files[unprivilegedPortStartPath] = []byte("1024\n")
			c := getCheck(t, Run(f.env), "hostnetwork-proxy")
			if c.Status != tc.want {
				t.Fatalf("status = %q, want %q: %+v", c.Status, tc.want, c)
			}
			if tc.want == StatusWarn {
				if !strings.Contains(c.Detail, "port 80") ||
					!strings.Contains(c.Fix, "sysctl net.ipv4.ip_unprivileged_port_start=80") ||
					!strings.Contains(c.Fix, "/etc/sysctl.d/") {
					t.Fatalf("warn does not name the port and both fixes: %+v", c)
				}
			}
		})
	}

	t.Run("rootful has no check", func(t *testing.T) {
		f := newFake(t, true)
		r := Run(f.env)
		for _, c := range r.Checks {
			if c.ID == "hostnetwork-proxy" {
				t.Fatal("rootful doctor emitted the rootless Service proxy check")
			}
		}
	})
}

func TestHookBinaryFromLifecycleUnitLines(t *testing.T) {
	tests := []struct {
		line   string
		binary string
		ok     bool
	}{
		{"ExecStartPre=/usr/local/bin/q8s hook pre", "/usr/local/bin/q8s", true},
		{"ExecStartPost=/usr/local/bin/q8s hook post", "/usr/local/bin/q8s", true},
		{"ExecStartPost=/usr/local/bin/q8s hook poststart", "/usr/local/bin/q8s", true},
		{"ExecStop=-/usr/local/bin/q8s hook prestop", "/usr/local/bin/q8s", true},
		{"ExecStop=/usr/local/bin/q8s hook prestop", "", false},
		{"ExecStop=-/bin/false", "", false},
		{"Restart=always", "", false},
	}
	for _, tc := range tests {
		binary, ok := hookBinaryFromUnitLine(tc.line)
		if binary != tc.binary || ok != tc.ok {
			t.Errorf("hookBinaryFromUnitLine(%q) = %q, %v; want %q, %v", tc.line, binary, ok, tc.binary, tc.ok)
		}
	}
}
