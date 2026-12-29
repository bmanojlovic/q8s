// Package volumeown applies kubelet-style fsGroup ownership and permission
// bits to a volume directory tree. It is shared by the server's pre-start
// hook, the projected-volume writer and the rootless helper subcommand that
// runs inside `podman unshare`.
package volumeown

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"syscall"

	corev1 "k8s.io/api/core/v1"
)

// RequiredFileMode returns the permission bits kubelet ORs into every file of
// an fsGroup volume: 0440 for read-only volumes (Secret, ConfigMap, projected,
// downwardAPI) and 0660 for writable volumes (emptyDir, PVC).
func RequiredFileMode(readOnly bool) os.FileMode {
	if readOnly {
		return 0440
	}
	return 0660
}

// RequiredDirMode returns the bits kubelet ORs into every directory of an
// fsGroup volume: 0550 or 0770 plus the setgid bit so new children inherit
// the fsGroup.
func RequiredDirMode(readOnly bool) os.FileMode {
	bits := os.FileMode(0770) | os.ModeSetgid
	if readOnly {
		bits = os.FileMode(0550) | os.ModeSetgid
	}
	return bits
}

// ApplyFileMode ORs the required file bits into current, preserving every
// existing permission and special bit.
func ApplyFileMode(current os.FileMode, readOnly bool) os.FileMode {
	return current | RequiredFileMode(readOnly)
}

// ApplyDirMode ORs the required directory bits and setgid into current,
// preserving every existing permission and special bit.
func ApplyDirMode(current os.FileMode, readOnly bool) os.FileMode {
	return current | RequiredDirMode(readOnly)
}

// RootMatches reports whether a volume root already has the fsGroup gid and
// every required directory bit, which lets the OnRootMismatch policy skip the
// recursive walk.
func RootMatches(mode os.FileMode, actualGID, gid int64, readOnly bool) bool {
	if actualGID != gid {
		return false
	}
	required := RequiredDirMode(readOnly)
	return mode&required == required
}

// NormalizePolicy returns Always for an unset policy and rejects any policy
// Kubernetes does not define.
func NormalizePolicy(policy corev1.PodFSGroupChangePolicy) (corev1.PodFSGroupChangePolicy, error) {
	switch policy {
	case "", corev1.FSGroupChangeAlways:
		return corev1.FSGroupChangeAlways, nil
	case corev1.FSGroupChangeOnRootMismatch:
		return corev1.FSGroupChangeOnRootMismatch, nil
	default:
		return "", fmt.Errorf("unknown fsGroupChangePolicy %q", policy)
	}
}

// Apply walks root and sets the group to gid and the fsGroup mode bits on
// every entry. The owner uid is left unchanged. Symlinks are never followed:
// the link itself is chowned and its mode is left alone. An unset policy
// means Always; OnRootMismatch skips the walk when root already matches.
func Apply(root string, gid int64, readOnly bool, policy corev1.PodFSGroupChangePolicy) error {
	if root == "" || !filepath.IsAbs(root) {
		return fmt.Errorf("volume path %q is not absolute", root)
	}
	if gid < 0 || gid > int64(^uint32(0)) {
		return fmt.Errorf("fsGroup %d is out of range", gid)
	}
	policy, err := NormalizePolicy(policy)
	if err != nil {
		return err
	}
	info, err := os.Lstat(root)
	if err != nil {
		return fmt.Errorf("stat volume %s: %w", root, err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("stat volume %s: no stat details", root)
	}
	if policy == corev1.FSGroupChangeOnRootMismatch && RootMatches(info.Mode(), int64(st.Gid), gid, readOnly) {
		return nil
	}
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		info, err := entry.Info()
		if err != nil {
			return fmt.Errorf("stat %s: %w", path, err)
		}
		if err := os.Lchown(path, -1, int(gid)); err != nil {
			return fmt.Errorf("chgrp %s to %d: %w", path, gid, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		var mode os.FileMode
		if info.IsDir() {
			mode = ApplyDirMode(info.Mode(), readOnly)
		} else {
			mode = ApplyFileMode(info.Mode(), readOnly)
		}
		if err := os.Chmod(path, mode); err != nil {
			return fmt.Errorf("chmod %s: %w", path, err)
		}
		return nil
	})
}

// RunCLI implements the hidden `q8s volume-ownership` subcommand. The server
// runs it under `podman unshare` for rootless volumes so the gid is resolved
// inside the user namespace. Arguments are passed as argv; no manifest value
// ever becomes part of a shell string.
func RunCLI(args []string) error {
	var gid int64 = -1
	kind := ""
	policy := string(corev1.FSGroupChangeAlways)
	path := ""
	havePath := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch arg {
		case "-h", "--help":
			return fmt.Errorf("usage: q8s volume-ownership --gid N --kind read-only|writable [--policy Always|OnRootMismatch] -- PATH")
		case "--gid":
			if i+1 >= len(args) {
				return fmt.Errorf("volume-ownership: --gid requires a value")
			}
			i++
			n, err := strconv.ParseInt(args[i], 10, 64)
			if err != nil || n < 0 || n > int64(^uint32(0)) {
				return fmt.Errorf("volume-ownership: invalid gid %q", args[i])
			}
			gid = n
		case "--kind":
			if i+1 >= len(args) {
				return fmt.Errorf("volume-ownership: --kind requires a value")
			}
			i++
			kind = args[i]
			if kind != "read-only" && kind != "writable" {
				return fmt.Errorf("volume-ownership: unknown kind %q", kind)
			}
		case "--policy":
			if i+1 >= len(args) {
				return fmt.Errorf("volume-ownership: --policy requires a value")
			}
			i++
			policy = args[i]
		case "--":
			if i+2 != len(args) {
				return fmt.Errorf("volume-ownership: expected exactly one path after --")
			}
			path = args[i+1]
			havePath = true
			i = len(args)
		default:
			return fmt.Errorf("volume-ownership: unknown argument %q", arg)
		}
	}
	if gid < 0 {
		return fmt.Errorf("volume-ownership: --gid is required")
	}
	if kind == "" {
		return fmt.Errorf("volume-ownership: --kind is required")
	}
	if !havePath {
		return fmt.Errorf("volume-ownership: a volume path is required")
	}
	p, err := NormalizePolicy(corev1.PodFSGroupChangePolicy(policy))
	if err != nil {
		return fmt.Errorf("volume-ownership: %w", err)
	}
	return Apply(path, gid, kind == "read-only", p)
}
