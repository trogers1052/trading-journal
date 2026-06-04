package kafka

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	commonskafka "github.com/trogers1052/trading-go-commons/kafka"

	"github.com/trogers1052/trading-journal/internal/models"
)

// ---------------------------------------------------------------------------
// Handler-level tests
//
// Message marking is now owned by the shared trading-go-commons ConsumerGroup
// (MarkAndContinue policy): the handler returning nil tells the group to mark
// (advance) the offset. The previous always-mark behaviour is therefore
// expressed as "handleMessage returns nil on every path" — malformed, invalid,
// non-trade, handler-failure, and success — so a poison event can never wedge
// the partition. These tests assert that contract directly against
// handleMessage, plus the handler-invocation counts they exercised before.
// ---------------------------------------------------------------------------

func msgBytes(t *testing.T, ev models.TradeEvent) []byte {
	t.Helper()
	b, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

func validTradeEvent() models.TradeEvent {
	return models.TradeEvent{
		EventType: "TRADE_DETECTED",
		Source:    "robinhood",
		Timestamp: time.Now().UTC(),
		Data: models.TradeData{
			OrderID:       "o-1",
			Symbol:        "AAPL",
			Side:          "buy",
			Quantity:      "10",
			AveragePrice:  "100",
			TotalNotional: "1000",
			Fees:          "0",
		},
	}
}

// deliver runs a single raw payload through the consumer's handleMessage Handler
// and returns its error. A nil return means the shared group would mark
// (advance) the offset.
func deliver(c *Consumer, raw []byte) error {
	return c.handleMessage(context.Background(), &commonskafka.Message{
		Topic: "trading.orders",
		Value: raw,
	})
}

func TestSetTradeHandler(t *testing.T) {
	c := &Consumer{}
	called := false
	c.SetTradeHandler(func(context.Context, *models.TradeEvent) error {
		called = true
		return nil
	})
	if c.tradeHandler == nil {
		t.Fatal("handler not set")
	}
	_ = c.tradeHandler(context.Background(), nil)
	if !called {
		t.Fatal("handler not invoked")
	}
}

func TestHandleMessage_ValidTrade(t *testing.T) {
	var handled int
	c := &Consumer{tradeHandler: func(context.Context, *models.TradeEvent) error {
		handled++
		return nil
	}}

	if err := deliver(c, msgBytes(t, validTradeEvent())); err != nil {
		t.Fatalf("handleMessage should return nil (mark) on success, got %v", err)
	}
	if handled != 1 {
		t.Fatalf("handler called %d times, want 1", handled)
	}
}

func TestHandleMessage_MalformedJSON(t *testing.T) {
	var handled int
	c := &Consumer{tradeHandler: func(context.Context, *models.TradeEvent) error {
		handled++
		return nil
	}}

	if err := deliver(c, []byte("{not valid json")); err != nil {
		t.Fatalf("malformed message should return nil (mark), got %v", err)
	}
	if handled != 0 {
		t.Fatalf("handler should not be called for malformed JSON, got %d", handled)
	}
}

func TestHandleMessage_InvalidEvent(t *testing.T) {
	var handled int
	c := &Consumer{tradeHandler: func(context.Context, *models.TradeEvent) error {
		handled++
		return nil
	}}

	bad := validTradeEvent()
	bad.Data.Side = "invalid-side" // fails ValidateTradeEvent
	if err := deliver(c, msgBytes(t, bad)); err != nil {
		t.Fatalf("invalid message should return nil (mark), got %v", err)
	}
	if handled != 0 {
		t.Fatalf("handler should not be called for invalid event, got %d", handled)
	}
}

func TestHandleMessage_NonTradeEvent(t *testing.T) {
	var handled int
	c := &Consumer{tradeHandler: func(context.Context, *models.TradeEvent) error {
		handled++
		return nil
	}}

	other := validTradeEvent()
	other.EventType = "SOMETHING_ELSE"
	if err := deliver(c, msgBytes(t, other)); err != nil {
		t.Fatalf("non-trade message should return nil (mark), got %v", err)
	}
	if handled != 0 {
		t.Fatalf("handler should not be called for non-trade event, got %d", handled)
	}
}

func TestHandleMessage_HandlerError(t *testing.T) {
	c := &Consumer{tradeHandler: func(context.Context, *models.TradeEvent) error {
		return context.DeadlineExceeded
	}}

	// On handler error the message is logged and STILL marked (handleMessage
	// returns nil), so a poison event cannot be reprocessed forever and block
	// the partition. This is the mark-and-continue contract.
	if err := deliver(c, msgBytes(t, validTradeEvent())); err != nil {
		t.Fatalf("handler error must return nil (mark) to avoid infinite reprocessing, got %v", err)
	}
}

func TestHandleMessage_HandlerError_DoesNotBlockSubsequent(t *testing.T) {
	// A failing message must not prevent the next message from being processed
	// and marked. Both messages return nil (mark); without that, the failing
	// message's offset is never advanced and the partition re-delivers it.
	var handled int
	c := &Consumer{tradeHandler: func(_ context.Context, _ *models.TradeEvent) error {
		handled++
		if handled == 1 {
			return context.DeadlineExceeded // first message fails
		}
		return nil // second message succeeds
	}}

	first := validTradeEvent()
	second := validTradeEvent()
	second.Data.OrderID = "o-2"

	if err := deliver(c, msgBytes(t, first)); err != nil {
		t.Fatalf("first (failing) message should return nil (mark), got %v", err)
	}
	if err := deliver(c, msgBytes(t, second)); err != nil {
		t.Fatalf("second (succeeding) message should return nil (mark), got %v", err)
	}
	if handled != 2 {
		t.Fatalf("both messages should be handled, got %d", handled)
	}
}

func TestHandleMessage_NilHandler(t *testing.T) {
	// With no handler, the message is still marked (return nil) and ignored.
	c := &Consumer{}
	if err := deliver(c, msgBytes(t, validTradeEvent())); err != nil {
		t.Fatalf("message should return nil (mark) even with nil handler, got %v", err)
	}
}
