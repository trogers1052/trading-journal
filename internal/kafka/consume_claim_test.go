package kafka

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/IBM/sarama"

	"github.com/trogers1052/trading-journal/internal/models"
)

// ---------------------------------------------------------------------------
// Fake sarama session + claim
// ---------------------------------------------------------------------------

type fakeSession struct {
	ctx    context.Context
	marked int
}

func (f *fakeSession) Claims() map[string][]int32               { return nil }
func (f *fakeSession) MemberID() string                         { return "test-member" }
func (f *fakeSession) GenerationID() int32                      { return 1 }
func (f *fakeSession) MarkOffset(string, int32, int64, string)  {}
func (f *fakeSession) Commit()                                  {}
func (f *fakeSession) ResetOffset(string, int32, int64, string) {}
func (f *fakeSession) MarkMessage(*sarama.ConsumerMessage, string) {
	f.marked++
}
func (f *fakeSession) Context() context.Context { return f.ctx }

type fakeClaim struct {
	ch chan *sarama.ConsumerMessage
}

func (f *fakeClaim) Topic() string                            { return "trading.orders" }
func (f *fakeClaim) Partition() int32                         { return 0 }
func (f *fakeClaim) InitialOffset() int64                     { return 0 }
func (f *fakeClaim) HighWaterMarkOffset() int64               { return 0 }
func (f *fakeClaim) Messages() <-chan *sarama.ConsumerMessage { return f.ch }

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

// runClaim feeds the given raw messages through ConsumeClaim and returns the
// handler invocation count + how many messages were marked. The claim channel
// is closed after feeding so ConsumeClaim returns cleanly.
func runClaim(t *testing.T, h *consumerGroupHandler, raws [][]byte) *fakeSession {
	t.Helper()
	sess := &fakeSession{ctx: context.Background()}
	claim := &fakeClaim{ch: make(chan *sarama.ConsumerMessage, len(raws)+1)}
	for _, r := range raws {
		claim.ch <- &sarama.ConsumerMessage{Value: r, Topic: "trading.orders"}
	}
	close(claim.ch) // ConsumeClaim returns nil when channel closes

	if err := h.ConsumeClaim(sess, claim); err != nil {
		t.Fatalf("ConsumeClaim: %v", err)
	}
	return sess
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

func TestConsumeClaim_ValidTrade(t *testing.T) {
	var handled int
	c := &Consumer{tradeHandler: func(context.Context, *models.TradeEvent) error {
		handled++
		return nil
	}}
	h := &consumerGroupHandler{consumer: c, ready: make(chan bool)}

	sess := runClaim(t, h, [][]byte{msgBytes(t, validTradeEvent())})
	if handled != 1 {
		t.Fatalf("handler called %d times, want 1", handled)
	}
	if sess.marked != 1 {
		t.Fatalf("marked %d, want 1", sess.marked)
	}
}

func TestConsumeClaim_MalformedJSON(t *testing.T) {
	var handled int
	c := &Consumer{tradeHandler: func(context.Context, *models.TradeEvent) error {
		handled++
		return nil
	}}
	h := &consumerGroupHandler{consumer: c, ready: make(chan bool)}

	sess := runClaim(t, h, [][]byte{[]byte("{not valid json")})
	if handled != 0 {
		t.Fatalf("handler should not be called for malformed JSON, got %d", handled)
	}
	if sess.marked != 1 {
		t.Fatalf("malformed message should still be marked, got %d", sess.marked)
	}
}

func TestConsumeClaim_InvalidEvent(t *testing.T) {
	var handled int
	c := &Consumer{tradeHandler: func(context.Context, *models.TradeEvent) error {
		handled++
		return nil
	}}
	h := &consumerGroupHandler{consumer: c, ready: make(chan bool)}

	bad := validTradeEvent()
	bad.Data.Side = "invalid-side" // fails ValidateTradeEvent
	sess := runClaim(t, h, [][]byte{msgBytes(t, bad)})
	if handled != 0 {
		t.Fatalf("handler should not be called for invalid event, got %d", handled)
	}
	if sess.marked != 1 {
		t.Fatalf("invalid message should still be marked, got %d", sess.marked)
	}
}

func TestConsumeClaim_NonTradeEvent(t *testing.T) {
	var handled int
	c := &Consumer{tradeHandler: func(context.Context, *models.TradeEvent) error {
		handled++
		return nil
	}}
	h := &consumerGroupHandler{consumer: c, ready: make(chan bool)}

	other := validTradeEvent()
	other.EventType = "SOMETHING_ELSE"
	sess := runClaim(t, h, [][]byte{msgBytes(t, other)})
	if handled != 0 {
		t.Fatalf("handler should not be called for non-trade event, got %d", handled)
	}
	if sess.marked != 1 {
		t.Fatalf("non-trade message should still be marked, got %d", sess.marked)
	}
}

func TestConsumeClaim_HandlerError(t *testing.T) {
	c := &Consumer{tradeHandler: func(context.Context, *models.TradeEvent) error {
		return context.DeadlineExceeded
	}}
	h := &consumerGroupHandler{consumer: c, ready: make(chan bool)}

	// On handler error the message is logged and STILL marked, so a poison
	// event cannot be reprocessed forever and block the partition.
	sess := runClaim(t, h, [][]byte{msgBytes(t, validTradeEvent())})
	if sess.marked != 1 {
		t.Fatalf("message should be marked on handler error to avoid infinite reprocessing, got %d", sess.marked)
	}
}

func TestConsumeClaim_HandlerError_DoesNotBlockSubsequent(t *testing.T) {
	// A failing message must not prevent the next message from being processed
	// and marked. Before the fix, the failing message was never marked and the
	// loop continued, which in real consumption re-delivers the same offset.
	var handled int
	c := &Consumer{tradeHandler: func(_ context.Context, _ *models.TradeEvent) error {
		handled++
		if handled == 1 {
			return context.DeadlineExceeded // first message fails
		}
		return nil // second message succeeds
	}}
	h := &consumerGroupHandler{consumer: c, ready: make(chan bool)}

	first := validTradeEvent()
	second := validTradeEvent()
	second.Data.OrderID = "o-2"

	sess := runClaim(t, h, [][]byte{msgBytes(t, first), msgBytes(t, second)})
	if handled != 2 {
		t.Fatalf("both messages should be handled, got %d", handled)
	}
	if sess.marked != 2 {
		t.Fatalf("both messages should be marked (failed + succeeded), got %d", sess.marked)
	}
}

func TestConsumeClaim_NilHandler(t *testing.T) {
	// With no handler, message is still marked (and ignored).
	c := &Consumer{}
	h := &consumerGroupHandler{consumer: c, ready: make(chan bool)}
	sess := runClaim(t, h, [][]byte{msgBytes(t, validTradeEvent())})
	if sess.marked != 1 {
		t.Fatalf("message should be marked even with nil handler, got %d", sess.marked)
	}
}

func TestConsumeClaim_ContextCancelled(t *testing.T) {
	c := &Consumer{}
	h := &consumerGroupHandler{consumer: c, ready: make(chan bool)}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // already cancelled

	sess := &fakeSession{ctx: ctx}
	// Non-closed channel so the select falls through to ctx.Done().
	claim := &fakeClaim{ch: make(chan *sarama.ConsumerMessage)}
	if err := h.ConsumeClaim(sess, claim); err != nil {
		t.Fatalf("ConsumeClaim with cancelled ctx: %v", err)
	}
}

func TestConsumerGroupHandler_SetupCleanup(t *testing.T) {
	ready := make(chan bool)
	h := &consumerGroupHandler{consumer: &Consumer{}, ready: ready}

	if err := h.Setup(nil); err != nil {
		t.Fatalf("Setup: %v", err)
	}
	// Setup closes the ready channel.
	select {
	case <-ready:
	default:
		t.Fatal("Setup should close ready channel")
	}

	if err := h.Cleanup(nil); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
}
