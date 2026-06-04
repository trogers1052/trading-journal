package kafka

import (
	"context"
	"encoding/json"
	"log"
	"sync"

	"github.com/IBM/sarama"
	commonskafka "github.com/trogers1052/trading-go-commons/kafka"

	"github.com/trogers1052/trading-journal/internal/metrics"
	"github.com/trogers1052/trading-journal/internal/models"
)

// TradeHandler is called when a trade event is received
type TradeHandler func(ctx context.Context, event *models.TradeEvent) error

// Consumer wraps the shared trading-go-commons sarama-based consumer group for
// Kafka consumption of trade events on the orders topic.
//
// It consumes the orders topic from the oldest offset (to catch all historical
// trades on a fresh group) and uses the mark-and-continue error policy: every
// message — malformed, invalid, non-trade, handler-failure, or success — has its
// offset advanced so a poison event can never wedge the partition in an infinite
// reprocess loop.
type Consumer struct {
	group        *commonskafka.ConsumerGroup
	ordersTopic  string
	tradeHandler TradeHandler

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewConsumer creates a new Kafka consumer joined to groupID and subscribed to
// ordersTopic. It preserves the previous sarama configuration: start from the
// oldest offset (catch all trades on a fresh group), protocol version V2_8_0_0,
// and a mark-and-continue handler-error policy.
func NewConsumer(brokers []string, groupID, ordersTopic string) (*Consumer, error) {
	c := &Consumer{
		ordersTopic: ordersTopic,
	}

	group, err := commonskafka.NewConsumerGroup(
		brokers,
		groupID,
		[]string{ordersTopic},
		c.handleMessage,
		commonskafka.WithInitialOffset(sarama.OffsetOldest),
		commonskafka.WithOnError(commonskafka.MarkAndContinue),
		commonskafka.WithConsumerVersion(sarama.V2_8_0_0),
	)
	if err != nil {
		return nil, err
	}

	c.group = group
	return c, nil
}

// SetTradeHandler sets the handler for trade events
func (c *Consumer) SetTradeHandler(handler TradeHandler) {
	c.tradeHandler = handler
}

// Start begins consuming messages in the background and returns once consumption
// has begun. The consumer runs until ctx is cancelled or Close is called.
func (c *Consumer) Start(ctx context.Context) error {
	ctx, c.cancel = context.WithCancel(ctx)

	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		// Run blocks until ctx is cancelled, transparently handling
		// session/rebalance cycles and reconnecting on transient errors.
		if err := c.group.Run(ctx); err != nil {
			log.Printf("Error from consumer: %v", err)
		}
	}()

	// The shared group establishes the session lazily on the first Run
	// iteration; we do not block on a broker round-trip here, preserving the
	// previous non-blocking Start semantics.
	log.Println("Kafka consumer started and ready")
	return nil
}

// Close stops the consumer gracefully: it cancels the Run context, waits for the
// consume goroutine to drain, then releases the underlying consumer group.
func (c *Consumer) Close() error {
	if c.cancel != nil {
		c.cancel()
	}
	c.wg.Wait()
	if c.group != nil {
		return c.group.Close()
	}
	return nil
}

// truncateBytes returns at most maxLen bytes of b as a string, appending
// "...(truncated)" if the input was longer. Useful for safe logging of
// potentially large or malformed Kafka message payloads.
func truncateBytes(b []byte, maxLen int) string {
	if len(b) <= maxLen {
		return string(b)
	}
	return string(b[:maxLen]) + "...(truncated)"
}

// handleMessage is the shared-package Handler for a single consumed record. It
// reproduces the previous ConsumeClaim per-message logic exactly:
//
//   - count every consumed message,
//   - reject malformed JSON (log + return nil so the offset is marked),
//   - reject events that fail domain validation (log + return nil → marked),
//   - process only TRADE_DETECTED events through the trade handler; ignore
//     other event types,
//   - on handler failure, log and return nil so the message is still marked
//     (mark-and-continue) and a poison event cannot block the partition.
//
// Because every path returns nil, the offset is always advanced — matching the
// shared group's MarkAndContinue policy and the prior always-mark behaviour.
func (c *Consumer) handleMessage(ctx context.Context, msg *commonskafka.Message) error {
	metrics.KafkaConsumed.Inc()

	if c.tradeHandler == nil {
		return nil
	}

	var event models.TradeEvent
	if err := json.Unmarshal(msg.Value, &event); err != nil {
		log.Printf("WARNING: Rejecting malformed trade event (unmarshal failed): %v | raw: %s", err, truncateBytes(msg.Value, 256))
		return nil
	}

	// Validate required fields before processing.
	if err := models.ValidateTradeEvent(&event); err != nil {
		log.Printf("WARNING: Rejecting invalid trade event: %v | event_type=%s order_id=%s symbol=%s",
			err, event.EventType, event.Data.OrderID, event.Data.Symbol)
		return nil
	}

	// Only process TRADE_DETECTED events.
	if event.EventType != "TRADE_DETECTED" {
		log.Printf("Ignoring non-trade event: %s (offset=%d)", event.EventType, msg.Offset)
		return nil
	}

	log.Printf("Received trade event: %s %s %s @ %s (order=%s, offset=%d)",
		event.Data.Side, event.Data.Quantity, event.Data.Symbol,
		event.Data.AveragePrice, event.Data.OrderID, msg.Offset)
	metrics.TradesConsumed.WithLabelValues(event.Data.Side).Inc()

	if err := c.tradeHandler(ctx, &event); err != nil {
		// Mark-and-continue: log and return nil so the failing event's offset is
		// advanced and it is not reprocessed in an infinite loop, blocking the
		// partition. There is no dead-letter sink here; the error is logged.
		// ErrDuplicateTrade is already handled as a no-op inside the handler.
		log.Printf("Failed to handle trade event (offset=%d order_id=%s): %v — marking and advancing",
			msg.Offset, event.Data.OrderID, err)
	}

	return nil
}
