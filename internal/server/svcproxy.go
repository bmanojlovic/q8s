package server

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	corev1 "k8s.io/api/core/v1"

	"q8s/internal/quadlet"
	"q8s/internal/svcnet"
	"q8s/internal/svcproxy"
	"q8s/internal/systemd"
)

// svcProxyTarget is one host listener q8s has to create for a rootless
// hostNetwork pod. Key is "<namespace>/<service>/<port>".
type svcProxyTarget struct {
	Key       string
	Namespace string
	Service   string
	Port      int32
	Listen    string // 127.53.A.B:<service port> in the host netns
	Target    string // <clusterIP>:<service port> inside the rootless netns
}

// svcProxyHelper is the manager side of the helper connection. Tests use a
// fake to observe add and remove without a process or a unix socket.
type svcProxyHelper interface {
	Add(key, target string, fd int) error
	Remove(key string) error
}

// svcProxyListener is one listener q8s owns in the host network namespace.
type svcProxyListener struct {
	target   svcProxyTarget
	listener net.Listener
}

// svcProxyListeners keeps the host listeners in sync with the desired set and
// mirrors add and remove messages to the helper.
type svcProxyListeners struct {
	listen     func(network, address string) (net.Listener, error)
	logf       func(format string, args ...interface{})
	bindFailed func(target svcProxyTarget, err error)
	current    map[string]*svcProxyListener
	sent       map[string]string
	bindWarned map[string]bool
}

func newSvcProxyListeners(
	listen func(network, address string) (net.Listener, error),
	logf func(format string, args ...interface{}),
	bindFailed func(target svcProxyTarget, err error),
) *svcProxyListeners {
	if listen == nil {
		listen = net.Listen
	}
	if logf == nil {
		logf = func(string, ...interface{}) {}
	}
	return &svcProxyListeners{
		listen:     listen,
		logf:       logf,
		bindFailed: bindFailed,
		current:    make(map[string]*svcProxyListener),
		sent:       make(map[string]string),
		bindWarned: make(map[string]bool),
	}
}

// resetSent forgets which listeners the helper has. The next apply sends the
// complete current set, which is what a new helper needs.
func (l *svcProxyListeners) resetSent() {
	l.sent = make(map[string]string)
}

// closeAll closes every host listener without talking to the helper. It is
// used when the helper is stopped because the desired set became empty.
func (l *svcProxyListeners) closeAll() {
	for key, cur := range l.current {
		_ = cur.listener.Close()
		delete(l.current, key)
	}
	l.resetSent()
}

// apply makes the host listeners and the helper match desired. A bind error
// leaves that one key for the next pass; a helper error is returned so the
// caller can restart the helper and resend the complete set.
func (l *svcProxyListeners) apply(desired map[string]svcProxyTarget, helper svcProxyHelper) error {
	for _, key := range sortedSvcProxyKeys(l.current) {
		cur := l.current[key]
		want, keep := desired[key]
		if keep && want.Listen == cur.target.Listen && want.Target == cur.target.Target {
			continue
		}
		_ = cur.listener.Close()
		delete(l.current, key)
		delete(l.sent, key)
		if helper != nil {
			if err := helper.Remove(key); err != nil {
				return err
			}
		}
	}

	for _, key := range sortedSvcProxyKeys(desired) {
		want := desired[key]
		if _, ok := l.current[key]; ok {
			continue
		}
		listener, err := l.listen("tcp4", want.Listen)
		if err != nil {
			l.reportBindError(want, err)
			continue
		}
		l.current[key] = &svcProxyListener{target: want, listener: listener}
	}

	if helper == nil {
		return nil
	}
	for _, key := range sortedSvcProxyKeys(l.sent) {
		if _, ok := l.current[key]; ok {
			continue
		}
		if err := helper.Remove(key); err != nil {
			return err
		}
		delete(l.sent, key)
	}
	for _, key := range sortedSvcProxyKeys(l.current) {
		cur := l.current[key]
		if l.sent[key] == cur.target.Target {
			continue
		}
		file, err := svcProxyListenerFile(cur.listener)
		if err != nil {
			l.logf("service proxy: %s: %v", key, err)
			continue
		}
		err = helper.Add(key, cur.target.Target, int(file.Fd()))
		file.Close()
		if err != nil {
			return err
		}
		l.sent[key] = cur.target.Target
	}
	return nil
}

func (l *svcProxyListeners) reportBindError(target svcProxyTarget, err error) {
	if !svcProxyPermissionDenied(err) {
		l.logf("service proxy: cannot listen on %s for Service %s/%s port %d: %v",
			target.Listen, target.Namespace, target.Service, target.Port, err)
		return
	}
	if l.bindWarned[target.Key] {
		return
	}
	l.bindWarned[target.Key] = true
	l.logf("service proxy: cannot listen on %s for Service %s/%s port %d: %v; ports below net.ipv4.ip_unprivileged_port_start need a higher value (sysctl net.ipv4.ip_unprivileged_port_start=%d and a sysctl.d file)",
		target.Listen, target.Namespace, target.Service, target.Port, err, target.Port)
	if l.bindFailed != nil {
		l.bindFailed(target, err)
	}
}

func svcProxyPermissionDenied(err error) bool {
	return errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM)
}

// svcProxyListenerFile duplicates the listener's descriptor. The returned
// file is closed after the descriptor was sent; the kernel keeps its own
// reference in the helper.
func svcProxyListenerFile(listener net.Listener) (*os.File, error) {
	type fileListener interface {
		File() (*os.File, error)
	}
	if fl, ok := listener.(fileListener); ok {
		return fl.File()
	}
	return nil, fmt.Errorf("listener %T has no file descriptor", listener)
}

func sortedSvcProxyKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// svcProxyDesired computes the complete listener set from the store. Only a
// namespace with at least one stored hostNetwork pod using
// ClusterFirstWithHostNet contributes, and only TCP ports of Services with a
// ClusterIP are proxied. UDP has no proxy in this step. A headless or
// ExternalName Service has no ClusterIP and is skipped by ClusterIPv4.
func (s *Server) svcProxyDesired() map[string]svcProxyTarget {
	desired := make(map[string]svcProxyTarget)
	if s.config.Store == nil {
		return desired
	}
	namespaces := make(map[string]bool)
	for _, pod := range s.config.Store.AllPods() {
		if pod != nil && hostNetworkNeedsServiceNames(&pod.Spec) {
			namespaces[pod.Namespace] = true
		}
	}
	for _, dep := range s.config.Store.AllDeployments() {
		if dep != nil && deploymentReplicas(dep) > 0 && hostNetworkNeedsServiceNames(&dep.Spec.Template.Spec) {
			namespaces[dep.Namespace] = true
		}
	}
	if len(namespaces) == 0 {
		return desired
	}
	serviceCIDR := s.config.Store.ServiceCIDR()
	// A hostPort, nodePort or socket listens on all addresses, and Linux
	// refuses that bind while a listener holds the same port on one address.
	// The workload's listener wins: proxying its port would keep the pod from
	// starting, and its wildcard listener already answers on 127.53.x.y.
	claims := s.existingHostPortClaims("", "", "", "")
	claimed := func(listenIP string, port int32) bool {
		candidate := hostPortClaim{Port: port, Addr: listenIP, Proto: "TCP"}
		for _, claim := range claims {
			if hostPortClaimsOverlap(candidate, claim) {
				return true
			}
		}
		return false
	}
	for _, svc := range s.config.Store.AllServices() {
		if svc == nil || !namespaces[svc.Namespace] || svc.Spec.Type == corev1.ServiceTypeExternalName {
			continue
		}
		clusterIP := svcnet.ClusterIPv4(svc.Spec.ClusterIP)
		if clusterIP == "" {
			continue
		}
		listenIP, ok := svcnet.LoopbackForClusterIP(clusterIP, serviceCIDR)
		if !ok {
			continue
		}
		seen := make(map[int32]bool)
		for _, port := range svc.Spec.Ports {
			protocol := strings.ToLower(string(port.Protocol))
			if protocol == "" {
				protocol = "tcp"
			}
			if protocol != "tcp" || port.Port < 1 || port.Port > 65535 || seen[port.Port] || claimed(listenIP, port.Port) {
				continue
			}
			seen[port.Port] = true
			key := fmt.Sprintf("%s/%s/%d", svc.Namespace, svc.Name, port.Port)
			desired[key] = svcProxyTarget{
				Key:       key,
				Namespace: svc.Namespace,
				Service:   svc.Name,
				Port:      port.Port,
				Listen:    net.JoinHostPort(listenIP, strconv.Itoa(int(port.Port))),
				Target:    net.JoinHostPort(clusterIP, strconv.Itoa(int(port.Port))),
			}
		}
	}
	return desired
}

// svcProxyState is the background helper lifecycle state of one Server.
type svcProxyState struct {
	mu      sync.Mutex
	running bool
	trigger chan struct{}
	stop    chan struct{}
	// restart asks the loop to replace a helper that is still running but
	// lives in a recreated network namespace.
	restart bool
}

type svcProxyAcceptResult struct {
	conn *net.UnixConn
	err  error
}

// svcProxyEnabled reports whether this server has everything the rootless
// Service proxy needs: rootless mode, a runtime directory for its socket and
// the path of the running q8s binary (the same path unit hooks use).
func (s *Server) svcProxyEnabled() bool {
	return s.config.Mode == systemd.ModeRootless &&
		s.config.ConfigDir != "" &&
		s.config.Store != nil &&
		quadlet.HookBinary() != ""
}

// svcProxyChanged schedules a reconcile. It never blocks the caller and never
// runs two reconciles at once; a burst collapses into one pass.
func (s *Server) svcProxyChanged() {
	s.svcProxySignal(false)
}

// svcProxyRestart schedules a reconcile that replaces the helper even when its
// process is still alive. A recreated rootless network namespace leaves the
// old helper running in a namespace that no longer carries ClusterIP traffic.
func (s *Server) svcProxyRestart() {
	s.svcProxySignal(true)
}

func (s *Server) svcProxySignal(restart bool) {
	if !s.svcProxyEnabled() {
		return
	}
	st := &s.svcProxy
	st.mu.Lock()
	if restart {
		st.restart = true
	}
	if !st.running {
		st.running = true
		st.trigger = make(chan struct{}, 1)
		st.stop = make(chan struct{})
		go s.svcProxyLoop(st)
	}
	trigger := st.trigger
	st.mu.Unlock()
	select {
	case trigger <- struct{}{}:
	default:
	}
}

// takeSvcProxyRestart reports and clears a pending forced restart.
func (st *svcProxyState) takeSvcProxyRestart() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	restart := st.restart
	st.restart = false
	return restart
}

// SyncServiceProxy is the sync-loop pass. The desired set is computed from
// the store and diffed against the current listeners, so an unchanged pass
// opens no socket and sends no message.
func (s *Server) SyncServiceProxy() {
	s.svcProxyChanged()
}

// stopSvcProxy stops the helper goroutine. The helper also exits on its own
// when q8s closes the control connection, but stopping here avoids leaving it
// behind during a graceful shutdown.
func (s *Server) stopSvcProxy() {
	st := &s.svcProxy
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.stop != nil {
		close(st.stop)
		st.stop = nil
	}
	st.running = false
}

func (s *Server) svcProxyLoop(st *svcProxyState) {
	socketPath := filepath.Join(filepath.Dir(s.config.ConfigDir), "svc-proxy.sock")
	logf := func(format string, args ...interface{}) {
		fmt.Printf("service proxy: "+format+"\n", args...)
	}
	listeners := newSvcProxyListeners(net.Listen, logf, s.svcProxyBindFailed)

	var control *net.UnixListener
	var accepted <-chan svcProxyAcceptResult
	var helper *svcproxy.Client
	var process *exec.Cmd
	var wait <-chan error
	var timer *time.Timer
	var timerC <-chan time.Time
	backoff := time.Second
	var nextStart time.Time

	stopTimer := func() {
		if timer != nil {
			timer.Stop()
		}
		timer = nil
		timerC = nil
	}
	setTimer := func(d time.Duration) {
		if d < 0 {
			d = 0
		}
		if timer == nil {
			timer = time.NewTimer(d)
		} else {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(d)
		}
		timerC = timer.C
	}
	closeControl := func() {
		if control != nil {
			_ = control.Close()
			_ = os.Remove(socketPath)
			control = nil
		}
		accepted = nil
	}
	stopHelper := func() {
		if helper != nil {
			_ = helper.Close()
			helper = nil
		}
		listeners.resetSent()
		if process != nil && process.Process != nil {
			_ = process.Process.Kill()
		}
	}
	defer func() {
		stopTimer()
		stopHelper()
		closeControl()
	}()

	for {
		if st.takeSvcProxyRestart() {
			// The old helper is in a dead network namespace. Kill it and
			// recreate the control socket so the next pass starts a fresh one
			// and sends the complete listener set.
			stopHelper()
			if process != nil && process.Process != nil {
				_ = process.Process.Kill()
			}
			process = nil
			wait = nil
			closeControl()
			backoff = time.Second
			nextStart = time.Time{}
			stopTimer()
		}
		desired := s.svcProxyDesired()
		if len(desired) == 0 {
			stopHelper()
			process = nil
			wait = nil
			listeners.closeAll()
			closeControl()
			backoff = time.Second
			nextStart = time.Time{}
			stopTimer()
			select {
			case <-st.trigger:
			case <-st.stop:
				return
			}
			continue
		}

		if control == nil {
			ln, err := listenSvcProxyControl(socketPath)
			if err != nil {
				logf("cannot listen on %s: %v", socketPath, err)
			} else {
				control = ln
			}
		}
		if control != nil && accepted == nil && helper == nil {
			ch := make(chan svcProxyAcceptResult, 1)
			accepted = ch
			ln := control
			go func() {
				conn, err := s.acceptSvcProxyConn(ln)
				ch <- svcProxyAcceptResult{conn: conn, err: err}
			}()
		}

		if process == nil && control != nil {
			if time.Now().Before(nextStart) {
				setTimer(time.Until(nextStart))
			} else {
				cmd, done, err := s.startSvcProxyHelper(socketPath)
				if err != nil {
					logf("start helper: %v", err)
					nextStart = time.Now().Add(backoff)
					backoff = nextSvcProxyBackoff(backoff)
					setTimer(time.Until(nextStart))
				} else {
					process = cmd
					wait = done
				}
			}
		}

		// A nil *svcproxy.Client inside the interface would not compare
		// equal to nil, and apply would try to send to a helper that has not
		// connected yet; pass a real nil until the helper is connected.
		var connected svcProxyHelper
		if helper != nil {
			connected = helper
		}
		if err := listeners.apply(desired, connected); err != nil {
			logf("helper connection: %v", err)
			stopHelper()
			closeControl()
			if process != nil && process.Process != nil {
				_ = process.Process.Kill()
			}
		}

		select {
		case <-st.trigger:
		case <-st.stop:
			return
		case result := <-accepted:
			accepted = nil
			if result.err != nil {
				logf("accept helper connection: %v", result.err)
				closeControl()
				continue
			}
			if helper != nil {
				_ = helper.Close()
			}
			helper = svcproxy.NewClient(result.conn)
			listeners.resetSent()
			backoff = time.Second
			nextStart = time.Time{}
			stopTimer()
		case err := <-wait:
			wait = nil
			process = nil
			if err != nil {
				logf("helper exited: %v", err)
			} else {
				logf("helper exited")
			}
			stopHelper()
			nextStart = time.Now().Add(backoff)
			backoff = nextSvcProxyBackoff(backoff)
			setTimer(time.Until(nextStart))
		case <-timerC:
			timerC = nil
		}
	}
}

func nextSvcProxyBackoff(current time.Duration) time.Duration {
	next := current * 2
	if next > 30*time.Second {
		return 30 * time.Second
	}
	if next < time.Second {
		return time.Second
	}
	return next
}

// listenSvcProxyControl creates the control socket with mode 0600 in q8s's
// runtime directory, replacing a stale socket from a previous run.
func listenSvcProxyControl(path string) (*net.UnixListener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("%s exists and is not a socket", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0600); err != nil {
		_ = ln.Close()
		_ = os.Remove(path)
		return nil, err
	}
	return ln, nil
}

// acceptSvcProxyConn accepts exactly one connection whose peer is the q8s user
// itself. A connection from another uid is closed and the next one is
// accepted, so a local user cannot inject listeners into q8s's proxy.
func (s *Server) acceptSvcProxyConn(ln *net.UnixListener) (*net.UnixConn, error) {
	for {
		conn, err := ln.AcceptUnix()
		if err != nil {
			return nil, err
		}
		uid, err := svcProxyPeerUID(conn)
		if err != nil {
			_ = conn.Close()
			continue
		}
		if int(uid) != os.Getuid() {
			_ = conn.Close()
			continue
		}
		return conn, nil
	}
}

func svcProxyPeerUID(conn *net.UnixConn) (uint32, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *unix.Ucred
	var getErr error
	if err := raw.Control(func(fd uintptr) {
		cred, getErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if getErr != nil {
		return 0, getErr
	}
	if cred == nil {
		return 0, errors.New("no SO_PEERCRED")
	}
	return cred.Uid, nil
}

// startSvcProxyHelper starts the helper inside the rootless network namespace.
// It uses the same binary path unit hooks use, so an upgrade or a symlinked
// install keeps working.
func (s *Server) startSvcProxyHelper(socketPath string) (*exec.Cmd, <-chan error, error) {
	binary := quadlet.HookBinary()
	if binary == "" {
		return nil, nil, errors.New("q8s binary path is unknown")
	}
	argv := svcProxyHelperArgv(binary, socketPath, os.Getuid(), os.ReadFile, exec.LookPath)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, nil, fmt.Errorf("start helper: %w", err)
	}
	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()
	return cmd, done, nil
}

// svcProxyHelperArgv returns the command that runs the helper in the rootless
// network namespace. When that namespace already exists (its pasta process is
// alive) and podman's pause process is known, nsenter joins podman's user and
// mount namespaces and then the network namespace, and execs the helper: no
// process stays behind as its parent. `podman unshare --rootless-netns` does
// the same but keeps a podman process of about 50 MB RSS alive for the whole
// lifetime of the helper. It stays the fallback because it also creates a
// missing rootless netns. Unlike podman unshare, nsenter takes no reference on
// the netns, so podman tears it down once its last container stops; the
// applier then finds the q8s table missing in the next netns and restarts the
// helper there.
func svcProxyHelperArgv(binary, socketPath string, uid int, readFile func(string) ([]byte, error), lookPath func(string) (string, error)) []string {
	helper := []string{binary, "svc-proxy", "--socket", socketPath}
	fallback := append([]string{"podman", "unshare", "--rootless-netns"}, helper...)
	nsenter, err := lookPath("nsenter")
	if err != nil {
		return fallback
	}
	if !svcnet.RootlessNetnsExists(svcnet.RootlessNetworksRunDir(uid), readFile) {
		return fallback
	}
	data, err := readFile(filepath.Join("/run/user", strconv.Itoa(uid), "libpod", "tmp", "pause.pid"))
	if err != nil {
		return fallback
	}
	pause, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pause <= 0 {
		return fallback
	}
	netns := filepath.Join(svcnet.RootlessNetworksRunDir(uid), "rootless-netns", "rootless-netns")
	return append([]string{nsenter, "--target", strconv.Itoa(pause), "--user", "--mount", "--",
		nsenter, "--net=" + netns}, helper...)
}

// svcProxyBindFailed records the Warning event on the Service when a listener
// cannot be bound because the host reserves the port for privileged users.
func (s *Server) svcProxyBindFailed(target svcProxyTarget, err error) {
	if s.config.Store == nil {
		return
	}
	svc, getErr := s.config.Store.GetService(target.Namespace, target.Service)
	if getErr != nil {
		return
	}
	message := fmt.Sprintf("cannot listen on %s for port %d: %v; ports below net.ipv4.ip_unprivileged_port_start need a higher value (sysctl net.ipv4.ip_unprivileged_port_start=%d and a sysctl.d file)",
		target.Listen, target.Port, err, target.Port)
	s.config.Store.RecordEvent("Service", svc.Namespace, svc.Name, svc.UID,
		corev1.EventTypeWarning, "HostProxyBindFailed", message)
}
