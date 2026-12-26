package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func nodeWrite(t *testing.T, srv *Server, method, path, contentType, body string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func decodeNodeResponse(t *testing.T, rec *httptest.ResponseRecorder) *corev1.Node {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var node corev1.Node
	if err := json.Unmarshal(rec.Body.Bytes(), &node); err != nil {
		t.Fatalf("decode node: %v (body %s)", err, rec.Body.String())
	}
	return &node
}

func getSyntheticNode(t *testing.T, srv *Server) *corev1.Node {
	t.Helper()
	return decodeNodeResponse(t, nodeWrite(t, srv, http.MethodGet, "/api/v1/nodes/"+nodeName(), "", ""))
}

func TestNodeMetadataPatchTypes(t *testing.T) {
	cases := []struct {
		name        string
		contentType string
		body        string
	}{
		{
			name:        "strategic merge patch",
			contentType: "application/strategic-merge-patch+json",
			body:        `{"metadata":{"labels":{"example.com/x":"1"}}}`,
		},
		{
			name:        "merge patch",
			contentType: "application/merge-patch+json",
			body:        `{"metadata":{"labels":{"example.com/x":"1"}}}`,
		},
		{
			name:        "json patch",
			contentType: "application/json-patch+json",
			body:        `[{"op":"add","path":"/metadata/labels/example.com~1x","value":"1"}]`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, st := newReviewServer(t)
			before := getSyntheticNode(t, srv)

			rec := nodeWrite(t, srv, http.MethodPatch, "/api/v1/nodes/"+nodeName(), tc.contentType, tc.body)
			updated := decodeNodeResponse(t, rec)
			if got := updated.Labels["example.com/x"]; got != "1" {
				t.Fatalf("patched label = %q, want 1 (labels %v)", got, updated.Labels)
			}
			if updated.ResourceVersion == before.ResourceVersion {
				t.Fatalf("resourceVersion did not change after a label patch, still %s", updated.ResourceVersion)
			}
			if got := st.NodeLabels()["example.com/x"]; got != "1" {
				t.Fatalf("stored label = %q, want 1", got)
			}

			got := getSyntheticNode(t, srv)
			if got.Labels["example.com/x"] != "1" {
				t.Fatalf("GET after patch labels = %v, want example.com/x=1", got.Labels)
			}

			rec = nodeWrite(t, srv, http.MethodGet, "/api/v1/nodes", "", "")
			if rec.Code != http.StatusOK {
				t.Fatalf("list status = %d: %s", rec.Code, rec.Body.String())
			}
			var list corev1.NodeList
			if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
				t.Fatalf("decode node list: %v", err)
			}
			if len(list.Items) != 1 || list.Items[0].Labels["example.com/x"] != "1" {
				t.Fatalf("node list items = %+v, want the patched label", list.Items)
			}
		})
	}
}

func TestNodeAnnotationPatch(t *testing.T) {
	srv, st := newReviewServer(t)
	path := "/api/v1/nodes/" + nodeName()

	rec := nodeWrite(t, srv, http.MethodPatch, path, "application/strategic-merge-patch+json",
		`{"metadata":{"annotations":{"example.com/note":"demo-node"}}}`)
	updated := decodeNodeResponse(t, rec)
	if got := updated.Annotations["example.com/note"]; got != "demo-node" {
		t.Fatalf("patched annotation = %q, want demo-node (annotations %v)", got, updated.Annotations)
	}
	if got := st.NodeAnnotations()["example.com/note"]; got != "demo-node" {
		t.Fatalf("stored annotation = %q, want demo-node", got)
	}
	if got := getSyntheticNode(t, srv).Annotations["example.com/note"]; got != "demo-node" {
		t.Fatalf("GET after annotation patch = %q, want demo-node", got)
	}
}

func TestNodeLabelRemoval(t *testing.T) {
	srv, st := newReviewServer(t)
	path := "/api/v1/nodes/" + nodeName()

	if rec := nodeWrite(t, srv, http.MethodPatch, path, "application/merge-patch+json",
		`{"metadata":{"labels":{"example.com/x":"1"}}}`); rec.Code != http.StatusOK {
		t.Fatalf("add label status = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := nodeWrite(t, srv, http.MethodPatch, path, "application/strategic-merge-patch+json",
		`{"metadata":{"labels":{"example.com/x":null}}}`); rec.Code != http.StatusOK {
		t.Fatalf("remove label status = %d: %s", rec.Code, rec.Body.String())
	}
	if _, ok := st.NodeLabels()["example.com/x"]; ok {
		t.Fatalf("stored labels still contain example.com/x: %v", st.NodeLabels())
	}
	node := getSyntheticNode(t, srv)
	if _, ok := node.Labels["example.com/x"]; ok {
		t.Fatalf("GET after removal still contains the label: %v", node.Labels)
	}
}

func TestNodeMetadataRejections(t *testing.T) {
	cases := []struct {
		name        string
		method      string
		contentType string
		path        string
		body        string
		wantCode    int
		wantMessage string
	}{
		{
			name:        "built-in label changed",
			method:      http.MethodPatch,
			contentType: "application/merge-patch+json",
			path:        "/api/v1/nodes/" + nodeName(),
			body:        `{"metadata":{"labels":{"kubernetes.io/os":"plan9"}}}`,
			wantCode:    http.StatusUnprocessableEntity,
			wantMessage: `label "kubernetes.io/os" is managed by q8s`,
		},
		{
			name:        "built-in label removed",
			method:      http.MethodPatch,
			contentType: "application/merge-patch+json",
			path:        "/api/v1/nodes/" + nodeName(),
			body:        `{"metadata":{"labels":{"kubernetes.io/os":null}}}`,
			wantCode:    http.StatusUnprocessableEntity,
			wantMessage: `label "kubernetes.io/os" is managed by q8s`,
		},
		{
			name:        "built-in label changed by PUT",
			method:      http.MethodPut,
			contentType: "application/json",
			path:        "/api/v1/nodes/" + nodeName(),
			body:        `{"apiVersion":"v1","kind":"Node","metadata":{"name":"` + nodeName() + `","labels":{"kubernetes.io/os":"plan9"}}}`,
			wantCode:    http.StatusUnprocessableEntity,
			wantMessage: `label "kubernetes.io/os" is managed by q8s`,
		},
		{
			name:        "spec.unschedulable",
			method:      http.MethodPatch,
			contentType: "application/merge-patch+json",
			path:        "/api/v1/nodes/" + nodeName(),
			body:        `{"spec":{"unschedulable":true}}`,
			wantCode:    http.StatusUnprocessableEntity,
			wantMessage: nodeMetadataOnlyMessage,
		},
		{
			name:        "invalid label key",
			method:      http.MethodPatch,
			contentType: "application/strategic-merge-patch+json",
			path:        "/api/v1/nodes/" + nodeName(),
			body:        `{"metadata":{"labels":{"bad key":"1"}}}`,
			wantCode:    http.StatusUnprocessableEntity,
			wantMessage: "metadata.labels",
		},
		{
			name:        "invalid annotation key",
			method:      http.MethodPatch,
			contentType: "application/strategic-merge-patch+json",
			path:        "/api/v1/nodes/" + nodeName(),
			body:        `{"metadata":{"annotations":{"bad key":"1"}}}`,
			wantCode:    http.StatusUnprocessableEntity,
			wantMessage: "metadata.annotations",
		},
		{
			name:        "another node name",
			method:      http.MethodPatch,
			contentType: "application/merge-patch+json",
			path:        "/api/v1/nodes/demo-node",
			body:        `{"metadata":{"labels":{"example.com/x":"1"}}}`,
			wantCode:    http.StatusNotFound,
		},
		{
			name:        "stale resourceVersion in PUT",
			method:      http.MethodPut,
			contentType: "application/json",
			path:        "/api/v1/nodes/" + nodeName(),
			body:        `{"apiVersion":"v1","kind":"Node","metadata":{"name":"` + nodeName() + `","resourceVersion":"999999","labels":{"example.com/x":"1"}}}`,
			wantCode:    http.StatusConflict,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, st := newReviewServer(t)
			rec := nodeWrite(t, srv, tc.method, tc.path, tc.contentType, tc.body)
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.wantCode, rec.Body.String())
			}
			if tc.wantMessage != "" {
				var status metav1.Status
				if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
					t.Fatalf("decode status: %v (body %s)", err, rec.Body.String())
				}
				if !strings.Contains(status.Message, tc.wantMessage) {
					t.Fatalf("message = %q, want it to contain %q", status.Message, tc.wantMessage)
				}
				if status.Reason != metav1.StatusReasonInvalid && status.Reason != metav1.StatusReasonConflict {
					t.Fatalf("reason = %q, want Invalid or Conflict", status.Reason)
				}
			}
			if got := st.NodeLabels()["example.com/x"]; got != "" {
				t.Fatalf("rejected write stored a label: %v", st.NodeLabels())
			}
		})
	}
}

func TestNodePutFullObjectBuiltinLabelRemovalRejected(t *testing.T) {
	srv, _ := newReviewServer(t)
	current := getSyntheticNode(t, srv)
	delete(current.Labels, "kubernetes.io/os")
	// The node's resourceVersion follows its live content, so it can move
	// between the GET and the PUT; this test is about labels, not the lock.
	current.ResourceVersion = ""
	body, err := json.Marshal(current)
	if err != nil {
		t.Fatal(err)
	}

	rec := nodeWrite(t, srv, http.MethodPut, "/api/v1/nodes/"+nodeName(), "application/json", string(body))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422: %s", rec.Code, rec.Body.String())
	}
	var status metav1.Status
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if want := `label "kubernetes.io/os" is managed by q8s`; !strings.Contains(status.Message, want) {
		t.Fatalf("message = %q, want it to contain %q", status.Message, want)
	}
}

func TestNodePutFullObjectKeepsMetadata(t *testing.T) {
	srv, _ := newReviewServer(t)
	current := getSyntheticNode(t, srv)
	if current.Labels == nil {
		current.Labels = make(map[string]string)
	}
	current.Labels["example.com/x"] = "1"
	// The node's resourceVersion follows its live content (heartbeat times,
	// free memory and disk), so on a busy machine it can move between the GET
	// and the PUT. This test is about metadata, not the optimistic lock: send
	// an unconditional update.
	sent := current.DeepCopy()
	sent.ResourceVersion = ""
	body, err := json.Marshal(sent)
	if err != nil {
		t.Fatal(err)
	}

	rec := nodeWrite(t, srv, http.MethodPut, "/api/v1/nodes/"+nodeName(), "application/json", string(body))
	updated := decodeNodeResponse(t, rec)
	if updated.Labels["example.com/x"] != "1" {
		t.Fatalf("PUT labels = %v, want example.com/x=1", updated.Labels)
	}
	if updated.ResourceVersion == current.ResourceVersion {
		t.Fatalf("PUT did not advance resourceVersion from %s", current.ResourceVersion)
	}
	if updated.Spec.PodCIDR != current.Spec.PodCIDR {
		t.Fatalf("PUT changed spec.podCIDR from %q to %q", current.Spec.PodCIDR, updated.Spec.PodCIDR)
	}
}

func TestNodeWatchEmitsModifiedForLabelPatch(t *testing.T) {
	srv, _ := newReviewServer(t)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	events := startNodeWatch(t, ts.URL+"/api/v1/nodes?watch=true&resourceVersion=0", "")
	if ev := nextNodeWatchEvent(t, events); ev.Type != "ADDED" {
		t.Fatalf("first event = %q, want ADDED", ev.Type)
	}

	rec := nodeWrite(t, srv, http.MethodPatch, "/api/v1/nodes/"+nodeName(),
		"application/merge-patch+json", `{"metadata":{"labels":{"example.com/x":"1"}}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch status = %d: %s", rec.Code, rec.Body.String())
	}

	ev := nextNodeWatchEvent(t, events)
	if ev.Type != "MODIFIED" {
		t.Fatalf("event after label patch = %q, want MODIFIED", ev.Type)
	}
	node := decodeNodeEvent(t, ev)
	if node.Labels["example.com/x"] != "1" {
		t.Fatalf("MODIFIED node labels = %v, want example.com/x=1", node.Labels)
	}
}

func TestNodeDiscoveryListsPatchAndUpdate(t *testing.T) {
	srv, _ := newReviewServer(t)
	rec := reviewRequest(t, srv, http.MethodGet, "/api/v1", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1 = %d: %s", rec.Code, rec.Body.String())
	}
	var list metav1.APIResourceList
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode APIResourceList: %v", err)
	}
	for _, resource := range list.APIResources {
		if resource.Name != "nodes" {
			continue
		}
		verbs := map[string]bool{}
		for _, verb := range resource.Verbs {
			verbs[verb] = true
		}
		for _, want := range []string{"get", "list", "watch", "patch", "update"} {
			if !verbs[want] {
				t.Fatalf("nodes verbs = %v, missing %q", resource.Verbs, want)
			}
		}
		return
	}
	t.Fatal("nodes resource not found in discovery")
}

func TestNodePatchAuthorization(t *testing.T) {
	ca := newTestCA(t)
	ts, srv, _ := newEnforceTestServer(t, ca)
	path := ts.URL + "/api/v1/nodes/" + nodeName()
	body := map[string]interface{}{"metadata": map[string]interface{}{"labels": map[string]interface{}{"example.com/x": "1"}}}

	alice := tlsClient(ca.issue(t, "alice", nil))
	createClusterRoleBindingForTest(t, srv, "alice-view", "view",
		rbacv1.Subject{Kind: "User", Name: "alice"})
	if resp := doAs(t, alice, http.MethodGet, path, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("read-only node GET = %d, want 200", resp.StatusCode)
	}
	resp := doAs(t, alice, http.MethodPatch, path, body)
	requireForbidden(t, resp, `nodes "`+nodeName()+`" is forbidden: User "alice" cannot patch resource "nodes" in API group "" at the cluster scope`)

	root := tlsClient(ca.issue(t, "root", []string{"system:masters"}))
	if resp := doAs(t, root, http.MethodPatch, path, body); resp.StatusCode != http.StatusOK {
		t.Fatalf("system:masters PATCH = %d, want 200", resp.StatusCode)
	}
	legacy := tlsClient(ca.issue(t, "q8s-user", []string{"q8s-user"}))
	if resp := doAs(t, legacy, http.MethodPatch, path, body); resp.StatusCode != http.StatusOK {
		t.Fatalf("q8s-user PATCH = %d, want 200", resp.StatusCode)
	}
	bob := tlsClient(ca.issue(t, "bob", nil))
	createClusterRoleBindingForTest(t, srv, "bob-admin", "cluster-admin",
		rbacv1.Subject{Kind: "User", Name: "bob"})
	if resp := doAs(t, bob, http.MethodPatch, path, body); resp.StatusCode != http.StatusOK {
		t.Fatalf("cluster-admin-bound PATCH = %d, want 200", resp.StatusCode)
	}
}

func TestNodeSelectorMatches(t *testing.T) {
	labels := map[string]string{
		"kubernetes.io/os":  "linux",
		"example.com/zone":  "a",
		"example.com/count": "5",
	}
	name := nodeName()
	term := func(exprs ...corev1.NodeSelectorRequirement) corev1.NodeSelectorTerm {
		return corev1.NodeSelectorTerm{MatchExpressions: exprs}
	}
	req := func(key string, op corev1.NodeSelectorOperator, values ...string) corev1.NodeSelectorRequirement {
		return corev1.NodeSelectorRequirement{Key: key, Operator: op, Values: values}
	}
	withTerms := func(terms []corev1.NodeSelectorTerm) *corev1.PodSpec {
		return &corev1.PodSpec{
			Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: terms},
			}},
		}
	}

	cases := []struct {
		name string
		spec *corev1.PodSpec
		want bool
	}{
		{name: "nil spec", spec: nil, want: true},
		{name: "no selector", spec: &corev1.PodSpec{}, want: true},
		{
			name: "node selector matches",
			spec: &corev1.PodSpec{NodeSelector: map[string]string{"example.com/zone": "a"}},
			want: true,
		},
		{
			name: "node selector does not match",
			spec: &corev1.PodSpec{NodeSelector: map[string]string{"example.com/zone": "b"}},
			want: false,
		},
		{name: "In matches", spec: withTerms([]corev1.NodeSelectorTerm{term(req("example.com/zone", corev1.NodeSelectorOpIn, "a", "b"))}), want: true},
		{name: "In does not match", spec: withTerms([]corev1.NodeSelectorTerm{term(req("example.com/zone", corev1.NodeSelectorOpIn, "b", "c"))}), want: false},
		{name: "NotIn other value matches", spec: withTerms([]corev1.NodeSelectorTerm{term(req("example.com/zone", corev1.NodeSelectorOpNotIn, "b"))}), want: true},
		{name: "NotIn label value does not match", spec: withTerms([]corev1.NodeSelectorTerm{term(req("example.com/zone", corev1.NodeSelectorOpNotIn, "a"))}), want: false},
		{name: "NotIn absent label matches", spec: withTerms([]corev1.NodeSelectorTerm{term(req("example.com/missing", corev1.NodeSelectorOpNotIn, "a"))}), want: true},
		{name: "Exists matches", spec: withTerms([]corev1.NodeSelectorTerm{term(req("example.com/zone", corev1.NodeSelectorOpExists))}), want: true},
		{name: "Exists does not match", spec: withTerms([]corev1.NodeSelectorTerm{term(req("example.com/missing", corev1.NodeSelectorOpExists))}), want: false},
		{name: "DoesNotExist matches", spec: withTerms([]corev1.NodeSelectorTerm{term(req("example.com/missing", corev1.NodeSelectorOpDoesNotExist))}), want: true},
		{name: "DoesNotExist does not match", spec: withTerms([]corev1.NodeSelectorTerm{term(req("example.com/zone", corev1.NodeSelectorOpDoesNotExist))}), want: false},
		{name: "Gt matches", spec: withTerms([]corev1.NodeSelectorTerm{term(req("example.com/count", corev1.NodeSelectorOpGt, "3"))}), want: true},
		{name: "Gt does not match", spec: withTerms([]corev1.NodeSelectorTerm{term(req("example.com/count", corev1.NodeSelectorOpGt, "9"))}), want: false},
		{name: "Lt matches", spec: withTerms([]corev1.NodeSelectorTerm{term(req("example.com/count", corev1.NodeSelectorOpLt, "9"))}), want: true},
		{name: "Lt does not match", spec: withTerms([]corev1.NodeSelectorTerm{term(req("example.com/count", corev1.NodeSelectorOpLt, "3"))}), want: false},
		{name: "Gt non-numeric label", spec: withTerms([]corev1.NodeSelectorTerm{term(req("example.com/zone", corev1.NodeSelectorOpGt, "1"))}), want: false},
		{
			name: "all expressions in a term must match",
			spec: withTerms([]corev1.NodeSelectorTerm{term(
				req("example.com/zone", corev1.NodeSelectorOpIn, "a"),
				req("kubernetes.io/os", corev1.NodeSelectorOpIn, "windows"),
			)}),
			want: false,
		},
		{
			name: "terms are ORed",
			spec: withTerms([]corev1.NodeSelectorTerm{
				term(req("example.com/zone", corev1.NodeSelectorOpIn, "b")),
				term(req("example.com/zone", corev1.NodeSelectorOpIn, "a")),
			}),
			want: true,
		},
		{
			name: "matchFields metadata.name In",
			spec: withTerms([]corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{
				req("metadata.name", corev1.NodeSelectorOpIn, name),
			}}}),
			want: true,
		},
		{
			name: "matchFields metadata.name NotIn matches",
			spec: withTerms([]corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{
				req("metadata.name", corev1.NodeSelectorOpNotIn, "demo-node"),
			}}}),
			want: true,
		},
		{
			name: "matchFields metadata.name NotIn does not match",
			spec: withTerms([]corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{
				req("metadata.name", corev1.NodeSelectorOpNotIn, name),
			}}}),
			want: false,
		},
		{
			name: "matchFields unsupported field",
			spec: withTerms([]corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{
				req("metadata.namespace", corev1.NodeSelectorOpIn, "default"),
			}}}),
			want: false,
		},
		{
			name: "matchFields unsupported operator",
			spec: withTerms([]corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{
				req("metadata.name", corev1.NodeSelectorOpExists),
			}}}),
			want: false,
		},
		{
			name: "field and expression must both match",
			spec: withTerms([]corev1.NodeSelectorTerm{{
				MatchExpressions: []corev1.NodeSelectorRequirement{req("example.com/zone", corev1.NodeSelectorOpIn, "a")},
				MatchFields:      []corev1.NodeSelectorRequirement{req("metadata.name", corev1.NodeSelectorOpIn, name)},
			}}),
			want: true,
		},
		{
			name: "empty term list does not match",
			spec: withTerms([]corev1.NodeSelectorTerm{}),
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := nodeSelectorMatches(tc.spec, labels); got != tc.want {
				t.Fatalf("nodeSelectorMatches = %v, want %v", got, tc.want)
			}
		})
	}
}

// A PUT of the whole node ignores status, as in Kubernetes: the node status is
// live, so a body read a moment ago must not be refused for it.
func TestNodePutIgnoresStatus(t *testing.T) {
	srv, _ := newReviewServer(t)
	current := getSyntheticNode(t, srv)
	sent := current.DeepCopy()
	sent.ResourceVersion = ""
	sent.Labels["example.com/y"] = "2"
	sent.Status.NodeInfo.KernelVersion = "stale-kernel"
	body, err := json.Marshal(sent)
	if err != nil {
		t.Fatal(err)
	}
	rec := nodeWrite(t, srv, http.MethodPut, "/api/v1/nodes/"+nodeName(), "application/json", string(body))
	updated := decodeNodeResponse(t, rec)
	if updated.Labels["example.com/y"] != "2" {
		t.Fatalf("PUT labels = %v, want example.com/y=2", updated.Labels)
	}
	if updated.Status.NodeInfo.KernelVersion == "stale-kernel" {
		t.Fatal("PUT changed the node status")
	}
}
