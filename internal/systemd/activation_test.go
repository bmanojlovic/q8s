package systemd

import (
	"fmt"
	"testing"
)

func TestSelectActivatedListenersByName(t *testing.T) {
	for _, tc := range []struct {
		name    string
		names   []string
		count   int
		api     []int
		hook    int
		wantErr bool
	}{
		{"old q8s.socket only", []string{"q8s.socket", "q8s.socket"}, 2, []int{0, 1}, -1, false},
		{"no names", nil, 2, []int{0, 1}, -1, false},
		{"hook socket first", []string{"hook", "q8s.socket", "q8s.socket"}, 3, []int{1, 2}, 0, false},
		{"hook socket last", []string{"q8s.socket", "q8s.socket", "hook"}, 3, []int{0, 1}, 2, false},
		{"two hook fds", []string{"hook", "hook", "q8s.socket"}, 3, nil, -1, true},
		{"negative count", nil, -1, nil, -1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api, hook, err := selectActivatedListeners(tc.names, tc.count)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			if fmt.Sprint(api) != fmt.Sprint(tc.api) || hook != tc.hook {
				t.Fatalf("api=%v hook=%d, want api=%v hook=%d", api, hook, tc.api, tc.hook)
			}
		})
	}
}

func TestActivatedName(t *testing.T) {
	names := []string{"a", "b"}
	for index, want := range []string{"a", "b", ""} {
		if got := activatedName(names, index); got != want {
			t.Errorf("activatedName(%v, %d) = %q, want %q", names, index, got, want)
		}
	}
}
