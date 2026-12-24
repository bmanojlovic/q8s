package server

import (
	"context"
	"os"
	"testing"
)

// TestMain turns off waiting for a namespace network: the fake network ops
// of most tests have no subnet, and each render would wait for one. It also
// makes every image present and refuses real pulls, so no test reaches the
// host's podman: the image-pull tests install their own hooks.
func TestMain(m *testing.M) {
	podIPSubnetWait = 0
	imageExists = func(context.Context, string) (bool, error) { return true, nil }
	pullImage = func(_ context.Context, ref string) error {
		panic("test reached the real image pull for " + ref)
	}
	os.Exit(m.Run())
}
