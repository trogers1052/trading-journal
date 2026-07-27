package config

import (
	"fmt"

	"github.com/trogers1052/trading-go-commons/env"
)

// Config holds all configuration for the trading journal service
type Config struct {
	// Kafka
	KafkaBrokers        []string
	KafkaConsumerGroup  string
	KafkaOrdersTopic    string // trading.orders from robinhood-sync
	KafkaPositionsTopic string // trading.positions snapshot from robinhood-sync

	// Database (PostgreSQL)
	DBHost     string
	DBPort     int
	DBUser     string
	DBPassword string
	DBName     string

	// Telegram Journal Bot (separate bot from alerts)
	TelegramBotToken string
	TelegramChatID   int64

	// Redis (for risk metrics snapshot at trade entry)
	RedisAddr     string
	RedisPassword string
	RedisDB       int

	// Journal settings
	JournalPromptTimeout int // Minutes to wait for journal entry before reminder
}

// Load loads configuration from environment variables
func Load() (*Config, error) {
	cfg := &Config{
		// Kafka
		// StringSliceRaw preserves the original strings.Split semantics: no
		// trimming, no dropping of empty elements, and the default returned
		// verbatim when the variable is unset or empty.
		KafkaBrokers:        env.StringSliceRaw("KAFKA_BROKERS", []string{"localhost:19092"}, ","),
		KafkaConsumerGroup:  env.String("KAFKA_CONSUMER_GROUP", "trading-journal"),
		KafkaOrdersTopic:    env.String("KAFKA_ORDERS_TOPIC", "trading.orders"),
		KafkaPositionsTopic: env.String("KAFKA_POSITIONS_TOPIC", "trading.positions"),

		// Database
		DBHost:     env.String("DB_HOST", "localhost"),
		DBPort:     env.Int("DB_PORT", 5432),
		DBUser:     env.String("DB_USER", "trader"),
		DBPassword: env.String("DB_PASSWORD", ""),
		DBName:     env.String("DB_NAME", "trading_platform"),

		// Telegram
		TelegramBotToken: env.String("TELEGRAM_JOURNAL_BOT_TOKEN", ""),
		TelegramChatID:   env.Int64("TELEGRAM_JOURNAL_CHAT_ID", 0),

		// Redis
		RedisAddr:     env.String("REDIS_ADDR", "localhost:6379"),
		RedisPassword: env.String("REDIS_PASSWORD", ""),
		RedisDB:       env.Int("REDIS_DB", 0),

		// Journal settings
		JournalPromptTimeout: env.Int("JOURNAL_PROMPT_TIMEOUT", 60),
	}

	// Validate required fields
	if cfg.TelegramBotToken == "" {
		return nil, fmt.Errorf("TELEGRAM_JOURNAL_BOT_TOKEN is required")
	}
	if cfg.TelegramChatID == 0 {
		return nil, fmt.Errorf("TELEGRAM_JOURNAL_CHAT_ID is required")
	}

	return cfg, nil
}

// DSN returns the PostgreSQL connection string
func (c *Config) DSN() string {
	return fmt.Sprintf(
		"host=%s port=%d user=%s password=%s dbname=%s sslmode=disable",
		c.DBHost, c.DBPort, c.DBUser, c.DBPassword, c.DBName,
	)
}
