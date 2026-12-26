package main

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"

	"q8s/internal/names"
	"q8s/internal/podman"
	"q8s/internal/store"
)

// podmanSystemdUnitLabel is the label Podman puts on a container it started
// from a systemd unit. Its value is the unit name, e.g. ns_pod-pod.service.
const podmanSystemdUnitLabel = "PODMAN_SYSTEMD_UNIT"

// orphanRemoveTimeout bounds one orphan removal. Reconcile runs again on the
// next tick, so a removal that outlives this is simply retried then.
const orphanRemoveTimeout = 2 * time.Minute

// Test seams. Reconcile must be exercisable without a real Podman.
var (
	listOwnedContainers = podman.ListOwnedWithEphemeral
	containerNetworkIPs = podman.ContainerNetworkIPs
	removeOrphan        = func(ctx context.Context, isPod bool, target string) error {
		args := []string{"rm", "-f", "--ignore", target}
		if isPod {
			args = []string{"pod", "rm", "-f", "--ignore", target}
		}
		out, err := exec.CommandContext(ctx, "podman", args...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("podman %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
		return nil
	}
)

// orphanRemovals holds the target of every removal still in flight. A later
// reconcile pass that sees the same object while its removal runs must not
// start a second command; the entry is dropped once the command finishes, so
// a failed removal is retried by the next pass.
var orphanRemovals sync.Map

// isOrphanContainer reports whether a q8s-labeled container is an orphan: its
// Podman systemd unit label points at a unit that systemd no longer has a
// file for and that is not running. A container without that label was
// started by hand (or by something other than q8s) and keeps the historical
// import behaviour. Ephemeral containers and containers whose unit is still
// active, activating or deactivating are never orphans, and neither is
// anything when no unit manager is available.
//
// target is the Podman object to remove: the Podman pod (its ID, or its name
// derived from the labels) for an infra container (unit ending in
// "-pod.service"), otherwise the container ID.
func isOrphanContainer(c podman.ContainerInfo, mgr unitManager) (orphan, isPod bool, target string) {
	unit := c.Labels[podmanSystemdUnitLabel]
	// A running container is never an orphan, and skipping it keeps the
	// systemctl call off the hot path: only exited or created containers
	// are checked, and those are few.
	if unit == "" || c.IsEphemeral() || mgr == nil || c.State == "running" {
		return false, false, ""
	}
	state, err := mgr.UnitState(unit)
	if err != nil || state == nil {
		return false, false, ""
	}
	if state.Load != "not-found" || (state.Active != "inactive" && state.Active != "failed") {
		return false, false, ""
	}
	if strings.HasSuffix(unit, "-pod.service") {
		// The pod ID from podman ps names exactly the pod this infra
		// container belongs to; the name derived from labels is only the
		// fallback for a listing without it.
		if c.Pod != "" {
			return true, true, c.Pod
		}
		ns, name := c.PodNamespace(), c.PodName()
		if !isValidObjectName(ns) || !isValidObjectName(name) {
			// Labels are attacker-controllable; never build a host name
			// from values the API would reject.
			return false, false, ""
		}
		return true, true, names.Host(names.KindPod, ns, name)
	}
	return true, false, c.ID
}

// removeOrphanAsync removes one orphan in the background, at most once per
// target at a time. A failure is logged and retried by the next reconcile
// pass.
func removeOrphanAsync(isPod bool, target string) {
	if _, loaded := orphanRemovals.LoadOrStore(target, struct{}{}); loaded {
		return
	}
	go func() {
		defer orphanRemovals.Delete(target)
		ctx, cancel := context.WithTimeout(context.Background(), orphanRemoveTimeout)
		defer cancel()
		kind := "container"
		if isPod {
			kind = "podman pod"
		}
		if err := removeOrphan(ctx, isPod, target); err != nil {
			fmt.Printf("remove orphaned %s %s: %v\n", kind, target, err)
			return
		}
		fmt.Printf("removed orphaned %s %s\n", kind, target)
	}()
}

// wouldRestoreOrImport reports whether the reconcile would create anything
// for c: its owning Deployment or its pod is missing from the store.
func wouldRestoreOrImport(st *store.Store, c podman.ContainerInfo, ns, name string) bool {
	if depName := c.PodDeployment(); depName != "" {
		if _, err := st.GetDeployment(ns, depName); err != nil {
			return true
		}
	}
	_, err := st.GetPod(ns, name)
	return err != nil
}

// unitDeactivating reports whether the systemd unit that runs c is stopping.
// A delete stops the units before it removes the object, and the stop can
// take the whole termination grace period, during which podman still lists
// the container as running. Such a container must never bring back the
// Deployment or Pod that was just deleted.
func unitDeactivating(c podman.ContainerInfo, mgr unitManager) bool {
	unit := c.Labels[podmanSystemdUnitLabel]
	if unit == "" || mgr == nil {
		return false
	}
	state, err := mgr.UnitState(unit)
	return err == nil && state != nil && state.Active == "deactivating"
}
