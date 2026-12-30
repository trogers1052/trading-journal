package database_test

import (
	"testing"
	"time"

	testkit "github.com/trogers1052/trading-testkit"

	"github.com/trogers1052/trading-journal/internal/database"
	"github.com/trogers1052/trading-journal/internal/models"
)

// newTestRepo spins up a throwaway PostgreSQL container and returns a Repository
// connected to it. NewRepository runs the inline schema creation + migrations,
// so the database is fully provisioned on return.
//
// The container (and any running migrations) is skipped automatically with
// -short via testkit.NewPostgresContainer.
func newTestRepo(t *testing.T) *database.Repository {
	t.Helper()
	pc := testkit.NewPostgresContainer(t)
	repo, err := database.NewRepository(pc.ConnStr)
	if err != nil {
		t.Fatalf("NewRepository: %v", err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	return repo
}

func mustBuyTrade(orderID, symbol string, qty, price, fees float64, at time.Time) *models.Trade {
	return &models.Trade{
		OrderID:     orderID,
		Symbol:      symbol,
		Side:        "buy",
		Quantity:    qty,
		Price:       price,
		TotalAmount: qty * price,
		Fees:        fees,
		ExecutedAt:  at,
	}
}

func mustSellTrade(orderID, symbol string, qty, price, fees float64, at time.Time) *models.Trade {
	return &models.Trade{
		OrderID:     orderID,
		Symbol:      symbol,
		Side:        "sell",
		Quantity:    qty,
		Price:       price,
		TotalAmount: qty * price,
		Fees:        fees,
		ExecutedAt:  at,
	}
}

func TestRepository_InsertAndGetTrade(t *testing.T) {
	repo := newTestRepo(t)
	at := time.Date(2026, 2, 20, 14, 0, 0, 0, time.UTC)

	trade := mustBuyTrade("order-1", "AAPL", 10, 100, 0.5, at)
	if err := repo.InsertTrade(trade); err != nil {
		t.Fatalf("InsertTrade: %v", err)
	}
	if trade.ID == 0 {
		t.Fatal("expected trade ID to be populated")
	}

	got, err := repo.GetTradeByOrderID("order-1")
	if err != nil {
		t.Fatalf("GetTradeByOrderID: %v", err)
	}
	if got == nil {
		t.Fatal("expected trade, got nil")
	}
	if got.Symbol != "AAPL" || got.Quantity != 10 || got.Price != 100 {
		t.Fatalf("trade mismatch: %+v", got)
	}
}

func TestRepository_GetTradeByOrderID_NotFound(t *testing.T) {
	repo := newTestRepo(t)
	got, err := repo.GetTradeByOrderID("does-not-exist")
	if err != nil {
		t.Fatalf("GetTradeByOrderID: %v", err)
	}
	if got != nil {
		t.Fatalf("expected nil for missing trade, got %+v", got)
	}
}

func TestRepository_InsertTrade_EmptyOrderID(t *testing.T) {
	repo := newTestRepo(t)
	trade := mustBuyTrade("", "AAPL", 1, 1, 0, time.Now())
	if err := repo.InsertTrade(trade); err == nil {
		t.Fatal("expected error for empty order_id")
	}
}

func TestRepository_InsertTrade_Duplicate(t *testing.T) {
	repo := newTestRepo(t)
	at := time.Now().UTC()
	first := mustBuyTrade("dup-1", "MSFT", 5, 200, 0, at)
	if err := repo.InsertTrade(first); err != nil {
		t.Fatalf("first insert: %v", err)
	}

	second := mustBuyTrade("dup-1", "MSFT", 5, 200, 0, at)
	err := repo.InsertTrade(second)
	if err != database.ErrDuplicateTrade {
		t.Fatalf("expected ErrDuplicateTrade, got %v", err)
	}
	if second.ID != first.ID {
		t.Fatalf("duplicate should resolve to existing id %d, got %d", first.ID, second.ID)
	}
}

func TestRepository_CreateAndGetOpenPosition(t *testing.T) {
	repo := newTestRepo(t)
	at := time.Now().UTC()
	trade := mustBuyTrade("buy-pos-1", "NVDA", 3, 500, 0, at)
	if err := repo.InsertTrade(trade); err != nil {
		t.Fatalf("InsertTrade: %v", err)
	}

	pos, err := repo.CreatePosition(trade)
	if err != nil {
		t.Fatalf("CreatePosition: %v", err)
	}
	if pos.ID == 0 || pos.Status != "open" {
		t.Fatalf("unexpected position: %+v", pos)
	}

	open, err := repo.GetOpenPosition("NVDA")
	if err != nil {
		t.Fatalf("GetOpenPosition: %v", err)
	}
	if open == nil || open.ID != pos.ID {
		t.Fatalf("expected open position %d, got %+v", pos.ID, open)
	}
}

func TestRepository_GetOpenPosition_None(t *testing.T) {
	repo := newTestRepo(t)
	got, err := repo.GetOpenPosition("ZZZZ")
	if err != nil {
		t.Fatalf("GetOpenPosition: %v", err)
	}
	if got != nil {
		t.Fatalf("expected nil, got %+v", got)
	}
}

func TestRepository_GetPositionByID_NotFound(t *testing.T) {
	repo := newTestRepo(t)
	got, err := repo.GetPositionByID(999999)
	if err != nil {
		t.Fatalf("GetPositionByID: %v", err)
	}
	if got != nil {
		t.Fatalf("expected nil, got %+v", got)
	}
}

func TestRepository_ClosePosition_PLCalculation(t *testing.T) {
	repo := newTestRepo(t)
	entryAt := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
	exitAt := time.Date(2026, 2, 6, 10, 0, 0, 0, time.UTC) // 5 days later

	buy := mustBuyTrade("close-buy", "TSLA", 10, 100, 1.0, entryAt)
	if err := repo.InsertTrade(buy); err != nil {
		t.Fatalf("InsertTrade buy: %v", err)
	}
	pos, err := repo.CreatePosition(buy)
	if err != nil {
		t.Fatalf("CreatePosition: %v", err)
	}
	// link buy to position so entry fees are summed
	if err := repo.UpdateTradePositionID("close-buy", pos.ID); err != nil {
		t.Fatalf("UpdateTradePositionID: %v", err)
	}

	sell := mustSellTrade("close-sell", "TSLA", 10, 110, 1.0, exitAt)
	if err := repo.InsertTrade(sell); err != nil {
		t.Fatalf("InsertTrade sell: %v", err)
	}
	if err := repo.ClosePosition(pos.ID, sell); err != nil {
		t.Fatalf("ClosePosition: %v", err)
	}

	closed, err := repo.GetPositionByID(pos.ID)
	if err != nil {
		t.Fatalf("GetPositionByID: %v", err)
	}
	if closed.Status != "closed" {
		t.Fatalf("expected closed, got %s", closed.Status)
	}
	if closed.RealizedPL == nil {
		t.Fatal("expected RealizedPL to be set")
	}
	// PL = (110*10 - 1) - (100*10 + 1) = 1099 - 1001 = 98
	if got := *closed.RealizedPL; got < 97.9 || got > 98.1 {
		t.Fatalf("expected RealizedPL ~98, got %v", got)
	}
	if closed.HoldingDays == nil || *closed.HoldingDays != 5 {
		t.Fatalf("expected 5 holding days, got %v", closed.HoldingDays)
	}
}

func TestRepository_InsertTradeAndOpenPosition(t *testing.T) {
	repo := newTestRepo(t)
	at := time.Now().UTC()
	buy := mustBuyTrade("atomic-buy", "AMD", 4, 150, 0, at)

	riskMetrics := []byte(`{"regime":"bull","RSI_14":55.5}`)
	pos, err := repo.InsertTradeAndOpenPosition(buy, riskMetrics)
	if err != nil {
		t.Fatalf("InsertTradeAndOpenPosition: %v", err)
	}
	if pos.ID == 0 {
		t.Fatal("expected position ID")
	}

	// Trade should be linked to the position
	got, err := repo.GetTradeByOrderID("atomic-buy")
	if err != nil {
		t.Fatalf("GetTradeByOrderID: %v", err)
	}
	if got.PositionID == nil || *got.PositionID != pos.ID {
		t.Fatalf("expected trade linked to position %d, got %v", pos.ID, got.PositionID)
	}
}

func TestRepository_InsertTradeAndOpenPosition_Duplicate(t *testing.T) {
	repo := newTestRepo(t)
	at := time.Now().UTC()
	buy := mustBuyTrade("atomic-dup", "AMD", 4, 150, 0, at)
	if _, err := repo.InsertTradeAndOpenPosition(buy, nil); err != nil {
		t.Fatalf("first call: %v", err)
	}

	again := mustBuyTrade("atomic-dup", "AMD", 4, 150, 0, at)
	_, err := repo.InsertTradeAndOpenPosition(again, nil)
	if err != database.ErrDuplicateTrade {
		t.Fatalf("expected ErrDuplicateTrade, got %v", err)
	}
}

func TestRepository_InsertTradeAndClosePosition(t *testing.T) {
	repo := newTestRepo(t)
	entryAt := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
	exitAt := time.Date(2026, 3, 3, 9, 0, 0, 0, time.UTC)

	buy := mustBuyTrade("flow-buy", "INTC", 20, 30, 0, entryAt)
	pos, err := repo.InsertTradeAndOpenPosition(buy, nil)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	sell := mustSellTrade("flow-sell", "INTC", 20, 35, 0, exitAt)
	if err := repo.InsertTradeAndClosePosition(sell, pos.ID); err != nil {
		t.Fatalf("close: %v", err)
	}

	closed, err := repo.GetPositionByID(pos.ID)
	if err != nil {
		t.Fatalf("GetPositionByID: %v", err)
	}
	if closed.Status != "closed" {
		t.Fatalf("expected closed, got %s", closed.Status)
	}
	// PL = (35*20) - (30*20) = 700 - 600 = 100
	if closed.RealizedPL == nil || *closed.RealizedPL < 99.9 || *closed.RealizedPL > 100.1 {
		t.Fatalf("expected PL ~100, got %v", closed.RealizedPL)
	}
}

func TestRepository_InsertTradeAndClosePosition_Duplicate(t *testing.T) {
	repo := newTestRepo(t)
	at := time.Now().UTC()
	buy := mustBuyTrade("dupclose-buy", "F", 100, 10, 0, at)
	pos, err := repo.InsertTradeAndOpenPosition(buy, nil)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	sell := mustSellTrade("dupclose-sell", "F", 100, 11, 0, at)
	if err := repo.InsertTradeAndClosePosition(sell, pos.ID); err != nil {
		t.Fatalf("first close: %v", err)
	}

	again := mustSellTrade("dupclose-sell", "F", 100, 11, 0, at)
	err = repo.InsertTradeAndClosePosition(again, pos.ID)
	if err != database.ErrDuplicateTrade {
		t.Fatalf("expected ErrDuplicateTrade, got %v", err)
	}
}

func TestRepository_JournalEntryLifecycle(t *testing.T) {
	repo := newTestRepo(t)
	at := time.Now().UTC()

	buy := mustBuyTrade("je-buy", "GOOG", 2, 140, 0, at)
	pos, err := repo.InsertTradeAndOpenPosition(buy, nil)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	sell := mustSellTrade("je-sell", "GOOG", 2, 150, 0, at.Add(24*time.Hour))
	if err := repo.InsertTradeAndClosePosition(sell, pos.ID); err != nil {
		t.Fatalf("close: %v", err)
	}

	// No entry yet
	has, err := repo.HasJournalEntry(pos.ID)
	if err != nil {
		t.Fatalf("HasJournalEntry: %v", err)
	}
	if has {
		t.Fatal("expected no journal entry yet")
	}

	entry := &models.JournalEntry{
		PositionID:     pos.ID,
		Symbol:         "GOOG",
		EntryReasoning: "breakout",
		ExitReasoning:  "target hit",
		WhatWorked:     "patience",
		WhatDidntWork:  "size",
		LessonsLearned: "trust the plan",
		EmotionalState: "calm",
		WouldRepeat:    true,
		Rating:         5,
		Tags:           []string{"breakout", "swing"},
		Notes:          "clean trade",
	}
	if err := repo.InsertJournalEntry(entry); err != nil {
		t.Fatalf("InsertJournalEntry: %v", err)
	}
	if entry.ID == 0 {
		t.Fatal("expected entry ID")
	}

	has, err = repo.HasJournalEntry(pos.ID)
	if err != nil {
		t.Fatalf("HasJournalEntry: %v", err)
	}
	if !has {
		t.Fatal("expected journal entry to exist")
	}

	got, err := repo.GetJournalEntryByPositionID(pos.ID)
	if err != nil {
		t.Fatalf("GetJournalEntryByPositionID: %v", err)
	}
	if got == nil || got.Rating != 5 || len(got.Tags) != 2 {
		t.Fatalf("unexpected entry: %+v", got)
	}
}

func TestRepository_GetJournalEntryByPositionID_NotFound(t *testing.T) {
	repo := newTestRepo(t)
	got, err := repo.GetJournalEntryByPositionID(424242)
	if err != nil {
		t.Fatalf("GetJournalEntryByPositionID: %v", err)
	}
	if got != nil {
		t.Fatalf("expected nil, got %+v", got)
	}
}

func TestRepository_GetClosedPositionsWithoutJournal(t *testing.T) {
	repo := newTestRepo(t)
	at := time.Now().UTC()

	// Closed position WITHOUT journal
	buy1 := mustBuyTrade("cpwj-buy1", "AAA", 1, 10, 0, at)
	pos1, err := repo.InsertTradeAndOpenPosition(buy1, nil)
	if err != nil {
		t.Fatalf("open1: %v", err)
	}
	sell1 := mustSellTrade("cpwj-sell1", "AAA", 1, 12, 0, at.Add(time.Hour))
	if err := repo.InsertTradeAndClosePosition(sell1, pos1.ID); err != nil {
		t.Fatalf("close1: %v", err)
	}

	// Closed position WITH journal
	buy2 := mustBuyTrade("cpwj-buy2", "BBB", 1, 10, 0, at)
	pos2, err := repo.InsertTradeAndOpenPosition(buy2, nil)
	if err != nil {
		t.Fatalf("open2: %v", err)
	}
	sell2 := mustSellTrade("cpwj-sell2", "BBB", 1, 8, 0, at.Add(time.Hour))
	if err := repo.InsertTradeAndClosePosition(sell2, pos2.ID); err != nil {
		t.Fatalf("close2: %v", err)
	}
	if err := repo.InsertJournalEntry(&models.JournalEntry{PositionID: pos2.ID, Symbol: "BBB", Rating: 3}); err != nil {
		t.Fatalf("journal2: %v", err)
	}

	// Closed WITHOUT journal, but months ago (e.g. backfilled after an outage)
	old := at.AddDate(0, -6, 0)
	buy3 := mustBuyTrade("cpwj-buy3", "CCC", 1, 10, 0, old)
	pos3, err := repo.InsertTradeAndOpenPosition(buy3, nil)
	if err != nil {
		t.Fatalf("open3: %v", err)
	}
	if err := repo.InsertTradeAndClosePosition(mustSellTrade("cpwj-sell3", "CCC", 1, 11, 0, old.Add(time.Hour)), pos3.ID); err != nil {
		t.Fatalf("close3: %v", err)
	}

	pending, err := repo.GetClosedPositionsWithoutJournal(at.AddDate(0, 0, -30))
	if err != nil {
		t.Fatalf("GetClosedPositionsWithoutJournal: %v", err)
	}
	if len(pending) != 1 || pending[0].ID != pos1.ID {
		t.Fatalf("expected only pos1 pending, got %+v", pending)
	}

	all, err := repo.GetClosedPositionsWithoutJournal(time.Time{})
	if err != nil {
		t.Fatalf("GetClosedPositionsWithoutJournal(zero): %v", err)
	}
	if len(all) != 2 || all[0].ID != pos3.ID {
		t.Fatalf("expected pos3 then pos1 with no bound, got %d rows", len(all))
	}
}

func TestRepository_GetRecentClosedPositions(t *testing.T) {
	repo := newTestRepo(t)
	base := time.Now().UTC().Add(-72 * time.Hour)

	for i, sym := range []string{"R1", "R2", "R3"} {
		buy := mustBuyTrade("rc-buy-"+sym, sym, 1, 10, 0, base.Add(time.Duration(i)*time.Hour))
		pos, err := repo.InsertTradeAndOpenPosition(buy, nil)
		if err != nil {
			t.Fatalf("open %s: %v", sym, err)
		}
		sell := mustSellTrade("rc-sell-"+sym, sym, 1, 11, 0, base.Add(time.Duration(i+1)*time.Hour))
		if err := repo.InsertTradeAndClosePosition(sell, pos.ID); err != nil {
			t.Fatalf("close %s: %v", sym, err)
		}
	}

	recent, err := repo.GetRecentClosedPositions(2)
	if err != nil {
		t.Fatalf("GetRecentClosedPositions: %v", err)
	}
	if len(recent) != 2 {
		t.Fatalf("expected 2 recent, got %d", len(recent))
	}
}

func TestRepository_GetJournalStats(t *testing.T) {
	repo := newTestRepo(t)
	at := time.Now().UTC()

	// Winning closed position with journal
	buyW := mustBuyTrade("stat-buyW", "WIN", 1, 100, 0, at)
	posW, err := repo.InsertTradeAndOpenPosition(buyW, nil)
	if err != nil {
		t.Fatalf("openW: %v", err)
	}
	sellW := mustSellTrade("stat-sellW", "WIN", 1, 120, 0, at.Add(time.Hour))
	if err := repo.InsertTradeAndClosePosition(sellW, posW.ID); err != nil {
		t.Fatalf("closeW: %v", err)
	}
	if err := repo.InsertJournalEntry(&models.JournalEntry{PositionID: posW.ID, Symbol: "WIN", Rating: 4}); err != nil {
		t.Fatalf("journalW: %v", err)
	}

	// Losing closed position without journal
	buyL := mustBuyTrade("stat-buyL", "LOS", 1, 100, 0, at)
	posL, err := repo.InsertTradeAndOpenPosition(buyL, nil)
	if err != nil {
		t.Fatalf("openL: %v", err)
	}
	sellL := mustSellTrade("stat-sellL", "LOS", 1, 90, 0, at.Add(time.Hour))
	if err := repo.InsertTradeAndClosePosition(sellL, posL.ID); err != nil {
		t.Fatalf("closeL: %v", err)
	}

	// Open position (not closed)
	buyO := mustBuyTrade("stat-buyO", "OPN", 1, 50, 0, at)
	if _, err := repo.InsertTradeAndOpenPosition(buyO, nil); err != nil {
		t.Fatalf("openO: %v", err)
	}

	stats, err := repo.GetJournalStats()
	if err != nil {
		t.Fatalf("GetJournalStats: %v", err)
	}
	if stats["total_positions"].(int) != 3 {
		t.Fatalf("total_positions = %v, want 3", stats["total_positions"])
	}
	if stats["closed_positions"].(int) != 2 {
		t.Fatalf("closed_positions = %v, want 2", stats["closed_positions"])
	}
	if stats["wins"].(int) != 1 {
		t.Fatalf("wins = %v, want 1", stats["wins"])
	}
	if stats["losses"].(int) != 1 {
		t.Fatalf("losses = %v, want 1", stats["losses"])
	}
	if wr := stats["win_rate"].(float64); wr < 49.9 || wr > 50.1 {
		t.Fatalf("win_rate = %v, want ~50", wr)
	}
	if stats["journaled_positions"].(int) != 1 {
		t.Fatalf("journaled_positions = %v, want 1", stats["journaled_positions"])
	}
}

func TestRepository_InsertJournalEntry_BadPositionFK(t *testing.T) {
	repo := newTestRepo(t)
	// position_id references a non-existent position → FK violation → error path
	// (DBWriteErrors metric branch in InsertJournalEntry).
	entry := &models.JournalEntry{
		PositionID: 987654,
		Symbol:     "FK",
		Rating:     3,
	}
	if err := repo.InsertJournalEntry(entry); err == nil {
		t.Fatal("expected FK violation error for missing position")
	}
}

func TestRepository_InsertTradeAndClosePosition_MissingPosition(t *testing.T) {
	repo := newTestRepo(t)
	at := time.Now().UTC()
	// Closing a position id that doesn't exist exercises closePositionWithTx's
	// nil-position handling / error path.
	sell := mustSellTrade("orphan-close", "ORC", 1, 10, 0, at)
	err := repo.InsertTradeAndClosePosition(sell, 555555)
	if err == nil {
		t.Fatal("expected error closing non-existent position")
	}
}

func TestRepository_ClosePosition_MissingPosition(t *testing.T) {
	repo := newTestRepo(t)
	at := time.Now().UTC()
	sell := mustSellTrade("cp-missing", "MIS", 1, 10, 0, at)
	if err := repo.ClosePosition(424242, sell); err == nil {
		t.Fatal("expected error closing non-existent position")
	}
}

func TestRepository_PartialSell_ProratesEntryFees(t *testing.T) {
	repo := newTestRepo(t)
	entryAt := time.Date(2026, 4, 1, 9, 0, 0, 0, time.UTC)
	exitAt := entryAt.Add(48 * time.Hour)

	buy := mustBuyTrade("ps-buy", "PS", 10, 100, 2.0, entryAt)
	pos, err := repo.InsertTradeAndOpenPosition(buy, nil)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	// Sell only half the position → prorated entry fees branch.
	sell := mustSellTrade("ps-sell", "PS", 5, 110, 1.0, exitAt)
	if err := repo.InsertTradeAndClosePosition(sell, pos.ID); err != nil {
		t.Fatalf("close: %v", err)
	}
	closed, err := repo.GetPositionByID(pos.ID)
	if err != nil {
		t.Fatalf("GetPositionByID: %v", err)
	}
	if closed.RealizedPL == nil {
		t.Fatal("expected RealizedPL set on partial sell")
	}
}

func TestRepository_UpdateTradePositionID(t *testing.T) {
	repo := newTestRepo(t)
	at := time.Now().UTC()
	buy := mustBuyTrade("upd-buy", "UPD", 1, 10, 0, at)
	if err := repo.InsertTrade(buy); err != nil {
		t.Fatalf("InsertTrade: %v", err)
	}
	pos, err := repo.CreatePosition(buy)
	if err != nil {
		t.Fatalf("CreatePosition: %v", err)
	}
	if err := repo.UpdateTradePositionID("upd-buy", pos.ID); err != nil {
		t.Fatalf("UpdateTradePositionID: %v", err)
	}
	got, err := repo.GetTradeByOrderID("upd-buy")
	if err != nil {
		t.Fatalf("GetTradeByOrderID: %v", err)
	}
	if got.PositionID == nil || *got.PositionID != pos.ID {
		t.Fatalf("expected position id %d, got %v", pos.ID, got.PositionID)
	}
}
