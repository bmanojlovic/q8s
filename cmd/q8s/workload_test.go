package main

import (
	"bufio"
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	"q8s/internal/fsutil"
)

func TestWorkloadKubeconfigFor(t *testing.T) {
	ca := []byte("test-ca-pem")
	data, err := workloadKubeconfigFor(6443, ca, "localhost")
	if err != nil {
		t.Fatalf("workloadKubeconfigFor: %v", err)
	}
	var doc struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		Clusters   []struct {
			Name    string `json:"name"`
			Cluster struct {
				CertificateAuthorityData string `json:"certificate-authority-data"`
				Server                   string `json:"server"`
				TLSServerName            string `json:"tls-server-name"`
			} `json:"cluster"`
		} `json:"clusters"`
		Contexts []struct {
			Name    string `json:"name"`
			Context struct {
				Cluster string `json:"cluster"`
				User    string `json:"user"`
			} `json:"context"`
		} `json:"contexts"`
		CurrentContext string `json:"current-context"`
		Users          []struct {
			Name string `json:"name"`
			User struct {
				Exec struct {
					APIVersion      string   `json:"apiVersion"`
					Command         string   `json:"command"`
					Args            []string `json:"args"`
					InteractiveMode string   `json:"interactiveMode"`
				} `json:"exec"`
			} `json:"user"`
		} `json:"users"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatalf("parse generated kubeconfig: %v\n%s", err, data)
	}
	if doc.APIVersion != "v1" || doc.Kind != "Config" {
		t.Fatalf("kubeconfig envelope = %q %q", doc.APIVersion, doc.Kind)
	}
	if len(doc.Clusters) != 1 || len(doc.Contexts) != 1 || len(doc.Users) != 1 {
		t.Fatalf("kubeconfig sections = %d clusters, %d contexts, %d users", len(doc.Clusters), len(doc.Contexts), len(doc.Users))
	}
	cluster := doc.Clusters[0].Cluster
	if cluster.Server != "https://host.containers.internal:6443" {
		t.Errorf("server = %q", cluster.Server)
	}
	if cluster.TLSServerName != "localhost" {
		t.Errorf("tls-server-name = %q", cluster.TLSServerName)
	}
	if cluster.CertificateAuthorityData != base64.StdEncoding.EncodeToString(ca) {
		t.Errorf("certificate-authority-data = %q", cluster.CertificateAuthorityData)
	}
	if doc.CurrentContext != doc.Contexts[0].Name || doc.Contexts[0].Context.Cluster != doc.Clusters[0].Name {
		t.Errorf("context wiring = %+v current %q", doc.Contexts[0], doc.CurrentContext)
	}
	user := doc.Users[0]
	if user.Name != doc.Contexts[0].Context.User {
		t.Errorf("user name %q does not match context user %q", user.Name, doc.Contexts[0].Context.User)
	}
	exec := user.User.Exec
	if exec.APIVersion != "client.authentication.k8s.io/v1" {
		t.Errorf("exec.apiVersion = %q", exec.APIVersion)
	}
	if exec.Command != "/var/run/q8s/bin/q8s" {
		t.Errorf("exec.command = %q", exec.Command)
	}
	if len(exec.Args) != 1 || exec.Args[0] != "credential" {
		t.Errorf("exec.args = %v", exec.Args)
	}
	if exec.InteractiveMode != "Never" {
		t.Errorf("exec.interactiveMode = %q", exec.InteractiveMode)
	}
}

func TestWorkloadKubeconfigOmitsTLSServerNameWhenCertHasSAN(t *testing.T) {
	data, err := workloadKubeconfigFor(6443, []byte("test-ca-pem"), "")
	if err != nil {
		t.Fatalf("workloadKubeconfigFor: %v", err)
	}
	if bytes.Contains(data, []byte("tls-server-name")) {
		t.Fatalf("kubeconfig should omit tls-server-name:\n%s", data)
	}
}

// serverCertPEMWithDNS builds a self-signed certificate for the SAN test.
func serverCertPEMWithDNS(t *testing.T, dnsNames ...string) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "q8s-server"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     dnsNames,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestWorkloadTLSServerName(t *testing.T) {
	cases := []struct {
		name string
		pem  []byte
		want string
	}{
		{"certificate lacks host.containers.internal", serverCertPEMWithDNS(t, "localhost"), "localhost"},
		{"certificate has host.containers.internal", serverCertPEMWithDNS(t, "localhost", "host.containers.internal"), ""},
		{"unparseable certificate", []byte("not a certificate"), "localhost"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := workloadTLSServerName(tc.pem); got != tc.want {
				t.Errorf("workloadTLSServerName() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestWriteWorkloadFiles(t *testing.T) {
	dir := t.TempDir()
	ca := []byte("test-ca-pem")
	// The per-namespace kubeconfigs of namespaces that already have
	// ServiceAccount pods are refreshed on every start.
	if err := os.MkdirAll(filepath.Join(dir, "ns", "demo"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := writeWorkloadFiles(dir, filepath.Join(dir, "bin"), 6443, ca, "localhost"); err != nil {
		t.Fatalf("writeWorkloadFiles: %v", err)
	}
	binaryInfo, err := os.Stat(filepath.Join(dir, "bin", "q8s"))
	if err != nil {
		t.Fatalf("binary copy: %v", err)
	}
	if binaryInfo.Mode().Perm() != 0755 {
		t.Errorf("binary mode = %v, want 0755", binaryInfo.Mode().Perm())
	}
	// No pod mounts the namespace-less kubeconfig any more, so it is not
	// written at all.
	if _, err := os.Stat(filepath.Join(dir, "kubeconfig")); !os.IsNotExist(err) {
		t.Errorf("host-wide kubeconfig was written: %v", err)
	}
	kubeconfigPath := filepath.Join(dir, "ns", "demo", "kubeconfig")
	kubeconfigInfo, err := os.Stat(kubeconfigPath)
	if err != nil {
		t.Fatalf("per-namespace kubeconfig: %v", err)
	}
	if kubeconfigInfo.Mode().Perm() != 0644 {
		t.Errorf("kubeconfig mode = %v, want 0644", kubeconfigInfo.Mode().Perm())
	}
	data, err := os.ReadFile(kubeconfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte("tls-server-name: localhost")) || !bytes.Contains(data, []byte("command: /var/run/q8s/bin/q8s")) {
		t.Fatalf("generated kubeconfig is missing the workload stanza:\n%s", data)
	}
	if !bytes.Contains(data, []byte("namespace: demo")) {
		t.Fatalf("per-namespace kubeconfig has no context namespace:\n%s", data)
	}
}

func TestResolveWorkloadSocket(t *testing.T) {
	// A fake stat that reports exactly the listed paths as existing. No real
	// socket is needed to exercise the resolution order.
	exists := func(paths ...string) func(string) (os.FileInfo, error) {
		set := make(map[string]bool, len(paths))
		for _, p := range paths {
			set[p] = true
		}
		return func(path string) (os.FileInfo, error) {
			if set[path] {
				return nil, nil
			}
			return nil, os.ErrNotExist
		}
	}
	noEnv := func(string) string { return "" }

	tests := []struct {
		name string
		env  string
		stat func(string) (os.FileInfo, error)
		want string
	}{
		{
			name: "env override wins",
			env:  "/tmp/q8s-test.sock",
			stat: exists("/var/run/q8s/sock/sa.sock"),
			want: "/tmp/q8s-test.sock",
		},
		{
			name: "current location",
			stat: exists("/var/run/q8s/sock/sa.sock", "/var/run/q8s/workload/sock/sa.sock", "/var/run/q8s/workload/sa.sock"),
			want: "/var/run/q8s/sock/sa.sock",
		},
		{
			name: "pod that mounts the whole workload dir",
			stat: exists("/var/run/q8s/workload/sock/sa.sock", "/var/run/q8s/workload/sa.sock"),
			want: "/var/run/q8s/workload/sock/sa.sock",
		},
		{
			name: "pre-move location",
			stat: exists("/var/run/q8s/workload/sa.sock"),
			want: "/var/run/q8s/workload/sa.sock",
		},
		{
			name: "none exists falls back to the current path",
			stat: exists(),
			want: defaultWorkloadSocket,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			getenv := noEnv
			if tt.env != "" {
				getenv = func(key string) string {
					if key == "Q8S_WORKLOAD_SOCKET" {
						return tt.env
					}
					return ""
				}
			}
			if got := resolveWorkloadSocket(getenv, tt.stat); got != tt.want {
				t.Fatalf("resolveWorkloadSocket = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestResolveWorkloadSocketFindsTempFile exercises the stat half of the
// resolution with a real file, not a fake.
func TestResolveWorkloadSocketFindsTempFile(t *testing.T) {
	dir := t.TempDir()
	socketPath := filepath.Join(dir, "sa.sock")
	if err := os.WriteFile(socketPath, nil, 0600); err != nil {
		t.Fatal(err)
	}
	// Map the old whole-dir candidate onto the temp file and make the current
	// path unavailable, so the fallback has to use os.Stat for real.
	candidates := workloadSocketCandidates
	defer func() { workloadSocketCandidates = candidates }()
	workloadSocketCandidates = []string{
		filepath.Join(dir, "missing.sock"),
		socketPath,
	}
	if got := resolveWorkloadSocket(func(string) string { return "" }, os.Stat); got != socketPath {
		t.Fatalf("resolveWorkloadSocket = %q, want %q", got, socketPath)
	}
}

func TestWriteFileAtomicReplacesContent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file")
	if err := fsutil.WriteFileAtomic(path, []byte("old"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := fsutil.WriteFileAtomic(path, []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "new" {
		t.Fatalf("content = %q", data)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("mode = %v, want 0600", info.Mode().Perm())
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("temporary files were left behind: %v", entries)
	}
}

func TestRunCredentialReadsSocket(t *testing.T) {
	dir := t.TempDir()
	socketPath := filepath.Join(dir, "sa.sock")
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	const response = `{"apiVersion":"client.authentication.k8s.io/v1","kind":"ExecCredential","status":{"clientCertificateData":"cert","clientKeyData":"key","expirationTimestamp":"2030-01-01T00:00:00Z"}}`
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		if line, err := bufio.NewReader(conn).ReadString('\n'); err != nil || line != "GET /credential\n" {
			return
		}
		conn.Write([]byte(response + "\n"))
	}()

	t.Setenv("Q8S_WORKLOAD_SOCKET", socketPath)
	var stdout, stderr bytes.Buffer
	if err := runCredential(nil, &stdout, &stderr); err != nil {
		t.Fatalf("runCredential: %v (stderr %q)", err, stderr.String())
	}
	if stdout.String() != response+"\n" {
		t.Fatalf("stdout = %q", stdout.String())
	}
}

func TestRunCredentialReportsRefusal(t *testing.T) {
	dir := t.TempDir()
	socketPath := filepath.Join(dir, "sa.sock")
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		bufio.NewReader(conn).ReadString('\n')
		conn.Write([]byte("error: pod does not request a service account\n"))
	}()

	t.Setenv("Q8S_WORKLOAD_SOCKET", socketPath)
	var stdout, stderr bytes.Buffer
	err = runCredential(nil, &stdout, &stderr)
	if err == nil {
		t.Fatal("expected an error for a refused credential")
	}
	if stdout.Len() != 0 {
		t.Fatalf("refusal wrote to stdout: %q", stdout.String())
	}
	if !bytes.Contains([]byte(err.Error()), []byte("does not request a service account")) {
		t.Fatalf("error = %q", err)
	}
}
