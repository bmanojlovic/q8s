package server

import (
	"net/http"
	"testing"
)

// customRBACCRD is the CRD the RBAC checks create before granting access to
// its custom resources.
func customRBACCRD() map[string]interface{} {
	return map[string]interface{}{
		"apiVersion": "apiextensions.k8s.io/v1",
		"kind":       "CustomResourceDefinition",
		"metadata":   map[string]interface{}{"name": "widgets.ha.k6s.io"},
		"spec": map[string]interface{}{
			"group": "ha.k6s.io",
			"scope": "Namespaced",
			"names": map[string]interface{}{
				"plural":   "widgets",
				"singular": "widget",
				"kind":     "Widget",
				"listKind": "WidgetList",
			},
			"versions": []interface{}{map[string]interface{}{
				"name":         "v1alpha1",
				"served":       true,
				"storage":      true,
				"subresources": map[string]interface{}{"status": map[string]interface{}{}},
			}},
		},
	}
}

func customRBACWidget() map[string]interface{} {
	return map[string]interface{}{
		"apiVersion": "ha.k6s.io/v1alpha1",
		"kind":       "Widget",
		"metadata":   map[string]interface{}{"name": "demo", "namespace": "default"},
		"spec":       map[string]interface{}{"replicas": float64(1)},
	}
}

func TestCustomResourceRBAC(t *testing.T) {
	ca := newTestCA(t)
	ts, _, _ := newEnforceTestServer(t, ca)
	admin := tlsClient(ca.issue(t, "admin", []string{"system:masters"}))
	alice := tlsClient(ca.issue(t, "alice", nil))
	bob := tlsClient(ca.issue(t, "bob", nil))
	operator := tlsClient(ca.issue(t, "operator", []string{"system:serviceaccounts"}))

	resp := doAs(t, admin, http.MethodPost, ts.URL+"/apis/apiextensions.k8s.io/v1/customresourcedefinitions", customRBACCRD())
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create CRD: %d %v", resp.StatusCode, statusBody(t, resp))
	}
	resp.Body.Close()
	resp = doAs(t, admin, http.MethodPost, ts.URL+"/apis/ha.k6s.io/v1alpha1/namespaces/default/widgets", customRBACWidget())
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create widget: %d %v", resp.StatusCode, statusBody(t, resp))
	}
	resp.Body.Close()

	widgetURL := ts.URL + "/apis/ha.k6s.io/v1alpha1/namespaces/default/widgets/demo"
	collectionURL := ts.URL + "/apis/ha.k6s.io/v1alpha1/namespaces/default/widgets"

	// No role: denied.
	resp = doAs(t, alice, http.MethodGet, widgetURL, nil)
	requireStatus(t, resp, http.StatusForbidden)

	// The built-in view role does not include custom resources.
	resp = doAs(t, admin, http.MethodPost, ts.URL+"/apis/rbac.authorization.k8s.io/v1/clusterrolebindings", map[string]interface{}{
		"apiVersion": "rbac.authorization.k8s.io/v1",
		"kind":       "ClusterRoleBinding",
		"metadata":   map[string]interface{}{"name": "bob-view"},
		"roleRef":    map[string]interface{}{"apiGroup": "rbac.authorization.k8s.io", "kind": "ClusterRole", "name": "view"},
		"subjects":   []interface{}{map[string]interface{}{"kind": "User", "name": "bob"}},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create view binding: %d %v", resp.StatusCode, statusBody(t, resp))
	}
	resp.Body.Close()
	resp = doAs(t, bob, http.MethodGet, widgetURL, nil)
	requireStatus(t, resp, http.StatusForbidden)

	// A Role naming the custom group and resource grants get/list.
	resp = doAs(t, admin, http.MethodPost, ts.URL+"/apis/rbac.authorization.k8s.io/v1/namespaces/default/roles", map[string]interface{}{
		"apiVersion": "rbac.authorization.k8s.io/v1",
		"kind":       "Role",
		"metadata":   map[string]interface{}{"name": "widget-reader", "namespace": "default"},
		"rules": []interface{}{map[string]interface{}{
			"apiGroups": []interface{}{"ha.k6s.io"},
			"resources": []interface{}{"widgets"},
			"verbs":     []interface{}{"get", "list"},
		}},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create role: %d %v", resp.StatusCode, statusBody(t, resp))
	}
	resp.Body.Close()
	resp = doAs(t, admin, http.MethodPost, ts.URL+"/apis/rbac.authorization.k8s.io/v1/namespaces/default/rolebindings", map[string]interface{}{
		"apiVersion": "rbac.authorization.k8s.io/v1",
		"kind":       "RoleBinding",
		"metadata":   map[string]interface{}{"name": "alice-widget-reader", "namespace": "default"},
		"roleRef":    map[string]interface{}{"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": "widget-reader"},
		"subjects":   []interface{}{map[string]interface{}{"kind": "User", "name": "alice"}},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create rolebinding: %d %v", resp.StatusCode, statusBody(t, resp))
	}
	resp.Body.Close()

	resp = doAs(t, alice, http.MethodGet, widgetURL, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("alice get after role: %d %v", resp.StatusCode, statusBody(t, resp))
	}
	resp.Body.Close()
	resp = doAs(t, alice, http.MethodGet, collectionURL, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("alice list after role: %d %v", resp.StatusCode, statusBody(t, resp))
	}
	resp.Body.Close()

	// The role does not grant create.
	resp = doAs(t, alice, http.MethodPost, collectionURL, customRBACWidget())
	requireStatus(t, resp, http.StatusForbidden)

	// A widgets/status rule is needed for the status subresource.
	resp = doAs(t, alice, http.MethodPatch, widgetURL+"/status", map[string]interface{}{
		"status": map[string]interface{}{"ready": true},
	})
	requireStatus(t, resp, http.StatusForbidden)
	resp = doAs(t, admin, http.MethodPost, ts.URL+"/apis/rbac.authorization.k8s.io/v1/namespaces/default/roles", map[string]interface{}{
		"apiVersion": "rbac.authorization.k8s.io/v1",
		"kind":       "Role",
		"metadata":   map[string]interface{}{"name": "widget-status", "namespace": "default"},
		"rules": []interface{}{map[string]interface{}{
			"apiGroups": []interface{}{"ha.k6s.io"},
			"resources": []interface{}{"widgets/status"},
			"verbs":     []interface{}{"get", "update", "patch"},
		}},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status role: %d %v", resp.StatusCode, statusBody(t, resp))
	}
	resp.Body.Close()
	resp = doAs(t, admin, http.MethodPost, ts.URL+"/apis/rbac.authorization.k8s.io/v1/namespaces/default/rolebindings", map[string]interface{}{
		"apiVersion": "rbac.authorization.k8s.io/v1",
		"kind":       "RoleBinding",
		"metadata":   map[string]interface{}{"name": "alice-widget-status", "namespace": "default"},
		"roleRef":    map[string]interface{}{"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": "widget-status"},
		"subjects":   []interface{}{map[string]interface{}{"kind": "User", "name": "alice"}},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status rolebinding: %d %v", resp.StatusCode, statusBody(t, resp))
	}
	resp.Body.Close()
	resp = doAs(t, alice, http.MethodPatch, widgetURL+"/status", map[string]interface{}{
		"status": map[string]interface{}{"ready": true},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("alice status patch after role: %d %v", resp.StatusCode, statusBody(t, resp))
	}
	resp.Body.Close()

	// A group subject used by ServiceAccount certificates grants the same
	// access. The auth middleware validates real ServiceAccount certificates
	// separately; this covers the authorizer's group matching.
	resp = doAs(t, admin, http.MethodPost, ts.URL+"/apis/rbac.authorization.k8s.io/v1/namespaces/default/rolebindings", map[string]interface{}{
		"apiVersion": "rbac.authorization.k8s.io/v1",
		"kind":       "RoleBinding",
		"metadata":   map[string]interface{}{"name": "operator-widget-reader", "namespace": "default"},
		"roleRef":    map[string]interface{}{"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": "widget-reader"},
		"subjects":   []interface{}{map[string]interface{}{"kind": "Group", "name": "system:serviceaccounts"}},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create serviceaccount binding: %d %v", resp.StatusCode, statusBody(t, resp))
	}
	resp.Body.Close()
	resp = doAs(t, operator, http.MethodGet, widgetURL, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("service account group get after role: %d", resp.StatusCode)
	}
	resp.Body.Close()
}

// customRBACClusterCRD is a cluster-scoped CRD used to check that only
// ClusterRoleBindings grant access to its objects.
func customRBACClusterCRD() map[string]interface{} {
	crd := customRBACCRD()
	crd["metadata"] = map[string]interface{}{"name": "gadgets.ha.k6s.io"}
	spec := crd["spec"].(map[string]interface{})
	spec["scope"] = "Cluster"
	names := spec["names"].(map[string]interface{})
	names["plural"] = "gadgets"
	names["singular"] = "gadget"
	names["kind"] = "Gadget"
	names["listKind"] = "GadgetList"
	return crd
}

func customRBACClusterGadget() map[string]interface{} {
	return map[string]interface{}{
		"apiVersion": "ha.k6s.io/v1alpha1",
		"kind":       "Gadget",
		"metadata":   map[string]interface{}{"name": "demo"},
		"spec":       map[string]interface{}{"size": float64(1)},
	}
}

func TestClusterScopedCustomResourceRBAC(t *testing.T) {
	ca := newTestCA(t)
	ts, _, _ := newEnforceTestServer(t, ca)
	admin := tlsClient(ca.issue(t, "admin", []string{"system:masters"}))
	alice := tlsClient(ca.issue(t, "alice", nil))

	resp := doAs(t, admin, http.MethodPost, ts.URL+"/apis/apiextensions.k8s.io/v1/customresourcedefinitions", customRBACClusterCRD())
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create cluster CRD: %d %v", resp.StatusCode, statusBody(t, resp))
	}
	resp.Body.Close()
	collectionURL := ts.URL + "/apis/ha.k6s.io/v1alpha1/gadgets"
	resp = doAs(t, admin, http.MethodPost, collectionURL, customRBACClusterGadget())
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create cluster gadget: %d %v", resp.StatusCode, statusBody(t, resp))
	}
	resp.Body.Close()
	gadgetURL := collectionURL + "/demo"

	// No binding: denied.
	requireStatus(t, doAs(t, alice, http.MethodGet, gadgetURL, nil), http.StatusForbidden)

	// A ClusterRole with the right rules, bound with a RoleBinding, does not
	// grant a cluster-scoped request.
	resp = doAs(t, admin, http.MethodPost, ts.URL+"/apis/rbac.authorization.k8s.io/v1/clusterroles", map[string]interface{}{
		"apiVersion": "rbac.authorization.k8s.io/v1",
		"kind":       "ClusterRole",
		"metadata":   map[string]interface{}{"name": "gadget-reader"},
		"rules": []interface{}{map[string]interface{}{
			"apiGroups": []interface{}{"ha.k6s.io"},
			"resources": []interface{}{"gadgets"},
			"verbs":     []interface{}{"get", "list"},
		}},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create gadget clusterrole: %d %v", resp.StatusCode, statusBody(t, resp))
	}
	resp.Body.Close()
	resp = doAs(t, admin, http.MethodPost, ts.URL+"/apis/rbac.authorization.k8s.io/v1/namespaces/default/rolebindings", map[string]interface{}{
		"apiVersion": "rbac.authorization.k8s.io/v1",
		"kind":       "RoleBinding",
		"metadata":   map[string]interface{}{"name": "alice-gadget-reader", "namespace": "default"},
		"roleRef":    map[string]interface{}{"apiGroup": "rbac.authorization.k8s.io", "kind": "ClusterRole", "name": "gadget-reader"},
		"subjects":   []interface{}{map[string]interface{}{"kind": "User", "name": "alice"}},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create gadget rolebinding: %d %v", resp.StatusCode, statusBody(t, resp))
	}
	resp.Body.Close()
	requireStatus(t, doAs(t, alice, http.MethodGet, gadgetURL, nil), http.StatusForbidden)

	// A ClusterRoleBinding grants it.
	resp = doAs(t, admin, http.MethodPost, ts.URL+"/apis/rbac.authorization.k8s.io/v1/clusterrolebindings", map[string]interface{}{
		"apiVersion": "rbac.authorization.k8s.io/v1",
		"kind":       "ClusterRoleBinding",
		"metadata":   map[string]interface{}{"name": "alice-gadget-reader"},
		"roleRef":    map[string]interface{}{"apiGroup": "rbac.authorization.k8s.io", "kind": "ClusterRole", "name": "gadget-reader"},
		"subjects":   []interface{}{map[string]interface{}{"kind": "User", "name": "alice"}},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create gadget clusterrolebinding: %d %v", resp.StatusCode, statusBody(t, resp))
	}
	resp.Body.Close()
	resp = doAs(t, alice, http.MethodGet, gadgetURL, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("alice get after clusterrolebinding: %d %v", resp.StatusCode, statusBody(t, resp))
	}
	resp.Body.Close()
	resp = doAs(t, alice, http.MethodGet, collectionURL, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("alice list after clusterrolebinding: %d %v", resp.StatusCode, statusBody(t, resp))
	}
	resp.Body.Close()
}
