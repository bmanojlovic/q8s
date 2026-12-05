package server

import (
	corev1 "k8s.io/api/core/v1"

	"q8s/internal/quadlet"
)

// hostPortWaitMessage is the message Kubernetes uses for a pod that cannot be
// scheduled because another pod holds one of its host ports.
const hostPortWaitMessage = "0/1 nodes are available: 1 node(s) didn't have free ports for the requested pod ports."

// podHostPortClaims returns the host ports a pod spec claims: every explicit
// hostPort, plus one claim per containerPort when the pod is on the host
// network and that port has no hostPort (hostPort defaults to containerPort
// there). Init containers are included, as in hostPortClaimsForWorkload.
func podHostPortClaims(spec *corev1.PodSpec) []hostPortClaim {
	if spec == nil {
		return nil
	}
	var claims []hostPortClaim
	for _, container := range quadlet.AllContainers(spec) {
		for _, port := range container.Ports {
			if port.HostPort != 0 {
				claims = append(claims, hostPortClaim{
					Port:  port.HostPort,
					Addr:  normalizeHostPortAddr(port.HostIP),
					Proto: normalizeHostPortProto(port.Protocol),
					Kind:  "hostPort",
				})
				continue
			}
			if !spec.HostNetwork || port.ContainerPort == 0 {
				continue
			}
			claims = append(claims, hostPortClaim{
				Port:  port.ContainerPort,
				Addr:  normalizeHostPortAddr(port.HostIP),
				Proto: normalizeHostPortProto(port.Protocol),
				Kind:  "containerPort",
			})
		}
	}
	return claims
}

// firstHostPortConflict reports whether any host port claim of spec overlaps a
// claim of another stored pod that holds its ports. The same namespace/name is
// skipped so a recreated instance never blocks itself. A pod holds nothing
// while it is Succeeded or Failed, or while it waits for a device or a host
// port: those waits mean it was never rendered. Sibling replicas of one
// Deployment do count, as in Kubernetes. The in-memory store is the only
// source, so this makes no podman, systemd or filesystem call.
func (s *Server) firstHostPortConflict(spec *corev1.PodSpec, selfNS, selfName string) bool {
	claims := podHostPortClaims(spec)
	if len(claims) == 0 {
		return false
	}
	for _, other := range s.config.Store.AllPods() {
		if other == nil || (other.Namespace == selfNS && other.Name == selfName) {
			continue
		}
		if other.Status.Phase == corev1.PodSucceeded || other.Status.Phase == corev1.PodFailed {
			continue
		}
		if podWaitingForDevice(other) || podWaitingForHostPort(other) {
			// A pod that is itself waiting has not been rendered and holds
			// nothing, so it must not keep another pod waiting.
			continue
		}
		for _, held := range podHostPortClaims(&other.Spec) {
			for _, claim := range claims {
				if hostPortClaimsOverlap(claim, held) {
					return true
				}
			}
		}
	}
	return false
}

// podWaitingForHostPort reports whether pod carries the exact host port wait
// marker. Only that message counts, so a device wait or any other
// Unschedulable condition is never mistaken for it.
func podWaitingForHostPort(pod *corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodScheduled &&
			c.Status == corev1.ConditionFalse &&
			c.Reason == deviceWaitReason &&
			c.Message == hostPortWaitMessage {
			return true
		}
	}
	return false
}

func (s *Server) markPodWaitingForHostPort(ns, name string) {
	s.markPodWaiting("host port wait", ns, name, hostPortWaitMessage)
}

func (s *Server) clearPodWaitingForHostPort(ns, name string) {
	s.clearPodWaiting("host port wait", ns, name, podWaitingForHostPort, func(c corev1.PodCondition) bool {
		return c.Message == hostPortWaitMessage
	})
}
