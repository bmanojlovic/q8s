package volumeown

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func TestModeBits(t *testing.T) {
	cases := []struct {
		name     string
		readOnly bool
		fileIn   os.FileMode
		fileWant os.FileMode
		dirIn    os.FileMode
		dirWant  os.FileMode
	}{
		{"read-only", true, 0400, 0440, 0700, 0750 | os.ModeSetgid},
		{"read-only keeps write", true, 0600, 0640, 0777, 0777 | os.ModeSetgid},
		{"writable", false, 0600, 0660, 0700, 0770 | os.ModeSetgid},
		{"writable keeps exec", false, 0755, 0775, 0755, 0775 | os.ModeSetgid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ApplyFileMode(tc.fileIn, tc.readOnly); got != tc.fileWant {
				t.Errorf("ApplyFileMode(%o) = %v, want %v", tc.fileIn, got, tc.fileWant)
			}
			if got := ApplyDirMode(tc.dirIn, tc.readOnly); got != tc.dirWant {
				t.Errorf("ApplyDirMode(%o) = %v, want %v", tc.dirIn, got, tc.dirWant)
			}
		})
	}
}

func TestRootMatches(t *testing.T) {
	readOnlyDir := ApplyDirMode(0700, true)
	if !RootMatches(readOnlyDir, 1000, 1000, true) {
		t.Fatal("matching root group and bits were not accepted")
	}
	if RootMatches(readOnlyDir, 1000, 1001, true) {
		t.Fatal("different group matched")
	}
	if RootMatches(0750, 1000, 1000, true) {
		t.Fatal("missing setgid matched")
	}
	if RootMatches(0500|os.ModeSetgid, 1000, 1000, true) {
		t.Fatal("missing group read matched")
	}
	if RootMatches(0750|os.ModeSetgid, 1000, 1000, false) {
		t.Fatal("read-only bits matched a writable volume")
	}
}

func applyTempTree(t *testing.T, dir string) {
	t.Helper()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte("alice"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "nested"), []byte("bob"), 0400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dir, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
}

func TestApplyRootfulReadOnlyAndWritable(t *testing.T) {
	gid := int64(os.Getgid())
	for _, tc := range []struct {
		name     string
		readOnly bool
		fileMode os.FileMode
		dirMode  os.FileMode
		existing os.FileMode
		nested   os.FileMode
	}{
		{"read-only", true, 0640, 0750 | os.ModeSetgid, 0640, 0440},
		{"writable", false, 0660, 0770 | os.ModeSetgid, 0660, 0660},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			applyTempTree(t, dir)
			if err := Apply(dir, gid, tc.readOnly, corev1.FSGroupChangeAlways); err != nil {
				t.Fatalf("Apply: %v", err)
			}
			check := func(path string, want os.FileMode) {
				t.Helper()
				info, err := os.Lstat(path)
				if err != nil {
					t.Fatal(err)
				}
				got := info.Mode() & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
				if got != want {
					t.Errorf("%s mode = %v, want %v", path, got, want)
				}
				st := info.Sys().(*syscall.Stat_t)
				if int64(st.Gid) != gid {
					t.Errorf("%s gid = %d, want %d", path, st.Gid, gid)
				}
			}
			check(dir, tc.dirMode)
			check(filepath.Join(dir, "sub"), tc.dirMode)
			check(filepath.Join(dir, "file"), tc.fileMode)
			// 0400 OR 0440 = 0440 for read-only, 0400 OR 0660 = 0660 for writable.
			check(filepath.Join(dir, "sub", "nested"), tc.nested)
		})
	}
}

func TestApplyOnRootMismatchSkipsAndAlwaysWalks(t *testing.T) {
	dir := t.TempDir()
	applyTempTree(t, dir)
	gid := int64(os.Getgid())
	if err := Apply(dir, gid, true, corev1.FSGroupChangeAlways); err != nil {
		t.Fatalf("initial Apply: %v", err)
	}
	child := filepath.Join(dir, "file")
	if err := os.Chmod(child, 0600); err != nil {
		t.Fatal(err)
	}
	if err := Apply(dir, gid, true, corev1.FSGroupChangeOnRootMismatch); err != nil {
		t.Fatalf("OnRootMismatch Apply: %v", err)
	}
	info, err := os.Lstat(child)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("OnRootMismatch walked a matching root: child mode = %o", info.Mode().Perm())
	}
	if err := Apply(dir, gid, true, corev1.FSGroupChangeAlways); err != nil {
		t.Fatalf("Always Apply: %v", err)
	}
	info, err = os.Lstat(child)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0640 {
		t.Fatalf("Always did not apply child bits: mode = %o, want 0640", info.Mode().Perm())
	}
}

func TestApplyDoesNotFollowSymlinks(t *testing.T) {
	outside := t.TempDir()
	outsideDir := filepath.Join(outside, "real")
	if err := os.Mkdir(outsideDir, 0700); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outsideDir, "secret")
	if err := os.WriteFile(outsideFile, []byte("alice"), 0600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Symlink(outsideFile, filepath.Join(dir, "link-file")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(dir, "link-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "real-file"), []byte("bob"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Apply(dir, int64(os.Getgid()), true, corev1.FSGroupChangeAlways); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	info, err := os.Lstat(outsideFile)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("symlink target file mode changed to %o", info.Mode().Perm())
	}
	info, err = os.Lstat(outsideDir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0700 {
		t.Fatalf("symlink target directory mode changed to %o", info.Mode().Perm())
	}
	info, err = os.Lstat(filepath.Join(dir, "real-file"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0640 {
		t.Fatalf("real file mode = %o, want 0640", info.Mode().Perm())
	}
}

func TestApplyRefusesRelativePath(t *testing.T) {
	if err := Apply("relative/path", 0, true, corev1.FSGroupChangeAlways); err == nil {
		t.Fatal("Apply accepted a relative path")
	}
}
