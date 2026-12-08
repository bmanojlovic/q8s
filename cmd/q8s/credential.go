package main

import (
	"fmt"
	"io"
	"os"

	"q8s/internal/server"
)

// workloadSocketCandidates is the order the exec credential plugin looks for
// its socket in when Q8S_WORKLOAD_SOCKET is not set. The first entry is where
// current pods see it; the next one is an old pod that still mounts the whole
// workload directory, the last one a pod from before the socket moved into its
// own directory.
var workloadSocketCandidates = []string{
	"/var/run/q8s/sock/sa.sock",
	"/var/run/q8s/workload/sock/sa.sock",
	"/var/run/q8s/workload/sa.sock",
}

// defaultWorkloadSocket is where the kubeconfig q8s serve generates points
// its exec credential plugin. The server listens on this path inside pods.
const defaultWorkloadSocket = "/var/run/q8s/sock/sa.sock"

// cmdCredential prints the ExecCredential for the calling pod's service
// account. It is the exec credential plugin command in the workload
// kubeconfig, and can also be run by hand inside the pod.
func cmdCredential() {
	if err := runCredential(os.Args[2:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// runCredential is cmdCredential without the process exit, so tests can
// exercise the command.
func runCredential(args []string, stdout, stderr io.Writer) error {
	for _, arg := range args {
		switch arg {
		case "-h", "--help":
			_, err := fmt.Fprint(stdout, credentialUsage)
			return err
		default:
			return fmt.Errorf("unknown argument %q", arg)
		}
	}

	socketPath := resolveWorkloadSocket(os.Getenv, os.Stat)
	data, err := server.FetchWorkloadCredential(socketPath)
	if err != nil {
		return fmt.Errorf("q8s credential: %w", err)
	}
	_, err = stdout.Write(data)
	return err
}

// resolveWorkloadSocket picks the socket the plugin connects to: the
// Q8S_WORKLOAD_SOCKET override, else the first candidate path that exists. If
// none exists the first candidate is returned so the connection error names
// the current location. getenv and stat are parameters so tests can exercise
// the order without creating sockets at the real paths.
func resolveWorkloadSocket(getenv func(string) string, stat func(string) (os.FileInfo, error)) string {
	if path := getenv("Q8S_WORKLOAD_SOCKET"); path != "" {
		return path
	}
	for _, path := range workloadSocketCandidates {
		if _, err := stat(path); err == nil {
			return path
		}
	}
	return defaultWorkloadSocket
}
