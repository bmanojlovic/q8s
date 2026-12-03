package svcproxy

import (
	"io"
	"net"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// unixPair returns two connected unix stream sockets, like a socketpair.
func unixPair(t *testing.T) (*net.UnixConn, *net.UnixConn) {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	wrap := func(fd int, name string) *net.UnixConn {
		file := os.NewFile(uintptr(fd), name)
		conn, err := net.FileConn(file)
		file.Close()
		if err != nil {
			t.Fatalf("wrap socketpair end %s: %v", name, err)
		}
		return conn.(*net.UnixConn)
	}
	return wrap(fds[0], "left"), wrap(fds[1], "right")
}

func TestMessageRoundTripWithFD(t *testing.T) {
	left, right := unixPair(t)
	defer left.Close()
	defer right.Close()

	file, err := os.CreateTemp(t.TempDir(), "listener")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	wantInfo, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}

	msg := Message{Op: OpAdd, Key: "default/web/80", Target: "172.30.1.10:80"}
	go func() {
		_ = writeMessage(left, msg, int(file.Fd()))
	}()

	got, fd, err := readMessage(right)
	if err != nil {
		t.Fatalf("read add: %v", err)
	}
	if got != msg {
		t.Fatalf("message = %+v, want %+v", got, msg)
	}
	if fd < 0 {
		t.Fatal("add returned no file descriptor")
	}
	defer unix.Close(fd)
	var gotStat unix.Stat_t
	if err := unix.Fstat(fd, &gotStat); err != nil {
		t.Fatal(err)
	}
	wantStat, ok := wantInfo.Sys().(*unix.Stat_t)
	if !ok {
		t.Skip("no unix stat information")
	}
	if gotStat.Dev != wantStat.Dev || gotStat.Ino != wantStat.Ino {
		t.Fatalf("received fd points at dev/ino %d/%d, want %d/%d", gotStat.Dev, gotStat.Ino, wantStat.Dev, wantStat.Ino)
	}

	remove := Message{Op: OpRemove, Key: "default/web/80"}
	if err := writeMessage(left, remove, -1); err != nil {
		t.Fatal(err)
	}
	got, fd, err = readMessage(right)
	if err != nil {
		t.Fatalf("read remove: %v", err)
	}
	if got != remove || fd != -1 {
		t.Fatalf("remove = %+v, fd %d; want %+v and no fd", got, fd, remove)
	}
}

func TestClientRejectsAddWithoutFD(t *testing.T) {
	left, right := unixPair(t)
	defer left.Close()
	defer right.Close()
	client := NewClient(left)
	if err := client.Add("default/web/80", "172.30.1.10:80", -1); err == nil {
		t.Fatal("Add without a file descriptor was accepted")
	}
}

func TestHelperProxiesTCPConnection(t *testing.T) {
	backend := startEchoServer(t)
	hostListener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	file, err := hostListener.(*net.TCPListener).File()
	if err != nil {
		t.Fatal(err)
	}
	address := hostListener.Addr().String()
	// q8s keeps its own copy; this test hands the only listener to the
	// helper so a later dial proves the received duplicate is listening.
	if err := hostListener.Close(); err != nil {
		t.Fatal(err)
	}

	left, right := unixPair(t)
	done := make(chan error, 1)
	go func() { done <- Serve(right, nil) }()

	key := "default/web/80"
	if err := writeMessage(left, Message{Op: OpAdd, Key: key, Target: backend}, int(file.Fd())); err != nil {
		t.Fatal(err)
	}
	file.Close()

	conn, err := net.DialTimeout("tcp", address, 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxied listener: %v", err)
	}
	if _, err := conn.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 5)
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatalf("read proxied reply: %v", err)
	}
	if string(buf) != "hello" {
		t.Fatalf("reply = %q, want hello", buf)
	}
	conn.Close()

	if err := writeMessage(left, Message{Op: OpRemove, Key: key}, -1); err != nil {
		t.Fatal(err)
	}
	waitForDialFailure(t, address)

	left.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve returned %v after the control connection closed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not exit after the control connection closed")
	}
}

func TestHelperExitsWhenControlConnectionCloses(t *testing.T) {
	left, right := unixPair(t)
	done := make(chan error, 1)
	go func() { done <- Serve(right, nil) }()
	left.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve returned %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not exit")
	}
}

func startEchoServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	return ln.Addr().String()
}

func waitForDialFailure(t *testing.T, address string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", address, 100*time.Millisecond)
		if err != nil {
			return
		}
		conn.Close()
		if time.Now().After(deadline) {
			t.Fatalf("%s still accepts connections after remove", address)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
