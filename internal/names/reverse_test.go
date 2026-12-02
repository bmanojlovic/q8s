package names_test

import (
	"strings"
	"testing"

	"q8s/internal/names"
)

// TestReverseUnitEveryContainerServiceKind pins the inverse of Host for every
// container service unit q8s renders. The table is built from Host itself, so a
// naming change cannot leave the reverse lookup behind.
func TestReverseUnitEveryContainerServiceKind(t *testing.T) {
	cases := []struct {
		name      string
		kind      names.Kind
		namespace string
		object    string
		extra     []string
		want      names.UnitRef
	}{
		{
			name:      "pod service",
			kind:      names.KindPodService,
			namespace: "team",
			object:    "web",
			want:      names.UnitRef{Object: names.KindPod, Namespace: "team", Name: "web"},
		},
		{
			name:      "pod-container service",
			kind:      names.KindPodContainerService,
			namespace: "team",
			object:    "web",
			extra:     []string{"sidecar"},
			want:      names.UnitRef{Object: names.KindPod, Namespace: "team", Name: "web", Container: "sidecar"},
		},
		{
			name:      "job service",
			kind:      names.KindJobService,
			namespace: "team",
			object:    "migrate",
			want:      names.UnitRef{Object: names.KindJob, Namespace: "team", Name: "migrate"},
		},
		{
			name:      "job pod-container service",
			kind:      names.KindJobPodContainerService,
			namespace: "team",
			object:    "migrate",
			extra:     []string{"prepare"},
			want:      names.UnitRef{Object: names.KindJob, Namespace: "team", Name: "migrate", Container: "prepare"},
		},
		{
			name:      "cronjob service",
			kind:      names.KindCronJobService,
			namespace: "team",
			object:    "nightly",
			want:      names.UnitRef{Object: names.KindCronJob, Namespace: "team", Name: "nightly"},
		},
		{
			name:      "cronjob pod-container service",
			kind:      names.KindCronJobPodContainerService,
			namespace: "team",
			object:    "nightly",
			extra:     []string{"prepare"},
			want:      names.UnitRef{Object: names.KindCronJob, Namespace: "team", Name: "nightly", Container: "prepare"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			unit := names.Host(tc.kind, tc.namespace, tc.object, tc.extra...)
			got, ok := names.ReverseUnit(unit)
			if !ok {
				t.Fatalf("ReverseUnit(%q) was refused, want %+v", unit, tc.want)
			}
			if got != tc.want {
				t.Fatalf("ReverseUnit(%q) = %+v, want %+v", unit, got, tc.want)
			}
		})
	}
}

func TestReverseUnitRefusesNonContainerUnits(t *testing.T) {
	refused := []string{
		"",
		"team_web",
		"team_web.pod",
		"team_web-pod.service",
		"team_nightly__cron.timer",
		"team_nightly__cron",
		"team_web__debug_debugger",
		"team_web.socket",
		"team_web_http.socket",
		"not a unit",
		"team_web.service.extra",
		"team__web.service",
		"team_web_.service",
		"team_.service",
	}
	for _, unit := range refused {
		if got, ok := names.ReverseUnit(unit); ok {
			t.Errorf("ReverseUnit(%q) = %+v, want refusal", unit, got)
		}
	}
}

// TestReverseUnitNamesWithUnderscoreLikePiecesDoNotCollide covers a Job whose
// name looks like the generated jobpod marker and a pod whose container name
// looks like a Job suffix. The re-render check is what keeps them apart.
func TestReverseUnitNamesWithUnderscoreLikePiecesDoNotCollide(t *testing.T) {
	jobPod := names.Host(names.KindJobPodContainerService, "team", "job", "jobpod_prepare")
	if got, ok := names.ReverseUnit(jobPod); ok {
		t.Errorf("ReverseUnit(%q) = %+v, want refusal", jobPod, got)
	}
	pod := names.Host(names.KindPodContainerService, "team", "web", "job")
	got, ok := names.ReverseUnit(pod)
	if !ok || got.Object != names.KindPod || got.Name != "web" || got.Container != "job" {
		t.Errorf("ReverseUnit(%q) = %+v, %v; want the pod member", pod, got, ok)
	}
}

// TestReverseUnitLongNameIsRefused keeps the contract explicit: a compacted
// name cannot be decoded without the original tuple, so the lookup refuses it
// rather than guessing a different object.
func TestReverseUnitLongNameIsRefused(t *testing.T) {
	long := strings.Repeat("p", 253)
	unit := names.Host(names.KindPodService, "team", long)
	if _, ok := names.ReverseUnit(unit); ok {
		t.Fatalf("ReverseUnit(%q) accepted a compacted name", unit)
	}
}
