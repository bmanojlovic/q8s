package quadlet_test

import (
	"strings"
	"testing"

	"q8s/internal/quadlet"
)

func TestNetworkLinesOnly(t *testing.T) {
	const base = "[Container]\nImage=example.com/app:1\nNetwork=q8s-a.network\nLabel=q8s.io/template-hash=aaaaaaaaaaaa\n"
	withIP := "[Container]\nImage=example.com/app:1\nNetwork=q8s-a.network:ip=10.89.1.254\nLabel=q8s.io/template-hash=bbbbbbbbbbbb\n"
	added := "[Container]\nImage=example.com/app:1\nNetwork=q8s-a.network\nNetwork=q8s-b.network:ip=10.89.2.254\nLabel=q8s.io/template-hash=cccccccccccc\n"
	removed := "[Container]\nImage=example.com/app:1\nLabel=q8s.io/template-hash=dddddddddddd\n"
	hashOnly := strings.Replace(base, "aaaaaaaaaaaa", "eeeeeeeeeeee", 1)
	otherChanged := strings.Replace(withIP, "example.com/app:1", "example.com/app:2", 1)
	for _, tc := range []struct {
		name string
		old  string
		new  string
		want bool
	}{
		{"ip added", base, withIP, true},
		{"ip changed", strings.Replace(withIP, "10.89.1.254", "10.89.1.253", 1), withIP, true},
		{"line added", base, added, true},
		{"line removed", withIP, removed, true},
		{"template hash ignored", base, hashOnly, true},
		{"other line changed", withIP, otherChanged, false},
		{"identical", withIP, withIP, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := quadlet.NetworkLinesOnly([]byte(tc.old), []byte(tc.new)); got != tc.want {
				t.Fatalf("NetworkLinesOnly = %v, want %v\nold:\n%s\nnew:\n%s", got, tc.want, tc.old, tc.new)
			}
		})
	}
}

func TestNetworkLinesAndStopTimeoutOnly(t *testing.T) {
	const old = "[Container]\nImage=example.com/app:1\nNetwork=q8s-a.network\nLabel=q8s.io/template-hash=aaaaaaaaaaaa\n\n[Service]\nRestart=always\n"
	const new = "[Container]\nImage=example.com/app:1\nPodmanArgs=--stop-timeout=30\nNetwork=q8s-a.network:ip=10.89.1.254\nLabel=q8s.io/template-hash=bbbbbbbbbbbb\n\n[Service]\nRestart=always\nTimeoutStopSec=45\n"
	if !quadlet.NetworkLinesAndStopTimeoutOnly([]byte(old), []byte(new)) {
		t.Fatal("network and stop timeout lines only was not recognized")
	}
	other := strings.Replace(new, "Image=example.com/app:1", "Image=example.com/app:2", 1)
	if quadlet.NetworkLinesAndStopTimeoutOnly([]byte(old), []byte(other)) {
		t.Fatal("image change was reported as network and stop timeout only")
	}
}
