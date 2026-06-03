package main

import (
	"log"
	"os"

	"github.com/trogers1052/trading-go-commons/httpserver"

	// Import the metrics package so that all promauto-registered collectors
	// are available on the default registry when the metrics server serves /metrics.
	_ "github.com/trogers1052/trading-journal/internal/metrics"
)

func startMetricsServer() {
	port := os.Getenv("METRICS_PORT")
	if port == "" {
		port = "9096"
	}
	srv := httpserver.NewMetricsServer(":" + port)
	errCh := srv.Start()
	go func() {
		if err := <-errCh; err != nil {
			log.Printf("Metrics server error: %v", err)
		}
	}()
	log.Printf("Metrics server listening on :%s/metrics", port)
}
