package systemd

import "testing"

func TestParseUnitStateLoadState(t *testing.T) {
	s := parseUnitState("LoadState=not-found\nActiveState=inactive\nSubState=dead\n")
	if s.Load != "not-found" || s.Active != "inactive" {
		t.Fatalf("got Load=%q Active=%q", s.Load, s.Active)
	}
	if s := parseUnitState("LoadState=loaded\nActiveState=active\n"); s.Load != "loaded" {
		t.Fatalf("got Load=%q, want loaded", s.Load)
	}
}
