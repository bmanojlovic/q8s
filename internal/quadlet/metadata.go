package quadlet

import (
	"bytes"
	"strings"
)

// restartedAtAnnotation is the kubectl annotation that asks for a rollout.
// It looks like a user annotation but the rendered unit writes it precisely
// so that `kubectl rollout restart` changes the file and restarts the pod, so
// a change to it is never metadata-only.
const restartedAtAnnotation = "kubectl.kubernetes.io/restartedAt"

// StripUserMetadata returns content without the pod's own user labels and
// annotations: every Label= line of a user label, its PodmanArgs=--label=
// twin on a .pod, and every Annotation= line of a user annotation. The
// identity labels (io.kubernetes.*, q8s.io/*, app.kubernetes.io/managed-by
// and the template hash) stay, and so does every other line, so two renders
// that differ only in user metadata normalize to the same bytes.
//
// This is the comparison helper for the metadata-only rule: a pod label or
// annotation change rewrites the quadlet file but must not restart the unit,
// because podman cannot change labels on a running container anyway (see
// docs/resources.md). All other content, the image or an environment line for
// example, still differs after stripping and keeps restarting the unit.
func StripUserMetadata(content []byte) []byte {
	lines := strings.Split(string(content), "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		if isUserMetadataLine(line) {
			continue
		}
		kept = append(kept, line)
	}
	return []byte(strings.Join(kept, "\n"))
}

// UserMetadataOnly reports whether two renditions of the same unit differ
// only in the pod's own user labels and annotations. Identical content is not
// a metadata-only change: nothing changed at all, and callers compare only
// files they are about to write.
func UserMetadataOnly(oldContent, newContent []byte) bool {
	if bytes.Equal(oldContent, newContent) {
		return false
	}
	return bytes.Equal(stripForCompare(oldContent), stripForCompare(newContent))
}

// stripForCompare is StripUserMetadata plus the template-hash label. The hash
// is derived from the rest of the content, so when everything else is equal
// a different hash only means the hash input changed (user metadata, or an
// older q8s that hashed the labels too). Without this, the first start after
// upgrading from a q8s that hashed user labels would restart every pod that
// has labels.
func stripForCompare(content []byte) []byte {
	lines := strings.Split(string(StripUserMetadata(content)), "\n")
	kept := lines[:0]
	for _, line := range lines {
		if strings.HasPrefix(line, "Label="+TemplateHashLabel+"=") || strings.HasPrefix(line, podLabelArgPrefix+TemplateHashLabel+"=") {
			continue
		}
		kept = append(kept, line)
	}
	return []byte(strings.Join(kept, "\n"))
}

// isUserMetadataLine reports whether one rendered unit line carries user
// metadata. Quoting does not matter for the key: a label value may not
// contain whitespace or quotes, and an annotation key never contains an '=',
// so the key is the text before the first '=' of the assignment.
func isUserMetadataLine(line string) bool {
	if rest, ok := strings.CutPrefix(line, podLabelArgPrefix); ok {
		key, _, _ := strings.Cut(rest, "=")
		return key != "" && !reservedContainerLabel(key)
	}
	if rest, ok := strings.CutPrefix(line, "Label="); ok {
		key, _, _ := strings.Cut(rest, "=")
		return key != "" && !reservedContainerLabel(key)
	}
	if rest, ok := strings.CutPrefix(line, "Annotation="); ok {
		key, _, _ := strings.Cut(rest, "=")
		return userAnnotationKey(key)
	}
	return false
}

// userAnnotationKey reports whether an annotation key is plain user metadata.
// q8s.io/* annotations drive the rendered container (ulimits, user namespace
// size, socket activation, network attachment, the Job pod address), so a
// change to one of them has to reach the container and keeps its restart.
// kubectl.kubernetes.io/restartedAt is a rollout trigger by design.
func userAnnotationKey(key string) bool {
	if key == "" {
		return false
	}
	if strings.HasPrefix(key, "q8s.io/") {
		return false
	}
	return key != restartedAtAnnotation
}
