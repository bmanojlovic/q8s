package server

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/version"

	"q8s/internal/quadlet"
)

func (s *Server) handleAPIRoot(w http.ResponseWriter, r *http.Request) {
	port := s.config.Port
	if port == 0 {
		port = 6443
	}
	data, _ := json.Marshal(map[string]interface{}{
		"kind":       "APIVersions",
		"apiVersion": "v1",
		"versions":   []string{"v1"},
		"serverAddressByClientCIDRs": []map[string]string{
			{"serverAddress": fmt.Sprintf("127.0.0.1:%d", port), "clientCIDR": "0.0.0.0/0"},
		},
	})
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

func (s *Server) handleAPIV1(w http.ResponseWriter, r *http.Request) {
	data, _ := json.Marshal(metav1.APIResourceList{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "APIResourceList",
		},
		GroupVersion: "v1",
		APIResources: []metav1.APIResource{
			{Name: "nodes", SingularName: "node", Namespaced: false, Kind: "Node", Verbs: []string{"get", "list", "watch", "patch", "update"}, ShortNames: []string{"no"}},
			{Name: "pods", SingularName: "pod", Namespaced: true, Kind: "Pod", Verbs: verbList(), ShortNames: []string{"po"}, Categories: []string{"all"}},
			{Name: "services", SingularName: "service", Namespaced: true, Kind: "Service", Verbs: verbList(), ShortNames: []string{"svc"}, Categories: []string{"all"}},
			{Name: "endpoints", SingularName: "endpoints", Namespaced: true, Kind: "Endpoints", Verbs: []string{"get", "list", "watch"}, ShortNames: []string{"ep"}},
			{Name: "namespaces", SingularName: "namespace", Namespaced: false, Kind: "Namespace", Verbs: verbList(), ShortNames: []string{"ns"}},
			{Name: "persistentvolumeclaims", SingularName: "persistentvolumeclaim", Namespaced: true, Kind: "PersistentVolumeClaim", Verbs: verbList(), ShortNames: []string{"pvc"}},
			{Name: "configmaps", SingularName: "configmap", Namespaced: true, Kind: "ConfigMap", Verbs: verbList(), ShortNames: []string{"cm"}},
			{Name: "secrets", SingularName: "secret", Namespaced: true, Kind: "Secret", Verbs: verbList()},
			{Name: "serviceaccounts", SingularName: "serviceaccount", Namespaced: true, Kind: "ServiceAccount", Verbs: verbList(), ShortNames: []string{"sa"}},
			{Name: "events", SingularName: "event", Namespaced: true, Kind: "Event", Verbs: []string{"get", "list", "watch"}, ShortNames: []string{"ev"}},
		},
	})
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

func (s *Server) handleAPIsRoot(w http.ResponseWriter, r *http.Request) {
	doc := metav1.APIGroupList{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "APIGroupList",
		},
		Groups: []metav1.APIGroup{
			{
				Name: "apiextensions.k8s.io",
				Versions: []metav1.GroupVersionForDiscovery{
					{GroupVersion: "apiextensions.k8s.io/v1", Version: "v1"},
				},
				PreferredVersion: metav1.GroupVersionForDiscovery{
					GroupVersion: "apiextensions.k8s.io/v1",
					Version:      "v1",
				},
			},
			{
				Name: "apps",
				Versions: []metav1.GroupVersionForDiscovery{
					{GroupVersion: "apps/v1", Version: "v1"},
				},
				PreferredVersion: metav1.GroupVersionForDiscovery{
					GroupVersion: "apps/v1",
					Version:      "v1",
				},
			},
			{
				Name: "batch",
				Versions: []metav1.GroupVersionForDiscovery{
					{GroupVersion: "batch/v1", Version: "v1"},
				},
				PreferredVersion: metav1.GroupVersionForDiscovery{
					GroupVersion: "batch/v1",
					Version:      "v1",
				},
			},
			{
				Name: "networking.k8s.io",
				Versions: []metav1.GroupVersionForDiscovery{
					{GroupVersion: "networking.k8s.io/v1", Version: "v1"},
				},
				PreferredVersion: metav1.GroupVersionForDiscovery{
					GroupVersion: "networking.k8s.io/v1",
					Version:      "v1",
				},
			},
			{
				Name: "discovery.k8s.io",
				Versions: []metav1.GroupVersionForDiscovery{
					{GroupVersion: "discovery.k8s.io/v1", Version: "v1"},
				},
				PreferredVersion: metav1.GroupVersionForDiscovery{
					GroupVersion: "discovery.k8s.io/v1",
					Version:      "v1",
				},
			},
			{
				Name: "traefik.io",
				Versions: []metav1.GroupVersionForDiscovery{
					{GroupVersion: "traefik.io/v1alpha1", Version: "v1alpha1"},
				},
				PreferredVersion: metav1.GroupVersionForDiscovery{
					GroupVersion: "traefik.io/v1alpha1",
					Version:      "v1alpha1",
				},
			},
			{
				Name: hostNetworkAPIGroup,
				Versions: []metav1.GroupVersionForDiscovery{
					{GroupVersion: hostNetworkAPIGroup + "/v1", Version: "v1"},
				},
				PreferredVersion: metav1.GroupVersionForDiscovery{
					GroupVersion: hostNetworkAPIGroup + "/v1",
					Version:      "v1",
				},
			},
			{
				Name: "rbac.authorization.k8s.io",
				Versions: []metav1.GroupVersionForDiscovery{
					{GroupVersion: "rbac.authorization.k8s.io/v1", Version: "v1"},
				},
				PreferredVersion: metav1.GroupVersionForDiscovery{
					GroupVersion: "rbac.authorization.k8s.io/v1",
					Version:      "v1",
				},
			},
			{
				Name: "authorization.k8s.io",
				Versions: []metav1.GroupVersionForDiscovery{
					{GroupVersion: "authorization.k8s.io/v1", Version: "v1"},
				},
				PreferredVersion: metav1.GroupVersionForDiscovery{
					GroupVersion: "authorization.k8s.io/v1",
					Version:      "v1",
				},
			},
			{
				Name: "authentication.k8s.io",
				Versions: []metav1.GroupVersionForDiscovery{
					{GroupVersion: "authentication.k8s.io/v1", Version: "v1"},
				},
				PreferredVersion: metav1.GroupVersionForDiscovery{
					GroupVersion: "authentication.k8s.io/v1",
					Version:      "v1",
				},
			},
			{
				Name: "metrics.k8s.io",
				Versions: []metav1.GroupVersionForDiscovery{
					{GroupVersion: "metrics.k8s.io/v1beta1", Version: "v1beta1"},
				},
				PreferredVersion: metav1.GroupVersionForDiscovery{
					GroupVersion: "metrics.k8s.io/v1beta1",
					Version:      "v1beta1",
				},
			},
			{
				Name: "coordination.k8s.io",
				Versions: []metav1.GroupVersionForDiscovery{
					{GroupVersion: "coordination.k8s.io/v1", Version: "v1"},
				},
				PreferredVersion: metav1.GroupVersionForDiscovery{
					GroupVersion: "coordination.k8s.io/v1",
					Version:      "v1",
				},
			},
			{
				Name: "storage.k8s.io",
				Versions: []metav1.GroupVersionForDiscovery{
					{GroupVersion: "storage.k8s.io/v1", Version: "v1"},
				},
				PreferredVersion: metav1.GroupVersionForDiscovery{
					GroupVersion: "storage.k8s.io/v1",
					Version:      "v1",
				},
			},
		},
	}
	doc.Groups = append(doc.Groups, s.customAPIGroups()...)
	data, _ := json.Marshal(doc)
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

func (s *Server) handleAppsRoot(w http.ResponseWriter, r *http.Request) {
	data, _ := json.Marshal(metav1.APIGroup{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "APIGroup",
		},
		Name: "apps",
		Versions: []metav1.GroupVersionForDiscovery{
			{GroupVersion: "apps/v1", Version: "v1"},
		},
		PreferredVersion: metav1.GroupVersionForDiscovery{
			GroupVersion: "apps/v1",
			Version:      "v1",
		},
	})
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

func (s *Server) handleAppsV1(w http.ResponseWriter, r *http.Request) {
	data, _ := json.Marshal(metav1.APIResourceList{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "APIResourceList",
		},
		GroupVersion: "apps/v1",
		APIResources: []metav1.APIResource{
			{Name: "deployments", SingularName: "deployment", Namespaced: true, Kind: "Deployment", Verbs: verbList(), ShortNames: []string{"deploy"}, Categories: []string{"all"}},
			{Name: "deployments/scale", SingularName: "", Namespaced: true, Kind: "Scale", Verbs: []string{"get", "patch", "update"}},
			{Name: "daemonsets", SingularName: "daemonset", Namespaced: true, Kind: "DaemonSet", Verbs: verbList(), ShortNames: []string{"ds"}, Categories: []string{"all"}},
			{Name: "statefulsets", SingularName: "statefulset", Namespaced: true, Kind: "StatefulSet", Verbs: []string{"get", "list", "watch"}, ShortNames: []string{"sts"}, Categories: []string{"all"}},
			{Name: "replicasets", SingularName: "replicaset", Namespaced: true, Kind: "ReplicaSet", Verbs: []string{"get", "list", "watch"}, ShortNames: []string{"rs"}, Categories: []string{"all"}},
		},
	})
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

func (s *Server) handleBatchRoot(w http.ResponseWriter, r *http.Request) {
	data, _ := json.Marshal(metav1.APIGroup{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "APIGroup",
		},
		Name: "batch",
		Versions: []metav1.GroupVersionForDiscovery{
			{GroupVersion: "batch/v1", Version: "v1"},
		},
		PreferredVersion: metav1.GroupVersionForDiscovery{
			GroupVersion: "batch/v1",
			Version:      "v1",
		},
	})
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

func (s *Server) handleBatchV1(w http.ResponseWriter, r *http.Request) {
	data, _ := json.Marshal(metav1.APIResourceList{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "APIResourceList",
		},
		GroupVersion: "batch/v1",
		APIResources: []metav1.APIResource{
			{Name: "jobs", SingularName: "job", Namespaced: true, Kind: "Job", Verbs: verbList(), Categories: []string{"all"}},
			{Name: "cronjobs", SingularName: "cronjob", Namespaced: true, Kind: "CronJob", Verbs: verbList(), ShortNames: []string{"cj"}, Categories: []string{"all"}},
		},
	})
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

func (s *Server) handleNetworkingRoot(w http.ResponseWriter, r *http.Request) {
	data, _ := json.Marshal(metav1.APIGroup{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "APIGroup",
		},
		Name: "networking.k8s.io",
		Versions: []metav1.GroupVersionForDiscovery{
			{GroupVersion: "networking.k8s.io/v1", Version: "v1"},
		},
		PreferredVersion: metav1.GroupVersionForDiscovery{
			GroupVersion: "networking.k8s.io/v1",
			Version:      "v1",
		},
	})
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

func (s *Server) handleNetworkingV1(w http.ResponseWriter, r *http.Request) {
	data, _ := json.Marshal(metav1.APIResourceList{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "APIResourceList",
		},
		GroupVersion: "networking.k8s.io/v1",
		APIResources: []metav1.APIResource{
			{Name: "ingresses", SingularName: "ingress", Namespaced: true, Kind: "Ingress", Verbs: verbList(), ShortNames: []string{"ing"}},
		},
	})
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

func (s *Server) handleDiscoveryRoot(w http.ResponseWriter, r *http.Request) {
	data, _ := json.Marshal(metav1.APIGroup{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "APIGroup",
		},
		Name: "discovery.k8s.io",
		Versions: []metav1.GroupVersionForDiscovery{
			{GroupVersion: "discovery.k8s.io/v1", Version: "v1"},
		},
		PreferredVersion: metav1.GroupVersionForDiscovery{
			GroupVersion: "discovery.k8s.io/v1",
			Version:      "v1",
		},
	})
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

func (s *Server) handleDiscoveryV1(w http.ResponseWriter, r *http.Request) {
	data, _ := json.Marshal(metav1.APIResourceList{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "APIResourceList",
		},
		GroupVersion: "discovery.k8s.io/v1",
		APIResources: []metav1.APIResource{
			{Name: "endpointslices", SingularName: "endpointslice", Namespaced: true, Kind: "EndpointSlice", Verbs: []string{"get", "list", "watch"}},
		},
	})
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

func (s *Server) handleTraefikRoot(w http.ResponseWriter, r *http.Request) {
	data, _ := json.Marshal(metav1.APIGroup{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "APIGroup",
		},
		Name: "traefik.io",
		Versions: []metav1.GroupVersionForDiscovery{
			{GroupVersion: "traefik.io/v1alpha1", Version: "v1alpha1"},
		},
		PreferredVersion: metav1.GroupVersionForDiscovery{
			GroupVersion: "traefik.io/v1alpha1",
			Version:      "v1alpha1",
		},
	})
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

func (s *Server) handleTraefikV1Alpha1(w http.ResponseWriter, r *http.Request) {
	data, _ := json.Marshal(metav1.APIResourceList{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "APIResourceList",
		},
		GroupVersion: "traefik.io/v1alpha1",
		APIResources: []metav1.APIResource{
			{Name: "middlewares", SingularName: "middleware", Namespaced: true, Kind: "Middleware", Verbs: verbList()},
			{Name: "tlsoptions", SingularName: "tlsoption", Namespaced: true, Kind: "TLSOption", Verbs: verbList()},
			{Name: "ingressroutetcps", SingularName: "ingressroutetcp", Namespaced: true, Kind: "IngressRouteTCP", Verbs: verbList()},
		},
	})
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

func (s *Server) handleRBACRoot(w http.ResponseWriter, r *http.Request) {
	data, _ := json.Marshal(metav1.APIGroup{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "APIGroup",
		},
		Name: "rbac.authorization.k8s.io",
		Versions: []metav1.GroupVersionForDiscovery{
			{GroupVersion: "rbac.authorization.k8s.io/v1", Version: "v1"},
		},
		PreferredVersion: metav1.GroupVersionForDiscovery{
			GroupVersion: "rbac.authorization.k8s.io/v1",
			Version:      "v1",
		},
	})
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

func (s *Server) handleRBACV1(w http.ResponseWriter, r *http.Request) {
	data, _ := json.Marshal(metav1.APIResourceList{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "APIResourceList",
		},
		GroupVersion: "rbac.authorization.k8s.io/v1",
		APIResources: []metav1.APIResource{
			{Name: "roles", SingularName: "role", Namespaced: true, Kind: "Role", Verbs: verbList()},
			{Name: "rolebindings", SingularName: "rolebinding", Namespaced: true, Kind: "RoleBinding", Verbs: verbList()},
			{Name: "clusterroles", SingularName: "clusterrole", Namespaced: false, Kind: "ClusterRole", Verbs: verbList()},
			{Name: "clusterrolebindings", SingularName: "clusterrolebinding", Namespaced: false, Kind: "ClusterRoleBinding", Verbs: verbList()},
		},
	})
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

func (s *Server) handleVersion(w http.ResponseWriter, r *http.Request) {
	info := getVersionInfo()
	data, _ := json.Marshal(info)
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

// BuildVersion is the q8s release this binary was built from, as set by
// `-X main.version` (git describe: v0.18.3, v0.18.3-6-g2317581, with an
// optional -dirty suffix) and handed over by main. "dev" means an untagged
// local build.
var BuildVersion = "dev"

// q8sBuildMetadata turns BuildVersion and the VCS revision the Go toolchain
// embeds into the semver build metadata appended to the Kubernetes version:
// q8s.0.18.3 for a release, q8s.0.18.3-dev.2317581 for a build after a tag,
// q8s.dev.2317581 for an untagged build. A dirty tree adds .dirty.
func q8sBuildMetadata(buildVersion, revision string, modified bool) string {
	short := revision
	if len(short) > 7 {
		short = short[:7]
	}
	v := strings.TrimPrefix(buildVersion, "v")
	dirty := strings.HasSuffix(v, "-dirty")
	v = strings.TrimSuffix(v, "-dirty")
	meta := "q8s." + v
	if parts := strings.Split(v, "-"); len(parts) >= 3 && strings.HasPrefix(parts[len(parts)-1], "g") {
		// git describe after a tag: <tag>-<commits>-g<sha>
		tag := strings.Join(parts[:len(parts)-2], "-")
		meta = "q8s." + tag + "-dev." + strings.TrimPrefix(parts[len(parts)-1], "g")
	} else if v == "" || v == "dev" {
		meta = "q8s.dev"
		if short != "" {
			meta += "." + short
		}
	}
	if dirty || (modified && !strings.HasSuffix(meta, ".dirty")) {
		meta += ".dirty"
	}
	// Semver build metadata allows only [0-9A-Za-z-.].
	clean := strings.Map(func(r rune) rune {
		if r == '.' || r == '-' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			return r
		}
		return '-'
	}, meta)
	return clean
}

// getVersionInfo builds version.Info from the k8s.io/apimachinery module
// version embedded in the binary by the Go toolchain. The module uses scheme
// v0.{minor}.{patch} which maps to Kubernetes v1.{minor}.{patch}.
func getVersionInfo() version.Info {
	major, minor, kube := "1", "36", "v1.36.0"
	revision, buildDate, modified := "", "", false
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range bi.Settings {
			switch setting.Key {
			case "vcs.revision":
				revision = setting.Value
			case "vcs.time":
				buildDate = setting.Value
			case "vcs.modified":
				modified = setting.Value == "true"
			}
		}
		for _, dep := range bi.Deps {
			if dep.Path == "k8s.io/apimachinery" {
				// dep.Version is e.g. "v0.36.2"
				v := strings.TrimPrefix(dep.Version, "v0.")
				parts := strings.SplitN(v, ".", 2)
				if len(parts) == 2 {
					major = "1"
					minor = parts[0]
					kube = "v1." + v
				}
				break
			}
		}
	}
	commit, treeState := revision, "clean"
	if commit == "" {
		commit = "unknown"
	}
	if modified {
		treeState = "dirty"
	}
	if buildDate == "" {
		buildDate = "1970-01-01T00:00:00Z"
	}
	return version.Info{
		Major:        major,
		Minor:        minor,
		GitVersion:   kube + "+" + q8sBuildMetadata(BuildVersion, revision, modified),
		GitCommit:    commit,
		GitTreeState: treeState,
		BuildDate:    buildDate,
		GoVersion:    runtime.Version(),
		Compiler:     runtime.Compiler,
		Platform:     runtime.GOOS + "/" + runtime.GOARCH,
	}
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	w.Write([]byte("ok"))
}

// handleOpenAPIv2 serves the Swagger 2.0 schema for client-side validation.
// client-go sends Accept: protobuf,json — we serve native protobuf when asked
// so kubectl doesn't need --validate=false.
func (s *Server) handleOpenAPIv2(w http.ResponseWriter, r *http.Request) {
	if strings.Contains(r.Header.Get("Accept"), "protobuf") {
		pb, err := s.openapiV2Document(true)
		if err != nil {
			http.Error(w, "openapi proto: "+err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/com.github.proto-openapi.spec.v2.v1.0+protobuf")
		w.Write(pb)
		return
	}
	data, err := s.openapiV2Document(false)
	if err != nil {
		http.Error(w, "openapi: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

// handleOpenAPIv3 returns 404 so kubectl falls back to the v2 endpoint.
// Serving our v3 with 406 caused per-group schema fetches to fail without
// retry; 404 is the clean "not supported" signal kubectl handles gracefully.
func (s *Server) handleOpenAPIv3(w http.ResponseWriter, r *http.Request) {
	http.NotFound(w, r)
}

// getMemoryCapacity reads total system memory from /proc/meminfo and returns
// it in Ki (kibibytes) as a Kubernetes resource quantity string.
func getMemoryCapacity() string {
	var sysinfo unix.Sysinfo_t
	if err := unix.Sysinfo(&sysinfo); err != nil {
		return "0Ki"
	}
	totalKi := sysinfo.Totalram * uint64(sysinfo.Unit) / 1024
	return fmt.Sprintf("%dKi", totalKi)
}

// getBootTime returns the machine boot time derived from the system uptime.
func getBootTime() time.Time {
	var sysinfo unix.Sysinfo_t
	if err := unix.Sysinfo(&sysinfo); err != nil {
		return time.Now().UTC()
	}
	return time.Now().Add(-time.Duration(sysinfo.Uptime) * time.Second).UTC()
}

// getInternalIP returns the first non-loopback IPv4 address on the machine.
func getInternalIP() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return "127.0.0.1"
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback != 0 || iface.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil || ip.IsLoopback() {
				continue
			}
			if ip4 := ip.To4(); ip4 != nil {
				return ip4.String()
			}
		}
	}
	return "127.0.0.1"
}

// getEphemeralStorage returns the available disk space on / in Ki.
func getEphemeralStorage() string {
	var stat unix.Statfs_t
	if err := unix.Statfs("/", &stat); err != nil {
		return "0Ki"
	}
	totalKi := stat.Blocks * uint64(stat.Bsize) / 1024
	return fmt.Sprintf("%dKi", totalKi)
}

// getEphemeralStorageAvailable returns the free disk space on / in Ki.
func getEphemeralStorageAvailable() string {
	var stat unix.Statfs_t
	if err := unix.Statfs("/", &stat); err != nil {
		return "0Ki"
	}
	availKi := stat.Bavail * uint64(stat.Bsize) / 1024
	return fmt.Sprintf("%dKi", availKi)
}

// getMachineID reads /etc/machine-id.
func getMachineID() string {
	data, err := os.ReadFile("/etc/machine-id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// getBootID reads /proc/sys/kernel/random/boot_id.
func getBootID() string {
	data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// getPodmanVersion shells out to `podman --version` and extracts the version
// string. Returns "unknown" if podman isn't available.
// podmanVersionCache holds `podman --version` for a minute: the node object
// is built on every node GET and watch refresh.
var podmanVersionCache struct {
	sync.Mutex
	value string
	at    time.Time
}

func getPodmanVersion() string {
	podmanVersionCache.Lock()
	defer podmanVersionCache.Unlock()
	if podmanVersionCache.value != "" && time.Since(podmanVersionCache.at) < time.Minute {
		return podmanVersionCache.value
	}
	podmanVersionCache.value = readPodmanVersion()
	podmanVersionCache.at = time.Now()
	return podmanVersionCache.value
}

func readPodmanVersion() string {
	out, err := exec.Command("podman", "--version").Output()
	if err != nil {
		return "unknown"
	}
	// output is "podman version X.Y.Z\n"
	s := strings.TrimSpace(string(out))
	if _, v, ok := strings.Cut(s, "version "); ok {
		return v
	}
	return s
}

// getOSImage reads PRETTY_NAME from /etc/os-release. Falls back to
// "Linux" if the file is missing or unparseable.
func getOSImage() string {
	data, err := os.ReadFile("/etc/os-release")
	if err != nil {
		return "Linux"
	}
	for _, line := range strings.Split(string(data), "\n") {
		if key, val, ok := strings.Cut(line, "="); ok && key == "PRETTY_NAME" {
			return strings.Trim(val, "\"")
		}
	}
	return "Linux"
}

// openapiV2Schema is the trimmed Swagger 2.0 document generated from the
// upstream Kubernetes swagger by hack/gen-openapi. Real definitions (with
// resolved $refs) are required by clients such as Terraform's
// kubernetes_manifest provider; see docs/openapi.md for regeneration.
//
//go:embed openapi_v2.json
var openapiV2Schema string

// --- apiextensions.k8s.io ---

// handleAPIExtensionsRoot serves the apiextensions.k8s.io API group discovery.
func (s *Server) handleAPIExtensionsRoot(w http.ResponseWriter, r *http.Request) {
	data, _ := json.Marshal(metav1.APIGroup{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "APIGroup"},
		Name:     "apiextensions.k8s.io",
		Versions: []metav1.GroupVersionForDiscovery{
			{GroupVersion: "apiextensions.k8s.io/v1", Version: "v1"},
		},
		PreferredVersion: metav1.GroupVersionForDiscovery{
			GroupVersion: "apiextensions.k8s.io/v1",
			Version:      "v1",
		},
	})
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

// handleAPIExtensionsV1 serves the apiextensions.k8s.io/v1 resource list.
// CustomResourceDefinitions are served read-only; q8s does not implement
// their storage or admission.
func (s *Server) handleAPIExtensionsV1(w http.ResponseWriter, r *http.Request) {
	data, _ := json.Marshal(metav1.APIResourceList{
		TypeMeta:     metav1.TypeMeta{APIVersion: "v1", Kind: "APIResourceList"},
		GroupVersion: "apiextensions.k8s.io/v1",
		APIResources: []metav1.APIResource{
			{Name: "customresourcedefinitions", SingularName: "customresourcedefinition", Namespaced: false, Kind: "CustomResourceDefinition", Verbs: []string{"get", "list", "watch", "create", "update", "patch", "delete"}, ShortNames: []string{"crd", "crds"}},
		},
	})
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

func verbList() []string {
	return []string{"get", "list", "watch", "create", "update", "patch", "delete", "deletecollection"}
}

// --- storage.k8s.io ---

// handleStorageRoot serves the storage.k8s.io API group discovery.
func (s *Server) handleStorageRoot(w http.ResponseWriter, r *http.Request) {
	data, _ := json.Marshal(metav1.APIGroup{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "APIGroup"},
		Name:     "storage.k8s.io",
		Versions: []metav1.GroupVersionForDiscovery{
			{GroupVersion: "storage.k8s.io/v1", Version: "v1"},
		},
		PreferredVersion: metav1.GroupVersionForDiscovery{
			GroupVersion: "storage.k8s.io/v1",
			Version:      "v1",
		},
	})
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

// handleStorageV1 serves the storage.k8s.io/v1 resource list.
func (s *Server) handleStorageV1(w http.ResponseWriter, r *http.Request) {
	data, _ := json.Marshal(metav1.APIResourceList{
		TypeMeta:     metav1.TypeMeta{APIVersion: "v1", Kind: "APIResourceList"},
		GroupVersion: "storage.k8s.io/v1",
		APIResources: []metav1.APIResource{
			{Name: "storageclasses", SingularName: "storageclass", Namespaced: false, Kind: "StorageClass", Verbs: []string{"get", "list"}, ShortNames: []string{"sc"}},
		},
	})
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

// handleStorageClasses returns the fixed set of storage classes supported by q8s.
func (s *Server) handleStorageClasses(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Extract name from path: /apis/storage.k8s.io/v1/storageclasses/{name}
	path := strings.TrimPrefix(r.URL.Path, "/apis/storage.k8s.io/v1/storageclasses")
	name := strings.Trim(path, "/")

	classes := []map[string]interface{}{
		{
			"apiVersion": "storage.k8s.io/v1",
			"kind":       "StorageClass",
			"metadata": map[string]interface{}{
				"name": quadlet.StorageClassStandard,
				"annotations": map[string]string{
					"storageclass.kubernetes.io/is-default-class": "true",
				},
			},
			"provisioner":       "q8s.io/podman-volume",
			"reclaimPolicy":     "Retain",
			"volumeBindingMode": "Immediate",
		},
		{
			"apiVersion":        "storage.k8s.io/v1",
			"kind":              "StorageClass",
			"metadata":          map[string]interface{}{"name": quadlet.StorageClassShared},
			"provisioner":       "q8s.io/podman-volume",
			"reclaimPolicy":     "Retain",
			"volumeBindingMode": "Immediate",
		},
		{
			"apiVersion":        "storage.k8s.io/v1",
			"kind":              "StorageClass",
			"metadata":          map[string]interface{}{"name": quadlet.StorageClassHostPath},
			"provisioner":       "q8s.io/host-path",
			"reclaimPolicy":     "Retain",
			"volumeBindingMode": "Immediate",
		},
	}

	// Single storageclass GET
	if name != "" {
		for _, sc := range classes {
			meta := sc["metadata"].(map[string]interface{})
			if meta["name"] == name {
				data, _ := json.Marshal(sc)
				w.Header().Set("Content-Type", "application/json")
				w.Write(data)
				return
			}
		}
		s.respondStatus(w, http.StatusNotFound, "NotFound", "storageclasses %q not found", name)
		return
	}

	// List
	data, _ := json.Marshal(map[string]interface{}{
		"apiVersion": "storage.k8s.io/v1",
		"kind":       "StorageClassList",
		"metadata":   map[string]interface{}{"resourceVersion": s.rv()},
		"items":      classes,
	})
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

// DiscoveryResources returns the API resources for kubectl discovery.
func DiscoveryResources() []schema.GroupVersionResource {
	return []schema.GroupVersionResource{
		{Group: "", Version: "v1", Resource: "pods"},
		{Group: "", Version: "v1", Resource: "services"},
		{Group: "", Version: "v1", Resource: "endpoints"},
		{Group: "", Version: "v1", Resource: "namespaces"},
		{Group: "", Version: "v1", Resource: "persistentvolumeclaims"},
		{Group: "", Version: "v1", Resource: "configmaps"},
		{Group: "", Version: "v1", Resource: "secrets"},
		{Group: "", Version: "v1", Resource: "serviceaccounts"},
		{Group: "", Version: "v1", Resource: "events"},
		{Group: "batch", Version: "v1", Resource: "jobs"},
		{Group: "batch", Version: "v1", Resource: "cronjobs"},
		{Group: "networking.k8s.io", Version: "v1", Resource: "ingresses"},
		{Group: "discovery.k8s.io", Version: "v1", Resource: "endpointslices"},
		{Group: "traefik.io", Version: "v1alpha1", Resource: "middlewares"},
		{Group: "traefik.io", Version: "v1alpha1", Resource: "tlsoptions"},
		{Group: "traefik.io", Version: "v1alpha1", Resource: "ingressroutetcps"},
		{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles"},
		{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings"},
		{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"},
		{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterrolebindings"},
		{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"},
	}
}

// handleQ8sRoot and handleQ8sV1 publish the q8s.io group. Its only resource,
// hostnetworks, is virtual: it has no endpoints and only the verb "use", the
// host network permission (see hostNetworkPermitted). Listing it lets kubectl
// resolve hostnetworks.q8s.io, so kubectl create clusterrole --resource and
// kubectl auth can-i send the group instead of an unknown resource name.
func (s *Server) handleQ8sRoot(w http.ResponseWriter, r *http.Request) {
	data, _ := json.Marshal(metav1.APIGroup{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "APIGroup"},
		Name:     hostNetworkAPIGroup,
		Versions: []metav1.GroupVersionForDiscovery{
			{GroupVersion: hostNetworkAPIGroup + "/v1", Version: "v1"},
		},
		PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: hostNetworkAPIGroup + "/v1", Version: "v1"},
	})
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

func (s *Server) handleQ8sV1(w http.ResponseWriter, r *http.Request) {
	data, _ := json.Marshal(metav1.APIResourceList{
		TypeMeta:     metav1.TypeMeta{APIVersion: "v1", Kind: "APIResourceList"},
		GroupVersion: hostNetworkAPIGroup + "/v1",
		APIResources: []metav1.APIResource{
			{Name: hostNetworkResource, SingularName: "hostnetwork", Namespaced: true, Kind: "HostNetwork", Verbs: metav1.Verbs{hostNetworkVerb}},
		},
	})
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}
