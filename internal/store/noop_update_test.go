package store_test

import (
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"q8s/internal/store"
	"q8s/internal/traefik"
)

// noopTypedUpdateUnchanged fails when update changes the store's resourceVersion,
// the object's resourceVersion or wakes a Change waiter. wantRV is the
// resourceVersion of the stored object before the update.
func noopTypedUpdateUnchanged(t *testing.T, st *store.Store, wantRV string, update func() (string, error)) {
	t.Helper()
	storeRV := st.ResourceVersion()
	changed := st.Changed()
	gotRV, err := update()
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if gotRV != wantRV {
		t.Errorf("resourceVersion = %q, want the stored %q", gotRV, wantRV)
	}
	if got := st.ResourceVersion(); got != storeRV {
		t.Errorf("store resourceVersion = %d, want %d", got, storeRV)
	}
	select {
	case <-changed:
		t.Error("unchanged update woke watchers")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestIdenticalTypedUpdatesDoNotBumpResourceVersion(t *testing.T) {
	st := newStore(t)

	t.Run("ConfigMap", func(t *testing.T) {
		created, err := st.CreateConfigMap(&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "cm", Namespace: "default"},
			Data:       map[string]string{"a": "1"},
		})
		if err != nil {
			t.Fatal(err)
		}
		noopTypedUpdateUnchanged(t, st, created.ResourceVersion, func() (string, error) {
			stored, err := st.GetConfigMap("default", "cm")
			if err != nil {
				return "", err
			}
			updated, err := st.UpdateConfigMap(stored)
			if err != nil {
				return "", err
			}
			return updated.ResourceVersion, nil
		})
	})

	t.Run("ConfigMapEmptyData", func(t *testing.T) {
		created, err := st.CreateConfigMap(&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "empty", Namespace: "default"},
		})
		if err != nil {
			t.Fatal(err)
		}
		noopTypedUpdateUnchanged(t, st, created.ResourceVersion, func() (string, error) {
			updated, err := st.UpdateConfigMap(&corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "empty", Namespace: "default"},
				Data:       map[string]string{},
			})
			if err != nil {
				return "", err
			}
			return updated.ResourceVersion, nil
		})
	})

	t.Run("Secret", func(t *testing.T) {
		created, err := st.CreateSecret(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "sec", Namespace: "default"},
			Data:       map[string][]byte{"a": []byte("1")},
		})
		if err != nil {
			t.Fatal(err)
		}
		noopTypedUpdateUnchanged(t, st, created.ResourceVersion, func() (string, error) {
			stored, err := st.GetSecret("default", "sec")
			if err != nil {
				return "", err
			}
			updated, err := st.UpdateSecret(stored)
			if err != nil {
				return "", err
			}
			return updated.ResourceVersion, nil
		})
	})

	t.Run("Service", func(t *testing.T) {
		created, err := st.CreateService(&corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "default"},
			Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 80}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		noopTypedUpdateUnchanged(t, st, created.ResourceVersion, func() (string, error) {
			stored, err := st.GetService("default", "svc")
			if err != nil {
				return "", err
			}
			updated, err := st.UpdateService(stored)
			if err != nil {
				return "", err
			}
			return updated.ResourceVersion, nil
		})
	})

	t.Run("Deployment", func(t *testing.T) {
		created, err := st.CreateDeployment(&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "dep", Namespace: "default"},
			Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "demo-app:1"}}},
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		noopTypedUpdateUnchanged(t, st, created.ResourceVersion, func() (string, error) {
			stored, err := st.GetDeployment("default", "dep")
			if err != nil {
				return "", err
			}
			updated, err := st.UpdateDeployment(stored)
			if err != nil {
				return "", err
			}
			if updated.Generation != stored.Generation {
				t.Errorf("generation = %d, want %d", updated.Generation, stored.Generation)
			}
			return updated.ResourceVersion, nil
		})
	})

	t.Run("Namespace", func(t *testing.T) {
		created, err := st.CreateNamespace(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "noop-ns"}})
		if err != nil {
			t.Fatal(err)
		}
		noopTypedUpdateUnchanged(t, st, created.ResourceVersion, func() (string, error) {
			stored, err := st.GetNamespace("noop-ns")
			if err != nil {
				return "", err
			}
			updated, err := st.UpdateNamespace(stored)
			if err != nil {
				return "", err
			}
			return updated.ResourceVersion, nil
		})
	})

	t.Run("Pod", func(t *testing.T) {
		created, err := st.CreatePod(makePod("default", "noop-pod", "demo-app:1"))
		if err != nil {
			t.Fatal(err)
		}
		noopTypedUpdateUnchanged(t, st, created.ResourceVersion, func() (string, error) {
			stored, err := st.GetPod("default", "noop-pod")
			if err != nil {
				return "", err
			}
			updated, err := st.UpdatePod(stored)
			if err != nil {
				return "", err
			}
			return updated.ResourceVersion, nil
		})
	})

	t.Run("PVC", func(t *testing.T) {
		created, err := st.CreatePVC(&corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "default"},
		})
		if err != nil {
			t.Fatal(err)
		}
		noopTypedUpdateUnchanged(t, st, created.ResourceVersion, func() (string, error) {
			stored, err := st.GetPVC("default", "claim")
			if err != nil {
				return "", err
			}
			updated, err := st.UpdatePVC(stored)
			if err != nil {
				return "", err
			}
			return updated.ResourceVersion, nil
		})
	})

	t.Run("ServiceAccount", func(t *testing.T) {
		created, err := st.CreateServiceAccount(&corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{Name: "sa", Namespace: "default"},
		})
		if err != nil {
			t.Fatal(err)
		}
		noopTypedUpdateUnchanged(t, st, created.ResourceVersion, func() (string, error) {
			stored, err := st.GetServiceAccount("default", "sa")
			if err != nil {
				return "", err
			}
			updated, err := st.UpdateServiceAccount(stored)
			if err != nil {
				return "", err
			}
			return updated.ResourceVersion, nil
		})
	})

	t.Run("Job", func(t *testing.T) {
		created, err := st.CreateJob(makeJob("default", "noop-job"))
		if err != nil {
			t.Fatal(err)
		}
		noopTypedUpdateUnchanged(t, st, created.ResourceVersion, func() (string, error) {
			stored, err := st.GetJob("default", "noop-job")
			if err != nil {
				return "", err
			}
			updated, err := st.UpdateJob(stored)
			if err != nil {
				return "", err
			}
			return updated.ResourceVersion, nil
		})
	})

	t.Run("CronJob", func(t *testing.T) {
		created, err := st.CreateCronJob(makeCronJob("default", "noop-cron", "0 * * * *"))
		if err != nil {
			t.Fatal(err)
		}
		noopTypedUpdateUnchanged(t, st, created.ResourceVersion, func() (string, error) {
			stored, err := st.GetCronJob("default", "noop-cron")
			if err != nil {
				return "", err
			}
			updated, err := st.UpdateCronJob(stored)
			if err != nil {
				return "", err
			}
			return updated.ResourceVersion, nil
		})
	})

	t.Run("Ingress", func(t *testing.T) {
		created, err := st.CreateIngress(&networkingv1.Ingress{
			ObjectMeta: metav1.ObjectMeta{Name: "ing", Namespace: "default"},
		})
		if err != nil {
			t.Fatal(err)
		}
		noopTypedUpdateUnchanged(t, st, created.ResourceVersion, func() (string, error) {
			stored, err := st.GetIngress("default", "ing")
			if err != nil {
				return "", err
			}
			updated, err := st.UpdateIngress(stored)
			if err != nil {
				return "", err
			}
			return updated.ResourceVersion, nil
		})
	})

	t.Run("Middleware", func(t *testing.T) {
		created, err := st.CreateMiddleware(&traefik.Middleware{
			ObjectMeta: metav1.ObjectMeta{Name: "mw", Namespace: "default"},
		})
		if err != nil {
			t.Fatal(err)
		}
		noopTypedUpdateUnchanged(t, st, created.ResourceVersion, func() (string, error) {
			stored, err := st.GetMiddleware("default", "mw")
			if err != nil {
				return "", err
			}
			updated, err := st.UpdateMiddleware(stored)
			if err != nil {
				return "", err
			}
			return updated.ResourceVersion, nil
		})
	})

	t.Run("TLSOption", func(t *testing.T) {
		created, err := st.CreateTLSOption(&traefik.TLSOption{
			ObjectMeta: metav1.ObjectMeta{Name: "opt", Namespace: "default"},
		})
		if err != nil {
			t.Fatal(err)
		}
		noopTypedUpdateUnchanged(t, st, created.ResourceVersion, func() (string, error) {
			stored, err := st.GetTLSOption("default", "opt")
			if err != nil {
				return "", err
			}
			updated, err := st.UpdateTLSOption(stored)
			if err != nil {
				return "", err
			}
			return updated.ResourceVersion, nil
		})
	})

	t.Run("IngressRouteTCP", func(t *testing.T) {
		created, err := st.CreateIngressRouteTCP(&traefik.IngressRouteTCP{
			ObjectMeta: metav1.ObjectMeta{Name: "tcp", Namespace: "default"},
		})
		if err != nil {
			t.Fatal(err)
		}
		noopTypedUpdateUnchanged(t, st, created.ResourceVersion, func() (string, error) {
			stored, err := st.GetIngressRouteTCP("default", "tcp")
			if err != nil {
				return "", err
			}
			updated, err := st.UpdateIngressRouteTCP(stored)
			if err != nil {
				return "", err
			}
			return updated.ResourceVersion, nil
		})
	})

	t.Run("Role", func(t *testing.T) {
		created, err := st.CreateRole(&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "role", Namespace: "default"}})
		if err != nil {
			t.Fatal(err)
		}
		noopTypedUpdateUnchanged(t, st, created.ResourceVersion, func() (string, error) {
			stored, err := st.GetRole("default", "role")
			if err != nil {
				return "", err
			}
			updated, err := st.UpdateRole(stored)
			if err != nil {
				return "", err
			}
			return updated.ResourceVersion, nil
		})
	})

	t.Run("RoleBinding", func(t *testing.T) {
		created, err := st.CreateRoleBinding(&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "rb", Namespace: "default"}})
		if err != nil {
			t.Fatal(err)
		}
		noopTypedUpdateUnchanged(t, st, created.ResourceVersion, func() (string, error) {
			stored, err := st.GetRoleBinding("default", "rb")
			if err != nil {
				return "", err
			}
			updated, err := st.UpdateRoleBinding(stored)
			if err != nil {
				return "", err
			}
			return updated.ResourceVersion, nil
		})
	})

	t.Run("ClusterRole", func(t *testing.T) {
		created, err := st.CreateClusterRole(&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "crole"}})
		if err != nil {
			t.Fatal(err)
		}
		noopTypedUpdateUnchanged(t, st, created.ResourceVersion, func() (string, error) {
			stored, err := st.GetClusterRole("crole")
			if err != nil {
				return "", err
			}
			updated, err := st.UpdateClusterRole(stored)
			if err != nil {
				return "", err
			}
			return updated.ResourceVersion, nil
		})
	})

	t.Run("ClusterRoleBinding", func(t *testing.T) {
		created, err := st.CreateClusterRoleBinding(&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "crb"}})
		if err != nil {
			t.Fatal(err)
		}
		noopTypedUpdateUnchanged(t, st, created.ResourceVersion, func() (string, error) {
			stored, err := st.GetClusterRoleBinding("crb")
			if err != nil {
				return "", err
			}
			updated, err := st.UpdateClusterRoleBinding(stored)
			if err != nil {
				return "", err
			}
			return updated.ResourceVersion, nil
		})
	})
}

func TestRealChangesStillBumpResourceVersion(t *testing.T) {
	st := newStore(t)

	cm, err := st.CreateConfigMap(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "changed", Namespace: "default"},
		Data:       map[string]string{"a": "1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	changed := st.Changed()
	updated, err := st.UpdateConfigMap(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "changed", Namespace: "default"},
		Data:       map[string]string{"a": "2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.ResourceVersion == cm.ResourceVersion {
		t.Fatalf("real change kept resourceVersion %q", updated.ResourceVersion)
	}
	select {
	case <-changed:
	case <-time.After(time.Second):
		t.Fatal("real change did not wake watchers")
	}

	dep, err := st.CreateDeployment(&appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "dep", Namespace: "default"},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "demo-app:1"}}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	changedDep := dep.DeepCopy()
	changedDep.Spec.Template.Spec.Containers[0].Image = "demo-app:2"
	updatedDep, err := st.UpdateDeployment(changedDep)
	if err != nil {
		t.Fatal(err)
	}
	if updatedDep.ResourceVersion == dep.ResourceVersion {
		t.Error("deployment spec change kept resourceVersion")
	}
	if updatedDep.Generation != dep.Generation+1 {
		t.Errorf("generation = %d, want %d", updatedDep.Generation, dep.Generation+1)
	}
}

func TestJobStatusUpdatesKeepQuietWhenUnchanged(t *testing.T) {
	st := newStore(t)
	job, err := st.CreateJob(makeJob("default", "status-job"))
	if err != nil {
		t.Fatal(err)
	}
	noopTypedUpdateUnchanged(t, st, job.ResourceVersion, func() (string, error) {
		st.UpdateJobStatus("default", "status-job", 0, 0, 0)
		got, err := st.GetJob("default", "status-job")
		if err != nil {
			return "", err
		}
		return got.ResourceVersion, nil
	})
	// The same start time twice, and the same counts twice.
	start := time.Unix(1700000000, 0).UTC()
	if _, err := st.GetJob("default", "status-job"); err != nil {
		t.Fatal(err)
	}
	st.UpdateJobTimes("default", "status-job", start, time.Time{})
	got, err := st.GetJob("default", "status-job")
	if err != nil {
		t.Fatal(err)
	}
	noopTypedUpdateUnchanged(t, st, got.ResourceVersion, func() (string, error) {
		st.UpdateJobTimes("default", "status-job", start, time.Time{})
		again, err := st.GetJob("default", "status-job")
		if err != nil {
			return "", err
		}
		return again.ResourceVersion, nil
	})
}

func TestDeploymentStatusUpdateKeepsQuietWhenUnchanged(t *testing.T) {
	st := newStore(t)
	if _, err := st.CreateDeployment(&appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "dep", Namespace: "default"},
	}); err != nil {
		t.Fatal(err)
	}
	st.UpdateDeploymentStatus("default", "dep", 0)
	settled, err := st.GetDeployment("default", "dep")
	if err != nil {
		t.Fatal(err)
	}
	noopTypedUpdateUnchanged(t, st, settled.ResourceVersion, func() (string, error) {
		st.UpdateDeploymentStatus("default", "dep", 0)
		got, err := st.GetDeployment("default", "dep")
		if err != nil {
			return "", err
		}
		return got.ResourceVersion, nil
	})
}
