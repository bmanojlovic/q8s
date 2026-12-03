package hostcheck

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type deviceFileInfo struct {
	mode os.FileMode
}

func (d deviceFileInfo) Name() string       { return "device" }
func (d deviceFileInfo) Size() int64        { return 0 }
func (d deviceFileInfo) Mode() os.FileMode  { return d.mode }
func (d deviceFileInfo) ModTime() time.Time { return time.Time{} }
func (d deviceFileInfo) IsDir() bool        { return false }
func (d deviceFileInfo) Sys() interface{}   { return nil }

func deviceEnv(t *testing.T, devices string) *fake {
	t.Helper()
	f := newFake(t, false)
	f.files[filepath.Join(f.env.Dirs.Data, "config.json")] = []byte(`{"devices":` + devices + `}`)
	return f
}

func TestDevicesCheckReportsGoodDevice(t *testing.T) {
	f := deviceEnv(t, `{"example.com/ttyUSB0":"/dev/ttyUSB0"}`)
	f.env.Stat = func(path string) (os.FileInfo, error) {
		return deviceFileInfo{mode: os.ModeCharDevice | 0660}, nil
	}
	f.env.Access = func(path string) bool { return true }

	c, ok := checkDevices(f.env)
	if !ok {
		t.Fatal("check was skipped with a configured device")
	}
	if c.Status != StatusOK {
		t.Fatalf("status = %q, detail %q", c.Status, c.Detail)
	}
	if !strings.Contains(c.Detail, "/dev/ttyUSB0") {
		t.Fatalf("detail does not name the device: %q", c.Detail)
	}
}

func TestDevicesCheckWarnsForMissingDevice(t *testing.T) {
	f := deviceEnv(t, `{"example.com/ttyUSB0":"/dev/ttyUSB0"}`)
	f.env.Stat = func(path string) (os.FileInfo, error) {
		return nil, os.ErrNotExist
	}
	c, ok := checkDevices(f.env)
	if !ok {
		t.Fatal("check was skipped with a configured device")
	}
	if c.Status != StatusWarn {
		t.Fatalf("status = %q, want warn", c.Status)
	}
	if !strings.Contains(c.Detail, "does not exist") {
		t.Fatalf("detail = %q", c.Detail)
	}
}

func TestDevicesCheckWarnsForNonCharacterDevice(t *testing.T) {
	f := deviceEnv(t, `{"example.com/ttyUSB0":"/dev/ttyUSB0"}`)
	f.env.Stat = func(path string) (os.FileInfo, error) {
		return deviceFileInfo{mode: 0660}, nil
	}
	c, ok := checkDevices(f.env)
	if !ok {
		t.Fatal("check was skipped with a configured device")
	}
	if c.Status != StatusWarn || !strings.Contains(c.Detail, "not a character device") {
		t.Fatalf("status = %q, detail = %q", c.Status, c.Detail)
	}
}

func TestDevicesCheckWarnsWhenUserCannotAccess(t *testing.T) {
	f := deviceEnv(t, `{"example.com/ttyUSB0":"/dev/ttyUSB0"}`)
	f.env.Stat = func(path string) (os.FileInfo, error) {
		return deviceFileInfo{mode: os.ModeCharDevice | 0660}, nil
	}
	f.env.Access = func(path string) bool { return false }
	c, ok := checkDevices(f.env)
	if !ok {
		t.Fatal("check was skipped with a configured device")
	}
	if c.Status != StatusWarn || !strings.Contains(c.Detail, "cannot open") {
		t.Fatalf("status = %q, detail = %q", c.Status, c.Detail)
	}
}

func TestDevicesCheckSkippedWithoutDevices(t *testing.T) {
	f := newFake(t, false)
	if _, ok := checkDevices(f.env); ok {
		t.Fatal("check was emitted without a devices configuration")
	}
}
