package server_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func defaultsList(t *testing.T, m map[string]interface{}, keys ...string) []interface{} {
	t.Helper()
	cur := m
	for i, k := range keys {
		if i == len(keys)-1 {
			list, _ := cur[k].([]interface{})
			return list
		}
		cur = nested(cur, k)
	}
	return nil
}

func defaultsMap(t *testing.T, m map[string]interface{}, keys ...string) map[string]interface{} {
	t.Helper()
	return nested(m, keys...)
}

func defaultsJSONPatch(t *testing.T, url string, ops []map[string]interface{}) *http.Response {
	t.Helper()
	body, err := json.Marshal(ops)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPatch, url, strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json-patch+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PATCH %s: %v", url, err)
	}
	return resp
}

func defaultsAssert(t *testing.T, m map[string]interface{}, key string, want interface{}) {
	t.Helper()
	if got := m[key]; got != want {
		t.Fatalf("%s = %#v, want %#v in %#v", key, got, want, m)
	}
}

func assertContainerDefaults(t *testing.T, c map[string]interface{}, pull string) {
	t.Helper()
	defaultsAssert(t, c, "terminationMessagePath", "/dev/termination-log")
	defaultsAssert(t, c, "terminationMessagePolicy", "File")
	if pull == "" {
		// q8s does not default imagePullPolicy: Kubernetes' Always for a
		// latest image would change the rendered Pull= line and restart pods.
		if v, ok := c["imagePullPolicy"]; ok {
			t.Fatalf("imagePullPolicy = %#v, want unset", v)
		}
	} else {
		defaultsAssert(t, c, "imagePullPolicy", pull)
	}
	for _, p := range defaultsList(t, c, "ports") {
		port, _ := p.(map[string]interface{})
		defaultsAssert(t, port, "protocol", "TCP")
	}
}

func assertPodSpecDefaults(t *testing.T, spec map[string]interface{}, restart string) {
	t.Helper()
	defaultsAssert(t, spec, "dnsPolicy", "ClusterFirst")
	if restart != "" {
		defaultsAssert(t, spec, "restartPolicy", restart)
	}
	defaultsAssert(t, spec, "terminationGracePeriodSeconds", float64(30))
	defaultsAssert(t, spec, "schedulerName", "default-scheduler")
	defaultsAssert(t, spec, "enableServiceLinks", true)
	if sc, ok := spec["securityContext"].(map[string]interface{}); !ok || len(sc) != 0 {
		t.Fatalf("securityContext = %#v, want {}", spec["securityContext"])
	}
}

func TestPodDefaultsOnCreatePatchAndApply(t *testing.T) {
	ts, _ := newTestServer(t)
	collection := ts.URL + "/api/v1/namespaces/default/pods"

	body := podBody("default", "defaulted", "demo-app")
	spec := defaultsMap(t, body, "spec")
	spec["containers"] = []interface{}{map[string]interface{}{
		"name":  "defaulted",
		"image": "demo-app",
		"env":   []interface{}{map[string]interface{}{"name": "MODE", "value": "test"}},
		"ports": []interface{}{map[string]interface{}{"name": "http", "containerPort": float64(8080)}},
	}}
	spec["initContainers"] = []interface{}{map[string]interface{}{"name": "prepare", "image": "busybox:1.36"}}

	resp := post(t, collection, body)
	assertStatus(t, resp, http.StatusCreated)
	created := decodeBody(t, resp)
	createdSpec := defaultsMap(t, created, "spec")
	assertPodSpecDefaults(t, createdSpec, "Always")
	assertContainerDefaults(t, defaultsList(t, createdSpec, "containers")[0].(map[string]interface{}), "")
	assertContainerDefaults(t, defaultsList(t, createdSpec, "initContainers")[0].(map[string]interface{}), "")

	objectURL := collection + "/defaulted"
	got := decodeBody(t, get(t, objectURL))
	assertPodSpecDefaults(t, defaultsMap(t, got, "spec"), "Always")

	// A patch that drops a defaulted member gets it back before storage.
	resp = defaultsJSONPatch(t, objectURL, []map[string]interface{}{
		{"op": "remove", "path": "/spec/containers/0/terminationMessagePath"},
	})
	assertStatus(t, resp, http.StatusOK)
	patched := decodeBody(t, resp)
	assertContainerDefaults(t, defaultsList(t, defaultsMap(t, patched, "spec"), "containers")[0].(map[string]interface{}), "")

	applyBody := `apiVersion: v1
kind: Pod
metadata:
  name: applied
  namespace: default
spec:
  containers:
  - name: applied
    image: demo-app:latest
`
	resp = applyPatch(t, ts.URL+"/api/v1/namespaces/default/pods/applied", applyBody)
	assertStatus(t, resp, http.StatusCreated)
	applied := decodeBody(t, resp)
	appliedSpec := defaultsMap(t, applied, "spec")
	assertPodSpecDefaults(t, appliedSpec, "Always")
	assertContainerDefaults(t, defaultsList(t, appliedSpec, "containers")[0].(map[string]interface{}), "")
}

func TestPodDefaultsDoNotOverwriteExplicitValues(t *testing.T) {
	ts, _ := newTestServer(t)
	body := podBody("default", "explicit", "demo-app:1")
	spec := defaultsMap(t, body, "spec")
	spec["restartPolicy"] = "Never"
	spec["dnsPolicy"] = "Default"
	spec["terminationGracePeriodSeconds"] = float64(5)
	spec["schedulerName"] = "custom-scheduler"
	spec["enableServiceLinks"] = false
	spec["securityContext"] = map[string]interface{}{"runAsUser": float64(1000)}
	spec["containers"] = []interface{}{map[string]interface{}{
		"name":                     "explicit",
		"image":                    "demo-app:1",
		"imagePullPolicy":          "Never",
		"terminationMessagePath":   "/tmp/terminated",
		"terminationMessagePolicy": "FallbackToLogsOnError",
		"ports":                    []interface{}{map[string]interface{}{"containerPort": float64(8080), "protocol": "UDP"}},
	}}
	resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", body)
	assertStatus(t, resp, http.StatusCreated)
	created := decodeBody(t, resp)
	got := defaultsMap(t, created, "spec")
	defaultsAssert(t, got, "restartPolicy", "Never")
	defaultsAssert(t, got, "dnsPolicy", "Default")
	defaultsAssert(t, got, "terminationGracePeriodSeconds", float64(5))
	defaultsAssert(t, got, "schedulerName", "custom-scheduler")
	defaultsAssert(t, got, "enableServiceLinks", false)
	if sc := defaultsMap(t, got, "securityContext"); sc["runAsUser"] != float64(1000) {
		t.Fatalf("securityContext = %#v", sc)
	}
	c := defaultsList(t, got, "containers")[0].(map[string]interface{})
	defaultsAssert(t, c, "imagePullPolicy", "Never")
	defaultsAssert(t, c, "terminationMessagePath", "/tmp/terminated")
	defaultsAssert(t, c, "terminationMessagePolicy", "FallbackToLogsOnError")
	ports := defaultsList(t, c, "ports")
	if ports[0].(map[string]interface{})["protocol"] != "UDP" {
		t.Fatalf("explicit port protocol was overwritten: %#v", ports[0])
	}
}

func assertDeploymentDefaults(t *testing.T, dep map[string]interface{}) {
	t.Helper()
	spec := defaultsMap(t, dep, "spec")
	defaultsAssert(t, spec, "replicas", float64(1))
	defaultsAssert(t, spec, "revisionHistoryLimit", float64(10))
	defaultsAssert(t, spec, "progressDeadlineSeconds", float64(600))
	strategy := defaultsMap(t, spec, "strategy")
	defaultsAssert(t, strategy, "type", "RollingUpdate")
	rolling := defaultsMap(t, strategy, "rollingUpdate")
	defaultsAssert(t, rolling, "maxUnavailable", "25%")
	defaultsAssert(t, rolling, "maxSurge", "25%")
	assertPodSpecDefaults(t, defaultsMap(t, spec, "template", "spec"), "Always")
}

func TestDeploymentDefaultsOnCreatePutPatchAndApply(t *testing.T) {
	ts, _ := newTestServer(t)
	collection := ts.URL + "/apis/apps/v1/namespaces/default/deployments"
	body := deployBody("default", "defaulted-dep", "demo-app")
	resp := post(t, collection, body)
	assertStatus(t, resp, http.StatusCreated)
	created := decodeBody(t, resp)
	assertDeploymentDefaults(t, created)
	assertContainerDefaults(t, defaultsList(t, defaultsMap(t, created, "spec", "template", "spec"), "containers")[0].(map[string]interface{}), "")

	// Terraform's provider sends this exact replace after reading the object.
	objectURL := collection + "/defaulted-dep"
	resp = defaultsJSONPatch(t, objectURL, []map[string]interface{}{
		{"op": "replace", "path": "/spec/template/spec/dnsPolicy", "value": "Default"},
	})
	assertStatus(t, resp, http.StatusOK)
	patched := decodeBody(t, resp)
	defaultsAssert(t, defaultsMap(t, patched, "spec", "template", "spec"), "dnsPolicy", "Default")
	defaultsAssert(t, defaultsMap(t, patched, "spec"), "replicas", float64(1))

	// A PUT of the user's original body restores every default.
	resp = do(t, http.MethodPut, objectURL, body)
	assertStatus(t, resp, http.StatusOK)
	updated := decodeBody(t, resp)
	assertDeploymentDefaults(t, updated)
	defaultsAssert(t, defaultsMap(t, updated, "spec", "template", "spec"), "dnsPolicy", "ClusterFirst")

	applyBody := `apiVersion: apps/v1
kind: Deployment
metadata:
  name: applied-dep
  namespace: default
spec:
  selector:
    matchLabels:
      app: applied-dep
  template:
    metadata:
      labels:
        app: applied-dep
    spec:
      containers:
      - name: app
        image: demo-app:latest
`
	resp = applyPatch(t, collection+"/applied-dep", applyBody)
	assertStatus(t, resp, http.StatusCreated)
	assertDeploymentDefaults(t, decodeBody(t, resp))
}

func assertServiceDefaults(t *testing.T, svc map[string]interface{}, serviceType ...string) {
	t.Helper()
	spec := defaultsMap(t, svc, "spec")
	defaultsAssert(t, spec, "sessionAffinity", "None")
	wantType := "ClusterIP"
	if len(serviceType) > 0 {
		wantType = serviceType[0]
	}
	defaultsAssert(t, spec, "type", wantType)
	defaultsAssert(t, spec, "internalTrafficPolicy", "Cluster")
	defaultsAssert(t, spec, "ipFamilyPolicy", "SingleStack")
	families := defaultsList(t, spec, "ipFamilies")
	if len(families) != 1 || families[0] != "IPv4" {
		t.Fatalf("ipFamilies = %#v", families)
	}
	ports := defaultsList(t, spec, "ports")
	port := ports[0].(map[string]interface{})
	defaultsAssert(t, port, "protocol", "TCP")
	if port["targetPort"] != port["port"] {
		t.Fatalf("targetPort = %#v, want port %#v", port["targetPort"], port["port"])
	}
}

func TestServiceDefaultsOnCreatePutPatchAndApply(t *testing.T) {
	ts, _ := newTestServer(t)
	collection := ts.URL + "/api/v1/namespaces/default/services"
	body := map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Service",
		"metadata":   map[string]interface{}{"name": "defaulted-svc", "namespace": "default"},
		"spec": map[string]interface{}{
			"selector": map[string]interface{}{"app": "demo"},
			"ports":    []interface{}{map[string]interface{}{"name": "http", "port": float64(8080)}},
		},
	}
	resp := post(t, collection, body)
	assertStatus(t, resp, http.StatusCreated)
	created := decodeBody(t, resp)
	assertServiceDefaults(t, created)

	objectURL := collection + "/defaulted-svc"
	// The Terraform failure was this replace: the member has to exist.
	resp = defaultsJSONPatch(t, objectURL, []map[string]interface{}{
		{"op": "replace", "path": "/spec/sessionAffinity", "value": "ClientIP"},
	})
	assertStatus(t, resp, http.StatusOK)
	patched := decodeBody(t, resp)
	defaultsAssert(t, defaultsMap(t, patched, "spec"), "sessionAffinity", "ClientIP")

	resp = do(t, http.MethodPut, objectURL, body)
	assertStatus(t, resp, http.StatusOK)
	assertServiceDefaults(t, decodeBody(t, resp))

	applyBody := `apiVersion: v1
kind: Service
metadata:
  name: applied-svc
  namespace: default
spec:
  selector:
    app: applied
  ports:
  - name: http
    port: 8080
`
	resp = applyPatch(t, collection+"/applied-svc", applyBody)
	assertStatus(t, resp, http.StatusCreated)
	assertServiceDefaults(t, decodeBody(t, resp))

	nodePort := map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Service",
		"metadata":   map[string]interface{}{"name": "defaulted-nodeport", "namespace": "default"},
		"spec": map[string]interface{}{
			"type":  "NodePort",
			"ports": []interface{}{map[string]interface{}{"name": "http", "port": float64(8081), "nodePort": float64(30081)}},
		},
	}
	resp = post(t, collection, nodePort)
	assertStatus(t, resp, http.StatusCreated)
	nodePortCreated := decodeBody(t, resp)
	assertServiceDefaults(t, nodePortCreated, "NodePort")
	defaultsAssert(t, defaultsMap(t, nodePortCreated, "spec"), "externalTrafficPolicy", "Cluster")
}

func assertJobDefaults(t *testing.T, job map[string]interface{}) {
	t.Helper()
	spec := defaultsMap(t, job, "spec")
	defaultsAssert(t, spec, "backoffLimit", float64(6))
	defaultsAssert(t, spec, "completions", float64(1))
	defaultsAssert(t, spec, "parallelism", float64(1))
	defaultsAssert(t, spec, "completionMode", "NonIndexed")
	defaultsAssert(t, spec, "suspend", false)
	if _, ok := spec["manualSelector"]; ok {
		t.Fatalf("manualSelector was defaulted: %#v", spec["manualSelector"])
	}
	assertPodSpecDefaults(t, defaultsMap(t, spec, "template", "spec"), "")
}

func TestJobDefaultsOnCreatePutPatchAndApply(t *testing.T) {
	ts, _ := newTestServer(t)
	collection := ts.URL + "/apis/batch/v1/namespaces/default/jobs"
	body := jobBody("default", "defaulted-job")
	resp := post(t, collection, body)
	assertStatus(t, resp, http.StatusCreated)
	created := decodeBody(t, resp)
	assertJobDefaults(t, created)
	createdSpec := defaultsMap(t, created, "spec", "template", "spec")
	defaultsAssert(t, createdSpec, "restartPolicy", "Never")
	assertContainerDefaults(t, defaultsList(t, createdSpec, "containers")[0].(map[string]interface{}), "")

	objectURL := collection + "/defaulted-job"
	resp = do(t, http.MethodPut, objectURL, body)
	assertStatus(t, resp, http.StatusOK)
	updated := decodeBody(t, resp)
	assertJobDefaults(t, updated)
	defaultsAssert(t, defaultsMap(t, updated, "spec", "template", "spec"), "restartPolicy", "Never")

	resp = do(t, http.MethodPatch, objectURL, map[string]interface{}{
		"metadata": map[string]interface{}{"labels": map[string]interface{}{"patched": "yes"}},
	})
	assertStatus(t, resp, http.StatusOK)
	patched := decodeBody(t, resp)
	assertJobDefaults(t, patched)
	if defaultsMap(t, patched, "metadata")["labels"].(map[string]interface{})["patched"] != "yes" {
		t.Fatalf("patch label was not stored: %#v", patched["metadata"])
	}

	applyBody := `apiVersion: batch/v1
kind: Job
metadata:
  name: applied-job
  namespace: default
spec:
  template:
    spec:
      restartPolicy: Never
      containers:
      - name: task
        image: demo-app:latest
`
	resp = applyPatch(t, collection+"/applied-job", applyBody)
	assertStatus(t, resp, http.StatusCreated)
	applied := decodeBody(t, resp)
	assertJobDefaults(t, applied)
	assertContainerDefaults(t, defaultsList(t, defaultsMap(t, applied, "spec", "template", "spec"), "containers")[0].(map[string]interface{}), "")
}

func TestCronJobDefaultsOnCreatePutPatchAndApply(t *testing.T) {
	ts, _ := newTestServer(t)
	collection := ts.URL + "/apis/batch/v1/namespaces/default/cronjobs"
	body := cronJobBody("default", "defaulted-cron", "0 * * * *")
	resp := post(t, collection, body)
	assertStatus(t, resp, http.StatusCreated)
	assertCronJobDefaults(t, decodeBody(t, resp))

	objectURL := collection + "/defaulted-cron"
	resp = do(t, http.MethodPut, objectURL, body)
	assertStatus(t, resp, http.StatusOK)
	assertCronJobDefaults(t, decodeBody(t, resp))

	resp = do(t, http.MethodPatch, objectURL, map[string]interface{}{
		"metadata": map[string]interface{}{"labels": map[string]interface{}{"patched": "yes"}},
	})
	assertStatus(t, resp, http.StatusOK)
	assertCronJobDefaults(t, decodeBody(t, resp))

	applyBody := `apiVersion: batch/v1
kind: CronJob
metadata:
  name: applied-cron
  namespace: default
spec:
  schedule: "*/5 * * * *"
  jobTemplate:
    spec:
      template:
        spec:
          restartPolicy: Never
          containers:
          - name: task
            image: demo-app:1
`
	resp = applyPatch(t, collection+"/applied-cron", applyBody)
	assertStatus(t, resp, http.StatusCreated)
	assertCronJobDefaults(t, decodeBody(t, resp))
}

func assertCronJobDefaults(t *testing.T, cj map[string]interface{}) {
	t.Helper()
	spec := defaultsMap(t, cj, "spec")
	defaultsAssert(t, spec, "concurrencyPolicy", "Allow")
	defaultsAssert(t, spec, "suspend", false)
	defaultsAssert(t, spec, "successfulJobsHistoryLimit", float64(3))
	defaultsAssert(t, spec, "failedJobsHistoryLimit", float64(1))
	assertPodSpecDefaults(t, defaultsMap(t, spec, "jobTemplate", "spec", "template", "spec"), "")
}

func TestDaemonSetGetsPodDefaultsButNoDeploymentDefaults(t *testing.T) {
	ts, _ := newTestServer(t)
	body := daemonSetBody("default", "defaulted-ds", "demo-app", nil)
	resp := post(t, daemonSetURL(ts, "default", ""), body)
	assertStatus(t, resp, http.StatusCreated)
	created := decodeBody(t, resp)
	spec := defaultsMap(t, created, "spec")
	assertPodSpecDefaults(t, defaultsMap(t, spec, "template", "spec"), "Always")
	assertContainerDefaults(t, defaultsList(t, defaultsMap(t, spec, "template", "spec"), "containers")[0].(map[string]interface{}), "")
	for _, field := range []string{"replicas", "progressDeadlineSeconds", "strategy", "revisionHistoryLimit"} {
		if _, ok := spec[field]; ok {
			t.Fatalf("DaemonSet served Deployment-only field %s: %#v", field, spec[field])
		}
	}
}

func TestServiceAccountAutomountRoundTrip(t *testing.T) {
	ts, _ := newTestServer(t)
	collection := ts.URL + serviceAccountCollection("default")
	objectURL := ts.URL + serviceAccountURL("default", "automount")

	body := serviceAccountBody("default", "automount")
	body["automountServiceAccountToken"] = false
	resp := post(t, collection, body)
	assertStatus(t, resp, http.StatusCreated)
	created := decodeBody(t, resp)
	defaultsAssert(t, created, "automountServiceAccountToken", false)
	defaultsAssert(t, decodeBody(t, get(t, objectURL)), "automountServiceAccountToken", false)

	body = serviceAccountBody("default", "automount")
	body["automountServiceAccountToken"] = true
	resp = do(t, http.MethodPut, objectURL, body)
	assertStatus(t, resp, http.StatusOK)
	defaultsAssert(t, decodeBody(t, resp), "automountServiceAccountToken", true)

	resp = do(t, http.MethodPatch, objectURL, map[string]interface{}{"automountServiceAccountToken": false})
	assertStatus(t, resp, http.StatusOK)
	defaultsAssert(t, decodeBody(t, resp), "automountServiceAccountToken", false)
	defaultsAssert(t, decodeBody(t, get(t, objectURL)), "automountServiceAccountToken", false)
}
