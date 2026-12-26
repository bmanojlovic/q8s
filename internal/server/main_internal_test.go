package server

import (
	"context"
	"os"
	"reflect"
	"strconv"
	"testing"
)

// TestMain turns off waiting for a namespace network: the fake network ops
// of most tests have no subnet, and each render would wait for one. It also
// makes every image present and refuses real pulls and stops, so no test
// reaches the host's podman: the image-pull and delete tests install their
// own hooks.
func TestMain(m *testing.M) {
	podIPSubnetWait = 0
	imageExists = func(context.Context, string) (bool, error) { return true, nil }
	pullImage = func(_ context.Context, ref string) error {
		panic("test reached the real image pull for " + ref)
	}
	defaultPodmanCommand := reflect.ValueOf(podmanCommand).Pointer()
	stopContainerHook = func(ctx context.Context, container string, timeout int64) error {
		if reflect.ValueOf(podmanCommand).Pointer() == defaultPodmanCommand {
			panic("test reached the real podman stop for " + container)
		}
		_, err := podmanCommand(ctx, "stop", "-t", strconv.FormatInt(timeout, 10), container)
		return err
	}
	os.Exit(m.Run())
}
