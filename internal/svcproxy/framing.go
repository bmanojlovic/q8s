// Package svcproxy carries the rootless Service proxy between q8s and its
// helper process. q8s listens on a loopback address in the host network
// namespace; the helper runs inside the rootless network namespace, receives
// the listening sockets over a unix socket with SCM_RIGHTS, accepts in the host
// namespace and dials the ClusterIP where the Service rules can translate it.
//
// The wire format is a 4 byte big-endian length, the JSON header, and for an
// add exactly one message byte carrying the listening socket in SCM_RIGHTS.
// Header and file descriptor are separate messages so a receiver can read the
// exact header length without consuming the descriptor message by accident.
package svcproxy

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"

	"golang.org/x/sys/unix"
)

const (
	// OpAdd adds or replaces one listener. It always carries one fd.
	OpAdd = "add"
	// OpRemove closes one listener. It carries no fd.
	OpRemove = "remove"

	// maxHeaderBytes bounds one JSON header. A header is a key and an
	// address, so anything larger is a broken or hostile peer.
	maxHeaderBytes = 4096
)

// Message is the JSON header of one control message.
type Message struct {
	Op     string `json:"op"`
	Key    string `json:"key"`
	Target string `json:"target,omitempty"`
}

// Client is the q8s side of the control connection. Add and Remove may be
// called from one goroutine at a time; the mutex also keeps a future caller
// from interleaving two messages.
type Client struct {
	conn *net.UnixConn
	mu   sync.Mutex
}

// NewClient wraps an accepted unix connection. The Client owns conn and closes
// it in Close.
func NewClient(conn *net.UnixConn) *Client {
	return &Client{conn: conn}
}

// Dial connects to the helper's control socket.
func Dial(socketPath string) (*Client, error) {
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: socketPath, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("connect to svc-proxy socket %s: %w", socketPath, err)
	}
	return NewClient(conn), nil
}

// Add sends one listener fd and the target the helper dials inside the
// rootless network namespace. A second Add for the same key replaces the old
// listener in the helper.
func (c *Client) Add(key, target string, fd int) error {
	if fd < 0 {
		return fmt.Errorf("svc-proxy add %q: no listener fd", key)
	}
	return c.send(Message{Op: OpAdd, Key: key, Target: target}, fd)
}

// Remove asks the helper to close one listener.
func (c *Client) Remove(key string) error {
	return c.send(Message{Op: OpRemove, Key: key}, -1)
}

// Close closes the control connection. The helper exits once it sees the
// closed connection.
func (c *Client) Close() error {
	if c == nil || c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

func (c *Client) send(msg Message, fd int) error {
	if c == nil || c.conn == nil {
		return errors.New("svc-proxy control connection is closed")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := writeMessage(c.conn, msg, fd); err != nil {
		return err
	}
	return nil
}

// writeMessage frames and sends one message. fd is -1 for a message without a
// file descriptor.
func writeMessage(conn *net.UnixConn, msg Message, fd int) error {
	if err := validateMessage(msg, fd); err != nil {
		return err
	}
	payload, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("encode svc-proxy message: %w", err)
	}
	if len(payload) > maxHeaderBytes {
		return fmt.Errorf("svc-proxy header is %d bytes, more than %d", len(payload), maxHeaderBytes)
	}
	header := make([]byte, 4+len(payload))
	binary.BigEndian.PutUint32(header, uint32(len(payload)))
	copy(header[4:], payload)
	if err := writeFull(conn, header); err != nil {
		return fmt.Errorf("write svc-proxy header: %w", err)
	}
	if fd < 0 {
		return nil
	}
	oob := unix.UnixRights(fd)
	// The payload byte marks the descriptor message. Its own value is
	// meaningless; the receiver consumes exactly one byte here.
	n, _, err := conn.WriteMsgUnix([]byte{1}, oob, nil)
	if err != nil {
		return fmt.Errorf("send svc-proxy listener fd: %w", err)
	}
	if n != 1 {
		return fmt.Errorf("send svc-proxy listener fd: wrote %d of 1 marker bytes", n)
	}
	return nil
}

// readMessage reads one framed message and, for add, its file descriptor. A
// message without a descriptor returns fd -1. The caller owns a returned fd.
func readMessage(conn *net.UnixConn) (Message, int, error) {
	var size [4]byte
	if _, err := io.ReadFull(conn, size[:]); err != nil {
		return Message{}, -1, err
	}
	length := binary.BigEndian.Uint32(size[:])
	if length == 0 || length > maxHeaderBytes {
		return Message{}, -1, fmt.Errorf("invalid svc-proxy header length %d", length)
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(conn, payload); err != nil {
		return Message{}, -1, fmt.Errorf("read svc-proxy header: %w", err)
	}
	var msg Message
	if err := json.Unmarshal(payload, &msg); err != nil {
		return Message{}, -1, fmt.Errorf("decode svc-proxy header: %w", err)
	}
	if msg.Op == OpRemove {
		if err := validateMessage(msg, -1); err != nil {
			return Message{}, -1, err
		}
		return msg, -1, nil
	}
	if err := validateMessage(msg, 0); err != nil {
		return Message{}, -1, err
	}
	fd, err := readFD(conn)
	if err != nil {
		return Message{}, -1, err
	}
	return msg, fd, nil
}

// readFD reads the one byte descriptor message that follows an add header and
// returns the descriptor carried in SCM_RIGHTS.
func readFD(conn *net.UnixConn) (int, error) {
	buf := make([]byte, 1)
	oob := make([]byte, unix.CmsgSpace(4))
	n, oobn, _, _, err := conn.ReadMsgUnix(buf, oob)
	if err != nil {
		return -1, fmt.Errorf("read svc-proxy listener fd: %w", err)
	}
	if n != 1 {
		return -1, fmt.Errorf("read svc-proxy listener fd: got %d marker bytes, want 1", n)
	}
	msgs, err := unix.ParseSocketControlMessage(oob[:oobn])
	if err != nil {
		return -1, fmt.Errorf("parse svc-proxy listener fd: %w", err)
	}
	var fds []int
	for _, m := range msgs {
		rights, err := unix.ParseUnixRights(&m)
		if err != nil {
			closeFDs(fds)
			return -1, fmt.Errorf("parse svc-proxy SCM_RIGHTS: %w", err)
		}
		fds = append(fds, rights...)
	}
	if len(fds) != 1 {
		closeFDs(fds)
		return -1, fmt.Errorf("svc-proxy add carries %d file descriptors, want 1", len(fds))
	}
	return fds[0], nil
}

func validateMessage(msg Message, fd int) error {
	if msg.Key == "" {
		return errors.New("svc-proxy message has no key")
	}
	switch msg.Op {
	case OpAdd:
		if msg.Target == "" {
			return fmt.Errorf("svc-proxy add %q has no target", msg.Key)
		}
		if fd < 0 {
			return fmt.Errorf("svc-proxy add %q has no file descriptor", msg.Key)
		}
	case OpRemove:
		if fd >= 0 {
			return fmt.Errorf("svc-proxy remove %q must not carry a file descriptor", msg.Key)
		}
	default:
		return fmt.Errorf("svc-proxy message %q has unknown op %q", msg.Key, msg.Op)
	}
	return nil
}

func writeFull(conn *net.UnixConn, data []byte) error {
	for len(data) > 0 {
		n, err := conn.Write(data)
		if err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

func closeFDs(fds []int) {
	for _, fd := range fds {
		_ = unix.Close(fd)
	}
}
