package server

import (
	"net/http"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
)

// TestDryRunHostAccessChecksStillApply proves a dry-run request runs the
// admission-style checks before it answers: a non-admin cannot use dryRun=All
// to learn that a host-access Deployment would be accepted, and an admin's
// dry-run create stores nothing.
func TestDryRunHostAccessChecksStillApply(t *testing.T) {
	env, ca := newHostAccessTestEnv(t)
	alice := tlsClient(ca.issue(t, "alice", nil))
	admin := tlsClient(ca.issue(t, "root", []string{"system:masters"}))
	createRoleBindingForTest(t, env.srv, "team", "alice-edit", "ClusterRole", "edit",
		rbacv1.Subject{Kind: "User", Name: "alice"})

	collection := env.URL("/apis/apps/v1/namespaces/team/deployments")
	resp := doAs(t, alice, http.MethodPost, collection+"?dryRun=All", hostPathDeployment("dry-host", "team"))
	requireHostAccessForbidden(t, resp, "dry-host", "spec.volumes[0].hostPath")

	resp = doAs(t, admin, http.MethodPost, collection+"?dryRun=All", hostPathDeployment("dry-host", "team"))
	requireStatus(t, resp, http.StatusCreated)
	if _, err := env.st.GetDeployment("team", "dry-host"); err == nil {
		t.Fatal("admin dry-run create stored the Deployment")
	}
}
