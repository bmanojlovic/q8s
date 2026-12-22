package server

import (
	"net/http"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
)

func TestPersistentVolumeRBACClusterScope(t *testing.T) {
	ca := newTestCA(t)
	ts, srv, _ := newEnforceTestServer(t, ca)
	installFakePVPodman(t, &pvFakePodman{})

	createRoleBindingForTest(t, srv, "demo", "alice-admin", "ClusterRole", "admin",
		rbacv1.Subject{Kind: "User", Name: "alice"})
	alice := tlsClient(ca.issue(t, "alice", nil))
	resp := doAs(t, alice, http.MethodGet, ts.URL+"/api/v1/persistentvolumes", nil)
	requireForbidden(t, resp, `persistentvolumes is forbidden: User "alice" cannot list resource "persistentvolumes" in API group "" at the cluster scope`)

	for _, role := range []string{"view", "edit", "admin"} {
		t.Run("builtin "+role+" has no pv access", func(t *testing.T) {
			user := "user-" + role
			createClusterRoleBindingForTest(t, srv, user+"-binding", role,
				rbacv1.Subject{Kind: "User", Name: user})
			client := tlsClient(ca.issue(t, user, nil))
			resp := doAs(t, client, http.MethodGet, ts.URL+"/api/v1/persistentvolumes", nil)
			requireStatus(t, resp, http.StatusForbidden)
		})
	}

	createClusterRoleBindingForTest(t, srv, "super-admin", "cluster-admin",
		rbacv1.Subject{Kind: "User", Name: "super"})
	super := tlsClient(ca.issue(t, "super", nil))
	resp = doAs(t, super, http.MethodGet, ts.URL+"/api/v1/persistentvolumes", nil)
	requireStatus(t, resp, http.StatusOK)
}
