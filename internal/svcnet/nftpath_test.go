package svcnet

import (
	"errors"
	"testing"
)

// The tests compare command lines with a bare "nft"; production resolves the
// absolute path (a user service's PATH often lacks sbin).
func init() {
	nftPathFunc = func() string { return "nft" }
}

func TestMissingNetnsLooksOnlyAtStderr(t *testing.T) {
	notFound := &commandError{cmd: "podman unshare --rootless-netns nft -f -", err: errors.New(`exec: "nft": executable file not found in $PATH`)}
	if isMissingRootlessNetns(notFound) {
		t.Fatal("a missing nft binary was treated as a missing netns")
	}
	missing := &commandError{cmd: "podman unshare --rootless-netns nft -f -", err: errors.New("exit status 125"), stderr: "Error: rootless netns: no such file or directory"}
	if !isMissingRootlessNetns(missing) {
		t.Fatal("podman's missing rootless netns error was not recognised")
	}
}
