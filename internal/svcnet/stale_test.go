package svcnet

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

const staleTestRunDir = "/run/user/1000/containers/networks"

func staleTestPastaPIDPath() string {
	return filepath.Join(staleTestRunDir, "rootless-netns", "rootless-netns-conn.pid")
}

func staleTestAardvarkPIDPath() string {
	return filepath.Join(staleTestRunDir, "aardvark-dns", "aardvark.pid")
}

func staleTestProcPath(pid int, name string) string {
	return filepath.Join("/proc", fmt.Sprintf("%d", pid), name)
}

// staleTestStat builds a /proc/<pid>/stat line with the fields CheckAardvark
// reads. comm is placed between parentheses unchanged, so a test can make it
// contain spaces and ')'. starttime is field 22.
func staleTestStat(pid int, comm string, startTime uint64) []byte {
	return []byte(fmt.Sprintf("%d (%s) S 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 %d 0 0\n",
		pid, comm, startTime))
}

func staleTestReader(files map[string][]byte) func(string) ([]byte, error) {
	return func(path string) ([]byte, error) {
		data, ok := files[path]
		if !ok {
			return nil, os.ErrNotExist
		}
		return data, nil
	}
}

// staleTestDirReader lists the direct children of a directory from the same
// fake file map staleTestReader serves.
func staleTestDirReader(files map[string][]byte) func(string) ([]os.DirEntry, error) {
	return func(dir string) ([]os.DirEntry, error) {
		var entries []os.DirEntry
		for path := range files {
			if filepath.Dir(path) == dir {
				entries = append(entries, staleTestEntry(filepath.Base(path)))
			}
		}
		if entries == nil {
			return nil, os.ErrNotExist
		}
		return entries, nil
	}
}

type staleTestEntry string

func (e staleTestEntry) Name() string               { return string(e) }
func (e staleTestEntry) IsDir() bool                { return false }
func (e staleTestEntry) Type() os.FileMode          { return 0 }
func (e staleTestEntry) Info() (os.FileInfo, error) { return nil, os.ErrInvalid }

func TestCheckAardvark(t *testing.T) {
	const (
		pastaPID    = 200
		aardvarkPID = 300
	)
	pastaUp := func(files map[string][]byte) {
		files[staleTestPastaPIDPath()] = []byte(fmt.Sprintf("%d\n", pastaPID))
		files[staleTestProcPath(pastaPID, "stat")] = staleTestStat(pastaPID, "pasta", 500)
	}
	aardvarkAlive := func(files map[string][]byte, comm string, startTime uint64) {
		files[staleTestAardvarkPIDPath()] = []byte(fmt.Sprintf("%d\n", aardvarkPID))
		files[staleTestProcPath(aardvarkPID, "stat")] = staleTestStat(aardvarkPID, comm, startTime)
		files[staleTestProcPath(aardvarkPID, "comm")] = []byte(comm + "\n")
	}

	containerOnNetwork := func(files map[string][]byte) {
		files[filepath.Join(staleTestRunDir, "aardvark-dns", "q8s-demo")] = []byte(
			"10.89.0.1\nabc123 10.89.0.5  web,web-0\nq8ssvc1 10.89.0.9  svc\n")
	}

	tests := []struct {
		name  string
		files func() map[string][]byte
		want  AardvarkStatus
	}{
		{
			name:  "no pasta pid file",
			files: func() map[string][]byte { return map[string][]byte{} },
			want:  AardvarkStatus{},
		},
		{
			name: "unreadable pasta pid",
			files: func() map[string][]byte {
				return map[string][]byte{staleTestPastaPIDPath(): []byte("not a pid\n")}
			},
			want: AardvarkStatus{},
		},
		{
			name: "pasta process is dead",
			files: func() map[string][]byte {
				files := map[string][]byte{staleTestPastaPIDPath(): []byte(fmt.Sprintf("%d\n", pastaPID))}
				return files
			},
			want: AardvarkStatus{},
		},
		{
			name: "no aardvark pid file",
			files: func() map[string][]byte {
				files := map[string][]byte{}
				pastaUp(files)
				return files
			},
			want: AardvarkStatus{PastaPID: pastaPID},
		},
		{
			name: "unreadable aardvark pid",
			files: func() map[string][]byte {
				files := map[string][]byte{}
				pastaUp(files)
				files[staleTestAardvarkPIDPath()] = []byte("\n")
				return files
			},
			want: AardvarkStatus{PastaPID: pastaPID},
		},
		{
			name: "aardvark process is dead",
			files: func() map[string][]byte {
				files := map[string][]byte{}
				pastaUp(files)
				files[staleTestAardvarkPIDPath()] = []byte(fmt.Sprintf("%d\n", aardvarkPID))
				containerOnNetwork(files)
				return files
			},
			want: AardvarkStatus{
				Stale:       true,
				AardvarkPID: aardvarkPID,
				PastaPID:    pastaPID,
				Reason:      fmt.Sprintf("aardvark-dns pid %d is not running", aardvarkPID),
			},
		},
		{
			name: "aardvark pid was reused by another process",
			files: func() map[string][]byte {
				files := map[string][]byte{}
				pastaUp(files)
				aardvarkAlive(files, "bash", 600)
				containerOnNetwork(files)
				return files
			},
			want: AardvarkStatus{
				Stale:       true,
				AardvarkPID: aardvarkPID,
				PastaPID:    pastaPID,
				Reason:      fmt.Sprintf("aardvark-dns pid %d is not an aardvark-dns process", aardvarkPID),
			},
		},
		{
			name: "aardvark started before the current pasta",
			files: func() map[string][]byte {
				files := map[string][]byte{}
				pastaUp(files)
				aardvarkAlive(files, "aardvark-dns", 400)
				return files
			},
			want: AardvarkStatus{
				Stale:       true,
				AardvarkPID: aardvarkPID,
				PastaPID:    pastaPID,
				Running:     true,
				Reason: fmt.Sprintf("aardvark-dns pid %d started before the current rootless netns (pasta pid %d)",
					aardvarkPID, pastaPID),
			},
		},
		{
			name: "dead aardvark with no container on any network is not stale",
			files: func() map[string][]byte {
				files := map[string][]byte{}
				pastaUp(files)
				files[staleTestAardvarkPIDPath()] = []byte(fmt.Sprintf("%d\n", aardvarkPID))
				files[filepath.Join(staleTestRunDir, "aardvark-dns", "q8s-demo")] = []byte("10.89.0.1\nq8ssvc1 10.89.0.9  svc\n")
				return files
			},
			want: AardvarkStatus{AardvarkPID: aardvarkPID, PastaPID: pastaPID},
		},
		{
			name: "reused pid with no container on any network is not stale",
			files: func() map[string][]byte {
				files := map[string][]byte{}
				pastaUp(files)
				aardvarkAlive(files, "bash", 600)
				return files
			},
			want: AardvarkStatus{AardvarkPID: aardvarkPID, PastaPID: pastaPID},
		},
		{
			name: "aardvark started with the current pasta",
			files: func() map[string][]byte {
				files := map[string][]byte{}
				pastaUp(files)
				aardvarkAlive(files, "aardvark-dns", 500)
				return files
			},
			want: AardvarkStatus{Running: true, AardvarkPID: aardvarkPID, PastaPID: pastaPID},
		},
		{
			name: "aardvark started after the current pasta",
			files: func() map[string][]byte {
				files := map[string][]byte{}
				pastaUp(files)
				aardvarkAlive(files, "aardvark-dns", 900)
				return files
			},
			want: AardvarkStatus{Running: true, AardvarkPID: aardvarkPID, PastaPID: pastaPID},
		},
		{
			name: "pasta comm with spaces and a closing parenthesis",
			files: func() map[string][]byte {
				files := map[string][]byte{}
				files[staleTestPastaPIDPath()] = []byte(fmt.Sprintf("%d\n", pastaPID))
				files[staleTestProcPath(pastaPID, "stat")] = staleTestStat(pastaPID, "pasta ) helper (x", 500)
				aardvarkAlive(files, "aardvark-dns", 700)
				return files
			},
			want: AardvarkStatus{Running: true, AardvarkPID: aardvarkPID, PastaPID: pastaPID},
		},
		{
			name: "aardvark comm with spaces and a closing parenthesis is not aardvark",
			files: func() map[string][]byte {
				files := map[string][]byte{}
				pastaUp(files)
				aardvarkAlive(files, "aardvark ) dns", 700)
				containerOnNetwork(files)
				return files
			},
			want: AardvarkStatus{
				Stale:       true,
				AardvarkPID: aardvarkPID,
				PastaPID:    pastaPID,
				Reason:      fmt.Sprintf("aardvark-dns pid %d is not an aardvark-dns process", aardvarkPID),
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			files := test.files()
			got := CheckAardvark(staleTestRunDir, staleTestReader(files), staleTestDirReader(files))
			if got != test.want {
				t.Fatalf("CheckAardvark = %+v, want %+v", got, test.want)
			}
		})
	}
}

func TestProcStartTime(t *testing.T) {
	// comm contains a space and a ')' on purpose: a parser that splits after
	// the first ')' reads the wrong field.
	stat := staleTestStat(42, "a ) b c", 12345)
	got, err := procStartTime(stat)
	if err != nil {
		t.Fatalf("procStartTime: %v", err)
	}
	if got != 12345 {
		t.Fatalf("procStartTime = %d, want 12345", got)
	}
	if _, err := procStartTime([]byte("no parentheses here")); err == nil {
		t.Fatal("expected a stat line without comm to fail")
	}
	if _, err := procStartTime([]byte("1 (short) S 1")); err == nil {
		t.Fatal("expected a stat line without starttime to fail")
	}
}

func TestRootlessNetworksRunDir(t *testing.T) {
	if got, want := RootlessNetworksRunDir(1000), "/run/user/1000/containers/networks"; got != want {
		t.Fatalf("RootlessNetworksRunDir(1000) = %q, want %q", got, want)
	}
}
