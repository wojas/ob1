package commands

import "testing"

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
