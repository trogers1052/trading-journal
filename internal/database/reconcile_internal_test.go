package database

import (
	"testing"
	"time"

	"github.com/trogers1052/trading-journal/internal/models"
)

// createRawTradesTable creates the stock-service-owned raw_trades table in the
// throwaway test container. In production this table is created by stock-service;
// the journal only reads it. side is UPPERCASE ('BUY'/'SELL') here, matching the
// producer's schema.
func createRawTradesTable(t *testing.T, repo *Repository) {
	t.Helper()
	_, err := repo.db.Exec(`
		CREATE TABLE IF NOT EXISTS raw_trades (
			id SERIAL PRIMARY KEY,
			symbol VARCHAR(20) NOT NULL,
			side VARCHAR(4) NOT NULL CHECK (side IN ('BUY','SELL')),
			quantity NUMERIC NOT NULL,
			price NUMERIC NOT NULL,
			fees NUMERIC DEFAULT 0,
			executed_at TIMESTAMP WITH TIME ZONE NOT NULL
		)`)
	if err != nil {
		t.Fatalf("create raw_trades: %v", err)
	}
}

// seedRawTrade inserts a single raw_trades row (side must be UPPERCASE).
func seedRawTrade(t *testing.T, repo *Repository, symbol, side string, qty, price float64, at time.Time) {
	t.Helper()
	_, err := repo.db.Exec(
		`INSERT INTO raw_trades (symbol, side, quantity, price, fees, executed_at)
		 VALUES ($1, $2, $3, $4, 0, $5)`,
		symbol, side, qty, price, at,
	)
	if err != nil {
		t.Fatalf("seed raw_trade %s %s: %v", symbol, side, err)
	}
}

// openPosition creates an open journal position with a controlled entry.
func openPosition(t *testing.T, repo *Repository, orderID, symbol string, qty, price float64, entryDate time.Time) *models.Position {
	t.Helper()
	trade := &models.Trade{
		OrderID:     orderID,
		Symbol:      symbol,
		Side:        "buy",
		Quantity:    qty,
		Price:       price,
		TotalAmount: qty * price,
		ExecutedAt:  entryDate,
	}
	pos, err := repo.CreatePosition(trade)
	if err != nil {
		t.Fatalf("CreatePosition %s: %v", symbol, err)
	}
	return pos
}

// TestReconcile_CleanDerive verifies the clean path: a symbol fully exited with
// known sells gets a real derived exit (exit_price, realized_pl, pct, holding).
func TestReconcile_CleanDerive(t *testing.T) {
	repo := newInternalTestRepo(t)
	createRawTradesTable(t, repo)

	entry := time.Date(2026, 3, 1, 14, 0, 0, 0, time.UTC)
	lastSell := time.Date(2026, 3, 6, 14, 0, 0, 0, time.UTC) // 5 days later

	pos := openPosition(t, repo, "buy-clean", "CLEAN", 10, 100, entry)

	// Fully exited: BUY 10 matched by SELL 10 @ weighted-avg 120.
	seedRawTrade(t, repo, "CLEAN", "BUY", 10, 100, entry)
	seedRawTrade(t, repo, "CLEAN", "SELL", 4, 110, lastSell.Add(-time.Hour))
	seedRawTrade(t, repo, "CLEAN", "SELL", 6, 126.6667, lastSell)
	// wavg sell = (4*110 + 6*126.6667) / 10 = (440 + 760.0002)/10 = 120.00002

	n, err := repo.ReconcileClosePositionsNotHeld([]string{"OTHER"})
	if err != nil {
		t.Fatalf("ReconcileClosePositionsNotHeld: %v", err)
	}
	if n != 1 {
		t.Fatalf("closed count = %d, want 1", n)
	}

	closed, err := repo.GetPositionByID(pos.ID)
	if err != nil {
		t.Fatalf("GetPositionByID: %v", err)
	}
	if closed.Status != "closed" {
		t.Fatalf("status = %q, want closed", closed.Status)
	}
	if closed.ExitOrderID == nil || *closed.ExitOrderID != "RECONCILED" {
		t.Fatalf("exit_order_id = %v, want RECONCILED", closed.ExitOrderID)
	}
	if closed.ExitPrice == nil {
		t.Fatal("exit_price is NULL, want derived wavg sell price")
	}
	if got := *closed.ExitPrice; got < 119.99 || got > 120.01 {
		t.Fatalf("exit_price = %v, want ~120", got)
	}
	if closed.RealizedPL == nil {
		t.Fatal("realized_pl is NULL on clean path")
	}
	// (120 - 100) * 10 = 200
	if got := *closed.RealizedPL; got < 199.9 || got > 200.1 {
		t.Fatalf("realized_pl = %v, want ~200", got)
	}
	if closed.RealizedPLPct == nil {
		t.Fatal("realized_pl_pct is NULL on clean path")
	}
	// 200 / (100*10) * 100 = 20
	if got := *closed.RealizedPLPct; got < 19.9 || got > 20.1 {
		t.Fatalf("realized_pl_pct = %v, want ~20", got)
	}
	if closed.HoldingDays == nil || *closed.HoldingDays != 5 {
		t.Fatalf("holding_days = %v, want 5", closed.HoldingDays)
	}
	if closed.ExitDate == nil {
		t.Fatal("exit_date is NULL, want last sell")
	}
}

// TestReconcile_NotClean_WithSells verifies the not-clean path (partial exit):
// row is marked RECONCILED, P&L stays NULL, exit_date is the last sell.
func TestReconcile_NotClean_WithSells(t *testing.T) {
	repo := newInternalTestRepo(t)
	createRawTradesTable(t, repo)

	entry := time.Date(2026, 3, 1, 14, 0, 0, 0, time.UTC)
	lastSell := time.Date(2026, 3, 4, 14, 0, 0, 0, time.UTC)

	pos := openPosition(t, repo, "buy-partial", "PARTIAL", 10, 50, entry)

	// Partial exit: BUY 10 but only SELL 4 — buy_qty != sell_qty → NOT clean.
	seedRawTrade(t, repo, "PARTIAL", "BUY", 10, 50, entry)
	seedRawTrade(t, repo, "PARTIAL", "SELL", 4, 60, lastSell)

	n, err := repo.ReconcileClosePositionsNotHeld([]string{"OTHER"})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if n != 1 {
		t.Fatalf("closed count = %d, want 1", n)
	}

	closed, err := repo.GetPositionByID(pos.ID)
	if err != nil {
		t.Fatalf("GetPositionByID: %v", err)
	}
	if closed.Status != "closed" {
		t.Fatalf("status = %q, want closed", closed.Status)
	}
	if closed.ExitOrderID == nil || *closed.ExitOrderID != "RECONCILED" {
		t.Fatalf("exit_order_id = %v, want RECONCILED", closed.ExitOrderID)
	}
	if closed.ExitPrice != nil {
		t.Fatalf("exit_price = %v, want NULL (never fabricate P&L)", *closed.ExitPrice)
	}
	if closed.RealizedPL != nil {
		t.Fatalf("realized_pl = %v, want NULL", *closed.RealizedPL)
	}
	if closed.RealizedPLPct != nil {
		t.Fatalf("realized_pl_pct = %v, want NULL", *closed.RealizedPLPct)
	}
	if closed.ExitDate == nil {
		t.Fatal("exit_date is NULL, want last sell timestamp")
	}
	if closed.HoldingDays == nil || *closed.HoldingDays != 3 {
		t.Fatalf("holding_days = %v, want 3", closed.HoldingDays)
	}
}

// TestReconcile_NotClean_NoSells verifies a not-held symbol with no sell history
// is still closed (RECONCILED) but with NULL exit_date / holding_days / P&L.
func TestReconcile_NotClean_NoSells(t *testing.T) {
	repo := newInternalTestRepo(t)
	createRawTradesTable(t, repo)

	entry := time.Date(2026, 3, 1, 14, 0, 0, 0, time.UTC)
	pos := openPosition(t, repo, "buy-nosell", "NOSELL", 5, 20, entry)

	// Only a buy exists (or nothing) — no sells → not clean, no date anchor.
	seedRawTrade(t, repo, "NOSELL", "BUY", 5, 20, entry)

	n, err := repo.ReconcileClosePositionsNotHeld([]string{"OTHER"})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if n != 1 {
		t.Fatalf("closed count = %d, want 1", n)
	}

	closed, err := repo.GetPositionByID(pos.ID)
	if err != nil {
		t.Fatalf("GetPositionByID: %v", err)
	}
	if closed.Status != "closed" {
		t.Fatalf("status = %q, want closed", closed.Status)
	}
	if closed.ExitOrderID == nil || *closed.ExitOrderID != "RECONCILED" {
		t.Fatalf("exit_order_id = %v, want RECONCILED", closed.ExitOrderID)
	}
	if closed.ExitPrice != nil || closed.RealizedPL != nil || closed.RealizedPLPct != nil {
		t.Fatal("expected NULL exit_price/realized_pl/realized_pl_pct for no-sell close")
	}
	if closed.ExitDate != nil {
		t.Fatalf("exit_date = %v, want NULL (no sells to anchor)", closed.ExitDate)
	}
	if closed.HoldingDays != nil {
		t.Fatalf("holding_days = %v, want NULL", closed.HoldingDays)
	}
}

// TestReconcile_HeldSymbolNotClosed verifies held symbols are left untouched
// while not-held symbols are closed in the same snapshot.
func TestReconcile_HeldSymbolNotClosed(t *testing.T) {
	repo := newInternalTestRepo(t)
	createRawTradesTable(t, repo)

	entry := time.Date(2026, 3, 1, 14, 0, 0, 0, time.UTC)
	held := openPosition(t, repo, "buy-held", "IAUM", 19, 48, entry)
	notHeld := openPosition(t, repo, "buy-gone", "GONE", 10, 30, entry)

	// GONE fully exited so it takes the clean path; IAUM is still held.
	seedRawTrade(t, repo, "GONE", "BUY", 10, 30, entry)
	seedRawTrade(t, repo, "GONE", "SELL", 10, 33, entry.Add(48*time.Hour))

	n, err := repo.ReconcileClosePositionsNotHeld([]string{"IAUM", "FCX"})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if n != 1 {
		t.Fatalf("closed count = %d, want 1 (only GONE)", n)
	}

	// Held IAUM must remain open and untouched.
	stillOpen, err := repo.GetPositionByID(held.ID)
	if err != nil {
		t.Fatalf("GetPositionByID held: %v", err)
	}
	if stillOpen.Status != "open" {
		t.Fatalf("held IAUM status = %q, want open (must not be touched)", stillOpen.Status)
	}
	if stillOpen.ExitOrderID != nil {
		t.Fatalf("held IAUM exit_order_id = %v, want NULL", stillOpen.ExitOrderID)
	}

	// Not-held GONE must be closed.
	gone, err := repo.GetPositionByID(notHeld.ID)
	if err != nil {
		t.Fatalf("GetPositionByID gone: %v", err)
	}
	if gone.Status != "closed" {
		t.Fatalf("GONE status = %q, want closed", gone.Status)
	}
}

// TestReconcile_EmptyHeldSet_NoOp verifies the safety guard: an empty held-symbol
// set closes nothing (never wipe all open positions on an empty snapshot).
func TestReconcile_EmptyHeldSet_NoOp(t *testing.T) {
	repo := newInternalTestRepo(t)
	createRawTradesTable(t, repo)

	entry := time.Date(2026, 3, 1, 14, 0, 0, 0, time.UTC)
	pos := openPosition(t, repo, "buy-safe", "SAFE", 10, 25, entry)

	n, err := repo.ReconcileClosePositionsNotHeld(nil)
	if err != nil {
		t.Fatalf("Reconcile(nil): %v", err)
	}
	if n != 0 {
		t.Fatalf("closed count = %d, want 0 for empty held-set", n)
	}

	still, err := repo.GetPositionByID(pos.ID)
	if err != nil {
		t.Fatalf("GetPositionByID: %v", err)
	}
	if still.Status != "open" {
		t.Fatalf("status = %q, want open (empty snapshot must be a no-op)", still.Status)
	}
}
