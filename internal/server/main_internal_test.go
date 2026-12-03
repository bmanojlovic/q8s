package server

import (
	"os"
	"testing"
)

// TestMain turns off waiting for a namespace network: the fake network ops
// of most tests have no subnet, and each render would wait for one.
func TestMain(m *testing.M) {
	podIPSubnetWait = 0
	os.Exit(m.Run())
}
