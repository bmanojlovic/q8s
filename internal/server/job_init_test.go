package server_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"q8s/internal/cronruns"
	"q8s/internal/server"
	"q8s/internal/store"
	"q8s/internal/systemd"
)

func newUnitStateServer(t *testing.T, st *store.Store, states map[string]*systemd.UnitState) *httptest.Server {
	t.Helper()
	certPEM, keyPEM := genTestCert(t)
	srv, err := server.New(server.Config{
		Store:   st,
		CertPEM: certPEM,
		KeyPEM:  keyPEM,
		UnitState: func(name string) (*systemd.UnitState, error) {
			return states[name], nil
		},
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return ts
}

func createInitJob(t *testing.T, ts *httptest.Server, name string, init map[string]interface{}) {
	t.Helper()
	body := jobBody("default", name)
	spec := body["spec"].(map[string]interface{})["template"].(map[string]interface{})["spec"].(map[string]interface{})
	spec["restartPolicy"] = "Never"
	spec["initContainers"] = []interface{}{init}
	resp := post(t, ts.URL+"/apis/batch/v1/namespaces/default/jobs", body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
}

func TestJobPodReportsInitContainerProgress(t *testing.T) {
	st := store.New()
	ts := newUnitStateServer(t, st, map[string]*systemd.UnitState{
		"default_batch__jobpod_prepare.service": {Active: "activating", Sub: "start"},
	})
	createInitJob(t, ts, "batch", map[string]interface{}{"name": "prepare", "image": "busybox:1.36"})

	resp := get(t, ts.URL+"/api/v1/namespaces/default/pods/batch-run")
	assertStatus(t, resp, http.StatusOK)
	pod := decodeBody(t, resp)
	if got := nested(pod, "status")["phase"]; got != "Pending" {
		t.Fatalf("phase = %v, want Pending while the init unit runs", got)
	}
	statuses, _ := nested(pod, "status")["initContainerStatuses"].([]interface{})
	if len(statuses) != 1 {
		t.Fatalf("initContainerStatuses = %v", statuses)
	}
	if state := nested(statuses[0].(map[string]interface{}), "state"); state["running"] == nil {
		t.Fatalf("init state = %v, want running", state)
	}

	resp = getWithAccept(t, ts.URL+"/api/v1/namespaces/default/pods", "application/json;as=Table;v=v1;g=meta.k8s.io")
	assertStatus(t, resp, http.StatusOK)
	body := readAll(t, resp)
	if !strings.Contains(body, "Init:0/1") {
		t.Fatalf("pods table has no Init:0/1:\n%s", body)
	}
}

func TestJobPodReportsFailedInitContainerWithNever(t *testing.T) {
	st := store.New()
	ts := newUnitStateServer(t, st, map[string]*systemd.UnitState{
		"default_batch__jobpod_prepare.service": {Active: "failed", Result: "exit-code", ExitCode: 2},
		"default_batch__job.service":            {Active: "inactive", Result: "success"},
	})
	createInitJob(t, ts, "batch", map[string]interface{}{"name": "prepare", "image": "busybox:1.36"})

	resp := get(t, ts.URL+"/api/v1/namespaces/default/pods/batch-run")
	assertStatus(t, resp, http.StatusOK)
	pod := decodeBody(t, resp)
	if got := nested(pod, "status")["phase"]; got != "Failed" {
		t.Fatalf("phase = %v, want Failed", got)
	}
	statuses, _ := nested(pod, "status")["initContainerStatuses"].([]interface{})
	if len(statuses) != 1 {
		t.Fatalf("initContainerStatuses = %v", statuses)
	}
	terminated := nested(statuses[0].(map[string]interface{}), "state", "terminated")
	if terminated["exitCode"] != float64(2) || terminated["reason"] != "Error" {
		t.Fatalf("terminated state = %v", terminated)
	}

	resp = getWithAccept(t, ts.URL+"/api/v1/namespaces/default/pods", "application/json;as=Table;v=v1;g=meta.k8s.io")
	assertStatus(t, resp, http.StatusOK)
	body := readAll(t, resp)
	if !strings.Contains(body, "Init:Error") {
		t.Fatalf("pods table has no Init:Error:\n%s", body)
	}
}

func TestJobRunPodWithFinishedRunShowsCompletedInitContainers(t *testing.T) {
	fake := newFakeJournal()
	base := time.Unix(1700000000, 0).UTC()
	installJobRun(fake, "default", "batch", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", base, "succeeded")
	ts, _ := newCronRunServer(t, fake)

	body := jobBody("default", "batch")
	spec := body["spec"].(map[string]interface{})["template"].(map[string]interface{})["spec"].(map[string]interface{})
	spec["initContainers"] = []interface{}{map[string]interface{}{"name": "prepare", "image": "busybox:1.36"}}
	body["metadata"].(map[string]interface{})["creationTimestamp"] = oldCreationTimestamp
	resp := post(t, ts.URL+"/apis/batch/v1/namespaces/default/jobs", body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	resp = get(t, ts.URL+"/api/v1/namespaces/default/pods/batch-run")
	assertStatus(t, resp, http.StatusOK)
	pod := decodeBody(t, resp)
	statuses, _ := nested(pod, "status")["initContainerStatuses"].([]interface{})
	if len(statuses) != 1 {
		t.Fatalf("initContainerStatuses = %v", statuses)
	}
	terminated := nested(statuses[0].(map[string]interface{}), "state", "terminated")
	if terminated["reason"] != "Completed" {
		t.Fatalf("finished init state = %v, want Completed", terminated)
	}
}

func TestJobPodLogsSelectInitAndSidecarUnits(t *testing.T) {
	fake := newFakeJournal()
	base := time.Unix(1700000000, 0).UTC()
	installJobRun(fake, "default", "batch", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", base, "succeeded")
	fake.runs["default_batch__jobpod_prepare.service"] = []byte(strings.Join([]string{
		journalJSON("11111111111111111111111111111111", cronruns.MessageIDStarted, base.Add(-5*time.Second), ""),
		journalJSON("11111111111111111111111111111111", cronruns.MessageIDExited, base.Add(-2*time.Second), `,"EXIT_STATUS":"0"`),
		journalJSON("11111111111111111111111111111111", cronruns.MessageIDSucceeded, base.Add(-time.Second), ""),
	}, "\n"))
	fake.runs["default_batch__jobpod_proxy.service"] = []byte(
		journalJSON("22222222222222222222222222222222", cronruns.MessageIDStarted, base.Add(-4*time.Second), ""))
	fake.logs["default_batch__jobpod_prepare"] = []byte(`{"MESSAGE":"init output"}`)
	fake.logs["default_batch__jobpod_proxy"] = []byte(`{"MESSAGE":"sidecar output"}`)
	fake.logs["default_batch__job"] = []byte(`{"MESSAGE":"app output"}`)
	ts, _ := newCronRunServer(t, fake)

	body := jobBody("default", "batch")
	spec := body["spec"].(map[string]interface{})["template"].(map[string]interface{})["spec"].(map[string]interface{})
	spec["initContainers"] = []interface{}{
		map[string]interface{}{"name": "prepare", "image": "busybox:1.36"},
		map[string]interface{}{"name": "proxy", "image": "envoy:1.31", "restartPolicy": "Always"},
	}
	body["metadata"].(map[string]interface{})["creationTimestamp"] = oldCreationTimestamp
	resp := post(t, ts.URL+"/apis/batch/v1/namespaces/default/jobs", body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	for _, tc := range []struct {
		container  string
		unit       string
		invocation string
		want       string
	}{
		{"prepare", "default_batch__jobpod_prepare.service", "11111111111111111111111111111111", "init output\n"},
		{"proxy", "default_batch__jobpod_proxy.service", "22222222222222222222222222222222", "sidecar output\n"},
	} {
		resp := get(t, ts.URL+"/api/v1/namespaces/default/pods/batch-run/log?container="+tc.container)
		assertStatus(t, resp, http.StatusOK)
		if got := readAll(t, resp); got != tc.want {
			t.Errorf("logs for %s = %q, want %q", tc.container, got, tc.want)
		}
		args := lastJournalArgs(fake)
		if !containsArg(args, "-u") || !containsArg(args, tc.unit) {
			t.Errorf("%s logs used wrong unit: %v", tc.container, args)
		}
		containerArg := "CONTAINER_NAME=" + strings.TrimSuffix(tc.unit, ".service")
		if !containsArg(args, containerArg) {
			t.Errorf("%s logs used wrong container: %v", tc.container, args)
		}
		if !containsArg(args, "_SYSTEMD_INVOCATION_ID="+tc.invocation) {
			t.Errorf("%s logs used wrong init invocation: %v", tc.container, args)
		}
	}
}

func TestCronRunPodCarriesInitContainerStatuses(t *testing.T) {
	fake := newFakeJournal()
	f := newCronFixture()
	f.install(fake)
	ts, _ := newCronRunServer(t, fake)

	body := cronJobWithLabels("default", "cron")
	tmplSpec := body["spec"].(map[string]interface{})["jobTemplate"].(map[string]interface{})["spec"].(map[string]interface{})["template"].(map[string]interface{})["spec"].(map[string]interface{})
	tmplSpec["initContainers"] = []interface{}{map[string]interface{}{"name": "prepare", "image": "busybox:1.36"}}
	createCronJob(t, ts, body)

	resp := get(t, ts.URL+"/api/v1/namespaces/default/pods")
	assertStatus(t, resp, http.StatusOK)
	items := listItems(t, decodeBody(t, resp))
	pod := findItem(items, f.jobA+"-run")
	if pod == nil {
		t.Fatalf("run pod %s-run not found", f.jobA)
	}
	statuses, _ := nested(pod, "status")["initContainerStatuses"].([]interface{})
	if len(statuses) != 1 {
		t.Fatalf("initContainerStatuses = %v", statuses)
	}
	terminated := nested(statuses[0].(map[string]interface{}), "state", "terminated")
	if terminated["reason"] != "Completed" {
		t.Fatalf("init state = %v, want Completed", terminated)
	}
}

func readAll(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	var b strings.Builder
	if _, err := io.Copy(&b, resp.Body); err != nil {
		t.Fatal(err)
	}
	return b.String()
}
