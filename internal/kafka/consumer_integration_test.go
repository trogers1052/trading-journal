package kafka

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	commonskafka "github.com/trogers1052/trading-go-commons/kafka"
	testkit "github.com/trogers1052/trading-testkit"

	"github.com/trogers1052/trading-journal/internal/models"
)

// TestConsumer_EndToEnd starts a real Redpanda (Kafka-compatible) broker,
// produces a TRADE_DETECTED event, and verifies the Consumer wiring
// (NewConsumer → Start → shared ConsumerGroup.Run → handleMessage →
// tradeHandler → Close) delivers it round-trip.
//
// Skipped with -short via testkit.NewRedpandaContainer.
func TestConsumer_EndToEnd(t *testing.T) {
	rc := testkit.NewRedpandaContainer(t)
	const topic = "trading.orders"
	rc.CreateTopic(t, topic, 1)

	// Produce a valid trade event.
	producer, err := commonskafka.NewProducer([]string{rc.Brokers})
	if err != nil {
		t.Fatalf("NewProducer: %v", err)
	}
	defer producer.Close()

	ts := time.Now().UTC().Format(time.RFC3339)
	event := models.TradeEvent{
		EventType: "TRADE_DETECTED",
		Source:    "robinhood",
		Timestamp: time.Now().UTC(),
		Data: models.TradeData{
			OrderID:       "e2e-1",
			Symbol:        "AAPL",
			Side:          "buy",
			Quantity:      "10",
			AveragePrice:  "100",
			TotalNotional: "1000",
			Fees:          "0",
			ExecutedAt:    &ts,
		},
	}
	payload, _ := json.Marshal(event)
	if err := producer.Publish(context.Background(), topic, nil, payload); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	// Wire up the consumer.
	consumer, err := NewConsumer([]string{rc.Brokers}, "test-journal-group", topic)
	if err != nil {
		t.Fatalf("NewConsumer: %v", err)
	}

	received := make(chan *models.TradeEvent, 1)
	consumer.SetTradeHandler(func(_ context.Context, ev *models.TradeEvent) error {
		select {
		case received <- ev:
		default:
		}
		return nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := consumer.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() {
		if err := consumer.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()

	select {
	case ev := <-received:
		if ev.Data.OrderID != "e2e-1" || ev.Data.Symbol != "AAPL" {
			t.Fatalf("unexpected event delivered: %+v", ev.Data)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for trade event to be consumed")
	}
}

func TestNewConsumer_NoBrokers(t *testing.T) {
	// Construction must fail fast when no broker is supplied. Under kafka-go the
	// consumer group connects lazily (no metadata round-trip at construction), so
	// an unreachable-but-syntactically-valid broker no longer errors at
	// NewConsumer time; the deterministic construction-error path is an empty
	// broker list, which the shared NewConsumerGroup rejects.
	_, err := NewConsumer(nil, "g", "trading.orders")
	if err == nil {
		t.Fatal("expected error when no brokers are supplied")
	}
}
