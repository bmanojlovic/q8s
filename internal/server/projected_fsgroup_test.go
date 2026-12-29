package server_test

import (
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestProjectedSecretFSGroupAfterWriteAndRewrite(t *testing.T) {
	ts, configDir, _ := newProjectionVolumeTestServer(t)
	secretDir := filepath.Join(filepath.Dir(configDir), "secrets")

	resp := post(t, ts.URL+"/api/v1/namespaces/default/secrets", projectionSecretBody("default", "fs-secret", map[string]interface{}{"token": "alice"}))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	mode := int32(0400)
	pod := projectionPodBody("default", "fs-pod", projectionSecretSource("fs-secret", &mode, nil))
	spec := pod["spec"].(map[string]interface{})
	spec["securityContext"] = map[string]interface{}{"fsGroup": os.Getgid()}
	resp = post(t, ts.URL+"/api/v1/namespaces/default/pods", pod)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	file := filepath.Join(secretDir, "default", "_vol", "fs-pod", "data", "token")
	check := func(wantContent string) {
		t.Helper()
		assertProjectionFile(t, file, wantContent)
		// 0400 OR 0440 = 0440, and the file's group is the pod's fsGroup.
		assertProjectionMode(t, file, 0440)
		info, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		st := info.Sys().(*syscall.Stat_t)
		if int(st.Gid) != os.Getgid() {
			t.Fatalf("%s gid = %d, want %d", file, st.Gid, os.Getgid())
		}
	}
	check("alice")

	resp = strategicPatch(t, ts.URL+"/api/v1/namespaces/default/secrets/fs-secret", map[string]interface{}{
		"stringData": map[string]interface{}{"token": "bob"},
	})
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	check("bob")
}
