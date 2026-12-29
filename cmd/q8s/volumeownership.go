package main

import (
	"fmt"
	"os"

	"q8s/internal/volumeown"
)

const volumeOwnershipUsage = `Usage: q8s volume-ownership --gid N --kind read-only|writable [--policy Always|OnRootMismatch] -- PATH

Applies fsGroup ownership and kubelet mode bits to one volume directory.
q8s serve runs it under podman unshare for rootless volumes.
`

// cmdVolumeOwnership is the hidden helper run under `podman unshare` so the
// fsGroup gid resolves to its mapped subordinate gid inside the user
// namespace.
func cmdVolumeOwnership() {
	if err := runVolumeOwnership(os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func runVolumeOwnership(args []string) error {
	return volumeown.RunCLI(args)
}
