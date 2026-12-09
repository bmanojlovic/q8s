package svcnet

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// AardvarkStatus is the result of checking whether the rootless aardvark-dns
// process still belongs to the current rootless network namespace.
type AardvarkStatus struct {
	Stale bool
	// Running is true only when AardvarkPID is a live aardvark-dns process.
	// A repair may signal the pid only then: a dead or reused pid must never
	// be killed.
	Running     bool
	AardvarkPID int
	PastaPID    int
	Reason      string
}

// RootlessNetworksRunDir returns podman's network runtime directory for one
// rootless user. It is the directory that holds rootless-netns and
// aardvark-dns below it.
func RootlessNetworksRunDir(uid int) string {
	return filepath.Join("/run/user", strconv.Itoa(uid), "containers", "networks")
}

// CheckAardvark reports whether the rootless aardvark-dns process survived a
// recreated rootless network namespace. A netavark in the new namespace sees
// the old pid alive and starts no new aardvark-dns, so every q8s bridge
// network loses DNS. The check reads only files: no process is inspected
// through a fork and nothing is changed. readFile is injectable so tests need
// no real /proc.
//
// The verdict:
//   - no pasta pid file, an unreadable pid, or a dead pasta process means
//     there is no rootless netns, so nothing can be stale;
//   - a missing or unreadable aardvark pid file means there is no aardvark to
//     compare;
//   - a dead aardvark process, or a pid reused by another program, is stale
//     only while an aardvark-dns network file still lists a container: with
//     no container on any network there is nothing to resolve, and netavark
//     starts a new aardvark-dns with the next container;
//   - an aardvark that started before the current pasta is stale;
//   - everything else is healthy.
//
// readDir lists the aardvark-dns directory for the dead-process case; nil
// means no listing, and a dead process is then never reported.
func CheckAardvark(runDir string, readFile func(string) ([]byte, error), readDir func(string) ([]os.DirEntry, error)) AardvarkStatus {
	var status AardvarkStatus
	if readFile == nil {
		return status
	}
	pastaPID, pastaStart, ok := rootlessPasta(runDir, readFile)
	if !ok {
		return status
	}
	status.PastaPID = pastaPID

	aardvarkPID, ok := readPIDFile(filepath.Join(runDir, "aardvark-dns", "aardvark.pid"), readFile)
	if !ok {
		return status
	}
	status.AardvarkPID = aardvarkPID

	aardvarkStat, err := readProcStat(readFile, aardvarkPID)
	if err != nil {
		status.Stale = aardvarkHasContainers(runDir, readFile, readDir)
		if status.Stale {
			status.Reason = fmt.Sprintf("aardvark-dns pid %d is not running", aardvarkPID)
		}
		return status
	}
	if !isAardvarkProcess(readFile, aardvarkPID) {
		// The pid was reused by another program, so the pid file no longer
		// describes a live aardvark-dns. Running stays false: that pid is
		// someone else's process.
		status.Stale = aardvarkHasContainers(runDir, readFile, readDir)
		if status.Stale {
			status.Reason = fmt.Sprintf("aardvark-dns pid %d is not an aardvark-dns process", aardvarkPID)
		}
		return status
	}
	status.Running = true
	aardvarkStart, err := procStartTime(aardvarkStat)
	if err != nil {
		status.Stale = true
		status.Reason = fmt.Sprintf("aardvark-dns pid %d has an unreadable start time", aardvarkPID)
		return status
	}
	if aardvarkStart < pastaStart {
		status.Stale = true
		status.Reason = fmt.Sprintf("aardvark-dns pid %d started before the current rootless netns (pasta pid %d)", aardvarkPID, pastaPID)
	}
	return status
}

// RootlessNetnsExists reports whether the rootless network namespace exists:
// its pasta pid file names a live process. It reads two files and forks
// nothing.
func RootlessNetnsExists(runDir string, readFile func(string) ([]byte, error)) bool {
	_, _, ok := rootlessPasta(runDir, readFile)
	return ok
}

// rootlessPasta returns the pid and start time of the pasta process that
// holds the current rootless network namespace.
func rootlessPasta(runDir string, readFile func(string) ([]byte, error)) (int, uint64, bool) {
	pid, ok := readPIDFile(filepath.Join(runDir, "rootless-netns", "rootless-netns-conn.pid"), readFile)
	if !ok {
		return 0, 0, false
	}
	stat, err := readProcStat(readFile, pid)
	if err != nil {
		return 0, 0, false
	}
	start, err := procStartTime(stat)
	if err != nil {
		return 0, 0, false
	}
	return pid, start, true
}

// aardvarkHasContainers reports whether any aardvark-dns network file still
// has a container line, so the network expects a running aardvark-dns.
func aardvarkHasContainers(runDir string, readFile func(string) ([]byte, error), readDir func(string) ([]os.DirEntry, error)) bool {
	if readDir == nil {
		return false
	}
	dir := filepath.Join(runDir, "aardvark-dns")
	entries, err := readDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.IsDir() || entry.Name() == "aardvark.pid" {
			continue
		}
		data, err := readFile(filepath.Join(dir, entry.Name()))
		if err == nil && hasContainerLines(data) {
			return true
		}
	}
	return false
}

// readPIDFile reads a pid file whose content is one positive integer.
func readPIDFile(path string, readFile func(string) ([]byte, error)) (int, bool) {
	data, err := readFile(path)
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}

// readProcStat reads /proc/<pid>/stat, which is also the liveness check: a
// failed read means the process is gone.
func readProcStat(readFile func(string) ([]byte, error), pid int) ([]byte, error) {
	return readFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
}

// isAardvarkProcess guards against pid reuse. The kernel truncates comm to 15
// characters; "aardvark-dns" is shorter than that.
func isAardvarkProcess(readFile func(string) ([]byte, error), pid int) bool {
	data, err := readFile(filepath.Join("/proc", strconv.Itoa(pid), "comm"))
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(data)) == "aardvark-dns"
}

// procStartTime returns field 22 (starttime, clock ticks since boot) of a
// /proc/<pid>/stat line. Field 2 (comm) is in parentheses and can contain
// spaces and parentheses of its own, so parsing starts after the LAST ')'.
// The first field after that is field 3 (state), so starttime is at index
// 22-3 = 19 of the remaining fields.
func procStartTime(stat []byte) (uint64, error) {
	text := string(stat)
	close := strings.LastIndex(text, ")")
	if close < 0 {
		return 0, fmt.Errorf("no closing parenthesis in stat line")
	}
	fields := strings.Fields(text[close+1:])
	const startTimeField = 22
	index := startTimeField - 3
	if index >= len(fields) {
		return 0, fmt.Errorf("stat line has %d fields after comm, need at least %d", len(fields), index+1)
	}
	startTime, err := strconv.ParseUint(fields[index], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse starttime %q: %w", fields[index], err)
	}
	return startTime, nil
}
