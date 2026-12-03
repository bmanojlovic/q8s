package main

import (
	"fmt"
	"io"
	"os"
	"strings"

	"q8s/internal/svcproxy"
)

// cmdSvcProxy is the rootless Service proxy helper. q8s starts it with
// `podman unshare --rootless-netns <q8s> svc-proxy --socket <path>`; it is not
// meant to be run by hand.
func cmdSvcProxy() {
	if err := runSvcProxy(os.Args[2:], os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// runSvcProxy is cmdSvcProxy without the process exit, so tests can exercise
// argument handling.
func runSvcProxy(args []string, stderr io.Writer) error {
	socketPath := ""
	for i := 0; i < len(args); i++ {
		switch arg := args[i]; {
		case arg == "--socket":
			i++
			if i >= len(args) {
				return fmt.Errorf("q8s svc-proxy: --socket requires a path")
			}
			socketPath = args[i]
		case strings.HasPrefix(arg, "--socket="):
			socketPath = strings.TrimPrefix(arg, "--socket=")
		default:
			return fmt.Errorf("q8s svc-proxy: unknown argument %q", arg)
		}
	}
	if socketPath == "" {
		return fmt.Errorf("q8s svc-proxy: --socket <path> is required")
	}
	logf := func(format string, a ...interface{}) {
		fmt.Fprintf(stderr, format+"\n", a...)
	}
	return svcproxy.Run(socketPath, logf)
}
