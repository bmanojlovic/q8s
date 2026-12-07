package svcnet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"golang.org/x/sys/unix"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"q8s/internal/fsutil"
)

// Command is one host command the applier runs. Stdin is fed to the process
// unchanged; the nft ruleset is never interpolated into a shell command.
type Command struct {
	Name  string
	Args  []string
	Stdin string
}

// Runner runs one Command. Tests replace it with a fake that records calls.
type Runner interface {
	Run(ctx context.Context, command Command) ([]byte, error)
}

// ApplierConfig configures one Applier. The zero value is a rootful applier
// with the production exec runner and the rootful aardvark directory.
type ApplierConfig struct {
	Rootless    bool
	AardvarkDir string
	Runner      Runner
	// Signal sends SIGHUP to an aardvark-dns pid. Nil uses syscall.Kill.
	Signal func(pid int) error
	// Logf receives non-fatal messages. Nil discards them.
	Logf func(format string, args ...interface{})
	// SysClassNet is the sysfs class/net directory used for bridge hairpin
	// ports. Empty uses /sys/class/net; tests point it at a temporary tree.
	SysClassNet string
}

// SetNetnsRecreatedHook sets the callback run when a rootless apply finds the
// q8s table missing in an existing network namespace. The callback must not
// block: the applier holds its own mutex while calling it.
func (a *Applier) SetNetnsRecreatedHook(fn func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.netnsRecreated = fn
}

// Applier owns the nftables table and the q8s lines in the aardvark-dns
// files. One Applier serializes every apply, so q8s never runs two nft
// transactions or rewrites an aardvark file concurrently.
type Applier struct {
	rootless    bool
	aardvarkDir string
	sysClassNet string
	runner      Runner
	signal      func(pid int) error
	logf        func(format string, args ...interface{})

	mu           sync.Mutex
	lastRules    string
	legacy       bool
	sysctlsSet   bool
	rulesApplied bool
	// netnsRecreated is called when the q8s table is missing in an existing
	// rootless netns, which means the netns was recreated and everything
	// holding a socket inside it is gone.
	netnsRecreated func()
	// bridges caches the bridge name of a namespace network for full applies,
	// so the periodic sync pass does not run podman for every namespace.
	bridges map[string]string
}

// NewApplier builds an Applier and fills in the production defaults.
func NewApplier(cfg ApplierConfig) *Applier {
	applier := &Applier{
		rootless:    cfg.Rootless,
		aardvarkDir: cfg.AardvarkDir,
		sysClassNet: cfg.SysClassNet,
		runner:      cfg.Runner,
		signal:      cfg.Signal,
		logf:        cfg.Logf,
	}
	if applier.aardvarkDir == "" {
		applier.aardvarkDir = DefaultAardvarkDir(cfg.Rootless)
	}
	if applier.sysClassNet == "" {
		applier.sysClassNet = "/sys/class/net"
	}
	if applier.runner == nil {
		applier.runner = execRunner{}
	}
	if applier.signal == nil {
		applier.signal = func(pid int) error { return syscall.Kill(pid, syscall.SIGHUP) }
	}
	return applier
}

// DefaultAardvarkDir returns podman's aardvark-dns directory for this mode.
func DefaultAardvarkDir(rootless bool) string {
	if !rootless {
		return "/run/containers/networks/aardvark-dns"
	}
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if runtimeDir == "" {
		runtimeDir = fmt.Sprintf("/run/user/%d", os.Getuid())
	}
	return filepath.Join(runtimeDir, "containers", "networks", "aardvark-dns")
}

// Apply renders and applies the complete plan. The nftables table is replaced
// only when its text changed or the table is missing; aardvark files are
// rewritten only when their content changes.
func (a *Applier) Apply(ctx context.Context, plan *Plan) error {
	return a.apply(ctx, plan, "")
}

// ApplyNamespace is Apply with the DNS step limited to one namespace. The
// nftables table is global, so it is still rendered from the complete plan.
// This is what a pod's post hook uses: it only has to refresh its own
// namespace's records, without rewriting every other namespace's file.
func (a *Applier) ApplyNamespace(ctx context.Context, plan *Plan, namespace string) error {
	if namespace == "" {
		return fmt.Errorf("service network namespace is required")
	}
	return a.apply(ctx, plan, namespace)
}

func (a *Applier) apply(ctx context.Context, plan *Plan, namespace string) error {
	if plan == nil {
		plan = &Plan{Namespaces: map[string]*Namespace{}}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.applyRules(ctx, plan); err != nil {
		return err
	}
	if err := a.applyHairpin(ctx, plan, namespace); err != nil {
		return err
	}
	return a.applyDNS(ctx, plan, namespace)
}

// applyHairpin makes a pod reach its own Service through the namespace bridge
// rootful. With bridge netfilter enabled the DNATed packet has to leave the
// bridge through the port it arrived on, which a Linux bridge only does when
// hairpin_mode is set on that port. Rootless disables bridge netfilter in its
// own netns instead and never touches a bridge here.
func (a *Applier) applyHairpin(ctx context.Context, plan *Plan, namespace string) error {
	if a.rootless {
		return nil
	}
	if namespace != "" {
		return a.setNamespaceHairpin(ctx, namespace, true)
	}
	for _, name := range plan.NamespaceNames() {
		if err := a.setNamespaceHairpin(ctx, name, false); err != nil {
			return err
		}
	}
	return nil
}

// setNamespaceHairpin sets hairpin_mode on the ports of one namespace's
// bridge. fresh ignores the bridge cache; a scoped apply always looks the
// bridge up, while a full apply reuses the name from an earlier one.
func (a *Applier) setNamespaceHairpin(ctx context.Context, namespace string, fresh bool) error {
	bridge := ""
	if !fresh {
		bridge = a.bridges[namespace]
	}
	if bridge == "" {
		name, err := a.namespaceBridge(ctx, namespace)
		if err != nil {
			// The network may not exist yet (no pod has started in the
			// namespace). A later apply retries; this is never fatal.
			if a.logf != nil {
				a.logf("service network: bridge for namespace %s: %v", namespace, err)
			}
			return nil
		}
		if name == "" {
			return nil
		}
		if a.bridges == nil {
			a.bridges = make(map[string]string)
		}
		a.bridges[namespace] = name
		bridge = name
	}
	missing, err := a.setBridgeHairpin(bridge)
	if err != nil {
		return fmt.Errorf("set hairpin mode on bridge %s: %w", bridge, err)
	}
	if missing {
		// The namespace network was re-created with another bridge name.
		// Forget the cached name and look it up on the next apply.
		delete(a.bridges, namespace)
	}
	return nil
}

// namespaceBridge asks podman for the bridge interface of q8s-<namespace>.
func (a *Applier) namespaceBridge(ctx context.Context, namespace string) (string, error) {
	network := "q8s-" + namespace
	out, err := a.run(ctx, Command{
		Name: "podman",
		Args: []string{"network", "inspect", network, "--format", "{{.NetworkInterface}}"},
	})
	if err != nil {
		return "", err
	}
	bridge := strings.TrimSpace(string(out))
	if bridge == "" {
		return "", nil
	}
	if bridge == "." || bridge == ".." || strings.ContainsAny(bridge, "/\\ \t\n") {
		return "", fmt.Errorf("podman reported invalid bridge name %q for network %s", bridge, network)
	}
	return bridge, nil
}

// setBridgeHairpin sets hairpin_mode=1 on every existing port of bridge. It
// reports whether the bridge directory is missing, and never treats a missing
// bridge or a missing hairpin_mode file as an error: the namespace may have no
// pods yet.
func (a *Applier) setBridgeHairpin(bridge string) (bool, error) {
	brif := filepath.Join(a.sysClassNet, bridge, "brif")
	entries, err := os.ReadDir(brif)
	if os.IsNotExist(err) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %s: %w", brif, err)
	}
	for _, entry := range entries {
		path := filepath.Join(brif, entry.Name(), "hairpin_mode")
		current, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("read %s: %w", path, err)
		}
		if strings.TrimSpace(string(current)) == "1" {
			continue
		}
		if err := os.WriteFile(path, []byte("1"), 0); err != nil {
			if os.IsNotExist(err) {
				// The port disappeared between the read and the write.
				continue
			}
			return false, fmt.Errorf("write %s: %w", path, err)
		}
	}
	return false, nil
}

var errMissingRootlessNetns = errors.New("rootless network namespace does not exist")

func (a *Applier) applyRules(ctx context.Context, plan *Plan) error {
	useDestroy := !a.legacy
	text := RenderRuleset(plan, useDestroy)
	if a.rulesApplied && text == a.lastRules {
		missing, err := a.tableMissing(ctx)
		if errors.Is(err, errMissingRootlessNetns) {
			return nil
		}
		if err != nil {
			if a.logf != nil {
				a.logf("service network: check nft table: %v", err)
			}
			missing = true
		}
		if !missing {
			return nil
		}
		if a.rootless && a.netnsRecreated != nil {
			// The table is gone but the netns exists: the namespace was
			// recreated, and anything started inside the old one is dead.
			a.netnsRecreated()
		}
	}
	if a.rootless && !a.sysctlsSet {
		if err := a.setBridgeSysctls(ctx); err != nil {
			if isMissingRootlessNetns(err) {
				return nil
			}
			return fmt.Errorf("set bridge nf sysctls in the rootless netns: %w", err)
		}
		a.sysctlsSet = true
	}
	if err := a.runNft(ctx, text); err != nil {
		if isMissingRootlessNetns(err) {
			return nil
		}
		if !a.legacy && destroyUnsupported(err) {
			legacyText := RenderRuleset(plan, false)
			if legacyErr := a.runNft(ctx, legacyText); legacyErr != nil {
				if isMissingRootlessNetns(legacyErr) {
					return nil
				}
				return fmt.Errorf("apply service network rules: %w (destroy fallback: %v)", err, legacyErr)
			}
			a.legacy = true
			a.lastRules = legacyText
			a.rulesApplied = true
			return nil
		}
		return fmt.Errorf("apply service network rules: %w", err)
	}
	a.lastRules = text
	a.rulesApplied = true
	return nil
}

// tableMissing returns true when `nft list table inet q8s` fails. A missing
// rootless netns is reported separately so the caller can skip silently: there
// is nothing to apply before the first container runs.
func (a *Applier) tableMissing(ctx context.Context) (bool, error) {
	command := a.nftCommand("list", "table", "inet", "q8s")
	if _, err := a.run(ctx, command); err != nil {
		if isMissingRootlessNetns(err) {
			return true, errMissingRootlessNetns
		}
		return true, nil
	}
	return false, nil
}

func (a *Applier) runNft(ctx context.Context, text string) error {
	command := a.nftCommand("-f", "-")
	command.Stdin = text
	_, err := a.run(ctx, command)
	return err
}

func (a *Applier) nftCommand(args ...string) Command {
	nft := nftPathFunc()
	if a.rootless {
		return Command{
			Name: "podman",
			Args: append([]string{"unshare", "--rootless-netns", nft}, args...),
		}
	}
	return Command{Name: nft, Args: append([]string(nil), args...)}
}

// nftPathFunc is nftPath; tests replace it to stay independent of the host.
var nftPathFunc = nftPath

// nftPath is the absolute path of nft. A user service's PATH often lacks the
// sbin directories, and inside `podman unshare` a bare "nft" then fails with
// "executable file not found", which must never pass for a missing netns.
func nftPath() string {
	if p, err := exec.LookPath("nft"); err == nil {
		if abs, err := filepath.Abs(p); err == nil {
			return abs
		}
	}
	for _, p := range []string{"/usr/sbin/nft", "/sbin/nft", "/usr/bin/nft"} {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	return "nft"
}

// setBridgeSysctls turns off bridge netfilter calls in the rootless netns,
// once per Applier. With them enabled, traffic between pods on one bridge is
// run through netfilter at layer 2 and hairpin needs `hairpin on` on every
// veth; with them off the bridge keeps out of the way, as the design requires.
func (a *Applier) setBridgeSysctls(ctx context.Context) error {
	if !a.rootless {
		return nil
	}
	const script = "echo 0 > /proc/sys/net/bridge/bridge-nf-call-iptables; echo 0 > /proc/sys/net/bridge/bridge-nf-call-ip6tables"
	_, err := a.run(ctx, Command{
		Name: "podman",
		Args: []string{"unshare", "--rootless-netns", "sh", "-c", script},
	})
	if err != nil && bridgeSysctlsAbsent(err) {
		// br_netfilter is not loaded, so the sysctls do not exist and call
		// into netfilter from the bridge is already off.
		return nil
	}
	return err
}

func bridgeSysctlsAbsent(err error) bool {
	if err == nil {
		return false
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "/proc/sys/net/bridge") &&
		(strings.Contains(text, "no such file") || strings.Contains(text, "not found"))
}

func (a *Applier) run(ctx context.Context, command Command) ([]byte, error) {
	return a.runner.Run(ctx, command)
}

// applyDNS rewrites the q8s lines of one aardvark file, or of every existing
// q8s-<namespace> file when scope is empty. A file that does not exist is
// skipped: the network has no running container and a later hook post or sync
// pass will create it.
func (a *Applier) applyDNS(ctx context.Context, plan *Plan, scope string) error {
	if a.aardvarkDir == "" {
		return nil
	}
	unlock, err := a.lockAardvark()
	if err != nil {
		return err
	}
	defer unlock()
	if scope != "" {
		if strings.ContainsAny(scope, `/\`) || scope == "." || scope == ".." {
			return fmt.Errorf("invalid namespace %q", scope)
		}
		path := filepath.Join(a.aardvarkDir, "q8s-"+scope)
		var records []DNSRecord
		if ns := plan.Namespaces[scope]; ns != nil {
			records = ns.DNSRecords()
		}
		changed, err := a.rewriteDNSFile(path, records)
		if err != nil {
			return err
		}
		if changed {
			return a.signalAardvark()
		}
		return nil
	}

	entries, err := os.ReadDir(a.aardvarkDir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read aardvark directory %s: %w", a.aardvarkDir, err)
	}
	changed := false
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		namespace, ok := strings.CutPrefix(name, "q8s-")
		if !ok || namespace == "" {
			continue
		}
		var records []DNSRecord
		if ns := plan.Namespaces[namespace]; ns != nil {
			records = ns.DNSRecords()
		}
		wrote, err := a.rewriteDNSFile(filepath.Join(a.aardvarkDir, name), records)
		if err != nil {
			return err
		}
		if wrote {
			changed = true
		}
	}
	if changed {
		return a.signalAardvark()
	}
	return nil
}

func (a *Applier) rewriteDNSFile(path string, records []DNSRecord) (bool, error) {
	existing, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		// netavark creates the file with the first container on the network
		// and removes it with the last one; q8s never creates it.
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read aardvark file %s: %w", path, err)
	}
	updated := RewriteAardvark(existing, records)
	if !hasContainerLines(updated) {
		// No container is on the network any more (the namespace was deleted
		// or its last pod stopped): the file is left over, typically written
		// back by an apply that raced netavark's removal. aardvark-dns would
		// keep trying to serve its gateway, and a new network that reuses the
		// subnet would get this file's records instead of its own.
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return false, fmt.Errorf("remove stale aardvark file %s: %w", path, err)
		}
		return true, nil
	}
	if bytes.Equal(existing, updated) {
		return false, nil
	}
	mode := os.FileMode(0644)
	if info, statErr := os.Stat(path); statErr == nil {
		mode = info.Mode().Perm()
	}
	if err := fsutil.WriteFileAtomic(path, updated, mode); err != nil {
		return false, fmt.Errorf("write aardvark file %s: %w", path, err)
	}
	return true, nil
}

// aardvarkLockWait bounds how long an apply waits for netavark's lock.
const aardvarkLockWait = 5 * time.Second

// lockAardvark takes netavark's exclusive lock on the aardvark configuration
// (aardvark.lock next to the aardvark-dns directory, a flock), so a q8s
// rewrite never interleaves with netavark adding or removing a container's
// line or the whole file. The returned function releases it.
func (a *Applier) lockAardvark() (func(), error) {
	path := filepath.Join(filepath.Dir(a.aardvarkDir), "aardvark.lock")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0644)
	if err != nil {
		if os.IsNotExist(err) {
			// No network directory yet: nothing to lock against.
			return func() {}, nil
		}
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	// netavark holds the lock only while it edits the files; never wait
	// for it indefinitely. A busy lock fails this pass, and the next apply
	// (the periodic sync pass at the latest) tries again.
	deadline := time.Now().Add(aardvarkLockWait)
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			break
		}
		if err != unix.EWOULDBLOCK || time.Now().After(deadline) {
			f.Close()
			return nil, fmt.Errorf("lock %s: %w", path, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	return func() {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		f.Close()
	}, nil
}

func (a *Applier) signalAardvark() error {
	path := filepath.Join(a.aardvarkDir, "aardvark.pid")
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return fmt.Errorf("invalid aardvark pid in %s", path)
	}
	if err := a.signal(pid); err != nil {
		if errors.Is(err, syscall.ESRCH) || errors.Is(err, os.ErrProcessDone) {
			return nil
		}
		return fmt.Errorf("signal aardvark pid %d: %w", pid, err)
	}
	return nil
}

// isMissingRootlessNetns recognises podman's error when no rootless network
// namespace exists yet. In that case there is nothing to apply: the first
// container start (or its post hook) creates the namespace and applies again.
// commandError keeps a failed command's stderr apart from its command line,
// so classifying the failure never matches words of the command itself (its
// "--rootless-netns" argument made every failure look like a missing netns).
type commandError struct {
	cmd    string
	err    error
	stderr string
}

func (e *commandError) Error() string {
	if e.stderr == "" {
		return fmt.Sprintf("%s: %v", e.cmd, e.err)
	}
	return fmt.Sprintf("%s: %v: %s", e.cmd, e.err, e.stderr)
}

func (e *commandError) Unwrap() error { return e.err }

func isMissingRootlessNetns(err error) bool {
	if err == nil {
		return false
	}
	text := strings.ToLower(err.Error())
	var ce *commandError
	if errors.As(err, &ce) {
		text = strings.ToLower(ce.stderr)
	}
	if strings.Contains(text, "rootless netns") || strings.Contains(text, "rootless-netns") {
		return true
	}
	if strings.Contains(text, "netns") && (strings.Contains(text, "not found") || strings.Contains(text, "does not exist") || strings.Contains(text, "no such")) {
		return true
	}
	return false
}

func destroyUnsupported(err error) bool {
	if err == nil {
		return false
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "destroy") &&
		(strings.Contains(text, "unknown") || strings.Contains(text, "syntax") ||
			strings.Contains(text, "unexpected") || strings.Contains(text, "not supported"))
}

// execRunner is the production Runner.
type execRunner struct{}

func (execRunner) Run(ctx context.Context, command Command) ([]byte, error) {
	cmd := exec.CommandContext(ctx, command.Name, command.Args...)
	if command.Stdin != "" {
		cmd.Stdin = strings.NewReader(command.Stdin)
	}
	out, err := cmd.CombinedOutput()
	if err == nil {
		return out, nil
	}
	detail := strings.TrimSpace(string(out))
	if detail == "" {
		return out, &commandError{cmd: command.Name + " " + strings.Join(command.Args, " "), err: err}
	}
	return out, &commandError{cmd: command.Name + " " + strings.Join(command.Args, " "), err: err, stderr: detail}
}
