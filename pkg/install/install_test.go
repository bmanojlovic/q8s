package install

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// --- certificate re-issue and rotation ---

func testCertOptions() certInstallOptions {
	return certInstallOptions{HostGatewayIP: DefaultHostGatewayIP}
}

func snapshotCerts(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	files := make(map[string][]byte)
	for _, name := range []string{"ca.crt", "ca.key", "server.crt", "server.key", "client.crt", "client.key"} {
		data, err := os.ReadFile(filepath.Join(dir, "certs", name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		files[name] = data
	}
	return files
}

func mustLoadCert(t *testing.T, dir, name string) *x509.Certificate {
	t.Helper()
	cert, err := loadCertificate(filepath.Join(dir, "certs", name), name)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

func mustLoadKey(t *testing.T, dir, name string) *ecdsa.PrivateKey {
	t.Helper()
	key, err := loadPrivateKey(filepath.Join(dir, "certs", name), name)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func certHasDNS(cert *x509.Certificate, name string) bool {
	for _, candidate := range cert.DNSNames {
		if candidate == name {
			return true
		}
	}
	return false
}

func certHasIP(cert *x509.Certificate, ip net.IP) bool {
	for _, candidate := range cert.IPAddresses {
		if candidate.Equal(ip) {
			return true
		}
	}
	return false
}

func assertCertMatchesKey(t *testing.T, cert *x509.Certificate, key *ecdsa.PrivateKey) {
	t.Helper()
	if !samePublicKey(cert.PublicKey, &key.PublicKey) {
		t.Fatal("certificate does not belong to the private key on disk")
	}
}

// writeTestCertSet writes a complete set with independent CA, server and
// client validity periods.
func writeTestCertSet(t *testing.T, dir string, caValidity, serverValidity, clientValidity time.Duration) {
	t.Helper()
	ips, dns := serverSANs(false, DefaultHostGatewayIP, nil, nil)
	c, err := generateCertsValid(ips, dns, caValidity)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := parseCertificatePEM(c.caCert)
	if err != nil {
		t.Fatal(err)
	}
	caKey, err := parsePrivateKeyPEM(c.caKey)
	if err != nil {
		t.Fatal(err)
	}
	serverKey, err := parsePrivateKeyPEM(c.serverKey)
	if err != nil {
		t.Fatal(err)
	}
	clientKey, err := parsePrivateKeyPEM(c.clientKey)
	if err != nil {
		t.Fatal(err)
	}
	if serverValidity != caValidity {
		c.serverCert, err = issueServerCert(caCert, caKey, serverKey, ips, dns, serverValidity)
		if err != nil {
			t.Fatal(err)
		}
	}
	if clientValidity != caValidity {
		c.clientCert, err = issueClientCert(caCert, caKey, clientKey, clientValidity)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := writeCerts(dir, c); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureCertsNoChange(t *testing.T) {
	dir := t.TempDir()
	opts := testCertOptions()
	if _, err := ensureCerts(dir, opts); err != nil {
		t.Fatalf("ensureCerts: %v", err)
	}
	before := snapshotCerts(t, dir)

	changed, err := ensureCerts(dir, opts)
	if err != nil {
		t.Fatalf("ensureCerts second run: %v", err)
	}
	if changed {
		t.Error("a second install with unchanged settings replaced certificates")
	}
	after := snapshotCerts(t, dir)
	for name := range before {
		if !bytes.Equal(before[name], after[name]) {
			t.Errorf("%s changed without a reason", name)
		}
	}
}

func TestReissueServerCertOnSANChange(t *testing.T) {
	dir := t.TempDir()
	opts := testCertOptions()
	if _, err := ensureCerts(dir, opts); err != nil {
		t.Fatalf("ensureCerts: %v", err)
	}
	before := snapshotCerts(t, dir)
	oldCA := mustLoadCert(t, dir, "ca.crt")

	opts.ExtraSANDNS = []string{"api.example.com"}
	changed, err := ensureCerts(dir, opts)
	if err != nil {
		t.Fatalf("ensureCerts with a new SAN: %v", err)
	}
	if !changed {
		t.Fatal("a SAN change did not re-issue the server certificate")
	}
	after := snapshotCerts(t, dir)
	for _, name := range []string{"ca.crt", "ca.key", "server.key", "client.crt", "client.key"} {
		if !bytes.Equal(before[name], after[name]) {
			t.Errorf("%s changed; only server.crt may change", name)
		}
	}
	if bytes.Equal(before["server.crt"], after["server.crt"]) {
		t.Error("server.crt was not re-issued")
	}

	serverCert := mustLoadCert(t, dir, "server.crt")
	if err := serverCert.CheckSignatureFrom(oldCA); err != nil {
		t.Errorf("re-issued server certificate does not verify against the old CA: %v", err)
	}
	if !certHasDNS(serverCert, "api.example.com") {
		t.Error("re-issued server certificate is missing the new SAN")
	}
	if !certHasDNS(serverCert, HostContainersInternal) {
		t.Error("re-issued server certificate is missing host.containers.internal")
	}
	if !certHasIP(serverCert, net.ParseIP(DefaultHostGatewayIP)) {
		t.Error("re-issued server certificate is missing the rootless host gateway IP")
	}
	assertCertMatchesKey(t, serverCert, mustLoadKey(t, dir, "server.key"))
}

func TestReissueExpiringServerCert(t *testing.T) {
	dir := t.TempDir()
	writeTestCertSet(t, dir, 365*24*time.Hour, 10*24*time.Hour, 365*24*time.Hour)
	before := snapshotCerts(t, dir)
	oldCA := mustLoadCert(t, dir, "ca.crt")

	changed, err := ensureCerts(dir, testCertOptions())
	if err != nil {
		t.Fatalf("ensureCerts: %v", err)
	}
	if !changed {
		t.Fatal("a server certificate expiring in 10 days was not re-issued")
	}
	after := snapshotCerts(t, dir)
	for _, name := range []string{"ca.crt", "ca.key", "server.key", "client.crt", "client.key"} {
		if !bytes.Equal(before[name], after[name]) {
			t.Errorf("%s changed; only server.crt may change", name)
		}
	}
	serverCert := mustLoadCert(t, dir, "server.crt")
	if err := serverCert.CheckSignatureFrom(oldCA); err != nil {
		t.Errorf("re-issued server certificate does not verify against the old CA: %v", err)
	}
	if time.Until(serverCert.NotAfter) < 180*24*time.Hour {
		t.Errorf("re-issued server certificate still expires soon: %s", serverCert.NotAfter)
	}
	assertCertMatchesKey(t, serverCert, mustLoadKey(t, dir, "server.key"))
}

func TestReissueExpiringClientCert(t *testing.T) {
	dir := t.TempDir()
	writeTestCertSet(t, dir, 365*24*time.Hour, 365*24*time.Hour, 10*24*time.Hour)
	before := snapshotCerts(t, dir)
	oldCA := mustLoadCert(t, dir, "ca.crt")

	changed, err := ensureCerts(dir, testCertOptions())
	if err != nil {
		t.Fatalf("ensureCerts: %v", err)
	}
	if !changed {
		t.Fatal("an admin client certificate expiring in 10 days was not re-issued")
	}
	after := snapshotCerts(t, dir)
	for _, name := range []string{"ca.crt", "ca.key", "server.crt", "server.key", "client.key"} {
		if !bytes.Equal(before[name], after[name]) {
			t.Errorf("%s changed; only client.crt may change", name)
		}
	}
	clientCert := mustLoadCert(t, dir, "client.crt")
	if err := clientCert.CheckSignatureFrom(oldCA); err != nil {
		t.Errorf("re-issued client certificate does not verify against the old CA: %v", err)
	}
	if time.Until(clientCert.NotAfter) < 180*24*time.Hour {
		t.Errorf("re-issued client certificate still expires soon: %s", clientCert.NotAfter)
	}
	assertCertMatchesKey(t, clientCert, mustLoadKey(t, dir, "client.key"))
}

func TestRotateCA(t *testing.T) {
	dir := t.TempDir()
	opts := testCertOptions()
	if _, err := ensureCerts(dir, opts); err != nil {
		t.Fatalf("ensureCerts: %v", err)
	}
	before := snapshotCerts(t, dir)
	oldClient := mustLoadCert(t, dir, "client.crt")
	if err := SaveRevokedCertificates(RevokedPath(dir), RevokedCertificates{
		Users:   []string{"alice"},
		Serials: []string{"deadbeef"},
	}); err != nil {
		t.Fatal(err)
	}

	opts.RotateCA = true
	changed, err := ensureCerts(dir, opts)
	if err != nil {
		t.Fatalf("ensureCerts --rotate-ca: %v", err)
	}
	if !changed {
		t.Fatal("CA rotation did not report a certificate change")
	}
	after := snapshotCerts(t, dir)
	for _, name := range []string{"ca.crt", "ca.key", "server.key", "client.key"} {
		if bytes.Equal(before[name], after[name]) {
			t.Errorf("%s did not change on CA rotation", name)
		}
	}
	newCA := mustLoadCert(t, dir, "ca.crt")
	if bytes.Equal(before["ca.crt"], after["ca.crt"]) {
		t.Error("ca.crt was not replaced")
	}
	if err := oldClient.CheckSignatureFrom(newCA); err == nil {
		t.Error("old admin client certificate still verifies against the new CA")
	}
	if err := mustLoadCert(t, dir, "server.crt").CheckSignatureFrom(newCA); err != nil {
		t.Errorf("new server certificate does not verify against the new CA: %v", err)
	}
	revoked, err := LoadRevokedCertificates(RevokedPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if len(revoked.Users) != 0 || len(revoked.Serials) != 0 {
		t.Errorf("revoked.json was not emptied: %+v", revoked)
	}
}

func TestReissuedValidityCappedAtCANotAfter(t *testing.T) {
	dir := t.TempDir()
	writeTestCertSet(t, dir, 20*24*time.Hour, 20*24*time.Hour, 20*24*time.Hour)
	caCert := mustLoadCert(t, dir, "ca.crt")

	opts := testCertOptions()
	opts.ReissueServerCert = true
	if _, err := ensureCerts(dir, opts); err != nil {
		t.Fatalf("ensureCerts: %v", err)
	}
	for _, name := range []string{"server.crt", "client.crt"} {
		cert := mustLoadCert(t, dir, name)
		if cert.NotAfter.After(caCert.NotAfter) {
			t.Errorf("%s expires %s, past the CA NotAfter %s", name, cert.NotAfter, caCert.NotAfter)
		}
	}
}

func TestMissingServerCertIsReissuedWithoutRotatingCA(t *testing.T) {
	dir := t.TempDir()
	opts := testCertOptions()
	if _, err := ensureCerts(dir, opts); err != nil {
		t.Fatalf("ensureCerts: %v", err)
	}
	before := snapshotCerts(t, dir)
	oldCA := mustLoadCert(t, dir, "ca.crt")
	if err := os.Remove(filepath.Join(dir, "certs", "server.crt")); err != nil {
		t.Fatal(err)
	}
	changed, err := ensureCerts(dir, opts)
	if err != nil {
		t.Fatalf("ensureCerts without server.crt: %v", err)
	}
	if !changed {
		t.Fatal("missing server.crt was not re-issued")
	}
	after := snapshotCerts(t, dir)
	for _, name := range []string{"ca.crt", "ca.key", "server.key", "client.crt", "client.key"} {
		if !bytes.Equal(before[name], after[name]) {
			t.Errorf("%s changed; only server.crt may be re-issued", name)
		}
	}
	if err := mustLoadCert(t, dir, "server.crt").CheckSignatureFrom(oldCA); err != nil {
		t.Errorf("re-issued server certificate does not verify against the existing CA: %v", err)
	}
}

func TestEnsureCertsFallsBackWhenCAKeyIsMissing(t *testing.T) {
	dir := t.TempDir()
	opts := testCertOptions()
	if _, err := ensureCerts(dir, opts); err != nil {
		t.Fatalf("ensureCerts: %v", err)
	}
	before := snapshotCerts(t, dir)
	if err := os.Remove(filepath.Join(dir, "certs", "ca.key")); err != nil {
		t.Fatal(err)
	}
	changed, err := ensureCerts(dir, opts)
	if err != nil {
		t.Fatalf("ensureCerts without ca.key: %v", err)
	}
	if !changed {
		t.Fatal("missing ca.key did not fall back to full generation")
	}
	after := snapshotCerts(t, dir)
	if bytes.Equal(before["ca.crt"], after["ca.crt"]) {
		t.Error("fallback did not generate a new CA")
	}
}

func TestServerSANDefaults(t *testing.T) {
	_, rootlessDNS := requiredServerSANs(false, DefaultHostGatewayIP, nil, nil)
	if !containsString(rootlessDNS, HostContainersInternal) {
		t.Errorf("rootless defaults %v are missing %s", rootlessDNS, HostContainersInternal)
	}
	rootlessIPs, _ := requiredServerSANs(false, DefaultHostGatewayIP, nil, nil)
	if !containsIP(rootlessIPs, net.ParseIP(DefaultHostGatewayIP)) {
		t.Errorf("rootless defaults %v are missing the host gateway IP", rootlessIPs)
	}

	rootfulIPs, rootfulDNS := requiredServerSANs(true, DefaultHostGatewayIP, nil, nil)
	if !containsString(rootfulDNS, HostContainersInternal) {
		t.Errorf("rootful defaults %v are missing %s", rootfulDNS, HostContainersInternal)
	}
	if containsIP(rootfulIPs, net.ParseIP(DefaultHostGatewayIP)) {
		t.Errorf("rootful defaults %v must not contain the rootless host gateway IP", rootfulIPs)
	}

	ips, dns := requiredServerSANs(false, "198.51.100.7", []net.IP{net.ParseIP("203.0.113.9")}, []string{"api.example.com"})
	if !containsIP(ips, net.ParseIP("198.51.100.7")) || !containsIP(ips, net.ParseIP("203.0.113.9")) {
		t.Errorf("custom IPs missing from %v", ips)
	}
	if !containsString(dns, "api.example.com") || !containsString(dns, HostContainersInternal) {
		t.Errorf("custom DNS names missing from %v", dns)
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func containsIP(values []net.IP, want net.IP) bool {
	for _, value := range values {
		if value.Equal(want) {
			return true
		}
	}
	return false
}

// --- installer fixes ---

func TestNormalizeServerURL(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"myhost", "https://myhost:6443"},
		{"https://myhost", "https://myhost:6443"},
		{"https://myhost:8443", "https://myhost:8443"},
		{"https://myhost/path", "https://myhost:6443/path"},
		{"http://myhost", "http://myhost:6443"},
	}
	for _, tc := range cases {
		if got := normalizeServerURL(tc.in, 6443); got != tc.want {
			t.Errorf("normalizeServerURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestGenerateCertsValidAndUniqueSerials(t *testing.T) {
	c1, err := generateCerts(nil, nil)
	if err != nil {
		t.Fatalf("generateCerts: %v", err)
	}
	// All six PEM artifacts must decode.
	for name, pemBytes := range map[string][]byte{
		"ca.crt": c1.caCert, "ca.key": c1.caKey,
		"server.crt": c1.serverCert, "server.key": c1.serverKey,
		"client.crt": c1.clientCert, "client.key": c1.clientKey,
	} {
		if block, _ := pem.Decode(pemBytes); block == nil {
			t.Errorf("%s: no PEM block", name)
		}
	}
	// Serials must be random per certificate, not constants 1/2/3.
	parseSerial := func(pemBytes []byte) *big.Int {
		block, _ := pem.Decode(pemBytes)
		if block == nil {
			return nil
		}
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil
		}
		return c.SerialNumber
	}
	serials := []*big.Int{parseSerial(c1.caCert), parseSerial(c1.serverCert), parseSerial(c1.clientCert)}
	for _, s := range serials {
		if s == nil {
			t.Fatal("could not parse serial")
		}
		if s.Int64() >= 1 && s.Int64() <= 3 {
			t.Errorf("serial looks like the old constant: %d", s.Int64())
		}
	}
	if serials[0].Cmp(serials[1]) == 0 || serials[1].Cmp(serials[2]) == 0 {
		t.Error("serials must be unique")
	}
}

func TestAllCertsPresentRequiresFullSet(t *testing.T) {
	dir := t.TempDir()
	if allCertsPresent(dir) {
		t.Fatal("empty dir must not count as certs present")
	}
	c, err := generateCerts(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeCerts(dir, c); err != nil {
		t.Fatal(err)
	}
	if !allCertsPresent(dir) {
		t.Error("full set must count as present")
	}
	// Remove one file -> partial set must not count (old code checked only
	// ca.crt and later died in serve reading server.crt).
	os.Remove(filepath.Join(dir, "certs", "server.crt"))
	if allCertsPresent(dir) {
		t.Error("partial set must not count as present")
	}
}

func TestNormalizeSANDNS(t *testing.T) {
	for _, tc := range []struct {
		in, want string
		ok       bool
	}{
		{"node1.example.com", "node1.example.com", true},
		{" Node1 ", "node1", true},
		{"*.apps.example.com", "*.apps.example.com", true},
		{"root@203.0.113.10", "", false},
		{"https://example.com", "", false},
		{"", "", false},
		{"a..b", "", false},
	} {
		got, err := NormalizeSANDNS(tc.in)
		if (err == nil) != tc.ok || got != tc.want {
			t.Errorf("NormalizeSANDNS(%q) = %q, %v; want %q ok=%v", tc.in, got, err, tc.want, tc.ok)
		}
	}
}

// A persisted invalid name (from an install before validation existed) is
// dropped without touching the other names.
func TestInvalidPersistedSANIsDropped(t *testing.T) {
	got := validSANDNS([]string{"a.example", "root@203.0.113.10"})
	if len(got) != 1 || got[0] != "a.example" {
		t.Fatalf("validSANDNS = %v, want [a.example]", got)
	}
}

// --- firewall reload prerequisite ---

type fakeCmd struct {
	out string
	err error
}

type fakeCall struct {
	name string
	args []string
}

func newFakeRunner(t *testing.T, calls *[]fakeCall, responses map[string]fakeCmd) commandRunner {
	t.Helper()
	return func(name string, args ...string) ([]byte, error) {
		*calls = append(*calls, fakeCall{name: name, args: args})
		key := strings.Join(append([]string{name}, args...), " ")
		r, ok := responses[key]
		if !ok {
			t.Fatalf("unexpected command: %s", key)
		}
		return []byte(r.out), r.err
	}
}

func TestConfigureFirewallReload(t *testing.T) {
	const (
		firewalld = "systemctl is-active --quiet firewalld.service"
		listUnits = "systemctl list-unit-files --no-legend netavark-firewalld-reload.service"
		enable    = "systemctl enable --now netavark-firewalld-reload.service"
	)
	notActive := fakeCmd{out: "inactive\n", err: fmt.Errorf("exit status 3")}

	t.Run("firewalld not active", func(t *testing.T) {
		var calls []fakeCall
		var out bytes.Buffer
		run := newFakeRunner(t, &calls, map[string]fakeCmd{firewalld: notActive})
		configureFirewallReload(run, &out)
		if out.Len() != 0 {
			t.Errorf("output = %q, want nothing", out.String())
		}
		if len(calls) != 1 {
			t.Errorf("calls = %v, want only the firewalld probe", calls)
		}
	})

	t.Run("firewalld unavailable", func(t *testing.T) {
		var calls []fakeCall
		var out bytes.Buffer
		run := newFakeRunner(t, &calls, map[string]fakeCmd{
			firewalld: {err: fmt.Errorf("exec: systemctl: not found")},
		})
		configureFirewallReload(run, &out)
		if out.Len() != 0 {
			t.Errorf("output = %q, want nothing", out.String())
		}
	})

	t.Run("unit not installed", func(t *testing.T) {
		var calls []fakeCall
		var out bytes.Buffer
		run := newFakeRunner(t, &calls, map[string]fakeCmd{
			firewalld: {out: "active\n"},
			listUnits: {},
		})
		configureFirewallReload(run, &out)
		got := out.String()
		for _, want := range []string{
			"Warning: firewalld is active but netavark-firewalld-reload.service is not installed.",
			"firewall-cmd --reload",
			"podman network reload --all",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("output %q should contain %q", got, want)
			}
		}
		for _, c := range calls {
			if strings.Join(append([]string{c.name}, c.args...), " ") == enable {
				t.Error("must not try to enable a unit that is not installed")
			}
		}
	})

	t.Run("enables the service", func(t *testing.T) {
		var calls []fakeCall
		var out bytes.Buffer
		run := newFakeRunner(t, &calls, map[string]fakeCmd{
			firewalld: {out: "active\n"},
			listUnits: {out: "netavark-firewalld-reload.service enabled\n"},
			enable:    {},
		})
		configureFirewallReload(run, &out)
		want := "Enabled netavark-firewalld-reload.service (pod networking survives firewall-cmd --reload).\n"
		if out.String() != want {
			t.Errorf("output = %q, want %q", out.String(), want)
		}
		if len(calls) != 3 {
			t.Errorf("calls = %v, want probe, list and enable", calls)
		}
	})

	t.Run("enable failure is a warning", func(t *testing.T) {
		var calls []fakeCall
		var out bytes.Buffer
		run := newFakeRunner(t, &calls, map[string]fakeCmd{
			firewalld: {out: "active\n"},
			listUnits: {out: "netavark-firewalld-reload.service disabled\n"},
			enable:    {err: fmt.Errorf("unit is masked")},
		})
		configureFirewallReload(run, &out)
		got := out.String()
		for _, want := range []string{
			"Warning: could not enable netavark-firewalld-reload.service",
			"unit is masked",
			"Run it by hand: sudo systemctl enable --now netavark-firewalld-reload.service",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("output %q should contain %q", got, want)
			}
		}
	})

	t.Run("repeated install is harmless", func(t *testing.T) {
		var calls []fakeCall
		var out bytes.Buffer
		run := newFakeRunner(t, &calls, map[string]fakeCmd{
			firewalld: {out: "active\n"},
			listUnits: {out: "netavark-firewalld-reload.service enabled\n"},
			enable:    {},
		})
		configureFirewallReload(run, &out)
		configureFirewallReload(run, &out)
		if strings.Count(out.String(), "Enabled netavark-firewalld-reload.service") != 2 {
			t.Errorf("output = %q, want two success lines", out.String())
		}
		if len(calls) != 6 {
			t.Errorf("calls = %v, want two full runs", calls)
		}
	})

	t.Run("list output for another unit means not installed", func(t *testing.T) {
		var calls []fakeCall
		var out bytes.Buffer
		run := newFakeRunner(t, &calls, map[string]fakeCmd{
			firewalld: {out: "active\n"},
			listUnits: {out: "other.service enabled\n"},
		})
		configureFirewallReload(run, &out)
		if !strings.Contains(out.String(), "is not installed") {
			t.Errorf("output = %q, want a missing-unit warning", out.String())
		}
	})
}

// --- generated systemd service unit ---

func TestServiceUnitPreservesRuntimeDirectory(t *testing.T) {
	cases := []struct {
		name    string
		rootful bool
	}{
		{"rootful", true},
		{"rootless", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/run/user/1000/bus")
			t.Setenv("XDG_RUNTIME_DIR", "/run/user/1000")
			unit, err := renderServiceUnit(InstallConfig{Rootful: tc.rootful, Home: "/home/tester"}, "/usr/local/bin/q8s")
			if err != nil {
				t.Fatalf("renderServiceUnit: %v", err)
			}
			if !strings.Contains(unit, "RuntimeDirectory=q8s\n") {
				t.Fatalf("unit has no RuntimeDirectory=q8s:\n%s", unit)
			}
			if !strings.Contains(unit, "RuntimeDirectoryPreserve=yes\n") {
				t.Fatalf("unit has no RuntimeDirectoryPreserve=yes:\n%s", unit)
			}
			// Rootful waits for the network, as the kubelet does; a rootless
			// user manager has no network-online.target.
			hasNet := strings.Contains(unit, "Wants=network-online.target\nAfter=network-online.target\n")
			if hasNet != tc.rootful {
				t.Fatalf("network-online ordering present=%v for rootful=%v:\n%s", hasNet, tc.rootful, unit)
			}
		})
	}
}

// TestSocketUnitHasHookStreamAndRewritesOnUpgrade pins the activated stream
// layout: the API TCP port keeps its list position, the Unix API socket and
// the hook socket carry stable names, and an existing old q8s.socket is
// replaced rather than kept.
func TestSocketUnitHasHookStreamAndRewritesOnUpgrade(t *testing.T) {
	home := t.TempDir()
	systemdDir := filepath.Join(home, ".config", "systemd", "user")
	if err := os.MkdirAll(systemdDir, 0755); err != nil {
		t.Fatal(err)
	}
	unitPath := filepath.Join(systemdDir, "q8s.socket")
	if err := os.WriteFile(unitPath, []byte("[Socket]\nListenStream=6443\nListenStream=%t/q8s/api.sock\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := installSystemdUnits(InstallConfig{Home: home, Port: 6443}); err != nil {
		t.Fatalf("installSystemdUnits: %v", err)
	}
	data, err := os.ReadFile(unitPath)
	if err != nil {
		t.Fatal(err)
	}
	unit := string(data)
	for _, want := range []string{"ListenStream=6443\n", "ListenStream=%t/q8s/api.sock\n", "Wants=q8s-hook.socket\n"} {
		if !strings.Contains(unit, want) {
			t.Errorf("q8s.socket is missing %q:\n%s", want, unit)
		}
	}
	if strings.Contains(unit, "FileDescriptorName=") || strings.Contains(unit, "q8s/hook.sock") {
		t.Errorf("q8s.socket must not name its streams or carry the hook socket:\n%s", unit)
	}
	hook, err := os.ReadFile(filepath.Join(systemdDir, "q8s-hook.socket"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ListenStream=%t/q8s/hook.sock\n", "FileDescriptorName=hook\n", "SocketMode=0600\n", "Service=q8s-api.service\n", "BindsTo=q8s.socket\n", "After=q8s.socket\n"} {
		if !strings.Contains(string(hook), want) {
			t.Errorf("q8s-hook.socket is missing %q:\n%s", want, hook)
		}
	}
	svc, err := os.ReadFile(filepath.Join(systemdDir, "q8s-api.service"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(svc), "Sockets=q8s.socket q8s-hook.socket\n") {
		t.Errorf("q8s-api.service does not take both sockets:\n%s", svc)
	}
}

func TestPersistentConfigHostGatewayIP(t *testing.T) {
	dir := t.TempDir()
	want := PersistentConfig{Name: "demo", Port: 6443, HostGatewayIP: "169.254.1.2"}
	if err := SaveConfig(dir, want); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	got, err := LoadConfig(dir)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if got.HostGatewayIP != want.HostGatewayIP {
		t.Errorf("hostGatewayIP = %q, want %q", got.HostGatewayIP, want.HostGatewayIP)
	}
	if err := ValidateHostGatewayIP("169.254.1.2"); err != nil {
		t.Errorf("ValidateHostGatewayIP rejected a valid IPv4 address: %v", err)
	}
	for _, invalid := range []string{"", "not-an-ip", "fd00::1"} {
		if err := ValidateHostGatewayIP(invalid); err == nil {
			t.Errorf("ValidateHostGatewayIP(%q) accepted an invalid value", invalid)
		}
	}
}

func TestPersistentConfigServiceCIDRRoundTrip(t *testing.T) {
	dir := t.TempDir()
	want := PersistentConfig{Name: "demo", Port: 6443, ServiceCIDR: "192.0.2.0/24"}
	if err := SaveConfig(dir, want); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	got, err := LoadConfig(dir)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if got.ServiceCIDR != want.ServiceCIDR {
		t.Errorf("serviceCIDR = %q, want %q", got.ServiceCIDR, want.ServiceCIDR)
	}

	// A config.json written before serviceCIDR existed loads without one, so
	// the caller falls back to the default.
	if err := os.WriteFile(ConfigPath(dir), []byte(`{"name":"demo","port":6443}`), 0600); err != nil {
		t.Fatal(err)
	}
	got, err = LoadConfig(dir)
	if err != nil {
		t.Fatalf("LoadConfig legacy: %v", err)
	}
	if got.ServiceCIDR != "" {
		t.Errorf("legacy serviceCIDR = %q, want empty", got.ServiceCIDR)
	}
}

func TestWorkloadUnitsToRestart(t *testing.T) {
	out := "demo_web-0.service\n<no value>\n\ndemo_db-0-pod.service\ndemo_web-0.service\nnot-a-unit\ndemo_db-0_app.service\n"
	got := workloadUnitsToRestart(out)
	want := []string{"demo_db-0-pod.service", "demo_db-0_app.service", "demo_web-0.service"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("workloadUnitsToRestart = %v, want %v", got, want)
	}
}
