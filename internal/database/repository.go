package database

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math"
	"time"

	"github.com/lib/pq"
	"github.com/trogers1052/trading-journal/internal/metrics"
	"github.com/trogers1052/trading-journal/internal/models"
)

// ErrDuplicateTrade is returned by InsertTrade when the order_id already
// exists in the database (concurrent insert race).  The caller should treat
// this as a successful no-op and skip further processing for the trade.
var ErrDuplicateTrade = errors.New("trade already exists")

// Repository handles database operations for the trading journal
type Repository struct {
	db *sql.DB
}

// NewRepository creates a new database repository
func NewRepository(dsn string) (*Repository, error) {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)

	// Test connection
	if err := db.Ping(); err != nil {
		return nil, fmt.Errorf("failed to ping database: %w", err)
	}

	repo := &Repository{db: db}

	// Initialize schema
	if err := repo.initSchema(); err != nil {
		return nil, fmt.Errorf("failed to initialize schema: %w", err)
	}

	log.Println("Database connection established")
	return repo, nil
}

// Close closes the database connection
func (r *Repository) Close() error {
	return r.db.Close()
}

// initSchema creates the required tables if they don't exist
func (r *Repository) initSchema() error {
	schema := `
	-- Trades table
	CREATE TABLE IF NOT EXISTS journal_trades (
		id SERIAL PRIMARY KEY,
		order_id VARCHAR(255) UNIQUE NOT NULL,
		symbol VARCHAR(20) NOT NULL,
		side VARCHAR(10) NOT NULL,
		quantity DECIMAL(18, 8) NOT NULL,
		price DECIMAL(18, 8) NOT NULL,
		total_amount DECIMAL(18, 8) NOT NULL,
		fees DECIMAL(18, 8) DEFAULT 0,
		executed_at TIMESTAMP WITH TIME ZONE NOT NULL,
		position_id INTEGER,
		created_at TIMESTAMP WITH TIME ZONE DEFAULT NOW()
	);

	-- Positions table
	CREATE TABLE IF NOT EXISTS journal_positions (
		id SERIAL PRIMARY KEY,
		symbol VARCHAR(20) NOT NULL,
		entry_order_id VARCHAR(255) NOT NULL,
		exit_order_id VARCHAR(255),
		entry_price DECIMAL(18, 8) NOT NULL,
		exit_price DECIMAL(18, 8),
		quantity DECIMAL(18, 8) NOT NULL,
		entry_date TIMESTAMP WITH TIME ZONE NOT NULL,
		exit_date TIMESTAMP WITH TIME ZONE,
		realized_pl DECIMAL(18, 8),
		realized_pl_pct DECIMAL(10, 4),
		holding_days INTEGER,
		status VARCHAR(20) DEFAULT 'open',
		created_at TIMESTAMP WITH TIME ZONE DEFAULT NOW(),
		-- Analysis columns (populated by reporting-service)
		rule_compliance_score DECIMAL(10, 4),
		entry_signal_confidence DECIMAL(10, 4),
		entry_signal_type VARCHAR(20),
		position_size_deviation DECIMAL(10, 4),
		exit_type VARCHAR(50),
		risk_metrics_at_entry JSONB,
		analysis_notes TEXT,
		analyzed_at TIMESTAMP WITH TIME ZONE
	);

	-- Journal entries table
	CREATE TABLE IF NOT EXISTS journal_entries (
		id SERIAL PRIMARY KEY,
		position_id INTEGER REFERENCES journal_positions(id) UNIQUE,
		symbol VARCHAR(20) NOT NULL,
		entry_reasoning TEXT,
		exit_reasoning TEXT,
		what_worked TEXT,
		what_didnt_work TEXT,
		lessons_learned TEXT,
		emotional_state VARCHAR(100),
		would_repeat BOOLEAN,
		rating INTEGER CHECK (rating >= 1 AND rating <= 5),
		tags TEXT[],
		notes TEXT,
		created_at TIMESTAMP WITH TIME ZONE DEFAULT NOW(),
		updated_at TIMESTAMP WITH TIME ZONE DEFAULT NOW()
	);

	-- Indexes (only for columns that exist in original schema)
	CREATE INDEX IF NOT EXISTS idx_journal_trades_symbol ON journal_trades(symbol);
	CREATE INDEX IF NOT EXISTS idx_journal_trades_executed_at ON journal_trades(executed_at);
	CREATE INDEX IF NOT EXISTS idx_journal_positions_symbol ON journal_positions(symbol);
	CREATE INDEX IF NOT EXISTS idx_journal_positions_status ON journal_positions(status);
	CREATE INDEX IF NOT EXISTS idx_journal_entries_position_id ON journal_entries(position_id);
	`

	_, err := r.db.Exec(schema)
	if err != nil {
		return err
	}

	// Run migrations to add columns to existing tables
	return r.runMigrations()
}

// runMigrations adds new columns to existing tables
func (r *Repository) runMigrations() error {
	// Add analysis columns to journal_positions if they don't exist
	// These are added to the CREATE TABLE now, but this handles existing tables
	migrations := []string{
		`ALTER TABLE journal_positions ADD COLUMN IF NOT EXISTS rule_compliance_score DECIMAL(10, 4)`,
		`ALTER TABLE journal_positions ADD COLUMN IF NOT EXISTS entry_signal_confidence DECIMAL(10, 4)`,
		`ALTER TABLE journal_positions ADD COLUMN IF NOT EXISTS entry_signal_type VARCHAR(20)`,
		`ALTER TABLE journal_positions ADD COLUMN IF NOT EXISTS position_size_deviation DECIMAL(10, 4)`,
		`ALTER TABLE journal_positions ADD COLUMN IF NOT EXISTS exit_type VARCHAR(50)`,
		`ALTER TABLE journal_positions ADD COLUMN IF NOT EXISTS risk_metrics_at_entry JSONB`,
		`ALTER TABLE journal_positions ADD COLUMN IF NOT EXISTS analysis_notes TEXT`,
		`ALTER TABLE journal_positions ADD COLUMN IF NOT EXISTS analyzed_at TIMESTAMP WITH TIME ZONE`,
	}

	for _, migration := range migrations {
		if _, err := r.db.Exec(migration); err != nil {
			// Log but don't fail - column might already exist in older PostgreSQL versions
			log.Printf("Migration note: %v", err)
		}
	}

	// Create indexes for the new columns (after columns exist)
	indexes := []string{
		`CREATE INDEX IF NOT EXISTS idx_journal_positions_compliance_score ON journal_positions(rule_compliance_score)`,
		`CREATE INDEX IF NOT EXISTS idx_journal_positions_exit_type ON journal_positions(exit_type)`,
		`CREATE INDEX IF NOT EXISTS idx_journal_positions_analyzed_at ON journal_positions(analyzed_at)`,
		`CREATE INDEX IF NOT EXISTS idx_journal_positions_entry_signal_type ON journal_positions(entry_signal_type)`,
		// Prevent multiple open positions per symbol (DB-level safety net for concurrent race)
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_journal_positions_one_open_per_symbol ON journal_positions(symbol) WHERE status = 'open'`,
	}

	for _, idx := range indexes {
		if _, err := r.db.Exec(idx); err != nil {
			log.Printf("Index creation note: %v", err)
		}
	}

	return nil
}

// InsertTrade inserts a new trade record.
//
// Returns ErrDuplicateTrade (and populates trade.ID with the existing row's
// id) when the order_id already exists.  This can happen in a concurrent-
// insert race between two Kafka consumer goroutines: both pass the
// GetTradeByOrderID pre-check and one loses the database unique-constraint
// race.  Callers must check for ErrDuplicateTrade and skip further processing
// to avoid creating duplicate positions.
//
// An empty order_id is rejected immediately to prevent degenerate rows that
// cannot be deduplicated.
func (r *Repository) InsertTrade(trade *models.Trade) error {
	if trade.OrderID == "" {
		return fmt.Errorf("trade has empty order_id: cannot safely deduplicate")
	}

	query := `
		INSERT INTO journal_trades (order_id, symbol, side, quantity, price, total_amount, fees, executed_at, position_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (order_id) DO NOTHING
		RETURNING id
	`

	err := r.db.QueryRow(
		query,
		trade.OrderID,
		trade.Symbol,
		trade.Side,
		trade.Quantity,
		trade.Price,
		trade.TotalAmount,
		trade.Fees,
		trade.ExecutedAt,
		trade.PositionID,
	).Scan(&trade.ID)

	if err != sql.ErrNoRows {
		// Either success (trade.ID populated) or a real database error.
		return err
	}

	// ON CONFLICT DO NOTHING fired — a concurrent insert won the race.
	// Fetch the existing row's ID so the caller has a valid trade.ID and
	// can detect the duplicate without creating downstream phantom state.
	fetchErr := r.db.QueryRow(
		`SELECT id FROM journal_trades WHERE order_id = $1`,
		trade.OrderID,
	).Scan(&trade.ID)
	if fetchErr != nil {
		return fmt.Errorf("trade conflict detected but could not fetch existing id: %w", fetchErr)
	}

	return ErrDuplicateTrade
}

// GetTradeByOrderID retrieves a trade by order ID
func (r *Repository) GetTradeByOrderID(orderID string) (*models.Trade, error) {
	query := `
		SELECT id, order_id, symbol, side, quantity, price, total_amount, fees, executed_at, position_id, created_at
		FROM journal_trades
		WHERE order_id = $1
	`

	trade := &models.Trade{}
	err := r.db.QueryRow(query, orderID).Scan(
		&trade.ID,
		&trade.OrderID,
		&trade.Symbol,
		&trade.Side,
		&trade.Quantity,
		&trade.Price,
		&trade.TotalAmount,
		&trade.Fees,
		&trade.ExecutedAt,
		&trade.PositionID,
		&trade.CreatedAt,
	)

	if err == sql.ErrNoRows {
		return nil, nil
	}
	return trade, err
}

// CreatePosition creates a new open position from a buy trade
func (r *Repository) CreatePosition(trade *models.Trade) (*models.Position, error) {
	query := `
		INSERT INTO journal_positions (symbol, entry_order_id, entry_price, quantity, entry_date, status)
		VALUES ($1, $2, $3, $4, $5, 'open')
		RETURNING id, created_at
	`

	position := &models.Position{
		Symbol:       trade.Symbol,
		EntryOrderID: trade.OrderID,
		EntryPrice:   trade.Price,
		Quantity:     trade.Quantity,
		EntryDate:    trade.ExecutedAt,
		Status:       "open",
	}

	err := r.db.QueryRow(
		query,
		position.Symbol,
		position.EntryOrderID,
		position.EntryPrice,
		position.Quantity,
		position.EntryDate,
	).Scan(&position.ID, &position.CreatedAt)

	return position, err
}

// GetOpenPosition retrieves an open position for a symbol
func (r *Repository) GetOpenPosition(symbol string) (*models.Position, error) {
	query := `
		SELECT id, symbol, entry_order_id, exit_order_id, entry_price, exit_price,
		       quantity, entry_date, exit_date, realized_pl, realized_pl_pct, holding_days, status, created_at
		FROM journal_positions
		WHERE symbol = $1 AND status = 'open'
		ORDER BY entry_date DESC
		LIMIT 1
	`

	position := &models.Position{}
	err := r.db.QueryRow(query, symbol).Scan(
		&position.ID,
		&position.Symbol,
		&position.EntryOrderID,
		&position.ExitOrderID,
		&position.EntryPrice,
		&position.ExitPrice,
		&position.Quantity,
		&position.EntryDate,
		&position.ExitDate,
		&position.RealizedPL,
		&position.RealizedPLPct,
		&position.HoldingDays,
		&position.Status,
		&position.CreatedAt,
	)

	if err == sql.ErrNoRows {
		return nil, nil
	}
	return position, err
}

// ClosePosition closes a position with sell trade data
func (r *Repository) ClosePosition(positionID int64, exitTrade *models.Trade) error {
	// Get the position first for P&L calculation
	position, err := r.GetPositionByID(positionID)
	if err != nil {
		return err
	}
	if position == nil {
		return fmt.Errorf("cannot close position %d: not found", positionID)
	}

	// Sum entry fees from all buy trades linked to this position
	var entryFees float64
	err = r.db.QueryRow(
		`SELECT COALESCE(SUM(fees), 0) FROM journal_trades WHERE position_id = $1 AND side = 'buy'`,
		positionID,
	).Scan(&entryFees)
	if err != nil {
		return fmt.Errorf("failed to query entry fees for position %d: %w", positionID, err)
	}

	// Prorate entry fees for partial sells
	proratedEntryFees := entryFees
	if position.Quantity > 0 && exitTrade.Quantity < position.Quantity {
		proratedEntryFees = entryFees * (exitTrade.Quantity / position.Quantity)
	}

	// Calculate P&L (subtract both prorated entry and exit fees)
	realizedPL := (exitTrade.Price*exitTrade.Quantity - exitTrade.Fees) - (position.EntryPrice*exitTrade.Quantity + proratedEntryFees)
	// P&L percentage includes fees for accurate return tracking
	totalCost := position.EntryPrice*exitTrade.Quantity + proratedEntryFees
	realizedPLPct := 0.0
	if totalCost > 0 {
		realizedPLPct = (realizedPL / totalCost) * 100
	}
	holdingDays := int(exitTrade.ExecutedAt.Sub(position.EntryDate).Hours() / 24)

	query := `
		UPDATE journal_positions
		SET exit_order_id = $1, exit_price = $2, exit_date = $3,
		    realized_pl = $4, realized_pl_pct = $5, holding_days = $6, status = 'closed'
		WHERE id = $7
	`

	_, err = r.db.Exec(
		query,
		exitTrade.OrderID,
		exitTrade.Price,
		exitTrade.ExecutedAt,
		realizedPL,
		realizedPLPct,
		holdingDays,
		positionID,
	)

	return err
}

// rowQuerier abstracts *sql.DB and *sql.Tx so position reads can run against
// either the connection pool or an open transaction.
type rowQuerier interface {
	QueryRow(query string, args ...any) *sql.Row
}

const positionByIDQuery = `
	SELECT id, symbol, entry_order_id, exit_order_id, entry_price, exit_price,
	       quantity, entry_date, exit_date, realized_pl, realized_pl_pct, holding_days, status, created_at
	FROM journal_positions
	WHERE id = $1
`

// scanPositionByID runs the position-by-id query against the given querier
// (pool or tx) and scans the result. Returns (nil, nil) when no row exists.
func scanPositionByID(q rowQuerier, id int64) (*models.Position, error) {
	position := &models.Position{}
	err := q.QueryRow(positionByIDQuery, id).Scan(
		&position.ID,
		&position.Symbol,
		&position.EntryOrderID,
		&position.ExitOrderID,
		&position.EntryPrice,
		&position.ExitPrice,
		&position.Quantity,
		&position.EntryDate,
		&position.ExitDate,
		&position.RealizedPL,
		&position.RealizedPLPct,
		&position.HoldingDays,
		&position.Status,
		&position.CreatedAt,
	)

	if err == sql.ErrNoRows {
		return nil, nil
	}
	return position, err
}

// GetPositionByID retrieves a position by ID using the connection pool.
func (r *Repository) GetPositionByID(id int64) (*models.Position, error) {
	return scanPositionByID(r.db, id)
}

// getPositionByIDTx retrieves a position by ID within an open transaction so
// the read sees uncommitted state and participates in row locking.
func getPositionByIDTx(tx *sql.Tx, id int64) (*models.Position, error) {
	return scanPositionByID(tx, id)
}

// GetClosedPositionsWithoutJournal returns closed positions that don't have journal entries
func (r *Repository) GetClosedPositionsWithoutJournal() ([]*models.Position, error) {
	query := `
		SELECT p.id, p.symbol, p.entry_order_id, p.exit_order_id, p.entry_price, p.exit_price,
		       p.quantity, p.entry_date, p.exit_date, p.realized_pl, p.realized_pl_pct, p.holding_days, p.status, p.created_at
		FROM journal_positions p
		LEFT JOIN journal_entries j ON p.id = j.position_id
		WHERE p.status = 'closed' AND j.id IS NULL
		ORDER BY p.exit_date ASC
	`

	rows, err := r.db.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var positions []*models.Position
	for rows.Next() {
		position := &models.Position{}
		err := rows.Scan(
			&position.ID,
			&position.Symbol,
			&position.EntryOrderID,
			&position.ExitOrderID,
			&position.EntryPrice,
			&position.ExitPrice,
			&position.Quantity,
			&position.EntryDate,
			&position.ExitDate,
			&position.RealizedPL,
			&position.RealizedPLPct,
			&position.HoldingDays,
			&position.Status,
			&position.CreatedAt,
		)
		if err != nil {
			return nil, err
		}
		positions = append(positions, position)
	}

	return positions, rows.Err()
}

// InsertJournalEntry inserts a new journal entry
func (r *Repository) InsertJournalEntry(entry *models.JournalEntry) error {
	start := time.Now()

	query := `
		INSERT INTO journal_entries (
			position_id, symbol, entry_reasoning, exit_reasoning, what_worked,
			what_didnt_work, lessons_learned, emotional_state, would_repeat,
			rating, tags, notes
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		RETURNING id, created_at, updated_at
	`

	err := r.db.QueryRow(
		query,
		entry.PositionID,
		entry.Symbol,
		entry.EntryReasoning,
		entry.ExitReasoning,
		entry.WhatWorked,
		entry.WhatDidntWork,
		entry.LessonsLearned,
		entry.EmotionalState,
		entry.WouldRepeat,
		entry.Rating,
		pq.Array(entry.Tags),
		entry.Notes,
	).Scan(&entry.ID, &entry.CreatedAt, &entry.UpdatedAt)

	if err != nil {
		metrics.DBWriteErrors.Inc()
		return err
	}

	metrics.DBWriteDuration.Observe(time.Since(start).Seconds())
	return nil
}

// GetJournalEntryByPositionID retrieves a journal entry by position ID
func (r *Repository) GetJournalEntryByPositionID(positionID int64) (*models.JournalEntry, error) {
	query := `
		SELECT id, position_id, symbol, entry_reasoning, exit_reasoning, what_worked,
		       what_didnt_work, lessons_learned, emotional_state, would_repeat,
		       rating, tags, notes, created_at, updated_at
		FROM journal_entries
		WHERE position_id = $1
	`

	entry := &models.JournalEntry{}
	var tags pq.StringArray
	err := r.db.QueryRow(query, positionID).Scan(
		&entry.ID,
		&entry.PositionID,
		&entry.Symbol,
		&entry.EntryReasoning,
		&entry.ExitReasoning,
		&entry.WhatWorked,
		&entry.WhatDidntWork,
		&entry.LessonsLearned,
		&entry.EmotionalState,
		&entry.WouldRepeat,
		&entry.Rating,
		&tags,
		&entry.Notes,
		&entry.CreatedAt,
		&entry.UpdatedAt,
	)

	if err == sql.ErrNoRows {
		return nil, nil
	}

	entry.Tags = []string(tags)
	return entry, err
}

// HasJournalEntry checks if a position has a journal entry
func (r *Repository) HasJournalEntry(positionID int64) (bool, error) {
	query := `SELECT EXISTS(SELECT 1 FROM journal_entries WHERE position_id = $1)`
	var exists bool
	err := r.db.QueryRow(query, positionID).Scan(&exists)
	return exists, err
}

// GetRecentClosedPositions returns recently closed positions for summary
func (r *Repository) GetRecentClosedPositions(limit int) ([]*models.Position, error) {
	query := `
		SELECT id, symbol, entry_order_id, exit_order_id, entry_price, exit_price,
		       quantity, entry_date, exit_date, realized_pl, realized_pl_pct, holding_days, status, created_at
		FROM journal_positions
		WHERE status = 'closed'
		ORDER BY exit_date DESC
		LIMIT $1
	`

	rows, err := r.db.Query(query, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var positions []*models.Position
	for rows.Next() {
		position := &models.Position{}
		err := rows.Scan(
			&position.ID,
			&position.Symbol,
			&position.EntryOrderID,
			&position.ExitOrderID,
			&position.EntryPrice,
			&position.ExitPrice,
			&position.Quantity,
			&position.EntryDate,
			&position.ExitDate,
			&position.RealizedPL,
			&position.RealizedPLPct,
			&position.HoldingDays,
			&position.Status,
			&position.CreatedAt,
		)
		if err != nil {
			return nil, err
		}
		positions = append(positions, position)
	}

	return positions, rows.Err()
}

// UpdateTradePositionID updates the position_id for a trade
func (r *Repository) UpdateTradePositionID(orderID string, positionID int64) error {
	query := `UPDATE journal_trades SET position_id = $1 WHERE order_id = $2`
	_, err := r.db.Exec(query, positionID, orderID)
	return err
}

// InsertTradeAndOpenPosition atomically inserts a buy trade, creates a new
// position, and links them together. Returns the created position. Returns
// ErrDuplicateTrade if the trade's order_id already exists.
// riskMetrics is optional JSONB data to store in risk_metrics_at_entry (nil to skip).
func (r *Repository) InsertTradeAndOpenPosition(trade *models.Trade, riskMetrics []byte) (*models.Position, error) {
	start := time.Now()

	tx, err := r.db.Begin()
	if err != nil {
		metrics.DBWriteErrors.Inc()
		return nil, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer tx.Rollback()

	// Insert the trade
	if err := r.insertTradeWithTx(tx, trade); err != nil {
		if !errors.Is(err, ErrDuplicateTrade) {
			metrics.DBWriteErrors.Inc()
		}
		return nil, err
	}

	// Create the position
	position, err := r.createPositionWithTx(tx, trade, riskMetrics)
	if err != nil {
		metrics.DBWriteErrors.Inc()
		return nil, fmt.Errorf("failed to create position: %w", err)
	}

	// Link trade to position
	if _, err := tx.Exec(
		`UPDATE journal_trades SET position_id = $1 WHERE order_id = $2`,
		position.ID, trade.OrderID,
	); err != nil {
		metrics.DBWriteErrors.Inc()
		return nil, fmt.Errorf("failed to link trade to position: %w", err)
	}

	if err := tx.Commit(); err != nil {
		metrics.DBWriteErrors.Inc()
		return nil, fmt.Errorf("failed to commit transaction: %w", err)
	}

	metrics.DBWriteDuration.Observe(time.Since(start).Seconds())

	log.Printf("Trade recorded to DB: BUY %s (order=%s, position_id=%d)", trade.Symbol, trade.OrderID, position.ID)
	return position, nil
}

// InsertTradeAndClosePosition atomically inserts a sell trade, closes the
// given position with P&L calculation, and links them together. Returns
// ErrDuplicateTrade if the trade's order_id already exists.
func (r *Repository) InsertTradeAndClosePosition(trade *models.Trade, positionID int64) error {
	start := time.Now()

	tx, err := r.db.Begin()
	if err != nil {
		metrics.DBWriteErrors.Inc()
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer tx.Rollback()

	// Insert the trade
	if err := r.insertTradeWithTx(tx, trade); err != nil {
		if !errors.Is(err, ErrDuplicateTrade) {
			metrics.DBWriteErrors.Inc()
		}
		return err
	}

	// Close the position
	if err := r.closePositionWithTx(tx, positionID, trade); err != nil {
		metrics.DBWriteErrors.Inc()
		return fmt.Errorf("failed to close position: %w", err)
	}

	// Link trade to position
	if _, err := tx.Exec(
		`UPDATE journal_trades SET position_id = $1 WHERE order_id = $2`,
		positionID, trade.OrderID,
	); err != nil {
		metrics.DBWriteErrors.Inc()
		return fmt.Errorf("failed to link trade to position: %w", err)
	}

	if err := tx.Commit(); err != nil {
		metrics.DBWriteErrors.Inc()
		return fmt.Errorf("failed to commit transaction: %w", err)
	}

	metrics.DBWriteDuration.Observe(time.Since(start).Seconds())

	log.Printf("Trade recorded to DB: SELL %s (order=%s, position_id=%d closed)", trade.Symbol, trade.OrderID, positionID)
	return nil
}

// insertTradeWithTx is the transactional variant of InsertTrade.
func (r *Repository) insertTradeWithTx(tx *sql.Tx, trade *models.Trade) error {
	if trade.OrderID == "" {
		return fmt.Errorf("trade has empty order_id: cannot safely deduplicate")
	}

	query := `
		INSERT INTO journal_trades (order_id, symbol, side, quantity, price, total_amount, fees, executed_at, position_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (order_id) DO NOTHING
		RETURNING id
	`

	err := tx.QueryRow(
		query,
		trade.OrderID,
		trade.Symbol,
		trade.Side,
		trade.Quantity,
		trade.Price,
		trade.TotalAmount,
		trade.Fees,
		trade.ExecutedAt,
		trade.PositionID,
	).Scan(&trade.ID)

	if err != sql.ErrNoRows {
		return err
	}

	// ON CONFLICT DO NOTHING — duplicate trade
	fetchErr := tx.QueryRow(
		`SELECT id FROM journal_trades WHERE order_id = $1`,
		trade.OrderID,
	).Scan(&trade.ID)
	if fetchErr != nil {
		return fmt.Errorf("trade conflict detected but could not fetch existing id: %w", fetchErr)
	}

	return ErrDuplicateTrade
}

// createPositionWithTx is the transactional variant of CreatePosition.
// riskMetrics is optional JSONB data (nil stores SQL NULL).
func (r *Repository) createPositionWithTx(tx *sql.Tx, trade *models.Trade, riskMetrics []byte) (*models.Position, error) {
	query := `
		INSERT INTO journal_positions (symbol, entry_order_id, entry_price, quantity, entry_date, status, risk_metrics_at_entry)
		VALUES ($1, $2, $3, $4, $5, 'open', $6)
		RETURNING id, created_at
	`

	position := &models.Position{
		Symbol:       trade.Symbol,
		EntryOrderID: trade.OrderID,
		EntryPrice:   trade.Price,
		Quantity:     trade.Quantity,
		EntryDate:    trade.ExecutedAt,
		Status:       "open",
	}

	// Convert nil to sql.NULL for the JSONB column
	var riskMetricsParam any
	if riskMetrics != nil {
		riskMetricsParam = riskMetrics
	}

	err := tx.QueryRow(
		query,
		position.Symbol,
		position.EntryOrderID,
		position.EntryPrice,
		position.Quantity,
		position.EntryDate,
		riskMetricsParam,
	).Scan(&position.ID, &position.CreatedAt)

	return position, err
}

// closePositionWithTx is the transactional variant of ClosePosition.
func (r *Repository) closePositionWithTx(tx *sql.Tx, positionID int64, exitTrade *models.Trade) error {
	position, err := getPositionByIDTx(tx, positionID)
	if err != nil {
		return err
	}
	if position == nil {
		return fmt.Errorf("cannot close position %d: not found", positionID)
	}

	var entryFees float64
	err = tx.QueryRow(
		`SELECT COALESCE(SUM(fees), 0) FROM journal_trades WHERE position_id = $1 AND side = 'buy'`,
		positionID,
	).Scan(&entryFees)
	if err != nil {
		return fmt.Errorf("failed to query entry fees for position %d: %w", positionID, err)
	}

	// Prorate entry fees for partial sells
	proratedEntryFees := entryFees
	if position.Quantity > 0 && exitTrade.Quantity < position.Quantity {
		proratedEntryFees = entryFees * (exitTrade.Quantity / position.Quantity)
	}

	realizedPL := (exitTrade.Price*exitTrade.Quantity - exitTrade.Fees) - (position.EntryPrice*exitTrade.Quantity + proratedEntryFees)
	totalCost := position.EntryPrice*exitTrade.Quantity + proratedEntryFees
	realizedPLPct := 0.0
	if totalCost > 0 {
		realizedPLPct = (realizedPL / totalCost) * 100
	}
	holdingDays := int(exitTrade.ExecutedAt.Sub(position.EntryDate).Hours() / 24)

	query := `
		UPDATE journal_positions
		SET exit_order_id = $1, exit_price = $2, exit_date = $3,
		    realized_pl = $4, realized_pl_pct = $5, holding_days = $6, status = 'closed'
		WHERE id = $7
	`

	_, err = tx.Exec(
		query,
		exitTrade.OrderID,
		exitTrade.Price,
		exitTrade.ExecutedAt,
		realizedPL,
		realizedPLPct,
		holdingDays,
		positionID,
	)

	return err
}

// reconcileExitAgg is the raw_trades aggregate for a single symbol used to
// decide how a reconciled exit is priced.
type reconcileExitAgg struct {
	clean    bool         // fully exited with known sells: sell_count>0 AND buy_qty==sell_qty
	wavgSell float64      // qty-weighted average sell price (valid only when hasWavg)
	hasWavg  bool         // whether a weighted average sell price could be computed
	lastSell sql.NullTime // most recent sell timestamp (NULL if no sells)
}

// ReconcileClosePositionsNotHeld closes every open journal_positions row whose
// symbol is NOT in the broker's held-symbol set. It reconciles the journal
// against the broker's actual holdings so positions whose closing sell was
// missed on the trading.orders stream do not stay 'open' forever. Held symbols
// (even with fragmented multi-lot open positions) are left completely untouched.
//
// SAFETY: an empty held-symbol set is a no-op (returns 0, nil). We never close
// every open position based on a possibly-erroneous empty snapshot. This guard
// also lives in the service layer; it is duplicated here as defense in depth.
//
// Exit pricing is HYBRID and per symbol, aggregated from the stock-service-owned
// raw_trades table. NOTE: raw_trades stores side in UPPERCASE ('BUY'/'SELL'),
// unlike journal_trades which uses lowercase ('buy'/'sell').
//   - CLEAN (sell_count > 0 AND |buy_qty - sell_qty| < 1e-6): derive a real exit.
//     exit_price = qty-weighted avg sell price, realized_pl = (wavg - entry)*qty
//     per lot, realized_pl_pct = pl/(entry*qty)*100 (guarded), exit_date = last
//     sell, holding_days computed.
//   - NOT CLEAN: mark the row closed with exit_order_id='RECONCILED' but leave
//     exit_price / realized_pl / realized_pl_pct NULL — never fabricate P&L.
//     exit_date and holding_days are set only if the symbol has any sells.
//
// exit_order_id is always 'RECONCILED' so reconciled closes are distinguishable
// from normal sell-driven closes. Everything runs in a single transaction.
// Returns the number of open lots closed.
func (r *Repository) ReconcileClosePositionsNotHeld(heldSymbols []string) (int, error) {
	// SAFETY: never reconcile against an empty snapshot.
	if len(heldSymbols) == 0 {
		return 0, nil
	}

	start := time.Now()

	tx, err := r.db.Begin()
	if err != nil {
		metrics.DBWriteErrors.Inc()
		return 0, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer tx.Rollback()

	// 1. Load all open positions whose symbol is NOT held. Read the full result
	//    set into memory before issuing updates: lib/pq cannot interleave an open
	//    result set with other queries on the same connection/transaction.
	rows, err := tx.Query(
		`SELECT id, symbol, entry_price, quantity, entry_date
		 FROM journal_positions
		 WHERE status = 'open' AND symbol <> ALL($1)`,
		pq.Array(heldSymbols),
	)
	if err != nil {
		metrics.DBWriteErrors.Inc()
		return 0, fmt.Errorf("failed to query not-held open positions: %w", err)
	}

	type openLot struct {
		id         int64
		symbol     string
		entryPrice float64
		quantity   float64
		entryDate  time.Time
	}
	var lots []openLot
	for rows.Next() {
		var l openLot
		if err := rows.Scan(&l.id, &l.symbol, &l.entryPrice, &l.quantity, &l.entryDate); err != nil {
			rows.Close()
			metrics.DBWriteErrors.Inc()
			return 0, fmt.Errorf("failed to scan open position: %w", err)
		}
		lots = append(lots, l)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		metrics.DBWriteErrors.Inc()
		return 0, fmt.Errorf("error iterating open positions: %w", err)
	}
	rows.Close()

	if len(lots) == 0 {
		if err := tx.Commit(); err != nil {
			metrics.DBWriteErrors.Inc()
			return 0, fmt.Errorf("failed to commit (no-op) reconcile: %w", err)
		}
		return 0, nil
	}

	// 2. Aggregate raw_trades once per distinct not-held symbol.
	aggCache := make(map[string]reconcileExitAgg)
	for _, l := range lots {
		if _, ok := aggCache[l.symbol]; ok {
			continue
		}
		agg, err := reconcileAggregateRawTrades(tx, l.symbol)
		if err != nil {
			metrics.DBWriteErrors.Inc()
			return 0, err
		}
		aggCache[l.symbol] = agg
	}

	// 3. Close each not-held open lot with the hybrid exit pricing.
	const updateQuery = `
		UPDATE journal_positions
		SET exit_order_id = $1, exit_price = $2, exit_date = $3,
		    realized_pl = $4, realized_pl_pct = $5, holding_days = $6, status = 'closed'
		WHERE id = $7`

	closed := 0
	for _, l := range lots {
		agg := aggCache[l.symbol]

		var (
			exitPrice     sql.NullFloat64
			realizedPL    sql.NullFloat64
			realizedPLPct sql.NullFloat64
			exitDate      sql.NullTime
			holdingDays   sql.NullInt64
		)

		if agg.clean && agg.hasWavg {
			// Derive a real exit from the known sells.
			exitPrice = sql.NullFloat64{Float64: agg.wavgSell, Valid: true}
			exitDate = agg.lastSell // guaranteed non-NULL when sell_count > 0
			pl := (agg.wavgSell - l.entryPrice) * l.quantity
			realizedPL = sql.NullFloat64{Float64: pl, Valid: true}
			cost := l.entryPrice * l.quantity
			if cost != 0 { // guard divide-by-zero
				realizedPLPct = sql.NullFloat64{Float64: pl / cost * 100, Valid: true}
			}
			if exitDate.Valid {
				days := int64(exitDate.Time.Sub(l.entryDate).Hours() / 24)
				holdingDays = sql.NullInt64{Int64: days, Valid: true}
			}
		} else {
			// Not clean: mark closed, leave P&L NULL. Date it only if there is
			// at least some sell activity to anchor the exit.
			if agg.lastSell.Valid {
				exitDate = agg.lastSell
				days := int64(agg.lastSell.Time.Sub(l.entryDate).Hours() / 24)
				holdingDays = sql.NullInt64{Int64: days, Valid: true}
			}
		}

		if _, err := tx.Exec(updateQuery,
			"RECONCILED", exitPrice, exitDate, realizedPL, realizedPLPct, holdingDays, l.id,
		); err != nil {
			metrics.DBWriteErrors.Inc()
			return 0, fmt.Errorf("failed to close position %d (%s): %w", l.id, l.symbol, err)
		}
		closed++
	}

	if err := tx.Commit(); err != nil {
		metrics.DBWriteErrors.Inc()
		return 0, fmt.Errorf("failed to commit reconcile: %w", err)
	}

	metrics.DBWriteDuration.Observe(time.Since(start).Seconds())
	return closed, nil
}

// reconcileAggregateRawTrades aggregates the stock-service-owned raw_trades
// table for a single symbol to decide how to price a reconciled exit. raw_trades
// stores side in UPPERCASE ('BUY'/'SELL').
func reconcileAggregateRawTrades(tx *sql.Tx, symbol string) (reconcileExitAgg, error) {
	var (
		sellCount       int64
		sellQty         float64
		buyQty          float64
		sumSellNotional sql.NullFloat64
		lastSell        sql.NullTime
	)
	err := tx.QueryRow(`
		SELECT
			COUNT(*) FILTER (WHERE side = 'SELL'),
			COALESCE(SUM(quantity) FILTER (WHERE side = 'SELL'), 0),
			COALESCE(SUM(quantity) FILTER (WHERE side = 'BUY'), 0),
			SUM(price * quantity) FILTER (WHERE side = 'SELL'),
			MAX(executed_at) FILTER (WHERE side = 'SELL')
		FROM raw_trades
		WHERE symbol = $1
	`, symbol).Scan(&sellCount, &sellQty, &buyQty, &sumSellNotional, &lastSell)
	if err != nil {
		return reconcileExitAgg{}, fmt.Errorf("failed to aggregate raw_trades for %s: %w", symbol, err)
	}

	agg := reconcileExitAgg{lastSell: lastSell}
	agg.clean = sellCount > 0 && math.Abs(buyQty-sellQty) < 1e-6
	if sellQty != 0 && sumSellNotional.Valid {
		agg.wavgSell = sumSellNotional.Float64 / sellQty
		agg.hasWavg = true
	}
	return agg, nil
}

// GetJournalStats returns statistics about journal entries
func (r *Repository) GetJournalStats() (map[string]interface{}, error) {
	stats := make(map[string]interface{})

	// Total positions
	var totalPositions, closedPositions, journaledPositions int
	if err := r.db.QueryRow(`SELECT COUNT(*) FROM journal_positions`).Scan(&totalPositions); err != nil {
		return nil, fmt.Errorf("failed to get total positions: %w", err)
	}
	if err := r.db.QueryRow(`SELECT COUNT(*) FROM journal_positions WHERE status = 'closed'`).Scan(&closedPositions); err != nil {
		return nil, fmt.Errorf("failed to get closed positions: %w", err)
	}
	if err := r.db.QueryRow(`SELECT COUNT(*) FROM journal_entries`).Scan(&journaledPositions); err != nil {
		return nil, fmt.Errorf("failed to get journaled positions: %w", err)
	}

	// Win rate from journaled trades
	var wins, losses int
	if err := r.db.QueryRow(`SELECT COUNT(*) FROM journal_positions WHERE status = 'closed' AND realized_pl > 0`).Scan(&wins); err != nil {
		return nil, fmt.Errorf("failed to get wins: %w", err)
	}
	if err := r.db.QueryRow(`SELECT COUNT(*) FROM journal_positions WHERE status = 'closed' AND realized_pl <= 0`).Scan(&losses); err != nil {
		return nil, fmt.Errorf("failed to get losses: %w", err)
	}

	// Average rating
	var avgRating float64
	if err := r.db.QueryRow(`SELECT COALESCE(AVG(rating), 0) FROM journal_entries`).Scan(&avgRating); err != nil {
		return nil, fmt.Errorf("failed to get average rating: %w", err)
	}

	// Total P&L
	var totalPL float64
	if err := r.db.QueryRow(`SELECT COALESCE(SUM(realized_pl), 0) FROM journal_positions WHERE status = 'closed'`).Scan(&totalPL); err != nil {
		return nil, fmt.Errorf("failed to get total P&L: %w", err)
	}

	stats["total_positions"] = totalPositions
	stats["closed_positions"] = closedPositions
	stats["journaled_positions"] = journaledPositions
	stats["pending_journals"] = closedPositions - journaledPositions
	stats["wins"] = wins
	stats["losses"] = losses
	stats["win_rate"] = 0.0
	if closedPositions > 0 {
		stats["win_rate"] = float64(wins) / float64(closedPositions) * 100
	}
	stats["avg_rating"] = avgRating
	stats["total_pl"] = totalPL

	return stats, nil
}
