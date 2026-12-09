package server

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"q8s/internal/podman"
	"q8s/internal/svcnet"
	"q8s/internal/systemd"
)

const (
	// aardvarkRepairCooldown bounds how often q8s repairs a stale
	// aardvark-dns process. A failed repair usually needs a host side fix,
	// so retrying on every sync pass would only fill the journal.
	aardvarkRepairCooldown = 10 * time.Minute
	// aardvarkKillWait bounds how long a SIGTERMed aardvark-dns may take to
	// exit before it is killed.
	aardvarkKillWait      = 3 * time.Second
	aardvarkKillPollEvery = 100 * time.Millisecond
)

// aardvarkState serializes the stale aardvark-dns check so at most one check
// or repair runs at a time, and remembers the last repair for the cooldown.
type aardvarkState struct {
	mu         sync.Mutex
	running    bool
	lastRepair time.Time
}

// aardvarkOps holds the side-effecting pieces of the stale aardvark-dns
// check. Tests replace them to observe the repair without a real /proc,
// podman or systemd.
type aardvarkOps struct {
	runDir         string
	readFile       func(string) ([]byte, error)
	readDir        func(string) ([]os.DirEntry, error)
	kill           func(pid int, signal syscall.Signal) error
	listContainers func() ([]podman.ContainerInfo, error)
	restartUnit    func(unit string) error
	now            func() time.Time
	sleep          func(time.Duration)
}

// normalize fills in the production defaults for the fields a test left out.
func (ops *aardvarkOps) normalize() {
	if ops.runDir == "" {
		ops.runDir = svcnet.RootlessNetworksRunDir(os.Getuid())
	}
	if ops.readFile == nil {
		ops.readFile = os.ReadFile
	}
	if ops.readDir == nil {
		ops.readDir = os.ReadDir
	}
	if ops.kill == nil {
		ops.kill = func(pid int, signal syscall.Signal) error {
			return syscall.Kill(pid, signal)
		}
	}
	if ops.listContainers == nil {
		ops.listContainers = podman.ListOwned
	}
	if ops.restartUnit == nil {
		ops.restartUnit = func(string) error {
			return errors.New("no systemd manager")
		}
	}
	if ops.now == nil {
		ops.now = time.Now
	}
	if ops.sleep == nil {
		ops.sleep = time.Sleep
	}
}

// aardvarkCheckEnabled reports whether this server has to look for a stale
// rootless aardvark-dns process. Rootful aardvark-dns lives in the host
// network namespace and is never left behind by a recreated netns.
func (s *Server) aardvarkCheckEnabled() bool {
	return s.config.Mode == systemd.ModeRootless && s.config.ServiceNet != nil
}

// CheckStaleAardvark is the sync-loop pass for the rootless data plane. The
// file reads are cheap, but a repair kills a process and restarts a unit, so
// the work always runs in a goroutine and never twice at the same time.
func (s *Server) CheckStaleAardvark() {
	if !s.aardvarkCheckEnabled() {
		return
	}
	st := &s.aardvark
	st.mu.Lock()
	if st.running {
		st.mu.Unlock()
		return
	}
	st.running = true
	st.mu.Unlock()

	go func() {
		defer func() {
			st.mu.Lock()
			st.running = false
			st.mu.Unlock()
		}()
		s.checkStaleAardvark(s.aardvarkOps())
	}()
}

// aardvarkOps returns the production operations for the stale check.
func (s *Server) aardvarkOps() aardvarkOps {
	return aardvarkOps{
		runDir:         svcnet.RootlessNetworksRunDir(os.Getuid()),
		readFile:       os.ReadFile,
		readDir:        os.ReadDir,
		kill:           func(pid int, signal syscall.Signal) error { return syscall.Kill(pid, signal) },
		listContainers: podman.ListOwned,
		now:            time.Now,
		sleep:          time.Sleep,
		restartUnit: func(unit string) error {
			mgr := s.config.Manager
			if mgr == nil {
				return errors.New("no systemd manager")
			}
			return mgr.RestartUnit(unit)
		},
	}
}

// checkStaleAardvark detects one stale process and repairs it. It is
// synchronous; CheckStaleAardvark runs it in the guarded goroutine and the
// unit test calls it directly.
func (s *Server) checkStaleAardvark(ops aardvarkOps) {
	ops.normalize()
	status := svcnet.CheckAardvark(ops.runDir, ops.readFile, ops.readDir)
	if !status.Stale {
		return
	}

	st := &s.aardvark
	now := ops.now()
	st.mu.Lock()
	if !st.lastRepair.IsZero() && now.Sub(st.lastRepair) < aardvarkRepairCooldown {
		st.mu.Unlock()
		return
	}
	st.lastRepair = now
	st.mu.Unlock()

	unit := ""
	containers, err := ops.listContainers()
	if err != nil {
		fmt.Printf("service network: stale aardvark-dns pid %d (%s); listing containers: %v\n",
			status.AardvarkPID, status.Reason, err)
	} else {
		unit = staleAardvarkUnit(containers)
	}

	// Only a verified aardvark-dns is signalled. A dead pid needs nothing,
	// and a reused pid belongs to another program.
	pid := 0
	if status.Running {
		pid = status.AardvarkPID
	}
	if err := killAardvarkProcess(ops, pid); err != nil {
		fmt.Printf("service network: stale aardvark-dns pid %d (%s); kill: %v\n",
			status.AardvarkPID, status.Reason, err)
		return
	}
	if unit == "" {
		fmt.Printf("service network: stale aardvark-dns pid %d (%s) but no running q8s workload on a bridge network; it is replaced when the next pod starts\n",
			status.AardvarkPID, status.Reason)
		return
	}
	if err := ops.restartUnit(unit); err != nil {
		fmt.Printf("service network: stale aardvark-dns pid %d (%s); restart %s: %v\n",
			status.AardvarkPID, status.Reason, unit, err)
	} else {
		fmt.Printf("service network: stale aardvark-dns pid %d (%s); killed it and restarted %s so netavark starts a new one\n",
			status.AardvarkPID, status.Reason, unit)
	}
	// The restarted unit adds its own records through the post hook, but a
	// full pass puts every Service and pod name back immediately.
	s.scheduleServiceNetwork("")
}

// staleAardvarkUnit picks the unit to restart: the alphabetically first
// running q8s container that is attached to a q8s bridge network and carries
// a systemd unit label. A pod's infra container carries the network and the
// "<name>-pod.service" label, which is exactly the unit to restart.
func staleAardvarkUnit(containers []podman.ContainerInfo) string {
	units := make([]string, 0, len(containers))
	for _, container := range containers {
		if container.State != "running" || !onQ8SBridge(container.Networks) {
			continue
		}
		unit := container.Labels["PODMAN_SYSTEMD_UNIT"]
		if unit == "" {
			continue
		}
		units = append(units, unit)
	}
	if len(units) == 0 {
		return ""
	}
	sort.Strings(units)
	return units[0]
}

func onQ8SBridge(networks []string) bool {
	for _, network := range networks {
		if strings.HasPrefix(network, "q8s-") {
			return true
		}
	}
	return false
}

// killAardvarkProcess terminates pid with SIGTERM, waits up to 3 s for it to
// exit and sends SIGKILL when it does not. A process that is already gone is
// not an error.
func killAardvarkProcess(ops aardvarkOps, pid int) error {
	if pid <= 0 {
		return nil
	}
	if err := ops.kill(pid, syscall.SIGTERM); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	attempts := int(aardvarkKillWait / aardvarkKillPollEvery)
	for i := 0; i < attempts; i++ {
		if !aardvarkProcessAlive(ops, pid) {
			return nil
		}
		ops.sleep(aardvarkKillPollEvery)
	}
	if !aardvarkProcessAlive(ops, pid) {
		return nil
	}
	if err := ops.kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}

// aardvarkProcessAlive reports whether /proc/<pid> still exists.
func aardvarkProcessAlive(ops aardvarkOps, pid int) bool {
	_, err := ops.readFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	return err == nil
}
