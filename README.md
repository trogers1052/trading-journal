# trading-journal

A Go microservice in the AI-assisted trading platform that turns every executed
trade into a reflective journal entry. It consumes filled orders from Kafka
(`trading.orders`, published by `robinhood-sync`), reconstructs positions
(entry → exit with realized P&L), and then uses a dedicated Telegram bot to walk
you through a structured post-mortem of each closed trade. Everything is
persisted to PostgreSQL so downstream services (e.g. `reporting-service`) can
analyze signal-to-outcome quality and behavioral patterns.

The journal exists to serve priority #2 of the platform — **improve the trader**:
capturing entry/exit reasoning, emotional state, lessons learned, and a 1–5
self-assessment while the trade is still fresh.

## Role / Architecture

```
robinhood-sync ──(Kafka: trading.orders)──▶ trading-journal ──▶ PostgreSQL
                                                  │                 (journal_trades,
                            (optional) Redis ─────┤                  journal_positions,
                       market:context / indicators:{symbol}          journal_entries)
                                                  │
                                                  ▼
                                          Telegram journal bot
                                       (prompts + /commands to you)
```

**Inputs**
- **Kafka topic `trading.orders`** — `TRADE_DETECTED` events from `robinhood-sync`.
  The consumer starts from the oldest offset so it can replay full trade history.
- **Redis (optional)** — at buy time the service snapshots a risk-metrics
  context from `market:context` (regime, VIX, macro signals — written by
  `context-service`) and `indicators:{symbol}` (RSI, ATR, MACD, Bollinger,
  Stochastic, ADX, EMAs — written by `analytics-service`). If Redis is
  unavailable the snapshot is simply skipped.

**Outputs**
- **PostgreSQL** — three tables created/migrated on startup:
  - `journal_trades` — every buy/sell fill (deduplicated by `order_id`).
  - `journal_positions` — reconstructed positions with realized P&L, holding
    days, `risk_metrics_at_entry` (JSONB), plus analysis columns populated later
    by `reporting-service`.
  - `journal_entries` — your structured reflections, one per closed position.
- **Telegram** — close notifications and an interactive journaling conversation.

### Position lifecycle and catch-up / replay mode

On startup the consumer replays the whole `trading.orders` history in **catch-up
mode** so it can rebuild positions without spamming Telegram. After a short
catch-up window the service switches to **live mode**, sends a stats summary,
then finds every closed position that still lacks a journal entry
(`GetClosedPositionsWithoutJournal`) and prompts you to journal them **one at a
time**. New live closes are journaled immediately after the close notification.

A buy opens a position; a matching sell closes it and computes realized P&L
(net of prorated entry + exit fees), realized P&L %, and holding days. Trades are
inserted and positions opened/closed in a single transaction, with per-symbol
locking and a unique partial index (`one open position per symbol`) to guard
against concurrent buy/sell races across Kafka partitions.

## Features

- Kafka consumer for `trading.orders` with malformed/invalid-event rejection
  (`ValidateTradeEvent`) and at-least-once dedup via a unique `order_id`.
- Automatic position reconstruction with fee-aware realized P&L and P&L %.
- `risk_metrics_at_entry` snapshot from Redis captured at trade entry.
- Catch-up/replay mode on startup so history is rebuilt silently, then a
  one-at-a-time backlog journaling flow for un-journaled closed positions.
- Interactive Telegram journaling: a 9-step guided conversation (entry reasoning,
  exit reasoning, what worked, what didn't, lessons, emotional state, would-repeat,
  1–5 rating, free-form notes).
- Telegram bot commands: `/start`, `/help`, `/skip` (skip the current prompt),
  `/cancel` (cancel the in-progress entry).
- Journal statistics (win rate, total P&L, average rating, pending count) sent
  to Telegram on startup.
- `/health` HTTP endpoint plus a standalone healthcheck binary for Docker
  `HEALTHCHECK`, and Prometheus `/metrics`.
- Graceful shutdown with a bounded deadline that drains Kafka, the bot, Redis,
  and the DB pool in order.

## Configuration

All configuration is via environment variables (see `.env.example`). Use
placeholder values; never commit real secrets.

| Variable | Default | Required | Description |
|----------|---------|----------|-------------|
| `KAFKA_BROKERS` | `localhost:19092` | no | Comma-separated Kafka/Redpanda broker list. |
| `KAFKA_CONSUMER_GROUP` | `trading-journal` | no | Consumer group ID. |
| `KAFKA_ORDERS_TOPIC` | `trading.orders` | no | Topic of trade events from `robinhood-sync`. |
| `DB_HOST` | `localhost` | no | PostgreSQL host. |
| `DB_PORT` | `5432` | no | PostgreSQL port. |
| `DB_USER` | `trader` | no | PostgreSQL user. |
| `DB_PASSWORD` | _(empty)_ | no | PostgreSQL password. |
| `DB_NAME` | `trading_platform` | no | PostgreSQL database name. |
| `TELEGRAM_JOURNAL_BOT_TOKEN` | _(empty)_ | **yes** | Token for the dedicated journal bot (separate from the alerts bot). |
| `TELEGRAM_JOURNAL_CHAT_ID` | `0` | **yes** | Telegram chat ID to journal in. |
| `REDIS_ADDR` | `localhost:6379` | no | Redis address for risk-metrics snapshots; snapshot skipped if unreachable. |
| `REDIS_PASSWORD` | _(empty)_ | no | Redis password. |
| `REDIS_DB` | `0` | no | Redis database index. |
| `JOURNAL_PROMPT_TIMEOUT` | `60` | no | Minutes to wait for a journal entry before reminding. |
| `HEALTH_PORT` | `8080` | no | Port for the `/health` endpoint. |
| `METRICS_PORT` | `9096` | no | Port for the Prometheus `/metrics` endpoint. |

The service fails fast at startup if `TELEGRAM_JOURNAL_BOT_TOKEN` or
`TELEGRAM_JOURNAL_CHAT_ID` is missing.

## Running

### Local

Prerequisites: Go 1.25+, a reachable PostgreSQL, a Kafka/Redpanda broker, and a
Telegram bot token. The required tables are created automatically on first run.

```bash
cp .env.example .env          # then fill in your Telegram token + chat ID
set -a; source .env; set +a   # export the variables
go run ./cmd/journal
```

### Docker

The image is multi-stage and ships as a distroless binary with a built-in
healthcheck.

```bash
docker build -t trading-journal .
docker run --rm \
  --env-file .env \
  -p 8080:8080 \
  -p 9096:9096 \
  trading-journal
```

CI publishes multi-arch images (`linux/amd64,linux/arm64`) to
`ghcr.io/trogers1052/trading-journal`. The Raspberry Pi (arm64) pulls with:

```bash
docker pull ghcr.io/trogers1052/trading-journal:latest
```

## Testing

```bash
go test ./...                       # all tests
go test -race -short -cover ./...   # race detector + coverage (CI parity)
go test -run Integration ./...      # integration tests (testcontainers)
```

CI runs `go vet`, unit tests (`-race -short -cover`), and integration tests on
every push and pull request to `main`; the Docker image is built and pushed only
on pushes to `main`.

## Project layout

```
cmd/
  journal/        # main entry point: wiring, health + metrics servers, shutdown
  healthcheck/    # tiny binary used by the Docker HEALTHCHECK
internal/
  config/         # env-var configuration loader + DSN builder
  database/       # PostgreSQL repository, schema init + migrations
  kafka/          # Sarama consumer group for trading.orders
  redis/          # optional risk-metrics snapshot client
  telegram/       # journal bot: prompts, commands, notifications
  service/        # JournalService: position lifecycle + journaling orchestration
  models/         # domain types + TradeEvent validation
  metrics/        # Prometheus metrics
```

---

## Built with Claude Code

A large portion of this project — implementation, tests, and documentation — was written in pair-programming sessions with [Claude Code](https://claude.com/claude-code), Anthropic's agentic command-line tool.
