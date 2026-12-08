package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"q8s/internal/store"
)

func newLeaseTestServer(t *testing.T) (*httptest.Server, *Server) {
	t.Helper()
	ca := newTestCA(t)
	serverCert := ca.issue(t, "server", nil)
	certBytes, keyBytes := certPEM(t, serverCert)
	srv, err := New(Config{Store: store.New(), CertPEM: certBytes, KeyPEM: keyBytes})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return ts, srv
}

func leaseURL(ts *httptest.Server, namespace, name string) string {
	url := ts.URL + "/apis/coordination.k8s.io/v1"
	if namespace != "" {
		url += "/namespaces/" + namespace
	}
	url += "/leases"
	if name != "" {
		url += "/" + name
	}
	return url
}

func leaseObject(namespace, name, holder string) map[string]interface{} {
	return map[string]interface{}{
		"apiVersion": "coordination.k8s.io/v1",
		"kind":       "Lease",
		"metadata": map[string]interface{}{
			"name":      name,
			"namespace": namespace,
		},
		"spec": map[string]interface{}{
			"holderIdentity":       holder,
			"leaseDurationSeconds": 15,
			"renewTime":            "2026-01-02T03:04:05.000000Z",
		},
	}
}

func leaseMetadata(t *testing.T, body map[string]interface{}) map[string]interface{} {
	t.Helper()
	meta, ok := body["metadata"].(map[string]interface{})
	if !ok {
		t.Fatalf("metadata is %T, want object", body["metadata"])
	}
	return meta
}

func leaseSpec(t *testing.T, body map[string]interface{}) map[string]interface{} {
	t.Helper()
	spec, ok := body["spec"].(map[string]interface{})
	if !ok {
		t.Fatalf("spec is %T, want object", body["spec"])
	}
	return spec
}

func leaseResourceVersion(t *testing.T, body map[string]interface{}) string {
	t.Helper()
	rv, _ := leaseMetadata(t, body)["resourceVersion"].(string)
	if rv == "" {
		t.Fatal("resourceVersion is empty")
	}
	return rv
}

func leaseItemNames(t *testing.T, body map[string]interface{}) []string {
	t.Helper()
	items, ok := body["items"].([]interface{})
	if !ok {
		t.Fatalf("items is %T, want array", body["items"])
	}
	names := make([]string, 0, len(items))
	for _, raw := range items {
		item, ok := raw.(map[string]interface{})
		if !ok {
			t.Fatalf("item is %T, want object", raw)
		}
		names = append(names, leaseMetadata(t, item)["name"].(string))
	}
	return names
}

func TestLeaseCreateGetUpdate(t *testing.T) {
	ts, _ := newLeaseTestServer(t)
	collection := leaseURL(ts, "default", "")

	resp := doAs(t, http.DefaultClient, http.MethodPost, collection, leaseObject("default", "leader", "candidate-a"))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status = %d, want 201", resp.StatusCode)
	}
	created := statusBody(t, resp)
	if created["kind"] != "Lease" || created["apiVersion"] != "coordination.k8s.io/v1" {
		t.Fatalf("created TypeMeta = %v/%v", created["apiVersion"], created["kind"])
	}
	rv := leaseResourceVersion(t, created)
	if created["metadata"].(map[string]interface{})["uid"] == "" {
		t.Fatal("created lease has no uid")
	}

	resp = doAs(t, http.DefaultClient, http.MethodGet, leaseURL(ts, "default", "leader"), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get status = %d, want 200", resp.StatusCode)
	}
	fetched := statusBody(t, resp)
	if leaseResourceVersion(t, fetched) != rv {
		t.Fatalf("get resourceVersion = %s, want %s", leaseResourceVersion(t, fetched), rv)
	}
	if leaseSpec(t, fetched)["holderIdentity"] != "candidate-a" {
		t.Fatalf("holderIdentity = %v", leaseSpec(t, fetched)["holderIdentity"])
	}

	update := leaseObject("default", "leader", "candidate-b")
	update["metadata"].(map[string]interface{})["resourceVersion"] = rv
	resp = doAs(t, http.DefaultClient, http.MethodPut, leaseURL(ts, "default", "leader"), update)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("update status = %d, want 200", resp.StatusCode)
	}
	updated := statusBody(t, resp)
	updatedRV := leaseResourceVersion(t, updated)
	if updatedRV == rv {
		t.Fatalf("update kept resourceVersion %s", rv)
	}
	if leaseSpec(t, updated)["holderIdentity"] != "candidate-b" {
		t.Fatalf("updated holderIdentity = %v", leaseSpec(t, updated)["holderIdentity"])
	}
	if leaseMetadata(t, updated)["uid"] != leaseMetadata(t, created)["uid"] {
		t.Fatal("update changed uid")
	}

	stale := leaseObject("default", "leader", "candidate-c")
	stale["metadata"].(map[string]interface{})["resourceVersion"] = rv
	resp = doAs(t, http.DefaultClient, http.MethodPut, leaseURL(ts, "default", "leader"), stale)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("stale update status = %d, want 409", resp.StatusCode)
	}
	conflict := statusBody(t, resp)
	if conflict["reason"] != "Conflict" {
		t.Fatalf("stale update reason = %v, want Conflict", conflict["reason"])
	}
	wantMessage := `Operation cannot be fulfilled on leases.coordination.k8s.io "leader": the object has been modified; please apply your changes to the latest version and try again`
	if conflict["message"] != wantMessage {
		t.Fatalf("stale update message = %q, want %q", conflict["message"], wantMessage)
	}

	unconditional := leaseObject("default", "leader", "candidate-d")
	unconditional["metadata"].(map[string]interface{})["resourceVersion"] = ""
	resp = doAs(t, http.DefaultClient, http.MethodPut, leaseURL(ts, "default", "leader"), unconditional)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unconditional update status = %d, want 200", resp.StatusCode)
	}
	final := statusBody(t, resp)
	if leaseSpec(t, final)["holderIdentity"] != "candidate-d" {
		t.Fatalf("unconditional holderIdentity = %v", leaseSpec(t, final)["holderIdentity"])
	}
}

func TestLeaseUpdateConflictRace(t *testing.T) {
	ts, _ := newLeaseTestServer(t)
	collection := leaseURL(ts, "default", "")

	resp := doAs(t, http.DefaultClient, http.MethodPost, collection, leaseObject("default", "race", "candidate-a"))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status = %d, want 201", resp.StatusCode)
	}
	rv := leaseResourceVersion(t, statusBody(t, resp))

	start := make(chan struct{})
	codes := make(chan int, 2)
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for _, holder := range []string{"candidate-b", "candidate-c"} {
		wg.Add(1)
		go func(holder string) {
			defer wg.Done()
			<-start
			body := leaseObject("default", "race", holder)
			body["metadata"].(map[string]interface{})["resourceVersion"] = rv
			raw, err := json.Marshal(body)
			if err != nil {
				errs <- err
				return
			}
			req, err := http.NewRequest(http.MethodPut, leaseURL(ts, "default", "race"), bytes.NewReader(raw))
			if err != nil {
				errs <- err
				return
			}
			req.Header.Set("Content-Type", "application/json")
			putResp, err := http.DefaultClient.Do(req)
			if err != nil {
				errs <- err
				return
			}
			putResp.Body.Close()
			codes <- putResp.StatusCode
		}(holder)
	}
	close(start)
	wg.Wait()
	close(codes)
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent update: %v", err)
		}
	}
	got := map[int]int{}
	for code := range codes {
		got[code]++
	}
	if got[http.StatusOK] != 1 || got[http.StatusConflict] != 1 {
		t.Fatalf("concurrent results = %v, want exactly one 200 and one 409", got)
	}
}

func TestLeaseCreateAlreadyExists(t *testing.T) {
	ts, _ := newLeaseTestServer(t)
	collection := leaseURL(ts, "default", "")

	resp := doAs(t, http.DefaultClient, http.MethodPost, collection, leaseObject("default", "twice", "candidate-a"))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("first create status = %d, want 201", resp.StatusCode)
	}
	resp.Body.Close()

	resp = doAs(t, http.DefaultClient, http.MethodPost, collection, leaseObject("default", "twice", "candidate-b"))
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("second create status = %d, want 409", resp.StatusCode)
	}
	body := statusBody(t, resp)
	if body["reason"] != "AlreadyExists" {
		t.Fatalf("second create reason = %v, want AlreadyExists", body["reason"])
	}

	if resp := doAs(t, http.DefaultClient, http.MethodPost, collection, map[string]interface{}{
		"apiVersion": "coordination.k8s.io/v1",
		"kind":       "Lease",
		"metadata":   map[string]interface{}{"namespace": "default"},
	}); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("empty name create status = %d, want 422", resp.StatusCode)
	} else {
		resp.Body.Close()
	}

	if resp := doAs(t, http.DefaultClient, http.MethodPost, collection, leaseObject("other", "wrong-ns", "candidate-a")); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("namespace mismatch create status = %d, want 400", resp.StatusCode)
	} else {
		resp.Body.Close()
	}
}

func TestLeaseList(t *testing.T) {
	ts, _ := newLeaseTestServer(t)

	for _, tc := range []struct {
		namespace string
		name      string
	}{
		{"default", "zeta"},
		{"default", "alpha"},
		{"team", "beta"},
	} {
		resp := doAs(t, http.DefaultClient, http.MethodPost, leaseURL(ts, tc.namespace, ""), leaseObject(tc.namespace, tc.name, "holder"))
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create %s/%s status = %d, want 201", tc.namespace, tc.name, resp.StatusCode)
		}
		resp.Body.Close()
	}

	resp := doAs(t, http.DefaultClient, http.MethodGet, leaseURL(ts, "default", ""), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list default status = %d, want 200", resp.StatusCode)
	}
	list := statusBody(t, resp)
	if list["kind"] != "LeaseList" || list["apiVersion"] != "coordination.k8s.io/v1" {
		t.Fatalf("list TypeMeta = %v/%v", list["apiVersion"], list["kind"])
	}
	if rv, _ := leaseMetadata(t, list)["resourceVersion"].(string); rv == "" {
		t.Fatal("list resourceVersion is empty")
	}
	names := leaseItemNames(t, list)
	if len(names) != 2 || names[0] != "alpha" || names[1] != "zeta" {
		t.Fatalf("default list names = %v, want [alpha zeta]", names)
	}

	resp = doAs(t, http.DefaultClient, http.MethodGet, leaseURL(ts, "", ""), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list all namespaces status = %d, want 200", resp.StatusCode)
	}
	names = leaseItemNames(t, statusBody(t, resp))
	if len(names) != 3 {
		t.Fatalf("all-namespaces list names = %v, want 3 leases", names)
	}
}

func TestLeasePatch(t *testing.T) {
	ts, _ := newLeaseTestServer(t)
	url := leaseURL(ts, "default", "patched")

	resp := doAs(t, http.DefaultClient, http.MethodPost, leaseURL(ts, "default", ""), leaseObject("default", "patched", "candidate-a"))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status = %d, want 201", resp.StatusCode)
	}
	resp.Body.Close()

	resp = doRawAs(t, http.DefaultClient, http.MethodPatch, url, "application/merge-patch+json",
		`{"spec":{"holderIdentity":"merge-holder","renewTime":"2026-01-02T05:06:07.000000Z"}}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("merge patch status = %d, want 200", resp.StatusCode)
	}
	body := statusBody(t, resp)
	if leaseSpec(t, body)["holderIdentity"] != "merge-holder" {
		t.Fatalf("merge patch holderIdentity = %v", leaseSpec(t, body)["holderIdentity"])
	}
	if leaseSpec(t, body)["renewTime"] != "2026-01-02T05:06:07.000000Z" {
		t.Fatalf("merge patch renewTime = %v", leaseSpec(t, body)["renewTime"])
	}

	resp = doRawAs(t, http.DefaultClient, http.MethodPatch, url, "application/strategic-merge-patch+json",
		`{"spec":{"leaseDurationSeconds":30}}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("strategic merge patch status = %d, want 200", resp.StatusCode)
	}
	body = statusBody(t, resp)
	if leaseSpec(t, body)["leaseDurationSeconds"] != float64(30) {
		t.Fatalf("strategic merge leaseDurationSeconds = %v", leaseSpec(t, body)["leaseDurationSeconds"])
	}

	resp = doRawAs(t, http.DefaultClient, http.MethodPatch, url, "application/json-patch+json",
		`[{"op":"replace","path":"/spec/renewTime","value":"2026-02-03T04:05:06.000000Z"}]`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("json patch status = %d, want 200", resp.StatusCode)
	}
	body = statusBody(t, resp)
	if leaseSpec(t, body)["renewTime"] != "2026-02-03T04:05:06.000000Z" {
		t.Fatalf("json patch renewTime = %v, want 2026-02-03T04:05:06.000000Z", leaseSpec(t, body)["renewTime"])
	}

	resp = doRawAs(t, http.DefaultClient, http.MethodPatch, url, "application/unknown-patch+json", `{}`)
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("unknown patch type status = %d, want 415", resp.StatusCode)
	}
	resp.Body.Close()

	resp = doRawAs(t, http.DefaultClient, http.MethodPatch, url, "application/apply-patch+yaml",
		"apiVersion: coordination.k8s.io/v1\nkind: Lease\nmetadata:\n  name: patched\n  namespace: default\n")
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("apply patch status = %d, want 415", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestLeaseDeleteAndNamespacePurge(t *testing.T) {
	ts, srv := newLeaseTestServer(t)

	if _, err := srv.config.Store.CreateNamespace(&corev1.Namespace{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
		ObjectMeta: metav1.ObjectMeta{Name: "team"},
	}); err != nil {
		t.Fatalf("create namespace: %v", err)
	}
	for _, tc := range []struct{ namespace, name string }{
		{"default", "keep"},
		{"team", "purged"},
	} {
		resp := doAs(t, http.DefaultClient, http.MethodPost, leaseURL(ts, tc.namespace, ""), leaseObject(tc.namespace, tc.name, "holder"))
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create %s/%s status = %d, want 201", tc.namespace, tc.name, resp.StatusCode)
		}
		resp.Body.Close()
	}

	resp := doAs(t, http.DefaultClient, http.MethodDelete, leaseURL(ts, "default", "keep"), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete status = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()
	if resp := doAs(t, http.DefaultClient, http.MethodGet, leaseURL(ts, "default", "keep"), nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("get after delete status = %d, want 404", resp.StatusCode)
	} else {
		resp.Body.Close()
	}

	resp = doAs(t, http.DefaultClient, http.MethodDelete, ts.URL+"/api/v1/namespaces/team", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("namespace delete status = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()
	if resp := doAs(t, http.DefaultClient, http.MethodGet, leaseURL(ts, "team", "purged"), nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("get after namespace delete status = %d, want 404", resp.StatusCode)
	} else {
		resp.Body.Close()
	}
}

func TestLeaseDryRun(t *testing.T) {
	ts, _ := newLeaseTestServer(t)

	resp := doAs(t, http.DefaultClient, http.MethodPost, leaseURL(ts, "default", "")+"?dryRun=All",
		leaseObject("default", "dry-created", "candidate-a"))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("dry-run create status = %d, want 201", resp.StatusCode)
	}
	created := statusBody(t, resp)
	if leaseResourceVersion(t, created) == "" {
		t.Fatal("dry-run create has no resourceVersion")
	}
	if resp := doAs(t, http.DefaultClient, http.MethodGet, leaseURL(ts, "default", "dry-created"), nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("dry-run create was stored, get status = %d", resp.StatusCode)
	} else {
		resp.Body.Close()
	}

	resp = doAs(t, http.DefaultClient, http.MethodPost, leaseURL(ts, "default", ""), leaseObject("default", "existing", "candidate-a"))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status = %d, want 201", resp.StatusCode)
	}
	existing := statusBody(t, resp)
	rv := leaseResourceVersion(t, existing)

	update := leaseObject("default", "existing", "candidate-b")
	update["metadata"].(map[string]interface{})["resourceVersion"] = rv
	resp = doAs(t, http.DefaultClient, http.MethodPut, leaseURL(ts, "default", "existing")+"?dryRun=All", update)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("dry-run update status = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()

	resp = doAs(t, http.DefaultClient, http.MethodGet, leaseURL(ts, "default", "existing"), nil)
	afterUpdate := statusBody(t, resp)
	if leaseResourceVersion(t, afterUpdate) != rv {
		t.Fatalf("dry-run update changed resourceVersion from %s to %s", rv, leaseResourceVersion(t, afterUpdate))
	}
	if leaseSpec(t, afterUpdate)["holderIdentity"] != "candidate-a" {
		t.Fatalf("dry-run update changed holderIdentity to %v", leaseSpec(t, afterUpdate)["holderIdentity"])
	}

	resp = doAs(t, http.DefaultClient, http.MethodDelete, leaseURL(ts, "default", "existing")+"?dryRun=All", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("dry-run delete status = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()
	if resp := doAs(t, http.DefaultClient, http.MethodGet, leaseURL(ts, "default", "existing"), nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("dry-run delete removed the lease, get status = %d", resp.StatusCode)
	} else {
		resp.Body.Close()
	}
}

func TestLeaseWatchUnsupported(t *testing.T) {
	ts, _ := newLeaseTestServer(t)

	resp := doAs(t, http.DefaultClient, http.MethodGet, leaseURL(ts, "default", "")+"?watch=true", nil)
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("watch status = %d, want 405", resp.StatusCode)
	}
	body := statusBody(t, resp)
	if body["reason"] != "MethodNotAllowed" {
		t.Fatalf("watch reason = %v, want MethodNotAllowed", body["reason"])
	}
	if body["message"] != "watch is not supported for leases in q8s" {
		t.Fatalf("watch message = %v", body["message"])
	}
}

func TestLeaseSyntheticNodeLease(t *testing.T) {
	ts, _ := newLeaseTestServer(t)
	hostname, _ := os.Hostname()

	resp := doAs(t, http.DefaultClient, http.MethodGet, leaseURL(ts, "kube-node-lease", hostname), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("synthetic node lease status = %d, want 200", resp.StatusCode)
	}
	lease := statusBody(t, resp)
	if lease["apiVersion"] != "coordination.k8s.io/v1" || lease["kind"] != "Lease" {
		t.Fatalf("synthetic node lease TypeMeta = %v/%v", lease["apiVersion"], lease["kind"])
	}
	meta := leaseMetadata(t, lease)
	if meta["name"] != hostname || meta["namespace"] != "kube-node-lease" {
		t.Fatalf("synthetic node lease metadata = %v", meta)
	}
	spec := leaseSpec(t, lease)
	if spec["holderIdentity"] != hostname || spec["leaseDurationSeconds"] != float64(40) {
		t.Fatalf("synthetic node lease spec = %v", spec)
	}
	if renew, _ := spec["renewTime"].(string); renew == "" {
		t.Fatal("synthetic node lease has no renewTime")
	}

	resp = doAs(t, http.DefaultClient, http.MethodGet, leaseURL(ts, "kube-node-lease", ""), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("kube-node-lease list status = %d, want 200", resp.StatusCode)
	}
	names := leaseItemNames(t, statusBody(t, resp))
	if len(names) != 1 || names[0] != hostname {
		t.Fatalf("kube-node-lease list names = %v, want [%s]", names, hostname)
	}

	resp = doAs(t, http.DefaultClient, http.MethodGet, leaseURL(ts, "kube-node-lease", "not-the-node"), nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown node lease status = %d, want 404", resp.StatusCode)
	}
	body := statusBody(t, resp)
	want := `leases.coordination.k8s.io "not-the-node" not found`
	if body["message"] != want {
		t.Fatalf("unknown node lease message = %q, want %q", body["message"], want)
	}
}

func TestLeaseRBAC(t *testing.T) {
	ca := newTestCA(t)
	ts, srv, _ := newEnforceTestServer(t, ca)
	alice := tlsClient(ca.issue(t, "alice", nil))
	bob := tlsClient(ca.issue(t, "bob", nil))

	createRoleForTest(t, srv, "team", "lease-editor", rbacv1.PolicyRule{
		APIGroups: []string{"coordination.k8s.io"},
		Resources: []string{"leases"},
		Verbs:     []string{"get", "list", "create", "update", "patch", "delete"},
	})
	createRoleBindingForTest(t, srv, "team", "alice-lease-editor", "Role", "lease-editor",
		rbacv1.Subject{Kind: "User", Name: "alice"})

	resp := doAs(t, alice, http.MethodPost, leaseURL(ts, "team", ""), leaseObject("team", "leader", "alice"))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("alice create status = %d, want 201", resp.StatusCode)
	}
	resp.Body.Close()

	resp = doAs(t, alice, http.MethodGet, leaseURL(ts, "team", ""), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("alice list status = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()

	resp = doAs(t, alice, http.MethodGet, leaseURL(ts, "team", "leader"), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("alice get status = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()

	resp = doAs(t, bob, http.MethodGet, leaseURL(ts, "team", ""), nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bob list status = %d, want 403", resp.StatusCode)
	}
	resp.Body.Close()

	resp = doAs(t, bob, http.MethodPost, leaseURL(ts, "team", ""), leaseObject("team", "bob-leader", "bob"))
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bob create status = %d, want 403", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestLeaseDiscoveryVerbs(t *testing.T) {
	ts, _ := newLeaseTestServer(t)

	resp := doAs(t, http.DefaultClient, http.MethodGet, ts.URL+"/apis/coordination.k8s.io/v1", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("discovery status = %d, want 200", resp.StatusCode)
	}
	body := statusBody(t, resp)
	resources, ok := body["resources"].([]interface{})
	if !ok || len(resources) != 1 {
		t.Fatalf("discovery resources = %v", body["resources"])
	}
	resource := resources[0].(map[string]interface{})
	verbs, _ := resource["verbs"].([]interface{})
	got := make([]string, 0, len(verbs))
	for _, verb := range verbs {
		got = append(got, verb.(string))
	}
	if strings.Join(got, ",") != "create,delete,get,list,patch,update" {
		t.Fatalf("lease verbs = %v", got)
	}
}
