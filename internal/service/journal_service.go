package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"sync"
	"time"

	"github.com/trogers1052/trading-journal/internal/database"
	"github.com/trogers1052/trading-journal/internal/metrics"
	"github.com/trogers1052/trading-journal/internal/models"
	tjredis "github.com/trogers1052/trading-journal/internal/redis"
	"github.com/trogers1052/trading-journal/internal/telegram"
)

// JournalService orchestrates the trading journal workflow
type JournalService struct {
	repo             *database.Repository
	bot              *telegram.Bot
	redisClient      *tjredis.Client    // Optional — nil if Redis unavailable
	pendingPositions []*models.Position // Queue of positions needing journal entries
	catchupMode      bool               // True during startup Kafka replay - suppresses notifications
	mu               sync.Mutex
	symbolMu         sync.Map // Per-symbol mutexes to prevent concurrent buy+sell races
}

// NewJournalService creates a new journal service.
// redisClient may be nil; risk metrics will be skipped if unavailable.
func NewJournalService(repo *database.Repository, bot *telegram.Bot, redisClient *tjredis.Client) *JournalService {
	svc := &JournalService{
		repo:        repo,
		bot:         bot,
		redisClient: redisClient,
		catchupMode: true, // Start in catchup mode - will be disabled after initial Kafka replay
	}
	metrics.CatchupMode.Set(1)

	// Set up the callback for when journal entries are complete
	bot.SetJournalCompleteCallback(svc.onJournalComplete)

	return svc
}

// getSymbolLock returns a per-symbol mutex for serializing trade operations.
func (s *JournalService) getSymbolLock(symbol string) *sync.Mutex {
	val, _ := s.symbolMu.LoadOrStore(symbol, &sync.Mutex{})
	return val.(*sync.Mutex)
}

// SetCatchupMode enables/disables catchup mode (suppresses notifications during Kafka replay)
func (s *JournalService) SetCatchupMode(enabled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.catchupMode = enabled
	if enabled {
		metrics.CatchupMode.Set(1)
		log.Println("Catchup mode enabled - notifications suppressed")
	} else {
		metrics.CatchupMode.Set(0)
		log.Println("Catchup mode disabled - live notifications enabled")
	}
}

// IsCatchupMode returns whether we're in catchup mode
func (s *JournalService) IsCatchupMode() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.catchupMode
}

// HandleTradeEvent processes a trade event from Kafka
func (s *JournalService) HandleTradeEvent(ctx context.Context, event *models.TradeEvent) error {
	data := event.Data

	log.Printf("Processing trade: %s %s %s @ %s",
		data.Side, data.Quantity, data.Symbol, data.AveragePrice)

	// Parse trade data
	quantity, err := strconv.ParseFloat(data.Quantity, 64)
	if err != nil {
		return fmt.Errorf("invalid quantity %q: %w", data.Quantity, err)
	}
	price, err := strconv.ParseFloat(data.AveragePrice, 64)
	if err != nil {
		return fmt.Errorf("invalid price %q: %w", data.AveragePrice, err)
	}
	totalAmount, err := strconv.ParseFloat(data.TotalNotional, 64)
	if err != nil {
		return fmt.Errorf("invalid total notional %q: %w", data.TotalNotional, err)
	}
	fees, err := strconv.ParseFloat(data.Fees, 64)
	if err != nil {
		return fmt.Errorf("invalid fees %q: %w", data.Fees, err)
	}

	var executedAt time.Time
	if data.ExecutedAt != nil {
		var parseErr error
		executedAt, parseErr = time.Parse(time.RFC3339, *data.ExecutedAt)
		if parseErr != nil {
			executedAt, parseErr = time.Parse(time.RFC3339Nano, *data.ExecutedAt)
			if parseErr != nil {
				return fmt.Errorf("failed to parse trade timestamp %q: %w", *data.ExecutedAt, parseErr)
			}
		}
	} else {
		executedAt = event.Timestamp
	}
	if executedAt.IsZero() {
		return fmt.Errorf("invalid trade timestamp")
	}

	trade := &models.Trade{
		OrderID:     data.OrderID,
		Symbol:      data.Symbol,
		Side:        data.Side,
		Quantity:    quantity,
		Price:       price,
		TotalAmount: totalAmount,
		Fees:        fees,
		ExecutedAt:  executedAt,
	}

	// Check if trade already exists
	existingTrade, err := s.repo.GetTradeByOrderID(trade.OrderID)
	if err != nil {
		return fmt.Errorf("failed to check existing trade: %w", err)
	}
	if existingTrade != nil {
		log.Printf("Trade %s already processed, skipping", trade.OrderID)
		return nil
	}

	// Acquire per-symbol lock to prevent concurrent buy+sell races on the
	// same symbol (e.g., from different Kafka partitions).
	mu := s.getSymbolLock(trade.Symbol)
	mu.Lock()
	defer mu.Unlock()

	// Handle based on side — each path atomically inserts the trade and
	// creates/closes the position in a single database transaction.
	if data.Side == "buy" {
		return s.handleBuyTrade(trade)
	} else if data.Side == "sell" {
		return s.handleSellTrade(trade)
	}

	return nil
}

// handleBuyTrade processes a buy trade - opens a new position
func (s *JournalService) handleBuyTrade(trade *models.Trade) error {
	// Check if there's already an open position for this symbol
	existingPosition, err := s.repo.GetOpenPosition(trade.Symbol)
	if err != nil {
		return fmt.Errorf("failed to check existing position: %w", err)
	}

	if existingPosition != nil {
		// Adding to existing position - for simplicity, we'll track each buy separately
		// In a more complex system, we'd average the entry price
		log.Printf("Adding to existing position for %s", trade.Symbol)
	}

	// Snapshot risk metrics from Redis (regime, RSI, ATR, VIX, etc.)
	var riskMetrics []byte
	if s.redisClient != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		riskMetrics = s.redisClient.SnapshotRiskMetrics(ctx, trade.Symbol)
		cancel()
		if riskMetrics != nil {
			log.Printf("Captured risk metrics at entry for %s", trade.Symbol)
		}
	}

	// Atomically insert the trade, create a position, and link them
	position, err := s.repo.InsertTradeAndOpenPosition(trade, riskMetrics)
	if err != nil {
		if errors.Is(err, database.ErrDuplicateTrade) {
			log.Printf("Trade %s already processed (concurrent insert), skipping", trade.OrderID)
			return nil
		}
		return fmt.Errorf("failed to insert trade and create position: %w", err)
	}

	log.Printf("Created new position %d for %s", position.ID, trade.Symbol)
	return nil
}

// handleSellTrade processes a sell trade - closes a position
func (s *JournalService) handleSellTrade(trade *models.Trade) error {
	// Find the open position for this symbol
	position, err := s.repo.GetOpenPosition(trade.Symbol)
	if err != nil {
		return fmt.Errorf("failed to get open position: %w", err)
	}

	if position == nil {
		// No open position found - this could be a short or an untracked position
		log.Printf("No open position found for %s, creating closed position record", trade.Symbol)
		return nil
	}

	// Atomically insert the trade, close the position, and link them
	if err := s.repo.InsertTradeAndClosePosition(trade, position.ID); err != nil {
		if errors.Is(err, database.ErrDuplicateTrade) {
			log.Printf("Trade %s already processed (concurrent insert), skipping", trade.OrderID)
			return nil
		}
		return fmt.Errorf("failed to insert trade and close position: %w", err)
	}

	// Refresh position data with P&L calculated
	closedPosition, err := s.repo.GetPositionByID(position.ID)
	if err != nil {
		return fmt.Errorf("failed to get closed position: %w", err)
	}

	metrics.PositionsClosed.Inc()

	log.Printf("Closed position %d for %s (P&L: $%.2f)",
		position.ID, trade.Symbol, *closedPosition.RealizedPL)

	// Only send notifications if NOT in catchup mode (live trades only)
	if !s.IsCatchupMode() {
		// Notify and start journal prompt for live trades
		s.bot.SendPositionClosedNotification(closedPosition)

		// Start the journal prompt after a short delay
		time.AfterFunc(2*time.Second, func() {
			s.bot.StartJournalPrompt(closedPosition)
		})
	} else {
		log.Printf("Catchup mode: skipping notification for %s", trade.Symbol)
	}

	return nil
}

// HandlePositionsSnapshot reconciles the journal's open positions against a
// broker positions snapshot. heldSymbols is the set of symbols the broker
// currently holds; every open journal position whose symbol is NOT held is
// closed (see Repository.ReconcileClosePositionsNotHeld).
//
// SAFETY: an empty held-symbol set is never used to reconcile. A broker snapshot
// that (erroneously) reports zero holdings must not close every open position —
// we log a warning and skip.
func (s *JournalService) HandlePositionsSnapshot(ctx context.Context, heldSymbols []string) error {
	_ = ctx // reserved for future cancellation/timeout support

	if len(heldSymbols) == 0 {
		log.Println("WARNING: positions snapshot has empty held-symbol set — skipping reconciliation (never close all positions on an empty snapshot)")
		return nil
	}

	closed, err := s.repo.ReconcileClosePositionsNotHeld(heldSymbols)
	if err != nil {
		return fmt.Errorf("failed to reconcile positions against snapshot: %w", err)
	}

	if closed > 0 {
		metrics.PositionsReconciledClosed.Add(float64(closed))
		log.Printf("Reconciled positions snapshot: closed %d stale open position(s) not held by broker (%d held symbols)", closed, len(heldSymbols))
	} else {
		log.Printf("Reconciled positions snapshot: no stale positions to close (%d held symbols)", len(heldSymbols))
	}

	return nil
}

// onJournalComplete is called when a journal entry is completed via Telegram
func (s *JournalService) onJournalComplete(entry *models.JournalEntry) error {
	if err := s.repo.InsertJournalEntry(entry); err != nil {
		return fmt.Errorf("failed to save journal entry: %w", err)
	}

	metrics.EntriesCreated.Inc()

	log.Printf("Saved journal entry for position %d (%s)", entry.PositionID, entry.Symbol)

	// Check if there are more pending positions
	s.promptNextPendingPosition()

	return nil
}

// CatchUpPendingJournals finds all closed positions without journal entries and prompts for them
func (s *JournalService) CatchUpPendingJournals() error {
	positions, err := s.repo.GetClosedPositionsWithoutJournal()
	if err != nil {
		return fmt.Errorf("failed to get pending positions: %w", err)
	}

	if len(positions) == 0 {
		log.Println("All positions have journal entries")
		s.bot.SendMessage("✅ All trades have been journaled!")
		return nil
	}

	log.Printf("Found %d positions without journal entries", len(positions))

	// Store pending positions
	s.mu.Lock()
	s.pendingPositions = positions
	s.mu.Unlock()

	metrics.PendingEntries.Set(float64(len(positions)))

	// Send a simple count message, not the full list
	s.bot.SendMessage(fmt.Sprintf("📋 You have %d trades pending journal entries. Let's go through them one at a time.", len(positions)))

	// Start with the first one after a delay
	time.AfterFunc(2*time.Second, func() {
		s.promptNextPendingPosition()
	})

	return nil
}

// promptNextPendingPosition prompts for the next pending position
func (s *JournalService) promptNextPendingPosition() {
	s.mu.Lock()
	if len(s.pendingPositions) == 0 {
		s.mu.Unlock()
		log.Println("No more pending positions to journal")
		s.bot.SendMessage("🎉 All caught up! No more trades to journal.")
		return
	}

	// Don't start a new prompt if one is already active
	if s.bot.HasActivePrompt() {
		s.mu.Unlock()
		log.Println("Active prompt in progress, waiting...")
		return
	}

	// Get the next position
	position := s.pendingPositions[0]
	s.pendingPositions = s.pendingPositions[1:]
	remaining := len(s.pendingPositions)
	s.mu.Unlock()

	metrics.PendingEntries.Set(float64(remaining))

	log.Printf("Prompting for position %d (%s), %d remaining", position.ID, position.Symbol, remaining)

	// Start the journal prompt
	s.bot.StartJournalPrompt(position)
}

// GetStats returns journal statistics
func (s *JournalService) GetStats() (map[string]interface{}, error) {
	return s.repo.GetJournalStats()
}
