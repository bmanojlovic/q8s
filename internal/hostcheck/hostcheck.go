// Package hostcheck inspects what the local host gives q8s workloads and
// reports it in plain words. The checks are read-only: every host access goes
// through Env, and the only external commands they may run are podman version,
// podman info, podman volume ls, podman network ls, podman network inspect,
// nft --version, systemctl (rootful, for firewalld state), (rootless)
// loginctl via install.LingerEnabled, and the installed quadlet generator in
// dry-run mode for the feature checks.
//
// The one writer of host state is EnsureContainersRange, which appends the
// subordinate id range podman's --userns=auto needs. Rootful `q8s serve` calls
// it before rendering units, the way kubelet prepares the host it owns.
//
// The feature checks are the one exception to the read-only rule: they write
// sample quadlet files to private temp dirs and run the installed quadlet
// generator with QUADLET_UNIT_DIRS pointing at one of them. The generator runs
// in dry-run mode, so it neither writes a unit nor talks to systemd, and every
// temp dir is removed before the check returns.
//
// The package is deliberately independent of cmd/q8s so the same checks can be
// reused at `q8s serve` startup, for example to decide whether pods default to
// UserNS=auto.
package hostcheck

import (
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"q8s/internal/names"
	"q8s/internal/podman"
	"q8s/internal/quadlet"
	"q8s/internal/servicecidr"
	"q8s/internal/store"
	"q8s/internal/svcnet"
)

type Status string

const (
	StatusOK   Status = "ok"
	StatusInfo Status = "info"
	StatusWarn Status = "warn"
	StatusFail Status = "fail"
)

type Check struct {
	ID     string `json:"id"` // stable, kebab-case, e.g. "userns"
	Title  string `json:"title"`
	Status Status `json:"status"`
	Detail string `json:"detail"`         // what was found, facts and values
	Gain   string `json:"gain,omitempty"` // what the workloads get
	Loss   string `json:"loss,omitempty"` // what they lose / the risk
	Fix    string `json:"fix,omitempty"`  // exact command(s) to fix it
}

type Report struct {
	Mode    string        `json:"mode"`   // "rootful" | "rootless"
	Podman  string        `json:"podman"` // version string, "" if not found
	Kernel  string        `json:"kernel"` // uname release
	Checks  []Check       `json:"checks"`
	Summary []SummaryLine `json:"summary"`
}

type SummaryLine struct {
	Topic string `json:"topic"` // "isolation" | "limits" | "networking" | "persistence" | "certificates"
	Text  string `json:"text"`
}

// Env abstracts every host access so tests run with fakes.
type Env struct {
	Rootful  bool
	UID      int
	User     string // login name, for /etc/subuid lookup in rootless
	Kernel   string // uname -r
	ReadFile func(path string) ([]byte, error)
	ReadDir  func(path string) ([]os.DirEntry, error)
	Command  func(name string, args ...string) ([]byte, error) // stdout only
	FSType   func(path string) (string, error)                 // "ext4","xfs","btrfs","tmpfs","overlay","zfs","nfs","other:0x..."
	Writable func(path string) bool
	// DiskFree reports free bytes and the required free bytes for a path,
	// using the same thresholds as the API server's write guard. Optional:
	// nil means the check reports that it could not inspect the host.
	DiskFree func(path string) (free, need uint64, err error)
	Linger   func() (bool, error) // rootless only
	// Stat reports whether a path exists. Optional: nil uses os.Stat.
	Stat func(path string) (os.FileInfo, error)
	// Access reports whether the current user can open path read-write.
	// Optional: nil means the access check is skipped.
	Access func(path string) bool
	// NetworkSubnet reports the first IPv4 subnet of a podman network.
	// Optional: nil uses podman.NetworkSubnet.
	NetworkSubnet func(name string) (string, error)
	// NetworkDNS reports the DNS servers configured on a podman network.
	// Optional: nil runs `podman network inspect` through Command.
	NetworkDNS func(name string) ([]string, error)
	// QuadletDryRun runs the installed quadlet generator read-only against
	// dir and returns its combined stdout and stderr. It must return
	// ErrQuadletNotFound (or an os.ErrNotExist error) when no generator binary
	// exists. Optional: nil means the generator is unavailable and the feature
	// checks report that once.
	QuadletDryRun func(dir string) (output string, err error)
	Now           time.Time
	Dirs          Dirs
}

type Dirs struct{ Data, Quadlet, Config, Secret, Systemd, Traefik string }

const (
	subUIDPath = "/etc/subuid"
	subGIDPath = "/etc/subgid"

	// minSubIDCount is the smallest range worth handing to a user namespace.
	// 65536 ids is the conventional minimum for a single container image.
	minSubIDCount = 65536

	// rootlessSubIDRange is a placeholder range for rootless usermod fixes.
	rootlessSubIDRange = "100000-165535"
)

// largeSubIDRange is the range suggested for the rootful 'containers' entry.
// It is deliberately high to avoid colliding with login users. Derived from
// the constants so the doctor fix and subid.go cannot drift apart.
var largeSubIDRange = fmt.Sprintf("%d:%d", ContainersRangeStart, ContainersRangeCount)

func (e Env) readFile(path string) ([]byte, error) {
	if e.ReadFile == nil {
		return nil, fmt.Errorf("no file reader")
	}
	return e.ReadFile(path)
}

func (e Env) readDir(path string) ([]os.DirEntry, error) {
	if e.ReadDir == nil {
		// Unlike the other host hooks, a directory listing has no useful
		// fake default. Callers that only need the read-only store can leave
		// it nil and still get the real listing, which is what `q8s doctor`
		// uses.
		return os.ReadDir(path)
	}
	return e.ReadDir(path)
}

func (e Env) command(name string, args ...string) ([]byte, error) {
	if e.Command == nil {
		return nil, fmt.Errorf("no command runner")
	}
	return e.Command(name, args...)
}

func (e Env) fsType(path string) (string, error) {
	if e.FSType == nil {
		return "", fmt.Errorf("no statfs")
	}
	return e.FSType(path)
}

func (e Env) writable(path string) bool {
	if e.Writable == nil {
		return false
	}
	return e.Writable(path)
}

func (e Env) lingerEnabled() (bool, error) {
	if e.Linger == nil {
		return false, fmt.Errorf("no loginctl")
	}
	return e.Linger()
}

func (e Env) stat(path string) (os.FileInfo, error) {
	if e.Stat == nil {
		return os.Stat(path)
	}
	return e.Stat(path)
}

func (e Env) accessible(path string) (bool, bool) {
	if e.Access == nil {
		return true, false
	}
	return e.Access(path), true
}

func (e Env) networkSubnet(name string) (string, error) {
	if e.NetworkSubnet == nil {
		return podman.NetworkSubnet(name)
	}
	return e.NetworkSubnet(name)
}

func (e Env) networkDNS(name string) ([]string, error) {
	if e.NetworkDNS != nil {
		return e.NetworkDNS(name)
	}
	out, err := e.command("podman", "network", "inspect", "--format", "json", name)
	if err != nil {
		return nil, err
	}
	return parseNetworkDNSServers(out)
}

// Run performs every check in a fixed order and derives the five-topic summary.
// It never mutates host state.
func Run(env Env) Report {
	// Traefik always lives under the data directory. Deriving it here keeps
	// callers honest even when they only fill in Dirs.Data.
	if env.Dirs.Traefik == "" && env.Dirs.Data != "" {
		env.Dirs.Traefik = filepath.Join(env.Dirs.Data, "traefik")
	}

	r := Report{Mode: "rootless", Kernel: env.Kernel}
	if env.Rootful {
		r.Mode = "rootful"
	}

	podmanCheck, podmanVersion := checkPodman(env)
	r.Podman = podmanVersion
	r.Checks = append(r.Checks, podmanCheck)
	r.Checks = append(r.Checks, checkKernel(env))
	r.Checks = append(r.Checks, checkUserNS(env))
	r.Checks = append(r.Checks, checkIDMap(env))

	// Linger only exists as a concept for systemd user units. In rootful mode
	// the units live in the system manager and survive logout on their own, so
	// emitting a linger check would only confuse the operator.
	if !env.Rootful {
		r.Checks = append(r.Checks, checkLinger(env))
	}

	r.Checks = append(r.Checks, checkCgroups(env))
	r.Checks = append(r.Checks, checkNetwork(env))
	r.Checks = append(r.Checks, checkServiceCIDR(env))
	r.Checks = append(r.Checks, checkNFT(env))
	// Rootless hostNetwork pods reach Services through host listeners the
	// q8s user has to bind; rootful binds as root and has no port limit.
	if !env.Rootful {
		r.Checks = append(r.Checks, checkHostNetworkProxyPorts(env))
	}
	// Rootless bridge networks live inside the rootless network namespace, so
	// firewalld on the host cannot drop their rules; the check is rootful only.
	if env.Rootful {
		r.Checks = append(r.Checks, checkFirewallReload(env))
	}
	certCheck, certInfo := checkCertificates(env)
	r.Checks = append(r.Checks, certCheck)
	r.Checks = append(r.Checks, checkTraefikDir(env))
	r.Checks = append(r.Checks, checkDiskSpace(env))
	r.Checks = append(r.Checks, checkOrphanedVolumes(env))
	r.Checks = append(r.Checks, checkNetworks(env))
	if !env.Rootful {
		r.Checks = append(r.Checks, checkNetworkDNS(env))
		r.Checks = append(r.Checks, checkAardvark(env))
	}
	r.Checks = append(r.Checks, checkOrphanedEnvFiles(env))
	r.Checks = append(r.Checks, checkHookBinary(env))
	r.Checks = append(r.Checks, checkLegacyNames(env))
	if deviceCheck, ok := checkDevices(env); ok {
		r.Checks = append(r.Checks, deviceCheck)
	}
	r.Checks = append(r.Checks, checkFeatures(env)...)

	r.Summary = buildSummary(env, r.Checks, certInfo)
	if r.Summary == nil {
		r.Summary = []SummaryLine{}
	}
	return r
}

// UserNSAvailable is exported for startup reuse: true when the host can run
// --userns=auto. Rootful needs a 'containers' entry in BOTH
// /etc/subuid and /etc/subgid with at least 65536 ids. Rootless is already
// inside a user namespace, so it always reports false here.
func UserNSAvailable(env Env) bool {
	if !env.Rootful {
		return false
	}
	uid, uidOK := findSubID(readSubIDEntries(env, subUIDPath), func(name string) bool {
		return name == "containers"
	})
	gid, gidOK := findSubID(readSubIDEntries(env, subGIDPath), func(name string) bool {
		return name == "containers"
	})
	return uidOK && gidOK && uid.Count >= minSubIDCount && gid.Count >= minSubIDCount
}

func checkPodman(env Env) (Check, string) {
	c := Check{ID: "podman", Title: "podman runtime"}
	out, err := env.command("podman", "version", "--format", "{{.Client.Version}}")
	version := strings.TrimSpace(string(out))
	if err != nil || version == "" {
		c.Status = StatusFail
		c.Detail = "podman not found"
		c.Loss = "q8s cannot run workloads"
		c.Fix = "install podman 5 or newer"
		return c, ""
	}
	c.Detail = "podman " + version
	major, ok := leadingInt(version)
	if !ok || major < 5 {
		c.Status = StatusFail
		c.Detail = fmt.Sprintf("podman %s (need 5 or newer)", version)
		c.Loss = "Quadlet [Pod] units and the keys q8s writes need podman 5"
		c.Fix = "upgrade podman to 5 or newer"
		return c, version
	}
	c.Status = StatusOK
	c.Gain = "q8s can run workloads"
	return c, version
}

func checkKernel(env Env) Check {
	c := Check{ID: "kernel", Title: "kernel", Status: StatusInfo}
	if env.Kernel == "" {
		c.Detail = "kernel release unknown"
	} else {
		c.Detail = env.Kernel
	}
	return c
}

type subIDEntry struct {
	Name  string
	Start uint64
	Count uint64
}

func parseSubIDs(data []byte) []subIDEntry {
	var entries []subIDEntry
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, ":")
		if len(parts) != 3 {
			continue
		}
		start, err := strconv.ParseUint(strings.TrimSpace(parts[1]), 10, 64)
		if err != nil {
			continue
		}
		count, err := strconv.ParseUint(strings.TrimSpace(parts[2]), 10, 64)
		if err != nil {
			continue
		}
		entries = append(entries, subIDEntry{Name: strings.TrimSpace(parts[0]), Start: start, Count: count})
	}
	return entries
}

func readSubIDEntries(env Env, path string) []subIDEntry {
	data, err := env.readFile(path)
	if err != nil {
		return nil
	}
	return parseSubIDs(data)
}

// findSubID returns the matching entry with the largest range. Multiple
// entries for one name are legal, and the largest is the one that can
// actually hold a container image.
func findSubID(entries []subIDEntry, match func(string) bool) (subIDEntry, bool) {
	var best subIDEntry
	found := false
	for _, e := range entries {
		if !match(e.Name) {
			continue
		}
		if !found || e.Count > best.Count {
			best = e
			found = true
		}
	}
	return best, found
}

func checkUserNS(env Env) Check {
	c := Check{ID: "userns", Title: "user namespaces"}
	if env.Rootful {
		uid, uidOK := findSubID(readSubIDEntries(env, subUIDPath), func(name string) bool {
			return name == "containers"
		})
		gid, gidOK := findSubID(readSubIDEntries(env, subGIDPath), func(name string) bool {
			return name == "containers"
		})

		if uidOK && gidOK && uid.Count >= minSubIDCount && gid.Count >= minSubIDCount {
			c.Status = StatusOK
			c.Detail = fmt.Sprintf("'containers' has %d ids in %s and %d ids in %s", uid.Count, subUIDPath, gid.Count, subGIDPath)
			c.Gain = "each pod gets its own uid range; root in a container is an unprivileged uid on the host"
			return c
		}

		missing := missingSubIDFiles(uidOK, gidOK)
		c.Status = StatusWarn
		c.Loss = "container uids are host uids: root in a container is real host root, and two containers using the same uid share an identity"
		if len(missing) > 0 {
			c.Detail = fmt.Sprintf("no 'containers' entry in %s", strings.Join(missing, ", "))
			// q8s serve now adds the range itself before rendering units, so
			// the manual commands are only the fallback for a stopped service.
			c.Fix = fmt.Sprintf("q8s serve adds it on its next start (or by hand: echo containers:%s >> %s && echo containers:%s >> %s)",
				largeSubIDRange, subUIDPath, largeSubIDRange, subGIDPath)
			return c
		}
		c.Detail = fmt.Sprintf("'containers' range is too small: %d ids in %s and %d ids in %s (need at least %d)",
			uid.Count, subUIDPath, gid.Count, subGIDPath, minSubIDCount)
		// 'containers' is not a login user, so usermod cannot edit it: the
		// lines in the files are the whole configuration.
		c.Fix = fmt.Sprintf("replace the 'containers' lines in %s and %s with containers:%s",
			subUIDPath, subGIDPath, largeSubIDRange)
		return c
	}

	match := func(name string) bool {
		if name == strconv.Itoa(env.UID) {
			return true
		}
		return env.User != "" && name == env.User
	}
	uid, uidOK := findSubID(readSubIDEntries(env, subUIDPath), match)
	gid, gidOK := findSubID(readSubIDEntries(env, subGIDPath), match)

	if uidOK && gidOK && uid.Count >= minSubIDCount && gid.Count >= minSubIDCount {
		c.Status = StatusOK
		c.Detail = fmt.Sprintf("subordinate range for %s: %d ids in %s and %d ids in %s",
			userLabel(env), uid.Count, subUIDPath, gid.Count, subGIDPath)
		c.Gain = "containers run inside your subordinate uid range; root in a container is not host root"
		return c
	}

	missing := missingSubIDFiles(uidOK, gidOK)
	c.Status = StatusFail
	c.Loss = "rootless podman cannot run images that need more than one uid"
	if len(missing) > 0 {
		c.Detail = fmt.Sprintf("no subordinate uid range for %s in %s", userLabel(env), strings.Join(missing, ", "))
	} else {
		c.Detail = fmt.Sprintf("subordinate range for %s is too small: %d ids in %s and %d ids in %s (need at least %d)",
			userLabel(env), uid.Count, subUIDPath, gid.Count, subGIDPath, minSubIDCount)
	}
	c.Fix = fmt.Sprintf("usermod --add-subuids %s --add-subgids %s %s",
		rootlessSubIDRange, rootlessSubIDRange, userLabel(env))
	return c
}

func missingSubIDFiles(uidOK, gidOK bool) []string {
	var missing []string
	if !uidOK {
		missing = append(missing, subUIDPath)
	}
	if !gidOK {
		missing = append(missing, subGIDPath)
	}
	return missing
}

func userLabel(env Env) string {
	if env.User != "" {
		return env.User
	}
	return strconv.Itoa(env.UID)
}

func checkIDMap(env Env) Check {
	c := Check{ID: "idmap", Title: "idmapped volumes"}
	if !env.Rootful {
		c.Status = StatusInfo
		c.Detail = "not needed in rootless mode"
		return c
	}

	storageRoot := "/var/lib/containers/storage"
	if out, err := env.command("podman", "info", "--format", "{{.Store.GraphRoot}}"); err == nil {
		if v := strings.TrimSpace(string(out)); v != "" {
			storageRoot = v
		}
	}

	type fsPath struct {
		Path string
		FS   string
	}
	var paths []fsPath
	add := func(path string) {
		if path == "" {
			return
		}
		fs, err := env.fsType(path)
		if err != nil {
			fs = "unknown"
		}
		paths = append(paths, fsPath{Path: path, FS: fs})
	}

	add(storageRoot)
	add(env.Dirs.Data)

	// ConfigDir is under /run on both modes and may not exist until the first
	// serve. The filesystem of its parent still decides idmap support.
	configPath := env.Dirs.Config
	if configPath != "" {
		if _, err := env.fsType(configPath); err != nil {
			configPath = filepath.Dir(configPath)
		}
		add(configPath)
	}

	// Traefik is created lazily on the first Ingress, so only report it when
	// it already exists.
	if env.Dirs.Traefik != "" {
		if _, err := env.fsType(env.Dirs.Traefik); err == nil {
			add(env.Dirs.Traefik)
		}
	}

	var detailParts []string
	var unsupported []string
	for _, p := range paths {
		detailParts = append(detailParts, p.Path+"="+p.FS)
		if !kernelSupportsIDMap(env.Kernel, p.FS) {
			unsupported = append(unsupported, p.Path+" ("+p.FS+")")
		}
	}
	c.Detail = strings.Join(detailParts, ", ")

	if len(unsupported) == 0 {
		c.Status = StatusOK
		c.Gain = "volumes keep their host owners inside a user namespace, no chown needed"
		return c
	}
	c.Status = StatusWarn
	c.Loss = "volumes on these paths cannot be idmapped; under a user namespace they would be unreadable"
	c.Fix = "move podman storage and q8s data to ext4, xfs or btrfs on kernel 5.12 or newer (tmpfs needs 6.3 or newer)"
	return c
}

// kernelSupportsIDMap encodes the filesystems and kernel versions where idmap
// mounts are available. overlay, zfs, nfs and anything unknown are treated as
// unsupported: silently promising idmapped volumes there would break pods.
func kernelSupportsIDMap(release, fs string) bool {
	major, minor, ok := parseKernelVersion(release)
	if !ok {
		return false
	}
	switch fs {
	case "ext4", "xfs", "btrfs":
		return versionAtLeast(major, minor, 5, 12)
	case "tmpfs":
		return versionAtLeast(major, minor, 6, 3)
	default:
		return false
	}
}

func parseKernelVersion(release string) (int, int, bool) {
	parts := strings.SplitN(release, ".", 3)
	if len(parts) < 2 {
		return 0, 0, false
	}
	major, ok := leadingInt(parts[0])
	if !ok {
		return 0, 0, false
	}
	minor, ok := leadingInt(parts[1])
	if !ok {
		return 0, 0, false
	}
	return major, minor, true
}

func leadingInt(s string) (int, bool) {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 {
		return 0, false
	}
	n, err := strconv.Atoi(s[:i])
	if err != nil {
		return 0, false
	}
	return n, true
}

func versionAtLeast(major, minor, wantMajor, wantMinor int) bool {
	if major != wantMajor {
		return major > wantMajor
	}
	return minor >= wantMinor
}

func checkLinger(env Env) Check {
	c := Check{ID: "linger", Title: "linger"}
	on, err := env.lingerEnabled()
	if err != nil {
		c.Status = StatusInfo
		c.Detail = "unknown (loginctl unavailable)"
		return c
	}
	if on {
		c.Status = StatusOK
		c.Detail = fmt.Sprintf("linger is enabled for %s", userLabel(env))
		c.Gain = "workloads keep running after logout and start at boot"
		return c
	}
	c.Status = StatusWarn
	c.Detail = fmt.Sprintf("linger is disabled for %s", userLabel(env))
	c.Loss = "workloads stop when you log out and do not start at boot"
	c.Fix = fmt.Sprintf("sudo loginctl enable-linger %s", userLabel(env))
	return c
}

func cgroupControllersPath(env Env) string {
	if env.Rootful {
		return "/sys/fs/cgroup/cgroup.controllers"
	}
	return fmt.Sprintf("/sys/fs/cgroup/user.slice/user-%d.slice/user@%d.service/cgroup.controllers", env.UID, env.UID)
}

func checkCgroups(env Env) Check {
	c := Check{ID: "cgroups", Title: "cgroup limits"}
	path := cgroupControllersPath(env)
	data, err := env.readFile(path)
	if err != nil {
		c.Status = StatusWarn
		c.Detail = "cgroup v2 not detected"
		c.Loss = "resource limits are not enforced"
		if env.Rootful {
			c.Fix = "boot with cgroup v2 and enable the cpu, memory and pids controllers"
		} else {
			c.Fix = "boot with cgroup v2 so the user manager can delegate cpu, memory and pids"
		}
		return c
	}

	have := make(map[string]bool)
	for _, field := range strings.Fields(string(data)) {
		have[field] = true
	}
	var missing []string
	for _, want := range []string{"cpu", "memory", "pids"} {
		if !have[want] {
			missing = append(missing, want)
		}
	}
	if len(missing) == 0 {
		c.Status = StatusOK
		c.Detail = "cpu, memory and pids are delegated"
		c.Gain = "resources.limits are enforced"
		return c
	}

	c.Status = StatusWarn
	c.Detail = "missing controllers: " + strings.Join(missing, ", ")
	c.Loss = fmt.Sprintf("limits for %s are written to the unit but not enforced", strings.Join(missing, ", "))
	if env.Rootful {
		c.Fix = "enable the missing controllers in the root cgroup and boot with cgroup v2"
	} else {
		c.Fix = "create /etc/systemd/system/user@.service.d/delegate.conf with:\n" +
			"[Service]\nDelegate=cpu cpuset io memory pids\n" +
			"then run: systemctl daemon-reload"
	}
	return c
}

// checkDevices reports the configured extended resource devices. For every
// entry it warns when the path is missing, is not a character device, or
// cannot be opened read-write by the q8s user. Rootless podman passes a device
// through only when the user can access it. The check is skipped entirely when
// no device is configured.
func checkDevices(env Env) (Check, bool) {
	c := Check{ID: "devices", Title: "host devices"}
	if env.Dirs.Data == "" {
		return c, false
	}
	path := filepath.Join(env.Dirs.Data, "config.json")
	data, err := env.readFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return c, false
	}
	if err != nil {
		c.Status = StatusWarn
		c.Detail = "cannot read " + path + ": " + err.Error()
		c.Loss = "the configured host devices could not be checked"
		c.Fix = "make " + path + " readable, then run q8s doctor again"
		return c, true
	}
	var cfg struct {
		Devices map[string]string `json:"devices"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		c.Status = StatusFail
		c.Detail = "cannot parse " + path + ": " + err.Error()
		c.Loss = "q8s serve refuses an unreadable or invalid config.json"
		c.Fix = "fix the JSON in " + path + ", then restart q8s"
		return c, true
	}
	if len(cfg.Devices) == 0 {
		return c, false
	}
	names := make([]string, 0, len(cfg.Devices))
	for name := range cfg.Devices {
		names = append(names, name)
	}
	sort.Strings(names)

	var good, problems []string
	for _, name := range names {
		devicePath := cfg.Devices[name]
		info, err := env.stat(devicePath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				problems = append(problems, name+": "+devicePath+" does not exist")
			} else {
				problems = append(problems, name+": cannot inspect "+devicePath+": "+err.Error())
			}
			continue
		}
		if info.Mode()&os.ModeCharDevice == 0 {
			problems = append(problems, name+": "+devicePath+" is not a character device")
			continue
		}
		if accessible, known := env.accessible(devicePath); known && !accessible {
			problems = append(problems, name+": the q8s user cannot open "+devicePath+" read-write")
			continue
		}
		good = append(good, name+": "+devicePath)
	}
	if len(problems) > 0 {
		c.Status = StatusWarn
		c.Detail = strings.Join(problems, "; ")
		c.Loss = "a workload requesting the device gets AddDevice=, but the device is missing or unusable for the q8s user"
		c.Fix = "make each configured device exist, be a character device, and be readable and writable by the q8s user (for example with the dialout group or a udev rule), then run q8s doctor again"
		return c, true
	}
	c.Status = StatusOK
	c.Detail = strings.Join(good, ", ") + " are character devices the q8s user can read and write"
	if len(good) == 1 {
		c.Detail = good[0] + " is a character device the q8s user can read and write"
	}
	c.Gain = "containers that request a configured device get it with AddDevice="
	return c, true
}

// checkServiceCIDR reports whether the configured Service CIDR collides with
// a podman subnet pool or with the subnet of an existing q8s namespace
// network. It reads config.json, falling back to the default when the file or
// the key is absent.
func checkServiceCIDR(env Env) Check {
	c := Check{ID: "service-cidr", Title: "service CIDR"}
	cidr := servicecidr.Default
	if env.Dirs.Data != "" {
		path := filepath.Join(env.Dirs.Data, "config.json")
		data, err := env.readFile(path)
		if err == nil {
			var cfg struct {
				ServiceCIDR string `json:"serviceCIDR"`
			}
			if err := json.Unmarshal(data, &cfg); err != nil {
				c.Status = StatusFail
				c.Detail = "cannot parse " + path + ": " + err.Error()
				c.Loss = "q8s cannot tell which ClusterIP range to use"
				c.Fix = "fix the JSON in " + path + ", then restart q8s"
				return c
			}
			if cfg.ServiceCIDR != "" {
				cidr = cfg.ServiceCIDR
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			c.Status = StatusWarn
			c.Detail = "cannot read " + path + ": " + err.Error()
			c.Loss = "the Service CIDR could not be checked; q8s serve also refuses an unreadable config.json"
			c.Fix = "make " + path + " readable, then run q8s doctor again"
			return c
		}
	}
	if _, err := servicecidr.Parse(cidr); err != nil {
		c.Status = StatusFail
		c.Detail = err.Error()
		c.Loss = "q8s serve refuses this serviceCIDR, so ClusterIPs cannot be allocated"
		c.Fix = "set an IPv4 serviceCIDR in " + filepath.Join(env.Dirs.Data, "config.json") + " (the default is " + servicecidr.Default + "), then restart q8s"
		return c
	}

	networks := make(map[string]string)
	networkNote := ""
	out, err := env.command("podman", "network", "ls", "--filter", managedByNetworkFilter, "--format", "{{.Name}}")
	if err != nil {
		networkNote = "; podman networks were not inspected: " + err.Error()
	} else {
		for _, name := range parsePodmanNetworkNames(out) {
			subnet, err := env.networkSubnet(name)
			if err != nil {
				continue
			}
			networks[name] = subnet
		}
	}
	if err := servicecidr.Check(cidr, podman.DefaultSubnetPools(), networks); err != nil {
		c.Status = StatusFail
		c.Detail = err.Error()
		c.Loss = "ClusterIPs would be allocated inside a range podman or a namespace network already uses"
		c.Fix = "set serviceCIDR in " + filepath.Join(env.Dirs.Data, "config.json") + " to a free IPv4 range (the default is " + servicecidr.Default + "), then restart q8s"
		return c
	}
	c.Status = StatusOK
	c.Detail = cidr + " has no overlap with podman subnet pools or namespace networks" + networkNote
	c.Gain = "ClusterIPs are outside every podman network address"
	return c
}

const unprivilegedPortStartPath = "/proc/sys/net/ipv4/ip_unprivileged_port_start"

// checkHostNetworkProxyPorts warns when a rootless hostNetwork pod needs a
// Service TCP port below the host's unprivileged port start. The Service proxy
// binds that port in the host network namespace, so the limit is the same one
// a rootless Kubernetes has. Rootful binds as root and is not checked.
func checkHostNetworkProxyPorts(env Env) Check {
	c := Check{ID: "hostnetwork-proxy", Title: "hostNetwork Service proxy ports"}
	data, err := env.readFile(unprivilegedPortStartPath)
	if err != nil {
		c.Status = StatusInfo
		c.Detail = "skipped: cannot read " + unprivilegedPortStartPath + ": " + err.Error()
		return c
	}
	start, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || start < 1 {
		c.Status = StatusInfo
		c.Detail = "skipped: unexpected value in " + unprivilegedPortStartPath + ": " + strings.TrimSpace(string(data))
		return c
	}
	if env.Dirs.Data == "" {
		c.Status = StatusInfo
		c.Detail = "skipped: no data directory"
		return c
	}
	storeFile := filepath.Join(env.Dirs.Data, "store.json")
	raw, err := env.readFile(storeFile)
	if err != nil {
		c.Status = StatusInfo
		c.Detail = "skipped: cannot read " + storeFile + ": " + err.Error()
		return c
	}
	st, err := store.LoadReadOnly(raw)
	if err != nil {
		c.Status = StatusInfo
		c.Detail = "skipped: cannot read " + storeFile + ": " + err.Error()
		return c
	}
	namespaces := hostNetworkServiceNamespaces(st)
	if len(namespaces) == 0 {
		c.Status = StatusOK
		c.Detail = "no hostNetwork ClusterFirstWithHostNet pod needs a Service proxy"
		c.Gain = "no host listener is needed for hostNetwork pods"
		return c
	}
	lowest := int32(0)
	var found []string
	for namespace := range namespaces {
		for _, svc := range st.Services(namespace) {
			if svc == nil || svc.Spec.Type == corev1.ServiceTypeExternalName {
				continue
			}
			if svcnet.ClusterIPv4(svc.Spec.ClusterIP) == "" {
				continue
			}
			seen := make(map[int32]bool)
			for _, port := range svc.Spec.Ports {
				protocol := strings.ToLower(string(port.Protocol))
				if protocol == "" {
					protocol = "tcp"
				}
				if protocol != "tcp" || port.Port < 1 || port.Port >= int32(start) || seen[port.Port] {
					continue
				}
				seen[port.Port] = true
				found = append(found, fmt.Sprintf("%s/%s port %d", namespace, svc.Name, port.Port))
				if lowest == 0 || port.Port < lowest {
					lowest = port.Port
				}
			}
		}
	}
	if len(found) == 0 {
		c.Status = StatusOK
		c.Detail = fmt.Sprintf("every Service TCP port a hostNetwork pod needs is at or above %d", start)
		c.Gain = "q8s can bind the host listeners for hostNetwork pods"
		return c
	}
	sort.Strings(found)
	config := fmt.Sprintf("net.ipv4.ip_unprivileged_port_start=%d", lowest)
	c.Status = StatusWarn
	c.Detail = fmt.Sprintf("net.ipv4.ip_unprivileged_port_start is %d, but hostNetwork pods need: %s", start, strings.Join(found, ", "))
	c.Loss = "q8s cannot bind those host listeners, so rootless hostNetwork pods cannot reach those Services by name"
	c.Fix = strings.Join([]string{
		fmt.Sprintf("sudo sysctl net.ipv4.ip_unprivileged_port_start=%d", lowest),
		fmt.Sprintf("printf '%%s\\n' '%s' | sudo tee /etc/sysctl.d/99-q8s-hostnetwork.conf", config),
		"sudo sysctl --system",
	}, "\n")
	return c
}

// hostNetworkServiceNamespaces returns the namespaces with at least one stored
// hostNetwork pod that uses ClusterFirstWithHostNet, including Deployment
// instances.
func hostNetworkServiceNamespaces(st *store.Store) map[string]bool {
	namespaces := make(map[string]bool)
	if st == nil {
		return namespaces
	}
	for _, pod := range st.AllPods() {
		if pod != nil && pod.Spec.HostNetwork && pod.Spec.DNSPolicy == corev1.DNSClusterFirstWithHostNet {
			namespaces[pod.Namespace] = true
		}
	}
	for _, dep := range st.AllDeployments() {
		if dep == nil || quadlet.DeploymentReplicaCount(dep) == 0 {
			continue
		}
		spec := &dep.Spec.Template.Spec
		if spec.HostNetwork && spec.DNSPolicy == corev1.DNSClusterFirstWithHostNet {
			namespaces[dep.Namespace] = true
		}
	}
	return namespaces
}

// checkNFT reports whether the nft command the Service data plane needs is
// available. Rootless falls back to the rootless network namespace, where the
// rules are applied.
func checkNFT(env Env) Check {
	c := Check{ID: "nft", Title: "nftables"}
	out, err := env.command("nft", "--version")
	if err != nil {
		// A non-login shell may not have /usr/sbin on PATH.
		out, err = env.command("/usr/sbin/nft", "--version")
	}
	if err != nil && !env.Rootful {
		out, err = env.command("podman", "unshare", "--rootless-netns", "nft", "--version")
	}
	if err != nil {
		c.Status = StatusFail
		c.Detail = "nft not found"
		c.Loss = "Service ClusterIP traffic cannot be translated to the backing pods"
		c.Fix = "install nftables (the nft command is usually installed with netavark)"
		return c
	}
	version := strings.TrimSpace(string(out))
	if version == "" {
		version = "available"
	}
	c.Status = StatusOK
	c.Detail = version
	c.Gain = "Service rules can be applied to the kernel"
	return c
}

func checkNetwork(env Env) Check {
	c := Check{ID: "network", Title: "networking"}
	if env.Rootful {
		c.Status = StatusOK
		c.Detail = "published ports use kernel NAT; client IPs are preserved"
		c.Gain = "published ports use kernel NAT; client IPs are preserved"
		return c
	}
	out, err := env.command("podman", "info", "--format", "{{.Host.RootlessNetworkCmd}}")
	cmd := strings.TrimSpace(string(out))
	if err != nil || cmd == "" {
		cmd = "unknown"
	}
	c.Status = StatusInfo
	c.Detail = cmd
	return c
}

const firewallReloadService = "netavark-firewalld-reload.service"

// unitListed reports whether `systemctl list-unit-files --no-legend` output
// contains a line for unit.
func unitListed(output []byte, unit string) bool {
	for _, line := range strings.Split(string(output), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && fields[0] == unit {
			return true
		}
	}
	return false
}

// checkFirewallReload reports whether pod networking survives a firewalld
// reload. Rootful only: rootless bridge networks are not in the host firewall.
// systemctl is-active exits non-zero for an inactive unit, so the stdout text is
// the signal, not the error.
func checkFirewallReload(env Env) Check {
	c := Check{ID: "firewall-reload", Title: "firewall reload"}
	out, err := env.command("systemctl", "is-active", "firewalld.service")
	state := strings.TrimSpace(string(out))
	if state == "" && err != nil {
		// systemctl is unavailable (no systemd, no D-Bus) or failed to answer.
		c.Status = StatusInfo
		c.Detail = "unknown"
		return c
	}
	if state != "active" {
		c.Status = StatusOK
		c.Detail = "firewalld is not active"
		return c
	}

	reloadOut, _ := env.command("systemctl", "is-active", firewallReloadService)
	if strings.TrimSpace(string(reloadOut)) == "active" {
		c.Status = StatusOK
		c.Detail = firewallReloadService + " is active"
		c.Gain = "pod networking survives firewall-cmd --reload"
		return c
	}

	units, unitsErr := env.command("systemctl", "list-unit-files", "--no-legend", firewallReloadService)
	if unitsErr != nil && strings.TrimSpace(string(units)) == "" {
		c.Status = StatusInfo
		c.Detail = "unknown"
		return c
	}
	if !unitListed(units, firewallReloadService) {
		c.Status = StatusWarn
		c.Detail = "firewalld is active and " + firewallReloadService + " is not installed"
		c.Loss = "pods lose bridge networking and DNS until podman network reload --all is run after a firewall-cmd --reload"
		c.Fix = "run 'podman network reload --all' after every firewall-cmd --reload (" + firewallReloadService + " is not installed)"
		return c
	}

	c.Status = StatusWarn
	c.Detail = "pod networking breaks on firewall-cmd --reload"
	c.Loss = "pods lose bridge networking and DNS until podman network reload --all is run"
	c.Fix = "sudo systemctl enable --now " + firewallReloadService
	return c
}

type certInfo struct {
	Present  bool
	NotAfter time.Time
	Status   Status
}

func checkCertificates(env Env) (Check, certInfo) {
	c := Check{ID: "certificates", Title: "certificates"}
	path := filepath.Join(env.Dirs.Data, "certs", "server.crt")
	data, err := env.readFile(path)
	if err != nil {
		c.Status = StatusFail
		c.Detail = "q8s is not installed (run q8s install): no server certificate at " + path
		c.Loss = "q8s is not installed (run q8s install); clients cannot verify the q8s API"
		c.Fix = "q8s install"
		return c, certInfo{Status: StatusFail}
	}

	block, _ := pem.Decode(data)
	if block == nil {
		c.Status = StatusFail
		c.Detail = "server certificate is not valid PEM: " + path
		c.Loss = "clients cannot verify the q8s API"
		c.Fix = "q8s install (re-issues the server certificate)"
		return c, certInfo{Status: StatusFail}
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		c.Status = StatusFail
		c.Detail = "server certificate cannot be parsed: " + err.Error()
		c.Loss = "clients cannot verify the q8s API"
		c.Fix = "q8s install (re-issues the server certificate)"
		return c, certInfo{Status: StatusFail}
	}

	info := certInfo{Present: true, NotAfter: cert.NotAfter}
	detail := fmt.Sprintf("SANs: %s; expires %s", formatSANs(cert), cert.NotAfter.UTC().Format(time.RFC3339))
	c.Detail = detail

	now := env.Now
	if now.IsZero() {
		now = time.Now()
	}
	switch {
	case !cert.NotAfter.After(now):
		c.Status = StatusFail
		info.Status = StatusFail
		c.Loss = "the q8s API certificate has expired; kubectl will reject it"
		c.Fix = "q8s install (re-issues the server certificate)"
	case cert.NotAfter.Before(now.Add(30 * 24 * time.Hour)):
		c.Status = StatusWarn
		info.Status = StatusWarn
		c.Loss = "the q8s API certificate expires within 30 days; kubectl will fail after " +
			cert.NotAfter.UTC().Format("2006-01-02")
		c.Fix = "q8s install (re-issues the server certificate)"
	default:
		c.Status = StatusOK
		info.Status = StatusOK
		c.Gain = "the q8s API certificate is trusted until " + cert.NotAfter.UTC().Format("2006-01-02")
	}
	return c, info
}

func formatSANs(cert *x509.Certificate) string {
	var parts []string
	for _, dns := range cert.DNSNames {
		parts = append(parts, "DNS:"+dns)
	}
	for _, ip := range cert.IPAddresses {
		parts = append(parts, "IP:"+ip.String())
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, ", ")
}

func checkTraefikDir(env Env) Check {
	c := Check{ID: "traefik-dir", Title: "traefik directory"}
	if env.Dirs.Traefik == "" {
		c.Status = StatusInfo
		c.Detail = "no Ingress written yet"
		return c
	}
	if _, err := env.fsType(env.Dirs.Traefik); err != nil {
		c.Status = StatusInfo
		c.Detail = "no Ingress written yet"
		return c
	}
	if env.writable(env.Dirs.Traefik) {
		c.Status = StatusOK
		c.Detail = env.Dirs.Traefik + " is writable"
		c.Gain = "Ingress changes can be written immediately"
		return c
	}
	c.Status = StatusFail
	c.Detail = "Ingress changes cannot be written"
	c.Loss = "Ingress changes cannot be written: " + env.Dirs.Traefik + " is not writable"
	c.Fix = "chown " + userLabel(env) + " " + env.Dirs.Traefik
	return c
}

// checkDiskSpace reports low free space on the directories q8s persists to.
// It reads the thresholds through Env.DiskFree so it cannot drift from the
// API server's write guard.
func checkDiskSpace(env Env) Check {
	c := Check{ID: "disk", Title: "disk space"}
	if env.DiskFree == nil {
		c.Status = StatusInfo
		c.Detail = "not checked (no statfs)"
		return c
	}
	paths := make([]string, 0, 2)
	if env.Dirs.Data != "" {
		paths = append(paths, env.Dirs.Data)
	}
	if env.Dirs.Quadlet != "" && env.Dirs.Quadlet != env.Dirs.Data {
		paths = append(paths, env.Dirs.Quadlet)
	}
	if len(paths) == 0 {
		c.Status = StatusInfo
		c.Detail = "no data directory to check"
		return c
	}

	var parts, low []string
	checked := 0
	for _, path := range paths {
		free, need, err := env.DiskFree(path)
		if err != nil {
			parts = append(parts, path+": statfs unavailable")
			continue
		}
		checked++
		parts = append(parts, path+": "+humanBytes(free)+" free, need "+humanBytes(need))
		if free < need {
			low = append(low, path)
		}
	}
	c.Detail = strings.Join(parts, ", ")
	if checked == 0 {
		c.Status = StatusInfo
		return c
	}
	if len(low) > 0 {
		c.Status = StatusWarn
		c.Loss = "q8s refuses API changes while free space is below the threshold; running containers keep running"
		c.Fix = "free space on " + strings.Join(low, " and ")
		return c
	}
	c.Status = StatusOK
	c.Gain = "q8s can persist changes"
	return c
}

// managedByVolumeLabel is the label q8s writes on a PVC's .volume quadlet.
// The .network quadlet carries the same label.
const managedByVolumeLabel = "app.kubernetes.io/managed-by"

// managedByNetworkFilter is the podman label filter for networks q8s owns.
const managedByNetworkFilter = "label=" + managedByVolumeLabel + "=q8s"

// podmanVolume is the subset of `podman volume ls --format json` the
// orphaned volumes check needs.
type podmanVolume struct {
	Name   string            `json:"Name"`
	Labels map[string]string `json:"Labels"`
}

// checkOrphanedVolumes lists Podman volumes no stored object uses anymore.
// It is report only: it never removes a volume, it prints the
// `podman volume rm` command an administrator can run. The store is read
// through Env.ReadFile from <data dir>/store.json and parsed without writing
// or locking, so the check also works while the server is running.
func checkOrphanedVolumes(env Env) Check {
	c := Check{ID: "volumes", Title: "podman volumes"}
	if env.Dirs.Data == "" {
		c.Status = StatusInfo
		c.Detail = "skipped: no data directory"
		return c
	}
	storeFile := filepath.Join(env.Dirs.Data, "store.json")
	data, err := env.readFile(storeFile)
	if err != nil {
		c.Status = StatusInfo
		c.Detail = "skipped: cannot read " + storeFile + ": " + err.Error()
		return c
	}
	st, err := store.LoadReadOnly(data)
	if err != nil {
		c.Status = StatusInfo
		c.Detail = "skipped: cannot read " + storeFile + ": " + err.Error()
		return c
	}

	inUseEmptyDir, legacyEmptyDir, inUsePVC := expectedVolumes(st)

	out, err := env.command("podman", "volume", "ls", "--format", "json")
	if err != nil {
		c.Status = StatusInfo
		c.Detail = "skipped: podman volume ls: " + err.Error()
		return c
	}
	var volumes []podmanVolume
	if err := json.Unmarshal(out, &volumes); err != nil {
		c.Status = StatusInfo
		c.Detail = "skipped: podman volume ls: " + err.Error()
		return c
	}
	sort.Slice(volumes, func(i, j int) bool { return volumes[i].Name < volumes[j].Name })

	var found, fix []string
	for _, vol := range volumes {
		var reason string
		switch {
		case inUseEmptyDir[vol.Name] || inUsePVC[vol.Name]:
			continue
		case strings.HasPrefix(vol.Name, "q8s_"):
			reason = "no stored workload uses it"
		case legacyEmptyDir[vol.Name] && vol.Labels[managedByVolumeLabel] != "q8s":
			reason = "legacy emptyDir name (before v0.11.1)"
		case vol.Labels[managedByVolumeLabel] == "q8s":
			reason = "data of deleted PVC"
		default:
			continue
		}
		found = append(found, vol.Name+" ("+reason+")")
		fix = append(fix, "podman volume rm "+vol.Name)
	}

	if len(found) == 0 {
		c.Status = StatusOK
		c.Detail = "no orphaned volumes"
		c.Gain = "no leftover emptyDir or PVC data volume takes disk space"
		return c
	}
	c.Status = StatusWarn
	c.Detail = fmt.Sprintf("%d volume(s) no stored object uses: %s", len(found), strings.Join(found, ", "))
	c.Loss = "these volumes still take disk space and nothing references them"
	c.Fix = strings.Join(fix, "\n")
	return c
}

// podmanNetwork is the subset of `podman network ls --format json` the
// orphaned networks check needs when the JSON form is available.
type podmanNetwork struct {
	Name   string            `json:"name"`
	Labels map[string]string `json:"labels"`
}

// parsePodmanNetworkNames accepts both `--format {{.Name}}` output and the
// `--format json` shape, so the check is independent of the format the Env
// command runner fakes.
func parsePodmanNetworkNames(out []byte) []string {
	trimmed := strings.TrimSpace(string(out))
	if strings.HasPrefix(trimmed, "[") {
		var networks []podmanNetwork
		if err := json.Unmarshal(out, &networks); err == nil {
			names := make([]string, 0, len(networks))
			for _, network := range networks {
				if network.Name == "" {
					continue
				}
				// The command already filters on the label. Keep the check honest
				// if a fake or a future podman drops the filter from its output.
				if network.Labels != nil && network.Labels[managedByVolumeLabel] != "q8s" {
					continue
				}
				names = append(names, network.Name)
			}
			return names
		}
	}
	var names []string
	for _, line := range strings.Split(string(out), "\n") {
		name := strings.TrimSpace(line)
		if name != "" {
			names = append(names, name)
		}
	}
	return names
}

// checkNetworks lists q8s-labeled Podman networks that no stored namespace
// expects anymore. It is report only: it never removes a network, it prints
// the `podman network rm` command an administrator can run. The label filter
// keeps every network q8s does not own out of the report.
func checkNetworks(env Env) Check {
	c := Check{ID: "networks", Title: "podman networks"}
	if env.Dirs.Data == "" {
		c.Status = StatusInfo
		c.Detail = "skipped: no data directory"
		return c
	}
	storeFile := filepath.Join(env.Dirs.Data, "store.json")
	data, err := env.readFile(storeFile)
	if err != nil {
		c.Status = StatusInfo
		c.Detail = "skipped: cannot read " + storeFile + ": " + err.Error()
		return c
	}
	st, err := store.LoadReadOnly(data)
	if err != nil {
		c.Status = StatusInfo
		c.Detail = "skipped: cannot read " + storeFile + ": " + err.Error()
		return c
	}

	// q8s creates exactly one network per namespace, q8s-<namespace>.
	expected := make(map[string]bool)
	for _, ns := range st.Namespaces() {
		expected["q8s-"+ns.Name] = true
	}

	out, err := env.command("podman", "network", "ls", "--filter", managedByNetworkFilter, "--format", "json")
	if err != nil {
		// Some podman versions or a faked Env may only implement the name
		// form. Both carry the same filtered list.
		out, err = env.command("podman", "network", "ls", "--filter", managedByNetworkFilter, "--format", "{{.Name}}")
	}
	if err != nil {
		c.Status = StatusInfo
		c.Detail = "skipped: podman network ls: " + err.Error()
		return c
	}
	names := parsePodmanNetworkNames(out)
	sort.Strings(names)

	var found, fix []string
	for _, name := range names {
		if expected[name] {
			continue
		}
		found = append(found, name+" (no stored namespace uses it)")
		fix = append(fix, "podman network rm "+name)
		if strings.HasPrefix(name, "q8s-") {
			unit := name + "-network.service"
			if env.Rootful {
				fix = append(fix, "systemctl stop "+unit+" && systemctl reset-failed "+unit)
			} else {
				fix = append(fix, "systemctl --user stop "+unit+" && systemctl --user reset-failed "+unit)
			}
		}
	}

	if len(found) == 0 {
		c.Status = StatusOK
		c.Detail = "no orphaned networks"
		c.Gain = "no leftover podman network takes a subnet or hides a namespace's stale network"
		return c
	}
	c.Status = StatusWarn
	c.Detail = fmt.Sprintf("%d network(s) no stored namespace uses: %s", len(found), strings.Join(found, ", "))
	c.Loss = "a stale network keeps its subnet, and a namespace created later with the same name silently reuses it"
	c.Fix = strings.Join(fix, "\n")
	return c
}

// networkDNSInspect is the subset of `podman network inspect --format json`
// the namespace network DNS check needs.
type networkDNSInspect struct {
	DNSServers []string `json:"network_dns_servers"`
}

func parseNetworkDNSServers(out []byte) ([]string, error) {
	var networks []networkDNSInspect
	if err := json.Unmarshal(out, &networks); err != nil {
		return nil, fmt.Errorf("parse network inspect: %w", err)
	}
	if len(networks) == 0 {
		return nil, fmt.Errorf("network inspect returned no network")
	}
	var servers []string
	for _, network := range networks {
		servers = append(servers, network.DNSServers...)
	}
	return servers, nil
}

// checkNetworkDNS warns when a q8s namespace network has no DNS server. In
// rootless mode aardvark-dns falls back to the host's /etc/resolv.conf when a
// network has no upstream, and a local resolver there (127.0.0.1, 127.0.0.53,
// dnsmasq) is the rootless network namespace's own loopback. q8s renders
// DNS=169.254.1.1 (pasta's --dns-forward address) into every namespace
// network, so this check finds networks created before that change. Rootful
// mode has no such problem and does not run the check.
func checkNetworkDNS(env Env) Check {
	c := Check{ID: "network-dns", Title: "namespace network DNS"}
	out, err := env.command("podman", "network", "ls", "--filter", managedByNetworkFilter, "--format", "json")
	if err != nil {
		out, err = env.command("podman", "network", "ls", "--filter", managedByNetworkFilter, "--format", "{{.Name}}")
	}
	if err != nil {
		c.Status = StatusInfo
		c.Detail = "skipped: podman network ls: " + err.Error()
		return c
	}
	names := parsePodmanNetworkNames(out)
	sort.Strings(names)
	if len(names) == 0 {
		c.Status = StatusOK
		c.Detail = "no q8s namespace networks"
		c.Gain = "no namespace network forwards external names to the rootless network namespace's own loopback"
		return c
	}

	var missing, fix, failed []string
	for _, name := range names {
		servers, err := env.networkDNS(name)
		if err != nil {
			failed = append(failed, name+": "+err.Error())
			continue
		}
		if len(servers) == 0 {
			missing = append(missing, name)
			fix = append(fix, "podman network update --dns-add "+quadlet.RootlessDNSForward+" "+name)
		}
	}
	if len(missing) == 0 {
		if len(failed) > 0 {
			c.Status = StatusInfo
			c.Detail = "skipped: " + strings.Join(failed, "; ")
			return c
		}
		c.Status = StatusOK
		c.Detail = "DNS server set on: " + strings.Join(names, ", ")
		c.Gain = "pods on these networks forward external names through pasta to the host resolver"
		return c
	}

	c.Status = StatusWarn
	c.Detail = fmt.Sprintf("%d namespace network(s) have no DNS server: %s", len(missing), strings.Join(missing, ", "))
	if len(failed) > 0 {
		c.Detail += "; could not inspect: " + strings.Join(failed, "; ")
	}
	c.Loss = "external lookups from pods on these networks time out when the host resolver is a loopback address; Service and pod names still resolve. A q8s restart adds the forwarder automatically."
	c.Fix = strings.Join(fix, "\n")
	return c
}

// checkAardvark reports a rootless aardvark-dns process that survived a
// recreated rootless network namespace. netavark then leaves the old process
// in place instead of starting a new one, and Service names on q8s bridge
// networks stop resolving. Rootful mode has no rootless netns and does not run
// this check.
func checkAardvark(env Env) Check {
	c := Check{ID: "aardvark-dns", Title: "aardvark-dns"}
	status := svcnet.CheckAardvark(svcnet.RootlessNetworksRunDir(env.UID), env.readFile, env.readDir)
	if !status.Stale {
		c.Status = StatusOK
		c.Detail = "no stale aardvark-dns process"
		c.Gain = "Service names resolve on every q8s bridge network"
		return c
	}
	c.Status = StatusWarn
	c.Detail = status.Reason
	c.Loss = "Service names on q8s bridge networks do not resolve until aardvark-dns runs in the current rootless network namespace"
	if status.Running {
		c.Fix = fmt.Sprintf("q8s serve replaces it on its next sync pass; by hand: kill %d and restart one q8s pod unit (never `podman network reload`)", status.AardvarkPID)
	} else {
		c.Fix = "q8s serve replaces it on its next sync pass; by hand: restart one q8s pod unit (never `podman network reload`)"
	}
	return c
}

// expectedEnvFiles returns the EnvironmentFile names under {secretDir}/{ns}/_env
// that the stored workloads still own. Deployment instances are listed from
// spec.replicas as well as from any stored replica Pod, so a replica Pod that
// has not been materialized yet does not make its env file look orphaned.
func expectedEnvFiles(st *store.Store) map[string]bool {
	expected := make(map[string]bool)
	add := func(ns, base string) {
		expected[filepath.Join(ns, quadlet.EnvFileName(base))] = true
		expected[filepath.Join(ns, quadlet.ArgsEnvFileName(base))] = true
	}
	for _, pod := range st.AllPods() {
		add(pod.Namespace, pod.Name)
	}
	for _, dep := range st.AllDeployments() {
		for i := int32(0); i < quadlet.DeploymentReplicaCount(dep); i++ {
			add(dep.Namespace, quadlet.DeploymentInstanceName(dep.Name, i))
		}
	}
	for _, job := range st.AllJobs() {
		add(job.Namespace, quadlet.JobEnvBaseName(job.Name))
	}
	for _, cj := range st.AllCronJobs() {
		add(cj.Namespace, quadlet.CronJobEnvBaseName(cj.Name))
	}
	return expected
}

// checkOrphanedEnvFiles lists Secret-derived EnvironmentFiles below
// {secretDir}/{ns}/_env that no stored Pod, Deployment replica, Job or CronJob
// owns anymore. It is report only: it never removes a file, it prints the `rm`
// command an administrator can run. Deleting a workload removes its env file,
// but a crash, an older q8s version or a failed remove can leave one behind,
// and such a file still holds the Secret values of a workload that is gone.
func checkOrphanedEnvFiles(env Env) Check {
	c := Check{ID: "env-files", Title: "secret env files"}
	if env.Dirs.Data == "" {
		c.Status = StatusInfo
		c.Detail = "skipped: no data directory"
		return c
	}
	if env.Dirs.Secret == "" {
		c.Status = StatusInfo
		c.Detail = "skipped: no secrets directory"
		return c
	}
	storeFile := filepath.Join(env.Dirs.Data, "store.json")
	data, err := env.readFile(storeFile)
	if err != nil {
		c.Status = StatusInfo
		c.Detail = "skipped: cannot read " + storeFile + ": " + err.Error()
		return c
	}
	st, err := store.LoadReadOnly(data)
	if err != nil {
		c.Status = StatusInfo
		c.Detail = "skipped: cannot read " + storeFile + ": " + err.Error()
		return c
	}

	expected := expectedEnvFiles(st)
	namespaces, err := env.readDir(env.Dirs.Secret)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			c.Status = StatusOK
			c.Detail = "no secret directory"
			c.Gain = "no stale Secret-derived environment file takes disk space"
			return c
		}
		c.Status = StatusInfo
		c.Detail = "skipped: cannot read " + env.Dirs.Secret + ": " + err.Error()
		return c
	}
	sort.Slice(namespaces, func(i, j int) bool { return namespaces[i].Name() < namespaces[j].Name() })

	var found, fix []string
	for _, namespace := range namespaces {
		if !namespace.IsDir() || strings.HasPrefix(namespace.Name(), ".") {
			continue
		}
		ns := namespace.Name()
		envDir := filepath.Join(env.Dirs.Secret, ns, "_env")
		entries, err := env.readDir(envDir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			c.Status = StatusInfo
			c.Detail = "skipped: cannot read " + envDir + ": " + err.Error()
			return c
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, entry := range entries {
			if entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
				continue
			}
			key := filepath.Join(ns, entry.Name())
			if expected[key] {
				continue
			}
			found = append(found, key+" (no stored workload uses it)")
			fix = append(fix, "rm "+filepath.Join(envDir, entry.Name()))
		}
	}

	if len(found) == 0 {
		c.Status = StatusOK
		c.Detail = "no orphaned secret env files"
		c.Gain = "no stale Secret-derived environment file takes disk space"
		return c
	}
	c.Status = StatusWarn
	c.Detail = fmt.Sprintf("%d env file(s) no stored workload uses: %s", len(found), strings.Join(found, ", "))
	c.Loss = "a stale env file still holds the Secret values of a workload that no longer exists"
	c.Fix = strings.Join(fix, "\n")
	return c
}

// expectedVolumes computes the volume names the stored objects still use:
// the current emptyDir names, their plain legacy names, and the PVC volume
// names. Hostpath PVCs have no Podman volume.
func expectedVolumes(st *store.Store) (emptyDir, legacy, pvc map[string]bool) {
	emptyDir = make(map[string]bool)
	legacy = make(map[string]bool)
	pvc = make(map[string]bool)

	addSpec := func(ns, owner string, spec *corev1.PodSpec) {
		for _, name := range quadlet.EmptyDirVolumeNamesForSpec(ns, owner, spec) {
			emptyDir[name] = true
		}
		for _, name := range quadlet.EmptyDirVolumeBases(spec) {
			legacy[name] = true
		}
	}

	for _, pod := range st.AllPods() {
		for _, name := range quadlet.EmptyDirVolumeNames(pod) {
			emptyDir[name] = true
		}
		for _, name := range quadlet.EmptyDirVolumeBases(&pod.Spec) {
			legacy[name] = true
		}
	}
	for _, dep := range st.AllDeployments() {
		// A Deployment replica has its own emptyDir volume now, so the live
		// names are per replica index. The plain workload name is kept only
		// as a legacy name; a leftover q8s_<ns>_<dep>_<vol> volume is an
		// orphan of the old shared-volume scheme.
		for _, name := range quadlet.EmptyDirVolumeBases(&dep.Spec.Template.Spec) {
			legacy[name] = true
		}
		replicas := int32(1)
		if dep.Spec.Replicas != nil {
			replicas = *dep.Spec.Replicas
		}
		if replicas < 0 {
			replicas = 0
		}
		for i := int32(0); i < replicas; i++ {
			for _, name := range quadlet.EmptyDirVolumeNamesForDeploymentReplica(dep.Namespace, dep.Name, i, &dep.Spec.Template.Spec) {
				emptyDir[name] = true
			}
		}
	}
	for _, job := range st.AllJobs() {
		addSpec(job.Namespace, job.Name, &job.Spec.Template.Spec)
	}
	for _, cj := range st.AllCronJobs() {
		addSpec(cj.Namespace, cj.Name, &cj.Spec.JobTemplate.Spec.Template.Spec)
	}
	for _, claim := range st.AllPVCs() {
		if pvcUsesHostPath(claim) {
			continue
		}
		// spec.volumeName is what the claim actually keeps, including a
		// legacy <ns>-<claim> value from before the naming upgrade. The
		// computed names keep an in-flight or older claim from being
		// reported as deleted while its volume is still the only copy.
		if claim.Spec.VolumeName != "" {
			pvc[claim.Spec.VolumeName] = true
		}
		pvc[quadlet.PVCVolumeName(claim.Namespace, claim.Name)] = true
		pvc[quadlet.LegacyPVCVolumeName(claim.Namespace, claim.Name)] = true
	}
	return emptyDir, legacy, pvc
}

// legacyArtifacts is the set of pre-upgrade host names still belonging to a
// stored object. Files maps a path to the unit that has to be stopped before
// the file can be removed; containers maps a container name to its unit.
type legacyArtifacts struct {
	files      map[string]string
	containers map[string]string
}

// expectedLegacyArtifacts computes the old-format file and container names of
// every stored object. Doctor only reports these; it never removes them.
func expectedLegacyArtifacts(env Env, st *store.Store) legacyArtifacts {
	out := legacyArtifacts{
		files:      make(map[string]string),
		containers: make(map[string]string),
	}
	addFile := func(dir, name, unit string) {
		if dir == "" || name == "" {
			return
		}
		out.files[filepath.Join(dir, name)] = unit
	}
	addPod := func(pod *corev1.Pod) {
		ns, name := pod.Namespace, pod.Name
		if quadlet.IsPodShape(&pod.Spec) {
			addFile(env.Dirs.Quadlet,
				names.LegacyHost(names.KindPodFile, ns, name),
				names.LegacyHost(names.KindPodUnit, ns, name))
			for _, c := range quadlet.AllContainers(&pod.Spec) {
				unit := names.LegacyHost(names.KindPodContainerService, ns, name, c.Name)
				addFile(env.Dirs.Quadlet,
					names.LegacyHost(names.KindPodContainerFile, ns, name, c.Name), unit)
				out.containers[names.LegacyHost(names.KindPodContainer, ns, name, c.Name)] = unit
			}
		} else {
			unit := names.LegacyHost(names.KindPodService, ns, name)
			addFile(env.Dirs.Quadlet,
				names.LegacyHost(names.KindPodContainerFile, ns, name, ""), unit)
			out.containers[names.LegacyHost(names.KindPodContainer, ns, name, "")] = unit
		}
		if entries, err := quadlet.ParseSocketActivation(pod.Annotations); err == nil {
			for _, entry := range entries {
				addFile(env.Dirs.Systemd,
					names.LegacyHost(names.KindSocketFile, ns, name, entry.Name), "")
			}
		}
	}
	for _, pod := range st.AllPods() {
		addPod(pod)
	}
	for _, dep := range st.AllDeployments() {
		for i := int32(0); i < quadlet.DeploymentReplicaCount(dep); i++ {
			instance := quadlet.DeploymentInstanceName(dep.Name, i)
			addPod(&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: instance, Namespace: dep.Namespace},
				Spec:       dep.Spec.Template.Spec,
			})
		}
	}
	for _, job := range st.AllJobs() {
		unit := names.LegacyHost(names.KindJobService, job.Namespace, job.Name)
		addFile(env.Dirs.Quadlet, names.LegacyHost(names.KindJobFile, job.Namespace, job.Name), unit)
		out.containers[names.LegacyHost(names.KindJob, job.Namespace, job.Name)] = unit
	}
	for _, cj := range st.AllCronJobs() {
		unit := names.LegacyHost(names.KindCronJobService, cj.Namespace, cj.Name)
		addFile(env.Dirs.Quadlet, names.LegacyHost(names.KindCronJobFile, cj.Namespace, cj.Name), unit)
		addFile(env.Dirs.Systemd, names.LegacyHost(names.KindCronJobTimer, cj.Namespace, cj.Name),
			names.LegacyHost(names.KindCronJobTimer, cj.Namespace, cj.Name))
		out.containers[names.LegacyHost(names.KindCronJob, cj.Namespace, cj.Name)] = unit
	}
	for _, claim := range st.AllPVCs() {
		if pvcUsesHostPath(claim) {
			continue
		}
		// A claim bound before the new names keeps its legacy volume and
		// .volume file for good (spec.volumeName); that file is in use, not a
		// leftover. Only a claim bound to the new name can leave a legacy
		// file behind.
		base := names.LegacyHost(names.KindPVCVolume, claim.Namespace, claim.Name)
		if claim.Spec.VolumeName == "" || claim.Spec.VolumeName == base {
			continue
		}
		addFile(env.Dirs.Quadlet, base+".volume", base+"-volume.service")
	}
	for _, ing := range st.AllIngresses() {
		addFile(env.Dirs.Traefik, names.LegacyHost(names.KindIngressFile, ing.Namespace, ing.Name), "")
	}
	for _, mw := range st.AllMiddlewares() {
		addFile(env.Dirs.Traefik, names.LegacyHost(names.KindMiddlewareFile, mw.Namespace, mw.Name), "")
	}
	for _, opt := range st.AllTLSOptions() {
		addFile(env.Dirs.Traefik, names.LegacyHost(names.KindTLSOptionFile, opt.Namespace, opt.Name), "")
	}
	for _, irt := range st.AllIngressRouteTCPs() {
		addFile(env.Dirs.Traefik, names.LegacyHost(names.KindIngressRouteTCPFile, irt.Namespace, irt.Name), "")
	}
	return out
}

// checkHookBinary reports q8s container units whose rendered hook binary no
// longer exists. Every rendered container unit calls back into the q8s binary
// for ExecStartPre and ExecStartPost; a moved or deleted binary would fail
// every container start with a confusing systemd error, so doctor names the
// units and the missing path before that happens.
func checkHookBinary(env Env) Check {
	c := Check{ID: "hook-binary", Title: "unit hook binary"}
	if env.Dirs.Quadlet == "" {
		c.Status = StatusInfo
		c.Detail = "skipped: no quadlet directory"
		return c
	}
	entries, err := env.readDir(env.Dirs.Quadlet)
	if err != nil {
		c.Status = StatusInfo
		c.Detail = "skipped: cannot read " + env.Dirs.Quadlet + ": " + err.Error()
		return c
	}
	units := 0
	missing := make(map[string][]string)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".container") {
			continue
		}
		path := filepath.Join(env.Dirs.Quadlet, entry.Name())
		data, err := env.readFile(path)
		if err != nil {
			continue
		}
		content := string(data)
		if !strings.Contains(content, quadlet.ManagedByLabel) {
			continue
		}
		for _, line := range strings.Split(content, "\n") {
			binary, ok := hookBinaryFromUnitLine(line)
			if !ok {
				continue
			}
			units++
			if _, err := env.stat(binary); err != nil {
				missing[binary] = append(missing[binary], entry.Name())
			}
		}
	}
	if len(missing) == 0 {
		c.Status = StatusOK
		if units == 0 {
			c.Detail = "no q8s container unit references a hook binary"
			c.Gain = "container units do not depend on a q8s callback for their start"
			return c
		}
		c.Detail = fmt.Sprintf("%d hook reference(s) in q8s container units resolve", units)
		c.Gain = "the pre, post, preStop and postStart hooks can reach the q8s binary"
		return c
	}
	binaries := make([]string, 0, len(missing))
	for binary := range missing {
		binaries = append(binaries, binary)
	}
	sort.Strings(binaries)
	var found, fix []string
	for _, binary := range binaries {
		names := missing[binary]
		sort.Strings(names)
		found = append(found, binary+" (missing; used by "+strings.Join(names, ", ")+")")
		fix = append(fix, "q8s install")
	}
	c.Status = StatusWarn
	c.Detail = "q8s container units reference a missing hook binary: " + strings.Join(found, "; ")
	c.Loss = "those units fail at ExecStartPre/Post/Stop because the q8s binary is gone"
	c.Fix = strings.Join(fix, "\n")
	return c
}

// hookBinaryFromUnitLine extracts the binary path from the fixed hook lines
// q8s renders into a container unit's [Service] section. The ExecStop line is
// written with a leading '-' so a failed preStop does not stop the
// termination, exactly like the ExecStop= lines systemd documents.
func hookBinaryFromUnitLine(line string) (string, bool) {
	for _, prefix := range []string{"ExecStartPre=", "ExecStartPost=", "ExecStop=-"} {
		value, ok := strings.CutPrefix(line, prefix)
		if !ok {
			continue
		}
		for _, suffix := range []string{" hook pre", " hook post", " hook prestop", " hook poststart"} {
			if binary, ok := strings.CutSuffix(value, suffix); ok && binary != "" {
				return binary, true
			}
		}
	}
	return "", false
}

// checkLegacyNames reports pre-upgrade quadlet/systemd files and q8s-labeled
// containers that still belong to a stored object. It is report only: it
// prints the exact stop and removal commands and never runs them. Step B uses
// this list to migrate a host.
func checkLegacyNames(env Env) Check {
	c := Check{ID: "legacy-names", Title: "legacy generated names"}
	if env.Dirs.Data == "" {
		c.Status = StatusInfo
		c.Detail = "skipped: no data directory"
		return c
	}
	storeFile := filepath.Join(env.Dirs.Data, "store.json")
	data, err := env.readFile(storeFile)
	if err != nil {
		c.Status = StatusInfo
		c.Detail = "skipped: cannot read " + storeFile + ": " + err.Error()
		return c
	}
	st, err := store.LoadReadOnly(data)
	if err != nil {
		c.Status = StatusInfo
		c.Detail = "skipped: cannot read " + storeFile + ": " + err.Error()
		return c
	}

	expected := expectedLegacyArtifacts(env, st)
	containersUnavailable := false
	containerOut, err := env.command("podman", "ps", "-a",
		"--filter", managedByNetworkFilter, "--format", "{{.Names}}")
	if err != nil {
		containersUnavailable = true
	}
	seenContainers := make(map[string]bool)
	for _, line := range strings.Split(string(containerOut), "\n") {
		name := strings.TrimSpace(line)
		if name != "" {
			seenContainers[name] = true
		}
	}

	filePaths := make([]string, 0, len(expected.files))
	for path := range expected.files {
		if _, err := env.readFile(path); err == nil {
			filePaths = append(filePaths, path)
		}
	}
	sort.Strings(filePaths)
	containerNames := make([]string, 0, len(expected.containers))
	for name := range expected.containers {
		if seenContainers[name] {
			containerNames = append(containerNames, name)
		}
	}
	sort.Strings(containerNames)

	if len(filePaths) == 0 && len(containerNames) == 0 {
		if containersUnavailable {
			c.Status = StatusInfo
			c.Detail = "skipped: podman ps: " + err.Error()
			return c
		}
		c.Status = StatusOK
		c.Detail = "no legacy-format files or containers of stored objects"
		c.Gain = "the next upgrade does not have to stop these objects a second time"
		return c
	}

	var found, fix []string
	systemctl := "systemctl --user"
	if env.Rootful {
		systemctl = "systemctl"
	}
	for _, path := range filePaths {
		unit := expected.files[path]
		found = append(found, path+" (legacy file)")
		if unit != "" {
			fix = append(fix, systemctl+" stop "+unit+" && "+systemctl+" reset-failed "+unit)
		}
		fix = append(fix, "rm -f "+path)
	}
	for _, name := range containerNames {
		unit := expected.containers[name]
		found = append(found, name+" (legacy container)")
		if unit != "" {
			fix = append(fix, systemctl+" stop "+unit+" && "+systemctl+" reset-failed "+unit)
		}
		fix = append(fix, "podman rm -f "+name)
	}
	c.Status = StatusWarn
	c.Detail = fmt.Sprintf("%d legacy-format file(s) and %d container(s) of stored objects remain: %s",
		len(filePaths), len(containerNames), strings.Join(found, ", "))
	if containersUnavailable {
		c.Detail += "; container listing skipped: " + err.Error()
	}
	c.Loss = "these host names are not used by the current q8s and step B has to stop and remove them during the one-time migration"
	c.Fix = strings.Join(fix, "\n")
	return c
}

// pvcUsesHostPath reports whether a PVC mounts a host directory instead of a
// Podman named volume.
func pvcUsesHostPath(pvc *corev1.PersistentVolumeClaim) bool {
	if pvc.Spec.StorageClassName != nil && *pvc.Spec.StorageClassName == quadlet.StorageClassHostPath {
		return true
	}
	_, ok := pvc.Annotations[quadlet.AnnotationHostPath]
	return ok
}

func humanBytes(n uint64) string {
	const (
		kib = 1 << 10
		mib = 1 << 20
		gib = 1 << 30
	)
	switch {
	case n >= gib:
		return fmt.Sprintf("%.1f GiB", float64(n)/gib)
	case n >= mib:
		return fmt.Sprintf("%.1f MiB", float64(n)/mib)
	case n >= kib:
		return fmt.Sprintf("%.1f KiB", float64(n)/kib)
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func buildSummary(env Env, checks []Check, cert certInfo) []SummaryLine {
	byID := make(map[string]Check, len(checks))
	for _, c := range checks {
		byID[c.ID] = c
	}

	isolation := "host uids (weak)"
	userns, hasUserNS := byID["userns"]
	idmap, hasIDMap := byID["idmap"]
	switch {
	case !env.Rootful && hasUserNS && userns.Status == StatusOK:
		// Rootless podman maps every container into the user's single
		// subordinate range, so pods are not isolated from each other.
		isolation = "your subordinate uid range, shared by all pods; container root is not host root"
	case hasUserNS && userns.Status == StatusOK && hasIDMap && idmap.Status == StatusWarn:
		isolation = "own uid range per pod; volumes on some paths cannot be idmapped"
	case hasUserNS && userns.Status == StatusOK:
		isolation = "own uid range per pod"
	case !env.Rootful:
		isolation = "no subordinate uid range"
	}

	limits := "unknown"
	if c, ok := byID["cgroups"]; ok {
		switch {
		case c.Status == StatusOK:
			limits = "enforced"
		case strings.HasPrefix(c.Detail, "missing controllers: "):
			limits = "not enforced for: " + strings.TrimPrefix(c.Detail, "missing controllers: ")
		default:
			limits = "unknown (no cgroup v2)"
		}
	}

	networking := "unknown"
	if c, ok := byID["network"]; ok {
		if env.Rootful {
			networking = c.Detail
		} else {
			networking = fmt.Sprintf("published ports (hostPort) go through %s in user space: extra latency. Ingress through the socket-activated Traefik pod uses the kernel path.", c.Detail)
		}
	}

	persistence := "systemd system units, start at boot"
	if !env.Rootful {
		switch c, ok := byID["linger"]; {
		case !ok:
			persistence = "unknown (no linger check)"
		case c.Status == StatusOK:
			persistence = "linger enabled: workloads survive logout and start at boot"
		case c.Status == StatusWarn:
			persistence = "workloads stop at logout (no linger)"
		default:
			persistence = "unknown (loginctl unavailable)"
		}
	}

	certificates := "missing"
	switch {
	case cert.Present && cert.Status == StatusFail:
		certificates = "expired"
	case cert.Present && cert.Status == StatusWarn:
		certificates = "valid until " + cert.NotAfter.UTC().Format("2006-01-02") + " (expires soon)"
	case cert.Present:
		certificates = "valid until " + cert.NotAfter.UTC().Format("2006-01-02")
	}

	return []SummaryLine{
		{Topic: "isolation", Text: isolation},
		{Topic: "limits", Text: limits},
		{Topic: "networking", Text: networking},
		{Topic: "persistence", Text: persistence},
		{Topic: "certificates", Text: certificates},
	}
}
