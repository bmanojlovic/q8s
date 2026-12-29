package quadlet

import (
	"fmt"
	"path/filepath"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

const (
	// WorkloadMountPath is where the q8s workload directory for the pod's own
	// namespace is mounted inside a pod that opted in to ServiceAccount
	// credentials. Only the namespace's own kubeconfig is visible there. The
	// server reserves this path and rejects a user volume mount there.
	WorkloadMountPath = "/var/run/q8s/workload"

	// WorkloadSockMountPath is where the credential socket directory is
	// mounted inside a pod that opted in to ServiceAccount credentials. It is
	// a separate directory mount so the pod cannot list other namespaces'
	// kubeconfigs. The server reserves this path too.
	WorkloadSockMountPath = "/var/run/q8s/sock"

	// WorkloadBinMountPath holds the q8s binary the kubeconfig's exec
	// credential plugin runs. It is a separate directory on disk (not the
	// tmpfs socket directory) so the binary does not cost RAM; both are
	// directory mounts, so a q8s upgrade that replaces the files by rename
	// is visible to running pods without a restart.
	WorkloadBinMountPath = "/var/run/q8s/bin"

	// workloadKubeconfigEnv is the environment variable that points clients
	// inside the container at the kubeconfig written by q8s serve.
	workloadKubeconfigEnv = "KUBECONFIG"
)

// WorkloadMount carries the host workload directory and the pod's opt-in
// decision into quadlet generation. Dir is the host directory written by q8s
// serve; an empty Dir disables the feature. Enabled is true when
// WantsServiceAccountCredentials reports an opt-in.
type WorkloadMount struct {
	Dir     string
	BinDir  string
	Enabled bool
	// Namespace selects the per-namespace kubeconfig
	// (<mount>/ns/<namespace>/kubeconfig). The server sets it to the pod's
	// namespace. It is required when the mount is active: rendering an
	// active mount without a namespace would expose every namespace's
	// kubeconfig and is reported as an error.
	Namespace string
	// HostAliases are rendered as AddHost= lines. The server fills them for
	// hostNetwork pods with dnsPolicy ClusterFirstWithHostNet.
	HostAliases []HostAlias
	// SecretArgs carries server-computed command/args rendering for a workload
	// whose command or args reference Secret-derived environment variables.
	// It is render-time metadata, not a workload mount setting.
	SecretArgs *SecretArgsRender
}

// WorkloadMountFor returns the WorkloadMount for one pod spec and host
// directory. It is the single place that decides whether the pod opted in, so
// every render path agrees on the rule.
func WorkloadMountFor(spec *corev1.PodSpec, dir, binDir string) WorkloadMount {
	enabled := WantsServiceAccountCredentials(spec)
	return WorkloadMount{Dir: dir, BinDir: binDir, Enabled: enabled}
}

// WantsServiceAccountCredentials reports whether a pod spec opts in to the
// q8s workload credentials. A serviceAccountName is required, and the pod
// either leaves automountServiceAccountToken enabled (the default) or, with
// automount explicitly false, carries a projected volume with a
// serviceAccountToken source. That source writes no file in q8s: it only
// states the pod's intent to use the workload mount and KUBECONFIG, which is
// how the explicit kube-api-access pattern works without token files.
func WantsServiceAccountCredentials(spec *corev1.PodSpec) bool {
	if spec == nil || spec.ServiceAccountName == "" {
		return false
	}
	if spec.AutomountServiceAccountToken == nil || *spec.AutomountServiceAccountToken {
		return true
	}
	return podSpecProjectsServiceAccountToken(spec)
}

// podSpecProjectsServiceAccountToken reports whether any projected volume
// lists a serviceAccountToken source.
func podSpecProjectsServiceAccountToken(spec *corev1.PodSpec) bool {
	if spec == nil {
		return false
	}
	for i := range spec.Volumes {
		projected := spec.Volumes[i].Projected
		if projected == nil {
			continue
		}
		for j := range projected.Sources {
			if projected.Sources[j].ServiceAccountToken != nil {
				return true
			}
		}
	}
	return false
}

// active reports whether the workload mount should be rendered.
func (w WorkloadMount) active() bool {
	return w.Dir != "" && w.BinDir != "" && w.Enabled
}

// workloadMountArg normalises the optional generator argument. Callers that
// do not pass a WorkloadMount keep the historic rendering exactly.
func workloadMountArg(opts []WorkloadMount) WorkloadMount {
	if len(opts) == 0 {
		return WorkloadMount{}
	}
	return opts[0]
}

// writeWorkloadMount emits the read-only per-namespace kubeconfig mount, the
// credential socket mount, the binary mount and the KUBECONFIG environment
// line for a pod that opted in. Kubernetes mounts the credential into every
// container, so callers invoke this once per rendered container. An explicit
// KUBECONFIG in the container env wins over ours, so the environment line is
// skipped then (the volumes are still mounted).
func writeWorkloadMount(b *strings.Builder, workload WorkloadMount, c corev1.Container, userNS bool) error {
	if !workload.active() {
		return nil
	}
	if workload.Namespace == "" {
		return fmt.Errorf("active workload mount requires the pod's namespace: mounting the whole workload dir would expose the kubeconfigs of every namespace")
	}
	if err := validatePath("workloadDir", workload.Dir); err != nil {
		return err
	}
	if err := validatePath("workloadBinDir", workload.BinDir); err != nil {
		return err
	}
	if err := validateRefName("namespace", workload.Namespace); err != nil {
		return err
	}
	nsMountPath := WorkloadMountPath + "/ns/" + workload.Namespace
	nsDir := filepath.Join(workload.Dir, "ns", workload.Namespace)
	sockDir := filepath.Join(workload.Dir, "sock")
	b.WriteString(fmt.Sprintf("Volume=%s:%s%s\n", nsDir, nsMountPath, volumeOptions(true, "z", userNS, nil)))
	b.WriteString(fmt.Sprintf("Volume=%s:%s%s\n", sockDir, WorkloadSockMountPath, volumeOptions(true, "z", userNS, nil)))
	b.WriteString(fmt.Sprintf("Volume=%s:%s%s\n", workload.BinDir, WorkloadBinMountPath, volumeOptions(true, "z", userNS, nil)))
	if containerSetsEnv(c, workloadKubeconfigEnv) {
		return nil
	}
	line, err := envLine(workloadKubeconfigEnv, nsMountPath+"/kubeconfig")
	if err != nil {
		return err
	}
	b.WriteString(line)
	return nil
}

// containerSetsEnv reports whether the container declares the named
// environment variable explicitly. EnvFrom sources are not inspected: their
// values are not known at render time.
func containerSetsEnv(c corev1.Container, name string) bool {
	for _, env := range c.Env {
		if env.Name == name {
			return true
		}
	}
	return false
}
