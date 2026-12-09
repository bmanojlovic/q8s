package server

import (
	"crypto/sha256"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// kubeRootCAName is the name of the virtual, read-only ConfigMap Kubernetes
// creates in every namespace. q8s serves it on request from the server's own
// CA certificate and never stores it.
const kubeRootCAName = "kube-root-ca.crt"

// kubeRootCAKey is the data key of the CA certificate in the virtual
// ConfigMap.
const kubeRootCAKey = "ca.crt"

// rootCAConfigMap builds the virtual ConfigMap for one namespace. rv is the
// resourceVersion the caller wants reported (the store's current version for
// a normal read, a CA-derived version for a watch snapshot). The UID is
// deterministic for the namespace and the creationTimestamp is the
// namespace's, so repeated reads look like the same server-managed object.
func (s *Server) rootCAConfigMap(namespace, rv string) *corev1.ConfigMap {
	cm := &corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{
			Name:              kubeRootCAName,
			Namespace:         namespace,
			UID:               kubeRootCAUID(namespace),
			ResourceVersion:   rv,
			CreationTimestamp: s.namespaceCreationTimestamp(namespace),
		},
		Data: map[string]string{kubeRootCAKey: string(s.config.CACert)},
	}
	return cm
}

// kubeRootCAUID returns the stable UID of the virtual ConfigMap of a
// namespace. It is derived from the name so every server instance reports the
// same object for the same namespace.
func kubeRootCAUID(namespace string) types.UID {
	sum := sha256.Sum256([]byte("q8s.io/" + kubeRootCAName + "/" + namespace))
	return types.UID(fmt.Sprintf("%x-%x-%x-%x-%x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16]))
}

// namespaceCreationTimestamp returns the creationTimestamp of the namespace,
// or a zero time when the namespace has no stored object (a phantom namespace
// that only has resources, as the store also surfaces).
func (s *Server) namespaceCreationTimestamp(namespace string) metav1.Time {
	if s.config.Store == nil || namespace == "" {
		return metav1.Time{}
	}
	ns, err := s.config.Store.GetNamespace(namespace)
	if err != nil || ns == nil {
		return metav1.Time{}
	}
	return ns.CreationTimestamp
}

// rootCAConfigMapVersion returns the resourceVersion the virtual ConfigMap
// reports. A normal GET or LIST reports the store's current version like the
// rest of the list. A watch snapshot reports a version derived from the CA
// only: serveWatch diffs snapshots by resourceVersion, so a version that
// followed every store change would surface this read-only object as
// MODIFIED after every unrelated write. It changes exactly when the CA does.
func (s *Server) rootCAConfigMapVersion(watch bool) string {
	if !watch {
		return s.rv()
	}
	sum := sha256.Sum256(s.config.CACert)
	return fmt.Sprintf("kube-root-ca-%x", sum[:8])
}

// configMapsWithRootCA returns items with the namespace's virtual
// kube-root-ca.crt ConfigMap present exactly once. A stored ConfigMap of that
// name (only possible in a store written by an older release) is replaced by
// the virtual one.
func (s *Server) configMapsWithRootCA(namespace string, items []*corev1.ConfigMap, rv string) []*corev1.ConfigMap {
	out := make([]*corev1.ConfigMap, 0, len(items)+1)
	replaced := false
	for _, cm := range items {
		if cm.Name == kubeRootCAName {
			if !replaced {
				out = append(out, s.rootCAConfigMap(namespace, rv))
				replaced = true
			}
			continue
		}
		out = append(out, cm)
	}
	if !replaced {
		out = append(out, s.rootCAConfigMap(namespace, rv))
	}
	return out
}

// allConfigMapsWithRootCA returns every ConfigMap in the store plus the
// virtual kube-root-ca.crt ConfigMap of every namespace the store knows. The
// default namespace is always included, even before its first object exists.
func (s *Server) allConfigMapsWithRootCA(rv string) []*corev1.ConfigMap {
	items := s.config.Store.AllConfigMaps()
	names := make([]string, 0, 8)
	seen := map[string]bool{"default": true}
	names = append(names, "default")
	for _, ns := range s.config.Store.Namespaces() {
		if ns.Name != "" && !seen[ns.Name] {
			seen[ns.Name] = true
			names = append(names, ns.Name)
		}
	}
	for _, cm := range items {
		if cm.Namespace != "" && !seen[cm.Namespace] {
			seen[cm.Namespace] = true
			names = append(names, cm.Namespace)
		}
	}
	out := make([]*corev1.ConfigMap, 0, len(items)+len(names))
	for _, name := range names {
		var kept []*corev1.ConfigMap
		for _, cm := range items {
			if cm.Namespace == name {
				kept = append(kept, cm)
			}
		}
		out = append(out, s.configMapsWithRootCA(name, kept, rv)...)
	}
	return out
}

// configMapData returns the data a ConfigMap volume or projection source
// reads. The virtual kube-root-ca.crt ConfigMap resolves to the server CA
// certificate; every other name comes from the store.
func (s *Server) configMapData(namespace, name string) (map[string][]byte, bool) {
	if name == kubeRootCAName {
		return map[string][]byte{kubeRootCAKey: s.config.CACert}, true
	}
	if s.config.Store == nil {
		return nil, false
	}
	cm, err := s.config.Store.GetConfigMap(namespace, name)
	if err != nil {
		return nil, false
	}
	data := make(map[string][]byte, len(cm.Data)+len(cm.BinaryData))
	for k, v := range cm.Data {
		data[k] = []byte(v)
	}
	for k, v := range cm.BinaryData {
		data[k] = v
	}
	return data, true
}

// getConfigMap resolves a ConfigMap reference the way a pod sees it: the
// virtual kube-root-ca.crt ConfigMap always exists, everything else is read
// from the store.
func (s *Server) getConfigMap(namespace, name string) (*corev1.ConfigMap, error) {
	if name == kubeRootCAName {
		return s.rootCAConfigMap(namespace, s.rv()), nil
	}
	return s.config.Store.GetConfigMap(namespace, name)
}

// writeRootCAConfigMapFiles writes the virtual kube-root-ca.crt files into
// the shared ConfigMap directory of a namespace, so a plain configMap volume
// that mounts it has the CA PEM on disk. The content is rewritten whenever
// the files are restored, so a changed CA certificate is visible after the
// next q8s start.
func (s *Server) writeRootCAConfigMapFiles(namespace string) {
	if s.config.ConfigDir == "" || namespace == "" {
		return
	}
	s.writeConfigMapFiles(s.rootCAConfigMap(namespace, s.rv()))
}
