package server_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"q8s/internal/names"
	"q8s/internal/store"
)

func hostAliasJSON(ip string, hostnames ...string) map[string]interface{} {
	names := make([]interface{}, 0, len(hostnames))
	for _, name := range hostnames {
		names = append(names, name)
	}
	return map[string]interface{}{"ip": ip, "hostnames": names}
}

func TestPodHostAliasesValidationThroughAPI(t *testing.T) {
	ts, _ := newTestServer(t)

	for i, tc := range []struct {
		name      string
		alias     map[string]interface{}
		wantField string
	}{
		{
			name:      "bad IP",
			alias:     hostAliasJSON("not-an-ip", "web.example.com"),
			wantField: "spec.hostAliases[0].ip: Invalid value",
		},
		{
			name:      "empty IP",
			alias:     hostAliasJSON("", "web.example.com"),
			wantField: "spec.hostAliases[0].ip: Required value",
		},
		{
			name:      "no hostnames",
			alias:     map[string]interface{}{"ip": "192.0.2.10", "hostnames": []interface{}{}},
			wantField: "spec.hostAliases[0].hostnames: Required value",
		},
		{
			name:      "empty hostname",
			alias:     hostAliasJSON("192.0.2.10", ""),
			wantField: "spec.hostAliases[0].hostnames[0]: Invalid value",
		},
		{
			name:      "uppercase hostname",
			alias:     hostAliasJSON("192.0.2.10", "Web.Example.com"),
			wantField: "spec.hostAliases[0].hostnames[0]: Invalid value",
		},
		{
			name:      "newline hostname",
			alias:     hostAliasJSON("192.0.2.10", "web.example.com\n[Service]\nExecStartPre=/bin/evil"),
			wantField: "spec.hostAliases[0].hostnames[0]: Invalid value",
		},
		{
			name:      "equals hostname",
			alias:     hostAliasJSON("192.0.2.10", "web.example.com=evil"),
			wantField: "spec.hostAliases[0].hostnames[0]: Invalid value",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := podBody("default", fmt.Sprintf("bad-alias-%d", i), "example.com/app:1")
			body["spec"].(map[string]interface{})["hostAliases"] = []interface{}{tc.alias}
			resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", body)
			assertStatus(t, resp, http.StatusUnprocessableEntity)
			msg := responseMessage(t, resp)
			if !strings.Contains(msg, tc.wantField) {
				t.Fatalf("message = %q, want substring %q", msg, tc.wantField)
			}
		})
	}
}

func TestPodHostAliasesAcceptedThroughAPI(t *testing.T) {
	ts, _ := newTestServer(t)
	body := podBody("default", "aliases", "example.com/app:1")
	body["spec"].(map[string]interface{})["hostAliases"] = []interface{}{
		hostAliasJSON("192.0.2.10", "web.example.com", "api.example.com"),
		hostAliasJSON("2001:db8::1", "db.example.com"),
	}
	resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
}

func TestTemplateHostAliasesValidationThroughAPI(t *testing.T) {
	ts, _ := newTestServer(t)
	bad := hostAliasJSON("not-an-ip", "web.example.com")

	dep := deployBody("default", "bad-alias-dep", "example.com/app:1")
	dep["spec"].(map[string]interface{})["template"].(map[string]interface{})["spec"].(map[string]interface{})["hostAliases"] = []interface{}{bad}

	job := jobBody("default", "bad-alias-job")
	job["spec"].(map[string]interface{})["template"].(map[string]interface{})["spec"].(map[string]interface{})["hostAliases"] = []interface{}{bad}

	cron := cronJobBody("default", "bad-alias-cron", "0 3 * * *")
	cron["spec"].(map[string]interface{})["jobTemplate"].(map[string]interface{})["spec"].(map[string]interface{})["template"].(map[string]interface{})["spec"].(map[string]interface{})["hostAliases"] = []interface{}{bad}

	for _, tc := range []struct {
		name      string
		url       string
		body      map[string]interface{}
		wantField string
	}{
		{
			name:      "Deployment",
			url:       ts.URL + "/apis/apps/v1/namespaces/default/deployments",
			body:      dep,
			wantField: "spec.template.spec.hostAliases[0].ip: Invalid value",
		},
		{
			name:      "Job",
			url:       ts.URL + "/apis/batch/v1/namespaces/default/jobs",
			body:      job,
			wantField: "spec.template.spec.hostAliases[0].ip: Invalid value",
		},
		{
			name:      "CronJob",
			url:       ts.URL + "/apis/batch/v1/namespaces/default/cronjobs",
			body:      cron,
			wantField: "spec.jobTemplate.spec.template.spec.hostAliases[0].ip: Invalid value",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := post(t, tc.url, tc.body)
			assertStatus(t, resp, http.StatusUnprocessableEntity)
			msg := responseMessage(t, resp)
			if !strings.Contains(msg, tc.wantField) {
				t.Fatalf("message = %q, want substring %q", msg, tc.wantField)
			}
		})
	}
}

func fileAddHostLines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var lines []string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "AddHost=") {
			lines = append(lines, line)
		}
	}
	return lines
}

func TestHostAliasesRenderedForEveryWorkloadShape(t *testing.T) {
	st := store.New()
	quadletDir := t.TempDir()
	srv := newTestServerWithQuadletDir(t, st, quadletDir)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	aliases := []interface{}{
		hostAliasJSON("192.0.2.80", "web.example.com", "api.example.com"),
		hostAliasJSON("2001:db8::80", "db.example.com"),
	}
	want := []string{
		"AddHost=web.example.com:192.0.2.80",
		"AddHost=api.example.com:192.0.2.80",
		"AddHost=db.example.com:2001:db8::80",
	}

	pod := podBody("default", "single", "example.com/app:1")
	pod["spec"].(map[string]interface{})["hostAliases"] = aliases
	resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", pod)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	if got := fileAddHostLines(t, filepath.Join(quadletDir, names.Host(names.KindPodContainerFile, "default", "single", ""))); !reflect.DeepEqual(got, want) {
		t.Fatalf("Pod AddHost lines = %#v, want %#v", got, want)
	}

	shaped := podBody("default", "shaped", "example.com/app:1")
	shaped["spec"].(map[string]interface{})["containers"] = []interface{}{
		map[string]interface{}{"name": "app", "image": "example.com/app:1"},
		map[string]interface{}{"name": "side", "image": "example.com/side:1"},
	}
	shaped["spec"].(map[string]interface{})["hostAliases"] = aliases
	resp = post(t, ts.URL+"/api/v1/namespaces/default/pods", shaped)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	if got := fileAddHostLines(t, filepath.Join(quadletDir, names.Host(names.KindPodFile, "default", "shaped"))); !reflect.DeepEqual(got, want) {
		t.Fatalf("pod-shaped Pod AddHost lines = %#v, want %#v", got, want)
	}

	dep := deployBody("default", "dep", "example.com/app:1")
	dep["spec"].(map[string]interface{})["template"].(map[string]interface{})["spec"].(map[string]interface{})["hostAliases"] = aliases
	resp = post(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments", dep)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	if got := fileAddHostLines(t, filepath.Join(quadletDir, names.Host(names.KindPodContainerFile, "default", "dep-0", ""))); !reflect.DeepEqual(got, want) {
		t.Fatalf("Deployment AddHost lines = %#v, want %#v", got, want)
	}

	job := jobBody("default", "job")
	job["spec"].(map[string]interface{})["template"].(map[string]interface{})["spec"].(map[string]interface{})["hostAliases"] = aliases
	resp = post(t, ts.URL+"/apis/batch/v1/namespaces/default/jobs", job)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	if got := fileAddHostLines(t, filepath.Join(quadletDir, names.Host(names.KindJobFile, "default", "job"))); !reflect.DeepEqual(got, want) {
		t.Fatalf("Job AddHost lines = %#v, want %#v", got, want)
	}

	cron := cronJobBody("default", "cron", "0 3 * * *")
	cron["spec"].(map[string]interface{})["jobTemplate"].(map[string]interface{})["spec"].(map[string]interface{})["template"].(map[string]interface{})["spec"].(map[string]interface{})["hostAliases"] = aliases
	resp = post(t, ts.URL+"/apis/batch/v1/namespaces/default/cronjobs", cron)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	if got := fileAddHostLines(t, filepath.Join(quadletDir, names.Host(names.KindCronJobFile, "default", "cron"))); !reflect.DeepEqual(got, want) {
		t.Fatalf("CronJob AddHost lines = %#v, want %#v", got, want)
	}
}
