package kafka

import (
	"context"
	"encoding/json"
	"log"
	"sync"

	"github.com/IBM/sarama"
	"github.com/trogers1052/trading-journal/internal/metrics"
	"github.com/trogers1052/trading-journal/internal/models"
)

// TradeHandler is called when a trade event is received
type TradeHandler func(ctx context.Context, event *models.TradeEvent) error

// Consumer wraps Sarama consumer group for Kafka consumption
type Consumer struct {
	client       sarama.ConsumerGroup
	ordersTopic  string
	tradeHandler TradeHandler
	ready        chan bool
	cancel       context.CancelFunc
	wg           sync.WaitGroup
}

// NewConsumer creates a new Kafka consumer
func NewConsumer(brokers []string, groupID, ordersTopic string) (*Consumer, error) {
	config := sarama.NewConfig()
	config.Consumer.Group.Rebalance.GroupStrategies = []sarama.BalanceStrategy{sarama.NewBalanceStrategyRoundRobin()}
	config.Consumer.Offsets.Initial = sarama.OffsetOldest // Start from beginning to catch all trades
	config.Version = sarama.V2_8_0_0

	client, err := sarama.NewConsumerGroup(brokers, groupID, config)
	if err != nil {
		return nil, err
	}

	return &Consumer{
		client:      client,
		ordersTopic: ordersTopic,
		ready:       make(chan bool),
	}, nil
}

// SetTradeHandler sets the handler for trade events
func (c *Consumer) SetTradeHandler(handler TradeHandler) {
	c.tradeHandler = handler
}

// Start begins consuming messages
func (c *Consumer) Start(ctx context.Context) error {
	ctx, c.cancel = context.WithCancel(ctx)

	topics := []string{c.ordersTopic}

	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		for {
			handler := &consumerGroupHandler{
				consumer: c,
				ready:    c.ready,
			}

			if err := c.client.Consume(ctx, topics, handler); err != nil {
				log.Printf("Error from consumer: %v", err)
			}

			if ctx.Err() != nil {
				return
			}

			c.ready = make(chan bool)
		}
	}()

	<-c.ready
	log.Println("Kafka consumer started and ready")
	return nil
}

// Close stops the consumer gracefully
func (c *Consumer) Close() error {
	if c.cancel != nil {
		c.cancel()
	}
	c.wg.Wait()
	return c.client.Close()
}

// consumerGroupHandler implements sarama.ConsumerGroupHandler
type consumerGroupHandler struct {
	consumer *Consumer
	ready    chan bool
}

func (h *consumerGroupHandler) Setup(sarama.ConsumerGroupSession) error {
	close(h.ready)
	return nil
}

func (h *consumerGroupHandler) Cleanup(sarama.ConsumerGroupSession) error {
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

func (h *consumerGroupHandler) ConsumeClaim(session sarama.ConsumerGroupSession, claim sarama.ConsumerGroupClaim) error {
	for {
		select {
		case message, ok := <-claim.Messages():
			if !ok {
				return nil
			}

			metrics.KafkaConsumed.Inc()

			ctx := session.Context()

			if h.consumer.tradeHandler != nil {
				var event models.TradeEvent
				if err := json.Unmarshal(message.Value, &event); err != nil {
					log.Printf("WARNING: Rejecting malformed trade event (unmarshal failed): %v | raw: %s", err, truncateBytes(message.Value, 256))
					session.MarkMessage(message, "")
					continue
				}

				// Validate required fields before processing
				if err := models.ValidateTradeEvent(&event); err != nil {
					log.Printf("WARNING: Rejecting invalid trade event: %v | event_type=%s order_id=%s symbol=%s",
						err, event.EventType, event.Data.OrderID, event.Data.Symbol)
					session.MarkMessage(message, "")
					continue
				}

				// Only process TRADE_DETECTED events
				if event.EventType == "TRADE_DETECTED" {
					log.Printf("Received trade event: %s %s %s @ %s (order=%s, offset=%d)",
						event.Data.Side, event.Data.Quantity, event.Data.Symbol,
						event.Data.AveragePrice, event.Data.OrderID, message.Offset)
					metrics.TradesConsumed.WithLabelValues(event.Data.Side).Inc()
					if err := h.consumer.tradeHandler(ctx, &event); err != nil {
						// Mark the message after a failed handle (fall through to
						// MarkMessage below) so a poison/failing event is not
						// reprocessed in an infinite loop, blocking the partition.
						// There is no dead-letter sink here; the error is logged
						// and the offset advances. ErrDuplicateTrade is already
						// handled as a no-op inside the handler.
						log.Printf("Failed to handle trade event (offset=%d order_id=%s): %v — marking and advancing",
							message.Offset, event.Data.OrderID, err)
					}
				} else {
					log.Printf("Ignoring non-trade event: %s (offset=%d)", event.EventType, message.Offset)
				}
			}

			session.MarkMessage(message, "")

		case <-session.Context().Done():
			return nil
		}
	}
}
