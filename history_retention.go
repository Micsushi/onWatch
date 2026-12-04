package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/onllm-dev/onwatch/v2/internal/store"
)

func maintainCentralHistory(ctx context.Context, db *store.Store, retention time.Duration, logger *slog.Logger) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	var lastReceiptCleanup time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			cutoff := now.Add(-retention)
			result, err := db.CompactCentralUsageBatch(cutoff)
			if err != nil {
				logger.Warn("Hourly usage retention failed", "error", err)
			} else if result.CompactedEvents > 0 {
				logger.Info("Hourly usage retention applied", "events", result.CompactedEvents, "hourly_rows", result.HourlyRows)
			}
			if ctx.Err() != nil {
				continue
			}
			if removed, err := db.CompactCentralQuotaBatch(cutoff); err != nil {
				logger.Warn("Hourly quota retention failed", "error", err)
			} else if removed > 0 {
				logger.Info("Hourly quota retention applied", "observations", removed)
			}
			if ctx.Err() != nil || now.Sub(lastReceiptCleanup) < 24*time.Hour {
				continue
			}
			if err := db.ExpireRetiredIngestReceipts(now); err != nil {
				logger.Warn("Expired ingest receipt cleanup failed", "error", err)
				continue
			}
			lastReceiptCleanup = now
		}
	}
}
