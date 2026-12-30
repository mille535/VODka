package server_test

import (
	"log/slog"
	"testing"

	"vodka/internal/config"
	"vodka/internal/server"
)

// M1 check: starting on 0.0.0.0 without a password is refused.
func TestRefuseNonLoopbackWithoutPassword(t *testing.T) {
	log := slog.Default()
	_, err := server.New(&config.Config{Listen: "0.0.0.0:8787"}, log, nil, nil, nil)
	if err == nil {
		t.Fatal("expected refusal to listen on 0.0.0.0 without a password")
	}

	_, err = server.New(&config.Config{Listen: "192.168.1.10:8787"}, log, nil, nil, nil)
	if err == nil {
		t.Fatal("expected refusal to listen on a LAN address without a password")
	}
}

func TestLoopbackAllowedWithoutPassword(t *testing.T) {
	log := slog.Default()
	for _, addr := range []string{"127.0.0.1:8787", "[::1]:8787", "localhost:8787"} {
		if _, err := server.New(&config.Config{Listen: addr}, log, nil, nil, nil); err != nil {
			t.Errorf("expected %s to be allowed: %v", addr, err)
		}
	}
}

func TestNonLoopbackAllowedWithPassword(t *testing.T) {
	log := slog.Default()
	if _, err := server.New(&config.Config{Listen: "0.0.0.0:8787", Password: "hunter2"}, log, nil, nil, nil); err != nil {
		t.Errorf("expected non-loopback with password to be allowed: %v", err)
	}
}

func TestInvalidListenAddress(t *testing.T) {
	if _, err := server.New(&config.Config{Listen: "not-an-address"}, slog.Default(), nil, nil, nil); err == nil {
		t.Fatal("expected error for invalid listen address")
	}
}
