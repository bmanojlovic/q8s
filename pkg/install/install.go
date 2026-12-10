package install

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
	"io"
	"math/big"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
	"q8s/internal/quadlet"
	"q8s/internal/servicecidr"
)

// InstallConfig holds the configuration for installation.
type InstallConfig struct {
	Rootful bool
	Home    string
	// Name is the kubeconfig cluster/context name. Defaults to the hostname.
	Name string
	// Port is the TCP port the API server listens on. Defaults to 6443.
	Port int
	// ServerURL is the server address for kubeconfig. Defaults to https://localhost:{port}.
	ServerURL string
	// ExtraSANIPs are additional IP addresses to include in the server certificate SAN.
	ExtraSANIPs []net.IP
	// ExtraSANDNS are additional DNS names to include in the server certificate SAN.
	ExtraSANDNS []string
	// ServiceCIDR is the IPv4 range ClusterIPs are allocated from. Empty keeps
	// the existing value, or the default.
	ServiceCIDR string
	// HostGatewayIP is the address podman maps to the host in the rootless
	// network namespace. Empty keeps the existing value, or the default.
	HostGatewayIP string
	// Devices maps Kubernetes extended resource names to host device paths.
	// These are advertised in the node's capacity and allocatable status and
	// added to a container that requests one. A nil map keeps the existing
	// value.
	Devices map[string]string
	// PodSecurity sets the cluster-wide Pod Security Admission defaults. A
	// zero value keeps the existing configuration (or the built-in baseline
	// defaults).
	PodSecurity PodSecurityConfig
	// RotateCA replaces the CA, the server key pair and the admin client key
	// pair. Every issued kubeconfig becomes invalid.
	RotateCA bool
	// ReissueServerCert forces a new server certificate from the existing CA
	// even when its SANs and expiry would not require one.
	ReissueServerCert bool
}

// PersistentConfig is the install-time configuration persisted to config.json.
// It survives certificate re-issue and CA rotation and is the source of truth
// for port, server URL, and certificate SANs.
type PersistentConfig struct {
	Name          string   `json:"name"`
	Port          int      `json:"port"`
	ServerURL     string   `json:"serverURL"`
	ExtraSANIPs   []string `json:"extraSANIPs,omitempty"`
	ExtraSANDNS   []string `json:"extraSANDNS,omitempty"`
	ServiceCIDR   string   `json:"serviceCIDR,omitempty"`
	HostGatewayIP string   `json:"hostGatewayIP,omitempty"`
	// Devices maps extended resource names to host device paths, for example
	// {"example.com/ttyUSB0": "/dev/ttyUSB0"}.
	Devices map[string]string `json:"devices,omitempty"`
	// PodSecurity sets the Pod Security Admission defaults a namespace
	// without pod-security.kubernetes.io labels uses.
	PodSecurity PodSecurityConfig `json:"podSecurity,omitempty"`
}

// ConfigPath returns the path to config.json for the given dataDir.
func ConfigPath(dataDir string) string {
	return filepath.Join(dataDir, "config.json")
}

// LoadConfig reads the persistent config from dataDir/config.json.
// Returns a zero-value config (not an error) if the file doesn't exist.
func LoadConfig(dataDir string) (PersistentConfig, error) {
	data, err := os.ReadFile(ConfigPath(dataDir))
	if err != nil {
		if os.IsNotExist(err) {
			return PersistentConfig{}, nil
		}
		return PersistentConfig{}, err
	}
	var cfg PersistentConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return PersistentConfig{}, fmt.Errorf("parse config.json: %w", err)
	}
	if err := ValidateDevices(cfg.Devices); err != nil {
		return PersistentConfig{}, fmt.Errorf("invalid devices in %s: %w", ConfigPath(dataDir), err)
	}
	// The section is kept as written so a re-install can tell an explicitly
	// configured level from the default. PodSecurityConfig.Normalized and
	// PodSecurityConfig.PodSecurityPolicy apply the defaults, and the server
	// normalizes the value it receives.
	if err := ValidatePodSecurity(cfg.PodSecurity.Normalized()); err != nil {
		return PersistentConfig{}, fmt.Errorf("invalid podSecurity in %s: %w", ConfigPath(dataDir), err)
	}
	return cfg, nil
}

// ValidateDevices checks the devices configuration: every key must be a valid
// Kubernetes extended resource name and every value an absolute, clean path
// below /dev/ that is safe to write into a quadlet AddDevice= line.
func ValidateDevices(devices map[string]string) error {
	return quadlet.ValidateDevices(devices)
}

// ValidateDeviceName checks one extended resource name from the devices
// configuration.
func ValidateDeviceName(name string) error {
	return quadlet.ValidateDeviceName(name)
}

// ValidateDevicePath checks one host device path from the devices
// configuration.
func ValidateDevicePath(path string) error {
	return quadlet.ValidateDevicePath(path)
}

// SaveConfig writes the persistent config to dataDir/config.json.
func SaveConfig(dataDir string, cfg PersistentConfig) error {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(ConfigPath(dataDir), data, 0600)
}

// DefaultPort is the standard q8s API port (matches kube-apiserver's default).
const DefaultPort = 6443

// DefaultHostGatewayIP is the address podman maps to the host for rootless
// containers (host.containers.internal). It is where a Service endpoint on a
// hostNetwork pod is reachable from the rootless network namespace.
const DefaultHostGatewayIP = "169.254.1.2"

// ValidateHostGatewayIP checks that value is an IPv4 address.
func ValidateHostGatewayIP(value string) error {
	ip := net.ParseIP(value)
	if ip == nil || ip.To4() == nil {
		return fmt.Errorf("host gateway IP %q is not a valid IPv4 address", value)
	}
	return nil
}

// binInstallPath returns the canonical install location for the binary.
func binInstallPath(rootful bool, home string) string {
	if rootful {
		return "/usr/local/bin/q8s"
	}
	if home == "" {
		home = os.Getenv("HOME")
	}
	return filepath.Join(home, ".local", "bin", "q8s")
}

// installBinary copies the running executable to dst.
func installBinary(dst string) error {
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("cannot locate current binary: %w", err)
	}

	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	src, err := os.Open(self)
	if err != nil {
		return err
	}
	defer src.Close()

	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, src); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

// certRenewWindow is how close to expiry a certificate must be before
// `q8s install` re-issues it.
const certRenewWindow = 30 * 24 * time.Hour

// certValidity is the lifetime of a leaf certificate q8s issues. A re-issued
// certificate is shorter when the CA expires sooner.
const certValidity = 365 * 24 * time.Hour

// HostContainersInternal is the DNS name podman gives the host inside its
// networks. The server certificate always carries it, so clients that connect
// to https://host.containers.internal:<port> can verify the server even when
// they ignore a kubeconfig tls-server-name.
const HostContainersInternal = "host.containers.internal"

// certInstallOptions are the certificate-relevant inputs of an install.
type certInstallOptions struct {
	Rootful           bool
	RotateCA          bool
	ReissueServerCert bool
	HostGatewayIP     string
	ExtraSANIPs       []net.IP
	ExtraSANDNS       []string
}

// requiredServerSANs returns the SANs the server certificate must always
// contain: the configured extras plus the computed defaults. The defaults are
// not persisted in config.json.
func requiredServerSANs(rootful bool, hostGatewayIP string, extraIPs []net.IP, extraDNS []string) ([]net.IP, []string) {
	ips := appendIPs(nil, extraIPs)
	dns := appendStrings(nil, extraDNS)
	dns = appendStrings(dns, []string{HostContainersInternal})
	if !rootful {
		if ip := net.ParseIP(hostGatewayIP); ip != nil {
			ips = appendIPs(ips, []net.IP{ip})
		}
	}
	return ips, dns
}

// serverSANs returns the complete SAN set for a newly issued server
// certificate: the required set plus the local addresses and names.
func serverSANs(rootful bool, hostGatewayIP string, extraIPs []net.IP, extraDNS []string) ([]net.IP, []string) {
	requiredIPs, requiredDNS := requiredServerSANs(rootful, hostGatewayIP, extraIPs, extraDNS)
	return appendIPs(localIPs(), requiredIPs), appendStrings(localDNSNames(), requiredDNS)
}

// ensureCerts makes dataDir/certs contain a usable certificate set. Routine
// runs re-issue only the certificates that need it and keep ca.crt, ca.key and
// every private key. Only --rotate-ca (or an unusable CA) creates a new CA.
// The boolean result reports whether an existing certificate was replaced, so
// the caller can restart the API server.
func ensureCerts(dataDir string, opts certInstallOptions) (bool, error) {
	certDir := filepath.Join(dataDir, "certs")
	allIPs, allDNS := serverSANs(opts.Rootful, opts.HostGatewayIP, opts.ExtraSANIPs, opts.ExtraSANDNS)

	fresh := !anyCertsPresent(dataDir)
	if opts.RotateCA {
		c, err := generateCerts(allIPs, allDNS)
		if err != nil {
			return false, fmt.Errorf("failed to generate certs: %w", err)
		}
		if err := writeCerts(dataDir, c); err != nil {
			return false, fmt.Errorf("failed to write certs: %w", err)
		}
		if err := SaveRevokedCertificates(RevokedPath(dataDir), RevokedCertificates{}); err != nil {
			return false, fmt.Errorf("failed to reset %s: %w", RevokedPath(dataDir), err)
		}
		if fresh {
			fmt.Println("Generated TLS certificates.")
			return false, nil
		}
		fmt.Println("Rotated the q8s CA and generated new server and admin client keys and certificates.")
		printCARotationNotice()
		return true, nil
	}

	if fresh {
		c, err := generateCerts(allIPs, allDNS)
		if err != nil {
			return false, fmt.Errorf("failed to generate certs: %w", err)
		}
		if err := writeCerts(dataDir, c); err != nil {
			return false, fmt.Errorf("failed to write certs: %w", err)
		}
		fmt.Println("Generated TLS certificates.")
		return false, nil
	}

	caCert, caKey, err := loadCA(certDir)
	if err != nil {
		return regenerateAllCerts(dataDir, allIPs, allDNS, err)
	}
	serverKey, err := loadPrivateKey(filepath.Join(certDir, "server.key"), "server key")
	if err != nil {
		return regenerateAllCerts(dataDir, allIPs, allDNS, err)
	}
	clientKey, err := loadPrivateKey(filepath.Join(certDir, "client.key"), "admin client key")
	if err != nil {
		return regenerateAllCerts(dataDir, allIPs, allDNS, err)
	}

	if remaining := time.Until(caCert.NotAfter); remaining < certRenewWindow {
		fmt.Printf("Warning: the q8s CA certificate expires in %s. Re-issued certificates cannot outlive it; run 'q8s install --rotate-ca' to replace the CA.\n", remaining.Round(time.Hour))
	}

	var serverReasons []string
	if opts.ReissueServerCert {
		serverReasons = append(serverReasons, "requested")
	}
	serverCert, err := loadCertificate(filepath.Join(certDir, "server.crt"), "server certificate")
	if err != nil {
		serverReasons = append(serverReasons, "certificate unreadable")
	} else {
		if remaining := time.Until(serverCert.NotAfter); remaining < certRenewWindow {
			serverReasons = append(serverReasons, fmt.Sprintf("expires in %s", remaining.Round(time.Hour)))
		}
		if !sameSANSet(serverCert, allIPs, allDNS) {
			serverReasons = append(serverReasons, "SANs changed")
		}
	}

	clientReissue := false
	clientCert, err := loadCertificate(filepath.Join(certDir, "client.crt"), "admin client certificate")
	if err != nil || time.Until(clientCert.NotAfter) < certRenewWindow {
		clientReissue = true
	}

	if len(serverReasons) == 0 && !clientReissue {
		fmt.Println("TLS certificates are valid, nothing to re-issue.")
		return false, nil
	}

	if len(serverReasons) > 0 {
		certPEM, err := issueServerCert(caCert, caKey, serverKey, allIPs, allDNS, certValidity)
		if err != nil {
			return false, fmt.Errorf("failed to re-issue server certificate: %w", err)
		}
		if err := writeCertFile(certDir, "server.crt", certPEM); err != nil {
			return false, fmt.Errorf("failed to write server certificate: %w", err)
		}
	}
	if clientReissue {
		certPEM, err := issueClientCert(caCert, caKey, clientKey, certValidity)
		if err != nil {
			return false, fmt.Errorf("failed to re-issue admin client certificate: %w", err)
		}
		if err := writeCertFile(certDir, "client.crt", certPEM); err != nil {
			return false, fmt.Errorf("failed to write admin client certificate: %w", err)
		}
	}

	switch {
	case len(serverReasons) > 0 && clientReissue:
		fmt.Printf("Re-issued server certificate (%s) and admin client certificate; CA unchanged.\n", strings.Join(serverReasons, ", "))
	case len(serverReasons) > 0:
		fmt.Printf("Re-issued server certificate (%s); CA and client kubeconfigs unchanged.\n", strings.Join(serverReasons, ", "))
	default:
		fmt.Println("Re-issued admin client certificate (expiring); CA and server certificate unchanged.")
	}
	return true, nil
}

// regenerateAllCerts falls back to a new CA when the existing one cannot be
// used. It is never reached on a healthy install.
func regenerateAllCerts(dataDir string, ips []net.IP, dns []string, reason error) (bool, error) {
	fmt.Printf("Warning: %v; generating a new CA and all certificates instead.\n", reason)
	c, err := generateCerts(ips, dns)
	if err != nil {
		return false, fmt.Errorf("failed to generate certs: %w", err)
	}
	if err := writeCerts(dataDir, c); err != nil {
		return false, fmt.Errorf("failed to write certs: %w", err)
	}
	printCARotationNotice()
	return true, nil
}

// printCARotationNotice explains what a new CA invalidates.
func printCARotationNotice() {
	fmt.Println("Every 'q8s kubeconfig --user' kubeconfig and every admin kubeconfig on other machines is now invalid and must be re-issued.")
	fmt.Println("Every running q8s workload is restarted after q8s-api, so no process keeps the old CA.")
}

// loadCA reads ca.crt and ca.key and checks that they belong together.
func loadCA(certDir string) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	caCert, err := loadCertificate(filepath.Join(certDir, "ca.crt"), "CA certificate")
	if err != nil {
		return nil, nil, err
	}
	caKey, err := loadPrivateKey(filepath.Join(certDir, "ca.key"), "CA key")
	if err != nil {
		return nil, nil, err
	}
	if !samePublicKey(caCert.PublicKey, &caKey.PublicKey) {
		return nil, nil, fmt.Errorf("CA key does not match ca.crt")
	}
	return caCert, caKey, nil
}

func loadCertificate(path, label string) (*x509.Certificate, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", label, err)
	}
	cert, err := parseCertificatePEM(data)
	if err != nil {
		return nil, fmt.Errorf("cannot parse %s: %w", label, err)
	}
	return cert, nil
}

func loadPrivateKey(path, label string) (*ecdsa.PrivateKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", label, err)
	}
	key, err := parsePrivateKeyPEM(data)
	if err != nil {
		return nil, fmt.Errorf("cannot parse %s: %w", label, err)
	}
	return key, nil
}

func parseCertificatePEM(data []byte) (*x509.Certificate, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, fmt.Errorf("no PEM block")
	}
	return x509.ParseCertificate(block.Bytes)
}

func parsePrivateKeyPEM(data []byte) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, fmt.Errorf("no PEM block")
	}
	return x509.ParseECPrivateKey(block.Bytes)
}

func samePublicKey(a, b interface{}) bool {
	aDER, err := x509.MarshalPKIXPublicKey(a)
	if err != nil {
		return false
	}
	bDER, err := x509.MarshalPKIXPublicKey(b)
	if err != nil {
		return false
	}
	return bytes.Equal(aDER, bDER)
}

// sameSANSet reports whether the certificate carries exactly the required
// SANs. An added, removed or changed SAN all mean the certificate no longer
// matches the install configuration. Local addresses and the hostname are
// part of the required set, so a changed host address also refreshes the
// certificate.
func sameSANSet(cert *x509.Certificate, ips []net.IP, dns []string) bool {
	if len(cert.IPAddresses) != len(ips) || len(cert.DNSNames) != len(dns) {
		return false
	}
	haveIP := make(map[string]bool, len(cert.IPAddresses))
	for _, ip := range cert.IPAddresses {
		haveIP[ip.String()] = true
	}
	for _, ip := range ips {
		if !haveIP[ip.String()] {
			return false
		}
	}
	haveDNS := make(map[string]bool, len(cert.DNSNames))
	for _, name := range cert.DNSNames {
		haveDNS[strings.ToLower(name)] = true
	}
	for _, name := range dns {
		if !haveDNS[strings.ToLower(name)] {
			return false
		}
	}
	return true
}

func writeCertFile(certDir, name string, data []byte) error {
	if err := os.MkdirAll(certDir, 0700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(certDir, name), data, 0600)
}

// allCertsPresent reports whether every file q8s needs is on disk. Checking
// only ca.crt would let a partial set (ca.crt present, server.crt missing
// after a failed write) count as "certs exist", skip re-issuing, and then
// die at `q8s serve` reading the missing file.
func allCertsPresent(dataDir string) bool {
	for _, name := range []string{"ca.crt", "ca.key", "server.crt", "server.key", "client.crt", "client.key"} {
		if _, err := os.Stat(filepath.Join(dataDir, "certs", name)); err != nil {
			return false
		}
	}
	return true
}

// anyCertsPresent distinguishes a fresh install (no files at all) from a
// partial certificate set that needs the full-generation fallback.
func anyCertsPresent(dataDir string) bool {
	for _, name := range []string{"ca.crt", "ca.key", "server.crt", "server.key", "client.crt", "client.key"} {
		if _, err := os.Stat(filepath.Join(dataDir, "certs", name)); err == nil {
			return true
		}
	}
	return false
}

// restartService restarts q8s-api and verifies the restart actually
// happened. A plain `systemctl restart` can report success without anything
// changing (e.g. on a socket-activated service whose process was started
// outside systemd), which would leave the server serving the old
// certificate silently. The MainPID check plus the stop/start fallback turn
// that failure mode into a loud warning instead.
func restartService(systemctlArgs []string) {
	mainPID := func() int {
		out, err := exec.Command("systemctl", append(systemctlArgs, "show", "q8s-api.service", "-p", "MainPID", "--value")...).Output()
		if err != nil {
			return -1
		}
		pid, _ := strconv.Atoi(strings.TrimSpace(string(out)))
		return pid
	}

	before := mainPID()
	if err := exec.Command("systemctl", append(systemctlArgs, "restart", "q8s-api.service")...).Run(); err != nil {
		fmt.Printf("Warning: systemctl restart q8s-api.service failed: %v — restart it manually to load the new certificates.\n", err)
		return
	}
	time.Sleep(500 * time.Millisecond)
	if after := mainPID(); after > 0 && after != before {
		fmt.Println("Restarted q8s-api.service to load new certificates.")
		return
	}
	// The restart didn't move the service (or it wasn't managed by systemd
	// at all) — try an explicit stop/start.
	exec.Command("systemctl", append(systemctlArgs, "stop", "q8s-api.service")...).Run()
	if err := exec.Command("systemctl", append(systemctlArgs, "start", "q8s-api.service")...).Run(); err != nil {
		fmt.Printf("Warning: starting q8s-api.service failed: %v — start it manually to load the new certificates.\n", err)
		return
	}
	time.Sleep(500 * time.Millisecond)
	if after := mainPID(); after > 0 && after != before {
		fmt.Println("Restarted q8s-api.service to load new certificates.")
		return
	}
	fmt.Println("Warning: could not verify q8s-api.service restarted — restart it manually to load the new certificates.")
}

// Install sets up q8s: generates TLS certs, creates directories, installs systemd units.
func Install(cfg InstallConfig) error {
	if cfg.Port == 0 {
		cfg.Port = DefaultPort
	}

	var dataDir string
	if cfg.Rootful {
		dataDir = "/etc/q8s"
	} else {
		home := cfg.Home
		if home == "" {
			home = os.Getenv("HOME")
		}
		if home == "" {
			return fmt.Errorf("HOME not set")
		}
		dataDir = filepath.Join(home, ".local", "share", "q8s")
	}

	// Create directories
	dirs := []string{
		filepath.Join(dataDir, "certs"),
		filepath.Join(dataDir, "quadlets"),
	}
	if !cfg.Rootful {
		home := cfg.Home
		if home == "" {
			home = os.Getenv("HOME")
		}
		dirs = append(dirs, filepath.Join(home, ".config", "systemd", "user"))
	} else {
		dirs = append(dirs, "/etc/systemd/system")
	}

	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("failed to create directory %s: %w", dir, err)
		}
	}

	// Load existing persistent config (preserves SANs across re-issue).
	existing, _ := LoadConfig(dataDir)
	// Older installs persisted --san-dns unvalidated. Drop invalid names from
	// the existing list itself, not only from the merge, so cleaning them up
	// does not keep a name that was never usable in config.json. A resulting
	// SAN change only re-issues the server certificate; the CA and the client
	// identity stay, so no kubeconfig is invalidated.
	existing.ExtraSANDNS = validSANDNS(existing.ExtraSANDNS)

	// Merge: new flags override, existing values fill gaps.
	pcfg := PersistentConfig{Port: cfg.Port}

	if cfg.Name != "" {
		pcfg.Name = cfg.Name
	} else if existing.Name != "" {
		pcfg.Name = existing.Name
	} else {
		hostname, _ := os.Hostname()
		pcfg.Name = hostname
		switch hostname {
		case "localhost", "ubuntu", "fedora", "debian", "archlinux", "opensuse", "rhel", "centos", "rocky", "alma":
			fmt.Printf("Warning: hostname %q is a distro default — consider q8s install --name <unique-name> to avoid kubeconfig collisions.\n", hostname)
		}
	}

	if cfg.ServerURL != "" {
		pcfg.ServerURL = normalizeServerURL(cfg.ServerURL, cfg.Port)
	} else if existing.ServerURL != "" {
		pcfg.ServerURL = existing.ServerURL
	} else {
		pcfg.ServerURL = fmt.Sprintf("https://localhost:%d", cfg.Port)
	}

	// The Service CIDR survives re-installs. A new value must be valid IPv4;
	// the overlap check runs at serve time, where the podman networks are
	// known.
	pcfg.ServiceCIDR = existing.ServiceCIDR
	if cfg.ServiceCIDR != "" {
		if _, err := servicecidr.Parse(cfg.ServiceCIDR); err != nil {
			return err
		}
		pcfg.ServiceCIDR = cfg.ServiceCIDR
	}
	if pcfg.ServiceCIDR == "" {
		pcfg.ServiceCIDR = servicecidr.Default
	}

	// The host gateway address survives re-installs too. It must be IPv4:
	// podman maps it into the rootless netns, and q8s only supports IPv4
	// ClusterIPs.
	pcfg.HostGatewayIP = existing.HostGatewayIP
	if cfg.HostGatewayIP != "" {
		if err := ValidateHostGatewayIP(cfg.HostGatewayIP); err != nil {
			return err
		}
		pcfg.HostGatewayIP = cfg.HostGatewayIP
	}
	if pcfg.HostGatewayIP == "" {
		pcfg.HostGatewayIP = DefaultHostGatewayIP
	}
	// The devices configuration is normally edited in config.json; keep it
	// across re-installs. A value passed in the InstallConfig replaces it.
	pcfg.Devices = existing.Devices
	if cfg.Devices != nil {
		pcfg.Devices = cfg.Devices
	}
	if err := ValidateDevices(pcfg.Devices); err != nil {
		return fmt.Errorf("invalid devices in %s: %w", ConfigPath(dataDir), err)
	}
	// The Pod Security defaults survive re-installs. A value passed in the
	// InstallConfig replaces the matching stored field; a level that stays
	// empty follows the enforce level (see PodSecurityConfig.Normalized).
	pcfg.PodSecurity = mergePodSecurity(existing.PodSecurity, cfg.PodSecurity)
	if err := ValidatePodSecurity(pcfg.PodSecurity); err != nil {
		return fmt.Errorf("invalid podSecurity in %s: %w", ConfigPath(dataDir), err)
	}

	// SANs: merge new flags with previously persisted ones.
	sanIPSet := make(map[string]bool)
	var sanIPs []net.IP
	addIP := func(ip net.IP) {
		s := ip.String()
		if !sanIPSet[s] {
			sanIPSet[s] = true
			sanIPs = append(sanIPs, ip)
			pcfg.ExtraSANIPs = append(pcfg.ExtraSANIPs, s)
		}
	}
	for _, ip := range cfg.ExtraSANIPs {
		addIP(ip)
	}
	for _, s := range existing.ExtraSANIPs {
		if ip := net.ParseIP(s); ip != nil {
			addIP(ip)
		}
	}

	sanDNSSet := make(map[string]bool)
	addDNS := func(name string) {
		// Both inputs are normalized before they get here: new ones just
		// below, persisted ones by validSANDNS.
		if !sanDNSSet[name] {
			sanDNSSet[name] = true
			pcfg.ExtraSANDNS = append(pcfg.ExtraSANDNS, name)
		}
	}
	for _, name := range cfg.ExtraSANDNS {
		n, err := NormalizeSANDNS(name)
		if err != nil {
			return fmt.Errorf("invalid certificate DNS name %q: %w", name, err)
		}
		addDNS(n)
	}
	for _, name := range existing.ExtraSANDNS {
		addDNS(name)
	}

	// Certificates: a routine install re-issues only what changed and keeps
	// the CA, so existing kubeconfigs stay valid. Only --rotate-ca creates a
	// new CA. Certs are written BEFORE config.json is persisted: a failed
	// cert write must not leave config.json recording settings the certs do
	// not have. config.json is not used to decide re-issuing: the SANs in
	// server.crt are authoritative, so the computed default SANs reach an
	// existing install on the next run.
	caBefore, _ := os.ReadFile(filepath.Join(dataDir, "certs", "ca.crt"))
	certsRegenerated, err := ensureCerts(dataDir, certInstallOptions{
		Rootful:           cfg.Rootful,
		RotateCA:          cfg.RotateCA,
		ReissueServerCert: cfg.ReissueServerCert,
		HostGatewayIP:     pcfg.HostGatewayIP,
		ExtraSANIPs:       sanIPs,
		ExtraSANDNS:       pcfg.ExtraSANDNS,
	})
	if err != nil {
		return err
	}

	// Persist config after certs succeeded (see above). A partial failure
	// past this point loses nothing that the next `q8s install` won't redo.
	if err := SaveConfig(dataDir, pcfg); err != nil {
		return fmt.Errorf("failed to write config.json: %w", err)
	}

	// Install binary to a well-known PATH location
	binPath := binInstallPath(cfg.Rootful, cfg.Home)
	if err := installBinary(binPath); err != nil {
		return fmt.Errorf("failed to install binary to %s: %w", binPath, err)
	}
	fmt.Printf("Binary installed to %s\n", binPath)

	// Install systemd units
	if err := installSystemdUnits(cfg); err != nil {
		return fmt.Errorf("failed to install systemd units: %w", err)
	}

	// Rootless units live in the user manager, which stops at last logout
	// unless lingering is enabled — that would take every workload down.
	if !cfg.Rootful {
		enableLinger()
	}

	// Rootful pod networks live in the host firewall; firewalld drops their
	// runtime rules on reload. Netavark's reload service re-adds them.
	if cfg.Rootful {
		ensureFirewallReload()
	}

	// Restart service if a certificate was replaced (so it picks up the new cert)
	if certsRegenerated {
		systemctlArgs := []string{"--user"}
		if cfg.Rootful {
			systemctlArgs = nil
		}
		restartService(systemctlArgs)
		// A new CA (--rotate-ca, or a fallback after unusable CA material on
		// an existing install) leaves every running workload holding the old
		// one. Restart them all: a leftover that cannot talk to the API
		// serves no purpose. q8s serve has rewritten the workload
		// kubeconfigs by now.
		if caAfter, _ := os.ReadFile(filepath.Join(dataDir, "certs", "ca.crt")); len(caBefore) > 0 && !bytes.Equal(caBefore, caAfter) {
			restartWorkloadUnits(systemctlArgs)
		}
	}

	// Print instructions
	fmt.Println("=== q8s installed successfully ===")
	fmt.Println()
	fmt.Printf("Data directory: %s\n", dataDir)
	fmt.Println()
	fmt.Println("To configure kubectl, run:")
	fmt.Printf("  kubectl config set-cluster %s --server=%s --certificate-authority=%s/certs/ca.crt --client-certificate=%s/certs/client.crt --client-key=%s/certs/client.key --embed-certs=true\n", pcfg.Name, pcfg.ServerURL, dataDir, dataDir, dataDir)
	fmt.Printf("  kubectl config set-credentials %s --embed-certs=true\n", pcfg.Name)
	fmt.Printf("  kubectl config set-context %s --cluster=%s --user=%s\n", pcfg.Name, pcfg.Name, pcfg.Name)
	fmt.Printf("  kubectl config use-context %s\n", pcfg.Name)
	fmt.Println()
	fmt.Println("Or import directly:")
	fmt.Printf("  %s kubeconfig | kubectl config merge --flatten -\n", binInstallPath(cfg.Rootful, cfg.Home))
	fmt.Println()
	fmt.Println("To start the API server via systemd:")
	if cfg.Rootful {
		fmt.Println("  sudo systemctl enable --now q8s.socket")
	} else {
		fmt.Println("  systemctl --user enable --now q8s.socket")
	}
	fmt.Println()
	fmt.Println("Or run directly:")
	fmt.Printf("  %s start\n", binInstallPath(cfg.Rootful, cfg.Home))

	return nil
}

type certs struct {
	caCert     []byte
	caKey      []byte
	serverCert []byte
	serverKey  []byte
	clientCert []byte
	clientKey  []byte
}

func generateCerts(extraIPs []net.IP, extraDNS []string) (certs, error) {
	return generateCertsValid(extraIPs, extraDNS, certValidity)
}

// generateCertsValid is generateCerts with an explicit validity (tests use
// near-expiry certificates to exercise the renewal window).
func generateCertsValid(extraIPs []net.IP, extraDNS []string, validity time.Duration) (certs, error) {
	var c certs
	// NotBefore backdated 5 minutes so a slightly-ahead server clock
	// doesn't reject the cert as "not yet valid" in the very first seconds.
	notBefore := time.Now().Add(-5 * time.Minute)
	notAfter := time.Now().Add(validity)

	// Generate CA
	caPriv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return c, fmt.Errorf("generate CA key: %w", err)
	}
	caTemplate := caCertTemplate(newCertSerial(), notBefore, notAfter)
	caCertDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caPriv.PublicKey, caPriv)
	if err != nil {
		return c, fmt.Errorf("create CA cert: %w", err)
	}

	// Generate server cert
	serverPriv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return c, fmt.Errorf("generate server key: %w", err)
	}
	// host.containers.internal is a default SAN for every server certificate,
	// even when a caller bypasses ensureCerts.
	serverDNS := appendStrings(localDNSNames(), extraDNS)
	serverDNS = appendStrings(serverDNS, []string{HostContainersInternal})
	serverTemplate := serverCertTemplate(newCertSerial(), notBefore, notAfter, appendIPs(localIPs(), extraIPs), serverDNS)
	serverCertDER, err := x509.CreateCertificate(rand.Reader, serverTemplate, caTemplate, &serverPriv.PublicKey, caPriv)
	if err != nil {
		return c, fmt.Errorf("create server cert: %w", err)
	}

	// Generate client cert
	clientPriv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return c, fmt.Errorf("generate client key: %w", err)
	}
	clientTemplate := clientCertTemplate(newCertSerial(), notBefore, notAfter)
	clientCertDER, err := x509.CreateCertificate(rand.Reader, clientTemplate, caTemplate, &clientPriv.PublicKey, caPriv)
	if err != nil {
		return c, fmt.Errorf("create client cert: %w", err)
	}

	c = certs{
		caCert:     toPEMBlock("CERTIFICATE", caCertDER),
		caKey:      marshalECDSA(caPriv),
		serverCert: toPEMBlock("CERTIFICATE", serverCertDER),
		serverKey:  marshalECDSA(serverPriv),
		clientCert: toPEMBlock("CERTIFICATE", clientCertDER),
		clientKey:  marshalECDSA(clientPriv),
	}
	return c, nil
}

// newCertSerial returns an unpredictable per-RFC 5280 serial. A failed
// keygen must fail the install (nil-deref panics otherwise).
func newCertSerial() *big.Int {
	limit := new(big.Int).Lsh(big.NewInt(1), 128)
	n, err := rand.Int(rand.Reader, limit)
	if err != nil {
		return big.NewInt(1)
	}
	return n
}

func caCertTemplate(serial *big.Int, notBefore, notAfter time.Time) *x509.Certificate {
	return &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			Organization: []string{"q8s"},
			CommonName:   "q8s CA",
		},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
}

func serverCertTemplate(serial *big.Int, notBefore, notAfter time.Time, ips []net.IP, dns []string) *x509.Certificate {
	return &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			Organization: []string{"q8s"},
			CommonName:   "q8s-server",
		},
		NotBefore:   notBefore,
		NotAfter:    notAfter,
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses: ips,
		DNSNames:    dns,
	}
}

func clientCertTemplate(serial *big.Int, notBefore, notAfter time.Time) *x509.Certificate {
	return &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			Organization: []string{"q8s-user"},
			CommonName:   "q8s-user",
		},
		NotBefore:   notBefore,
		NotAfter:    notAfter,
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
}

// issueServerCert signs a new server certificate for serverKey with caCert.
// The subject, key usage and EKU match generateCertsValid.
func issueServerCert(caCert *x509.Certificate, caKey, serverKey *ecdsa.PrivateKey, ips []net.IP, dns []string, validity time.Duration) ([]byte, error) {
	notBefore, notAfter, err := reissueWindow(caCert, validity)
	if err != nil {
		return nil, err
	}
	template := serverCertTemplate(newCertSerial(), notBefore, notAfter, ips, dns)
	der, err := x509.CreateCertificate(rand.Reader, template, caCert, &serverKey.PublicKey, caKey)
	if err != nil {
		return nil, fmt.Errorf("create server certificate: %w", err)
	}
	return toPEMBlock("CERTIFICATE", der), nil
}

// issueClientCert signs a new admin client certificate for clientKey with
// caCert. The subject, key usage and EKU match generateCertsValid.
func issueClientCert(caCert *x509.Certificate, caKey, clientKey *ecdsa.PrivateKey, validity time.Duration) ([]byte, error) {
	notBefore, notAfter, err := reissueWindow(caCert, validity)
	if err != nil {
		return nil, err
	}
	template := clientCertTemplate(newCertSerial(), notBefore, notAfter)
	der, err := x509.CreateCertificate(rand.Reader, template, caCert, &clientKey.PublicKey, caKey)
	if err != nil {
		return nil, fmt.Errorf("create client certificate: %w", err)
	}
	return toPEMBlock("CERTIFICATE", der), nil
}

// reissueWindow returns the validity of a re-issued certificate, capped at
// the CA's NotAfter.
func reissueWindow(caCert *x509.Certificate, validity time.Duration) (time.Time, time.Time, error) {
	notBefore := time.Now().Add(-5 * time.Minute)
	notAfter := time.Now().Add(validity)
	if notAfter.After(caCert.NotAfter) {
		notAfter = caCert.NotAfter
	}
	if !notAfter.After(notBefore) {
		return time.Time{}, time.Time{}, fmt.Errorf("CA certificate expired at %s; run 'q8s install --rotate-ca'", caCert.NotAfter.UTC().Format(time.RFC3339))
	}
	return notBefore, notAfter, nil
}

func toPEMBlock(typeStr string, derBytes []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: typeStr, Bytes: derBytes})
}

func marshalECDSA(priv *ecdsa.PrivateKey) []byte {
	b, _ := x509.MarshalECPrivateKey(priv)
	return pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: b})
}

func writeCerts(dataDir string, c certs) error {
	certDir := filepath.Join(dataDir, "certs")
	// 0700: this directory holds the CA and client private keys.
	if err := os.MkdirAll(certDir, 0700); err != nil {
		return err
	}

	files := map[string][]byte{
		"ca.crt":     c.caCert,
		"ca.key":     c.caKey,
		"server.crt": c.serverCert,
		"server.key": c.serverKey,
		"client.crt": c.clientCert,
		"client.key": c.clientKey,
	}

	for name, content := range files {
		if err := os.WriteFile(filepath.Join(certDir, name), content, 0600); err != nil {
			return err
		}
	}
	return nil
}

func installSystemdUnits(cfg InstallConfig) error {
	var systemdDir string
	var systemctlArgs []string

	if cfg.Rootful {
		systemdDir = "/etc/systemd/system"
	} else {
		home := cfg.Home
		if home == "" {
			home = os.Getenv("HOME")
		}
		if home == "" {
			return fmt.Errorf("HOME not set")
		}
		systemdDir = filepath.Join(home, ".config", "systemd", "user")
		systemctlArgs = []string{"--user"}
	}

	binaryPath := binInstallPath(cfg.Rootful, cfg.Home)

	// Generate q8s.socket
	// %t = $XDG_RUNTIME_DIR for user units, /run for system units
	port := cfg.Port
	if port == 0 {
		port = DefaultPort
	}
	// q8s.socket pulls in q8s-hook.socket, the unit hook socket
	// (docs/design-unit-hooks.md). It is its own unit because systemd gives
	// one FileDescriptorName= and one SocketMode= to all streams of a socket
	// unit, and the hook socket needs its own name and 0600. BindsTo= keeps
	// it down whenever q8s.socket is not up, so it never takes the hook path
	// from a q8s serve that runs outside systemd.
	socketUnit := fmt.Sprintf(`[Unit]
Description=q8s API Server Socket
Wants=q8s-hook.socket

[Socket]
ListenStream=%d
ListenStream=%%t/q8s/api.sock
Service=q8s-api.service
RemoveOnStop=yes

[Install]
WantedBy=sockets.target
`, port)
	hookSocketUnit := `[Unit]
Description=q8s unit hook socket
BindsTo=q8s.socket
After=q8s.socket

[Socket]
ListenStream=%t/q8s/hook.sock
FileDescriptorName=hook
SocketMode=0600
Service=q8s-api.service
RemoveOnStop=yes
`

	// Generate q8s-api.service
	serviceUnit, err := renderServiceUnit(cfg, binaryPath)
	if err != nil {
		return err
	}

	// Write unit files
	if err := os.WriteFile(filepath.Join(systemdDir, "q8s.socket"), []byte(socketUnit), 0644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(systemdDir, "q8s-hook.socket"), []byte(hookSocketUnit), 0644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(systemdDir, "q8s-api.service"), []byte(serviceUnit), 0644); err != nil {
		return err
	}

	// Reload systemd. A missing/unavailable systemd session (e.g. a CI
	// runner or a container with no user manager) must not fail the whole
	// install: the certs and unit files are already written by this point,
	// and `q8s serve` runs fine standalone without the units being loaded.
	// Warn like restartService does rather than aborting.
	cmd := exec.Command("systemctl", append(systemctlArgs, "daemon-reload")...)
	if err := cmd.Run(); err != nil {
		fmt.Printf("Warning: systemctl daemon-reload failed: %v — units written but not loaded (run it manually, or ignore if not using the socket unit).\n", err)
		return nil
	}

	fmt.Printf("Installed systemd units to %s\n", systemdDir)
	return nil
}

// renderServiceUnit renders q8s-api.service for cfg.
func renderServiceUnit(cfg InstallConfig, binaryPath string) (string, error) {
	// RuntimeDirectoryPreserve=yes keeps /run/q8s (rootless: $XDG_RUNTIME_DIR/q8s)
	// across a service restart. Pods that are already running bind-mount
	// ConfigMap and Secret directories under it; without preserve, systemd
	// deletes the tree on stop and the next start recreates it as new
	// directories, so those mounts keep pointing at the deleted ones and the
	// pods see empty volumes after a restart or upgrade. A reboot clears the
	// tmpfs anyway and containers start fresh, which is fine.
	// Rootful, the API server waits for network-online.target as the
	// kubelet does: the node InternalIP is read at start, and a boot that
	// starts q8s before the address is up would report 127.0.0.1 until the
	// next refresh. A rootless user manager has no such target.
	network := ""
	if cfg.Rootful {
		network = "Wants=network-online.target\nAfter=network-online.target\n"
	}
	serviceUnit := fmt.Sprintf(`[Unit]
Description=q8s API Server
Requires=q8s.socket
After=q8s.socket q8s-hook.socket
Wants=q8s-hook.socket
%s
[Service]
Sockets=q8s.socket q8s-hook.socket
Type=notify
ExecStart=%s serve
NotifyAccess=main
Restart=on-failure
RuntimeDirectory=q8s
RuntimeDirectoryPreserve=yes
`, network, binaryPath)

	if !cfg.Rootful {
		// Prefer the live address (already has unix:path= scheme); fall back to constructing it.
		busAddr := os.Getenv("DBUS_SESSION_BUS_ADDRESS")
		if busAddr == "" {
			busAddr = fmt.Sprintf("unix:path=%s/bus", os.Getenv("XDG_RUNTIME_DIR"))
		}
		line, err := quadlet.EnvLine("DBUS_SESSION_BUS_ADDRESS", busAddr)
		if err != nil {
			return "", err
		}
		serviceUnit += line
	}

	if cfg.Rootful {
		serviceUnit += "User=root\nGroup=root\n"
	}

	serviceUnit += `
[Install]
WantedBy=multi-user.target
`
	return serviceUnit, nil
}

// localIPs returns the IPs for the server certificate SAN:
// loopback (127.0.0.1, ::1) plus the default-route source IP.
func localIPs() []net.IP {
	ips := []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}
	// Get the default route source IP (equivalent to: ip route get 1 | awk '{print $7}')
	conn, err := net.Dial("udp4", "1.1.1.1:80")
	if err != nil {
		return ips
	}
	defer conn.Close()
	if addr, ok := conn.LocalAddr().(*net.UDPAddr); ok {
		ips = append(ips, addr.IP)
	}
	return ips
}

// localDNSNames returns DNS names for the server certificate SAN.
// Includes "localhost" plus the machine hostname.
func localDNSNames() []string {
	names := []string{"localhost"}
	if hostname, err := os.Hostname(); err == nil && hostname != "localhost" {
		names = append(names, hostname)
	}
	return names
}

func appendIPs(base, extra []net.IP) []net.IP {
	seen := make(map[string]bool, len(base))
	for _, ip := range base {
		seen[ip.String()] = true
	}
	for _, ip := range extra {
		if !seen[ip.String()] {
			base = append(base, ip)
		}
	}
	return base
}

func appendStrings(base, extra []string) []string {
	seen := make(map[string]bool, len(base))
	for _, s := range base {
		seen[s] = true
	}
	for _, s := range extra {
		if !seen[s] {
			base = append(base, s)
		}
	}
	return base
}

// normalizeServerURL ensures the server URL has an https:// scheme and a
// port. Parses with net/url rather than string surgery: any colon (a URL
// path, a query, an IPv6 literal) used to trip the "has a port" heuristic
// and produce https://myhost/path:6443.
func normalizeServerURL(raw string, port int) string {
	if !strings.HasPrefix(raw, "https://") && !strings.HasPrefix(raw, "http://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return raw // unparseable input: leave it untouched, kubeconfig shows it verbatim
	}
	if u.Port() == "" {
		u.Host = net.JoinHostPort(u.Hostname(), strconv.Itoa(port))
	}
	return u.String()
}

// --- Linger (rootless unattended operation) ---
//
// In rootless mode everything q8s manages — the API socket, the service,
// every quadlet container, every cron timer — is a systemd *user* unit.
// systemd kills the whole user instance (KillUserProcesses semantics vary,
// but the manager itself stops) when its last login session ends, unless
// lingering is enabled for that user. Without linger, logging out of the
// machine takes every workload down. Enabling it is therefore part of a
// correct rootless install, not an optional nicety.

// LingerEnabled reports whether lingering is enabled for the current user.
// Returns an error when loginctl is unavailable or the state can't be read
// (e.g. no systemd); callers treat that as "unknown" and say so.
func LingerEnabled() (bool, error) {
	uid := strconv.Itoa(os.Getuid())
	out, err := exec.Command("loginctl", "show-user", uid, "-p", "Linger", "--value").Output()
	if err != nil {
		return false, fmt.Errorf("loginctl show-user: %w", err)
	}
	return strings.TrimSpace(string(out)) == "yes", nil
}

// firewallReloadService restores netavark's runtime firewall rules when
// firewalld reloads. Distribution packages install it disabled.
const firewallReloadService = "netavark-firewalld-reload.service"

// commandRunner runs a command and returns its stdout. The output is available
// even when the command exits non-zero: systemctl is-active writes the unit
// state to stdout and exits 3 for an inactive unit, so the output is the real
// signal there.
type commandRunner func(name string, args ...string) ([]byte, error)

// unitFileListed reports whether `systemctl list-unit-files --no-legend`
// output contains a line for unit.
func unitFileListed(output []byte, unit string) bool {
	for _, line := range strings.Split(string(output), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && fields[0] == unit {
			return true
		}
	}
	return false
}

// configureFirewallReload makes pod networking survive `firewall-cmd --reload`
// on a rootful host with firewalld. A firewalld reload drops netavark's runtime
// bridge rules, so pods lose DNS and ingress until `podman network reload
// --all` is run; netavark-firewalld-reload.service listens for the D-Bus
// "Reloaded" signal and puts the rules back. Nothing here is fatal: without
// firewalld there is nothing to do, and a host without the unit still works
// until someone reloads the firewall.
func configureFirewallReload(run commandRunner, w io.Writer) {
	if _, err := run("systemctl", "is-active", "--quiet", "firewalld.service"); err != nil {
		return // firewalld not active (or not installed): no runtime rules to restore
	}

	units, _ := run("systemctl", "list-unit-files", "--no-legend", firewallReloadService)
	if !unitFileListed(units, firewallReloadService) {
		fmt.Fprintf(w, "Warning: firewalld is active but %s is not installed.\n", firewallReloadService)
		fmt.Fprintln(w, "Without it, firewall-cmd --reload cuts pod networking until podman network reload --all is run.")
		return
	}

	if _, err := run("systemctl", "enable", "--now", firewallReloadService); err != nil {
		fmt.Fprintf(w, "Warning: could not enable %s: %v\n", firewallReloadService, err)
		fmt.Fprintf(w, "Run it by hand: sudo systemctl enable --now %s\n", firewallReloadService)
		return
	}
	fmt.Fprintf(w, "Enabled %s (pod networking survives firewall-cmd --reload).\n", firewallReloadService)
}

// ensureFirewallReload wires configureFirewallReload to the real systemctl and
// stdout. It never returns an error: a missing prerequisite is a warning, not a
// failed install.
func ensureFirewallReload() {
	configureFirewallReload(func(name string, args ...string) ([]byte, error) {
		return exec.Command(name, args...).Output()
	}, os.Stdout)
}

// enableLinger turns on lingering for the current user so rootless q8s keeps
// running after logout. Modern systemd allows users to enable linger for
// themselves via polkit; when that is denied, print the exact sudo command
// instead of failing the install.
func enableLinger() {
	uid := strconv.Itoa(os.Getuid())
	if on, err := LingerEnabled(); err == nil && on {
		return // already enabled; idempotent
	}
	if err := exec.Command("loginctl", "enable-linger", uid).Run(); err != nil {
		fmt.Printf("Warning: could not enable lingering (loginctl enable-linger: %v).\n", err)
		fmt.Printf("Without lingering, logging out stops the rootless q8s server and all its containers.\n")
		fmt.Printf("Enable it manually: sudo loginctl enable-linger %s\n", uid)
		return
	}
	fmt.Println("Enabled lingering (user services keep running after logout).")
}

// NormalizeSANDNS lowercases a certificate DNS name and checks it is a valid
// DNS name (RFC 1123 subdomain, the same rule Kubernetes applies), optionally
// with a leading "*." wildcard label. Anything else, such as "root@1.2.3.4" or
// a URL, would end up as a meaningless DNS SAN in the server certificate.
func NormalizeSANDNS(name string) (string, error) {
	n := strings.ToLower(strings.TrimSpace(name))
	check := strings.TrimPrefix(n, "*.")
	if errs := validation.IsDNS1123Subdomain(check); len(errs) > 0 {
		return "", fmt.Errorf("not a DNS name: %s", strings.Join(errs, "; "))
	}
	return n, nil
}

// validSANDNS returns the valid, normalized names from a persisted SAN list,
// warning about each one it drops.
func validSANDNS(names []string) []string {
	var out []string
	for _, name := range names {
		n, err := NormalizeSANDNS(name)
		if err != nil {
			fmt.Fprintf(os.Stderr, "warning: dropping invalid certificate DNS name %q: %v\n", name, err)
			continue
		}
		out = append(out, n)
	}
	return out
}

// restartWorkloadUnits restarts the systemd unit of every running container
// q8s manages, found through the PODMAN_SYSTEMD_UNIT label podman puts on
// containers started from a unit (for a multi-container pod that is each
// member unit and, through the infra container, the -pod.service).
func restartWorkloadUnits(systemctlArgs []string) {
	out, err := exec.Command("podman", "ps", "--filter", "label=app.kubernetes.io/managed-by=q8s",
		"--format", "{{index .Labels \"PODMAN_SYSTEMD_UNIT\"}}").Output()
	if err != nil {
		fmt.Printf("Warning: listing q8s containers failed: %v; restart the workloads manually.\n", err)
		return
	}
	units := workloadUnitsToRestart(string(out))
	failed := 0
	for _, unit := range units {
		if err := exec.Command("systemctl", append(append([]string{}, systemctlArgs...), "restart", unit)...).Run(); err != nil {
			fmt.Printf("Warning: systemctl restart %s failed: %v\n", unit, err)
			failed++
		}
	}
	fmt.Printf("Restarted %d workload unit(s) for the new CA (%d failed).\n", len(units)-failed, failed)
}

// workloadUnitsToRestart turns the PODMAN_SYSTEMD_UNIT column of podman ps
// into a sorted, de-duplicated unit list. Containers without the label (not
// started by systemd) are skipped.
func workloadUnitsToRestart(out string) []string {
	seen := map[string]bool{}
	var units []string
	for _, line := range strings.Split(out, "\n") {
		unit := strings.TrimSpace(line)
		if unit == "" || unit == "<no value>" || !strings.HasSuffix(unit, ".service") || seen[unit] {
			continue
		}
		seen[unit] = true
		units = append(units, unit)
	}
	sort.Strings(units)
	return units
}
