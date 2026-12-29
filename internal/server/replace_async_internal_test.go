package server

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"q8s/internal/store"
	"q8s/internal/systemd"
)

func asyncReplaceDeployment(name string) *appsv1.Deployment {
	one := int32(1)
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: appsv1.DeploymentSpec{
			Replicas: &one,
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "app", Image: "example.com/app:1"}},
			}},
		},
	}
}

type asyncUnitRecorder struct {
	mu       sync.Mutex
	starts   []string
	restarts []string
}

func (r *asyncUnitRecorder) recordStart(name string, started chan<- struct{}) {
	r.mu.Lock()
	r.starts = append(r.starts, name)
	r.mu.Unlock()
	if started != nil {
		select {
		case started <- struct{}{}:
		default:
		}
	}
}

func (r *asyncUnitRecorder) recordRestart(name string) {
	r.mu.Lock()
	r.restarts = append(r.restarts, name)
	r.mu.Unlock()
}

func (r *asyncUnitRecorder) snapshot() (starts, restarts []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.starts...), append([]string(nil), r.restarts...)
}

func blockReplacementStopWait(srv *Server) (entered <-chan struct{}, release func()) {
	enteredCh := make(chan struct{}, 1)
	releaseCh := make(chan struct{})
	var once sync.Once
	srv.config.UnitState = func(string) (*systemd.UnitState, error) {
		select {
		case enteredCh <- struct{}{}:
		default:
		}
		select {
		case <-releaseCh:
			return &systemd.UnitState{Active: "inactive"}, nil
		default:
			return &systemd.UnitState{Active: "deactivating"}, nil
		}
	}
	return enteredCh, func() { once.Do(func() { close(releaseCh) }) }
}

func startAsyncTemplateReplacement(t *testing.T) (*Server, *asyncUnitRecorder, <-chan struct{}, func()) {
	t.Helper()
	st, srv := newReplicaTestServer(t)
	created, err := st.CreateDeployment(asyncReplaceDeployment("web"))
	if err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}
	srv.generateDeploymentQuadlets(created)
	recordPodmanCommand(t)

	oldAsync := replaceInstanceAsync
	replaceInstanceAsync = true
	t.Cleanup(func() { replaceInstanceAsync = oldAsync })

	entered, release := blockReplacementStopWait(srv)
	t.Cleanup(release)
	rec := &asyncUnitRecorder{}
	started := make(chan struct{}, 1)
	srv.startUnitHook = func(name string) { rec.recordStart(name, started) }
	srv.restartUnitHook = func(name string) { rec.recordRestart(name) }

	response := patchDeploymentBody(t, srv, "web",
		`{"spec":{"template":{"spec":{"containers":[{"name":"app","image":"example.com/app:2"}]}}}}`)
	if response.Code != http.StatusOK {
		t.Fatalf("patch status = %d, body %s", response.Code, response.Body.String())
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("replacement did not reach the stop wait")
	}
	return srv, rec, started, release
}

// finishRejectedReplacement holds the Namespace lock while the stop wait ends,
// so the replacement's second phase is known to have reached the lock before
// the wait for it to finish starts.
func finishRejectedReplacement(t *testing.T, srv *Server, release func()) {
	t.Helper()
	const ns = "default"
	key := objectLockKey("Namespace", "", ns)
	unlockNS := srv.lockObject("Namespace", "", ns)
	defer unlockNS()
	release()
	waitForObjectLockRefs(t, srv, key, 2)
	unlockNS()
	eventually(t, "replacement goroutine to release its locks", func() bool {
		return srv.objLocks.refs(key) == 0
	})
}

func deleteDeploymentViaAPI(t *testing.T, srv *Server, name string) {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodDelete, "/apis/apps/v1/namespaces/default/deployments/"+name, nil)
	srv.handleDeployments(rec, req, "default", name)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete deployment status = %d, body %s", rec.Code, rec.Body.String())
	}
}

func TestAsyncDeploymentReplacementStartsWhenStillWanted(t *testing.T) {
	srv, rec, started, release := startAsyncTemplateReplacement(t)
	release()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("replacement did not start any unit")
	}
	key := objectLockKey("Namespace", "", "default")
	eventually(t, "replacement goroutine to release its locks", func() bool {
		return srv.objLocks.refs(key) == 0
	})
	starts, restarts := rec.snapshot()
	if !hasCall(starts, "default_web-0.service") {
		t.Errorf("replacement did not start default_web-0.service, starts %v", starts)
	}
	if len(restarts) != 0 {
		t.Errorf("replacement restarted units instead of starting them: %v", restarts)
	}
}

func TestAsyncDeploymentReplacementSkipsStartAfterDeploymentDelete(t *testing.T) {
	srv, rec, _, release := startAsyncTemplateReplacement(t)
	deleteDeploymentViaAPI(t, srv, "web")
	finishRejectedReplacement(t, srv, release)
	starts, restarts := rec.snapshot()
	if len(starts) != 0 || len(restarts) != 0 {
		t.Errorf("replacement touched units after Deployment delete: starts %v restarts %v", starts, restarts)
	}
}

func TestAsyncDeploymentReplacementSkipsStartAfterScaleToZero(t *testing.T) {
	srv, rec, _, release := startAsyncTemplateReplacement(t)
	response := patchDeploymentBody(t, srv, "web", `{"spec":{"replicas":0}}`)
	if response.Code != http.StatusOK {
		t.Fatalf("scale patch status = %d, body %s", response.Code, response.Body.String())
	}
	finishRejectedReplacement(t, srv, release)
	starts, restarts := rec.snapshot()
	if len(starts) != 0 || len(restarts) != 0 {
		t.Errorf("replacement touched units after scale to zero: starts %v restarts %v", starts, restarts)
	}
}

func TestAsyncDeploymentReplacementSkipsStartAfterNamespaceDelete(t *testing.T) {
	srv, rec, _, release := startAsyncTemplateReplacement(t)
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodDelete, "/api/v1/namespaces/default", nil)
	srv.handleNamespaceDelete(response, request, "default")
	if response.Code != http.StatusOK {
		t.Fatalf("namespace delete status = %d, body %s", response.Code, response.Body.String())
	}
	finishRejectedReplacement(t, srv, release)
	starts, restarts := rec.snapshot()
	if len(starts) != 0 || len(restarts) != 0 {
		t.Errorf("replacement touched units after Namespace delete: starts %v restarts %v", starts, restarts)
	}
}

func TestRecreateDeploymentReplicaRechecksDeploymentAfterStopWait(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, st *store.Store)
	}{
		{
			name: "scaled to zero",
			mutate: func(t *testing.T, st *store.Store) {
				dep, err := st.GetDeployment("default", "web")
				if err != nil {
					t.Fatalf("GetDeployment: %v", err)
				}
				zero := int32(0)
				dep.Spec.Replicas = &zero
				if _, err := st.UpdateDeployment(dep); err != nil {
					t.Fatalf("UpdateDeployment: %v", err)
				}
			},
		},
		{
			name: "deployment deleted",
			mutate: func(t *testing.T, st *store.Store) {
				if err := st.DeleteDeployment("default", "web"); err != nil {
					t.Fatalf("DeleteDeployment: %v", err)
				}
			},
		},
		{
			name: "deployment replaced with new UID",
			mutate: func(t *testing.T, st *store.Store) {
				if err := st.DeleteDeployment("default", "web"); err != nil {
					t.Fatalf("DeleteDeployment: %v", err)
				}
				if _, err := st.CreateDeployment(asyncReplaceDeployment("web")); err != nil {
					t.Fatalf("CreateDeployment: %v", err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, srv := newReplicaTestServer(t)
			created, err := st.CreateDeployment(podShapeDeployment("web", 1))
			if err != nil {
				t.Fatalf("CreateDeployment: %v", err)
			}
			srv.generateDeploymentQuadlets(created)
			recordPodmanCommand(t)

			entered, release := blockReplacementStopWait(srv)
			t.Cleanup(release)
			rec := &asyncUnitRecorder{}
			srv.startUnitHook = func(name string) { rec.recordStart(name, nil) }
			srv.restartUnitHook = func(name string) { rec.recordRestart(name) }

			done := make(chan error, 1)
			go func() {
				_, err := srv.deletePodForAPI("default", "web-0", nil)
				done <- err
			}()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("recreate did not reach the stop wait")
			}
			tc.mutate(t, st)
			release()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("deletePodForAPI: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("deletePodForAPI did not return")
			}
			starts, restarts := rec.snapshot()
			if len(starts) != 0 || len(restarts) != 0 {
				t.Errorf("recreate touched units after Deployment changed: starts %v restarts %v", starts, restarts)
			}
		})
	}
}
