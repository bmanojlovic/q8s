package names_test

import (
	"regexp"
	"strings"
	"testing"

	"q8s/internal/names"
)

func TestPVCVolumeUIDForm(t *testing.T) {
	got := names.PVCVolumeNameWithUID("demo", "data", "12345678-90ab-cdef-1234-567890abcdef")
	if want := "demo_data_12345678"; got != want {
		t.Fatalf("PVCVolumeNameWithUID = %q, want %q", got, want)
	}
	if got := names.Host(names.KindPVCVolumeUID, "demo", "data", "12345678-90ab-cdef-1234-567890abcdef"); got != "demo_data_12345678" {
		t.Fatalf("Host(KindPVCVolumeUID) = %q", got)
	}
	longName := strings.Repeat("c", 253)
	long := names.PVCVolumeNameWithUID("demo", longName, "12345678-90ab-cdef-1234-567890abcdef")
	if len(long) > names.MaxBaseLen {
		t.Fatalf("long UID name length = %d, want <= %d", len(long), names.MaxBaseLen)
	}
	if !regexp.MustCompile(`_[0-9a-f]{16}$`).MatchString(long) {
		t.Fatalf("long UID name %q has no compacted hash suffix", long)
	}
	if strings.Contains(long, "_12345678") {
		t.Fatalf("long UID name %q did not compact the uid part", long)
	}
}

func TestPVCVolumeUIDFormNeverEqualsAnotherClaim(t *testing.T) {
	type claim struct {
		ns, name, uid string
	}
	claims := []claim{
		{"demo", "data", "11111111-1111-1111-1111-111111111111"},
		{"demo", "data", "22222222-2222-2222-2222-222222222222"},
		{"demo", "data-old", "11111111-1111-1111-1111-111111111111"},
		{"demo-data", "old", "11111111-1111-1111-1111-111111111111"},
	}
	seen := map[string]string{}
	add := func(what, value string) {
		if previous, ok := seen[value]; ok {
			t.Errorf("%s and %s both became %q", previous, what, value)
		}
		seen[value] = what
	}
	for i, c := range claims {
		plain := names.Host(names.KindPVCVolume, c.ns, c.name)
		uid := names.PVCVolumeNameWithUID(c.ns, c.name, c.uid)
		if plain == uid {
			t.Errorf("plain and UID form of %s/%s are equal: %q", c.ns, c.name, plain)
		}
		if i != 1 {
			add("plain "+c.ns+"/"+c.name, plain)
		}
		add("uid "+c.ns+"/"+c.name+"/"+c.uid[:8], uid)
	}
	if got := names.PVCVolumeNameWithUID("demo", "data", "11111111-1111-1111-1111-111111111111"); got == "demo_data" {
		t.Fatalf("UID form equals plain form %q", got)
	}
	if strings.Count("demo_data_11111111", "_") != 2 {
		t.Fatal("UID form must have two underscores")
	}
}

func TestEffectivePVCNameRefusesForeignAndEmptyDir(t *testing.T) {
	const ns, claim, uid = "demo", "data", "11111111-2222-3333-4444-555555555555"
	wantUID := "demo_data_11111111"
	foreign := []string{
		"other_data",
		"other_data_11111111",
		"q8s_demo_app_data",
		"q8s_demo_data",
		"../etc",
		"demo_data_bad_suffix",
	}
	for _, persisted := range foreign {
		if got := names.EffectivePVCVolumeNameWithUID(ns, claim, uid, persisted, false); got != wantUID {
			t.Errorf("persisted %q: got %q, want %q", persisted, got, wantUID)
		}
		base := names.EffectivePVCFileBaseWithUID(ns, claim, uid, persisted, false)
		if base != wantUID {
			t.Errorf("file base for persisted %q: got %q, want %q", persisted, base, wantUID)
		}
	}
	for _, accepted := range []string{"demo_data", "demo-data", wantUID, "demo_data_deadbeef", "demo_other"} {
		if got := names.EffectivePVCVolumeNameWithUID(ns, claim, uid, accepted, false); got != accepted {
			t.Errorf("accepted persisted %q: got %q, want unchanged", accepted, got)
		}
	}
	// A name outside the namespace's name rules is never trusted, even if
	// it was stored: the claim falls back to its own UID form.
	for _, refused := range []string{"retained-volume", "other_data", "q8s_demo_app_data", "../x"} {
		if got := names.EffectivePVCVolumeNameWithUID(ns, claim, uid, refused, false); got != wantUID {
			t.Errorf("refused persisted %q: got %q, want %q", refused, got, wantUID)
		}
	}
}
