package server

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"q8s/internal/podman"
	"q8s/internal/svcnet"
	"q8s/internal/systemd"
)

type aardvarkTestOps struct {
	runDir      string
	files       map[string][]byte
	kills       []syscall.Signal
	restarts    []string
	listCalls   int
	listErr     error
	listFunc    func() ([]podman.ContainerInfo, error)
	containers  []podman.ContainerInfo
	restartErr  error
	now         time.Time
	sleeps      int
	readFileErr error
}

func (o *aardvarkTestOps) readFile(path string) ([]byte, error) {
	if o.readFileErr != nil {
		return nil, o.readFileErr
	}
	data, ok := o.files[path]
	if !ok {
		return nil, os.ErrNotExist
	}
	return data, nil
}

func (o *aardvarkTestOps) kill(pid int, signal syscall.Signal) error {
	o.kills = append(o.kills, signal)
	if signal == syscall.SIGTERM {
		// The process exits immediately, so the poll loop sees it gone.
		delete(o.files, aardvarkTestProcPath(pid, "stat"))
		delete(o.files, aardvarkTestProcPath(pid, "comm"))
	}
	return nil
}

func (o *aardvarkTestOps) listOwned() ([]podman.ContainerInfo, error) {
	o.listCalls++
	if o.listFunc != nil {
		return o.listFunc()
	}
	return o.containers, o.listErr
}

func (o *aardvarkTestOps) restartUnit(unit string) error {
	o.restarts = append(o.restarts, unit)
	return o.restartErr
}

func (o *aardvarkTestOps) ops() aardvarkOps {
	return aardvarkOps{
		runDir:         o.runDir,
		readFile:       o.readFile,
		kill:           o.kill,
		listContainers: o.listOwned,
		restartUnit:    o.restartUnit,
		now:            func() time.Time { return o.now },
		sleep:          func(time.Duration) { o.sleeps++ },
	}
}

const (
	aardvarkTestPastaPID    = 200
	aardvarkTestAardvarkPID = 300
)

func aardvarkTestProcPath(pid int, name string) string {
	return filepath.Join("/proc", fmt.Sprintf("%d", pid), name)
}

func aardvarkTestStat(pid int, comm string, startTime uint64) []byte {
	return []byte(fmt.Sprintf("%d (%s) S 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 %d 0 0\n",
		pid, comm, startTime))
}

// newAardvarkTestOps builds a rootless netns with pasta started at tick 500
// and an aardvark-dns process that started at aardvarkStart.
func newAardvarkTestOps(t *testing.T, aardvarkStart uint64) *aardvarkTestOps {
	t.Helper()
	runDir := t.TempDir()
	ops := &aardvarkTestOps{
		runDir: runDir,
		now:    time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC),
		files:  make(map[string][]byte),
	}
	ops.files[filepath.Join(runDir, "rootless-netns", "rootless-netns-conn.pid")] =
		[]byte(fmt.Sprintf("%d\n", aardvarkTestPastaPID))
	ops.files[aardvarkTestProcPath(aardvarkTestPastaPID, "stat")] =
		aardvarkTestStat(aardvarkTestPastaPID, "pasta", 500)
	ops.files[filepath.Join(runDir, "aardvark-dns", "aardvark.pid")] =
		[]byte(fmt.Sprintf("%d\n", aardvarkTestAardvarkPID))
	ops.files[aardvarkTestProcPath(aardvarkTestAardvarkPID, "stat")] =
		aardvarkTestStat(aardvarkTestAardvarkPID, "aardvark-dns", aardvarkStart)
	ops.files[aardvarkTestProcPath(aardvarkTestAardvarkPID, "comm")] = []byte("aardvark-dns\n")
	return ops
}

func newAardvarkTestServer() *Server {
	return &Server{config: Config{Mode: systemd.ModeRootless}}
}

func TestCheckStaleAardvarkHealthy(t *testing.T) {
	ops := newAardvarkTestOps(t, 900)
	ops.listFunc = func() ([]podman.ContainerInfo, error) {
		t.Error("a healthy check must not list containers")
		return nil, nil
	}
	server := newAardvarkTestServer()
	server.checkStaleAardvark(ops.ops())
	if len(ops.kills) != 0 || len(ops.restarts) != 0 {
		t.Fatalf("healthy check killed %v and restarted %v, want nothing", ops.kills, ops.restarts)
	}
}

func TestCheckStaleAardvarkKillsAndRestartsFirstUnit(t *testing.T) {
	ops := newAardvarkTestOps(t, 100) // started before pasta at 500
	ops.containers = []podman.ContainerInfo{
		{State: "running", Networks: []string{"podman", "q8s-default"},
			Labels: map[string]string{"PODMAN_SYSTEMD_UNIT": "z-pod.service"}},
		{State: "running", Networks: []string{"q8s-default"},
			Labels: map[string]string{"PODMAN_SYSTEMD_UNIT": "a-pod.service"}},
		{State: "exited", Networks: []string{"q8s-default"},
			Labels: map[string]string{"PODMAN_SYSTEMD_UNIT": "b-pod.service"}},
		{State: "running", Networks: []string{"podman"},
			Labels: map[string]string{"PODMAN_SYSTEMD_UNIT": "c-pod.service"}},
		{State: "running", Networks: []string{"q8s-default"}, Labels: nil},
	}
	server := newAardvarkTestServer()
	server.config.ServiceNet = svcnet.NewApplier(svcnet.ApplierConfig{
		Rootless:    true,
		AardvarkDir: t.TempDir(),
		Runner:      &svcNetTestRunner{},
	})

	server.checkStaleAardvark(ops.ops())

	if len(ops.kills) != 1 || ops.kills[0] != syscall.SIGTERM {
		t.Fatalf("kill signals = %v, want one SIGTERM", ops.kills)
	}
	if len(ops.restarts) != 1 || ops.restarts[0] != "a-pod.service" {
		t.Fatalf("restarts = %v, want [a-pod.service]", ops.restarts)
	}
	server.serviceNet.mu.Lock()
	scheduled := server.serviceNet.full
	if server.serviceNet.timer != nil {
		server.serviceNet.timer.Stop()
		server.serviceNet.timer = nil
	}
	server.serviceNet.mu.Unlock()
	if !scheduled {
		t.Fatal("a repair must schedule a full service network apply")
	}

	// A second pass within the cooldown must not kill or restart again.
	ops.files[aardvarkTestProcPath(aardvarkTestAardvarkPID, "stat")] =
		aardvarkTestStat(aardvarkTestAardvarkPID, "aardvark-dns", 100)
	ops.files[aardvarkTestProcPath(aardvarkTestAardvarkPID, "comm")] = []byte("aardvark-dns\n")
	server.checkStaleAardvark(ops.ops())
	if len(ops.kills) != 1 || len(ops.restarts) != 1 {
		t.Fatalf("within cooldown: kills = %v, restarts = %v, want one each", ops.kills, ops.restarts)
	}

	// After the cooldown the same stale process is repaired again.
	ops.now = ops.now.Add(aardvarkRepairCooldown + time.Minute)
	server.checkStaleAardvark(ops.ops())
	if len(ops.kills) != 2 || len(ops.restarts) != 2 {
		t.Fatalf("after cooldown: kills = %v, restarts = %v, want two each", ops.kills, ops.restarts)
	}
}

func TestCheckStaleAardvarkNoCandidateKillsOnly(t *testing.T) {
	ops := newAardvarkTestOps(t, 100)
	ops.containers = []podman.ContainerInfo{
		{State: "running", Networks: []string{"podman"},
			Labels: map[string]string{"PODMAN_SYSTEMD_UNIT": "other.service"}},
	}
	server := newAardvarkTestServer()
	server.checkStaleAardvark(ops.ops())
	if len(ops.kills) != 1 || ops.kills[0] != syscall.SIGTERM {
		t.Fatalf("kill signals = %v, want one SIGTERM", ops.kills)
	}
	if len(ops.restarts) != 0 {
		t.Fatalf("restarts = %v, want none without a candidate", ops.restarts)
	}
}

func TestCheckStaleAardvarkContainerListErrorKillsOnly(t *testing.T) {
	ops := newAardvarkTestOps(t, 100)
	ops.listErr = fmt.Errorf("podman ps: no such file")
	server := newAardvarkTestServer()
	server.checkStaleAardvark(ops.ops())
	if len(ops.kills) != 1 || len(ops.restarts) != 0 {
		t.Fatalf("kills = %v, restarts = %v, want one kill and no restart", ops.kills, ops.restarts)
	}
}

func TestCheckStaleAardvarkRootfulDoesNothing(t *testing.T) {
	server := &Server{config: Config{
		Mode:       systemd.ModeRootful,
		ServiceNet: svcnet.NewApplier(svcnet.ApplierConfig{}),
	}}
	if server.aardvarkCheckEnabled() {
		t.Fatal("rootful server must not check for a stale aardvark-dns")
	}
	server.CheckStaleAardvark()
	if !server.aardvark.lastRepair.IsZero() || server.aardvark.running {
		t.Fatalf("rootful server changed aardvark state: lastRepair %v, running %v",
			server.aardvark.lastRepair, server.aardvark.running)
	}
}

func TestCheckStaleAardvarkNeedsServiceNetwork(t *testing.T) {
	server := &Server{config: Config{Mode: systemd.ModeRootless}}
	if server.aardvarkCheckEnabled() {
		t.Fatal("a server without ServiceNet must not check for a stale aardvark-dns")
	}
}

func TestStaleAardvarkUnit(t *testing.T) {
	containers := []podman.ContainerInfo{
		{State: "running", Networks: []string{"q8s-b"}, Labels: map[string]string{"PODMAN_SYSTEMD_UNIT": "b-pod.service"}},
		{State: "running", Networks: []string{"q8s-a"}, Labels: map[string]string{"PODMAN_SYSTEMD_UNIT": "a-pod.service"}},
		{State: "created", Networks: []string{"q8s-a"}, Labels: map[string]string{"PODMAN_SYSTEMD_UNIT": "c-pod.service"}},
		{State: "running", Networks: []string{"q8s-a"}},
		{State: "running", Networks: []string{"podman"}, Labels: map[string]string{"PODMAN_SYSTEMD_UNIT": "d-pod.service"}},
	}
	if got := staleAardvarkUnit(containers); got != "a-pod.service" {
		t.Fatalf("staleAardvarkUnit = %q, want a-pod.service", got)
	}
	if got := staleAardvarkUnit(nil); got != "" {
		t.Fatalf("staleAardvarkUnit(nil) = %q, want empty", got)
	}
}

// A pid reused by another program is never signalled: the repair only
// restarts a unit so netavark starts a new aardvark-dns.
func TestCheckStaleAardvarkReusedPIDIsNotKilled(t *testing.T) {
	ops := newAardvarkTestOps(t, 600)
	ops.files[aardvarkTestProcPath(aardvarkTestAardvarkPID, "comm")] = []byte("bash\n")
	network := filepath.Join(ops.runDir, "aardvark-dns", "q8s-demo")
	content := []byte("10.89.0.1\nabc123 10.89.0.5  web\n")
	if err := os.MkdirAll(filepath.Dir(network), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(network, content, 0o644); err != nil {
		t.Fatal(err)
	}
	ops.files[network] = content
	ops.containers = []podman.ContainerInfo{
		{State: "running", Networks: []string{"q8s-demo"},
			Labels: map[string]string{"PODMAN_SYSTEMD_UNIT": "demo_web-pod.service"}},
	}
	server := newAardvarkTestServer()
	server.checkStaleAardvark(ops.ops())
	if len(ops.kills) != 0 {
		t.Fatalf("kill signals = %v, want none for a reused pid", ops.kills)
	}
	if len(ops.restarts) != 1 || ops.restarts[0] != "demo_web-pod.service" {
		t.Fatalf("restarts = %v, want demo_web-pod.service", ops.restarts)
	}
}
