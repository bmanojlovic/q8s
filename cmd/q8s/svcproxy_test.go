package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestRunSvcProxyArguments(t *testing.T) {
	var stderr bytes.Buffer
	if err := runSvcProxy(nil, &stderr); err == nil || !strings.Contains(err.Error(), "--socket") {
		t.Fatalf("missing --socket error = %v", err)
	}
	if err := runSvcProxy([]string{"--socket"}, &stderr); err == nil || !strings.Contains(err.Error(), "--socket") {
		t.Fatalf("empty --socket error = %v", err)
	}
	if err := runSvcProxy([]string{"--socket", "/tmp/x", "extra"}, &stderr); err == nil || !strings.Contains(err.Error(), "unknown argument") {
		t.Fatalf("unknown argument error = %v", err)
	}
}
