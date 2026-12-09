package hostcheck

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"q8s/internal/svcnet"
)

func hostcheckProcPath(pid int, name string) string {
	return filepath.Join("/proc", fmt.Sprintf("%d", pid), name)
}

func hostcheckStat(pid int, comm string, startTime uint64) []byte {
	return []byte(fmt.Sprintf("%d (%s) S 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 %d 0 0\n",
		pid, comm, startTime))
}

func TestAardvarkCheck(t *testing.T) {
	const (
		pastaPID    = 200
		aardvarkPID = 300
	)
	runDir := svcnet.RootlessNetworksRunDir(1000)
	pastaPIDFile := filepath.Join(runDir, "rootless-netns", "rootless-netns-conn.pid")
	aardvarkPIDFile := filepath.Join(runDir, "aardvark-dns", "aardvark.pid")

	t.Run("no rootless netns", func(t *testing.T) {
		f := newFake(t, false)
		c := checkAardvark(f.env)
		if c.Status != StatusOK {
			t.Fatalf("status = %s, want ok (%s)", c.Status, c.Detail)
		}
	})

	t.Run("healthy", func(t *testing.T) {
		f := newFake(t, false)
		f.files[pastaPIDFile] = []byte(fmt.Sprintf("%d\n", pastaPID))
		f.files[hostcheckProcPath(pastaPID, "stat")] = hostcheckStat(pastaPID, "pasta", 500)
		f.files[aardvarkPIDFile] = []byte(fmt.Sprintf("%d\n", aardvarkPID))
		f.files[hostcheckProcPath(aardvarkPID, "stat")] = hostcheckStat(aardvarkPID, "aardvark-dns", 900)
		f.files[hostcheckProcPath(aardvarkPID, "comm")] = []byte("aardvark-dns\n")
		c := checkAardvark(f.env)
		if c.Status != StatusOK {
			t.Fatalf("status = %s, want ok (%s)", c.Status, c.Detail)
		}
	})

	t.Run("stale", func(t *testing.T) {
		f := newFake(t, false)
		f.files[pastaPIDFile] = []byte(fmt.Sprintf("%d\n", pastaPID))
		f.files[hostcheckProcPath(pastaPID, "stat")] = hostcheckStat(pastaPID, "pasta", 500)
		f.files[aardvarkPIDFile] = []byte(fmt.Sprintf("%d\n", aardvarkPID))
		f.files[hostcheckProcPath(aardvarkPID, "stat")] = hostcheckStat(aardvarkPID, "aardvark-dns", 100)
		f.files[hostcheckProcPath(aardvarkPID, "comm")] = []byte("aardvark-dns\n")
		c := checkAardvark(f.env)
		if c.Status != StatusWarn {
			t.Fatalf("status = %s, want warn (%s)", c.Status, c.Detail)
		}
		if c.Loss == "" || c.Fix == "" {
			t.Fatalf("stale check needs loss and fix, got %+v", c)
		}
		want := fmt.Sprintf("kill %d", aardvarkPID)
		if !strings.Contains(c.Fix, want) || !strings.Contains(c.Fix, "never `podman network reload`") {
			t.Fatalf("fix = %q, want it to contain %q and the network reload warning", c.Fix, want)
		}
	})
}

func TestAardvarkCheckIsRootlessOnly(t *testing.T) {
	rootless := newFake(t, false)
	if got := getCheck(t, Run(rootless.env), "aardvark-dns"); got.ID != "aardvark-dns" {
		t.Fatalf("rootless report has no aardvark-dns check: %v", checkIDs(Run(rootless.env)))
	}
	rootful := newFake(t, true)
	for _, c := range Run(rootful.env).Checks {
		if c.ID == "aardvark-dns" {
			t.Fatalf("rootful report must not emit the aardvark-dns check, got %+v", c)
		}
	}
}
