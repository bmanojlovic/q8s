package server_test

import (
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

const projectedTestWorkloadBinDir = "/etc/q8s/workload-bin"

// newProjectedFeatureServer starts a server with the directories projected
// volumes, ConfigMap files and the workload credential mount need. CACert is
// left empty, so the plain HTTP test server runs without client certificate
// auth; the CA PEM content itself is covered by the root CA internal test.
func newProjectedFeatureServer(t *testing.T) (*httptest.Server, string, string, *store.Store) {
	t.Helper()
	certPEM, keyPEM := genTestCert(t)
	base := t.TempDir()
	configDir := filepath.Join(base, "configmaps")
	quadletDir := t.TempDir()
	workloadDir := filepath.Join(base, "workload")
	st := store.New()
	srv, err := server.New(server.Config{
		Store:          st,
		CertPEM:        certPEM,
		KeyPEM:         keyPEM,
		ConfigDir:      configDir,
		QuadletDir:     quadletDir,
		WorkloadDir:    workloadDir,
		WorkloadBinDir: projectedTestWorkloadBinDir,
		WorkloadKubeconfig: func(string) ([]byte, error) {
			return []byte("apiVersion: v1\nkind: Config\n"), nil
		},
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return ts, configDir, quadletDir, st
}

func projectedPodVolumeBody(ns, name string) map[string]interface{} {
	return podBody(ns, name, "busybox")
}

func setPodVolumes(body map[string]interface{}, volumes []interface{}, mounts []interface{}) {
	spec := body["spec"].(map[string]interface{})
	spec["volumes"] = volumes
	spec["containers"].([]interface{})[0].(map[string]interface{})["volumeMounts"] = mounts
}

func kubeAPIAccessVolume() map[string]interface{} {
	return map[string]interface{}{
		"name": "kube-api-access",
		"projected": map[string]interface{}{
			"defaultMode": 420,
			"sources": []interface{}{
				map[string]interface{}{
					"serviceAccountToken": map[string]interface{}{"path": "token"},
				},
				map[string]interface{}{
					"configMap": map[string]interface{}{
						"name": "kube-root-ca.crt",
						"items": []interface{}{
							map[string]interface{}{"key": "ca.crt", "path": "ca.crt"},
						},
					},
				},
				map[string]interface{}{
					"downwardAPI": map[string]interface{}{
						"items": []interface{}{
							map[string]interface{}{
								"path":     "namespace",
								"fieldRef": map[string]interface{}{"apiVersion": "v1", "fieldPath": "metadata.namespace"},
							},
						},
					},
				},
			},
		},
	}
}

func TestKubeAPIAccessProjectedVolumeRendersCredentials(t *testing.T) {
	ts, configDir, quadletDir, _ := newProjectedFeatureServer(t)

	body := projectedPodVolumeBody("default", "api-access")
	spec := body["spec"].(map[string]interface{})
	spec["serviceAccountName"] = "runner"
	spec["automountServiceAccountToken"] = false
	setPodVolumes(body,
		[]interface{}{kubeAPIAccessVolume()},
		[]interface{}{map[string]interface{}{"name": "kube-api-access", "mountPath": "/var/run/secrets/kubernetes.io/serviceaccount"}},
	)

	resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	unit, err := os.ReadFile(filepath.Join(quadletDir, "default_api-access.container"))
	if err != nil {
		t.Fatalf("read rendered unit: %v", err)
	}
	nsDir := filepath.Join(baseOf(configDir), "workload", "ns", "default")
	for _, want := range []string{
		"Volume=" + nsDir + ":/var/run/q8s/workload/ns/default:ro",
		"Volume=" + filepath.Join(baseOf(configDir), "workload", "sock") + ":/var/run/q8s/sock:ro",
		"Volume=" + projectedTestWorkloadBinDir + ":/var/run/q8s/bin:ro",
		"Environment=KUBECONFIG=/var/run/q8s/workload/ns/default/kubeconfig",
	} {
		if !strings.Contains(string(unit), want) {
			t.Fatalf("rendered unit is missing %q:\n%s", want, unit)
		}
	}

	dir := filepath.Join(configDir, "default", "_vol", "api-access", "kube-api-access")
	assertProjectionFile(t, filepath.Join(dir, "ca.crt"), "")
	assertProjectionFile(t, filepath.Join(dir, "namespace"), "default")
	if _, err := os.Stat(filepath.Join(dir, "token")); !os.IsNotExist(err) {
		t.Fatalf("projected volume contains a token file: %v", err)
	}
}

func TestAutomountFalseWithoutTokenSourceGetsNoCredentials(t *testing.T) {
	ts, _, quadletDir, _ := newProjectedFeatureServer(t)

	body := projectedPodVolumeBody("default", "no-creds")
	spec := body["spec"].(map[string]interface{})
	spec["serviceAccountName"] = "runner"
	spec["automountServiceAccountToken"] = false
	setPodVolumes(body,
		[]interface{}{map[string]interface{}{"name": "scratch", "emptyDir": map[string]interface{}{}}},
		[]interface{}{map[string]interface{}{"name": "scratch", "mountPath": "/scratch"}},
	)

	resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	unit, err := os.ReadFile(filepath.Join(quadletDir, "default_no-creds.container"))
	if err != nil {
		t.Fatalf("read rendered unit: %v", err)
	}
	if strings.Contains(string(unit), "/var/run/q8s/workload") || strings.Contains(string(unit), "KUBECONFIG=") {
		t.Fatalf("pod without a token source got credentials:\n%s", unit)
	}
}

func downwardAPIVolumeBody(ns, name string, items []interface{}) map[string]interface{} {
	body := projectedPodVolumeBody(ns, name)
	body["metadata"].(map[string]interface{})["labels"] = map[string]interface{}{
		"app":              "demo",
		"example.com/tier": "backend",
	}
	body["metadata"].(map[string]interface{})["annotations"] = map[string]interface{}{
		"example.com/build": "42",
	}
	setPodVolumes(body,
		[]interface{}{
			map[string]interface{}{
				"name":        "downward",
				"downwardAPI": map[string]interface{}{"items": items},
			},
		},
		[]interface{}{map[string]interface{}{"name": "downward", "mountPath": "/etc/podinfo"}},
	)
	return body
}

func downwardFieldItem(path, fieldPath string) map[string]interface{} {
	return map[string]interface{}{
		"path":     path,
		"fieldRef": map[string]interface{}{"apiVersion": "v1", "fieldPath": fieldPath},
	}
}

func TestDownwardAPIVolumeFiles(t *testing.T) {
	ts, configDir, _, _ := newProjectedFeatureServer(t)

	body := downwardAPIVolumeBody("default", "downward", []interface{}{
		downwardFieldItem("labels", "metadata.labels"),
		downwardFieldItem("tier", "metadata.labels['example.com/tier']"),
		downwardFieldItem("annotations", "metadata.annotations"),
		downwardFieldItem("uid", "metadata.uid"),
		map[string]interface{}{
			"path": "cpu",
			"resourceFieldRef": map[string]interface{}{
				"resource":      "limits.cpu",
				"divisor":       "1m",
				"containerName": "downward",
			},
		},
	})
	spec := body["spec"].(map[string]interface{})
	spec["containers"].([]interface{})[0].(map[string]interface{})["resources"] = map[string]interface{}{
		"limits": map[string]interface{}{"cpu": "500m"},
	}

	resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", body)
	assertStatus(t, resp, http.StatusCreated)
	created := decodeBody(t, resp)
	uid, _ := created["metadata"].(map[string]interface{})["uid"].(string)

	dir := filepath.Join(configDir, "default", "_vol", "downward", "downward")
	assertProjectionFile(t, filepath.Join(dir, "labels"), "app=\"demo\"\nexample.com/tier=\"backend\"")
	assertProjectionFile(t, filepath.Join(dir, "tier"), "backend")
	assertProjectionFile(t, filepath.Join(dir, "annotations"), "example.com/build=\"42\"")
	assertProjectionFile(t, filepath.Join(dir, "uid"), uid)
	assertProjectionFile(t, filepath.Join(dir, "cpu"), "500")
}

func TestDownwardAPIVolumeRejectsPodStatusField(t *testing.T) {
	ts, _, _, _ := newProjectedFeatureServer(t)

	body := downwardAPIVolumeBody("default", "downward-ip", []interface{}{
		downwardFieldItem("ip", "status.podIP"),
	})
	resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", body)
	assertStatus(t, resp, http.StatusUnprocessableEntity)
	msg := responseMessage(t, resp)
	for _, want := range []string{"status.podIP", "Unsupported value", "supported values"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("message = %q, want it to contain %q", msg, want)
		}
	}
}

func TestDownwardAPILabelPatchRewritesFileWithoutUnitChange(t *testing.T) {
	ts, configDir, quadletDir, _ := newProjectedFeatureServer(t)

	body := downwardAPIVolumeBody("default", "downward-patch", []interface{}{
		downwardFieldItem("labels", "metadata.labels"),
	})
	resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	unitPath := filepath.Join(quadletDir, "default_downward-patch.container")
	before, err := os.ReadFile(unitPath)
	if err != nil {
		t.Fatalf("read unit: %v", err)
	}
	dir := filepath.Join(configDir, "default", "_vol", "downward-patch", "downward")
	assertProjectionFile(t, filepath.Join(dir, "labels"), "app=\"demo\"\nexample.com/tier=\"backend\"")

	// app.kubernetes.io/managed-by is deliberately not copied onto the
	// container, so changing it must not change the rendered unit while the
	// downwardAPI labels file is rewritten.
	resp = do(t, http.MethodPatch, ts.URL+"/api/v1/namespaces/default/pods/downward-patch", map[string]interface{}{
		"metadata": map[string]interface{}{
			"labels": map[string]interface{}{"app.kubernetes.io/managed-by": "helm"},
		},
	})
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	assertProjectionFile(t, filepath.Join(dir, "labels"), "app=\"demo\"\napp.kubernetes.io/managed-by=\"helm\"\nexample.com/tier=\"backend\"")
	after, err := os.ReadFile(unitPath)
	if err != nil {
		t.Fatalf("read unit after patch: %v", err)
	}
	if string(before) != string(after) {
		t.Fatalf("label patch changed the rendered unit:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

func TestProjectedSecretConfigMapMergeModesAndSecretDir(t *testing.T) {
	ts, configDir, _, _ := newProjectedFeatureServer(t)

	resp := post(t, ts.URL+"/api/v1/namespaces/default/configmaps", projectionConfigMapBody("default", "cfg", map[string]interface{}{
		"host":   "example.com",
		"shared": "configmap",
	}))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()
	resp = post(t, ts.URL+"/api/v1/namespaces/default/secrets", projectionSecretBody("default", "creds", map[string]interface{}{
		"user":   "alice",
		"shared": "secret",
	}))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	body := projectedPodVolumeBody("default", "merged")
	setPodVolumes(body,
		[]interface{}{
			map[string]interface{}{
				"name": "bundle",
				"projected": map[string]interface{}{
					"defaultMode": 288, // 0440
					"sources": []interface{}{
						map[string]interface{}{
							"configMap": map[string]interface{}{
								"name": "cfg",
								"items": []interface{}{
									map[string]interface{}{"key": "host", "path": "nested/host.txt", "mode": 256}, // 0400
									map[string]interface{}{"key": "shared", "path": "shared"},
								},
							},
						},
						map[string]interface{}{
							"secret": map[string]interface{}{
								"name": "creds",
								"items": []interface{}{
									map[string]interface{}{"key": "user", "path": "user", "mode": 384}, // 0600
									map[string]interface{}{"key": "shared", "path": "shared"},
								},
							},
						},
					},
				},
			},
		},
		[]interface{}{map[string]interface{}{"name": "bundle", "mountPath": "/etc/bundle"}},
	)

	resp = post(t, ts.URL+"/api/v1/namespaces/default/pods", body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	secretDir := filepath.Join(filepath.Dir(configDir), "secrets")
	dir := filepath.Join(secretDir, "default", "_vol", "merged", "bundle")
	assertProjectionMode(t, secretDir, 0700)
	assertProjectionMode(t, filepath.Join(secretDir, "default"), 0700)
	assertProjectionMode(t, dir, 0755)
	assertProjectionFile(t, filepath.Join(dir, "nested", "host.txt"), "example.com")
	assertProjectionMode(t, filepath.Join(dir, "nested", "host.txt"), 0400)
	assertProjectionFile(t, filepath.Join(dir, "user"), "alice")
	assertProjectionMode(t, filepath.Join(dir, "user"), 0600)
	// The Secret source comes later, so it wins on the shared path, and the
	// item without a mode takes the volume defaultMode.
	assertProjectionFile(t, filepath.Join(dir, "shared"), "secret")
	assertProjectionMode(t, filepath.Join(dir, "shared"), 0440)
}

func TestKubeRootCAConfigMapIsVirtual(t *testing.T) {
	ts, configDir, _, st := newProjectedFeatureServer(t)

	resp := get(t, ts.URL+"/api/v1/namespaces/other/configmaps/kube-root-ca.crt")
	assertStatus(t, resp, http.StatusOK)
	cm := decodeBody(t, resp)
	if cm["kind"] != "ConfigMap" {
		t.Fatalf("kind = %v", cm["kind"])
	}
	meta := cm["metadata"].(map[string]interface{})
	if meta["name"] != "kube-root-ca.crt" || meta["namespace"] != "other" || meta["uid"] == "" {
		t.Fatalf("metadata = %v", meta)
	}
	data := cm["data"].(map[string]interface{})
	if _, ok := data["ca.crt"]; !ok {
		t.Fatalf("data = %v, want a ca.crt key", data)
	}

	resp = post(t, ts.URL+"/api/v1/namespaces/other/configmaps", projectionConfigMapBody("other", "real", map[string]interface{}{"a": "b"}))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	resp = get(t, ts.URL+"/api/v1/namespaces/other/configmaps")
	assertStatus(t, resp, http.StatusOK)
	list := decodeBody(t, resp)
	items, _ := list["items"].([]interface{})
	found := false
	for _, item := range items {
		m := item.(map[string]interface{})["metadata"].(map[string]interface{})
		if m["name"] == "kube-root-ca.crt" {
			found = true
		}
	}
	if !found {
		t.Fatalf("namespaced list is missing kube-root-ca.crt: %v", list)
	}

	resp = get(t, ts.URL+"/api/v1/configmaps")
	assertStatus(t, resp, http.StatusOK)
	clusterList := decodeBody(t, resp)
	found = false
	for _, item := range clusterList["items"].([]interface{}) {
		m := item.(map[string]interface{})["metadata"].(map[string]interface{})
		if m["name"] == "kube-root-ca.crt" && m["namespace"] == "other" {
			found = true
		}
	}
	if !found {
		t.Fatalf("cluster list is missing other/kube-root-ca.crt: %v", clusterList)
	}

	body := projectionConfigMapBody("default", "kube-root-ca.crt", map[string]interface{}{"ca.crt": "x"})
	for _, tc := range []struct {
		method string
		url    string
		body   interface{}
	}{
		{http.MethodPost, "/api/v1/namespaces/default/configmaps", body},
		{http.MethodPut, "/api/v1/namespaces/default/configmaps/kube-root-ca.crt", body},
		{http.MethodPatch, "/api/v1/namespaces/default/configmaps/kube-root-ca.crt", map[string]interface{}{"data": map[string]interface{}{"ca.crt": "x"}}},
		{http.MethodDelete, "/api/v1/namespaces/default/configmaps/kube-root-ca.crt", nil},
	} {
		resp = do(t, tc.method, ts.URL+tc.url, tc.body)
		assertStatus(t, resp, http.StatusUnprocessableEntity)
		if msg := responseMessage(t, resp); !strings.Contains(msg, "kube-root-ca.crt is managed by q8s") {
			t.Fatalf("%s message = %q", tc.method, msg)
		}
	}

	for _, cm := range st.AllConfigMaps() {
		if cm.Name == "kube-root-ca.crt" {
			t.Fatalf("store contains the virtual kube-root-ca.crt ConfigMap: %+v", cm)
		}
	}
	if _, err := os.Stat(filepath.Join(configDir, "default", "kube-root-ca.crt")); err == nil {
		t.Fatal("reading the virtual ConfigMap wrote it to the ConfigMap directory")
	}
}

func TestProjectedVolumeRejectsUnsupportedSources(t *testing.T) {
	ts, _, _, _ := newProjectedFeatureServer(t)

	for _, source := range []map[string]interface{}{
		{"clusterTrustBundle": map[string]interface{}{"path": "ca.crt", "name": "bundle"}},
		{"podCertificate": map[string]interface{}{"path": "key.pem", "signerName": "example.com/signer"}},
	} {
		body := projectedPodVolumeBody("default", "unsupported")
		setPodVolumes(body,
			[]interface{}{
				map[string]interface{}{
					"name": "bad",
					"projected": map[string]interface{}{
						"sources": []interface{}{source},
					},
				},
			},
			[]interface{}{map[string]interface{}{"name": "bad", "mountPath": "/etc/bad"}},
		)
		resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", body)
		assertStatus(t, resp, http.StatusUnprocessableEntity)
		if msg := responseMessage(t, resp); !strings.Contains(msg, "not supported by q8s") {
			t.Fatalf("message = %q", msg)
		}
	}
}

// baseOf returns the parent directory of a ConfigMap directory, which is where
// the workload directory lives.
func baseOf(configDir string) string {
	return filepath.Dir(configDir)
}

func TestKubeRootCAConfigMapMountsAsPlainVolume(t *testing.T) {
	ts, configDir, _, _ := newProjectedFeatureServer(t)

	body := projectedPodVolumeBody("default", "root-ca-mount")
	setPodVolumes(body,
		[]interface{}{
			map[string]interface{}{
				"name":      "ca",
				"configMap": map[string]interface{}{"name": "kube-root-ca.crt"},
			},
		},
		[]interface{}{map[string]interface{}{"name": "ca", "mountPath": "/etc/ssl/certs"}},
	)
	resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	assertProjectionFile(t, filepath.Join(configDir, "default", "kube-root-ca.crt", "ca.crt"), "")
}

func TestKubeRootCAConfigMapWatchHasNoEventWithoutCAChange(t *testing.T) {
	ts, _, _, _ := newProjectedFeatureServer(t)

	events := startWatch(t, ts.URL+"/api/v1/namespaces/default/configmaps?watch=true&resourceVersion=0", "")
	initial := nextWatchEvent(t, events)
	if initial.Type != "ADDED" {
		t.Fatalf("initial event = %q, want ADDED", initial.Type)
	}
	meta := initial.Object["metadata"].(map[string]interface{})
	if meta["name"] != "kube-root-ca.crt" {
		t.Fatalf("initial event object = %v, want kube-root-ca.crt", meta)
	}

	resp := post(t, ts.URL+"/api/v1/namespaces/default/configmaps", projectionConfigMapBody("default", "watched", map[string]interface{}{"a": "b"}))
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	ev := nextWatchEvent(t, events)
	if ev.Type != "ADDED" {
		t.Fatalf("event after create = %q, want ADDED", ev.Type)
	}
	if meta := ev.Object["metadata"].(map[string]interface{}); meta["name"] != "watched" {
		t.Fatalf("event object = %v, want watched", meta)
	}
	noopAssertNoWatchEvent(t, events)
}

func TestDeploymentTemplateLabelChangeRewritesDownwardFile(t *testing.T) {
	ts, configDir, _, _ := newProjectedFeatureServer(t)

	body := deployBody("default", "dep-down", "busybox")
	templateSpec := body["spec"].(map[string]interface{})["template"].(map[string]interface{})["spec"].(map[string]interface{})
	templateSpec["volumes"] = []interface{}{
		map[string]interface{}{
			"name": "downward",
			"downwardAPI": map[string]interface{}{"items": []interface{}{
				downwardFieldItem("labels", "metadata.labels"),
			}},
		},
	}
	templateSpec["containers"].([]interface{})[0].(map[string]interface{})["volumeMounts"] = []interface{}{
		map[string]interface{}{"name": "downward", "mountPath": "/etc/podinfo"},
	}
	resp := post(t, ts.URL+"/apis/apps/v1/namespaces/default/deployments", body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	instance := quadlet.DeploymentInstanceName("dep-down", 0)
	dir := filepath.Join(configDir, "default", "_vol", instance, "downward")
	assertProjectionFile(t, filepath.Join(dir, "labels"), "app=\"dep-down\"")

	resp = do(t, http.MethodPatch, ts.URL+"/apis/apps/v1/namespaces/default/deployments/dep-down", map[string]interface{}{
		"spec": map[string]interface{}{
			"template": map[string]interface{}{
				"metadata": map[string]interface{}{"labels": map[string]interface{}{"tier": "edge"}},
			},
		},
	})
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	assertProjectionFile(t, filepath.Join(dir, "labels"), "app=\"dep-down\"\ntier=\"edge\"")
}

// A user label change on a running pod still rewrites the mounted
// downwardAPI labels file, and now also keeps the new label in the quadlet
// file without restarting the unit (tic-2a91).
func TestDownwardAPILabelPatchUpdatesUnitAndFile(t *testing.T) {
	ts, configDir, quadletDir, _ := newProjectedFeatureServer(t)

	body := downwardAPIVolumeBody("default", "downward-label", []interface{}{
		downwardFieldItem("labels", "metadata.labels"),
	})
	resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", body)
	assertStatus(t, resp, http.StatusCreated)
	resp.Body.Close()

	dir := filepath.Join(configDir, "default", "_vol", "downward-label", "downward")
	assertProjectionFile(t, filepath.Join(dir, "labels"), "app=\"demo\"\nexample.com/tier=\"backend\"")

	resp = do(t, http.MethodPatch, ts.URL+"/api/v1/namespaces/default/pods/downward-label", map[string]interface{}{
		"metadata": map[string]interface{}{
			"labels": map[string]interface{}{"example.com/tier": "frontend"},
		},
	})
	assertStatus(t, resp, http.StatusOK)
	resp.Body.Close()

	assertProjectionFile(t, filepath.Join(dir, "labels"), "app=\"demo\"\nexample.com/tier=\"frontend\"")
	unit, err := os.ReadFile(filepath.Join(quadletDir, "default_downward-label.container"))
	if err != nil {
		t.Fatalf("read unit: %v", err)
	}
	if !strings.Contains(string(unit), "Label=example.com/tier=frontend") {
		t.Fatalf("label patch did not rewrite the unit:\n%s", unit)
	}
}
