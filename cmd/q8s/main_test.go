package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"q8s/internal/cronruns"
	"q8s/internal/podman"
	"q8s/internal/quadlet"
	"q8s/internal/store"
	"q8s/internal/systemd"
)

// --- resolveDirs ---

func TestResolveDirsRootful(t *testing.T) {
	d := resolveDirs(true)
	checks := []struct{ field, got, want string }{
		{"dataDir", d.dataDir, "/etc/q8s"},
		{"quadletDir", d.quadletDir, "/etc/containers/systemd"},
		{"configDir", d.configDir, "/run/q8s/configmaps"},
		{"systemdDir", d.systemdDir, "/etc/systemd/system"},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s: got %q, want %q", c.field, c.got, c.want)
		}
	}
}

func TestResolveDirsRootless(t *testing.T) {
	t.Setenv("HOME", "/home/testuser")
	t.Setenv("XDG_CONFIG_HOME", "/home/testuser/.xdgconfig")
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/9999")

	d := resolveDirs(false)
	checks := []struct{ field, got, want string }{
		{"dataDir", d.dataDir, "/home/testuser/.local/share/q8s"},
		{"quadletDir", d.quadletDir, "/home/testuser/.xdgconfig/containers/systemd"},
		{"configDir", d.configDir, "/run/user/9999/q8s/configmaps"},
		{"systemdDir", d.systemdDir, "/home/testuser/.xdgconfig/systemd/user"},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s: got %q, want %q", c.field, c.got, c.want)
		}
	}
}

func TestResolveDirsRootlessXDGDefaults(t *testing.T) {
	t.Setenv("HOME", "/home/bob")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_RUNTIME_DIR", "")

	d := resolveDirs(false)
	if d.quadletDir != "/home/bob/.config/containers/systemd" {
		t.Errorf("quadletDir: got %q, want /home/bob/.config/containers/systemd", d.quadletDir)
	}
	if d.systemdDir != "/home/bob/.config/systemd/user" {
		t.Errorf("systemdDir: got %q, want /home/bob/.config/systemd/user", d.systemdDir)
	}
}

// --- namespace networks ---

func namespaceNetworkTestStore(t *testing.T, names ...string) *store.Store {
	t.Helper()
	st := store.New()
	for _, name := range names {
		if _, err := st.CreateNamespace(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
			t.Fatalf("CreateNamespace %s: %v", name, err)
		}
	}
	return st
}

func TestEnsureNamespaceNetworksRootlessRewritesStaleAndKeepsCurrent(t *testing.T) {
	dir := t.TempDir()
	st := namespaceNetworkTestStore(t, "demo", "current")

	stalePath := filepath.Join(dir, "q8s-demo.network")
	stale := "[Network]\nNetworkName=q8s-demo\n" + quadlet.ManagedByLabel + "\n"
	if err := os.WriteFile(stalePath, []byte(stale), 0644); err != nil {
		t.Fatal(err)
	}
	current, err := quadlet.NetworkWithDNS("current", []string{quadlet.RootlessDNSForward})
	if err != nil {
		t.Fatalf("NetworkWithDNS: %v", err)
	}
	currentPath := filepath.Join(dir, "q8s-current.network")
	if err := os.WriteFile(currentPath, current, 0644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(currentPath, old, old); err != nil {
		t.Fatal(err)
	}

	ensureNamespaceNetworks(dir, nil, st, systemd.ModeRootless)

	got, err := os.ReadFile(stalePath)
	if err != nil {
		t.Fatalf("read stale network: %v", err)
	}
	want, err := quadlet.NetworkWithDNS("demo", []string{quadlet.RootlessDNSForward})
	if err != nil {
		t.Fatalf("NetworkWithDNS: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("rewritten stale network = %q, want %q", got, want)
	}
	info, err := os.Stat(currentPath)
	if err != nil {
		t.Fatalf("stat current network: %v", err)
	}
	if !info.ModTime().Equal(old) {
		t.Errorf("current network was rewritten (mtime %v, want %v)", info.ModTime(), old)
	}
}

func TestEnsureNamespaceNetworksRootfulLeavesExistingFileAlone(t *testing.T) {
	dir := t.TempDir()
	st := namespaceNetworkTestStore(t, "demo")
	stalePath := filepath.Join(dir, "q8s-demo.network")
	stale := "[Network]\nNetworkName=q8s-demo\n" + quadlet.ManagedByLabel + "\n"
	if err := os.WriteFile(stalePath, []byte(stale), 0644); err != nil {
		t.Fatal(err)
	}

	ensureNamespaceNetworks(dir, nil, st, systemd.ModeRootful)

	got, err := os.ReadFile(stalePath)
	if err != nil {
		t.Fatalf("read network: %v", err)
	}
	if string(got) != stale {
		t.Errorf("rootful rewrote an existing network: %q", got)
	}
}

type fakeNamespaceNetworkDNS struct {
	servers    map[string][]string
	inspectErr map[string]error
	addErr     map[string]error
	added      []string
}

func (f *fakeNamespaceNetworkDNS) DNSServers(name string) ([]string, error) {
	if err := f.inspectErr[name]; err != nil {
		return nil, err
	}
	return f.servers[name], nil
}

func (f *fakeNamespaceNetworkDNS) AddDNSServer(name, server string) error {
	if err := f.addErr[name]; err != nil {
		return err
	}
	f.added = append(f.added, name+" "+server)
	return nil
}

func TestEnsureNamespaceNetworkDNSAddsOnlyMissingForwarder(t *testing.T) {
	st := namespaceNetworkTestStore(t, "demo", "current", "other", "broken")
	fake := &fakeNamespaceNetworkDNS{
		servers: map[string][]string{
			"q8s-default": {quadlet.RootlessDNSForward},
			"q8s-demo":    {"192.0.2.53"},
			"q8s-current": {quadlet.RootlessDNSForward},
		},
		inspectErr: map[string]error{"q8s-broken": os.ErrNotExist},
	}

	ensureNamespaceNetworkDNS(st, fake)

	added := map[string]bool{}
	for _, call := range fake.added {
		added[call] = true
	}
	want := []string{"q8s-demo " + quadlet.RootlessDNSForward, "q8s-other " + quadlet.RootlessDNSForward}
	if len(added) != len(want) {
		t.Fatalf("network update calls = %v, want %v", fake.added, want)
	}
	for _, call := range want {
		if !added[call] {
			t.Errorf("network update calls = %v, want %v", fake.added, want)
		}
	}
}

// --- systemctlFlags ---

func TestSystemctlFlagsRootful(t *testing.T) {
	flags := systemctlFlags(true)
	if len(flags) != 0 {
		t.Fatalf("expected no flags for rootful, got %v", flags)
	}
}

func TestSystemctlFlagsRootless(t *testing.T) {
	flags := systemctlFlags(false)
	if len(flags) != 1 || flags[0] != "--user" {
		t.Fatalf("expected [--user], got %v", flags)
	}
}

// --- podmanStateToPhase ---

func TestPodmanStateToPhase(t *testing.T) {
	cases := []struct {
		state    string
		exitCode int
		want     corev1.PodPhase
	}{
		{"running", 0, corev1.PodRunning},
		{"exited", 0, corev1.PodSucceeded},
		{"exited", 1, corev1.PodFailed},
		{"stopped", 0, corev1.PodSucceeded},
		{"stopped", 2, corev1.PodFailed},
		{"created", 0, corev1.PodPending},
		{"unknown", 0, corev1.PodPending},
	}
	for _, tc := range cases {
		got := podmanStateToPhase(tc.state, tc.exitCode)
		if got != tc.want {
			t.Errorf("podmanStateToPhase(%q, %d) = %q, want %q", tc.state, tc.exitCode, got, tc.want)
		}
	}
}

// --- podmanContainerSyncState (single-container observation) ---

func TestPodmanContainerSyncStateTimes(t *testing.T) {
	started := time.Unix(1700000000, 0).UTC()
	exited := time.Unix(1700000300, 0).UTC()
	got := podmanContainerSyncState(podman.ContainerInfo{
		State:     "exited",
		ExitCode:  1,
		StartedAt: started.Unix(),
		ExitedAt:  exited.Unix(),
	})
	if !got.Seen {
		t.Error("Seen = false, want true for a listed container")
	}
	if got.Phase != corev1.PodFailed {
		t.Errorf("Phase = %q, want Failed", got.Phase)
	}
	if got.ExitCode != 1 {
		t.Errorf("ExitCode = %d, want 1", got.ExitCode)
	}
	if !got.StartedAt.Equal(started) {
		t.Errorf("StartedAt = %v, want %v", got.StartedAt, started)
	}
	if !got.ExitedAt.Equal(exited) {
		t.Errorf("ExitedAt = %v, want %v", got.ExitedAt, exited)
	}
}

func TestPodmanContainerSyncStateUnsetTimes(t *testing.T) {
	got := podmanContainerSyncState(podman.ContainerInfo{State: "running"})
	if !got.StartedAt.IsZero() || !got.ExitedAt.IsZero() {
		t.Errorf("times = %v/%v, want zero for unset podman values", got.StartedAt, got.ExitedAt)
	}
}

// --- podmanContainerStates (multi-container sync) ---

func TestPodmanContainerStatesMulti(t *testing.T) {
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{Containers: []corev1.Container{
			{Name: "healthy"},
			{Name: "starting"},
		}},
	}
	infos := []podman.ContainerInfo{
		{State: "running", Status: "Up 1 minute (healthy)", Labels: map[string]string{"io.kubernetes.container.name": "healthy"}},
		{State: "running", Status: "Up 1 minute (starting)", Labels: map[string]string{"io.kubernetes.container.name": "starting"}},
	}

	phase, states := podmanContainerStates(pod, infos)
	if phase != corev1.PodRunning {
		t.Fatalf("expected Phase Running when every container runs, got %q", phase)
	}
	if states["healthy"].Health != "healthy" || states["starting"].Health != "starting" {
		t.Fatalf("expected per-container health to be matched by label, got %+v", states)
	}
}

func TestPodmanContainerStatesFailed(t *testing.T) {
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}},
	}
	phase, _ := podmanContainerStates(pod, []podman.ContainerInfo{
		{State: "exited", ExitCode: 1, Labels: map[string]string{"io.kubernetes.container.name": "app"}},
	})
	if phase != corev1.PodFailed {
		t.Fatalf("expected Phase Failed, got %q", phase)
	}
}

// --- unitStateToPhase ---

func TestUnitStateToPhase(t *testing.T) {
	cases := []struct {
		active, result string
		want           corev1.PodPhase
	}{
		{"active", "", corev1.PodRunning},
		{"failed", "", corev1.PodFailed},
		{"inactive", "success", corev1.PodSucceeded},
		{"inactive", "exit-code", corev1.PodFailed},
		{"inactive", "signal", corev1.PodFailed},
		{"inactive", "core-dump", corev1.PodFailed},
		{"inactive", "watchdog", corev1.PodFailed},
		{"inactive", "timeout", corev1.PodFailed},
		{"inactive", "", corev1.PodPending},
		{"activating", "", corev1.PodPending},
		{"deactivating", "", corev1.PodPending},
	}
	for _, tc := range cases {
		s := &systemd.UnitState{Active: tc.active, Result: tc.result}
		got := unitStateToPhase(s)
		if got != tc.want {
			t.Errorf("unitStateToPhase({Active:%q, Result:%q}) = %q, want %q",
				tc.active, tc.result, got, tc.want)
		}
	}
}

// --- restoreSecretFiles (tic-b31a) ---

// TestRestoreSecretFilesWritesContent proves the restart path rewrites secret
// file CONTENT from the stored Data, not just empty placeholders. This is the
// second half of the tic-b31a fix: handler.normalizeSecret guarantees content
// lives in Data, and restoreSecretFiles must actually write it out.
func TestRestoreSecretFilesWritesContent(t *testing.T) {
	dir := t.TempDir()
	st := store.New()
	if _, err := st.CreateSecret(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "tls", Namespace: "default"},
		Data: map[string][]byte{
			"cert.pem": []byte("PEMDATA"),
			"key.pem":  []byte("KEYDATA"),
		},
	}); err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}

	restoreSecretFiles(dir, st)

	for name, want := range map[string]string{"cert.pem": "PEMDATA", "key.pem": "KEYDATA"} {
		got, err := os.ReadFile(filepath.Join(dir, "default", "tls", name))
		if err != nil {
			t.Fatalf("reading restored %s: %v", name, err)
		}
		if string(got) != want {
			t.Errorf("restored %s = %q, want %q", name, got, want)
		}
	}
}

// TestRestoreSecretFilesSetsModesEvenWhenUnchanged proves a restart fixes the
// directory and file modes of a Secret written by an older q8s, even when the
// content is already correct.
func TestRestoreSecretFilesSetsModesEvenWhenUnchanged(t *testing.T) {
	dir := t.TempDir()
	st := store.New()
	if _, err := st.CreateSecret(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "creds", Namespace: "default"},
		Data:       map[string][]byte{"user": []byte("alice")},
	}); err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}

	nsDir := filepath.Join(dir, "default")
	objDir := filepath.Join(nsDir, "creds")
	if err := os.MkdirAll(objDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(nsDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(objDir, "user"), []byte("alice"), 0600); err != nil {
		t.Fatal(err)
	}

	restoreSecretFiles(dir, st)

	for path, want := range map[string]os.FileMode{
		dir:                           0700,
		nsDir:                         0700,
		objDir:                        0755,
		filepath.Join(objDir, "user"): 0644,
	} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat %s: %v", path, err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s mode = %o, want %o", path, got, want)
		}
	}
}

// TestRestoreLegacySecretSelfHealsOnLoad is the tic-c627 end-to-end check: a
// secret persisted before the tic-b31a fix keeps its content only in
// stringData. A bare restart (store.Load -> restoreSecretFiles) must write
// real file content, not the empty placeholders that crash-looped the pod on
// the test VM. Load folds stringData into Data, so restore writes it out.
func TestRestoreLegacySecretSelfHealsOnLoad(t *testing.T) {
	tmp := t.TempDir()
	storeFile := filepath.Join(tmp, "store.json")
	legacy := `{
	  "secrets": [
	    {
	      "apiVersion": "v1", "kind": "Secret",
	      "metadata": {"name": "demo-app-tls", "namespace": "default"},
	      "stringData": {"cert.pem": "PEMDATA", "key.pem": "KEYDATA"}
	    }
	  ]
	}`
	if err := os.WriteFile(storeFile, []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}

	st, err := store.Load(storeFile)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	t.Cleanup(st.Close)

	secretDir := filepath.Join(tmp, "secrets")
	restoreSecretFiles(secretDir, st)

	for name, want := range map[string]string{"cert.pem": "PEMDATA", "key.pem": "KEYDATA"} {
		got, err := os.ReadFile(filepath.Join(secretDir, "default", "demo-app-tls", name))
		if err != nil {
			t.Fatalf("reading restored %s: %v", name, err)
		}
		if string(got) != want {
			t.Errorf("legacy secret %s = %q, want %q — restart did not self-heal", name, got, want)
		}
	}
}

// --- restoreConfigMapFiles ---

// TestRestoreConfigMapFilesWritesDataAndBinaryData proves the restart path
// rewrites both ConfigMap data sources, including binaryData keys whose bytes
// are not valid UTF-8.
func TestRestoreConfigMapFilesWritesDataAndBinaryData(t *testing.T) {
	dir := t.TempDir()
	st := store.New()
	binary := []byte{0x50, 0x4b, 0x03, 0x04, 0xff, 0x00}
	if _, err := st.CreateConfigMap(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "app-config", Namespace: "default"},
		Data:       map[string]string{"app.conf": "MODE=prod"},
		BinaryData: map[string][]byte{"package.whl": binary},
	}); err != nil {
		t.Fatalf("CreateConfigMap: %v", err)
	}

	restoreConfigMapFiles(dir, st)

	gotData, err := os.ReadFile(filepath.Join(dir, "default", "app-config", "app.conf"))
	if err != nil {
		t.Fatalf("reading restored app.conf: %v", err)
	}
	if string(gotData) != "MODE=prod" {
		t.Errorf("restored app.conf = %q, want %q", gotData, "MODE=prod")
	}

	gotBinary, err := os.ReadFile(filepath.Join(dir, "default", "app-config", "package.whl"))
	if err != nil {
		t.Fatalf("reading restored package.whl: %v", err)
	}
	if !bytes.Equal(gotBinary, binary) {
		t.Errorf("restored package.whl = %v, want %v", gotBinary, binary)
	}
}

// --- isQ8sUnit ---

func TestIsQ8sUnit(t *testing.T) {
	dir := t.TempDir()
	// One quadlet of every shape q8s writes. Only the file names matter;
	// isQ8sUnit never reads them.
	for _, name := range []string{
		"demo-app.container",
		"default-demo-0.container",
		"demo-multi.pod",
		"demo-multi-web.container",
		"default-demo-cron.container",
		"q8s-default.network",
		"demo-data.volume",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("[Container]\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	tests := []struct {
		unit string
		want bool
	}{
		{"demo-app.service", true},
		{"default-demo-0.service", true},
		{"demo-multi-web.service", true},
		{"demo-multi-pod.service", true},    // from demo-multi.pod
		{"default-demo-cron.service", true}, // CronJob container
		{"other.service", false},            // no quadlet source
		{"demo-multi.service", false},       // pod unit is <base>-pod.service
		{"demo-app.container", false},       // not a service
		{"demo-multi-pod.timer", false},
		{"demo-app.socket", false},
		{"q8s-default.service", false}, // .network has no service
		{"demo-data.service", false},   // .volume has no service
		{"-pod.service", false},
		{"", false},
	}
	for _, tc := range tests {
		if got := isQ8sUnit(dir, tc.unit); got != tc.want {
			t.Errorf("isQ8sUnit(%q) = %v, want %v", tc.unit, got, tc.want)
		}
	}
}

func TestIsQ8sUnitMissingQuadletDir(t *testing.T) {
	if isQ8sUnit(filepath.Join(t.TempDir(), "does-not-exist"), "demo-app.service") {
		t.Error("isQ8sUnit() = true for a unit with no quadlet source")
	}
}

func TestSyncUnitMatcher(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "demo-app.container"), []byte("[Container]\n"), 0644); err != nil {
		t.Fatal(err)
	}

	watched := strings.Repeat("a", 64)
	unwatched := strings.Repeat("b", 64)
	ids := map[string]struct{}{watched: {}}
	var current atomic.Pointer[map[string]struct{}]
	current.Store(&ids)
	match := syncUnitMatcher(dir, &current)

	tests := []struct {
		unit string
		want bool
	}{
		{"demo-app.service", true},
		{watched + "-2bc0f6a9870abb7b.service", true},
		{unwatched + "-2bc0f6a9870abb7b.service", false},
		{unwatched + "-2bc0f6a9870abb7b.timer", false},
		{"demo-app.container", false},
	}
	for _, tc := range tests {
		if got := match(tc.unit); got != tc.want {
			t.Errorf("syncUnitMatcher(%q) = %v, want %v", tc.unit, got, tc.want)
		}
	}

	// An empty set means no container is inside its probe window. Health
	// check units then cost nothing, while q8s units keep matching.
	empty := map[string]struct{}{}
	current.Store(&empty)
	if match(watched + "-2bc0f6a9870abb7b.service") {
		t.Error("health check unit matched after the watch set was emptied")
	}
	if !match("demo-app.service") {
		t.Error("q8s unit stopped matching after the watch set was emptied")
	}
}

func TestChangedNamespacesForBackends(t *testing.T) {
	// A servable pod is Running with Ready=True, as the sync loop writes it.
	pod := func(ns, name string, phase corev1.PodPhase, ready bool) *corev1.Pod {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}, Status: corev1.PodStatus{Phase: phase}}
		if ready {
			p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		}
		return p
	}
	// At boot the store still has the status written at shutdown.
	before := servablePods([]*corev1.Pod{
		pod("mail", "stalwart-0", corev1.PodFailed, false),
		pod("default", "traefik-0", corev1.PodRunning, true),
		pod("web", "app-0", corev1.PodRunning, true),
	})
	after := servablePods([]*corev1.Pod{
		pod("mail", "stalwart-0", corev1.PodRunning, true),
		pod("default", "traefik-0", corev1.PodRunning, true),
		pod("web", "app-0", corev1.PodSucceeded, false),
	})
	got := changedNamespaces(before, after)
	if len(got) != 2 || got[0] != "mail" || got[1] != "web" {
		t.Fatalf("changedNamespaces = %v, want [mail web]", got)
	}
	if got := changedNamespaces(after, after); len(got) != 0 {
		t.Fatalf("unchanged state reported %v", got)
	}
}

// A unit that systemd has not started yet looks exactly like one that exited
// 0 (inactive, Result=success). A Pending pod with no container stays Pending.
func TestUnitPhaseNotStartedYetStaysPending(t *testing.T) {
	notStarted := &systemd.UnitState{Active: "inactive", Sub: "dead", Result: "success"}
	pending := &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodPending}}
	if got := unitPhase(pending, notStarted, nil); got != corev1.PodPending {
		t.Fatalf("pending pod, no container: %s, want Pending", got)
	}
	running := &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	if got := unitPhase(running, notStarted, nil); got != corev1.PodSucceeded {
		t.Fatalf("pod that ran: %s, want Succeeded", got)
	}
	exited := []podman.ContainerInfo{{State: "exited"}}
	if got := unitPhase(pending, notStarted, exited); got != corev1.PodSucceeded {
		t.Fatalf("pending pod with an exited container: %s, want Succeeded", got)
	}
}

// A unit systemd does not know (not written yet while its image is pulled)
// reports inactive/success like a clean exit. A pod that has not run, with no
// phase at all or Pending, stays Pending. A pod that ran keeps Succeeded: a
// plain Job's unit is unloaded right after it finishes and is not-found too.
func TestUnitPhaseUnknownUnitIsPending(t *testing.T) {
	notFound := &systemd.UnitState{Load: "not-found", Active: "inactive", Sub: "dead", Result: "success"}
	for _, phase := range []corev1.PodPhase{"", corev1.PodPending} {
		pod := &corev1.Pod{Status: corev1.PodStatus{Phase: phase}}
		if got := unitPhase(pod, notFound, nil); got != corev1.PodPending {
			t.Fatalf("stored phase %q, unit not found: %s, want Pending", phase, got)
		}
	}
	ran := &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	if got := unitPhase(ran, notFound, nil); got != corev1.PodSucceeded {
		t.Fatalf("pod that ran, unit unloaded: %s, want Succeeded", got)
	}
}

// A restartPolicy: Never pod that runs and exits (its --rm container already
// removed) between two syncs looks like a unit that never started, except
// for its start timestamp. Started after the pod was created: Succeeded.
// Started before (an earlier run of a recreated pod): still Pending.
func TestUnitPhaseFastExitAfterCreationSucceeds(t *testing.T) {
	created := time.Date(2026, 11, 15, 16, 0, 0, 500_000_000, time.UTC)
	pending := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{CreationTimestamp: metav1.NewTime(created)},
		Status:     corev1.PodStatus{Phase: corev1.PodPending},
	}
	ran := &systemd.UnitState{Active: "inactive", Sub: "dead", Result: "success", MainStart: created.Truncate(time.Second)}
	if got := unitPhase(pending, ran, nil); got != corev1.PodSucceeded {
		t.Fatalf("unit started after the pod was created: %s, want Succeeded", got)
	}
	earlier := &systemd.UnitState{Active: "inactive", Sub: "dead", Result: "success", MainStart: created.Add(-time.Minute)}
	if got := unitPhase(pending, earlier, nil); got != corev1.PodPending {
		t.Fatalf("unit started before the pod existed: %s, want Pending", got)
	}
}

func TestPVCVolumeRemovalHintsUseRealVolumeName(t *testing.T) {
	standard := "standard"
	hostpath := "hostpath"
	pvcs := []*corev1.PersistentVolumeClaim{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: "default"},
			Spec: corev1.PersistentVolumeClaimSpec{
				StorageClassName: &standard,
				// A claim created before the naming upgrade keeps this value.
				VolumeName: "default-data",
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "host", Namespace: "default"},
			Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: &hostpath},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "gone", Namespace: "team"},
			Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: &standard},
		},
	}
	var inspected []string
	hints := pvcVolumeRemovalHints(pvcs, func(name string) bool {
		inspected = append(inspected, name)
		return name == "default-data"
	})

	want := "podman volume rm default-data   # PVC default/data"
	if len(hints) != 1 || hints[0] != want {
		t.Fatalf("hints = %v, want [%q]", hints, want)
	}
	for _, name := range inspected {
		if name == "data" || name == "host" {
			t.Errorf("inspected a claim name or hostpath volume instead of the Podman volume: %v", inspected)
		}
	}
	if len(inspected) != 2 || inspected[0] != "default-data" || inspected[1] != "team_gone" {
		t.Errorf("inspected volumes = %v, want [default-data team_gone]", inspected)
	}
}

func TestUninstallQuadletFilesUseBothNames(t *testing.T) {
	st := store.New()
	if _, err := st.CreatePod(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "default"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "nginx"}}},
	}); err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	if _, err := st.CreatePVC(&corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: "default"},
	}); err != nil {
		t.Fatalf("CreatePVC: %v", err)
	}
	if _, err := st.CreateJob(&batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "batch", Namespace: "default"},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "batch", Image: "busybox"}}},
		}},
	}); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	if _, err := st.CreateCronJob(&batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: "default"},
		Spec: batchv1.CronJobSpec{
			Schedule: "0 3 * * *",
			JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "nightly", Image: "busybox"}}},
				},
			}},
		},
	}); err != nil {
		t.Fatalf("CreateCronJob: %v", err)
	}
	one := int32(1)
	if _, err := st.CreateDeployment(&appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec: appsv1.DeploymentSpec{
			Replicas: &one,
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "nginx"}}},
			},
		},
	}); err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}

	d := dirs{quadletDir: "/quadlets", systemdDir: "/units"}
	paths := uninstallQuadletFiles(st, d)
	joined := strings.Join(paths, "\n")
	for _, want := range []string{
		"/quadlets/default_app.container",           // new Pod file
		"/quadlets/default-app.container",           // legacy Pod file
		"/quadlets/default_data.volume",             // new PVC file
		"/quadlets/default-data.volume",             // legacy PVC file
		"/quadlets/default_batch__job.container",    // new Job file
		"/quadlets/default-batch-job.container",     // legacy Job file
		"/quadlets/default_nightly__cron.container", // new CronJob file
		"/quadlets/default-nightly-cron.container",  // legacy CronJob file
		"/units/default_nightly__cron.timer",        // new timer
		"/units/default-nightly-cron.timer",         // legacy timer
		"/quadlets/default_web-0.container",         // new Deployment instance
		"/quadlets/default-web-0.container",         // legacy Deployment instance
		"/quadlets/q8s-default.network",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("uninstall paths missing %q:\n%s", want, joined)
		}
	}
}

// --- init container status derivation ---

func initStatusPod() *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "default"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app", Image: "nginx:latest"}},
			InitContainers: []corev1.Container{
				{Name: "first", Image: "busybox:1.36"},
				{Name: "second", Image: "busybox:1.36"},
			},
		},
	}
}

// fakeUnitStates answers UnitState lookups from a map, the way the systemd
// fake used elsewhere in these tests answers systemctl.
func fakeUnitStates(states map[string]*systemd.UnitState) func(string) (*systemd.UnitState, error) {
	return func(name string) (*systemd.UnitState, error) {
		return states[name], nil
	}
}

func TestInitContainerStatesPlainFromUnits(t *testing.T) {
	pod := initStatusPod()
	states := fakeUnitStates(map[string]*systemd.UnitState{
		"default_demo_first.service":  {Active: "active", Sub: "exited", Result: "success", MainStart: time.Unix(1700000000, 0)},
		"default_demo_second.service": {Active: "activating", Sub: "start", MainStart: time.Unix(1700000060, 0)},
	})
	got := initContainerStates(pod, nil, states)
	if got["first"].Phase != corev1.PodSucceeded {
		t.Errorf("first phase = %q, want Succeeded", got["first"].Phase)
	}
	if got["first"].ExitCode != 0 || !got["first"].Seen {
		t.Errorf("first observation = %+v, want a seen exit 0", got["first"])
	}
	if got["second"].Phase != corev1.PodRunning {
		t.Errorf("second phase = %q, want Running while the unit is activating", got["second"].Phase)
	}
}

// syncPodShapeStatus runs one reconcile pass worth of status derivation for a
// Podman pod and stores the result, the way reconcileOnce does.
func syncPodShapeStatus(t *testing.T, st *store.Store, name string, infos []podman.ContainerInfo, unitState func(string) (*systemd.UnitState, error)) {
	t.Helper()
	pod, err := st.GetPod("default", name)
	if err != nil {
		t.Fatalf("GetPod %s: %v", name, err)
	}
	appInfos := nonEphemeralContainers(infos)
	initStates := initContainerStates(pod, appInfos, unitState)
	phase, states := podShapeStates(pod, appInfos, initStates)
	st.UpdatePodContainerPhases(pod.Namespace, pod.Name, phase, states, initStates)
}

func assertRecreatedPodInitStatus(t *testing.T, st *store.Store, name string) {
	t.Helper()
	pod, err := st.GetPod("default", name)
	if err != nil {
		t.Fatalf("GetPod %s: %v", name, err)
	}
	if pod.Status.Phase != corev1.PodRunning {
		t.Errorf("phase = %q, want Running", pod.Status.Phase)
	}
	if len(pod.Status.InitContainerStatuses) != 1 {
		t.Fatalf("initContainerStatuses = %+v, want one entry", pod.Status.InitContainerStatuses)
	}
	init := pod.Status.InitContainerStatuses[0]
	if init.State.Terminated == nil {
		t.Fatalf("init state = %+v, want terminated", init.State)
	} else if init.State.Terminated.ExitCode != 0 || init.State.Terminated.Reason != "Completed" {
		t.Errorf("init terminated = %+v, want exit 0 Completed", *init.State.Terminated)
	}
	if init.Started == nil || !*init.Started {
		t.Errorf("init Started = %v, want true", init.Started)
	}
	if !init.Ready {
		t.Errorf("init Ready = false, want true")
	}
	if len(pod.Status.ContainerStatuses) != 1 {
		t.Fatalf("containerStatuses = %+v, want one entry", pod.Status.ContainerStatuses)
	}
	app := pod.Status.ContainerStatuses[0]
	if app.State.Running == nil {
		t.Errorf("app state = %+v, want running", app.State)
	}
	if !app.Ready {
		t.Errorf("app Ready = false, want true")
	}
	if !store.PodReady(pod) {
		t.Errorf("pod Ready = false, want true; conditions %+v", pod.Status.Conditions)
	}
}

// TestRecreatedPodReportsInitCompleted is the tic-e7ca regression: after a
// Deployment pod is deleted and recreated under the same name, the init
// container unit may still carry its previous run or have been unloaded by
// systemd. The app container of the recreated pod running proves the init
// container finished, so kubectl must not keep showing Init:0/1.
func TestRecreatedPodReportsInitCompleted(t *testing.T) {
	for _, tc := range []struct {
		name string
		unit *systemd.UnitState
	}{
		{
			// The start of the recreated pod found the init unit still
			// active from the pod it replaced; systemd did not run it again.
			name: "stale run from the deleted pod",
		},
		{
			// systemd garbage-collected the finished oneshot unit before a
			// sync saw it: inactive with no timestamps.
			name: "unit unloaded",
			unit: &systemd.UnitState{Active: "inactive", Sub: "dead"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := store.New()
			first := time.Unix(1700000000, 0).UTC()
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "demo-app-0", Namespace: "default",
					CreationTimestamp: metav1.NewTime(first),
				},
				Spec: corev1.PodSpec{
					RestartPolicy:  corev1.RestartPolicyAlways,
					InitContainers: []corev1.Container{{Name: "prepare", Image: "busybox:1.36"}},
					Containers:     []corev1.Container{{Name: "app", Image: "demo-app:1"}},
				},
			}
			if _, err := st.CreatePod(pod); err != nil {
				t.Fatalf("CreatePod: %v", err)
			}
			appInfos := func(start time.Time) []podman.ContainerInfo {
				return []podman.ContainerInfo{{
					State:     "running",
					Status:    "Up 1 minute",
					StartedAt: start.Unix(),
					Labels:    map[string]string{"io.kubernetes.container.name": "app"},
				}}
			}
			units := fakeUnitStates(map[string]*systemd.UnitState{
				"default_demo-app-0_prepare.service": {
					Active: "active", Sub: "exited", Result: "success",
					MainStart: first.Add(5 * time.Second), MainExit: first.Add(6 * time.Second),
				},
			})
			syncPodShapeStatus(t, st, pod.Name, appInfos(first.Add(7*time.Second)), units)
			assertRecreatedPodInitStatus(t, st, pod.Name)

			// kubectl delete pod: the replica is recreated under the same
			// name with a new UID and creation timestamp.
			if err := st.DeletePod("default", pod.Name); err != nil {
				t.Fatalf("DeletePod: %v", err)
			}
			second := first.Add(time.Hour)
			recreated := pod.DeepCopy()
			recreated.UID = ""
			recreated.CreationTimestamp = metav1.NewTime(second)
			recreated.Status = corev1.PodStatus{}
			if _, err := st.CreatePod(recreated); err != nil {
				t.Fatalf("CreatePod recreated: %v", err)
			}

			stale := tc.unit
			if stale == nil {
				stale = &systemd.UnitState{
					Active: "active", Sub: "exited", Result: "success",
					MainStart: first.Add(5 * time.Second), MainExit: first.Add(6 * time.Second),
				}
			}
			units = fakeUnitStates(map[string]*systemd.UnitState{
				"default_demo-app-0_prepare.service": stale,
			})
			syncPodShapeStatus(t, st, pod.Name, appInfos(second.Add(10*time.Second)), units)
			assertRecreatedPodInitStatus(t, st, pod.Name)
		})
	}
}

func TestInitContainerStatesFailedUnitCarriesExitCode(t *testing.T) {
	pod := initStatusPod()
	states := fakeUnitStates(map[string]*systemd.UnitState{
		"default_demo_first.service": {Active: "failed", Result: "exit-code", ExitCode: 2, NRestarts: 3},
	})
	got := initContainerStates(pod, nil, states)
	if got["first"].Phase != corev1.PodFailed || got["first"].ExitCode != 2 {
		t.Errorf("first observation = %+v, want Failed with exit code 2", got["first"])
	}
	if got["first"].RestartCount != 3 {
		t.Errorf("restart count = %d, want 3", got["first"].RestartCount)
	}
	if got["second"].Phase != corev1.PodPending {
		t.Errorf("second phase = %q, want Pending before its unit exists", got["second"].Phase)
	}
}

func TestInitContainerStatesNativeSidecarFromPodman(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "default"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app", Image: "nginx:latest"}},
			InitContainers: []corev1.Container{
				{Name: "proxy", Image: "envoy:1.31", RestartPolicy: &always},
			},
		},
	}
	infos := []podman.ContainerInfo{{
		State:  "running",
		Status: "Up 2 minutes (healthy)",
		Labels: map[string]string{"io.kubernetes.container.name": "proxy"},
	}}
	states := fakeUnitStates(map[string]*systemd.UnitState{
		"default_demo_proxy.service": {Active: "active", Sub: "running", NRestarts: 1},
	})
	got := initContainerStates(pod, infos, states)
	if got["proxy"].Phase != corev1.PodRunning {
		t.Errorf("proxy phase = %q, want Running from Podman", got["proxy"].Phase)
	}
	if got["proxy"].Health != "healthy" || got["proxy"].RestartCount != 1 {
		t.Errorf("proxy observation = %+v, want healthy with restart count 1", got["proxy"])
	}
}

func TestPodShapeStatesWaitsForInit(t *testing.T) {
	pod := initStatusPod()
	appRunning := []podman.ContainerInfo{{
		State:  "running",
		Labels: map[string]string{"io.kubernetes.container.name": "app"},
	}}
	init := map[string]store.ContainerSyncState{
		"first":  {Phase: corev1.PodSucceeded, Seen: true},
		"second": {Phase: corev1.PodRunning, Seen: true},
	}
	phase, appStates := podShapeStates(pod, appRunning, init)
	if phase != corev1.PodPending {
		t.Fatalf("phase = %q, want Pending while only one init container finished", phase)
	}
	app := appStates["app"]
	if !app.Initializing || app.Seen {
		t.Fatalf("app state = %+v, want an initializing container with no observation", app)
	}

	init["second"] = store.ContainerSyncState{Phase: corev1.PodSucceeded, Seen: true}
	phase, _ = podShapeStates(pod, appRunning, init)
	if phase != corev1.PodRunning {
		t.Fatalf("phase = %q, want Running once every init container finished", phase)
	}
}

func TestPodShapeStatesInitFailed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		policy corev1.RestartPolicy
		want   corev1.PodPhase
	}{
		{"Never", corev1.RestartPolicyNever, corev1.PodFailed},
		{"Always", corev1.RestartPolicyAlways, corev1.PodPending},
		{"OnFailure", corev1.RestartPolicyOnFailure, corev1.PodPending},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := initStatusPod()
			pod.Spec.RestartPolicy = tc.policy
			init := map[string]store.ContainerSyncState{
				"first":  {Phase: corev1.PodFailed, Seen: true, ExitCode: 1, RestartCount: 2},
				"second": {Phase: corev1.PodPending},
			}
			phase, _ := podShapeStates(pod, nil, init)
			if phase != tc.want {
				t.Fatalf("phase = %q, want %q", phase, tc.want)
			}
		})
	}
}

func TestInitProgressNativeSidecarStartedFromPreviousStatus(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "default"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app", Image: "nginx:latest"}},
			InitContainers: []corev1.Container{
				{Name: "proxy", Image: "envoy:1.31", RestartPolicy: &always},
			},
		},
		Status: corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{{
			Name:    "proxy",
			Started: boolPtr(true),
		}}},
	}
	// The sidecar is in its restart window, so Podman lists nothing right
	// now; the pod is still initialized.
	complete, _ := initProgress(pod, map[string]store.ContainerSyncState{"proxy": {Phase: corev1.PodPending}})
	if !complete {
		t.Fatal("a native sidecar that already started must not block initialization again")
	}
}

func TestAppContainerStatesFromUnitsAfterContainerGone(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "default", CreationTimestamp: metav1.NewTime(time.Unix(1700000000, 0))},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Containers:    []corev1.Container{{Name: "demo-app", Image: "nginx:latest"}},
		},
	}
	states := fakeUnitStates(map[string]*systemd.UnitState{
		"default_demo_demo-app.service": {Active: "inactive", Sub: "dead", Result: "success", MainStart: time.Unix(1700000100, 0)},
	})
	phase, obs := appContainerStatesFromUnits(pod, states)
	if phase != corev1.PodSucceeded {
		t.Fatalf("phase = %q, want Succeeded for a completed restartPolicy Never unit", phase)
	}
	if obs["demo-app"].Phase != corev1.PodSucceeded || !obs["demo-app"].Seen {
		t.Fatalf("app observation = %+v, want a seen Succeeded", obs["demo-app"])
	}
}

func TestUninstallCoversJobAndCronJobInitContainers(t *testing.T) {
	st := store.New()
	if _, err := st.CreateJob(&batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "batch", Namespace: "default"},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				InitContainers: []corev1.Container{{Name: "prepare", Image: "busybox"}},
				Containers:     []corev1.Container{{Name: "batch", Image: "busybox"}},
			},
		}},
	}); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	if _, err := st.CreateCronJob(&batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: "default"},
		Spec: batchv1.CronJobSpec{
			Schedule: "0 3 * * *",
			JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						InitContainers: []corev1.Container{{Name: "prepare", Image: "busybox"}},
						Containers:     []corev1.Container{{Name: "nightly", Image: "busybox"}},
					},
				},
			}},
		},
	}); err != nil {
		t.Fatalf("CreateCronJob: %v", err)
	}

	units := strings.Join(flattenGroups(uninstallUnits(st)), "\n")
	for _, want := range []string{
		"default_batch__jobpod-pod.service",
		"default_batch__jobpod_prepare.service",
		"default_nightly__cronpod-pod.service",
		"default_nightly__cronpod_prepare.service",
	} {
		if !strings.Contains(units, want) {
			t.Errorf("uninstall units missing %q:\n%s", want, units)
		}
	}

	d := dirs{quadletDir: "/quadlets", systemdDir: "/units"}
	paths := strings.Join(uninstallQuadletFiles(st, d), "\n")
	for _, want := range []string{
		"/quadlets/default_batch__jobpod.pod",
		"/quadlets/default_batch__jobpod_prepare.container",
		"/quadlets/default_nightly__cronpod.pod",
		"/quadlets/default_nightly__cronpod_prepare.container",
	} {
		if !strings.Contains(paths, want) {
			t.Errorf("uninstall files missing %q:\n%s", want, paths)
		}
	}

	pods := strings.Join(uninstallPodNames(st), "\n")
	for _, want := range []string{"default_batch__jobpod", "default_nightly__cronpod"} {
		if !strings.Contains(pods, want) {
			t.Errorf("uninstall pods missing %q:\n%s", want, pods)
		}
	}
}

func TestJobInitStatesFailedNever(t *testing.T) {
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "batch", Namespace: "default"},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			RestartPolicy:  corev1.RestartPolicyNever,
			InitContainers: []corev1.Container{{Name: "prepare", Image: "busybox"}},
			Containers:     []corev1.Container{{Name: "app", Image: "busybox"}},
		}}},
	}
	states := fakeUnitStates(map[string]*systemd.UnitState{
		"default_batch__jobpod_prepare.service": {Active: "failed", Result: "exit-code", ExitCode: 2},
	})
	initStates := jobInitStates(job, states)
	complete, failed := initProgress(&corev1.Pod{Spec: job.Spec.Template.Spec}, initStates)
	if complete || !failed {
		t.Fatalf("initProgress = complete %v failed %v, want an incomplete failed init", complete, failed)
	}
}

func TestJobStatusCountsInitFailure(t *testing.T) {
	for _, tc := range []struct {
		name       string
		policy     corev1.RestartPolicy
		wantActive int32
		wantFailed int32
	}{
		{"Never", corev1.RestartPolicyNever, 0, 1},
		{"OnFailure", corev1.RestartPolicyOnFailure, 1, 0},
		{"Always", corev1.RestartPolicyAlways, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := &batchv1.Job{
				ObjectMeta: metav1.ObjectMeta{Name: "batch", Namespace: "default"},
				Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
					RestartPolicy:  tc.policy,
					InitContainers: []corev1.Container{{Name: "prepare", Image: "busybox"}},
					Containers:     []corev1.Container{{Name: "app", Image: "busybox"}},
				}}},
			}
			states := fakeUnitStates(map[string]*systemd.UnitState{
				"default_batch__jobpod_prepare.service": {Active: "failed", Result: "exit-code", ExitCode: 2},
				"default_batch__job.service":            {Active: "inactive", Result: "success"},
			})
			active, succeeded, failed, ok := jobStatusCounts(job, states)
			if !ok {
				t.Fatal("jobStatusCounts reported no status")
			}
			if active != tc.wantActive || failed != tc.wantFailed || succeeded != 0 {
				t.Fatalf("counts = %d/%d/%d, want %d/0/%d", active, succeeded, failed, tc.wantActive, tc.wantFailed)
			}
		})
	}
}

// --- jobTimes ---

func TestJobTimesWithoutInit(t *testing.T) {
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "batch", Namespace: "default"},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app"}},
		}}},
	}
	start := time.Unix(1700000100, 0)
	exit := time.Unix(1700000400, 0)
	states := fakeUnitStates(map[string]*systemd.UnitState{
		"default_batch__job.service": {Active: "inactive", Result: "success", MainStart: start, MainExit: exit},
	})
	gotStart, gotCompletion := jobTimes(job, states, 1)
	if !gotStart.Equal(start) {
		t.Errorf("start = %v, want %v", gotStart, start)
	}
	if !gotCompletion.Equal(exit) {
		t.Errorf("completion = %v, want %v", gotCompletion, exit)
	}

	// A failed Job has no completion time, even if the app unit exited.
	_, gotCompletion = jobTimes(job, states, 0)
	if !gotCompletion.IsZero() {
		t.Errorf("completion = %v, want zero for a Job that did not succeed", gotCompletion)
	}
}

func TestJobTimesWithInitUsesFirstInitUnit(t *testing.T) {
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "batch", Namespace: "default"},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{Name: "prepare"}, {Name: "second"}},
			Containers:     []corev1.Container{{Name: "app"}},
		}}},
	}
	start := time.Unix(1700000100, 0)
	appStart := time.Unix(1700000200, 0)
	exit := time.Unix(1700000300, 0)
	states := fakeUnitStates(map[string]*systemd.UnitState{
		"default_batch__jobpod_prepare.service": {Active: "inactive", Result: "success", MainStart: start, MainExit: appStart},
		"default_batch__jobpod_second.service":  {Active: "inactive", Result: "success", MainStart: appStart, MainExit: appStart},
		"default_batch__job.service":            {Active: "inactive", Result: "success", MainStart: appStart, MainExit: exit},
	})
	gotStart, gotCompletion := jobTimes(job, states, 1)
	if !gotStart.Equal(start) {
		t.Errorf("start = %v, want the first init unit start %v", gotStart, start)
	}
	if !gotCompletion.Equal(exit) {
		t.Errorf("completion = %v, want the app unit exit %v", gotCompletion, exit)
	}
}

func TestPlainInitContainerStateTimes(t *testing.T) {
	start := time.Unix(1700000100, 0)
	exit := time.Unix(1700000160, 0)
	got := plainInitContainerState(&systemd.UnitState{
		Active: "active", Result: "success", MainStart: start, MainExit: exit,
	})
	if !got.StartedAt.Equal(start) {
		t.Errorf("StartedAt = %v, want %v", got.StartedAt, start)
	}
	if !got.ExitedAt.Equal(exit) {
		t.Errorf("ExitedAt = %v, want %v", got.ExitedAt, exit)
	}
}

func TestJobTimesIgnoresPreviousRun(t *testing.T) {
	created := time.Unix(1700001000, 0)
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "batch", Namespace: "default", CreationTimestamp: metav1.NewTime(created)},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app"}},
		}}},
	}
	// The unit still carries the run of a deleted Job with the same name.
	states := fakeUnitStates(map[string]*systemd.UnitState{
		"default_batch__job.service": {Active: "inactive", Result: "success",
			MainStart: created.Add(-time.Minute), MainExit: created.Add(-30 * time.Second)},
	})
	start, completion := jobTimes(job, states, 1)
	if !start.IsZero() || !completion.IsZero() {
		t.Errorf("times = %v, %v; want zero for a run older than the Job", start, completion)
	}
}

func TestJobStatusCountsAppResultWins(t *testing.T) {
	created := time.Unix(1700002000, 0)
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "batch", Namespace: "default", CreationTimestamp: metav1.NewTime(created)},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyOnFailure,
			InitContainers: []corev1.Container{
				{Name: "prepare", Image: "busybox"},
				{Name: "side", Image: "busybox", RestartPolicy: ptrRestartAlways()},
			},
			Containers: []corev1.Container{{Name: "app", Image: "busybox"}},
		}}},
	}
	ran := created.Add(5 * time.Second)
	for _, tc := range []struct {
		name                      string
		states                    map[string]*systemd.UnitState
		active, succeeded, failed int32
		ok                        bool
	}{
		{"app succeeded while the sidecar stops", map[string]*systemd.UnitState{
			"default_batch__jobpod_prepare.service": {Active: "active", Result: "success", MainStart: created},
			"default_batch__jobpod_side.service":    {Active: "deactivating", MainStart: created},
			"default_batch__job.service":            {Active: "inactive", Result: "success", MainStart: ran, MainExit: ran},
		}, 0, 1, 0, true},
		{"app failed", map[string]*systemd.UnitState{
			"default_batch__job.service": {Active: "failed", Result: "exit-code", ExitCode: 1, MainStart: ran},
		}, 0, 0, 1, true},
		{"app still stopping the pod", map[string]*systemd.UnitState{
			"default_batch__job.service": {Active: "deactivating", MainStart: ran},
		}, 1, 0, 0, true},
		{"units unloaded after the pod stopped", map[string]*systemd.UnitState{
			"default_batch__jobpod_prepare.service": {Active: "inactive", Result: "success"},
			"default_batch__jobpod_side.service":    {Active: "inactive", Result: "success"},
			"default_batch__job.service":            {Active: "inactive", Result: "success"},
		}, 0, 0, 0, false},
		{"app result of an earlier Job", map[string]*systemd.UnitState{
			"default_batch__job.service": {Active: "inactive", Result: "success", MainStart: created.Add(-time.Minute)},
		}, 0, 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			active, succeeded, failed, ok := jobStatusCounts(job, fakeUnitStates(tc.states))
			if ok != tc.ok || active != tc.active || succeeded != tc.succeeded || failed != tc.failed {
				t.Fatalf("counts = %d/%d/%d ok=%v, want %d/%d/%d ok=%v",
					active, succeeded, failed, ok, tc.active, tc.succeeded, tc.failed, tc.ok)
			}
		})
	}
}

func ptrRestartAlways() *corev1.ContainerRestartPolicy {
	p := corev1.ContainerRestartPolicyAlways
	return &p
}

func TestJobResultFromJournal(t *testing.T) {
	created := time.Unix(1700003000, 0)
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "batch", Namespace: "default", CreationTimestamp: metav1.NewTime(created)}}
	runsOf := func(runs ...cronruns.Run) jobRunsFunc {
		return func(_ context.Context, ns, name string) ([]cronruns.Run, error) {
			if ns != "default" || name != "batch" {
				t.Fatalf("runs read for %s/%s", ns, name)
			}
			return runs, nil
		}
	}
	start, end := created.Add(time.Second), created.Add(3*time.Second)

	s, f, gotStart, gotEnd, found := jobResultFromJournal(job, runsOf(cronruns.Run{Start: start, End: end, State: cronruns.StateSucceeded}))
	if !found || s != 1 || f != 0 || !gotStart.Equal(start) || !gotEnd.Equal(end) {
		t.Fatalf("succeeded run = %d/%d %v %v found=%v", s, f, gotStart, gotEnd, found)
	}
	s, f, _, gotEnd, found = jobResultFromJournal(job, runsOf(cronruns.Run{Start: start, End: end, State: cronruns.StateFailed}))
	if !found || s != 0 || f != 1 || !gotEnd.IsZero() {
		t.Fatalf("failed run = %d/%d end %v found=%v", s, f, gotEnd, found)
	}
	if _, _, _, _, found = jobResultFromJournal(job, runsOf(cronruns.Run{Start: start, State: cronruns.StateRunning})); found {
		t.Fatal("a running run must not decide")
	}
	old := cronruns.Run{Start: created.Add(-time.Minute), End: created.Add(-50 * time.Second), State: cronruns.StateSucceeded}
	if _, _, _, _, found = jobResultFromJournal(job, runsOf(old)); found {
		t.Fatal("a run of an earlier Job with the same name must not decide")
	}
	if _, _, _, _, found = jobResultFromJournal(job, nil); found {
		t.Fatal("no journal source must not decide")
	}
}

func TestJobStatusCountsRemainAfterExit(t *testing.T) {
	created := time.Unix(1700004000, 0)
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "batch", Namespace: "default", CreationTimestamp: metav1.NewTime(created)},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app"}},
		}}},
	}
	ran := created.Add(time.Second)
	for _, tc := range []struct {
		name                      string
		state                     *systemd.UnitState
		active, succeeded, failed int32
	}{
		{"running", &systemd.UnitState{Active: "active", Sub: "running", MainStart: ran}, 1, 0, 0},
		{"exited with success", &systemd.UnitState{Active: "active", Sub: "exited", MainStart: ran, MainExit: ran}, 0, 1, 0},
		{"exited before this Job", &systemd.UnitState{Active: "active", Sub: "exited", MainStart: created.Add(-time.Minute)}, 1, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, s, f, ok := jobStatusCounts(job, fakeUnitStates(map[string]*systemd.UnitState{"default_batch__job.service": tc.state}))
			if !ok || a != tc.active || s != tc.succeeded || f != tc.failed {
				t.Fatalf("counts = %d/%d/%d ok=%v, want %d/%d/%d", a, s, f, ok, tc.active, tc.succeeded, tc.failed)
			}
		})
	}
}

// --- ephemeral container status ---

func TestPodmanContainerStatesIgnoresEphemeral(t *testing.T) {
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app"}},
			EphemeralContainers: []corev1.EphemeralContainer{{
				EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "debugger"},
			}},
		},
	}
	infos := []podman.ContainerInfo{
		{State: "running", Labels: map[string]string{
			podman.EphemeralContainerLabel: "debugger",
			"io.kubernetes.container.name": "debugger",
		}},
	}
	phase, states := podmanContainerStates(pod, infos)
	if phase != corev1.PodPending {
		t.Fatalf("an ephemeral container must not make the pod Running, got %q", phase)
	}
	if _, ok := states["debugger"]; ok {
		t.Fatal("ephemeral container leaked into app container states")
	}
	if len(nonEphemeralContainers(infos)) != 0 {
		t.Fatal("nonEphemeralContainers kept a debug container")
	}
}

func TestEphemeralContainerStatesMatchByLabel(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app"}},
			EphemeralContainers: []corev1.EphemeralContainer{{
				EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "debugger", Image: "busybox:1.36"},
			}},
		},
	}
	infos := []podman.ContainerInfo{
		{State: "running", Image: "sha256:abc", Labels: map[string]string{
			podman.EphemeralContainerLabel: "debugger",
		}},
		{State: "running", Labels: map[string]string{
			"io.kubernetes.container.name": "app",
		}},
	}
	states := ephemeralContainerStates(pod, infos)
	got, ok := states["debugger"]
	if !ok {
		t.Fatalf("no state for the ephemeral container: %+v", states)
	}
	if got.Phase != corev1.PodRunning || got.ImageID != "sha256:abc" {
		t.Fatalf("ephemeral state = %+v", got)
	}
	if _, ok := states["app"]; ok {
		t.Fatal("app container was reported as ephemeral")
	}
}

func TestExitedEphemeralContainers(t *testing.T) {
	infos := []podman.ContainerInfo{
		{Names: []string{"default_web"}, State: "exited", Labels: map[string]string{}},
		{Names: []string{"default_web__debug_a"}, State: "running", Labels: map[string]string{podman.EphemeralContainerLabel: "a"}},
		{Names: []string{"default_web__debug_b"}, State: "exited", Labels: map[string]string{podman.EphemeralContainerLabel: "b"}},
	}
	got := exitedEphemeralContainers(infos)
	if len(got) != 1 || got[0] != "default_web__debug_b" {
		t.Fatalf("exited ephemeral containers = %v, want only the exited debug container", got)
	}
}

// tic-e7ca: a pod shape Deployment instance that was reset for a pod template
// change must not report the containers of the pod it replaced. The old status
// derivation read the previous pod's still-active plain init unit as "already
// initialized" and Podman's still-running old containers as this pod's, so the
// status said Running with the app waiting ContainerCreating and never
// recovered. The replaced pod starts as Pending with the app waiting
// PodInitializing, and then follows the new units.
func TestReplacedPodShapeStatusFollowsTheNewUnits(t *testing.T) {
	st := store.New()
	if _, err := st.CreatePod(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "web-0", Namespace: "default"},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{Name: "prepare", Image: "busybox:1.36"}},
			Containers: []corev1.Container{
				{Name: "app", Image: "demo-app:1"},
				{Name: "socket-proxy", Image: "demo-proxy:1"},
			},
		},
	}); err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	st.ResetPodForRestart("default", "web-0")
	pod, err := st.GetPod("default", "web-0")
	if err != nil {
		t.Fatalf("GetPod: %v", err)
	}
	old := pod.CreationTimestamp.Time.Add(-time.Hour).Truncate(time.Second)
	oldInfos := []podman.ContainerInfo{
		{State: "running", Status: "Up 54 minutes", StartedAt: old.Unix(),
			Labels: map[string]string{"io.kubernetes.container.name": "app"}},
		{State: "running", Status: "Up 54 minutes", StartedAt: old.Unix(),
			Labels: map[string]string{"io.kubernetes.container.name": "socket-proxy"}},
	}
	oldUnits := fakeUnitStates(map[string]*systemd.UnitState{
		"default_web-0_prepare.service": {Active: "active", Sub: "exited", Result: "success",
			MainStart: old, MainExit: old.Add(time.Second)},
	})

	syncPodShapeStatus(t, st, "web-0", oldInfos, oldUnits)

	got, err := st.GetPod("default", "web-0")
	if err != nil {
		t.Fatalf("GetPod: %v", err)
	}
	if got.Status.Phase != corev1.PodPending {
		t.Errorf("phase = %q, want Pending while the replaced pod starts", got.Status.Phase)
	}
	for _, cs := range got.Status.ContainerStatuses {
		if cs.State.Running != nil {
			t.Errorf("container %s reported running while it is still the previous pod's", cs.Name)
		}
		if cs.State.Waiting == nil || cs.State.Waiting.Reason != "PodInitializing" {
			t.Errorf("container %s state = %+v, want waiting PodInitializing", cs.Name, cs.State)
		}
		if cs.Ready {
			t.Errorf("container %s reported ready", cs.Name)
		}
	}
	if len(got.Status.InitContainerStatuses) != 1 {
		t.Fatalf("init container statuses = %v", got.Status.InitContainerStatuses)
	}
	if init := got.Status.InitContainerStatuses[0]; init.State.Waiting == nil || init.State.Waiting.Reason != "ContainerCreating" {
		t.Errorf("init container state = %+v, want waiting ContainerCreating", init.State)
	}

	// The replacement ran: the init unit restarted and every container is new.
	fresh := pod.CreationTimestamp.Time.Add(2 * time.Second).Truncate(time.Second)
	newInfos := []podman.ContainerInfo{
		{State: "running", Status: "Up 1 second", StartedAt: fresh.Unix(),
			Labels: map[string]string{"io.kubernetes.container.name": "app"}},
		{State: "running", Status: "Up 1 second", StartedAt: fresh.Unix(),
			Labels: map[string]string{"io.kubernetes.container.name": "socket-proxy"}},
	}
	newUnits := fakeUnitStates(map[string]*systemd.UnitState{
		"default_web-0_prepare.service": {Active: "active", Sub: "exited", Result: "success",
			MainStart: fresh, MainExit: fresh},
	})

	syncPodShapeStatus(t, st, "web-0", newInfos, newUnits)

	got, err = st.GetPod("default", "web-0")
	if err != nil {
		t.Fatalf("GetPod: %v", err)
	}
	if got.Status.Phase != corev1.PodRunning {
		t.Errorf("phase = %q, want Running after the replacement", got.Status.Phase)
	}
	for _, cs := range got.Status.ContainerStatuses {
		if cs.State.Waiting != nil {
			t.Errorf("container %s waiting with %q while it runs", cs.Name, cs.State.Waiting.Reason)
		}
		if cs.State.Running == nil {
			t.Errorf("container %s state = %+v, want running", cs.Name, cs.State)
		}
	}
	if init := got.Status.InitContainerStatuses[0]; init.State.Terminated == nil || init.State.Terminated.Reason != "Completed" {
		t.Errorf("init container state = %+v, want terminated Completed", init.State)
	}
}

func TestParseInstallArgsCertificateFlags(t *testing.T) {
	cfg, err := parseInstallArgs([]string{"--rotate-ca", "--reissue-server-cert"}, 6443)
	if err != nil {
		t.Fatalf("parseInstallArgs: %v", err)
	}
	if !cfg.RotateCA {
		t.Error("--rotate-ca was not parsed")
	}
	if !cfg.ReissueServerCert {
		t.Error("--reissue-server-cert was not parsed")
	}
	if cfg.Port != 6443 {
		t.Errorf("port = %d, want 6443", cfg.Port)
	}
}

func TestParseInstallArgsPodSecurityDefault(t *testing.T) {
	for _, args := range [][]string{
		{"--pod-security-default", "restricted"},
		{"--pod-security-default=restricted"},
	} {
		cfg, err := parseInstallArgs(args, 6443)
		if err != nil {
			t.Fatalf("parseInstallArgs(%v): %v", args, err)
		}
		if cfg.PodSecurity.Enforce != "restricted" {
			t.Errorf("parseInstallArgs(%v) enforce = %q, want restricted", args, cfg.PodSecurity.Enforce)
		}
	}

	if _, err := parseInstallArgs([]string{"--pod-security-default=nope"}, 6443); err == nil {
		t.Fatal("an invalid --pod-security-default was accepted")
	}
	if _, err := parseInstallArgs([]string{"--pod-security-default"}, 6443); err == nil {
		t.Fatal("--pod-security-default without a value was accepted")
	}
}

func TestParseInstallArgsRejectsRegenerateCerts(t *testing.T) {
	_, err := parseInstallArgs([]string{"--regenerate-certs"}, 6443)
	if err == nil {
		t.Fatal("--regenerate-certs was accepted")
	}
	if !strings.Contains(err.Error(), "--rotate-ca") {
		t.Errorf("error %q does not name --rotate-ca", err)
	}
}

// The infra container of a Podman pod carries the pod labels but no container
// name. In a pod with one app container it must not stand in for the app:
// that showed a pod whose app container never started as Running 1/1.
func TestInfraContainerIsNotTheAppContainer(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "web-0", Namespace: "demo"},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{Name: "prepare", Image: "busybox"}},
			Containers:     []corev1.Container{{Name: "main", Image: "busybox"}},
		},
	}
	infos := []podman.ContainerInfo{{
		State:   "running",
		IsInfra: true,
		Labels: map[string]string{
			"io.kubernetes.pod.name":      "web-0",
			"io.kubernetes.pod.namespace": "demo",
		},
	}}
	apps := nonEphemeralContainers(infos)
	if len(apps) != 0 {
		t.Fatalf("nonEphemeralContainers kept the infra container: %+v", apps)
	}
	phase, states := podmanContainerStates(pod, apps)
	if phase != corev1.PodPending {
		t.Fatalf("phase = %q, want Pending while the app container never ran", phase)
	}
	if states["main"].Phase == corev1.PodRunning {
		t.Fatal("app container reported running from the infra container")
	}
}
