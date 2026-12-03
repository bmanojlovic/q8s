package install

import (
	"os"
	"strings"
	"testing"
)

func TestValidateDevicesAcceptsConfiguredDevices(t *testing.T) {
	devices := map[string]string{
		"example.com/ttyUSB0":     "/dev/ttyUSB0",
		"smarter-devices/ttyACM0": "/dev/serial/by-id/zigbee-stick",
	}
	if err := ValidateDevices(devices); err != nil {
		t.Fatalf("ValidateDevices: %v", err)
	}
	if err := ValidateDevices(nil); err != nil {
		t.Fatalf("ValidateDevices(nil): %v", err)
	}
}

func TestValidateDevicesRejectsBadNamesAndPaths(t *testing.T) {
	cases := []struct {
		name    string
		devices map[string]string
		want    string
	}{
		{name: "no domain", devices: map[string]string{"ttyUSB0": "/dev/ttyUSB0"}, want: "domain-prefixed"},
		{name: "empty name", devices: map[string]string{"": "/dev/ttyUSB0"}, want: "must not be empty"},
		{name: "kubernetes.io", devices: map[string]string{"kubernetes.io/ttyUSB0": "/dev/ttyUSB0"}, want: "reserved"},
		{name: "sub kubernetes.io", devices: map[string]string{"demo.kubernetes.io/ttyUSB0": "/dev/ttyUSB0"}, want: "reserved"},
		{name: "requests prefix", devices: map[string]string{"requests.example.com/ttyUSB0": "/dev/ttyUSB0"}, want: "requests."},
		{name: "relative", devices: map[string]string{"example.com/ttyUSB0": "dev/ttyUSB0"}, want: "absolute"},
		{name: "outside dev", devices: map[string]string{"example.com/ttyUSB0": "/etc/passwd"}, want: "/dev/"},
		{name: "unclean", devices: map[string]string{"example.com/ttyUSB0": "/dev/../dev/ttyUSB0"}, want: "clean"},
		{name: "newline", devices: map[string]string{"example.com/ttyUSB0": "/dev/ttyUSB0\nAddDevice=/dev/sda"}, want: "whitespace"},
		{name: "colon", devices: map[string]string{"example.com/ttyUSB0": "/dev/tty:USB0"}, want: "whitespace"},
		{name: "space", devices: map[string]string{"example.com/ttyUSB0": "/dev/tty USB0"}, want: "whitespace"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateDevices(tc.devices)
			if err == nil {
				t.Fatalf("ValidateDevices accepted %v", tc.devices)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not contain %q", err, tc.want)
			}
		})
	}
}

func TestLoadConfigRejectsInvalidDevices(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(ConfigPath(dir), []byte(`{"devices":{"ttyUSB0":"/dev/ttyUSB0"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(dir); err == nil {
		t.Fatal("LoadConfig accepted an invalid device resource name")
	}
}

func TestPersistentConfigDevicesRoundTrip(t *testing.T) {
	dir := t.TempDir()
	want := PersistentConfig{
		Name:        "demo",
		Port:        6443,
		ServiceCIDR: "192.0.2.0/24",
		Devices:     map[string]string{"example.com/ttyUSB0": "/dev/ttyUSB0"},
	}
	if err := SaveConfig(dir, want); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	got, err := LoadConfig(dir)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(got.Devices) != 1 || got.Devices["example.com/ttyUSB0"] != "/dev/ttyUSB0" {
		t.Fatalf("devices = %v, want %v", got.Devices, want.Devices)
	}
}
