package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"

	"q8s/internal/server"
)

// hookSocketPath is the hook socket next to the runtime files q8s serve writes.
// Rootless it is $XDG_RUNTIME_DIR/q8s/hook.sock, rootful /run/q8s/hook.sock,
// matching the workload socket and api.sock.
func hookSocketPath(d dirs) string {
	return filepath.Join(filepath.Dir(d.configDir), "hook.sock")
}

// cmdHook runs one unit hook. systemd invokes it through ExecStartPre,
// ExecStartPost and ExecStop in a q8s container unit.
func cmdHook() {
	if err := runHook(os.Args[2:], os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// runHook is cmdHook without the process exit, so tests can exercise it.
func runHook(args []string, stderr io.Writer) error {
	if len(args) != 1 {
		return fmt.Errorf("q8s hook: expected exactly one phase, pre, post, prestop or poststart")
	}
	phase := args[0]
	switch phase {
	case "pre", "post", "prestop", "poststart":
	default:
		return fmt.Errorf("q8s hook: unknown phase %q (expected pre, post, prestop or poststart)", phase)
	}

	rootful := os.Getuid() == 0
	return runHookAt(hookSocketPath(resolveDirs(rootful)), phase, stderr)
}

// runHookAt is the phase policy without the path lookup, so tests can use a
// socket below a temporary directory.
func runHookAt(socketPath, phase string, stderr io.Writer) error {
	err := server.FetchHook(socketPath, phase)
	if err == nil {
		return nil
	}
	// Post actions are best effort: a unit that already started is never
	// stopped by its post hook, whether q8s is unreachable or refuses or fails
	// the request (an ExecStartPost failure fails the unit and pushes it toward
	// systemd's start limit). preStop matches Kubernetes: a failed preStop hook
	// does not stop the termination. postStart does fail the start, as a failed
	// postStart hook kills the container in Kubernetes. A pre hook fails too:
	// its required actions are unknown, and systemd's Restart= retries.
	switch phase {
	case "post", "prestop":
		fmt.Fprintf(stderr, "warning: q8s hook %s: %v\n", phase, err)
		return nil
	}
	return fmt.Errorf("q8s hook %s: %w", phase, err)
}
