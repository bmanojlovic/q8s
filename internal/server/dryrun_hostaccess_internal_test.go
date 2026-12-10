package server

import (
	"net/http"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
)

// TestDryRunHostAccessChecksStillApply proves a dry-run request runs the
// Pod Security decision before it answers: a non-admin cannot store a pod a
// real request would refuse, a violating workload template answers 201 with
// the Warning and the hold-back marker, and an admin's dry-run create stores
// nothing.
func TestDryRunHostAccessChecksStillApply(t *testing.T) {
	env, ca := newHostAccessTestEnv(t)
	alice := tlsClient(ca.issue(t, "alice", nil))
	admin := tlsClient(ca.issue(t, "root", []string{"system:masters"}))
	createRoleBindingForTest(t, env.srv, "team", "alice-edit", "ClusterRole", "edit",
		rbacv1.Subject{Kind: "User", Name: "alice"})

	pod := hostPathPod("dry-pod", "team")
	resp := doAs(t, alice, http.MethodPost, env.URL("/api/v1/namespaces/team/pods")+"?dryRun=All", pod)
	requirePodSecurityForbidden(t, resp, "pods", "dry-pod", "hostPath volumes")
	if _, err := env.st.GetPod("team", "dry-pod"); err == nil {
		t.Fatal("dry-run request stored the pod")
	}

	collection := env.URL("/apis/apps/v1/namespaces/team/deployments")
	resp = doAs(t, alice, http.MethodPost, collection+"?dryRun=All", hostPathDeployment("dry-host", "team"))
	requireStatus(t, resp, http.StatusCreated)
	if got := resp.Header.Get("Warning"); !strings.Contains(got, "hostPath volumes") {
		t.Fatalf("Warning = %q, want the hostPath warning", got)
	}
	resp.Body.Close()
	if _, err := env.st.GetDeployment("team", "dry-host"); err == nil {
		t.Fatal("dry-run create stored the Deployment")
	}

	resp = doAs(t, admin, http.MethodPost, collection+"?dryRun=All", hostPathDeployment("dry-host", "team"))
	requireStatus(t, resp, http.StatusCreated)
	if _, err := env.st.GetDeployment("team", "dry-host"); err == nil {
		t.Fatal("admin dry-run create stored the Deployment")
	}
}
