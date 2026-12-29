package server

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"q8s/internal/store"
)

func TestProjectedVolumeOwnerSelection(t *testing.T) {
	st := store.New()
	if _, err := st.CreateSecret(&corev1.Secret{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Name: "creds", Namespace: "default"},
		Data:       map[string][]byte{"token": []byte("alice"), "pass": []byte("s3cret")},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateConfigMap(&corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Name: "cfg", Namespace: "default"},
		Data:       map[string]string{"mode": "prod"},
	}); err != nil {
		t.Fatal(err)
	}
	srv := &Server{config: Config{Store: st}}
	spec := &corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "busybox"}}}
	defaultUser := ptr64(1000)
	itemUser := ptr64(1001)
	vol := &corev1.Volume{
		Name: "bundle",
		VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
			DefaultUser: defaultUser,
			Sources: []corev1.VolumeProjection{
				{Secret: &corev1.SecretProjection{
					LocalObjectReference: corev1.LocalObjectReference{Name: "creds"},
					Items: []corev1.KeyToPath{
						{Key: "token", Path: "token", User: itemUser},
						{Key: "pass", Path: "pass"},
					},
				}},
				{ConfigMap: &corev1.ConfigMapProjection{
					LocalObjectReference: corev1.LocalObjectReference{Name: "cfg"},
				}},
			},
		}},
	}
	files := srv.projectedVolumeFiles("default", spec, vol, downwardEnvFacts{})

	if files["token"].user == nil || *files["token"].user != 1001 {
		t.Errorf("token owner = %v, want item user 1001", files["token"].user)
	}
	if files["pass"].user == nil || *files["pass"].user != 1000 {
		t.Errorf("pass owner = %v, want defaultUser 1000", files["pass"].user)
	}
	if files["mode"].user == nil || *files["mode"].user != 1000 {
		t.Errorf("configmap owner = %v, want defaultUser 1000", files["mode"].user)
	}

	downUser := ptr64(1002)
	downVol := &corev1.Volume{
		Name: "down",
		VolumeSource: corev1.VolumeSource{DownwardAPI: &corev1.DownwardAPIVolumeSource{
			DefaultUser: defaultUser,
			Items: []corev1.DownwardAPIVolumeFile{{
				Path:     "labels",
				User:     downUser,
				FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.labels"},
			}},
		}},
	}
	downFiles := srv.projectedVolumeFiles("default", spec, downVol, downwardEnvFacts{labels: map[string]string{"app": "demo"}})
	if downFiles["labels"].user == nil || *downFiles["labels"].user != 1002 {
		t.Errorf("downward item owner = %v, want 1002", downFiles["labels"].user)
	}
}
