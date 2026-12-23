package systemd

import (
	"testing"
	"time"
)

func TestParseUnitStateTimestamps(t *testing.T) {
	out := "ActiveState=inactive\n" +
		"SubState=dead\n" +
		"Result=success\n" +
		"NRestarts=2\n" +
		"ExecMainStatus=0\n" +
		"ExecMainStartTimestamp=@1700000000\n" +
		"ExecMainExitTimestamp=@1700000300\n"
	got := parseUnitState(out)
	wantStart := time.Unix(1700000000, 0)
	if !got.MainStart.Equal(wantStart) {
		t.Errorf("MainStart = %v, want %v", got.MainStart, wantStart)
	}
	wantExit := time.Unix(1700000300, 0)
	if !got.MainExit.Equal(wantExit) {
		t.Errorf("MainExit = %v, want %v", got.MainExit, wantExit)
	}
}

func TestParseUnitStateMissingTimestamps(t *testing.T) {
	got := parseUnitState("ActiveState=active\nExecMainStartTimestamp=\nExecMainExitTimestamp=\n")
	if !got.MainStart.IsZero() {
		t.Errorf("MainStart = %v, want zero for an empty timestamp", got.MainStart)
	}
	if !got.MainExit.IsZero() {
		t.Errorf("MainExit = %v, want zero for an empty timestamp", got.MainExit)
	}
}

func TestParseTimestampIgnoresInvalidValues(t *testing.T) {
	for _, value := range []string{"", "@", "@not-a-number", "@0", "@-5"} {
		if got := parseTimestamp(value); !got.IsZero() {
			t.Errorf("parseTimestamp(%q) = %v, want zero", value, got)
		}
	}
}

func TestParseUnitStateJob(t *testing.T) {
	for _, tc := range []struct {
		name string
		out  string
		want bool
	}{
		{"pending job", "ActiveState=inactive\nJob=123\n", true},
		{"no job zero", "ActiveState=inactive\nJob=0\n", false},
		{"no job empty", "ActiveState=inactive\nJob=\n", false},
		{"no job missing line", "ActiveState=inactive\n", false},
		{"pending job path", "ActiveState=activating\nJob=/org/freedesktop/systemd1/job/42\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseUnitState(tc.out).JobQueued; got != tc.want {
				t.Fatalf("JobQueued = %v, want %v", got, tc.want)
			}
		})
	}
}
