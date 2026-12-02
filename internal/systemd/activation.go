package systemd

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
)

// FDNameHook is the FileDescriptorName of q8s-hook.socket.
const FDNameHook = "hook"

// ListenersFromSystemd creates the API and hook net.Listeners from systemd
// socket activation file descriptors (LISTEN_FDS / LISTEN_FDNAMES). File
// descriptors start at 3 (stdin=0, stdout=1, stderr=2). hook is nil when the
// activated socket set has no hook stream, for example an old q8s.socket from
// before the upgrade; the caller then creates the hook socket itself. The API
// listeners stay in fd order, so listeners[0] is TCP and listeners[1] is the
// Unix socket, exactly as before.
func ListenersFromSystemd() ([]net.Listener, net.Listener, error) {
	fdsStr := os.Getenv("LISTEN_FDS")
	if fdsStr == "" {
		return nil, nil, nil // not socket-activated
	}

	count, err := strconv.Atoi(fdsStr)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid LISTEN_FDS value %q: %w", fdsStr, err)
	}
	fdNames := strings.Split(os.Getenv("LISTEN_FDNAMES"), ":")
	apiFDs, hookFD, err := selectActivatedListeners(fdNames, count)
	if err != nil {
		return nil, nil, err
	}

	open := func(index int) (net.Listener, error) {
		// fd 3 is LISTEN_FDS index 0.
		fd := uint(3 + index)
		f := os.NewFile(uintptr(fd), "")
		if f == nil {
			return nil, fmt.Errorf("could not open fd %d", fd)
		}
		listener, err := net.FileListener(f)
		f.Close()
		if err != nil {
			return nil, fmt.Errorf("failed to create listener from fd %d (name=%q): %w", fd, activatedName(fdNames, index), err)
		}
		return listener, nil
	}

	var api []net.Listener
	for _, index := range apiFDs {
		listener, err := open(index)
		if err != nil {
			for _, opened := range api {
				opened.Close()
			}
			return nil, nil, err
		}
		api = append(api, listener)
	}
	var hook net.Listener
	if hookFD >= 0 {
		hook, err = open(hookFD)
		if err != nil {
			for _, opened := range api {
				opened.Close()
			}
			return nil, nil, err
		}
	}
	return api, hook, nil
}

// selectActivatedListeners maps the LISTEN_FDNAMES entries to fd indices.
// The hook socket comes from its own unit, q8s-hook.socket, whose
// FileDescriptorName=hook names its one fd; systemd names every fd of a
// socket unit alike, so the streams of q8s.socket (TCP, then api.sock) carry
// the unit's default name and stay the API listeners in fd order. hookFD is
// -1 when no fd is named hook (q8s-hook.socket not installed yet).
func selectActivatedListeners(names []string, count int) ([]int, int, error) {
	if count < 0 {
		return nil, -1, fmt.Errorf("invalid socket activation descriptor count %d", count)
	}
	var api []int
	hookFD := -1
	for index := 0; index < count; index++ {
		if activatedName(names, index) != FDNameHook {
			api = append(api, index)
			continue
		}
		if hookFD >= 0 {
			return nil, -1, fmt.Errorf("socket activation has more than one %q stream", FDNameHook)
		}
		hookFD = index
	}
	return api, hookFD, nil
}

func activatedName(names []string, index int) string {
	if index < 0 || index >= len(names) {
		return ""
	}
	return names[index]
}

// DefaultListeners returns listeners for the default addresses.
// Used when not socket-activated (e.g., during development).
func DefaultListeners(port int) ([]net.Listener, error) {
	var listeners []net.Listener

	tcp, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return nil, fmt.Errorf("failed to listen on TCP :%d: %w", port, err)
	}
	listeners = append(listeners, tcp)

	// Unix socket
	xdgRuntime := os.Getenv("XDG_RUNTIME_DIR")
	if xdgRuntime == "" {
		xdgRuntime = "/run"
	}
	unixPath := xdgRuntime + "/q8s/api.sock"
	if err := os.MkdirAll(xdgRuntime+"/q8s", 0755); err != nil {
		tcp.Close()
		return nil, fmt.Errorf("failed to create socket directory: %w", err)
	}
	unix, err := net.Listen("unix", unixPath)
	if err != nil {
		tcp.Close()
		return nil, fmt.Errorf("failed to listen on Unix socket %s: %w", unixPath, err)
	}
	listeners = append(listeners, unix)

	return listeners, nil
}
