package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"testing"
	"time"
)

// freePort grabs an available TCP port on localhost.
func freePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	return port
}

func TestStartMetricsServer(t *testing.T) {
	port := freePort(t)
	t.Setenv("METRICS_PORT", port)

	startMetricsServer()

	// Poll the /metrics endpoint until it responds (server starts async).
	url := "http://127.0.0.1:" + port + "/metrics"
	deadline := time.Now().Add(3 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return // success
			}
			lastErr = errors.New("non-200 status: " + resp.Status)
		} else {
			lastErr = err
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("metrics endpoint never became ready: %v", lastErr)
}

func TestStartMetricsServer_DefaultPort(t *testing.T) {
	// With METRICS_PORT unset, the code defaults to 9096. We can't guarantee that
	// port is free in CI, so we only assert the call does not panic and the
	// default-branch is exercised. A bind failure is logged, not fatal.
	t.Setenv("METRICS_PORT", "")
	startMetricsServer()
	time.Sleep(50 * time.Millisecond)
}
