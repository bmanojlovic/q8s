package server_test

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"q8s/internal/store"
)

// The API must accept the free-form exec fields Kubernetes accepts (newlines
// included, so a multi-line sh -c script works) and refuse only the one byte
// no unit, argv or EnvironmentFile can carry: NUL.

// specContainers returns the pod spec's containers slice of a create body for
// the kind whose body helper produced it.
func specContainers(t *testing.T, body map[string]interface{}, kind string) []interface{} {
	t.Helper()
	spec := body["spec"].(map[string]interface{})
	switch kind {
	case "Pod":
	case "Deployment", "Job":
		spec = spec["template"].(map[string]interface{})["spec"].(map[string]interface{})
	case "CronJob":
		spec = spec["jobTemplate"].(map[string]interface{})["spec"].(map[string]interface{})["template"].(map[string]interface{})["spec"].(map[string]interface{})
	default:
		t.Fatalf("unknown kind %q", kind)
	}
	return spec["containers"].([]interface{})
}

// TestExecFieldsNULRejectedAtAPI: a NUL in command, args, a literal env value
// or an exec probe command is refused with 422 on create and update, for every
// kind q8s runs.
func TestExecFieldsNULRejectedAtAPI(t *testing.T) {
	ts, _ := newTestServer(t)

	cases := []struct {
		name string
		kind string
		url  string
		body func() map[string]interface{}
		set  func(map[string]interface{})
	}{
		{
			name: "pod args",
			kind: "Pod",
			url:  "/api/v1/namespaces/default/pods",
			body: func() map[string]interface{} { return podBody("default", "nulpod", "img") },
			set:  func(c map[string]interface{}) { c["args"] = []interface{}{"a\x00b"} },
		},
		{
			name: "deployment command",
			kind: "Deployment",
			url:  "/apis/apps/v1/namespaces/default/deployments",
			body: func() map[string]interface{} { return deployBody("default", "nuldep", "img") },
			set:  func(c map[string]interface{}) { c["command"] = []interface{}{"a\x00b"} },
		},
		{
			name: "job env value",
			kind: "Job",
			url:  "/apis/batch/v1/namespaces/default/jobs",
			body: func() map[string]interface{} { return jobBody("default", "nuljob") },
			set: func(c map[string]interface{}) {
				c["env"] = []interface{}{map[string]interface{}{"name": "FOO", "value": "a\x00b"}}
			},
		},
		{
			name: "cronjob exec probe",
			kind: "CronJob",
			url:  "/apis/batch/v1/namespaces/default/cronjobs",
			body: func() map[string]interface{} { return cronJobBody("default", "nulcron", "0 3 * * *") },
			set: func(c map[string]interface{}) {
				c["livenessProbe"] = map[string]interface{}{
					"exec": map[string]interface{}{"command": []interface{}{"sh", "-c", "a\x00b"}},
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.body()
			tc.set(specContainers(t, body, tc.kind)[0].(map[string]interface{}))
			resp := post(t, ts.URL+tc.url, body)
			assertStatus(t, resp, http.StatusUnprocessableEntity)
			resp.Body.Close()
		})
	}
}

// TestDeploymentNULInArgsRejectedOnUpdate: the update path validates too, so a
// stored object cannot be patched into a NUL that only fails at render time.
func TestDeploymentNULInArgsRejectedOnUpdate(t *testing.T) {
	st := store.New()
	srv := newTestServerWithQuadletDir(t, st, t.TempDir())
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	url := ts.URL + "/apis/apps/v1/namespaces/default/deployments/nulupd"
	resp := post(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments", deployBody("default", "nulupd", "img"))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	body := deployBody("default", "nulupd", "img")
	containers := specContainers(t, body, "Deployment")
	containers[0].(map[string]interface{})["args"] = []interface{}{"a\x00b"}
	resp = do(t, http.MethodPut, url, body)
	assertStatus(t, resp, http.StatusUnprocessableEntity)
	resp.Body.Close()
}

// TestDeploymentMultiLineCommandRenders: a multi-line sh -c command is a
// normal manifest. The Deployment is accepted (201) and its instance quadlet
// keeps the script in the JSON Entrypoint= value with the newline escaped.
func TestDeploymentMultiLineCommandRenders(t *testing.T) {
	st := store.New()
	quadletDir := t.TempDir()
	srv := newTestServerWithQuadletDir(t, st, quadletDir)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	script := "set -eu\necho one\necho two\n"
	body := deployBody("default", "multiline", "img")
	containers := specContainers(t, body, "Deployment")
	containers[0].(map[string]interface{})["command"] = []interface{}{"/bin/sh", "-c", script}

	resp := post(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments", body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	unit := readTestFile(t, filepath.Join(quadletDir, "default_multiline-0.container"))
	want := `Entrypoint=["/bin/sh","-c","set -eu\necho one\necho two\n"]` + "\n"
	if !strings.Contains(unit, want) {
		t.Fatalf("instance quadlet does not contain %q:\n%s", want, unit)
	}
	// The escaped newline must not have opened a new unit-file line.
	if strings.Contains(unit, "\necho one\n") {
		t.Fatalf("multi-line command leaked raw newlines into the quadlet:\n%s", unit)
	}
}
