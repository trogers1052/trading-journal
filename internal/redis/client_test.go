package redis

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	testkit "github.com/trogers1052/trading-testkit"
)

// ---------------------------------------------------------------------------
// Unit tests (no container)
// ---------------------------------------------------------------------------

func TestNewClient_EmptyAddr_ReturnsNil(t *testing.T) {
	if c := NewClient("", "", 0); c != nil {
		t.Fatal("expected nil client for empty addr")
	}
}

func TestNewClient_NonEmptyAddr_ReturnsClient(t *testing.T) {
	c := NewClient("localhost:6399", "", 0)
	if c == nil {
		t.Fatal("expected non-nil client for non-empty addr")
	}
	_ = c.Close()
}

func TestSnapshotRiskMetrics_DeadServer_ReturnsNil(t *testing.T) {
	// Point at a port nothing is listening on. Both Get calls fail, so the
	// snapshot stays empty and the function must return nil (never block trades).
	c := NewClient("127.0.0.1:1", "", 0)
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if got := c.SnapshotRiskMetrics(ctx, "AAPL"); got != nil {
		t.Fatalf("expected nil snapshot when redis unavailable, got %s", got)
	}
}

// ---------------------------------------------------------------------------
// Integration tests (require Docker; skipped with -short)
// ---------------------------------------------------------------------------

func TestSnapshotRiskMetrics_WithData(t *testing.T) {
	rc := testkit.NewRedisContainer(t)

	c := NewClient(rc.Addr, "", 0)
	if c == nil {
		t.Fatal("expected client")
	}
	defer c.Close()

	ctx := context.Background()
	if err := c.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}

	// Seed market:context and indicators:AAPL via a raw client.
	seed := goredis.NewClient(&goredis.Options{Addr: rc.Addr})
	defer seed.Close()

	marketCtx := map[string]any{
		"regime":            "bull",
		"regime_confidence": 0.82,
		"macro_signals": map[string]any{
			"vix":       14.2,
			"hy_spread": 3.1,
		},
	}
	mcRaw, _ := json.Marshal(marketCtx)
	if err := seed.Set(ctx, "market:context", mcRaw, 0).Err(); err != nil {
		t.Fatalf("seed market:context: %v", err)
	}

	indicators := map[string]any{
		"RSI_14":  55.5,
		"ATR_14":  2.3,
		"SMA_200": 180.0,
		"ignored": "should-not-appear",
	}
	indRaw, _ := json.Marshal(indicators)
	if err := seed.Set(ctx, "indicators:AAPL", indRaw, 0).Err(); err != nil {
		t.Fatalf("seed indicators: %v", err)
	}

	snap := c.SnapshotRiskMetrics(ctx, "AAPL")
	if snap == nil {
		t.Fatal("expected non-nil snapshot")
	}

	var out map[string]any
	if err := json.Unmarshal(snap, &out); err != nil {
		t.Fatalf("snapshot not valid JSON: %v", err)
	}

	if out["regime"] != "bull" {
		t.Errorf("regime = %v, want bull", out["regime"])
	}
	if _, ok := out["vix"]; !ok {
		t.Error("expected macro signal vix to be flattened into snapshot")
	}
	if _, ok := out["RSI_14"]; !ok {
		t.Error("expected RSI_14 indicator in snapshot")
	}
	if _, ok := out["ignored"]; ok {
		t.Error("non-whitelisted indicator should not appear")
	}
	if _, ok := out["snapshot_time"]; !ok {
		t.Error("expected snapshot_time to be set")
	}
}

func TestSnapshotRiskMetrics_NoData_ReturnsNil(t *testing.T) {
	rc := testkit.NewRedisContainer(t)
	c := NewClient(rc.Addr, "", 0)
	defer c.Close()

	ctx := context.Background()
	// Empty redis: both keys missing → snapshot empty → nil.
	if got := c.SnapshotRiskMetrics(ctx, "TSLA"); got != nil {
		t.Fatalf("expected nil snapshot with no data, got %s", got)
	}
}
