package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/coreos/go-systemd/v22/daemon"
	"golang.org/x/sys/unix"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/pod-security-admission/api"
	"q8s/internal/cronruns"
	"q8s/internal/crstore"
	"q8s/internal/fsutil"
	"q8s/internal/hostcheck"
	"q8s/internal/names"
	"q8s/internal/podman"
	"q8s/internal/quadlet"
	"q8s/internal/server"
	"q8s/internal/servicecidr"
	"q8s/internal/store"
	"q8s/internal/svcnet"
	"q8s/internal/systemd"
	"q8s/pkg/install"
)

var version = "dev"

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	server.BuildVersion = version
	name := os.Args[1]
	switch name {
	case "-h", "--help", "help":
		printUsage()
		return
	case "-v", "--version", "version":
		fmt.Println(version)
		return
	}

	cmd, ok := commandFor(name)
	if !ok {
		fmt.Fprintf(os.Stderr, "unknown command: %s\n", name)
		printUsage()
		os.Exit(1)
	}
	if helpRequested(os.Args[2:]) {
		fmt.Print(cmd.usage)
		return
	}
	cmd.run()
}

// --- Path resolution ---

type dirs struct {
	dataDir    string
	quadletDir string
	configDir  string
	secretDir  string
	systemdDir string
}

func resolveDirs(rootful bool) dirs {
	if rootful {
		return dirs{
			dataDir:    "/etc/q8s",
			quadletDir: "/etc/containers/systemd",
			configDir:  "/run/q8s/configmaps",
			secretDir:  "/run/q8s/secrets",
			systemdDir: "/etc/systemd/system",
		}
	}
	home := os.Getenv("HOME")
	xdgConfig := os.Getenv("XDG_CONFIG_HOME")
	if xdgConfig == "" {
		xdgConfig = home + "/.config"
	}
	xdgRuntime := os.Getenv("XDG_RUNTIME_DIR")
	if xdgRuntime == "" {
		xdgRuntime = fmt.Sprintf("/run/user/%d", os.Getuid())
	}
	return dirs{
		dataDir:    home + "/.local/share/q8s",
		quadletDir: xdgConfig + "/containers/systemd",
		configDir:  xdgRuntime + "/q8s/configmaps",
		secretDir:  xdgRuntime + "/q8s/secrets",
		systemdDir: xdgConfig + "/systemd/user",
	}
}

func systemctlFlags(rootful bool) []string {
	if rootful {
		return nil
	}
	return []string{"--user"}
}

// resolvePort determines the q8s API port with the following precedence:
//  1. Q8S_PORT env var, if set — an explicit override for this invocation.
//  2. The port already baked into the installed q8s.socket unit, if any —
//     the systemd unit is the durable source of truth once installed, so
//     separate invocations (install, serve, status, kubeconfig) agree on the
//     port without needing Q8S_PORT set consistently in every shell.
//  3. install.DefaultPort (6443).
func resolvePort(d dirs) int {
	if v := os.Getenv("Q8S_PORT"); v != "" {
		if port, err := strconv.Atoi(v); err == nil && port > 0 {
			return port
		}
		fmt.Fprintf(os.Stderr, "warning: ignoring invalid Q8S_PORT %q\n", v)
	}
	if cfg, err := install.LoadConfig(d.dataDir); err == nil && cfg.Port > 0 {
		return cfg.Port
	}
	// Fallback: parse from socket unit (pre-config.json installs).
	if data, err := os.ReadFile(d.systemdDir + "/q8s.socket"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			v, ok := strings.CutPrefix(strings.TrimSpace(line), "ListenStream=")
			if !ok {
				continue
			}
			if port, err := strconv.Atoi(v); err == nil && port > 0 {
				return port
			}
		}
	}
	return install.DefaultPort
}

// --- Management commands ---

// errInstallHelp tells cmdInstall that --help was requested.
var errInstallHelp = errors.New("install help requested")

// parseInstallArgs parses the flags of `q8s install`. Resolution of the
// install mode (rootful/rootless), HOME and the default port is left to the
// caller.
func parseInstallArgs(args []string, port int) (install.InstallConfig, error) {
	cfg := install.InstallConfig{Port: port}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-h", "--help":
			return cfg, errInstallHelp
		case "--name":
			i++
			if i >= len(args) {
				return cfg, fmt.Errorf("--name requires a value")
			}
			cfg.Name = args[i]
		case "--san-ip":
			i++
			if i >= len(args) {
				return cfg, fmt.Errorf("--san-ip requires a value")
			}
			ip := net.ParseIP(args[i])
			if ip == nil {
				return cfg, fmt.Errorf("invalid IP: %s", args[i])
			}
			cfg.ExtraSANIPs = append(cfg.ExtraSANIPs, ip)
		case "--san-dns":
			i++
			if i >= len(args) {
				return cfg, fmt.Errorf("--san-dns requires a value")
			}
			n, err := install.NormalizeSANDNS(args[i])
			if err != nil {
				return cfg, fmt.Errorf("invalid --san-dns %q: %w", args[i], err)
			}
			cfg.ExtraSANDNS = append(cfg.ExtraSANDNS, n)
		case "--server":
			i++
			if i >= len(args) {
				return cfg, fmt.Errorf("--server requires a value")
			}
			cfg.ServerURL = args[i]
		case "--service-cidr":
			i++
			if i >= len(args) {
				return cfg, fmt.Errorf("--service-cidr requires a value")
			}
			if _, err := servicecidr.Parse(args[i]); err != nil {
				return cfg, fmt.Errorf("invalid --service-cidr %q: %w", args[i], err)
			}
			cfg.ServiceCIDR = args[i]
		case "--host-gateway-ip":
			i++
			if i >= len(args) {
				return cfg, fmt.Errorf("--host-gateway-ip requires a value")
			}
			if err := install.ValidateHostGatewayIP(args[i]); err != nil {
				return cfg, fmt.Errorf("invalid --host-gateway-ip %q: %w", args[i], err)
			}
			cfg.HostGatewayIP = args[i]
		case "--pod-security-default":
			i++
			if i >= len(args) {
				return cfg, fmt.Errorf("--pod-security-default requires a value")
			}
			if err := setPodSecurityDefault(&cfg, args[i]); err != nil {
				return cfg, err
			}
		case "--rotate-ca":
			cfg.RotateCA = true
		case "--reissue-server-cert":
			cfg.ReissueServerCert = true
		case "--regenerate-certs":
			return cfg, fmt.Errorf("--regenerate-certs has been removed: use --rotate-ca to replace the CA and all certificates, or run q8s install without it to re-issue the server certificate")
		default:
			if value, ok := strings.CutPrefix(args[i], "--pod-security-default="); ok {
				if err := setPodSecurityDefault(&cfg, value); err != nil {
					return cfg, err
				}
				continue
			}
			return cfg, fmt.Errorf("unknown flag: %s", args[i])
		}
	}
	return cfg, nil
}

// setPodSecurityDefault sets the enforce default of the Pod Security
// configuration. Warn and audit follow the enforce level unless config.json
// names them explicitly (see install.PodSecurityConfig.Normalized).
func setPodSecurityDefault(cfg *install.InstallConfig, value string) error {
	if _, err := api.ParseLevel(value); err != nil {
		return fmt.Errorf("invalid --pod-security-default %q: %w", value, err)
	}
	cfg.PodSecurity.Enforce = value
	return nil
}

func cmdInstall() {
	rootful := os.Getuid() == 0
	d := resolveDirs(rootful)

	cfg, err := parseInstallArgs(os.Args[2:], resolvePort(d))
	if errors.Is(err, errInstallHelp) {
		fmt.Print(installUsage)
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	cfg.Rootful = rootful
	cfg.Home = os.Getenv("HOME")
	if err := install.Install(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "install failed: %v\n", err)
		os.Exit(1)
	}
}

func cmdStatus() {
	requireNoArguments(statusUsage, os.Args[2:])
	rootful := os.Getuid() == 0
	d := resolveDirs(rootful)
	flags := systemctlFlags(rootful)
	port := resolvePort(d)

	socketOut, _ := exec.Command("systemctl", append(flags, "is-active", "q8s.socket")...).Output()
	socketActive := string(socketOut) == "active\n"

	serviceOut, _ := exec.Command("systemctl", append(flags, "is-active", "q8s-api.service")...).Output()
	serviceActive := string(serviceOut) == "active\n"

	conn, dialErr := net.DialTimeout("tcp", fmt.Sprintf("localhost:%d", port), time.Second)
	if conn != nil {
		conn.Close()
	}
	listening := dialErr == nil

	if !rootful {
		if on, err := install.LingerEnabled(); err == nil && !on {
			fmt.Println("linger: disabled (workloads stop at logout — run: q8s install, or sudo loginctl enable-linger $USER)")
		} else if err != nil {
			fmt.Println("linger: unknown (loginctl unavailable)")
		}
	}

	if !socketActive {
		fmt.Println("q8s socket: inactive (run: q8s start)")
		os.Exit(1)
	}
	fmt.Println("q8s socket: active")
	if serviceActive {
		fmt.Println("q8s server: running")
	} else {
		fmt.Println("q8s server: idle (socket-activated, will start on first connection)")
	}
	if listening {
		fmt.Printf("q8s port %d: reachable\n", port)
	} else {
		fmt.Printf("q8s port %d: not reachable\n", port)
	}
}

func cmdDoctor() {
	rootful := os.Getuid() == 0
	d := resolveDirs(rootful)

	jsonOut := false
	for _, arg := range os.Args[2:] {
		switch arg {
		case "-h", "--help":
			printDoctorUsage(os.Stdout)
			return
		case "--json":
			jsonOut = true
		default:
			fmt.Fprintf(os.Stderr, "unknown flag: %s\n", arg)
			printDoctorUsage(os.Stderr)
			os.Exit(2)
		}
	}

	uid := os.Getuid()
	username := strconv.Itoa(uid)
	if u, err := user.Current(); err == nil && u.Username != "" {
		username = u.Username
	}

	kernel := ""
	var uts unix.Utsname
	if err := unix.Uname(&uts); err == nil {
		kernel = unix.ByteSliceToString(uts.Release[:])
	}

	report := hostcheck.Run(hostcheck.Env{
		Rootful:  rootful,
		UID:      uid,
		User:     username,
		Kernel:   kernel,
		ReadFile: os.ReadFile,
		ReadDir:  os.ReadDir,
		Command: func(name string, args ...string) ([]byte, error) {
			return exec.Command(name, args...).Output()
		},
		FSType:        realFSType,
		Writable:      func(path string) bool { return unix.Access(path, unix.W_OK) == nil },
		Access:        func(path string) bool { return unix.Access(path, unix.R_OK|unix.W_OK) == nil },
		DiskFree:      server.DiskFree,
		Linger:        install.LingerEnabled,
		NetworkSubnet: podman.NetworkSubnet,
		QuadletDryRun: quadletDryRunner(rootful),
		Now:           time.Now(),
		Dirs: hostcheck.Dirs{
			Data:    d.dataDir,
			Quadlet: d.quadletDir,
			Config:  d.configDir,
			Secret:  d.secretDir,
			Systemd: d.systemdDir,
			Traefik: d.dataDir + "/traefik",
		},
	})

	if jsonOut {
		data, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			fmt.Fprintf(os.Stderr, "failed to encode report: %v\n", err)
			os.Exit(2)
		}
		fmt.Println(string(data))
	} else {
		hostcheck.RenderText(os.Stdout, report)
	}
	os.Exit(hostcheck.ExitCode(report))
}

func printDoctorUsage(w io.Writer) {
	fmt.Fprint(w, doctorUsage)
}

// quadletDryRunner returns the QuadletDryRun hook for the doctor feature
// checks. It finds the generator podman installed and runs it in dry-run mode
// with QUADLET_UNIT_DIRS pointing at one temp dir, so it converts only the
// sample units and never writes a unit or talks to systemd. Rootless uses the
// user generator and its -user flag.
func quadletDryRunner(rootful bool) func(dir string) (string, error) {
	return func(dir string) (string, error) {
		candidates := []string{"/usr/libexec/podman/quadlet"}
		if rootful {
			candidates = append(candidates, "/usr/lib/systemd/system-generators/podman-system-generator")
		} else {
			candidates = append(candidates, "/usr/lib/systemd/user-generators/podman-user-generator")
		}

		for _, bin := range candidates {
			info, err := os.Stat(bin)
			if err != nil || !info.Mode().IsRegular() || info.Mode()&0111 == 0 {
				continue
			}
			args := []string{"-dryrun"}
			if !rootful {
				args = append(args, "-user")
			}
			cmd := exec.Command(bin, args...)
			cmd.Env = quadletDryRunEnv(dir)
			out, err := cmd.CombinedOutput()
			return string(out), err
		}
		return "", hostcheck.ErrQuadletNotFound
	}
}

// quadletDryRunEnv replaces any inherited QUADLET_UNIT_DIRS so the generator
// reads only dir. The rest of the environment is kept because podman's
// generator uses it for its usual rootful/rootless configuration lookup.
func quadletDryRunEnv(dir string) []string {
	env := make([]string, 0, len(os.Environ())+1)
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "QUADLET_UNIT_DIRS=") {
			continue
		}
		env = append(env, entry)
	}
	return append(env, "QUADLET_UNIT_DIRS="+dir)
}

// realFSType maps the Statfs magic to a filesystem name. Names, not magic
// numbers, are what the idmap check reasons about.
func realFSType(path string) (string, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return "", err
	}
	magic := uint32(st.Type)
	switch magic {
	case 0xEF53:
		return "ext4", nil
	case 0x58465342:
		return "xfs", nil
	case 0x9123683E:
		return "btrfs", nil
	case 0x01021994:
		return "tmpfs", nil
	case 0x794C7630:
		return "overlay", nil
	case 0x2FC12FC1:
		return "zfs", nil
	case 0x6969:
		return "nfs", nil
	default:
		return fmt.Sprintf("other:0x%x", magic), nil
	}
}

func cmdStart() {
	requireNoArguments(startUsage, os.Args[2:])
	rootful := os.Getuid() == 0
	args := append(systemctlFlags(rootful), "start", "q8s.socket")
	if out, err := exec.Command("systemctl", args...).CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "failed to start q8s.socket: %v\n%s", err, out)
		os.Exit(1)
	}
	fmt.Println("q8s.socket started")
}

func cmdStop() {
	requireNoArguments(stopUsage, os.Args[2:])
	rootful := os.Getuid() == 0
	flags := systemctlFlags(rootful)
	for _, unit := range []string{"q8s-api.service", "q8s.socket"} {
		args := append(flags, "stop", unit)
		if out, err := exec.Command("systemctl", args...).CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "failed to stop %s: %v\n%s", unit, err, out)
		}
	}
	fmt.Println("q8s stopped")
}

func cmdEnable() {
	requireNoArguments(enableUsage, os.Args[2:])
	rootful := os.Getuid() == 0
	args := append(systemctlFlags(rootful), "enable", "--now", "q8s.socket")
	if out, err := exec.Command("systemctl", args...).CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "failed to enable q8s.socket: %v\n%s", err, out)
		os.Exit(1)
	}
	fmt.Println("q8s.socket enabled and started")
}

func cmdDisable() {
	requireNoArguments(disableUsage, os.Args[2:])
	rootful := os.Getuid() == 0
	flags := systemctlFlags(rootful)
	for _, unit := range []string{"q8s-api.service", "q8s.socket"} {
		exec.Command("systemctl", append(flags, "stop", unit)...).Run()
	}
	args := append(flags, "disable", "q8s.socket")
	if out, err := exec.Command("systemctl", args...).CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "failed to disable q8s.socket: %v\n%s", err, out)
		os.Exit(1)
	}
	fmt.Println("q8s.socket disabled and stopped")
}

// --- Server ---

// runJournalStream starts journalctl for a follow request and returns its
// stdout plus the wait function that reaps it once the client goes away.
func runJournalStream(ctx context.Context, name string, args ...string) (io.ReadCloser, func() error, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	return out, cmd.Wait, nil
}

func cmdServe() {
	rootful := os.Getuid() == 0
	mode := systemd.ModeRootless
	if rootful {
		mode = systemd.ModeRootful
	}
	d := resolveDirs(rootful)
	if err := lockDataDir(d.dataDir); err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}

	// Container units call back into this binary for their pre/post hooks.
	// Resolve symlinks so a unit keeps working when the installed name is a
	// link to the release binary. A path systemd cannot carry disables hooks
	// for this run with one clear warning.
	if exe, err := os.Executable(); err != nil {
		fmt.Fprintf(os.Stderr, "warning: cannot locate the q8s binary for unit hooks: %v\n", err)
	} else {
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
		if err := quadlet.SetHookBinary(exe); err != nil {
			fmt.Fprintf(os.Stderr, "warning: unit hooks disabled: %v\n", err)
		}
	}

	// Rootful pods run in their own user namespace, the podman equivalent of
	// kubelet's pod.spec.hostUsers: false. q8s owns the host like kubelet
	// does, so it ensures the subordinate range podman's --userns=auto
	// allocates from before rendering any unit. Startup re-renders every
	// unit, which is also how existing pods move into a namespace on upgrade.
	if rootful {
		changedUID, changedGID, ensureErr := hostcheck.EnsureContainersRange("/etc/subuid", "/etc/subgid")
		if changedUID {
			fmt.Printf("added containers:%d:%d to /etc/subuid\n", hostcheck.ContainersRangeStart, hostcheck.ContainersRangeCount)
		}
		if changedGID {
			fmt.Printf("added containers:%d:%d to /etc/subgid\n", hostcheck.ContainersRangeStart, hostcheck.ContainersRangeCount)
		}
		if ensureErr != nil {
			fmt.Printf("warning: user namespaces disabled: %v\n", ensureErr)
		}
		if hostcheck.UserNSAvailable(hostcheck.Env{Rootful: true, ReadFile: os.ReadFile}) {
			quadlet.SetUserNS(true)
			fmt.Println("user namespaces: on (UserNS=auto:size=65536, idmap volumes)")
		} else {
			reason := "no usable 'containers' range in /etc/subuid and /etc/subgid"
			if ensureErr != nil {
				reason = ensureErr.Error()
			}
			fmt.Printf("user namespaces: off (%s)\n", reason)
		}
	}

	caCert, err := os.ReadFile(d.dataDir + "/certs/ca.crt")
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to read CA cert: %v\n", err)
		os.Exit(1)
	}
	certPEM, err := os.ReadFile(d.dataDir + "/certs/server.crt")
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to read server cert: %v\n", err)
		os.Exit(1)
	}
	keyPEM, err := os.ReadFile(d.dataDir + "/certs/server.key")
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to read server key: %v\n", err)
		os.Exit(1)
	}
	// Workload kubeconfigs need tls-server-name: localhost only until the
	// server certificate carries the host.containers.internal SAN. Read the
	// certificate once here instead of once per pod kubeconfig.
	workloadTLSName := workloadTLSServerName(certPEM)

	dataFile := d.dataDir + "/store.json"
	bakFile := dataFile + ".bak"
	if _, err := os.Stat(dataFile); os.IsNotExist(err) {
		if _, err := os.Stat(bakFile); err == nil {
			if err := os.Rename(bakFile, dataFile); err == nil {
				fmt.Println("Restored store from backup (store.json.bak → store.json).")
			}
		}
	}
	st, err := store.Load(dataFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to load store: %v\n", err)
		os.Exit(1)
	}
	persistent, err := install.LoadConfig(d.dataDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to read %s: %v\n", install.ConfigPath(d.dataDir), err)
		os.Exit(1)
	}
	serviceCIDR := persistent.ServiceCIDR
	if serviceCIDR == "" {
		serviceCIDR = servicecidr.Default
	}
	if err := st.SetServiceCIDR(serviceCIDR); err != nil {
		fmt.Fprintf(os.Stderr, "refusing to start: %v\n", err)
		os.Exit(1)
	}
	if err := checkServiceCIDROverlap(st, serviceCIDR); err != nil {
		fmt.Fprintf(os.Stderr, "refusing to start: %v\n", err)
		fmt.Fprintf(os.Stderr, "set serviceCIDR in %s to an IPv4 range outside every podman subnet pool and namespace network\n", install.ConfigPath(d.dataDir))
		os.Exit(1)
	}
	hostGatewayIP := persistent.HostGatewayIP
	if hostGatewayIP == "" {
		hostGatewayIP = install.DefaultHostGatewayIP
	}
	if err := install.ValidateHostGatewayIP(hostGatewayIP); err != nil {
		fmt.Fprintf(os.Stderr, "refusing to start: %v\n", err)
		fmt.Fprintf(os.Stderr, "set hostGatewayIP in %s to an IPv4 address (the default is %s)\n", install.ConfigPath(d.dataDir), install.DefaultHostGatewayIP)
		os.Exit(1)
	}
	if migrated, err := st.MigrateServiceClusterIPs(); err != nil {
		fmt.Fprintf(os.Stderr, "warning: ClusterIP migration incomplete: %v\n", err)
	} else if migrated > 0 {
		fmt.Printf("allocated ClusterIPs for %d existing Service(s)\n", migrated)
	}
	crStore, err := crstore.Open(filepath.Join(d.dataDir, "crs"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to load custom resource store: %v\n", err)
		os.Exit(1)
	}

	mgr, err := systemd.NewManager(mode)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: systemd manager unavailable, containers won't auto-start: %v\n", err)
	}
	if mgr != nil {
		defer mgr.Close()
	}

	journal := &cronruns.Source{
		Rootful: rootful,
		Run: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, name, args...).Output()
		},
		Stream: runJournalStream,
		Now:    time.Now,
	}
	srv, err := server.New(server.Config{
		Store:          st,
		CACert:         caCert,
		CertPEM:        certPEM,
		KeyPEM:         keyPEM,
		QuadletDir:     d.quadletDir,
		SystemdDir:     d.systemdDir,
		ConfigDir:      d.configDir,
		WorkloadDir:    filepath.Join(filepath.Dir(d.configDir), "workload"),
		WorkloadBinDir: workloadBinDir(d),
		WorkloadKubeconfig: func(ns string) ([]byte, error) {
			return workloadKubeconfigFor(resolvePort(d), caCert, workloadTLSName, ns)
		},
		TraefikDir:    d.dataDir + "/traefik",
		DataDir:       d.dataDir,
		CRStore:       crStore,
		RevokedFile:   install.RevokedPath(d.dataDir),
		Mode:          mode,
		Manager:       mgr,
		CronRuns:      journal,
		Port:          resolvePort(d),
		HostGatewayIP: hostGatewayIP,
		Devices:       persistent.Devices,
		PodSecurity:   persistent.PodSecurity,
		ServiceNet: svcnet.NewApplier(svcnet.ApplierConfig{
			Rootless: mode == systemd.ModeRootless,
			Logf: func(format string, args ...interface{}) {
				fmt.Printf(format+"\n", args...)
			},
		}),
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to create server: %v\n", err)
		os.Exit(1)
	}

	// Publish the workload files and start the credential socket. Pods that
	// ask for a service account mount their own namespace's kubeconfig and
	// the socket directory; everything else keeps running without them.
	workloadPath := workloadDir(d)
	if err := writeWorkloadFiles(workloadPath, workloadBinDir(d), resolvePort(d), caCert, workloadTLSName); err != nil {
		fmt.Fprintf(os.Stderr, "warning: workload files not written: %v\n", err)
	}
	workloadCtx, stopWorkload := context.WithCancel(context.Background())
	defer stopWorkload()
	go func() {
		if err := srv.ServeWorkloadSocket(workloadCtx, workloadPath); err != nil {
			fmt.Fprintf(os.Stderr, "workload credential socket: %v\n", err)
		}
	}()

	// The hook socket is a third stream of q8s.socket. An old activated socket
	// set has no hook stream, and a hand-started server has no activation at
	// all, so both create it here.
	hookCtx, stopHook := context.WithCancel(context.Background())
	defer stopHook()
	var hookListener net.Listener
	var listeners []net.Listener
	if os.Getenv("LISTEN_FDS") != "" {
		listeners, hookListener, err = systemd.ListenersFromSystemd()
		if err != nil {
			fmt.Fprintf(os.Stderr, "failed to get listeners from systemd: %v\n", err)
			os.Exit(1)
		}
	}
	if len(listeners) == 0 {
		listeners, err = systemd.DefaultListeners(resolvePort(d))
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to create listeners: %v\n", err)
		os.Exit(1)
	}
	go func() {
		var hookErr error
		if hookListener != nil {
			hookErr = srv.ServeHookListener(hookCtx, hookListener)
		} else {
			hookErr = srv.ServeHookSocket(hookCtx, filepath.Dir(d.configDir))
		}
		if hookErr != nil {
			fmt.Fprintf(os.Stderr, "hook socket: %v\n", hookErr)
		}
	}()

	for _, l := range listeners {
		fmt.Printf("Listening on: %s\n", l.Addr())
	}

	// The eager name migration runs before any request can be served: the
	// listeners exist but StartTLS has not hooked them up yet, and socket
	// activation keeps clients waiting. The marker is written only after the
	// whole startup sequence below finished, so a crash at any point makes
	// the next start migrate and start again.
	namesMigrationPending := srv.NamesMigrationPending()
	if namesMigrationPending {
		srv.MigrateLegacyNames()
	}

	if err := srv.StartTLS(listeners); err != nil {
		fmt.Fprintf(os.Stderr, "failed to start server: %v\n", err)
		os.Exit(1)
	}

	restoreConfigMapFiles(d.configDir, st)
	restoreSecretFiles(d.secretDir, st)
	// Re-render per-pod Secret-derived env-files (tmpfs, wiped on restart)
	// after their source secrets/configmaps are restored, so quadlet
	// ExecStart --env-file targets exist. Before sd_notify(READY). tic-1507.
	srv.RestoreEnvFiles()
	// Projected Secret/ConfigMap volume directories live below the tmpfs
	// runtime directory too, so rebuild them before READY.
	srv.RestoreProjectedVolumes()
	ensureNamespaceNetworks(d.quadletDir, mgr, st, mode)
	if mode == systemd.ModeRootless {
		ensureNamespaceNetworkDNS(st, namespaceNetworkDNS)
	}
	// Every stored pod gets the fixed address it keeps for its lifetime before
	// any unit is re-rendered: the reconcile below writes the Network=ip= line
	// and restarts an active unit once. A running pod keeps the address the
	// store observed for it, so an upgrade does not move it.
	srv.AllocatePodIPs()
	srv.DefaultStoredObjects()
	srv.ReconcileQuadlets()
	// This pass retries workloads held back by a missing PVC or by a missing
	// Secret/ConfigMap reference; both are marked on the stored object.
	srv.StartPodsWaitingForClaims()
	srv.FinishTerminatingPVCs()
	srv.ReconcileNetworkAttachments()
	srv.ReconcileIngressConfigs()
	if mgr != nil {
		reconcilePodmanPods(st, mgr)
	} else {
		reconcilePodmanPods(st, nil)
	}
	// The namespace networks and pod statuses (including status.podIP) exist
	// now, so the first Service data-plane pass can run before READY.
	svcNetCtx, stopSvcNet := context.WithTimeout(context.Background(), 30*time.Second)
	srv.ApplyServiceNetwork(svcNetCtx)
	stopSvcNet()
	// The Service proxy desired set depends on stored Services and
	// hostNetwork pods, so it can be reconciled as soon as the store is
	// restored. The pass is asynchronous and does nothing when the set is
	// empty.
	srv.SyncServiceProxy()
	if namesMigrationPending {
		// ReconcileQuadlets starts only units whose file was missing. A
		// crash after writing the new files but before starting their units
		// would otherwise leave those workloads down; this pass starts every
		// workload that should run and is a no-op for an active unit.
		srv.EnsureWorkloadsStarted()
		if err := srv.WriteNamesMigrationMarker(); err != nil {
			fmt.Fprintf(os.Stderr, "warning: names migration marker not written: %v\n", err)
		}
	}

	if mgr != nil {
		syncCtx, stopSync := context.WithCancel(context.Background())
		defer stopSync()
		go syncLoop(syncCtx, st, mgr, journal.RunsForJob, mode, d.quadletDir, srv.RegenerateIngressConfigs, func() {
			srv.RefreshNodeIP()
			srv.StartPodsWaitingForClaims()
		}, srv.FinishTerminatingPVCs, srv.SyncServiceNetwork, srv.RetryPendingNetworkRemovals, srv.CollectGarbage)
	}

	daemon.SdNotify(false, daemon.SdNotifyReady)
	fmt.Println("q8s API server started")

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "server shutdown error: %v\n", err)
	}
	st.Close()
	daemon.SdNotify(false, daemon.SdNotifyStopping)
	fmt.Println("q8s API server stopped")
}

// checkServiceCIDROverlap refuses a Service CIDR that collides with a podman
// subnet pool or with the subnet of an existing q8s namespace network. A
// namespace network that does not exist yet cannot overlap, so a failed
// inspect is ignored.
func checkServiceCIDROverlap(st *store.Store, cidr string) error {
	names, err := podman.ManagedNetworks()
	if err != nil {
		// Fall back to the stored namespaces when podman cannot list its
		// networks. A network that does not exist cannot overlap.
		for _, ns := range st.Namespaces() {
			names = append(names, "q8s-"+ns.Name)
		}
	}
	networks := make(map[string]string)
	for _, name := range names {
		subnet, err := podman.NetworkSubnet(name)
		if err != nil {
			continue
		}
		networks[name] = subnet
	}
	return servicecidr.Check(cidr, podman.DefaultSubnetPools(), networks)
}

func ensureNamespaceNetworks(quadletDir string, mgr *systemd.Manager, st *store.Store, mode systemd.Mode) {
	if quadletDir == "" {
		return
	}
	rootless := mode == systemd.ModeRootless
	var dns []string
	if rootless {
		dns = []string{quadlet.RootlessDNSForward}
	}
	needReload := false
	for _, ns := range st.Namespaces() {
		filename := filepath.Join(quadletDir, "q8s-"+ns.Name+".network")
		_, statErr := os.Stat(filename)
		exists := statErr == nil
		if exists && !rootless {
			continue
		}
		content, err := quadlet.NetworkWithDNS(ns.Name, dns)
		if err != nil {
			continue
		}
		if err := os.MkdirAll(quadletDir, 0755); err != nil {
			continue
		}
		if exists {
			// Only rootless reaches this point. Rewrite a file rendered by an
			// older q8s (no DNS forwarder) and leave a current one alone.
			changed, err := fsutil.WriteFileAtomicIfChanged(filename, content, 0644)
			if err != nil {
				fmt.Printf("failed to write network quadlet for namespace %s: %v\n", ns.Name, err)
				continue
			}
			if !changed {
				continue
			}
			fmt.Printf("updated network quadlet: q8s-%s.network\n", ns.Name)
		} else {
			if err := fsutil.WriteFileAtomic(filename, content, 0644); err != nil {
				fmt.Printf("failed to write network quadlet for namespace %s: %v\n", ns.Name, err)
				continue
			}
			fmt.Printf("generated network quadlet: q8s-%s.network\n", ns.Name)
		}
		needReload = true
	}
	if needReload && mgr != nil {
		if err := mgr.DaemonReload(); err != nil {
			fmt.Printf("daemon-reload after network setup failed: %v\n", err)
		}
	}
}

// namespaceNetworkDNSOps is the podman side of the rootless DNS startup step,
// kept behind an interface so the logic is testable without podman.
type namespaceNetworkDNSOps interface {
	DNSServers(network string) ([]string, error)
	AddDNSServer(network, server string) error
}

type podmanNamespaceNetworkDNS struct{}

func (podmanNamespaceNetworkDNS) DNSServers(network string) ([]string, error) {
	return podman.NetworkDNSServers(network)
}

func (podmanNamespaceNetworkDNS) AddDNSServer(network, server string) error {
	return podman.NetworkDNSAdd(network, server)
}

var namespaceNetworkDNS namespaceNetworkDNSOps = podmanNamespaceNetworkDNS{}

// ensureNamespaceNetworkDNS adds the pasta DNS forwarder to every stored
// namespace network that does not have it yet. The generated network unit
// runs `podman network create --ignore`, which never changes an existing
// network, so a network created by an older q8s keeps forwarding external
// lookups to the rootless network namespace's own loopback. Errors are logged
// and do not stop startup.
func ensureNamespaceNetworkDNS(st *store.Store, ops namespaceNetworkDNSOps) {
	for _, ns := range st.Namespaces() {
		name := "q8s-" + ns.Name
		servers, err := ops.DNSServers(name)
		if err != nil {
			fmt.Printf("network DNS %s: %v\n", name, err)
			continue
		}
		if hasDNSServer(servers, quadlet.RootlessDNSForward) {
			continue
		}
		if err := ops.AddDNSServer(name, quadlet.RootlessDNSForward); err != nil {
			fmt.Printf("network DNS %s: %v\n", name, err)
			continue
		}
		fmt.Printf("added DNS forwarder %s to network %s\n", quadlet.RootlessDNSForward, name)
	}
}

func hasDNSServer(servers []string, want string) bool {
	for _, server := range servers {
		if server == want {
			return true
		}
	}
	return false
}

func restoreSecretFiles(secretDir string, st *store.Store) {
	if secretDir == "" {
		return
	}
	// The base and namespace directories stay 0700: only the per-object
	// directory below them is traversable by a non-root container user.
	if err := os.MkdirAll(secretDir, 0700); err != nil {
		fmt.Printf("restore secrets: mkdir %s: %v\n", secretDir, err)
		return
	}
	if err := os.Chmod(secretDir, 0700); err != nil {
		fmt.Printf("restore secrets: chmod %s: %v\n", secretDir, err)
	}
	for _, sec := range st.AllSecrets() {
		nsDir := filepath.Join(secretDir, sec.Namespace)
		if err := os.MkdirAll(nsDir, 0700); err != nil {
			fmt.Printf("restore secret %s/%s: mkdir: %v\n", sec.Namespace, sec.Name, err)
			continue
		}
		if err := os.Chmod(nsDir, 0700); err != nil {
			fmt.Printf("restore secret %s/%s: chmod namespace dir: %v\n", sec.Namespace, sec.Name, err)
		}
		dir := filepath.Join(nsDir, sec.Name)
		if err := os.MkdirAll(dir, 0755); err != nil {
			fmt.Printf("restore secret %s/%s: mkdir: %v\n", sec.Namespace, sec.Name, err)
			continue
		}
		// MkdirAll does not fix an existing directory left 0700 by an older
		// q8s, so set the mode explicitly.
		if err := os.Chmod(dir, 0755); err != nil {
			fmt.Printf("restore secret %s/%s: chmod: %v\n", sec.Namespace, sec.Name, err)
		}
		for key, val := range sec.Data {
			// WriteFileAtomic rewrites the file even when its content is
			// unchanged, which is what updates the file mode on restore.
			if err := fsutil.WriteFileAtomic(filepath.Join(dir, key), val, 0644); err != nil {
				fmt.Printf("restore secret %s/%s key %s: %v\n", sec.Namespace, sec.Name, key, err)
			}
		}
		fmt.Printf("restored secret files: %s/%s\n", sec.Namespace, sec.Name)
	}
}

func restoreConfigMapFiles(configDir string, st *store.Store) {
	if configDir == "" {
		return
	}
	for _, cm := range st.ConfigMapFiles() {
		dir := filepath.Join(configDir, cm.Namespace, cm.Name)
		if err := os.MkdirAll(dir, 0755); err != nil {
			fmt.Printf("restore configmap %s/%s: mkdir: %v\n", cm.Namespace, cm.Name, err)
			continue
		}
		for key, val := range cm.Data {
			if err := fsutil.WriteFileAtomic(filepath.Join(dir, key), []byte(val), 0644); err != nil {
				fmt.Printf("restore configmap %s/%s key %s: %v\n", cm.Namespace, cm.Name, key, err)
			}
		}
		for key, val := range cm.BinaryData {
			if err := fsutil.WriteFileAtomic(filepath.Join(dir, key), val, 0644); err != nil {
				fmt.Printf("restore configmap %s/%s key %s: %v\n", cm.Namespace, cm.Name, key, err)
			}
		}
		fmt.Printf("restored configmap files: %s/%s\n", cm.Namespace, cm.Name)
	}
}

// reconcilePodmanPods keeps the store's Pod objects in sync with q8s-labeled
// Podman containers. It's the mechanism that makes Deployment instances
// visible to `kubectl get pods`: deployment quadlets carry the same
// io.kubernetes.pod.name/namespace labels as standalone pods (see
// quadlet.Container), plus io.kubernetes.pod.deployment identifying the
// owner, so they're imported here exactly like any other pre-existing
// container — no separate bookkeeping in the Deployment handlers.
//
// Standalone pods are only ever imported, never pruned here (their lifecycle
// is owned by the Pod API). Deployment-derived pods are also pruned once
// their container disappears (scale down, rollout restart, deployment
// delete), since nothing else notices that on their behalf.
//
// A container whose quadlet unit file is gone (PODMAN_SYSTEMD_UNIT labels a
// unit systemd reports as not-found and inactive or failed) is an orphan. It
// is never imported and never restores a Deployment; it is removed in the
// background instead, so a leftover from a delete whose `podman rm` was
// killed cannot resurrect a deleted Deployment on every later pass.
func reconcilePodmanPods(st *store.Store, mgr unitManager) map[string][]podman.ContainerInfo {
	containers, err := listOwnedContainers()
	if err != nil {
		fmt.Printf("reconcile pods: %v\n", err)
		return nil
	}

	// byPod is the live containers for each q8s pod, returned so callers
	// can read container state (e.g. health) without another podman call.
	// A multi-container pod has one entry per member, matched later by the
	// io.kubernetes.container.name label. Ephemeral containers are included
	// here so their status can be refreshed, but appByPod (which drives pod
	// import and pruning) deliberately excludes them: they are not app
	// containers and must never make a gone pod look alive.
	byPod := make(map[string][]podman.ContainerInfo, len(containers))
	appByPod := make(map[string]bool, len(containers))
	imported := 0
	for _, c := range containers {
		ns, name := c.PodNamespace(), c.PodName()
		if ns == "" || name == "" {
			continue
		}
		// Labels are attacker-controllable at `podman run --label` time.
		// A name/namespace that isn't a valid RFC-1123 label can't be
		// safely materialized (quadlet injection / filename traversal), so
		// it is never imported — with a loud log, since a silently skipped
		// container is a debugging dead end.
		if !isValidObjectName(name) || !isValidObjectName(ns) {
			fmt.Printf("reconcile pods: skipping container with unsafe label name %q ns %q\n", name, ns)
			continue
		}
		if orphan, isPod, target := isOrphanContainer(c, mgr); orphan {
			removeOrphanAsync(isPod, target)
			continue
		}
		byPod[ns+"/"+name] = append(byPod[ns+"/"+name], c)
		if c.IsEphemeral() {
			// An ephemeral container is never imported as a pod, never
			// restores a Deployment and never keeps a pod from being pruned.
			continue
		}
		appByPod[ns+"/"+name] = true
		// A stopping or stopped container is on its way out: a quadlet unit's
		// stop ends with removing its container, a delete stops the units
		// before it removes the object, and that stop can take the whole
		// termination grace period. Such a container must never bring back
		// the Deployment or Pod that was just deleted.
		if c.State == "stopping" || c.State == "stopped" {
			continue
		}
		// Only import into namespaces that exist — prevents re-importing
		// containers whose pods were explicitly deleted.
		if _, err := st.GetNamespace(ns); err != nil {
			continue
		}
		// podman still reports a container as running while its unit waits
		// out the termination grace period, so the unit is asked too, but
		// only when something would be restored or imported.
		if !wouldRestoreOrImport(st, c, ns, name) {
			continue
		}
		// An infra container only holds the pod's namespaces: its unit stops
		// after the app containers', so on a delete it is still active
		// while they wait out the grace period. The app containers decide.
		if c.IsInfra || unitDeactivating(c, mgr) {
			continue
		}

		// Ensure the owning deployment exists regardless of whether the pod
		// is already in the store — handles service restart after a deployment
		// was deleted from the store but the container kept running.
		if depName := c.PodDeployment(); depName != "" {
			if _, err := st.GetDeployment(ns, depName); err != nil {
				one := int32(1)
				newDep := &appsv1.Deployment{
					TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
					ObjectMeta: metav1.ObjectMeta{Name: depName, Namespace: ns, CreationTimestamp: metav1.Now()},
					Spec: appsv1.DeploymentSpec{
						Replicas: &one,
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: depName, Image: c.Image}},
							},
						},
					},
				}
				if dep, err := st.CreateDeployment(newDep); err == nil && dep != nil {
					fmt.Printf("restored deployment: %s/%s\n", ns, depName)
				}
			}
		}

		if _, err := st.GetPod(ns, name); err == nil {
			continue
		}

		containerName := c.ContainerName()
		if !isValidObjectName(containerName) {
			containerName = name
		}
		pod := &corev1.Pod{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, CreationTimestamp: metav1.Now()},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: containerName, Image: c.Image}}},
		}
		// The pod existed at least since its container started; the store
		// ignores containers that started before their pod (see
		// store.previousContainer), so an imported pod must not look younger.
		if started := unixSeconds(c.StartedAt); !started.IsZero() && started.Before(pod.CreationTimestamp.Time) {
			pod.CreationTimestamp = metav1.NewTime(started)
		}
		if depName := c.PodDeployment(); depName != "" {
			dep, _ := st.GetDeployment(ns, depName)
			owner := metav1.OwnerReference{APIVersion: "apps/v1", Kind: "Deployment", Name: depName, Controller: boolPtr(true)}
			if dep != nil {
				owner.UID = dep.UID
			}
			pod.OwnerReferences = []metav1.OwnerReference{owner}
		}

		created, err := st.CreatePod(pod)
		if err != nil {
			continue
		}
		st.UpdatePodPhaseState(created.Namespace, created.Name, podmanStateToPhase(c.State, c.ExitCode), podmanContainerSyncState(c))
		imported++
		fmt.Printf("imported container: %s/%s (%s)\n", ns, name, c.State)
	}
	if imported > 0 {
		fmt.Printf("imported %d existing container(s)\n", imported)
	}

	for _, pod := range st.AllPods() {
		if !isDeploymentOwned(pod) {
			continue
		}
		if appByPod[pod.Namespace+"/"+pod.Name] {
			continue
		}
		// Don't prune if the systemd unit still exists — the container may
		// have been removed by --rm while crash-looping, but the deployment
		// still owns it and systemd will keep restarting it.
		if mgr != nil {
			unitKind := names.KindPodService
			if quadlet.IsPodShape(&pod.Spec) {
				unitKind = names.KindPodUnit
			}
			unitName := names.Host(unitKind, pod.Namespace, pod.Name)
			if state, err := mgr.UnitState(unitName); err == nil && state != nil {
				continue
			}
		}
		hadEphemeral := len(pod.Spec.EphemeralContainers) > 0
		if err := st.DeletePod(pod.Namespace, pod.Name); err == nil {
			// The debug container is not part of any unit, so removing the
			// pod has to remove it explicitly. Best effort: the pod is
			// already gone and a leftover is reported by q8s doctor.
			if hadEphemeral {
				if err := podman.RemoveEphemeralContainers(pod.Namespace, pod.Name); err != nil {
					fmt.Printf("prune ephemeral containers of %s/%s: %v\n", pod.Namespace, pod.Name, err)
				}
			}
			fmt.Printf("pruned deployment pod: %s/%s (container gone)\n", pod.Namespace, pod.Name)
		}
	}
	updatePodNetworkIPs(st, byPod)
	return byPod
}

// updatePodNetworkIPs records status.podIP for every stored pod from the live
// Podman containers. The address is taken from network q8s-<ns>, so a pod
// attached to several namespace networks keeps the address the Service data
// plane DNATs to. Podman's ps listing has no address, so one inspect call
// covers all listed containers; a Podman pod falls back to its infra
// container, which is the only member that reliably reports NetworkSettings.
func updatePodNetworkIPs(st *store.Store, byPod map[string][]podman.ContainerInfo) {
	ids := make([]string, 0, len(byPod))
	for _, infos := range byPod {
		for _, info := range infos {
			ids = append(ids, info.ID)
		}
	}
	ips, err := containerNetworkIPs(ids)
	if err != nil {
		fmt.Printf("pod IPs: %v\n", err)
		return
	}
	type podBase struct {
		key  string
		base string
	}
	var bases []podBase
	for _, pod := range st.AllPods() {
		if pod.Spec.HostNetwork {
			continue
		}
		network := "q8s-" + pod.Namespace
		ip := ""
		for _, info := range byPod[pod.Namespace+"/"+pod.Name] {
			if candidate := ips[info.ID][network]; candidate != "" {
				ip = candidate
				break
			}
		}
		if ip == "" && quadlet.IsPodShape(&pod.Spec) {
			key := pod.Namespace + "/" + pod.Name
			bases = append(bases, podBase{key: key, base: names.Host(names.KindPod, pod.Namespace, pod.Name)})
		}
		if ip != "" {
			st.UpdatePodIP(pod.Namespace, pod.Name, ip)
		}
	}
	for _, entry := range bases {
		// One pod at a time: a stored pod shape whose Podman pod has not been
		// created yet must not hide the addresses of the others.
		podIPs, err := podman.PodNetworkIPs([]string{entry.base})
		if err != nil {
			continue
		}
		parts := strings.SplitN(entry.key, "/", 2)
		if len(parts) != 2 {
			continue
		}
		if ip := podIPs[entry.base]["q8s-"+parts[0]]; ip != "" {
			st.UpdatePodIP(parts[0], parts[1], ip)
		}
	}
}

// isValidObjectName matches the RFC-1123 label rule the API boundary
// enforces (internal/server validateName). Duplicated here so the import
// path doesn't depend on the server package.
func isValidObjectName(s string) bool {
	if len(s) == 0 || len(s) > 253 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' {
			continue
		}
		if c == '-' && i > 0 && i < len(s)-1 {
			continue
		}
		return false
	}
	return true
}

func isDeploymentOwned(pod *corev1.Pod) bool {
	for _, or := range pod.OwnerReferences {
		if or.Kind == "Deployment" {
			return true
		}
	}
	return false
}

func boolPtr(b bool) *bool { return &b }

// reconcileOnce runs a full reconciliation pass: import/prune pods from live
// Podman state, then refresh pod/deployment/job status from systemd. This is
// the same work syncLoop used to run on every 5s tick; it's now triggered
// immediately by systemd unit property changes, with a slow ticker kept only
// as a correctness backstop (same "push + periodic full resync" shape real
// k8s controllers use around their informers).
//
// It returns the live Podman containers it found, keyed by namespace/name, so
// the sync loop can update its health check watch set without another podman
// call.
func reconcileOnce(st *store.Store, mgr unitManager, jobRuns jobRunsFunc, retriers ...*unitRetrier) map[string][]podman.ContainerInfo {
	var retrier *unitRetrier
	if len(retriers) > 0 {
		retrier = retriers[0]
	}
	if retrier == nil {
		retrier = newUnitRetrier(context.Background())
	}
	live := reconcilePodmanPods(st, mgr)
	for _, pod := range st.AllPods() {
		infos := live[pod.Namespace+"/"+pod.Name]
		// Ephemeral containers are independent of the pod phase and of
		// every quadlet unit. Their status comes from the same listing the
		// app containers use, matched by their label. Everything that
		// describes the app containers uses appInfos, so a debug container
		// can never stand in for an app container or keep a pod Pending.
		if len(pod.Spec.EphemeralContainers) > 0 || len(pod.Status.EphemeralContainerStatuses) > 0 {
			st.UpdatePodEphemeralContainerStatuses(pod.Namespace, pod.Name, ephemeralContainerStates(pod, infos))
			// The exit is now recorded, so a finished debug container can
			// go. While it exists it is a Podman dependent of the target
			// (container:<target> joins), and Podman would refuse to remove
			// or replace the target, so its unit could not restart.
			for _, name := range exitedEphemeralContainers(infos) {
				if err := podman.RemoveContainer(name); err != nil {
					fmt.Printf("remove finished ephemeral container %s: %v\n", name, err)
				}
			}
		}
		appInfos := nonEphemeralContainers(infos)
		if quadlet.IsPodShape(&pod.Spec) {
			// A Podman pod: one systemd service per container (init
			// containers included). Plain init containers are run by quadlet
			// with --rm and are not in the Podman listing once finished, so
			// their state comes from their systemd unit; native sidecars are
			// observed from Podman like app containers.
			initStates := initContainerStates(pod, appInfos, mgr.UnitState)
			phase, states := podShapeStates(pod, appInfos, initStates)
			initComplete := podShapeInitComplete(pod, initStates)
			if complete, _ := initProgress(pod, initStates); complete && len(appInfos) == 0 {
				// Every init container finished but Podman reports no app
				// container: derive the app phase from the app container
				// units instead, so a restartPolicy Never pod still reaches
				// Succeeded after its --rm container disappeared.
				phase, states = appContainerStatesFromUnits(pod, mgr.UnitState)
			}
			st.UpdatePodContainerPhases(pod.Namespace, pod.Name, phase, states, initStates)
			if mgr != nil {
				candidates := podShapeCrashLoopCandidates(pod, appInfos, initComplete, mgr)
				applyCrashLoopBackoff(st, mgr, retrier, pod, candidates)
				startCandidates := podShapeStartRetryCandidates(pod, appInfos, initComplete, mgr)
				applyStartRetry(st, mgr, retrier, pod, startCandidates)
			}
			continue
		}
		health := ""
		if len(appInfos) > 0 {
			health = appInfos[0].Health()
		}
		state, err := mgr.UnitState(names.Host(names.KindPodService, pod.Namespace, pod.Name))
		if err != nil || state == nil {
			// No systemd unit — fall back to Podman container state directly.
			containerName := names.Host(names.KindPod, pod.Namespace, pod.Name)
			cs, perr := podman.InspectState(containerName)
			if perr == nil {
				phase := podmanStateToPhase(cs.State, cs.ExitCode)
				obs := store.ContainerSyncState{Phase: phase, Health: health, ExitCode: cs.ExitCode, Seen: true}
				if len(appInfos) > 0 {
					obs = podmanContainerSyncState(appInfos[0])
					obs.Phase = phase
					obs.Health = health
					obs.ExitCode = cs.ExitCode
				}
				st.UpdatePodPhaseState(pod.Namespace, pod.Name, phase, obs)
			}
			continue
		}
		// live is nil when the podman listing failed: then an empty infos
		// says nothing, and only the unit state counts.
		if state.Active != "active" || (live != nil && len(infos) == 0) {
			// Between a container's exit and systemd's restart (RestartSec)
			// the unit is deactivating/activating and podman lists no
			// container, yet the phase stays Running. Without a container
			// the pod is not ready, health check or not, so report it as
			// down instead of leaving ready=true until the restart.
			health = containerDown
		}
		obs := store.ContainerSyncState{Health: health}
		if len(appInfos) > 0 {
			obs = podmanContainerSyncState(appInfos[0])
			obs.Health = health
		} else {
			// No container to observe: keep the unit's exit code so a
			// terminal pod can still report the terminated state.
			obs.ExitCode = int(state.ExitCode)
		}
		st.UpdatePodPhaseState(pod.Namespace, pod.Name, unitPhase(pod, state, appInfos), obs)
		// Exited is systemd's auto-restart window, the only time the ended
		// run's exit status is still readable. The app container's ID tells
		// a new container instance, so a manual restart counts too.
		appID := ""
		var appStarted time.Time
		if len(appInfos) > 0 {
			appID = appInfos[0].ID
			appStarted = podmanContainerSyncState(appInfos[0]).StartedAt
		}
		st.UpdatePodRestartInfoStarted(pod.Namespace, pod.Name, int32(state.NRestarts), appID, appStarted, int32(state.ExitCode), state.Sub == "auto-restart")
		if mgr != nil {
			unit := names.Host(names.KindPodService, pod.Namespace, pod.Name)
			applyCrashLoopBackoff(st, mgr, retrier, pod, crashLoopCandidatesForUnit(pod, unit, state))
			startCandidates := startRetryCandidatesForUnit(pod, unit, state)
			applyStartRetry(st, mgr, retrier, pod, startCandidates)
		}
	}
	for _, dep := range st.AllDeployments() {
		n := int32(1)
		if dep.Spec.Replicas != nil && *dep.Spec.Replicas > 1 {
			n = *dep.Spec.Replicas
		}
		// Same rule as the API's derived status: a Ready pod, not just an
		// active unit. The stored count drives the deployment's
		// resourceVersion, so a watcher (kubectl rollout status) gets the
		// MODIFIED event when the new pod becomes Ready.
		ready := int32(0)
		for i := int32(0); i < n; i++ {
			pod, err := st.GetPod(dep.Namespace, quadlet.DeploymentInstanceName(dep.Name, i))
			if err == nil && pod.Status.Phase == corev1.PodRunning && store.PodReady(pod) {
				ready++
			}
		}
		st.UpdateDeploymentStatus(dep.Namespace, dep.Name, ready)
	}
	for _, job := range st.AllJobs() {
		// Complete and Failed are final, as in Kubernetes. Once the run's pod
		// is stopped systemd may unload its units, and their empty state must
		// not turn a finished Job back into an active one.
		if job.Status.Succeeded > 0 || job.Status.Failed > 0 {
			continue
		}
		active, succeeded, failed, ok := jobStatusCounts(job, mgr.UnitState)
		if !ok {
			if job.Status.Active > 0 {
				// The Job was seen running, but its units are gone: systemd
				// unloads a finished unit nobody references, often before this
				// pass reads it. The journal keeps the run's result.
				if succeeded, failed, start, completion, found := jobResultFromJournal(job, jobRuns); found {
					st.UpdateJobStatus(job.Namespace, job.Name, 0, succeeded, failed)
					st.UpdateJobTimes(job.Namespace, job.Name, start, completion)
				}
			}
			continue
		}
		st.UpdateJobStatus(job.Namespace, job.Name, active, succeeded, failed)
		start, completion := jobTimes(job, mgr.UnitState, succeeded)
		st.UpdateJobTimes(job.Namespace, job.Name, start, completion)
	}
	return live
}

// jobRunsFunc returns the journal runs of a Job, newest first.
type jobRunsFunc func(ctx context.Context, namespace, job string) ([]cronruns.Run, error)

// jobResultFromJournal finds the finished run of a Job whose units systemd has
// already unloaded. Only runs that started after the Job was created count, so
// a deleted Job with the same name cannot lend its result. It is called only
// for a Job that was seen active and has no unit state left, so a finished Job
// is read from the journal once and never again.
func jobResultFromJournal(job *batchv1.Job, jobRuns jobRunsFunc) (succeeded, failed int32, start, completion time.Time, found bool) {
	if jobRuns == nil {
		return 0, 0, time.Time{}, time.Time{}, false
	}
	runs, err := jobRuns(context.Background(), job.Namespace, job.Name)
	if err != nil {
		return 0, 0, time.Time{}, time.Time{}, false
	}
	notBefore := job.CreationTimestamp.Time.Add(-2 * time.Second)
	for _, run := range runs {
		if run.Start.Before(notBefore) {
			continue
		}
		switch run.State {
		case cronruns.StateSucceeded:
			return 1, 0, run.Start, run.End, true
		case cronruns.StateFailed:
			return 0, 1, run.Start, time.Time{}, true
		}
		return 0, 0, time.Time{}, time.Time{}, false
	}
	return 0, 0, time.Time{}, time.Time{}, false
}

// jobStatusCounts derives a Job's active/succeeded/failed counts from its
// units. ok is false when the app unit is unknown to systemd and the run
// therefore has nothing to report yet.
//
// A Job with init containers runs as a Podman pod. While the init containers
// run, the app unit has not started (or its start job failed on a dependency),
// so its state says nothing about the run. A failed plain init container under
// restartPolicy Never makes the Job Failed; under Always and OnFailure it is
// retried and the Job stays Active.
func jobStatusCounts(job *batchv1.Job, unitState func(string) (*systemd.UnitState, error)) (active, succeeded, failed int32, ok bool) {
	app, err := unitState(names.Host(names.KindJobService, job.Namespace, job.Name))
	if err != nil || app == nil {
		return 0, 0, 0, false
	}
	ran := !app.MainStart.IsZero() && !app.MainStart.Before(job.CreationTimestamp.Time.Add(-2*time.Second))
	switch {
	case app.Active == "active" && app.Sub == "exited" && ran:
		// A plain Job unit has RemainAfterExit=yes: "active (exited)" is
		// its main process having exited with success.
		return 0, 1, 0, true
	case app.Active == "active" || app.Active == "activating" || app.Active == "deactivating":
		return 1, 0, 0, true
	}
	// The app unit's result decides as soon as it has run for this Job, even
	// while the pod is still stopping its sidecars and the init units have
	// not settled yet. A unit without a start time either never ran or was
	// unloaded by systemd after its pod stopped; its Result then reads
	// "success" whatever happened, so it is not evidence of anything.
	if ran {
		switch app.Active {
		case "failed":
			return 0, 0, 1, true
		case "inactive":
			switch app.Result {
			case "success":
				return 0, 1, 0, true
			case "exit-code", "signal", "core-dump", "watchdog", "timeout":
				return 0, 0, 1, true
			}
		}
		return 0, 0, 0, false
	}
	if len(job.Spec.Template.Spec.InitContainers) > 0 {
		initStates := jobInitStates(job, unitState)
		complete, initFailed := initProgress(&corev1.Pod{Spec: job.Spec.Template.Spec}, initStates)
		if initFailed && !complete && job.Spec.Template.Spec.RestartPolicy == corev1.RestartPolicyNever {
			return 0, 0, 1, true
		}
		for _, st := range initStates {
			if st.Seen {
				return 1, 0, 0, true
			}
		}
	}
	return 0, 0, 0, false
}

// jobTimes derives a stored Job's status.startTime and status.completionTime
// from systemd. startTime is the run's first unit start: the app unit for a
// Job without init containers, the first init container unit otherwise. It is
// never derived from a later unit, because a Job starts once and Kubernetes
// keeps that first start time. completionTime comes from the app unit's exit
// timestamp and is only reported once the Job counts as succeeded.
func jobTimes(job *batchv1.Job, unitState func(string) (*systemd.UnitState, error), succeeded int32) (start, completion time.Time) {
	appUnit := cronruns.JobUnitName(job.Namespace, job.Name)
	startUnit := appUnit
	if init := job.Spec.Template.Spec.InitContainers; len(init) > 0 {
		startUnit = names.Host(names.KindJobPodContainerService, job.Namespace, job.Name, init[0].Name)
	}
	if state, err := unitState(startUnit); err == nil && state != nil {
		start = state.MainStart
	}
	if succeeded > 0 {
		if state, err := unitState(appUnit); err == nil && state != nil {
			completion = state.MainExit
		}
	}
	// A unit keeps the timestamps of its previous run until it starts again,
	// so a Job deleted and recreated under the same name could briefly read
	// its predecessor's times. Both fields are set only once, so an older
	// time must be dropped rather than stored. The small tolerance covers
	// the request clock and the systemd clock not being aligned.
	notBefore := job.CreationTimestamp.Time.Add(-2 * time.Second)
	if !start.IsZero() && start.Before(notBefore) {
		start = time.Time{}
	}
	if !completion.IsZero() && (start.IsZero() || completion.Before(start)) {
		completion = time.Time{}
	}
	return start, completion
}

// isQ8sUnit reports whether unit is a systemd service generated from a
// quadlet file q8s writes in quadletDir. The check is one stat per candidate
// file and no D-Bus call, so it is cheap enough to run for every unit signal.
//
// Quadlet derives the service name from the file name: foo.container becomes
// foo.service, foo.pod becomes foo-pod.service, and q8s renders a CronJob as
// <ns>_<name>__cron.container, so its unit is <ns>_<name>__cron.service (already
// covered by the .container rule).
func isQ8sUnit(quadletDir, unit string) bool {
	base, ok := strings.CutSuffix(unit, ".service")
	if !ok || base == "" {
		return false
	}
	if fileExists(filepath.Join(quadletDir, base+".container")) {
		return true
	}
	if pod, isPod := strings.CutSuffix(base, "-pod"); isPod && pod != "" {
		return fileExists(filepath.Join(quadletDir, pod+".pod"))
	}
	return false
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// syncUnitMatcher builds the WatchUnits match func: q8s's own quadlet units
// always match, and a podman health check unit matches while its container is
// in the watched set. The set is read atomically because WatchUnits calls the
// matcher from its D-Bus goroutine while the sync loop replaces the set after
// every reconcile. When no container is still inside its probe window the set
// is empty, so ready pods add no traffic at all.
func syncUnitMatcher(quadletDir string, ids *atomic.Pointer[map[string]struct{}]) func(string) bool {
	return func(unit string) bool {
		if isQ8sUnit(quadletDir, unit) {
			return true
		}
		id, ok := healthCheckContainerID(unit)
		if !ok {
			return false
		}
		current := ids.Load()
		if current == nil {
			return false
		}
		_, watched := (*current)[id]
		return watched
	}
}

// syncLoop reacts to systemd unit property changes instead of polling on a
// fixed interval, so pod status/restart-info/orphan-detection update
// immediately instead of up to 30s late. The trigger says only that a unit
// changed; the reconcile pass itself still reads authoritative unit state and
// live Podman containers. A burst of related changes for one transition
// (start, stop, restart all fire within milliseconds of each other) is
// debounced into a single reconcile pass. A slow ticker remains as a
// correctness backstop in case a signal is ever missed (e.g. during a bus
// reconnect window).
//
// Unit changes arrive over a dedicated D-Bus connection to systemd: no child
// process is started and the journal is never read, so a host with a large
// journal costs q8s nothing extra.
func syncLoop(ctx context.Context, st *store.Store, mgr unitManager, jobRuns jobRunsFunc, mode systemd.Mode, quadletDir string, backendsChanged func(ns string), startPodsWaitingForClaims, finishTerminatingPVCs, syncServiceNetwork, retryPendingNetworkRemovals func(), garbageCollectors ...func(context.Context)) {
	var collectGarbage func(context.Context)
	if len(garbageCollectors) > 0 {
		collectGarbage = garbageCollectors[0]
	}
	retrier := newUnitRetrier(ctx)
	// Podman runs each health check as a transient systemd unit whose name
	// carries the container ID (see healthCheckContainerID). Which containers
	// are worth watching is recomputed after every reconcile pass, because it
	// changes as pods become ready or their probe window closes. The callback
	// runs on the D-Bus goroutine, so the set is swapped atomically.
	var watchedHealth atomic.Pointer[map[string]struct{}]

	// reconcile updates pod status and then refreshes the Traefik backends of
	// every namespace whose set of servable pods changed. Backends are read
	// from pod status, so without this a file rendered while pods were down
	// (e.g. at boot, from the phases stored at shutdown) stays empty until
	// some API object changes.
	reconcile := func() {
		before := servablePods(st.AllPods())
		live := reconcileOnce(st, mgr, jobRuns, retrier)
		if startPodsWaitingForClaims != nil {
			// Retry pods held back by a missing claim, Secret or ConfigMap.
			// The callback walks the in-memory store and does nothing when
			// no workload is waiting.
			startPodsWaitingForClaims()
		}
		if finishTerminatingPVCs != nil {
			// Complete claims whose last user went away. The callback walks
			// the in-memory store and does nothing when no claim is Terminating.
			finishTerminatingPVCs()
		}
		if collectGarbage != nil {
			// Owner-reference collection is its own pass: index the store,
			// then delete dangling dependents. Running it in a goroutine
			// keeps a slow unit stop from delaying pod status updates.
			go collectGarbage(ctx)
		}
		after := st.AllPods()
		ids := watchedHealthIDs(after, live, time.Now())
		watchedHealth.Store(&ids)
		for _, ns := range changedNamespaces(before, servablePods(after)) {
			backendsChanged(ns)
		}
		if syncServiceNetwork != nil {
			// Cheap: the applier compares the rendered ruleset and the
			// aardvark files, so an unchanged pass runs no nft transaction.
			syncServiceNetwork()
		}
		if retryPendingNetworkRemovals != nil {
			// Cheap and non-blocking when no namespace network is pending.
			retryPendingNetworkRemovals()
		}
	}

	trigger := make(chan struct{}, 1)
	notify := func() {
		select {
		case trigger <- struct{}{}:
		default:
		}
	}

	go systemd.WatchUnits(ctx, mode, syncUnitMatcher(quadletDir, &watchedHealth), func(string) {
		notify()
	})

	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-trigger:
			debounce := time.NewTimer(200 * time.Millisecond)
		drain:
			for {
				select {
				case <-trigger:
					if !debounce.Stop() {
						<-debounce.C
					}
					debounce.Reset(200 * time.Millisecond)
				case <-debounce.C:
					break drain
				}
			}
			reconcile()
		case <-ticker.C:
			reconcile()
		}
	}
}

// containerDown is passed as the health of a pod whose container is not
// running right now; any health other than "" or "healthy" makes the store
// report the container as not ready.
const containerDown = "down"

// unitPhase is unitStateToPhase for a stored pod. A unit that systemd has not
// started yet is inactive with Result=success, the same as one that ran and
// exited 0. A pod that is still Pending and has no podman container has not
// run yet, so it stays Pending: reporting Succeeded made kubectl run -it give
// up before the container existed.
func unitPhase(pod *corev1.Pod, s *systemd.UnitState, infos []podman.ContainerInfo) corev1.PodPhase {
	phase := unitStateToPhase(s)
	// A pod with no phase yet has not run either. A unit that is not written
	// yet (its image is still being pulled) reports inactive/success too.
	notRunYet := pod.Status.Phase == corev1.PodPending || pod.Status.Phase == ""
	if phase == corev1.PodSucceeded && notRunYet && len(infos) == 0 && !unitRanForPod(pod, s) {
		// inactive/success with no container can also mean the unit has not
		// started yet; stay Pending unless systemd says it ran for this pod.
		return corev1.PodPending
	}
	// A failed unit of a pod that restarts its containers is crash looping:
	// the backoff retry starts it again, and the kubelet keeps such a pod
	// Running (its container waits in CrashLoopBackOff), never Failed.
	if phase == corev1.PodFailed && !jobOwnedPod(pod) && restartPolicyRetries(pod, s) {
		return corev1.PodRunning
	}
	return phase
}

// unitRanForPod reports whether the unit's main process started after the pod
// was created (both at second precision). A fast restartPolicy: Never pod can
// run and exit, with its --rm container already gone, between two syncs; its
// unit is then inactive/success with no container exactly like a unit that has
// not started yet, and only the start timestamp tells them apart.
func unitRanForPod(pod *corev1.Pod, s *systemd.UnitState) bool {
	if s == nil || s.MainStart.IsZero() {
		return false
	}
	return !s.MainStart.Before(pod.CreationTimestamp.Time.Truncate(time.Second))
}

func unitStateToPhase(s *systemd.UnitState) corev1.PodPhase {
	switch s.Active {
	case "active":
		return corev1.PodRunning
	case "activating":
		// auto-restart / starting — pod exists but container isn't stable yet
		if s.NRestarts > 0 {
			return corev1.PodRunning // CrashLoopBackOff is shown via restart count
		}
		return corev1.PodPending
	case "failed":
		return corev1.PodFailed
	case "inactive":
		switch s.Result {
		case "success":
			return corev1.PodSucceeded
		case "exit-code", "signal", "core-dump", "watchdog", "timeout":
			return corev1.PodFailed
		}
		return corev1.PodPending
	default:
		return corev1.PodPending
	}
}

// podmanContainerSyncState converts one live Podman container to the store's
// observation. Podman reports StartedAt and ExitedAt as unix seconds, with 0
// meaning not set.
func podmanContainerSyncState(ci podman.ContainerInfo) store.ContainerSyncState {
	return store.ContainerSyncState{
		Phase:     podmanStateToPhase(ci.State, ci.ExitCode),
		Health:    ci.Health(),
		StartedAt: unixSeconds(ci.StartedAt),
		ExitedAt:  unixSeconds(ci.ExitedAt),
		ExitCode:  ci.ExitCode,
		ImageID:   ci.Image,
		Seen:      true,
	}
}

// ephemeralContainerStates matches the live Podman containers to a pod's
// ephemeral containers by the q8s.io/ephemeral-container label. Ephemeral
// containers carry no io.kubernetes.container.name based state handling: they
// have no systemd unit and never restart.
func ephemeralContainerStates(pod *corev1.Pod, infos []podman.ContainerInfo) map[string]store.ContainerSyncState {
	if len(pod.Spec.EphemeralContainers) == 0 || len(infos) == 0 {
		return nil
	}
	byName := make(map[string]podman.ContainerInfo, len(infos))
	for _, ci := range infos {
		if name := ci.EphemeralName(); name != "" {
			byName[name] = ci
		}
	}
	states := make(map[string]store.ContainerSyncState, len(byName))
	for _, c := range pod.Spec.EphemeralContainers {
		if ci, ok := byName[c.Name]; ok {
			states[c.Name] = podmanContainerSyncState(ci)
		}
	}
	return states
}

func unixSeconds(sec int64) time.Time {
	if sec <= 0 {
		return time.Time{}
	}
	return time.Unix(sec, 0).UTC()
}

// exitedEphemeralContainers returns the Podman names of the debug containers
// in infos that have exited.
func exitedEphemeralContainers(infos []podman.ContainerInfo) []string {
	var out []string
	for _, ci := range infos {
		if ci.EphemeralName() == "" {
			continue
		}
		if ci.State == "exited" || ci.State == "stopped" {
			out = append(out, ci.Name())
		}
	}
	return out
}

// nonEphemeralContainers filters out debug containers and the infra
// container of a Podman pod: in a pod with one app container, an unlabeled
// infra container would otherwise be taken for the app. Everything that
// derives pod or app container status must use this, not the raw listing.
func nonEphemeralContainers(infos []podman.ContainerInfo) []podman.ContainerInfo {
	if len(infos) == 0 {
		return infos
	}
	out := make([]podman.ContainerInfo, 0, len(infos))
	for _, ci := range infos {
		if ci.IsEphemeral() || ci.IsInfra {
			continue
		}
		out = append(out, ci)
	}
	return out
}

// podmanContainerStates maps the live Podman containers of a multi-container
// pod to per-container sync state, matched by io.kubernetes.container.name.
// The pod phase follows the set: Running when every container runs,
// Succeeded when every container exited 0, Failed when any container failed,
// otherwise Pending.
func podmanContainerStates(pod *corev1.Pod, infos []podman.ContainerInfo) (corev1.PodPhase, map[string]store.ContainerSyncState) {
	byName := make(map[string]podman.ContainerInfo, len(infos))
	for _, ci := range infos {
		if ci.IsEphemeral() {
			continue
		}
		name := ci.ContainerName()
		// Containers created before multi-container support (or imported
		// from live Podman state) carry only the pod labels; in a pod with
		// one container that is unambiguous.
		if name == "" && len(pod.Spec.Containers) == 1 {
			name = pod.Spec.Containers[0].Name
		}
		if name != "" {
			byName[name] = ci
		}
	}

	states := make(map[string]store.ContainerSyncState, len(pod.Spec.Containers))
	running, succeeded, failed := 0, 0, 0
	for _, c := range pod.Spec.Containers {
		phase := corev1.PodPending
		if ci, ok := byName[c.Name]; ok {
			state := podmanContainerSyncState(ci)
			states[c.Name] = state
			phase = state.Phase
		} else {
			states[c.Name] = store.ContainerSyncState{Phase: phase}
		}
		switch phase {
		case corev1.PodRunning:
			running++
		case corev1.PodSucceeded:
			succeeded++
		case corev1.PodFailed:
			failed++
		}
	}

	n := len(pod.Spec.Containers)
	switch {
	case n > 0 && running == n:
		return corev1.PodRunning, states
	case n > 0 && succeeded == n:
		return corev1.PodSucceeded, states
	case failed > 0:
		return corev1.PodFailed, states
	default:
		return corev1.PodPending, states
	}
}

// initContainerStates derives the observation of every init container of a
// pod in spec order. A native sidecar is matched in the Podman listing like an
// app container and takes its restart count from its systemd unit; a plain
// init container is derived from its systemd unit only, because quadlet runs
// it with --rm and a finished container is gone from the listing.
func initContainerStates(pod *corev1.Pod, infos []podman.ContainerInfo, unitState func(string) (*systemd.UnitState, error)) map[string]store.ContainerSyncState {
	byName := make(map[string]podman.ContainerInfo, len(infos))
	for _, ci := range infos {
		if ci.IsEphemeral() {
			continue
		}
		if name := ci.ContainerName(); name != "" {
			byName[name] = ci
		}
	}
	states := make(map[string]store.ContainerSyncState, len(pod.Spec.InitContainers))
	for _, c := range pod.Spec.InitContainers {
		var unit *systemd.UnitState
		if unitState != nil {
			if state, err := unitState(names.Host(names.KindPodContainerService, pod.Namespace, pod.Name, c.Name)); err == nil {
				unit = state
			}
		}
		if quadlet.IsNativeSidecar(c) {
			ci, ok := byName[c.Name]
			if !ok {
				states[c.Name] = store.ContainerSyncState{Phase: corev1.PodPending}
				continue
			}
			obs := podmanContainerSyncState(ci)
			if unit != nil {
				obs.RestartCount = unit.NRestarts
			}
			states[c.Name] = obs
			continue
		}
		states[c.Name] = plainInitContainerState(unit)
	}
	// A running app container also proves the plain init containers finished,
	// so the fallback is applied here as well: initContainerStates is the
	// single place that derives these observations.
	_, appStates := podmanContainerStates(pod, infos)
	initStatesCompletedByApp(pod, appStates, states)
	return states
}

// jobInitStates derives the observation of every init container of a Job in
// spec order. A Job with init containers runs as a Podman pod and its init
// units use the job-pod service names, not the Pod service names.
func jobInitStates(job *batchv1.Job, unitState func(string) (*systemd.UnitState, error)) map[string]store.ContainerSyncState {
	states := make(map[string]store.ContainerSyncState, len(job.Spec.Template.Spec.InitContainers))
	for _, c := range job.Spec.Template.Spec.InitContainers {
		var unit *systemd.UnitState
		if unitState != nil {
			if state, err := unitState(names.Host(names.KindJobPodContainerService, job.Namespace, job.Name, c.Name)); err == nil {
				unit = state
			}
		}
		states[c.Name] = plainInitContainerState(unit)
	}
	return states
}

// plainInitContainerState maps a plain init container's systemd unit to a
// container observation. Quadlet runs the unit as Type=oneshot with
// RemainAfterExit=yes: activating means it is running, active means it
// completed successfully, and failed carries the exit status. An inactive
// unit that never ran is still pending.
func plainInitContainerState(unit *systemd.UnitState) store.ContainerSyncState {
	if unit == nil {
		return store.ContainerSyncState{Phase: corev1.PodPending}
	}
	obs := store.ContainerSyncState{
		Phase:        corev1.PodPending,
		StartedAt:    unit.MainStart,
		ExitedAt:     unit.MainExit,
		RestartCount: unit.NRestarts,
	}
	switch unit.Active {
	case "activating":
		obs.Phase = corev1.PodRunning
		obs.Seen = true
	case "active":
		obs.Phase = corev1.PodSucceeded
		obs.Seen = true
	case "failed":
		obs.Phase = corev1.PodFailed
		obs.ExitCode = unit.ExitCode
		obs.Seen = true
	case "inactive":
		if unit.MainStart.IsZero() {
			return obs
		}
		switch unit.Result {
		case "success":
			obs.Phase = corev1.PodSucceeded
		case "exit-code", "signal", "core-dump", "watchdog", "timeout":
			obs.Phase = corev1.PodFailed
			obs.ExitCode = unit.ExitCode
		default:
			return obs
		}
		obs.Seen = true
	}
	return obs
}

// initProgress reports whether the pod finished initializing and whether a
// plain init container failed. A plain init container counts as finished when
// it terminated with exit 0; a native sidecar counts as finished once it has
// started, matching Kubernetes, where the next init or app container starts as
// soon as the sidecar is up. An observation from a run that started before the
// pod was created belongs to the pod this one replaced (a pod template change
// resets the pod before its units restart), so it does not count as this
// pod's initialization.
func initProgress(pod *corev1.Pod, states map[string]store.ContainerSyncState) (complete, failed bool) {
	if len(pod.Spec.InitContainers) == 0 {
		return true, false
	}
	previous := make(map[string]corev1.ContainerStatus, len(pod.Status.InitContainerStatuses))
	for _, cs := range pod.Status.InitContainerStatuses {
		previous[cs.Name] = cs
	}
	complete = true
	for _, c := range pod.Spec.InitContainers {
		obs := states[c.Name]
		if initRunPredatesPod(pod, obs) {
			// The unit still reports the previous pod's run: the init
			// container has not run for this pod yet.
			complete = false
			continue
		}
		if quadlet.IsNativeSidecar(c) {
			started := obs.Seen || obs.Phase == corev1.PodRunning ||
				obs.Phase == corev1.PodSucceeded || obs.Phase == corev1.PodFailed
			if !started {
				if cs, ok := previous[c.Name]; ok && cs.Started != nil && *cs.Started {
					started = true
				}
			}
			if !started {
				complete = false
			}
			continue
		}
		switch obs.Phase {
		case corev1.PodSucceeded:
		case corev1.PodFailed:
			failed = true
			complete = false
		default:
			complete = false
		}
	}
	return complete, failed
}

// initRunPredatesPod reports whether an init container observation belongs to
// the pod this one replaced: its run started before this pod existed. Podman
// and systemd report start times in whole seconds, hence the truncation. An
// unknown start time is treated as this pod's run, as before.
func initRunPredatesPod(pod *corev1.Pod, obs store.ContainerSyncState) bool {
	if pod.CreationTimestamp.IsZero() || obs.StartedAt.IsZero() {
		return false
	}
	return obs.StartedAt.Before(pod.CreationTimestamp.Time.Truncate(time.Second))
}

// appContainerStatesFromUnits derives the app container observation from
// their systemd units when Podman reports no container. It is the Podman pod
// equivalent of the single-container unit-state path, needed because quadlet
// runs restartPolicy Never containers with --rm: a finished container is gone
// from the listing, and only the unit still says how the run ended.
func appContainerStatesFromUnits(pod *corev1.Pod, unitState func(string) (*systemd.UnitState, error)) (corev1.PodPhase, map[string]store.ContainerSyncState) {
	states := make(map[string]store.ContainerSyncState, len(pod.Spec.Containers))
	running, succeeded, failed := 0, 0, 0
	for _, c := range pod.Spec.Containers {
		obs := store.ContainerSyncState{Phase: corev1.PodPending}
		if unitState != nil {
			if unit, err := unitState(names.Host(names.KindPodContainerService, pod.Namespace, pod.Name, c.Name)); err == nil && unit != nil {
				obs = store.ContainerSyncState{
					Phase:        unitPhase(pod, unit, nil),
					StartedAt:    unit.MainStart,
					ExitCode:     unit.ExitCode,
					Seen:         !unit.MainStart.IsZero(),
					RestartCount: unit.NRestarts,
				}
			}
		}
		states[c.Name] = obs
		switch obs.Phase {
		case corev1.PodRunning:
			running++
		case corev1.PodSucceeded:
			succeeded++
		case corev1.PodFailed:
			failed++
		}
	}
	n := len(pod.Spec.Containers)
	switch {
	case n > 0 && running == n:
		return corev1.PodRunning, states
	case n > 0 && succeeded == n:
		return corev1.PodSucceeded, states
	case failed > 0:
		return corev1.PodFailed, states
	default:
		return corev1.PodPending, states
	}
}

// initStatesCompletedByApp fills in a plain init container whose systemd unit
// says nothing about the current pod. Quadlet runs a plain init container as a
// Type=oneshot unit with RemainAfterExit=yes, so a completed run normally
// reads back as active. After a pod is recreated under the same name the unit
// may still carry the run of the pod it replaced, whose start timestamp is
// older than the new pod (previousContainer discards it), or systemd may have
// unloaded the unit entirely. No app container can start before every plain
// init container finished, so an app container that is running for this pod
// proves the init container completed even when its unit no longer says so.
// This is the Pod equivalent of the Job journal fallback.
func initStatesCompletedByApp(pod *corev1.Pod, appStates map[string]store.ContainerSyncState, initStates map[string]store.ContainerSyncState) {
	created := pod.CreationTimestamp.Time.Truncate(time.Second)
	var appStart time.Time
	for _, c := range pod.Spec.Containers {
		obs := appStates[c.Name]
		if obs.Phase != corev1.PodRunning || obs.StartedAt.IsZero() || obs.StartedAt.Before(created) {
			// A container that is not running, or whose run belongs to the
			// pod this one replaced, says nothing about this pod's init
			// containers.
			continue
		}
		if appStart.IsZero() || obs.StartedAt.Before(appStart) {
			appStart = obs.StartedAt
		}
	}
	if appStart.IsZero() {
		return
	}
	for _, c := range pod.Spec.InitContainers {
		if quadlet.IsNativeSidecar(c) {
			// A native sidecar runs for the pod's lifetime; its own
			// observation stays authoritative.
			continue
		}
		obs := initStates[c.Name]
		if obs.Seen && (obs.StartedAt.IsZero() || !obs.StartedAt.Before(created)) {
			continue
		}
		initStates[c.Name] = store.ContainerSyncState{
			Phase:     corev1.PodSucceeded,
			Seen:      true,
			StartedAt: appStart,
			ExitedAt:  appStart,
		}
	}
}

// podShapeStates combines the app container observation with init progress.
// The pod stays Pending while any init container has not finished, and a
// failed plain init container makes the pod Failed only when restartPolicy
// Never means systemd will not retry it.
func podShapeStates(pod *corev1.Pod, infos []podman.ContainerInfo, initStates map[string]store.ContainerSyncState) (corev1.PodPhase, map[string]store.ContainerSyncState) {
	phase, states := podmanContainerStates(pod, infos)
	if initStates == nil {
		initStates = make(map[string]store.ContainerSyncState, len(pod.Spec.InitContainers))
	}
	initStatesCompletedByApp(pod, states, initStates)
	complete, failed := initProgress(pod, initStates)
	if complete {
		return phase, states
	}
	// No app container can have started before every init container
	// finished: Kubernetes reports each of them waiting with reason
	// PodInitializing, not started and not ready, so kubectl's READY count
	// stays 0/N (native sidecars appear under initContainerStatuses only).
	for _, c := range pod.Spec.Containers {
		states[c.Name] = store.ContainerSyncState{Phase: corev1.PodPending, Initializing: true}
	}
	if failed && pod.Spec.RestartPolicy == corev1.RestartPolicyNever {
		return corev1.PodFailed, states
	}
	return corev1.PodPending, states
}

func podmanStateToPhase(state string, exitCode int) corev1.PodPhase {
	switch state {
	case "running":
		return corev1.PodRunning
	case "exited", "stopped":
		if exitCode == 0 {
			return corev1.PodSucceeded
		}
		return corev1.PodFailed
	default:
		return corev1.PodPending
	}
}

// servablePods maps namespace -> names of pods that can be a backend: the
// same rule serviceBackendTargets applies (a terminal pod is out of rotation).
func servablePods(pods []*corev1.Pod) map[string]map[string]bool {
	out := make(map[string]map[string]bool)
	for _, p := range pods {
		if !svcnet.PodReady(p) {
			continue
		}
		if out[p.Namespace] == nil {
			out[p.Namespace] = make(map[string]bool)
		}
		out[p.Namespace][p.Name] = true
	}
	return out
}

// changedNamespaces lists, sorted, the namespaces whose servable pod set
// differs between before and after.
func changedNamespaces(before, after map[string]map[string]bool) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(ns string) {
		if !seen[ns] {
			seen[ns] = true
			out = append(out, ns)
		}
	}
	for ns, b := range before {
		a := after[ns]
		if len(a) != len(b) {
			add(ns)
			continue
		}
		for name := range b {
			if !a[name] {
				add(ns)
				break
			}
		}
	}
	for ns := range after {
		if _, ok := before[ns]; !ok {
			add(ns)
		}
	}
	sort.Strings(out)
	return out
}
