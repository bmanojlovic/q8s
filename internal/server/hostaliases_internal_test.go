package server

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func TestValidatePodHostAliases(t *testing.T) {
	for _, tc := range []struct {
		name    string
		aliases []corev1.HostAlias
		wantErr string
	}{
		{
			name: "IPv4 and IPv6",
			aliases: []corev1.HostAlias{
				{IP: "192.0.2.10", Hostnames: []string{"web.example.com"}},
				{IP: "2001:db8::1", Hostnames: []string{"db.example.com"}},
			},
		},
		{
			name:    "bad IP",
			aliases: []corev1.HostAlias{{IP: "not-an-ip", Hostnames: []string{"web.example.com"}}},
			wantErr: "spec.hostAliases[0].ip: Invalid value",
		},
		{
			name:    "empty IP",
			aliases: []corev1.HostAlias{{IP: "", Hostnames: []string{"web.example.com"}}},
			wantErr: "spec.hostAliases[0].ip: Required value",
		},
		{
			name:    "IP with zone",
			aliases: []corev1.HostAlias{{IP: "fe80::1%eth0", Hostnames: []string{"web.example.com"}}},
			wantErr: "spec.hostAliases[0].ip: Invalid value",
		},
		{
			name:    "IP with whitespace",
			aliases: []corev1.HostAlias{{IP: "192.0.2.10 ", Hostnames: []string{"web.example.com"}}},
			wantErr: "spec.hostAliases[0].ip: Invalid value",
		},
		{
			name:    "no hostnames",
			aliases: []corev1.HostAlias{{IP: "192.0.2.10"}},
			wantErr: "spec.hostAliases[0].hostnames: Required value",
		},
		{
			name:    "empty hostname",
			aliases: []corev1.HostAlias{{IP: "192.0.2.10", Hostnames: []string{""}}},
			wantErr: `spec.hostAliases[0].hostnames[0]: Invalid value: ""`,
		},
		{
			name:    "uppercase hostname",
			aliases: []corev1.HostAlias{{IP: "192.0.2.10", Hostnames: []string{"Web.Example.com"}}},
			wantErr: `spec.hostAliases[0].hostnames[0]: Invalid value: "Web.Example.com"`,
		},
		{
			name:    "newline hostname",
			aliases: []corev1.HostAlias{{IP: "192.0.2.10", Hostnames: []string{"web.example.com\n[Service]"}}},
			wantErr: "spec.hostAliases[0].hostnames[0]: Invalid value",
		},
		{
			name:    "equals hostname",
			aliases: []corev1.HostAlias{{IP: "192.0.2.10", Hostnames: []string{"web.example.com=evil"}}},
			wantErr: `spec.hostAliases[0].hostnames[0]: Invalid value: "web.example.com=evil"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := &corev1.PodSpec{
				Containers:  []corev1.Container{{Name: "app", Image: "example.com/app:1"}},
				HostAliases: tc.aliases,
			}
			err := validatePodSpecShape("pod", spec)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("validatePodSpecShape rejected valid aliases: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}
