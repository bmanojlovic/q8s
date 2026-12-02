package main

import (
	"bytes"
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
}

func TestRunHookArguments(t *testing.T) {
	for _, args := range [][]string{nil, {}, {"pre", "post"}, {"during"}} {
		if err := runHook(args, &bytes.Buffer{}); err == nil {
			t.Errorf("runHook(%v) = nil, want an error", args)
		}
	}
}
