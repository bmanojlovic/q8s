package server

import (
	"net/url"
	"testing"
	"time"
)

func TestPodLogsSince(t *testing.T) {
	now := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		query string
		want  time.Time
	}{
		{"", time.Time{}},
		{"sinceSeconds=300", now.Add(-5 * time.Minute)},
		{"sinceSeconds=0", time.Time{}},
		{"sinceSeconds=x", time.Time{}},
		{"sinceTime=2026-08-01T11:00:00Z", time.Date(2026, 8, 1, 11, 0, 0, 0, time.UTC)},
		{"sinceTime=yesterday", time.Time{}},
	}
	for _, tc := range cases {
		q, _ := url.ParseQuery(tc.query)
		if got := podLogsSince(q, now); !got.Equal(tc.want) {
			t.Errorf("%q: got %v, want %v", tc.query, got, tc.want)
		}
	}
}
