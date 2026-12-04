package store

import (
	"database/sql"
	"fmt"
	"time"

	"github.com/onllm-dev/onwatch/v2/internal/ingest"
)

// Reserve SQLite's writer before reading the WAL snapshot of a mutable batch.
func (s *Store) beginHistoryWrite() (*sql.Tx, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE devices SET last_accepted_event_at = last_accepted_event_at WHERE 0`); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return tx, nil
}

// CompactCentralUsageBatch processes at most one UTC day of the backlog per pass.
func (s *Store) CompactCentralUsageBatch(cutoff time.Time) (APIIntegrationCompactionResult, error) {
	var first sql.NullString
	if err := s.db.QueryRow(`
		SELECT (
			SELECT captured_at FROM api_integration_usage_events
			WHERE captured_at COLLATE ONWATCH_RFC3339 < ?
			ORDER BY captured_at COLLATE ONWATCH_RFC3339 LIMIT 1
		)
	`, cutoff.UTC().Truncate(time.Hour).Format(time.RFC3339Nano)).Scan(&first); err != nil || !first.Valid {
		return APIIntegrationCompactionResult{}, err
	}
	start, err := time.Parse(time.RFC3339Nano, first.String)
	if err != nil {
		return APIIntegrationCompactionResult{}, fmt.Errorf("parse oldest usage event: %w", err)
	}
	nextDay := start.UTC().Truncate(24*time.Hour).AddDate(0, 0, 1)
	if nextDay.Before(cutoff) {
		cutoff = nextDay
	}
	return s.CompactAPIIntegrationUsageEvents(cutoff)
}

// ExpireRetiredIngestReceipts discards live replay receipts after the ingest age
// limit. Usage fingerprints remain available for unbounded portable imports.
func (s *Store) ExpireRetiredIngestReceipts(now time.Time) error {
	// Receipts can be accepted slightly before the observation timestamp.
	cutoff := now.UTC().Add(-ingest.MaxLiveObservationAge - ingest.MaxFutureClockSkew)
	_, err := s.db.Exec(`
		DELETE FROM ingest_receipts
		WHERE target_table IN ('api_integration_usage_compacted_fingerprints', 'retired_quota_snapshot')
			AND accepted_at COLLATE ONWATCH_RFC3339 < ?
	`, cutoff.Format(time.RFC3339Nano))
	return err
}
