package server_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"q8s/internal/quadlet"
	"q8s/internal/server"
	"q8s/internal/store"
)

func newProjectionVolumeTestServer(t *testing.T) (ts *httptest.Server, configDir, quadletDir string) {
	t.Helper()
	certPEM, keyPEM := genTestCert(t)
	configDir = filepath.Join(t.TempDir(), "configmaps")
	quadletDir = t.TempDir()
	srv, err := server.New(server.Config{
		Store:      store.New(),
		CertPEM:    certPEM,
		KeyPEM:     keyPEM,
		ConfigDir:  configDir,
		QuadletDir: quadletDir,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ts = httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return ts, configDir, quadletDir
}

func projectionSecretBody(ns, name string, data map[string]interface{}) map[string]interface{} {
	return map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]interface{}{"name": name, "namespace": ns},
		"stringData": data,
	}
}

func projectionConfigMapBody(ns, name string, data map[string]interface{}) map[string]interface{} {
	return map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]interface{}{"name": name, "namespace": ns},
		"data":       data,
	}
}

func addProjectionVolumeToSpec(spec map[string]interface{}, volume, mountPath string, source map[string]interface{}) {
	// The API accepts the source inline on the volume, not below volumeSource.
	spec["volumes"] = []interface{}{projectionMergeMaps(map[string]interface{}{"name": volume}, source)}
	spec["containers"].([]interface{})[0].(map[string]interface{})["volumeMounts"] = []interface{}{
		map[string]interface{}{"name": volume, "mountPath": mountPath},
	}
}

func projectionMergeMaps(base, extra map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(base)+len(extra))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

func projectionPodBody(ns, name string, source map[string]interface{}) map[string]interface{} {
	body := podBody(ns, name, "nginx")
	spec := body["spec"].(map[string]interface{})
	addProjectionVolumeToSpec(spec, "data", "/etc/data", source)
	return body
}

func projectionSecretSource(name string, defaultMode *int32, items []interface{}) map[string]interface{} {
	src := map[string]interface{}{"secret": map[string]interface{}{"secretName": name}}
	secret := src["secret"].(map[string]interface{})
	if defaultMode != nil {
		secret["defaultMode"] = *defaultMode
	}
	if items != nil {
		secret["items"] = items
	}
	return src
}

func projectionConfigMapSource(name string, defaultMode *int32, items []interface{}) map[string]interface{} {
	src := map[string]interface{}{"configMap": map[string]interface{}{"name": name}}
	cm := src["configMap"].(map[string]interface{})
	if defaultMode != nil {
		cm["defaultMode"] = *defaultMode
	}
	if items != nil {
		cm["items"] = items
	}
	return src
}

func projectionStatMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return info.Mode().Perm()
}

func assertProjectionMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	if got := projectionStatMode(t, path); got != want {
		t.Fatalf("%s mode = %o, want %o", path, got, want)
	}
}

func assertProjectionFile(t *testing.T, path, want string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if string(b) != want {
		t.Fatalf("%s = %q, want %q", path, b, want)
	}
}

func TestSharedSecretDirIsWorldTraversableWithReadableFiles(t *testing.T) {
	ts, configDir, _ := newProjectionVolumeTestServer(t)
	secretDir := filepath.Join(filepath.Dir(configDir), "secrets")

	resp := post(t, ts.URL+"/api/v1/namespaces/default/secrets", projectionSecretBody("default", "creds", map[string]interface{}{"user": "alice"}))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	dir := filepath.Join(secretDir, "default", "creds")
	assertProjectionMode(t, secretDir, 0700)
	assertProjectionMode(t, filepath.Join(secretDir, "default"), 0700)
	assertProjectionMode(t, dir, 0755)
	assertProjectionMode(t, filepath.Join(dir, "user"), 0644)

	// An existing directory and file left behind by an older q8s get the new
	// modes on the next write, not only on a fresh create.
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dir, "user"), 0600); err != nil {
		t.Fatal(err)
	}
	resp = strategicPatch(t, ts.URL+"/api/v1/namespaces/default/secrets/creds", map[string]interface{}{
		"stringData": map[string]interface{}{"user": "alice2"},
	})
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	assertProjectionMode(t, dir, 0755)
	assertProjectionMode(t, filepath.Join(dir, "user"), 0644)
	assertProjectionFile(t, filepath.Join(dir, "user"), "alice2")
}

func TestProjectedSecretDefaultMode(t *testing.T) {
	ts, configDir, quadletDir := newProjectionVolumeTestServer(t)
	secretDir := filepath.Join(filepath.Dir(configDir), "secrets")

	resp := post(t, ts.URL+"/api/v1/namespaces/default/secrets", projectionSecretBody("default", "projected", map[string]interface{}{"token": "alice"}))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	mode := int32(0444)
	resp = post(t, ts.URL+"/api/v1/namespaces/default/pods", projectionPodBody("default", "mode-pod", projectionSecretSource("projected", &mode, nil)))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	dir := filepath.Join(secretDir, "default", "_vol", "mode-pod", "data")
	assertProjectionMode(t, dir, 0755)
	assertProjectionMode(t, filepath.Join(secretDir, "default"), 0700)
	assertProjectionMode(t, filepath.Join(dir, "token"), 0444)
	assertProjectionFile(t, filepath.Join(dir, "token"), "alice")

	container := readTestFile(t, filepath.Join(quadletDir, "default_mode-pod.container"))
	if !strings.Contains(container, "Volume="+dir+":/etc/data:ro,z") {
		t.Fatalf("expected projected volume in quadlet:\n%s", container)
	}
}

func TestProjectedSecretItemsPathsAndModes(t *testing.T) {
	ts, configDir, _ := newProjectionVolumeTestServer(t)
	secretDir := filepath.Join(filepath.Dir(configDir), "secrets")

	resp := post(t, ts.URL+"/api/v1/namespaces/default/secrets", projectionSecretBody("default", "item-secret", map[string]interface{}{
		"user":  "alice",
		"pass":  "s3cret",
		"extra": "unused",
	}))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	defaultMode := int32(0440)
	items := []interface{}{
		map[string]interface{}{"key": "user", "path": "nested/user.txt", "mode": 0400},
		map[string]interface{}{"key": "pass", "path": "pass"},
	}
	resp = post(t, ts.URL+"/api/v1/namespaces/default/pods", projectionPodBody("default", "item-pod", projectionSecretSource("item-secret", &defaultMode, items)))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	dir := filepath.Join(secretDir, "default", "_vol", "item-pod", "data")
	assertProjectionMode(t, filepath.Join(dir, "nested"), 0755)
	assertProjectionMode(t, filepath.Join(dir, "nested", "user.txt"), 0400)
	assertProjectionFile(t, filepath.Join(dir, "nested", "user.txt"), "alice")
	assertProjectionMode(t, filepath.Join(dir, "pass"), 0440)
	assertProjectionFile(t, filepath.Join(dir, "pass"), "s3cret")
	for _, absent := range []string{filepath.Join(dir, "user"), filepath.Join(dir, "extra")} {
		if _, err := os.Stat(absent); !os.IsNotExist(err) {
			t.Fatalf("projected volume must contain only listed keys, %s exists", absent)
		}
	}
}

func TestProjectedSecretUpdateRewritesAndRemovesStaleKey(t *testing.T) {
	ts, configDir, _ := newProjectionVolumeTestServer(t)
	secretDir := filepath.Join(filepath.Dir(configDir), "secrets")

	resp := post(t, ts.URL+"/api/v1/namespaces/default/secrets", projectionSecretBody("default", "live-secret", map[string]interface{}{
		"user": "alice",
		"gone": "bye",
	}))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	mode := int32(0444)
	resp = post(t, ts.URL+"/api/v1/namespaces/default/pods", projectionPodBody("default", "live-pod", projectionSecretSource("live-secret", &mode, nil)))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	dir := filepath.Join(secretDir, "default", "_vol", "live-pod", "data")
	assertProjectionFile(t, filepath.Join(dir, "gone"), "bye")

	patch, _ := json.Marshal([]map[string]interface{}{
		{"op": "replace", "path": "/data/user", "value": "YWxpY2Uy"},
		{"op": "remove", "path": "/data/gone"},
	})
	req, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/v1/namespaces/default/secrets/live-secret", strings.NewReader(string(patch)))
	req.Header.Set("Content-Type", "application/json-patch+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	assertProjectionFile(t, filepath.Join(dir, "user"), "alice2")
	assertProjectionMode(t, filepath.Join(dir, "user"), 0444)
	if _, err := os.Stat(filepath.Join(dir, "gone")); !os.IsNotExist(err) {
		t.Fatalf("removed secret key still has a projected file: %v", err)
	}
}

func TestProjectedConfigMapItemsAndUpdate(t *testing.T) {
	ts, configDir, _ := newProjectionVolumeTestServer(t)

	resp := post(t, ts.URL+"/api/v1/namespaces/default/configmaps", projectionConfigMapBody("default", "cm-live", map[string]interface{}{"config": "alice"}))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	items := []interface{}{map[string]interface{}{"key": "config", "path": "sub/config.txt", "mode": 0400}}
	resp = post(t, ts.URL+"/api/v1/namespaces/default/pods", projectionPodBody("default", "cm-pod", projectionConfigMapSource("cm-live", nil, items)))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	file := filepath.Join(configDir, "default", "_vol", "cm-pod", "data", "sub", "config.txt")
	assertProjectionMode(t, filepath.Dir(file), 0755)
	assertProjectionMode(t, file, 0400)
	assertProjectionFile(t, file, "alice")

	resp = strategicPatch(t, ts.URL+"/api/v1/namespaces/default/configmaps/cm-live", map[string]interface{}{
		"data": map[string]interface{}{"config": "alice2"},
	})
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	assertProjectionFile(t, file, "alice2")
	assertProjectionMode(t, file, 0400)
}

func TestVolumeProjectionRejectedWith422(t *testing.T) {
	ts, _, _ := newProjectionVolumeTestServer(t)

	cases := []struct {
		name   string
		source map[string]interface{}
	}{
		{"parent traversal", projectionSecretSource("missing", nil, []interface{}{map[string]interface{}{"key": "k", "path": "../x"}})},
		{"absolute path", projectionSecretSource("missing", nil, []interface{}{map[string]interface{}{"key": "k", "path": "/abs"}})},
		{"empty path", projectionSecretSource("missing", nil, []interface{}{map[string]interface{}{"key": "k", "path": ""}})},
		{"item mode", projectionSecretSource("missing", nil, []interface{}{map[string]interface{}{"key": "k", "path": "k", "mode": 01777}})},
		{"default mode", projectionSecretSource("missing", projectionModePtr(01777), nil)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", projectionPodBody("default", "bad-pod", tc.source))
			assertStatus(t, resp, http.StatusUnprocessableEntity)
			resp.Body.Close()
		})
	}
}

func TestDeploymentJobAndCronProjectedVolumeLines(t *testing.T) {
	ts, configDir, quadletDir := newProjectionVolumeTestServer(t)
	secretDir := filepath.Join(filepath.Dir(configDir), "secrets")

	resp := post(t, ts.URL+"/api/v1/namespaces/default/secrets", projectionSecretBody("default", "refs", map[string]interface{}{"token": "alice"}))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	items := []interface{}{map[string]interface{}{"key": "token", "path": "token"}}
	source := projectionSecretSource("refs", nil, items)

	deploy := deployBody("default", "proj-dep", "nginx")
	deploySpec := deploy["spec"].(map[string]interface{})["template"].(map[string]interface{})["spec"].(map[string]interface{})
	addProjectionVolumeToSpec(deploySpec, "sec", "/etc/sec", source)
	resp = post(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments", deploy)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	depPath := filepath.Join(secretDir, "default", "_vol", "proj-dep-0", "sec")
	depOut := readTestFile(t, filepath.Join(quadletDir, "default_proj-dep-0.container"))
	if !strings.Contains(depOut, "Volume="+depPath+":/etc/sec:ro,z") {
		t.Fatalf("deployment quadlet missing projected path:\n%s", depOut)
	}

	job := jobBody("default", "proj-job")
	jobSpec := job["spec"].(map[string]interface{})["template"].(map[string]interface{})["spec"].(map[string]interface{})
	addProjectionVolumeToSpec(jobSpec, "sec", "/etc/sec", source)
	resp = post(t, ts.URL+"/apis/batch/v1/namespaces/default/jobs", job)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	jobPath := filepath.Join(secretDir, "default", "_vol", quadlet.JobEnvBaseName("proj-job"), "sec")
	jobOut := readTestFile(t, filepath.Join(quadletDir, "default_proj-job__job.container"))
	if !strings.Contains(jobOut, "Volume="+jobPath+":/etc/sec:ro,z") {
		t.Fatalf("job quadlet missing projected path:\n%s", jobOut)
	}

	cron := cronJobBody("default", "proj-cron", "0 * * * *")
	cronSpec := cron["spec"].(map[string]interface{})["jobTemplate"].(map[string]interface{})["spec"].(map[string]interface{})["template"].(map[string]interface{})["spec"].(map[string]interface{})
	addProjectionVolumeToSpec(cronSpec, "sec", "/etc/sec", source)
	resp = post(t, ts.URL+"/apis/batch/v1/namespaces/default/cronjobs", cron)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	cronPath := filepath.Join(secretDir, "default", "_vol", quadlet.CronJobEnvBaseName("proj-cron"), "sec")
	cronOut := readTestFile(t, filepath.Join(quadletDir, "default_proj-cron__cron.container"))
	if !strings.Contains(cronOut, "Volume="+cronPath+":/etc/sec:ro,z") {
		t.Fatalf("cronjob quadlet missing projected path:\n%s", cronOut)
	}
}

func TestDeletePodRemovesProjectedVolumeDir(t *testing.T) {
	ts, configDir, _ := newProjectionVolumeTestServer(t)
	secretDir := filepath.Join(filepath.Dir(configDir), "secrets")

	resp := post(t, ts.URL+"/api/v1/namespaces/default/secrets", projectionSecretBody("default", "delete-secret", map[string]interface{}{"token": "alice"}))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	mode := int32(0444)
	resp = post(t, ts.URL+"/api/v1/namespaces/default/pods", projectionPodBody("default", "delete-pod", projectionSecretSource("delete-secret", &mode, nil)))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	dir := filepath.Join(secretDir, "default", "_vol", "delete-pod")
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("expected projected directory before delete: %v", err)
	}

	resp = do(t, http.MethodDelete, ts.URL+"/api/v1/namespaces/default/pods/delete-pod", nil)
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("projected directory survived pod delete: %v", err)
	}
}

func projectionModePtr(v int32) *int32 { return &v }

// TestVolumeNameTraversalRejected: a Secret volume name is a path element of
// its projected directory, so "../../other/secret" would write into another
// namespace's secret directory. The API refuses any name that is not a label.
func TestVolumeNameTraversalRejected(t *testing.T) {
	ts, _, _ := newProjectionVolumeTestServer(t)
	for _, volName := range []string{"../../other/secret", "..", "a/b", "Data"} {
		t.Run(volName, func(t *testing.T) {
			body := podBody("default", "bad-name", "nginx")
			spec := body["spec"].(map[string]interface{})
			addProjectionVolumeToSpec(spec, volName, "/etc/data", projectionSecretSource("s", projectionModePtr(0400), nil))
			resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", body)
			assertStatus(t, resp, http.StatusUnprocessableEntity)
			resp.Body.Close()
		})
	}
}
