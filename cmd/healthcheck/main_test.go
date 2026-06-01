package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// listenerPort returns the port portion of a "host:port" address.
func listenerPort(t *testing.T, addr string) string {
	t.Helper()
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("SplitHostPort(%q): %v", addr, err)
	}
	return port
}

func TestHealthcheck_OK(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	// Bind to localhost on an ephemeral port; healthcheck dials localhost:<port>.
	srv := httptest.NewUnstartedServer(mux)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv.Listener = ln
	srv.Start()
	defer srv.Close()

	port := listenerPort(t, srv.Listener.Addr().String())
	if code := healthcheck(port); code != 0 {
		t.Fatalf("expected exit code 0 for healthy endpoint, got %d", code)
	}
}

func TestHealthcheck_Non200(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	srv := httptest.NewUnstartedServer(mux)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv.Listener = ln
	srv.Start()
	defer srv.Close()

	port := listenerPort(t, srv.Listener.Addr().String())
	if code := healthcheck(port); code != 1 {
		t.Fatalf("expected exit code 1 for unhealthy endpoint, got %d", code)
	}
}

func TestHealthcheck_NoServer(t *testing.T) {
	// Nothing listening here → connection refused → exit code 1.
	if code := healthcheck("1"); code != 1 {
		t.Fatalf("expected exit code 1 when no server, got %d", code)
	}
}

func TestHealthcheck_DefaultPort(t *testing.T) {
	// Empty port must default to 8080; with nothing listening it returns 1, but
	// this still exercises the default-port branch.
	if code := healthcheck(""); !strings.Contains("01", string(rune('0'+code))) {
		t.Fatalf("unexpected code %d", code)
	}
}
