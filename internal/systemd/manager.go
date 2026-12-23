package systemd

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/coreos/go-systemd/v22/dbus"
	godbus "github.com/godbus/dbus/v5"

	"q8s/internal/fsutil"
)

// UnitState holds the relevant systemd unit state for a container.
type UnitState struct {
	// Load is LoadState: "loaded", or "not-found" when no generator or unit
	// file produced the unit (a quadlet file the generator refused, too).
	Load      string
	Active    string // "active", "inactive", "failed", "activating", "deactivating"
	Sub       string // "running", "dead", "start", "stop", ...
	Result    string // "success", "exit-code", "signal", "" (empty when active)
	NRestarts int    // times systemd has auto-restarted the unit (Restart=on-failure)
	ExitCode  int    // exit code of the main process' last run (ExecMainStatus)
	// MainStart is when the main process last started (ExecMainStartTimestamp);
	// zero when the unit never ran since it was loaded.
	MainStart time.Time
	// MainExit is when the main process last exited (ExecMainExitTimestamp);
	// zero while it is still running or when it never ran.
	MainExit time.Time
	// JobQueued is true when systemd reports a pending job for the unit
	// (Job= is neither empty nor 0).
	JobQueued bool
}

// UnitState queries the unit's ActiveState, SubState, Result, restart count,
// and last exit code via D-Bus. Returns nil if the unit is unknown to systemd
// (never loaded).
func (m *Manager) UnitState(name string) (*UnitState, error) {
	// systemctl show is the most reliable path across loaded/unloaded units.
	args := []string{"show", name, "--timestamp=unix", "--property=LoadState,ActiveState,SubState,Result,NRestarts,ExecMainStatus,ExecMainStartTimestamp,ExecMainExitTimestamp,Job", "--no-pager"}
	out, err := m.RunSystemctl(args...)
	if err != nil {
		return nil, err
	}
	s := parseUnitState(out)
	if s.Active == "" {
		return nil, nil // unit not known
	}
	return s, nil
}

// parseUnitState parses the `systemctl show` output UnitState asks for.
func parseUnitState(out string) *UnitState {
	s := &UnitState{}
	for _, line := range strings.Split(out, "\n") {
		kv := strings.SplitN(strings.TrimSpace(line), "=", 2)
		if len(kv) != 2 {
			continue
		}
		switch kv[0] {
		case "LoadState":
			s.Load = kv[1]
		case "ActiveState":
			s.Active = kv[1]
		case "SubState":
			s.Sub = kv[1]
		case "Result":
			s.Result = kv[1]
		case "NRestarts":
			s.NRestarts, _ = strconv.Atoi(kv[1])
		case "ExecMainStatus":
			s.ExitCode, _ = strconv.Atoi(kv[1])
		case "ExecMainStartTimestamp":
			s.MainStart = parseTimestamp(kv[1])
		case "ExecMainExitTimestamp":
			s.MainExit = parseTimestamp(kv[1])
		case "Job":
			job := strings.TrimSpace(kv[1])
			s.JobQueued = job != "" && job != "0"
		}
	}
	return s
}

// parseTimestamp parses a systemctl timestamp printed with --timestamp=unix,
// which is "@<seconds>". Empty means the unit never ran or is still running.
func parseTimestamp(value string) time.Time {
	sec, err := strconv.ParseInt(strings.TrimPrefix(value, "@"), 10, 64)
	if err != nil || sec <= 0 {
		return time.Time{}
	}
	return time.Unix(sec, 0)
}

// RestartUnit restarts a systemd unit.
func (m *Manager) RestartUnit(name string) error {
	ctx := context.Background()
	_, err := m.conn.RestartUnitContext(ctx, name, "replace", nil)
	return err
}

// Mode represents rootful or rootless systemd mode.
type Mode string

const (
	ModeRootful  Mode = "rootful"
	ModeRootless Mode = "rootless"
)

// Manager handles systemd operations.
type Manager struct {
	mode Mode
	conn *dbus.Conn
}

// NewManager creates a new systemd Manager.
func NewManager(mode Mode) (*Manager, error) {
	var conn *dbus.Conn
	var err error

	if mode == ModeRootful {
		conn, err = dbus.NewSystemConnectionContext(context.Background())
	} else {
		// Build a proper unix:path= address so dbus can connect regardless
		// of env format; userBusPath owns that knowledge for the signal
		// subscription too.
		conn, err = dbus.NewConnection(func() (*godbus.Conn, error) {
			return dialBus(ModeRootless)
		})
	}
	if err != nil {
		return nil, fmt.Errorf("failed to connect to systemd: %w", err)
	}

	return &Manager{mode: mode, conn: conn}, nil
}

// Close closes the D-Bus connection.
func (m *Manager) Close() {
	if m.conn != nil {
		m.conn.Close()
	}
}

// DaemonReload runs systemctl daemon-reload.
func (m *Manager) DaemonReload() error {
	ctx := context.Background()
	if m.mode == ModeRootful {
		return m.conn.ReloadContext(ctx)
	}
	return m.conn.ReloadContext(ctx)
}

// StartUnit starts a systemd unit.
func (m *Manager) StartUnit(name string) error {
	ctx := context.Background()
	_, err := m.conn.StartUnitContext(ctx, name, "replace", nil)
	return err
}

// ResetFailedUnit clears a unit's failed state, including a start limit hit.
// A unit that systemd marked failed with Result=start-limit-hit cannot be
// started again until its start-limit counters are reset.
func (m *Manager) ResetFailedUnit(name string) error {
	return m.conn.ResetFailedUnitContext(context.Background(), name)
}

// StopUnit stops a unit and, once the stop job finishes, clears its failed
// state. q8s stops units only to remove them; without the reset a removed
// unit stays in systemctl --failed as "not-found failed". The API does not
// wait for the stop: the reset runs in the background after the job is done,
// so a failure during the stop is cleared too.
func (m *Manager) StopUnit(name string) error {
	done := make(chan string, 1)
	if _, err := m.conn.StopUnitContext(context.Background(), name, "replace", done); err != nil {
		return err
	}
	go func() {
		select {
		case <-done:
		case <-time.After(2 * time.Minute):
		}
		_ = m.conn.ResetFailedUnitContext(context.Background(), name)
	}()
	return nil
}

// EnableUnit enables a systemd unit (creates symlinks in WantedBy).
func (m *Manager) EnableUnit(name string) error {
	ctx := context.Background()
	_, _, err := m.conn.EnableUnitFilesContext(ctx, []string{name}, false, false)
	return err
}

// DisableUnit disables a systemd unit.
func (m *Manager) DisableUnit(name string) error {
	ctx := context.Background()
	_, err := m.conn.DisableUnitFilesContext(ctx, []string{name}, false)
	return err
}

// LinkUnitFiles copies unit files to the systemd directory.
func (m *Manager) LinkUnitFiles(paths []string) error {
	ctx := context.Background()
	_, err := m.conn.LinkUnitFilesContext(ctx, paths, false, false)
	return err
}

// ListUnits returns all loaded units.
func (m *Manager) ListUnits() ([]dbus.UnitStatus, error) {
	ctx := context.Background()
	return m.conn.ListUnitsContext(ctx)
}

// UnitExists checks if a unit is loaded.
func (m *Manager) UnitExists(name string) (bool, error) {
	ctx := context.Background()
	units, err := m.conn.ListUnitsContext(ctx)
	if err != nil {
		return false, err
	}
	for _, u := range units {
		if u.Name == name {
			return true, nil
		}
	}
	return false, nil
}

// WriteUnitFile writes a systemd unit file to the appropriate directory.
func (m *Manager) WriteUnitFile(name, content string) error {
	var dir string
	if m.mode == ModeRootful {
		dir = "/etc/systemd/system"
	} else {
		xdgConfig := os.Getenv("XDG_CONFIG_HOME")
		if xdgConfig == "" {
			home := os.Getenv("HOME")
			if home == "" {
				home = os.Getenv("USERPROFILE")
			}
			if home == "" {
				return fmt.Errorf("HOME not set")
			}
			xdgConfig = filepath.Join(home, ".config")
		}
		dir = filepath.Join(xdgConfig, "systemd", "user")
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("failed to create directory: %w", err)
	}
	path := filepath.Join(dir, name)
	if err := fsutil.WriteFileAtomic(path, []byte(content), 0644); err != nil {
		return fmt.Errorf("failed to write unit file: %w", err)
	}
	return nil
}

// ReadUnitFile reads a systemd unit file.
func (m *Manager) ReadUnitFile(name string) (string, error) {
	var dir string
	if m.mode == ModeRootful {
		dir = "/etc/systemd/system"
	} else {
		xdgConfig := os.Getenv("XDG_CONFIG_HOME")
		if xdgConfig == "" {
			xdgConfig = filepath.Join(os.Getenv("HOME"), ".config")
		}
		dir = filepath.Join(xdgConfig, "systemd", "user")
	}
	path := filepath.Join(dir, name)
	content, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("failed to read unit file %s: %w", name, err)
	}
	return string(content), nil
}

// systemctlTimeout bounds one-shot systemctl calls. The reconcile loop
// queries unit state through this on every pass; a hung systemctl would
// freeze reconciliation indefinitely without a deadline.
const systemctlTimeout = 15 * time.Second

// RunSystemctl runs a systemctl command and returns output.
func (m *Manager) RunSystemctl(args ...string) (string, error) {
	cmdArgs := append([]string{"--no-pager"}, args...)
	if m.mode == ModeRootless {
		cmdArgs = append([]string{"--user"}, cmdArgs...)
	}
	ctx, cancel := context.WithTimeout(context.Background(), systemctlTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "systemctl", cmdArgs...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("systemctl %s: %w: %s", args, err, string(output))
	}
	return string(output), nil
}
