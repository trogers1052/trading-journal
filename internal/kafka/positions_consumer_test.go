package kafka

import (
	"context"
	"testing"

	commonskafka "github.com/trogers1052/trading-go-commons/kafka"

	"github.com/trogers1052/trading-journal/internal/models"
)

// ---------------------------------------------------------------------------
// extractHeldSymbols
// ---------------------------------------------------------------------------

func TestExtractHeldSymbols_Basic(t *testing.T) {
	positions := []models.PositionData{
		{Symbol: "IAUM"},
		{Symbol: "FCX"},
	}
	held := extractHeldSymbols(positions)
	if len(held) != 2 {
		t.Fatalf("held len = %d, want 2 (%v)", len(held), held)
	}
	set := map[string]bool{}
	for _, s := range held {
		set[s] = true
	}
	if !set["IAUM"] || !set["FCX"] {
		t.Fatalf("held = %v, want IAUM and FCX", held)
	}
}

func TestExtractHeldSymbols_DedupAndTrimAndEmpty(t *testing.T) {
	positions := []models.PositionData{
		{Symbol: "IAUM"},
		{Symbol: " IAUM "}, // trimmed → duplicate
		{Symbol: ""},       // skipped
		{Symbol: "   "},    // whitespace only → skipped
		{Symbol: "FCX"},
	}
	held := extractHeldSymbols(positions)
	if len(held) != 2 {
		t.Fatalf("held = %v, want exactly [IAUM FCX]", held)
	}
}

func TestExtractHeldSymbols_Empty(t *testing.T) {
	if got := extractHeldSymbols(nil); len(got) != 0 {
		t.Fatalf("held = %v, want empty", got)
	}
}

// ---------------------------------------------------------------------------
// handleMessage — parsing / event-type routing
// ---------------------------------------------------------------------------

func TestPositionsConsumer_HandleSnapshot_ExtractsHeld(t *testing.T) {
	var gotHeld []string
	called := false

	c := &PositionsConsumer{positionsTopic: "trading.positions"}
	c.SetPositionsHandler(func(_ context.Context, held []string) error {
		called = true
		gotHeld = held
		return nil
	})

	payload := []byte(`{
		"event_type":"POSITIONS_SNAPSHOT",
		"source":"robinhood",
		"timestamp":"2026-07-24T12:00:00Z",
		"data":{"positions":[
			{"symbol":"IAUM","quantity":"19.85","average_buy_price":"48.86"},
			{"symbol":"FCX","quantity":"5","average_buy_price":"40"}
		],"buying_power":"100","cash":"50","total_equity":"1000"}
	}`)

	if err := c.handleMessage(context.Background(), &commonskafka.Message{Value: payload}); err != nil {
		t.Fatalf("handleMessage: %v", err)
	}
	if !called {
		t.Fatal("handler was not called for POSITIONS_SNAPSHOT")
	}
	if len(gotHeld) != 2 {
		t.Fatalf("held = %v, want 2 symbols", gotHeld)
	}
	set := map[string]bool{}
	for _, s := range gotHeld {
		set[s] = true
	}
	if !set["IAUM"] || !set["FCX"] {
		t.Fatalf("held = %v, want IAUM and FCX", gotHeld)
	}
}

func TestPositionsConsumer_IgnoresOtherEventTypes(t *testing.T) {
	called := false
	c := &PositionsConsumer{positionsTopic: "trading.positions"}
	c.SetPositionsHandler(func(_ context.Context, _ []string) error {
		called = true
		return nil
	})

	payload := []byte(`{"event_type":"TRADE_DETECTED","data":{"positions":[{"symbol":"IAUM"}]}}`)
	if err := c.handleMessage(context.Background(), &commonskafka.Message{Value: payload}); err != nil {
		t.Fatalf("handleMessage: %v", err)
	}
	if called {
		t.Fatal("handler must NOT be called for non-POSITIONS_SNAPSHOT events")
	}
}

func TestPositionsConsumer_MalformedJSON_Ignored(t *testing.T) {
	called := false
	c := &PositionsConsumer{positionsTopic: "trading.positions"}
	c.SetPositionsHandler(func(_ context.Context, _ []string) error {
		called = true
		return nil
	})

	// Malformed JSON must be marked-and-continue (nil error), handler not called.
	if err := c.handleMessage(context.Background(), &commonskafka.Message{Value: []byte(`{not json`)}); err != nil {
		t.Fatalf("handleMessage should not return error (mark-and-continue): %v", err)
	}
	if called {
		t.Fatal("handler must not be called for malformed JSON")
	}
}

func TestPositionsConsumer_NilHandler_NoPanic(t *testing.T) {
	c := &PositionsConsumer{positionsTopic: "trading.positions"}
	payload := []byte(`{"event_type":"POSITIONS_SNAPSHOT","data":{"positions":[{"symbol":"IAUM"}]}}`)
	if err := c.handleMessage(context.Background(), &commonskafka.Message{Value: payload}); err != nil {
		t.Fatalf("handleMessage with nil handler: %v", err)
	}
}
