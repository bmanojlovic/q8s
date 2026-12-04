package main

import (
	"bufio"
	"bytes"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunHookUnreachablePreFailsPostWarns(t *testing.T) {
	socketPath := filepath.Join(t.TempDir(), "hook.sock")
	var stderr bytes.Buffer
	if err := runHookAt(socketPath, "pre", &stderr); err == nil {
		t.Fatal("hook pre succeeded without a reachable q8s")
	}
	if stderr.Len() != 0 {
		t.Fatalf("hook pre wrote %q to stderr before returning the error", stderr.String())
	}

	stderr.Reset()
	if err := runHookAt(socketPath, "post", &stderr); err != nil {
		t.Fatalf("hook post must succeed when q8s is unreachable: %v", err)
	}
	if !strings.Contains(stderr.String(), "warning") {
		t.Fatalf("hook post stderr = %q, want a warning", stderr.String())
	}

	stderr.Reset()
	if err := runHookAt(socketPath, "prestop", &stderr); err != nil {
		t.Fatalf("hook prestop must succeed when q8s is unreachable: %v", err)
	}
	if !strings.Contains(stderr.String(), "warning") {
		t.Fatalf("hook prestop stderr = %q, want a warning", stderr.String())
	}

	stderr.Reset()
	if err := runHookAt(socketPath, "poststart", &stderr); err == nil {
		t.Fatal("hook poststart succeeded without a reachable q8s")
	}
	if stderr.Len() != 0 {
		t.Fatalf("hook poststart wrote %q to stderr before returning the error", stderr.String())
	}
}

func TestRunHookArguments(t *testing.T) {
	for _, args := range [][]string{nil, {}, {"pre", "post"}, {"prestop", "poststart"}, {"during"}} {
		if err := runHook(args, &bytes.Buffer{}); err == nil {
			t.Errorf("runHook(%v) = nil, want an error", args)
		}
	}
}

func failingHookSocket(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hook.sock")
	ln, err := net.Listen("unix", path)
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
				bufio.NewReader(conn).ReadString('\n')
				fmt.Fprint(conn, "FAIL hook boom\n")
			}()
		}
	}()
	return path
}

func TestRunHookLifecycleFailExitCodes(t *testing.T) {
	socketPath := failingHookSocket(t)

	var stderr bytes.Buffer
	if err := runHookAt(socketPath, "prestop", &stderr); err != nil {
		t.Fatalf("prestop must warn and succeed on FAIL: %v", err)
	}
	if !strings.Contains(stderr.String(), "warning: q8s hook prestop") {
		t.Fatalf("prestop stderr = %q, want a warning", stderr.String())
	}

	stderr.Reset()
	if err := runHookAt(socketPath, "poststart", &stderr); err == nil {
		t.Fatal("poststart must fail on FAIL")
	}
	if stderr.Len() != 0 {
		t.Fatalf("poststart wrote %q before returning the error", stderr.String())
	}
}
