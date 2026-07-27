package kafka

import (
	"context"
	"encoding/json"
	"log"
	"strings"
	"sync"

	commonskafka "github.com/trogers1052/trading-go-commons/kafka"

	"github.com/trogers1052/trading-journal/internal/metrics"
	"github.com/trogers1052/trading-journal/internal/models"
)

// PositionsHandler is called with the set of symbols the broker currently holds
// when a POSITIONS_SNAPSHOT event is received.
type PositionsHandler func(ctx context.Context, heldSymbols []string) error

// PositionsConsumer wraps the shared trading-go-commons consumer group to
// consume broker position snapshots on the positions topic and drive journal-
// vs-broker reconciliation.
//
// Unlike the orders Consumer, it starts from the NEWEST offset: only live
// snapshots matter for reconciliation, not the full snapshot history. It uses a
// dedicated consumer group (groupID+"-positions") so it tracks its own offsets
// independently of the orders consumer, and the mark-and-continue error policy
// so a poison snapshot can never wedge the partition.
type PositionsConsumer struct {
	group          *commonskafka.ConsumerGroup
	positionsTopic string
	handler        PositionsHandler

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewPositionsConsumer creates a new Kafka consumer joined to
// groupID+"-positions" and subscribed to positionsTopic. It starts from the
// newest offset (live snapshots only) with a mark-and-continue error policy.
func NewPositionsConsumer(brokers []string, groupID, positionsTopic string) (*PositionsConsumer, error) {
	c := &PositionsConsumer{
		positionsTopic: positionsTopic,
	}

	group, err := commonskafka.NewConsumerGroup(
		brokers,
		groupID+"-positions", // dedicated group so offsets are independent of orders
		[]string{positionsTopic},
		c.handleMessage,
		commonskafka.WithInitialOffset(commonskafka.OffsetNewest), // live snapshots only, not history
		commonskafka.WithOnError(commonskafka.MarkAndContinue),
	)
	if err != nil {
		return nil, err
	}

	c.group = group
	return c, nil
}

// SetPositionsHandler sets the handler invoked with the held-symbol set on each
// POSITIONS_SNAPSHOT event.
func (c *PositionsConsumer) SetPositionsHandler(handler PositionsHandler) {
	c.handler = handler
}

// Start begins consuming messages in the background and returns once consumption
// has begun. The consumer runs until ctx is cancelled or Close is called.
func (c *PositionsConsumer) Start(ctx context.Context) error {
	ctx, c.cancel = context.WithCancel(ctx)

	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		if err := c.group.Run(ctx); err != nil {
			log.Printf("Error from positions consumer: %v", err)
		}
	}()

	log.Println("Kafka positions consumer started and ready")
	return nil
}

// Close stops the consumer gracefully: cancels Run, waits for the consume
// goroutine to drain, then releases the underlying consumer group.
func (c *PositionsConsumer) Close() error {
	if c.cancel != nil {
		c.cancel()
	}
	c.wg.Wait()
	if c.group != nil {
		return c.group.Close()
	}
	return nil
}

// handleMessage is the shared-package Handler for a single consumed record. It
// counts every consumed message, rejects malformed JSON, ignores non-snapshot
// event types, extracts the held-symbol set, and dispatches it to the handler.
// Every path returns nil so the offset is always advanced (mark-and-continue):
// a poison snapshot can never block the partition.
func (c *PositionsConsumer) handleMessage(ctx context.Context, msg *commonskafka.Message) error {
	metrics.KafkaConsumed.Inc()

	if c.handler == nil {
		return nil
	}

	var event models.PositionsEvent
	if err := json.Unmarshal(msg.Value, &event); err != nil {
		log.Printf("WARNING: Rejecting malformed positions event (unmarshal failed): %v | raw: %s", err, truncateBytes(msg.Value, 256))
		return nil
	}

	// Only process POSITIONS_SNAPSHOT events; ignore anything else.
	if event.EventType != "POSITIONS_SNAPSHOT" {
		log.Printf("Ignoring non-positions event: %s (offset=%d)", event.EventType, msg.Offset)
		return nil
	}

	held := extractHeldSymbols(event.Data.Positions)
	log.Printf("Received positions snapshot: %d positions, %d held symbol(s) (offset=%d)",
		len(event.Data.Positions), len(held), msg.Offset)

	if err := c.handler(ctx, held); err != nil {
		// Mark-and-continue: log and return nil so the snapshot's offset is
		// advanced and it is not reprocessed in an infinite loop.
		log.Printf("Failed to handle positions snapshot (offset=%d): %v — marking and advancing", msg.Offset, err)
	}

	return nil
}

// extractHeldSymbols returns the de-duplicated set of non-empty symbols present
// in a snapshot's positions list.
func extractHeldSymbols(positions []models.PositionData) []string {
	seen := make(map[string]struct{}, len(positions))
	held := make([]string, 0, len(positions))
	for _, p := range positions {
		sym := strings.TrimSpace(p.Symbol)
		if sym == "" {
			continue
		}
		if _, ok := seen[sym]; ok {
			continue
		}
		seen[sym] = struct{}{}
		held = append(held, sym)
	}
	return held
}
