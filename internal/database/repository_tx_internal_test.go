package database

import (
	"testing"
	"time"

	testkit "github.com/trogers1052/trading-testkit"

	"github.com/trogers1052/trading-journal/internal/models"
)

// newInternalTestRepo spins up a throwaway PostgreSQL container for white-box
// tests that need access to unexported helpers (e.g. getPositionByIDTx).
// Skipped automatically under -short via testkit.NewPostgresContainer.
func newInternalTestRepo(t *testing.T) *Repository {
	t.Helper()
	pc := testkit.NewPostgresContainer(t)
	repo, err := NewRepository(pc.ConnStr)
	if err != nil {
		t.Fatalf("NewRepository: %v", err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	return repo
}

// TestGetPositionByIDTx_SeesUncommittedState is the regression test for FIX 1:
// getPositionByIDTx must query the transaction, not the connection pool, so it
// can see rows written by the same uncommitted transaction (and take a row
// lock). The pool-based GetPositionByID cannot see uncommitted state and would
// return nil here.
func TestGetPositionByIDTx_SeesUncommittedState(t *testing.T) {
	repo := newInternalTestRepo(t)

	tx, err := repo.db.Begin()
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer tx.Rollback()

	trade := &models.Trade{
		OrderID:     "tx-uncommitted-1",
		Symbol:      "AAPL",
		Side:        "buy",
		Quantity:    10,
		Price:       100,
		TotalAmount: 1000,
		ExecutedAt:  time.Now().UTC(),
	}
	created, err := repo.createPositionWithTx(tx, trade, nil)
	if err != nil {
		t.Fatalf("createPositionWithTx: %v", err)
	}

	// The pool cannot see the uncommitted row: proves the read source matters.
	if poolView, err := repo.GetPositionByID(created.ID); err != nil {
		t.Fatalf("GetPositionByID (pool): %v", err)
	} else if poolView != nil {
		t.Fatal("pool read unexpectedly saw uncommitted row; test assumption broken")
	}

	// The tx read MUST see its own uncommitted write.
	txView, err := getPositionByIDTx(tx, created.ID)
	if err != nil {
		t.Fatalf("getPositionByIDTx: %v", err)
	}
	if txView == nil {
		t.Fatal("getPositionByIDTx returned nil for a row written in the same tx (FIX 1 regression)")
	}
	if txView.ID != created.ID || txView.Symbol != "AAPL" || txView.Quantity != 10 {
		t.Fatalf("getPositionByIDTx returned wrong row: %+v", txView)
	}
}

// TestGetPositionByIDTx_NotFound confirms the (nil, nil) no-row contract is
// preserved through the shared scanner.
func TestGetPositionByIDTx_NotFound(t *testing.T) {
	repo := newInternalTestRepo(t)

	tx, err := repo.db.Begin()
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer tx.Rollback()

	got, err := getPositionByIDTx(tx, 987654)
	if err != nil {
		t.Fatalf("getPositionByIDTx: %v", err)
	}
	if got != nil {
		t.Fatalf("expected nil for missing position, got %+v", got)
	}
}
