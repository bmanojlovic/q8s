package main

import (
	"fmt"
	"os"
)

const installUsage = `Usage: q8s install [flags]

Generates certificates, creates directories and installs the systemd units.

Flags:
  --name <name>        Cluster/context name for kubeconfig (default: hostname)
  --san-ip <ip>        Add extra IP to server certificate SAN
  --san-dns <name>     Add extra DNS name to server certificate SAN
  --server <url>       Server URL for kubeconfig (default: https://localhost:{port})
  --service-cidr <cidr> IPv4 range for Service ClusterIPs (default: 172.30.0.0/16)
  --host-gateway-ip <ip> Address rootless pods use to reach the host (default: 169.254.1.2)
  --pod-security-default <level>  Pod Security default for namespaces without labels:
                       privileged, baseline or restricted (default: baseline)
  --reissue-server-cert  Re-issue the server certificate, keeping the CA and keys
  --rotate-ca          Replace the CA and every certificate (invalidates kubeconfigs)
  -h, --help
`

const uninstallUsage = `Usage: q8s uninstall [--yes] [--purge]

Stops q8s and removes its systemd units, quadlet files and Podman objects.
Podman volumes are kept. Without --purge the data directory keeps store.json
and store.json.bak so 'q8s install && q8s serve' can restore the resources.

Flags:
  --yes     Do not ask for confirmation
  --purge   Remove the whole data directory as well
  -h, --help
`

const statusUsage = `Usage: q8s status

Shows whether the q8s socket and API server are active and the API port is
reachable. Exits 1 when q8s.socket is not active.
`

const doctorUsage = `Usage: q8s doctor [--json]

Reports what this host gives q8s workloads and what it does not.
Read-only for the host: sample units go to private temp dirs only and
no container is started.

Flags:
  --json   Print the report as JSON
  -h, --help
`

const migrateNamesUsage = `Usage: q8s migrate-names [--dry-run] [--to-legacy]

Migrates the host artifacts of stored objects to the new generated names.

Flags:
  --dry-run    Print what the startup migration would stop, remove and start
  --to-legacy  Remove the new-format artifacts so the previous release can run
  -h, --help
`

const startUsage = `Usage: q8s start

Starts q8s.socket so q8s begins accepting connections.
`

const stopUsage = `Usage: q8s stop

Stops q8s.socket and the q8s API server.
`

const enableUsage = `Usage: q8s enable

Enables q8s.socket and starts it now, so q8s comes back on boot.
`

const disableUsage = `Usage: q8s disable

Stops q8s.socket and removes it from boot.
`

const serveUsage = `Usage: q8s serve

Runs the q8s API server in the foreground. It is normally started by
systemd through q8s.socket.
`

const kubeconfigUsage = `Usage: q8s kubeconfig [flags]

Without --user, prints the administrator kubeconfig created by q8s install.

Flags:
  --name NAME            Cluster and context name (default: the name from q8s install)
  --server URL           Server URL (default: the URL from q8s install)
  --user NAME            Issue a client certificate and kubeconfig for NAME
  --group GROUP          Add GROUP to the certificate; repeat for several groups
  --days N               Certificate lifetime in days (default 365, max 3650)
  --revoke NAME          Refuse future requests from certificate user NAME
  --revoke-serial HEX    Refuse future requests from certificate serial HEX
  --revoked              List revoked users and serials
`

const hookUsage = `Usage: q8s hook pre|post|prestop|poststart

Runs one hook of the q8s unit this command runs in. systemd calls it from
ExecStartPre, ExecStartPost and ExecStop; running it by hand outside a q8s
unit fails because the server cannot identify the caller.

The socket is $XDG_RUNTIME_DIR/q8s/hook.sock (rootless) or
/run/q8s/hook.sock (rootful). pre exits 1 when q8s cannot be reached. post and
prestop warn and exit 0 on any failure. poststart exits 1 when the hook fails,
which fails the unit start as a failed postStart hook does in Kubernetes.
`

const svcProxyUsage = `Usage: q8s svc-proxy --socket <path>

Runs the rootless Service proxy helper. q8s serve starts it inside the
rootless network namespace and hands it the host listeners over the unix
socket; running it by hand has no effect.
`

const credentialUsage = `Usage: q8s credential

Prints the ExecCredential for the service account of the pod this command
runs in. q8s serve writes a kubeconfig that invokes it; running it outside a
q8s pod fails.

The socket is $Q8S_WORKLOAD_SOCKET if set, else the first that exists of
/var/run/q8s/sock/sa.sock, /var/run/q8s/workload/sock/sa.sock and
/var/run/q8s/workload/sa.sock.
`

// command is one q8s subcommand. The table below is both the dispatcher and
// the source of the usage texts printUsage lists, so a command cannot be
// added without a usage entry.
type command struct {
	name    string
	summary string
	usage   string
	run     func()
	// hidden commands are dispatched but not listed by printUsage.
	hidden bool
}

var commands = []command{
	{name: "serve", summary: "Run the q8s API server (used by systemd)", usage: serveUsage, run: cmdServe},
	{name: "install", summary: "Generate certs, create dirs, install systemd units", usage: installUsage, run: cmdInstall},
	{name: "uninstall", summary: "Remove q8s installation", usage: uninstallUsage, run: cmdUninstall},
	{name: "status", summary: "Show q8s server status and connectivity", usage: statusUsage, run: cmdStatus},
	{name: "doctor", summary: "Report host capabilities and limits for workloads (read-only)", usage: doctorUsage, run: cmdDoctor},
	{name: "migrate-names", summary: "Migrate host artifacts to the new generated names, or roll back", usage: migrateNamesUsage, run: cmdMigrateNames},
	{name: "start", summary: "Start the q8s socket (begin accepting connections)", usage: startUsage, run: cmdStart},
	{name: "stop", summary: "Stop the q8s socket and API server", usage: stopUsage, run: cmdStop},
	{name: "enable", summary: "Enable and start q8s socket on boot", usage: enableUsage, run: cmdEnable},
	{name: "disable", summary: "Disable q8s socket (stop and remove from boot)", usage: disableUsage, run: cmdDisable},
	{name: "kubeconfig", summary: "Print a kubeconfig file for this q8s instance", usage: kubeconfigUsage, run: cmdKubeconfig},
	{name: "credential", summary: "Print the service account ExecCredential for this pod", usage: credentialUsage, run: cmdCredential},
	{name: "hook", summary: "Run a pre, post, prestop or poststart hook of this q8s unit (used by systemd)", usage: hookUsage, run: cmdHook},
	{name: "svc-proxy", summary: "Run the rootless Service proxy helper (used by q8s serve)", usage: svcProxyUsage, run: cmdSvcProxy, hidden: true},
	{name: "volume-ownership", summary: "Apply fsGroup ownership to a volume directory (used under podman unshare)", usage: volumeOwnershipUsage, run: cmdVolumeOwnership, hidden: true},
}

func commandFor(name string) (command, bool) {
	for _, c := range commands {
		if c.name == name {
			return c, true
		}
	}
	return command{}, false
}

// usageFor returns the usage text of one subcommand.
func usageFor(name string) (string, bool) {
	c, ok := commandFor(name)
	if !ok {
		return "", false
	}
	return c.usage, true
}

// helpRequested reports whether -h or --help appears after the subcommand.
func helpRequested(args []string) bool {
	for _, arg := range args {
		if arg == "-h" || arg == "--help" {
			return true
		}
	}
	return false
}

func printUsage() {
	fmt.Println("Usage: q8s <command>")
	fmt.Println()
	fmt.Println("Commands:")
	for _, c := range commands {
		if c.hidden {
			continue
		}
		gap := ""
		if len(c.name) >= 11 {
			gap = "  "
		}
		fmt.Printf("  %-11s%s%s\n", c.name, gap, c.summary)
	}
}

// requireNoArguments refuses any argument of a subcommand that takes none.
func requireNoArguments(usage string, args []string) {
	if len(args) == 0 {
		return
	}
	for _, arg := range args {
		fmt.Fprintf(os.Stderr, "unknown argument %q\n", arg)
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
}
