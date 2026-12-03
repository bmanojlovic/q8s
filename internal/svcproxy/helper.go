package svcproxy

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"
)

// dialTimeout is the deadline for reaching the Service ClusterIP inside the
// rootless network namespace.
const dialTimeout = 5 * time.Second

// Logf receives non-fatal helper messages. nil discards them.
type Logf func(format string, args ...interface{})

// Run connects to the control socket and serves until q8s closes the
// connection. The helper never outlives q8s: the control connection is its
// only input, and a closed connection ends Run.
func Run(socketPath string, logf Logf) error {
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: socketPath, Net: "unix"})
	if err != nil {
		return fmt.Errorf("connect to svc-proxy socket %s: %w", socketPath, err)
	}
	return Serve(conn, logf)
}

// Serve reads control messages from conn and proxies the listeners it
// receives. It returns nil when the control connection closes, after closing
// every listener and every accepted connection.
func Serve(conn *net.UnixConn, logf Logf) error {
	if conn == nil {
		return errors.New("svc-proxy: no control connection")
	}
	defer conn.Close()
	if logf == nil {
		logf = func(string, ...interface{}) {}
	}
	proxies := make(map[string]*proxyListener)
	defer func() {
		for _, p := range proxies {
			p.close()
		}
	}()
	for {
		msg, fd, err := readMessage(conn)
		if err != nil {
			for _, p := range proxies {
				p.close()
			}
			if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		switch msg.Op {
		case OpAdd:
			ln, err := listenerFromFD(fd)
			if err != nil {
				logf("service proxy: add %s: %v", msg.Key, err)
				continue
			}
			if old := proxies[msg.Key]; old != nil {
				// A second add for one key replaces the listener q8s
				// created before.
				old.close()
			}
			proxies[msg.Key] = newProxyListener(msg.Key, ln, msg.Target, logf)
		case OpRemove:
			if old := proxies[msg.Key]; old != nil {
				old.close()
				delete(proxies, msg.Key)
			}
		}
	}
}

// listenerFromFD turns a received descriptor into a listener and closes the
// duplicate the descriptor was wrapped in. FileListener duplicates the fd.
func listenerFromFD(fd int) (net.Listener, error) {
	if fd < 0 {
		return nil, errors.New("no listener file descriptor")
	}
	file := os.NewFile(uintptr(fd), "q8s-svc-proxy-listener")
	if file == nil {
		return nil, fmt.Errorf("invalid listener file descriptor %d", fd)
	}
	ln, err := net.FileListener(file)
	file.Close()
	if err != nil {
		return nil, fmt.Errorf("listener file descriptor: %w", err)
	}
	return ln, nil
}

// proxyListener accepts connections from the host network namespace and dials
// the Service ClusterIP inside the rootless network namespace for each one.
type proxyListener struct {
	key    string
	target string
	ln     net.Listener
	logf   Logf

	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	closed bool
}

func newProxyListener(key string, ln net.Listener, target string, logf Logf) *proxyListener {
	p := &proxyListener{key: key, target: target, ln: ln, logf: logf, conns: make(map[net.Conn]struct{})}
	go p.accept()
	return p
}

func (p *proxyListener) close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	conns := make([]net.Conn, 0, len(p.conns))
	for conn := range p.conns {
		conns = append(conns, conn)
	}
	p.mu.Unlock()
	_ = p.ln.Close()
	for _, conn := range conns {
		_ = conn.Close()
	}
}

// track registers an accepted connection so close can end it. It returns
// false when the listener is already closed.
func (p *proxyListener) track(conn net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	p.conns[conn] = struct{}{}
	return true
}

func (p *proxyListener) untrack(conn net.Conn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.conns, conn)
}

func (p *proxyListener) accept() {
	for {
		conn, err := p.ln.Accept()
		if err != nil {
			// A closed listener is a remove, not a failure.
			return
		}
		if !p.track(conn) {
			_ = conn.Close()
			return
		}
		go p.handle(conn)
	}
}

func (p *proxyListener) handle(conn net.Conn) {
	defer p.untrack(conn)
	upstream, err := net.DialTimeout("tcp", p.target, dialTimeout)
	if err != nil {
		p.logf("service proxy: %s: dial %s: %v", p.key, p.target, err)
		_ = conn.Close()
		return
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		copyAndCloseWrite(upstream, conn)
	}()
	go func() {
		defer wg.Done()
		copyAndCloseWrite(conn, upstream)
	}()
	wg.Wait()
	_ = conn.Close()
	_ = upstream.Close()
}

// copyAndCloseWrite copies one direction and half-closes the destination, so
// the other direction keeps working until its own peer is done.
func copyAndCloseWrite(dst, src net.Conn) {
	_, _ = io.Copy(dst, src)
	if closer, ok := dst.(interface{ CloseWrite() error }); ok {
		_ = closer.CloseWrite()
		return
	}
	_ = dst.Close()
}
