package commands

import (
	"io"
	"log/slog"
	"strings"
	"testing"
)

func TestWriteLimitIsCheckedAtStartup(t *testing.T) {
	for _, args := range [][]string{
		{"--read-only", "--write-path", "a"}, {"--write-path", ""}, {"--write-path", "/a"}, {"--write-path", "."},
		{"--write-path", "ok", "--write-path", ".OB1/x"}, {"--write-path", ".ob1"}, {"--write-path", "a/.ob1/b/"}, {"--write-path", "a/../b"},
	} {
		debug := false
		cmd := NewAPICommand(Runtime{NewLogger: func(bool) *slog.Logger { return slog.New(slog.DiscardHandler) }}, &debug)
		cmd.SetArgs(append([]string{"--listen", "127.0.0.1:0"}, args...))
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		// Without the check, it would crash on the missing Store.
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "--write-path") {
			t.Errorf("%q: %v", args, err)
		}
	}
}

func TestValidateListenAddressRequiresExplicitLoopback(t *testing.T) {
	tests := []struct {
		name             string
		addr             string
		allowNonLoopback bool
		wantErr          bool
	}{
		{name: "loopback ipv4", addr: "127.0.0.1:27123"},
		{name: "localhost", addr: "localhost:27123"},
		{name: "loopback ipv6", addr: "[::1]:27123"},
		{name: "missing host", addr: ":27123", wantErr: true},
		{name: "missing port", addr: "127.0.0.1", wantErr: true},
		{name: "non loopback rejected", addr: "0.0.0.0:27123", wantErr: true},
		{name: "non loopback allowed", addr: "0.0.0.0:27123", allowNonLoopback: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateListenAddress(tc.addr, tc.allowNonLoopback)
			if tc.wantErr && err == nil {
				t.Fatalf("expected error")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}
