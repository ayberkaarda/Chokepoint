package main

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/ayberkaarda/chokepoint/engine/internal/proxy"
)

func TestDefaultAdminListenIsLoopback(t *testing.T) {
	if defaultAdminListen != "127.0.0.1:8081" {
		t.Fatalf("default admin address %q, want 127.0.0.1:8081", defaultAdminListen)
	}
}

func TestCheckAdminExposure(t *testing.T) {
	for _, c := range []struct {
		addr, token string
		insecure    bool
		ok          bool
	}{
		{":8081", "", false, false},
		{"0.0.0.0:8081", "", false, false},
		{"[::]:8081", "", false, false},
		{"192.0.2.10:8081", "", false, false},
		{"example.com:8081", "", false, false},
		{"127.0.0.1:8081", "", false, true},
		{"127.0.0.2:0", "", false, true},
		{"[::1]:8081", "", false, true},
		{"localhost:8081", "", false, true},
		{":8081", "secret", false, true},
		{":8081", "", true, true},
	} {
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, nil))
		err := checkAdminExposure(log, c.addr, c.token, c.insecure)
		if (err == nil) != c.ok {
			t.Errorf("%s token=%q insecure=%v: err=%v, want ok=%v", c.addr, c.token, c.insecure, err, c.ok)
		}
		if c.insecure && !strings.Contains(buf.String(), "level=WARN") {
			t.Errorf("%s: opt-in not logged as a warning: %q", c.addr, buf.String())
		}
	}
}

// run refuses to start an open admin API on all interfaces before it binds
// anything.
func TestRunRefusesOpenAdminOnPublicListener(t *testing.T) {
	log := slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))
	done := make(chan error, 1)
	go func() {
		done <- run(log, "127.0.0.1:0", "/nonexistent/rules.yaml", "", time.Second, proxy.Options{},
			redisConfig{}, adminConfig{listen: ":0"}, captureConfig{})
	}()
	var err error
	select {
	case err = <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("run started an open admin API on all interfaces")
	}
	if err == nil || !strings.Contains(err.Error(), "CHOKEPOINT_ADMIN_TOKEN") {
		t.Fatalf("run with an open admin API on all interfaces: err=%v, want a refusal naming CHOKEPOINT_ADMIN_TOKEN", err)
	}
}
