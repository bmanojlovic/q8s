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

// cmdHook runs one unit hook. systemd invokes it through ExecStartPre and
// ExecStartPost in every q8s container unit.
func cmdHook() {
	if err := runHook(os.Args[2:], os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// runHook is cmdHook without the process exit, so tests can exercise it.
func runHook(args []string, stderr io.Writer) error {
	if len(args) != 1 {
		return fmt.Errorf("q8s hook: expected exactly one phase, pre or post")
	}
	phase := args[0]
	switch phase {
	case "pre", "post":
	default:
		return fmt.Errorf("q8s hook: unknown phase %q (expected pre or post)", phase)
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
	// systemd's start limit). A pre hook fails instead: its required actions
	// are unknown, and systemd's Restart= retries the start.
	if phase == "post" {
		fmt.Fprintf(stderr, "warning: q8s hook post: %v\n", err)
		return nil
	}
	return fmt.Errorf("q8s hook %s: %w", phase, err)
}
