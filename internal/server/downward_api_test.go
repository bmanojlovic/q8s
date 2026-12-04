package server_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

var downwardEnvFieldPaths = []string{
	"metadata.name",
	"metadata.namespace",
	"metadata.uid",
	"metadata.labels['example.com/app.kubernetes']",
	"metadata.annotations['example.com/build.version']",
	"spec.nodeName",
	"spec.serviceAccountName",
	"status.hostIP",
	"status.hostIPs",
	"status.podIP",
	"status.podIPs",
}

var downwardCronJobEnvFieldPaths = []string{
	"metadata.namespace",
	"metadata.labels['example.com/app.kubernetes']",
	"metadata.annotations['example.com/build.version']",
	"spec.nodeName",
	"spec.serviceAccountName",
	"status.hostIP",
	"status.hostIPs",
}

func downwardValueFrom(src map[string]interface{}) map[string]interface{} {
	return map[string]interface{}{"name": "DOWNWARD", "valueFrom": src}
}

func downwardFieldRef(fieldPath string) map[string]interface{} {
	return map[string]interface{}{
		"fieldRef": map[string]interface{}{"fieldPath": fieldPath},
	}
}

func downwardResourceRef(resourceName, divisor, containerName string) map[string]interface{} {
	ref := map[string]interface{}{"resource": resourceName}
	if divisor != "" {
		ref["divisor"] = divisor
	}
	if containerName != "" {
		ref["containerName"] = containerName
	}
	return map[string]interface{}{
		"resourceFieldRef": ref,
	}
}

func downwardPodEnvBody(name string, env []interface{}) map[string]interface{} {
	body := podBody("default", name, "busybox")
	body["spec"].(map[string]interface{})["containers"].([]interface{})[0].(map[string]interface{})["env"] = env
	return body
}

func downwardDeploymentEnvBody(name string, env []interface{}) map[string]interface{} {
	body := deployBody("default", name, "busybox")
	spec := body["spec"].(map[string]interface{})["template"].(map[string]interface{})["spec"].(map[string]interface{})
	spec["containers"].([]interface{})[0].(map[string]interface{})["env"] = env
	return body
}

func downwardJobEnvBody(name string, env []interface{}) map[string]interface{} {
	body := jobBody("default", name)
	spec := body["spec"].(map[string]interface{})["template"].(map[string]interface{})["spec"].(map[string]interface{})
	spec["containers"].([]interface{})[0].(map[string]interface{})["env"] = env
	return body
}

func downwardCronJobEnvBody(name string, env []interface{}) map[string]interface{} {
	body := cronJobBody("default", name, "0 * * * *")
	spec := body["spec"].(map[string]interface{})["jobTemplate"].(map[string]interface{})["spec"].(map[string]interface{})["template"].(map[string]interface{})["spec"].(map[string]interface{})
	spec["containers"].([]interface{})[0].(map[string]interface{})["env"] = env
	return body
}

func downwardPatchBody(kind, name string, env []interface{}) map[string]interface{} {
	containerName := name
	switch kind {
	case "job":
		containerName = "worker"
	case "cronjob":
		containerName = "task"
	}
	containers := []interface{}{
		map[string]interface{}{"name": containerName, "image": "busybox", "env": env},
	}
	switch kind {
	case "pod":
		return map[string]interface{}{"spec": map[string]interface{}{"containers": containers}}
	case "deployment", "job":
		return map[string]interface{}{"spec": map[string]interface{}{"template": map[string]interface{}{
			"spec": map[string]interface{}{"containers": containers},
		}}}
	default:
		return map[string]interface{}{"spec": map[string]interface{}{"jobTemplate": map[string]interface{}{
			"spec": map[string]interface{}{"template": map[string]interface{}{
				"spec": map[string]interface{}{"containers": containers},
			}},
		}}}
	}
}

func downwardPatch(t *testing.T, url, kind, name string, env []interface{}) *http.Response {
	t.Helper()
	raw, err := json.Marshal(downwardPatchBody(kind, name, env))
	if err != nil {
		t.Fatalf("marshal patch: %v", err)
	}
	return applyPatchWithType(t, url, string(raw), "application/merge-patch+json")
}

func downwardUpdate(t *testing.T, tsURL string, workload downwardWorkload, name string, env []interface{}) *http.Response {
	t.Helper()
	url := tsURL + workload.collection + "/" + name
	if workload.kind == "pod" || workload.kind == "job" {
		return downwardPatch(t, url, workload.kind, name, env)
	}
	return do(t, http.MethodPut, url, workload.body(name, env))
}

type downwardWorkload struct {
	kind       string
	collection string
	specPath   string
	body       func(string, []interface{}) map[string]interface{}
	paths      []string
}

func downwardWorkloads() []downwardWorkload {
	return []downwardWorkload{
		{"pod", "/api/v1/namespaces/default/pods", "spec", downwardPodEnvBody, downwardEnvFieldPaths},
		{"deployment", "/apis/apps/v1/namespaces/default/deployments", "spec.template.spec", downwardDeploymentEnvBody, downwardEnvFieldPaths},
		{"job", "/apis/batch/v1/namespaces/default/jobs", "spec.template.spec", downwardJobEnvBody, downwardEnvFieldPaths},
		{"cronjob", "/apis/batch/v1/namespaces/default/cronjobs", "spec.jobTemplate.spec.template.spec", downwardCronJobEnvBody, downwardCronJobEnvFieldPaths},
	}
}

func assertDownwardMessage(t *testing.T, resp *http.Response, want string) {
	t.Helper()
	if resp.StatusCode != http.StatusUnprocessableEntity {
		body := responseMessage(t, resp)
		t.Fatalf("expected 422, got %d: %s", resp.StatusCode, body)
	}
	msg := responseMessage(t, resp)
	if !strings.Contains(msg, want) {
		t.Fatalf("message = %q, want substring %q", msg, want)
	}
}

func TestDownwardAPIEnvFieldPathsAccepted(t *testing.T) {
	ts, _ := newTestServer(t)
	for _, workload := range downwardWorkloads() {
		for i, fieldPath := range workload.paths {
			name := fmt.Sprintf("%s-ok-%d", workload.kind, i)
			body := workload.body(name, []interface{}{downwardValueFrom(downwardFieldRef(fieldPath))})
			resp := post(t, ts.URL+workload.collection, body)
			if resp.StatusCode != http.StatusCreated {
				t.Fatalf("%s fieldPath %q: status %d: %s", workload.kind, fieldPath, resp.StatusCode, responseMessage(t, resp))
			}
			resp.Body.Close()

			if i != 0 {
				continue
			}
			// Pod has no PUT, and a Job pod template is immutable, so those
			// kinds exercise the patch path; the others a full update.
			resp = downwardUpdate(t, ts.URL, workload, name, []interface{}{downwardValueFrom(downwardFieldRef(fieldPath))})
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("%s update fieldPath %q: status %d: %s", workload.kind, fieldPath, resp.StatusCode, responseMessage(t, resp))
			}
			resp.Body.Close()
		}

		resp := post(t, ts.URL+workload.collection, workload.body(workload.kind+"-res", []interface{}{
			downwardValueFrom(downwardResourceRef("limits.cpu", "", "")),
			downwardValueFrom(downwardResourceRef("limits.memory", "1Mi", "")),
			downwardValueFrom(downwardResourceRef("limits.ephemeral-storage", "1Gi", "")),
			downwardValueFrom(downwardResourceRef("requests.cpu", "1m", "")),
			downwardValueFrom(downwardResourceRef("requests.memory", "", "")),
			downwardValueFrom(downwardResourceRef("requests.ephemeral-storage", "", "")),
		}))
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("%s resourceFieldRef: status %d: %s", workload.kind, resp.StatusCode, responseMessage(t, resp))
		}
		resp.Body.Close()
	}
}

func TestDownwardAPIEnvInvalidSourcesRejected(t *testing.T) {
	ts, _ := newTestServer(t)
	cases := []struct {
		name string
		env  []interface{}
		want string
	}{
		{
			name: "unsupported fieldPath",
			env:  []interface{}{downwardValueFrom(downwardFieldRef("status.phase"))},
			want: `.valueFrom.fieldRef.fieldPath: Unsupported value: "status.phase": supported values: "metadata.name", `,
		},
		{
			name: "bare labels",
			env:  []interface{}{downwardValueFrom(downwardFieldRef("metadata.labels"))},
			want: `.valueFrom.fieldRef.fieldPath: Unsupported value: "metadata.labels": supported values:`,
		},
		{
			name: "wrong apiVersion",
			env: []interface{}{downwardValueFrom(map[string]interface{}{
				"fieldRef": map[string]interface{}{"apiVersion": "v2", "fieldPath": "metadata.name"},
			})},
			want: `.valueFrom.fieldRef.apiVersion: Invalid value: "v2": not a valid version`,
		},
		{
			name: "unknown resource",
			env:  []interface{}{downwardValueFrom(downwardResourceRef("limits.gpu", "", ""))},
			want: `.valueFrom.resourceFieldRef.resource: Unsupported value: "limits.gpu": supported values: "limits.cpu", `,
		},
		{
			name: "unknown containerName",
			env:  []interface{}{downwardValueFrom(downwardResourceRef("requests.cpu", "", "nope"))},
			want: `.valueFrom.resourceFieldRef.containerName: Invalid value: "nope": must be the name of a container of the pod`,
		},
		{
			name: "two sources",
			env: []interface{}{downwardValueFrom(map[string]interface{}{
				"fieldRef":     map[string]interface{}{"fieldPath": "metadata.name"},
				"secretKeyRef": map[string]interface{}{"name": "demo-creds", "key": "password"},
			})},
			want: `.valueFrom: Forbidden: may not have more than one field specified at a time`,
		},
		{
			name: "no source",
			env:  []interface{}{downwardValueFrom(map[string]interface{}{})},
			want: `.valueFrom: Required value: must specify one of: configMapKeyRef, secretKeyRef, fieldRef, resourceFieldRef`,
		},
	}
	for _, workload := range downwardWorkloads() {
		for i, tc := range cases {
			name := fmt.Sprintf("%s-bad-%d", workload.kind, i)
			resp := post(t, ts.URL+workload.collection, workload.body(name, tc.env))
			assertDownwardMessage(t, resp, workload.specPath+".containers[0].env[0]"+tc.want)

			// A rejected update must not be stored either. The object needs
			// to exist first, because a rejected create stores nothing.
			base := fmt.Sprintf("%s-base-%d", workload.kind, i)
			resp = post(t, ts.URL+workload.collection, workload.body(base, nil))
			if resp.StatusCode != http.StatusCreated {
				t.Fatalf("%s base create: status %d: %s", workload.kind, resp.StatusCode, responseMessage(t, resp))
			}
			resp.Body.Close()
			resp = downwardUpdate(t, ts.URL, workload, base, tc.env)
			assertDownwardMessage(t, resp, workload.specPath+".containers[0].env[0]"+tc.want)
		}
	}
}

func TestDownwardAPIEnvInvalidPatchRejected(t *testing.T) {
	ts, _ := newTestServer(t)
	for _, workload := range downwardWorkloads() {
		name := workload.kind + "-patch"
		resp := post(t, ts.URL+workload.collection, workload.body(name, nil))
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("%s create: status %d: %s", workload.kind, resp.StatusCode, responseMessage(t, resp))
		}
		resp.Body.Close()

		bad := []interface{}{downwardValueFrom(downwardFieldRef("status.phase"))}
		resp = downwardPatch(t, ts.URL+workload.collection+"/"+name, workload.kind, name, bad)
		assertDownwardMessage(t, resp, workload.specPath+".containers[0].env[0].valueFrom.fieldRef.fieldPath: Unsupported value: \"status.phase\"")
	}
}

func TestDownwardAPIEnvInitContainerValidated(t *testing.T) {
	ts, _ := newTestServer(t)

	ok := podBody("default", "init-ok", "busybox")
	ok["spec"].(map[string]interface{})["initContainers"] = []interface{}{
		map[string]interface{}{
			"name":  "init",
			"image": "busybox",
			"env":   []interface{}{downwardValueFrom(downwardFieldRef("metadata.name"))},
		},
	}
	resp := post(t, ts.URL+"/api/v1/namespaces/default/pods", ok)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("init container fieldRef: status %d: %s", resp.StatusCode, responseMessage(t, resp))
	}
	resp.Body.Close()

	bad := podBody("default", "init-bad", "busybox")
	bad["spec"].(map[string]interface{})["initContainers"] = []interface{}{
		map[string]interface{}{
			"name":  "init",
			"image": "busybox",
			"env":   []interface{}{downwardValueFrom(downwardFieldRef("status.phase"))},
		},
	}
	resp = post(t, ts.URL+"/api/v1/namespaces/default/pods", bad)
	assertDownwardMessage(t, resp, `spec.initContainers[0].env[0].valueFrom.fieldRef.fieldPath: Unsupported value: "status.phase"`)
}

func TestDownwardAPIEnvCronJobUnknownFieldsRejected(t *testing.T) {
	ts, _ := newTestServer(t)
	for i, fieldPath := range []string{"metadata.name", "metadata.uid", "status.podIP", "status.podIPs"} {
		name := fmt.Sprintf("cron-unknown-%d", i)
		resp := post(t, ts.URL+"/apis/batch/v1/namespaces/default/cronjobs", downwardCronJobEnvBody(name, []interface{}{downwardValueFrom(downwardFieldRef(fieldPath))}))
		assertDownwardMessage(t, resp, `.valueFrom.fieldRef.fieldPath: Unsupported value: "`+fieldPath+`": the pod `)
	}

	// A hostNetwork CronJob reports the node InternalIP, so its pod address is
	// known before the run starts.
	body := downwardCronJobEnvBody("cron-host", []interface{}{
		downwardValueFrom(downwardFieldRef("status.podIP")),
		downwardValueFrom(downwardFieldRef("status.podIPs")),
	})
	spec := body["spec"].(map[string]interface{})["jobTemplate"].(map[string]interface{})["spec"].(map[string]interface{})["template"].(map[string]interface{})["spec"].(map[string]interface{})
	spec["hostNetwork"] = true
	resp := post(t, ts.URL+"/apis/batch/v1/namespaces/default/cronjobs", body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("hostNetwork CronJob pod IP: status %d: %s", resp.StatusCode, responseMessage(t, resp))
	}
	resp.Body.Close()
}
