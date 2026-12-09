package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"q8s/internal/store"
)

func addProjectedCredentialPod(t *testing.T, st *store.Store, namespace, name, serviceAccount string, tokenProjected bool) {
	t.Helper()
	automount := false
	spec := corev1.PodSpec{
		ServiceAccountName:           serviceAccount,
		AutomountServiceAccountToken: &automount,
		Containers:                   []corev1.Container{{Name: "app", Image: "example.com/app:latest"}},
	}
	if tokenProjected {
		spec.Volumes = []corev1.Volume{{
			Name: "kube-api-access",
			VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
				Sources: []corev1.VolumeProjection{{
					ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "token"},
				}},
			}},
		}}
	}
	_, err := st.CreatePod(&corev1.Pod{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec:       spec,
	})
	if err != nil {
		t.Fatalf("create pod %s/%s: %v", namespace, name, err)
	}
}

func TestCredentialIssuedForProjectedServiceAccountToken(t *testing.T) {
	st := store.New()
	addWorkloadServiceAccount(t, st, "demo", "worker")
	addProjectedCredentialPod(t, st, "demo", "web", "worker", true)
	srv, _ := workloadTestServer(t, st, fakePeerResolver{})

	data, err := srv.credentialForLabels(workloadPodLabels("demo", "web"))
	if err != nil {
		t.Fatalf("credentialForLabels: %v", err)
	}
	if len(data) == 0 {
		t.Fatal("credential is empty")
	}
}

func TestAutomountFalseWithoutTokenSourceStillRefused(t *testing.T) {
	st := store.New()
	addWorkloadServiceAccount(t, st, "demo", "worker")
	addProjectedCredentialPod(t, st, "demo", "web", "worker", false)
	srv, _ := workloadTestServer(t, st, fakePeerResolver{})

	_, err := srv.credentialForLabels(workloadPodLabels("demo", "web"))
	if err == nil || !strings.Contains(err.Error(), "disables service account credentials") {
		t.Fatalf("credentialForLabels error = %v, want a refusal", err)
	}
}

func TestWorkloadServiceAccountAcceptsTokenProjection(t *testing.T) {
	automount := false
	withToken := &corev1.PodSpec{
		ServiceAccountName:           "worker",
		AutomountServiceAccountToken: &automount,
		Volumes: []corev1.Volume{{
			VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
				Sources: []corev1.VolumeProjection{{
					ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "token"},
				}},
			}},
		}},
	}
	if sa, ok := workloadServiceAccount(withToken); !ok || sa != "worker" {
		t.Fatalf("workloadServiceAccount(token projection) = %q, %v", sa, ok)
	}
	withoutToken := withToken.DeepCopy()
	withoutToken.Volumes = nil
	if sa, ok := workloadServiceAccount(withoutToken); ok || sa != "" {
		t.Fatalf("workloadServiceAccount(no token projection) = %q, %v", sa, ok)
	}
}

func TestRootCAConfigMapContent(t *testing.T) {
	st := store.New()
	ns, err := st.CreateNamespace(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "demo"}})
	if err != nil {
		t.Fatal(err)
	}
	srv, ca := workloadTestServer(t, st, fakePeerResolver{})

	cm := srv.rootCAConfigMap("demo", srv.rv())
	if got := cm.Data["ca.crt"]; got != string(ca.pem) {
		t.Fatalf("ca.crt = %q, want the server CA PEM", got)
	}
	if cm.Namespace != "demo" || cm.Name != kubeRootCAName {
		t.Fatalf("metadata = %s/%s", cm.Namespace, cm.Name)
	}
	if !cm.CreationTimestamp.Equal(&ns.CreationTimestamp) {
		t.Fatalf("creationTimestamp = %v, want %v", cm.CreationTimestamp, ns.CreationTimestamp)
	}
	if other := srv.rootCAConfigMap("demo", ""); other.UID != cm.UID {
		t.Fatalf("UID is not deterministic: %q != %q", other.UID, cm.UID)
	}
	if other := srv.rootCAConfigMap("different", ""); other.UID == cm.UID {
		t.Fatal("UID does not depend on the namespace")
	}

	// The watch snapshot version follows the CA, not unrelated store writes.
	watchRV := srv.rootCAConfigMapVersion(true)
	before := srv.rv()
	if _, err := st.CreateConfigMap(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "demo"}}); err != nil {
		t.Fatal(err)
	}
	if srv.rv() == before {
		t.Fatal("store resourceVersion did not change")
	}
	if got := srv.rootCAConfigMapVersion(true); got != watchRV {
		t.Fatalf("watch version changed with the store: %q != %q", got, watchRV)
	}
	if got := srv.rootCAConfigMapVersion(false); got != srv.rv() {
		t.Fatalf("normal version = %q, want the store version %q", got, srv.rv())
	}
	if cm := srv.rootCAConfigMap("demo", srv.rv()); cm.ResourceVersion != srv.rv() {
		t.Fatalf("resourceVersion = %q, want %q", cm.ResourceVersion, srv.rv())
	}
}

func TestKubeRootCAConfigMapUsableAsVolume(t *testing.T) {
	st := store.New()
	srv, ca := workloadTestServer(t, st, fakePeerResolver{})
	configDir := filepath.Join(t.TempDir(), "configmaps")
	srv.config.ConfigDir = configDir

	facts := downwardEnvFacts{namespace: "demo", name: "ca-pod", nameKnown: true}
	spec := &corev1.PodSpec{
		Containers: []corev1.Container{{Name: "app", Image: "example.com/app:latest"}},
		Volumes: []corev1.Volume{{
			Name:         "ca",
			VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: kubeRootCAName}}},
		}},
	}
	if message, missing := srv.firstMissingVolumeRef("demo", spec); missing {
		t.Fatalf("virtual ConfigMap reported missing: %s", message)
	}
	srv.writeWorkloadProjectedVolumes("demo", "ca-pod", spec, facts)
	shared := filepath.Join(configDir, "demo", kubeRootCAName, kubeRootCAKey)
	data, err := os.ReadFile(shared)
	if err != nil {
		t.Fatalf("read shared CA file: %v", err)
	}
	if string(data) != string(ca.pem) {
		t.Fatalf("shared ca.crt = %q, want the CA PEM", data)
	}

	projectedSpec := &corev1.PodSpec{
		Containers: spec.Containers,
		Volumes: []corev1.Volume{{
			Name: "bundle",
			VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
				Sources: []corev1.VolumeProjection{{
					ConfigMap: &corev1.ConfigMapProjection{
						LocalObjectReference: corev1.LocalObjectReference{Name: kubeRootCAName},
						Items:                []corev1.KeyToPath{{Key: kubeRootCAKey, Path: "ca.crt"}},
					},
				}},
			}},
		}},
	}
	srv.writeWorkloadProjectedVolumes("demo", "ca-pod", projectedSpec, facts)
	projected := filepath.Join(configDir, "demo", "_vol", "ca-pod", "bundle", "ca.crt")
	data, err = os.ReadFile(projected)
	if err != nil {
		t.Fatalf("read projected CA file: %v", err)
	}
	if string(data) != string(ca.pem) {
		t.Fatalf("projected ca.crt = %q, want the CA PEM", data)
	}

	// A changed CA is written again where the files are restored.
	srv.config.CACert = []byte("renewed-ca")
	srv.writeRootCAConfigMapFiles("demo")
	data, err = os.ReadFile(shared)
	if err != nil {
		t.Fatalf("re-read shared CA file: %v", err)
	}
	if string(data) != "renewed-ca" {
		t.Fatalf("shared ca.crt after CA change = %q", data)
	}
}
