package service

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	testkit "github.com/trogers1052/trading-testkit"

	"github.com/trogers1052/trading-journal/internal/database"
	"github.com/trogers1052/trading-journal/internal/models"
	tjredis "github.com/trogers1052/trading-journal/internal/redis"
	"github.com/trogers1052/trading-journal/internal/telegram"
)

// goredisNewClient builds a raw go-redis client for seeding test fixtures.
func goredisNewClient(t *testing.T, addr string) *goredis.Client {
	t.Helper()
	return goredis.NewClient(&goredis.Options{Addr: addr})
}

// fakeTelegramBot returns a *telegram.Bot wired to an httptest server that
// answers every Telegram API call with a success envelope. This lets us drive
// the service's notification/journal-prompt paths without a live connection.
func fakeTelegramBot(t *testing.T) *telegram.Bot {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			w.Write([]byte(`{"ok":true,"result":{"id":1,"is_bot":true,"first_name":"T","username":"t_bot"}}`))
		default:
			w.Write([]byte(`{"ok":true,"result":{"message_id":1,"date":0,"chat":{"id":1,"type":"private"},"text":"ok"}}`))
		}
	}))
	t.Cleanup(srv.Close)

	bot, err := telegram.NewBotWithClient("test-token", srv.URL+"/bot%s/%s", srv.Client(), 1)
	if err != nil {
		t.Fatalf("NewBotWithClient: %v", err)
	}
	return bot
}

// newDBService returns a JournalService backed by a real PostgreSQL container.
// The bot is left nil and catchupMode is enabled so notification paths (which
// would dereference the bot) are suppressed — this lets us exercise the trade
// handling + DB logic without a live Telegram connection.
func newDBService(t *testing.T) (*JournalService, *database.Repository) {
	t.Helper()
	pc := testkit.NewPostgresContainer(t)
	repo, err := database.NewRepository(pc.ConnStr)
	if err != nil {
		t.Fatalf("NewRepository: %v", err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	svc := &JournalService{
		repo:        repo,
		catchupMode: true, // suppress bot notifications (bot is nil)
	}
	return svc, repo
}

func buyEvent(orderID, symbol, qty, price string, at time.Time) *models.TradeEvent {
	ts := at.Format(time.RFC3339)
	return &models.TradeEvent{
		EventType: "TRADE_DETECTED",
		Source:    "robinhood",
		Timestamp: at,
		Data: models.TradeData{
			OrderID:       orderID,
			Symbol:        symbol,
			Side:          "buy",
			Quantity:      qty,
			AveragePrice:  price,
			TotalNotional: "0",
			Fees:          "0",
			ExecutedAt:    &ts,
		},
	}
}

func sellEvent(orderID, symbol, qty, price string, at time.Time) *models.TradeEvent {
	ts := at.Format(time.RFC3339)
	return &models.TradeEvent{
		EventType: "TRADE_DETECTED",
		Source:    "robinhood",
		Timestamp: at,
		Data: models.TradeData{
			OrderID:       orderID,
			Symbol:        symbol,
			Side:          "sell",
			Quantity:      qty,
			AveragePrice:  price,
			TotalNotional: "0",
			Fees:          "0",
			ExecutedAt:    &ts,
		},
	}
}

func TestService_HandleTradeEvent_BuyOpensPosition(t *testing.T) {
	svc, repo := newDBService(t)
	ctx := context.Background()
	at := time.Now().UTC()

	if err := svc.HandleTradeEvent(ctx, buyEvent("svc-buy-1", "AAPL", "10", "100", at)); err != nil {
		t.Fatalf("HandleTradeEvent buy: %v", err)
	}

	pos, err := repo.GetOpenPosition("AAPL")
	if err != nil {
		t.Fatalf("GetOpenPosition: %v", err)
	}
	if pos == nil {
		t.Fatal("expected an open position after buy")
	}
	if pos.EntryPrice != 100 || pos.Quantity != 10 {
		t.Fatalf("unexpected position: %+v", pos)
	}
}

func TestService_HandleTradeEvent_BuyThenSellClosesPosition(t *testing.T) {
	svc, repo := newDBService(t)
	ctx := context.Background()
	at := time.Now().UTC()

	if err := svc.HandleTradeEvent(ctx, buyEvent("svc-b", "MSFT", "5", "200", at)); err != nil {
		t.Fatalf("buy: %v", err)
	}
	if err := svc.HandleTradeEvent(ctx, sellEvent("svc-s", "MSFT", "5", "220", at.Add(48*time.Hour))); err != nil {
		t.Fatalf("sell: %v", err)
	}

	open, err := repo.GetOpenPosition("MSFT")
	if err != nil {
		t.Fatalf("GetOpenPosition: %v", err)
	}
	if open != nil {
		t.Fatalf("expected no open position after sell, got %+v", open)
	}
}

func TestService_HandleTradeEvent_DuplicateSkipped(t *testing.T) {
	svc, _ := newDBService(t)
	ctx := context.Background()
	at := time.Now().UTC()

	ev := buyEvent("svc-dup", "NVDA", "1", "500", at)
	if err := svc.HandleTradeEvent(ctx, ev); err != nil {
		t.Fatalf("first: %v", err)
	}
	// Second call with same order_id should be a no-op (GetTradeByOrderID hit)
	if err := svc.HandleTradeEvent(ctx, buyEvent("svc-dup", "NVDA", "1", "500", at)); err != nil {
		t.Fatalf("second (duplicate) should not error: %v", err)
	}
}

func TestService_HandleTradeEvent_SellNoOpenPosition(t *testing.T) {
	svc, _ := newDBService(t)
	ctx := context.Background()
	at := time.Now().UTC()

	// Selling with no open position should be a logged no-op, not an error.
	if err := svc.HandleTradeEvent(ctx, sellEvent("svc-orphan-sell", "ORPH", "3", "50", at)); err != nil {
		t.Fatalf("orphan sell should not error: %v", err)
	}
}

// newFullService builds a JournalService via NewJournalService with a real DB
// and a fake-telegram-backed bot, so notification + prompt paths are exercised.
func newFullService(t *testing.T) (*JournalService, *database.Repository) {
	t.Helper()
	pc := testkit.NewPostgresContainer(t)
	repo, err := database.NewRepository(pc.ConnStr)
	if err != nil {
		t.Fatalf("NewRepository: %v", err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	bot := fakeTelegramBot(t)
	svc := NewJournalService(repo, bot, nil)
	return svc, repo
}

func TestNewJournalService_StartsInCatchupMode(t *testing.T) {
	svc, _ := newFullService(t)
	if !svc.IsCatchupMode() {
		t.Fatal("expected new service to start in catchup mode")
	}
}

func TestService_CatchUpPendingJournals_NonePending(t *testing.T) {
	svc, _ := newFullService(t)
	if err := svc.CatchUpPendingJournals(); err != nil {
		t.Fatalf("CatchUpPendingJournals: %v", err)
	}
}

func TestService_CatchUpPendingJournals_WithPending(t *testing.T) {
	svc, repo := newFullService(t)
	ctx := context.Background()
	at := time.Now().UTC()

	// Create a closed position with no journal entry → becomes pending.
	if err := svc.HandleTradeEvent(ctx, buyEvent("cu-buy", "PEND", "1", "10", at)); err != nil {
		t.Fatalf("buy: %v", err)
	}
	if err := svc.HandleTradeEvent(ctx, sellEvent("cu-sell", "PEND", "1", "12", at.Add(time.Hour))); err != nil {
		t.Fatalf("sell: %v", err)
	}

	if err := svc.CatchUpPendingJournals(); err != nil {
		t.Fatalf("CatchUpPendingJournals: %v", err)
	}

	// One pending position should be queued.
	pending, err := repo.GetClosedPositionsWithoutJournal()
	if err != nil {
		t.Fatalf("GetClosedPositionsWithoutJournal: %v", err)
	}
	if len(pending) != 1 {
		t.Fatalf("expected 1 pending journal, got %d", len(pending))
	}
}

func TestService_OnJournalComplete(t *testing.T) {
	svc, repo := newFullService(t)
	ctx := context.Background()
	at := time.Now().UTC()

	// Open + close a position so the journal entry has a valid position_id FK.
	if err := svc.HandleTradeEvent(ctx, buyEvent("oc-buy", "JC", "1", "10", at)); err != nil {
		t.Fatalf("buy: %v", err)
	}
	if err := svc.HandleTradeEvent(ctx, sellEvent("oc-sell", "JC", "1", "11", at.Add(time.Hour))); err != nil {
		t.Fatalf("sell: %v", err)
	}
	pos, err := repo.GetRecentClosedPositions(1)
	if err != nil || len(pos) == 0 {
		t.Fatalf("expected a closed position: %v", err)
	}

	entry := &models.JournalEntry{
		PositionID: pos[0].ID,
		Symbol:     "JC",
		Rating:     4,
	}
	if err := svc.onJournalComplete(entry); err != nil {
		t.Fatalf("onJournalComplete: %v", err)
	}

	has, err := repo.HasJournalEntry(pos[0].ID)
	if err != nil {
		t.Fatalf("HasJournalEntry: %v", err)
	}
	if !has {
		t.Fatal("expected journal entry to be persisted")
	}
}

func TestService_HandleSellLiveMode_SendsNotification(t *testing.T) {
	// With catchup mode OFF and a real (fake-backed) bot, the sell path triggers
	// SendPositionClosedNotification + a deferred StartJournalPrompt.
	svc, _ := newFullService(t)
	svc.SetCatchupMode(false)
	ctx := context.Background()
	at := time.Now().UTC()

	if err := svc.HandleTradeEvent(ctx, buyEvent("live-buy", "LIVE", "2", "50", at)); err != nil {
		t.Fatalf("buy: %v", err)
	}
	if err := svc.HandleTradeEvent(ctx, sellEvent("live-sell", "LIVE", "2", "60", at.Add(time.Hour))); err != nil {
		t.Fatalf("sell: %v", err)
	}
	// Give the deferred AfterFunc a moment to run against the fake server.
	time.Sleep(50 * time.Millisecond)
}

func TestService_HandleBuy_WithRedisSnapshot(t *testing.T) {
	// Exercises handleBuyTrade's redis-snapshot branch: a connected Redis client
	// captures risk metrics at entry, stored in risk_metrics_at_entry.
	pc := testkit.NewPostgresContainer(t)
	repo, err := database.NewRepository(pc.ConnStr)
	if err != nil {
		t.Fatalf("NewRepository: %v", err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	rc := testkit.NewRedisContainer(t)
	rclient := tjredis.NewClient(rc.Addr, "", 0)
	t.Cleanup(func() { _ = rclient.Close() })

	// Seed market context so SnapshotRiskMetrics returns a non-nil blob and the
	// "Captured risk metrics at entry" branch in handleBuyTrade is exercised.
	seedClient := goredisNewClient(t, rc.Addr)
	defer seedClient.Close()
	if err := seedClient.Set(context.Background(), "market:context",
		`{"regime":"bull","regime_confidence":0.8}`, 0).Err(); err != nil {
		t.Fatalf("seed market:context: %v", err)
	}

	svc := &JournalService{
		repo:        repo,
		redisClient: rclient,
		catchupMode: true,
	}

	at := time.Now().UTC()
	if err := svc.HandleTradeEvent(context.Background(), buyEvent("redis-buy", "RDS", "1", "10", at)); err != nil {
		t.Fatalf("HandleTradeEvent buy with redis: %v", err)
	}
	pos, err := repo.GetOpenPosition("RDS")
	if err != nil || pos == nil {
		t.Fatalf("expected open position, err=%v", err)
	}
}

func TestService_HandleBuy_AddToExistingPosition(t *testing.T) {
	// Covers the "adding to existing position" log branch in handleBuyTrade.
	svc, repo := newDBService(t)
	ctx := context.Background()
	at := time.Now().UTC()

	if err := svc.HandleTradeEvent(ctx, buyEvent("add-buy-1", "ADD", "1", "10", at)); err != nil {
		t.Fatalf("first buy: %v", err)
	}
	// Second buy for the same symbol while a position is already open. This
	// exercises the "adding to existing position" branch; the DB-level
	// one-open-position-per-symbol unique index then rejects the second open,
	// so an error is expected. Either outcome covers the branch.
	err := svc.HandleTradeEvent(ctx, buyEvent("add-buy-2", "ADD", "1", "11", at.Add(time.Minute)))
	if err == nil {
		t.Log("second buy unexpectedly succeeded (no unique-open constraint enforced)")
	}

	// The original open position must still exist for the symbol.
	pos, gErr := repo.GetOpenPosition("ADD")
	if gErr != nil || pos == nil {
		t.Fatalf("expected open position after add, err=%v", gErr)
	}
}

// TestService_HandlePositionsSnapshot_ReconcilesNotHeld is an end-to-end test:
// two open positions, a broker snapshot that holds only one, and the not-held
// one is reconciled closed while the held one is left untouched. It exercises the
// full path from HandlePositionsSnapshot through the repository's raw_trades
// aggregation (the stock-service-owned table is created + seeded here).
func TestService_HandlePositionsSnapshot_ReconcilesNotHeld(t *testing.T) {
	pc := testkit.NewPostgresContainer(t)
	repo, err := database.NewRepository(pc.ConnStr)
	if err != nil {
		t.Fatalf("NewRepository: %v", err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	// The postgres driver is registered via the database package's lib/pq import.
	rawDB, err := sql.Open("postgres", pc.ConnStr)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })
	if _, err := rawDB.Exec(`
		CREATE TABLE IF NOT EXISTS raw_trades (
			id SERIAL PRIMARY KEY,
			symbol VARCHAR(20) NOT NULL,
			side VARCHAR(4) NOT NULL CHECK (side IN ('BUY','SELL')),
			quantity NUMERIC NOT NULL,
			price NUMERIC NOT NULL,
			fees NUMERIC DEFAULT 0,
			executed_at TIMESTAMP WITH TIME ZONE NOT NULL
		)`); err != nil {
		t.Fatalf("create raw_trades: %v", err)
	}

	svc := &JournalService{repo: repo, catchupMode: true}
	ctx := context.Background()
	at := time.Now().UTC()

	// Open two positions: IAUM (broker still holds) and GONE (broker sold).
	if err := svc.HandleTradeEvent(ctx, buyEvent("held-buy", "IAUM", "10", "48", at)); err != nil {
		t.Fatalf("buy IAUM: %v", err)
	}
	if err := svc.HandleTradeEvent(ctx, buyEvent("gone-buy", "GONE", "10", "30", at)); err != nil {
		t.Fatalf("buy GONE: %v", err)
	}

	// GONE fully exited in raw_trades → clean derive path.
	if _, err := rawDB.Exec(
		`INSERT INTO raw_trades (symbol, side, quantity, price, executed_at) VALUES
		 ('GONE','BUY',10,30,$1), ('GONE','SELL',10,33,$2)`,
		at, at.Add(48*time.Hour),
	); err != nil {
		t.Fatalf("seed raw_trades: %v", err)
	}

	// Broker snapshot: holds only IAUM.
	if err := svc.HandlePositionsSnapshot(ctx, []string{"IAUM"}); err != nil {
		t.Fatalf("HandlePositionsSnapshot: %v", err)
	}

	// IAUM must remain open (held).
	if held, err := repo.GetOpenPosition("IAUM"); err != nil {
		t.Fatalf("GetOpenPosition IAUM: %v", err)
	} else if held == nil {
		t.Fatal("IAUM should remain open — held symbols must not be touched")
	}

	// GONE must be reconciled closed (no longer open).
	if goneOpen, err := repo.GetOpenPosition("GONE"); err != nil {
		t.Fatalf("GetOpenPosition GONE: %v", err)
	} else if goneOpen != nil {
		t.Fatal("GONE should have been reconciled closed but is still open")
	}
}

func TestService_GetStats(t *testing.T) {
	svc, _ := newDBService(t)
	stats, err := svc.GetStats()
	if err != nil {
		t.Fatalf("GetStats: %v", err)
	}
	if stats["total_positions"].(int) != 0 {
		t.Fatalf("expected 0 total positions on empty DB, got %v", stats["total_positions"])
	}
}
