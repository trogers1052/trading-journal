package kafka_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	schemas "github.com/trogers1052/trading-event-schemas"
	"github.com/trogers1052/trading-journal/internal/models"
	testkit "github.com/trogers1052/trading-testkit"
)

func TestContract_TradeEvent_Consumer(t *testing.T) {
	raw := testkit.LoadContract("trade_event.json")

	var event models.TradeEvent
	err := json.Unmarshal(raw, &event)
	require.NoError(t, err, "canonical trade_event.json must unmarshal into models.TradeEvent")

	assert.Equal(t, "TRADE_DETECTED", event.EventType)
	assert.Equal(t, "robinhood", event.Source)
	assert.False(t, event.Timestamp.IsZero(), "Timestamp should not be zero")

	assert.Equal(t, "order-contract-001", event.Data.OrderID)
	assert.Equal(t, "PLTR", event.Data.Symbol)
	assert.Equal(t, "buy", event.Data.Side)
	assert.Equal(t, "25", event.Data.Quantity)
	assert.Equal(t, "42.50", event.Data.AveragePrice)
	assert.Equal(t, "1062.50", event.Data.TotalNotional)
	assert.Equal(t, "0.02", event.Data.Fees)
	assert.Equal(t, "filled", event.Data.State)
	require.NotNil(t, event.Data.ExecutedAt, "ExecutedAt should not be nil")
	assert.Equal(t, "2026-03-10T14:29:00Z", event.Data.CreatedAt)
}

// TestContract_TradeEvent_SchemaSourceOfTruth closes the consumer↔contract loop
// directly against the source of truth (the trading-event-schemas Go module),
// rather than the testkit's copy of the example. It asserts that:
//  1. the canonical example for the trade_event the journal CONSUMES on the
//     trading.orders topic (event_type TRADE_DETECTED) unmarshals cleanly into
//     the journal's own models.TradeEvent,
//  2. the consumer's domain validation (models.ValidateTradeEvent) accepts it,
//  3. the same example validates against the published JSON Schema.
func TestContract_TradeEvent_SchemaSourceOfTruth(t *testing.T) {
	raw, err := schemas.Example("trade_event")
	require.NoError(t, err, "schemas.Example(\"trade_event\") must load the canonical example")

	// 1. The consumer can parse the canonical example into its own model.
	var event models.TradeEvent
	err = json.Unmarshal(raw, &event)
	require.NoError(t, err, "canonical trade_event example must unmarshal into models.TradeEvent")

	assert.Equal(t, "TRADE_DETECTED", event.EventType, "journal consumes TRADE_DETECTED on trading.orders")
	assert.Equal(t, "robinhood", event.Source)
	assert.False(t, event.Timestamp.IsZero(), "Timestamp should not be zero")
	assert.NotEmpty(t, event.Data.OrderID)
	assert.NotEmpty(t, event.Data.Symbol)

	// 2. The consumer's own domain validation accepts the canonical example.
	err = models.ValidateTradeEvent(&event)
	require.NoError(t, err, "models.ValidateTradeEvent must accept the canonical trade_event example")

	// 3. The canonical example conforms to the published JSON Schema.
	err = schemas.Validate("trade_event", raw)
	require.NoError(t, err, "canonical trade_event example must validate against its JSON Schema")
}

func TestContract_TradeEvent_Roundtrip(t *testing.T) {
	raw := testkit.LoadContract("trade_event.json")

	var original models.TradeEvent
	err := json.Unmarshal(raw, &original)
	require.NoError(t, err, "initial unmarshal must succeed")

	marshaled, err := json.Marshal(original)
	require.NoError(t, err, "re-marshal must succeed")

	var roundtripped models.TradeEvent
	err = json.Unmarshal(marshaled, &roundtripped)
	require.NoError(t, err, "roundtrip unmarshal must succeed")

	assert.Equal(t, original.Data.OrderID, roundtripped.Data.OrderID)
	assert.Equal(t, original.Data.Symbol, roundtripped.Data.Symbol)
}
