package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// deletePropagation parses the DELETE request's propagationPolicy and answers
// 400 BadRequest for a value Kubernetes does not accept.
func (s *Server) deletePropagation(w http.ResponseWriter, r *http.Request) (metav1.DeletionPropagation, bool) {
	policy, err := deletePropagationPolicy(r)
	if err != nil {
		s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", err.Error())
		return "", false
	}
	return policy, true
}

// protobufEnvelopeMagic starts every Kubernetes protobuf-encoded body.
var protobufEnvelopeMagic = []byte("k8s\x00")

// decodeDeleteOptions accepts DeleteOptions as JSON or, as client-go sends
// it when it is configured for protobuf, as the Kubernetes protobuf
// envelope (the "k8s\0" magic followed by a runtime.Unknown).
func decodeDeleteOptions(body []byte) (metav1.DeleteOptions, error) {
	var options metav1.DeleteOptions
	if raw, ok := bytes.CutPrefix(body, protobufEnvelopeMagic); ok {
		var unknown runtime.Unknown
		if err := unknown.Unmarshal(raw); err != nil {
			return options, err
		}
		err := options.Unmarshal(unknown.Raw)
		return options, err
	}
	err := json.Unmarshal(body, &options)
	return options, err
}

// resolveDeleteOptions reads DeleteOptions from the body and applies the
// query parameters, which take precedence, as they do in the Kubernetes API
// server.
func resolveDeleteOptions(r *http.Request) (metav1.DeleteOptions, error) {
	var options metav1.DeleteOptions
	body, err := readDeleteOptionsBody(r)
	if err != nil {
		return options, err
	}
	if len(body) > 0 {
		options, err = decodeDeleteOptions(body)
		if err != nil {
			return options, fmt.Errorf("decode DeleteOptions: %v", err)
		}
		// The API server still honours the deprecated field for old clients.
		//lint:ignore SA1019 kept for clients that still send orphanDependents
		if options.OrphanDependents != nil && *options.OrphanDependents {
			policy := metav1.DeletePropagationOrphan
			options.PropagationPolicy = &policy
		}
	}

	query := r.URL.Query()
	if value, ok := query["propagationPolicy"]; ok && len(value) > 0 {
		policy := metav1.DeletionPropagation(value[len(value)-1])
		options.PropagationPolicy = &policy
	}
	if value, ok := query["orphanDependents"]; ok && len(value) > 0 {
		orphan, err := strconv.ParseBool(value[len(value)-1])
		if err != nil {
			return options, fmt.Errorf("invalid orphanDependents value %q", value[len(value)-1])
		}
		if orphan {
			policy := metav1.DeletePropagationOrphan
			options.PropagationPolicy = &policy
		}
	}
	if value, ok := query["gracePeriodSeconds"]; ok && len(value) > 0 {
		raw := value[len(value)-1]
		grace, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return options, fmt.Errorf("invalid gracePeriodSeconds value %q", raw)
		}
		options.GracePeriodSeconds = &grace
	}
	if options.GracePeriodSeconds != nil && *options.GracePeriodSeconds < 0 {
		return options, fmt.Errorf("invalid gracePeriodSeconds value %d: must be non-negative", *options.GracePeriodSeconds)
	}
	return options, nil
}

func propagationPolicyFromOptions(options metav1.DeleteOptions) (metav1.DeletionPropagation, error) {
	policy := ""
	if options.PropagationPolicy != nil {
		policy = string(*options.PropagationPolicy)
	}
	switch metav1.DeletionPropagation(policy) {
	case "", metav1.DeletePropagationBackground:
		return metav1.DeletePropagationBackground, nil
	case metav1.DeletePropagationOrphan:
		return metav1.DeletePropagationOrphan, nil
	case metav1.DeletePropagationForeground:
		return metav1.DeletePropagationBackground, nil
	default:
		return "", fmt.Errorf("invalid propagationPolicy %q", policy)
	}
}

// deletePropagationPolicy reads propagationPolicy from the query string or a
// DeleteOptions body. Query parameters take precedence, as they do in the
// Kubernetes API server. Foreground is accepted and treated as Background:
// q8s has no finalizer-based foreground deletion, and the GC pass removes
// dependents after the owner is gone.
func deletePropagationPolicy(r *http.Request) (metav1.DeletionPropagation, error) {
	options, err := resolveDeleteOptions(r)
	if err != nil {
		return "", err
	}
	return propagationPolicyFromOptions(options)
}

// deletePodOptions resolves both the propagation policy and the optional
// explicit grace period of a Pod DELETE.
func (s *Server) deletePodOptions(w http.ResponseWriter, r *http.Request) (metav1.DeletionPropagation, *int64, bool) {
	options, err := resolveDeleteOptions(r)
	if err == nil {
		var policy metav1.DeletionPropagation
		policy, err = propagationPolicyFromOptions(options)
		if err == nil {
			return policy, options.GracePeriodSeconds, true
		}
	}
	s.respondStatus(w, http.StatusBadRequest, "BadRequest", "%s", err.Error())
	return "", nil, false
}

func readDeleteOptionsBody(r *http.Request) ([]byte, error) {
	if r.Body == nil || r.ContentLength == 0 {
		return nil, nil
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read DeleteOptions: %v", err)
	}
	if len(body) > maxRequestBodyBytes {
		return nil, fmt.Errorf("request body too large")
	}
	return body, nil
}

// deleteKindWithPropagation applies Orphan to the object's dependents before
// running the kind's normal delete. Background, and Foreground (which this
// implementation treats as Background), rely on the GC pass.
func (s *Server) deleteKindWithPropagation(policy metav1.DeletionPropagation, kind, namespace, name string, del func(ns, name string) error) error {
	if policy == metav1.DeletePropagationOrphan {
		if err := s.orphanDependents(kind, namespace, name); err != nil {
			return err
		}
		// A Deployment's normal delete also stops and removes its replica
		// pods. Orphaning must leave those pods running, so only the
		// Deployment entry is removed here.
		if kind == "Deployment" {
			return s.deleteObjectByName(kind, namespace, name, s.deleteDeploymentByNameOrphan)
		}
	}
	return s.deleteObjectByName(kind, namespace, name, del)
}

func (s *Server) deleteDeploymentByNameOrphan(namespace, name string) error {
	dep, err := s.config.Store.GetDeployment(namespace, name)
	if err != nil {
		return err
	}
	s.cancelImagePullsForDeployment(dep)
	if err := s.config.Store.DeleteDeployment(namespace, name); err != nil {
		return deleteStoreError("deployment", name, err)
	}
	return nil
}

func (s *Server) deletePodWithPropagation(policy metav1.DeletionPropagation, grace *int64, namespace, name string) (*corev1.Pod, error) {
	if policy == metav1.DeletePropagationOrphan {
		if err := s.orphanDependents("Pod", namespace, name); err != nil {
			return nil, err
		}
	}
	return s.deletePodForAPI(namespace, name, grace)
}
