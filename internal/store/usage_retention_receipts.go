package store

import (
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	sqlite "modernc.org/sqlite"
)

const (
	compactedUsageReceiptTarget = "api_integration_usage_compacted_fingerprints"
	compactedUsagePayloadPrefix = `"usage-rollup-v1:`
)

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("onwatch_compact_usage_receipt", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		payload, ok := args[0].(string)
		if !ok {
			return nil, fmt.Errorf("usage receipt payload is not text")
		}
		if strings.HasPrefix(payload, compactedUsagePayloadPrefix) {
			return payload, nil
		}
		return compactedUsagePayload(payload)
	})
}

// Match the original usage facts. Collector metadata can change after rollup
// without changing the finalized hourly totals.
func compactedUsagePayload(payload string) (string, error) {
	var fields map[string]any
	if err := json.Unmarshal([]byte(payload), &fields); err != nil || fields == nil {
		return "", fmt.Errorf("invalid usage receipt payload")
	}
	delete(fields, "metadata")
	canonical, err := json.Marshal(fields)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(canonical)
	return compactedUsagePayloadPrefix + hex.EncodeToString(digest[:]) + `"`, nil
}

// The caller has inserted the fingerprints and can still read the detailed
// events. The cutoff must match the subsequent deletion in the same transaction.
func compactCentralUsageReceipts(tx *sql.Tx, cutoff string) error {
	if _, err := tx.Exec(`
		UPDATE ingest_receipts
		SET target_table = ?,
		    target_record_id = (SELECT fingerprint FROM api_integration_usage_events
		        WHERE id = CAST(ingest_receipts.target_record_id AS INTEGER)),
		    payload_json = onwatch_compact_usage_receipt(payload_json)
		WHERE target_table = 'api_integration_usage_events' AND event_kind = 'usage_event'
		  AND target_record_id IN (
		    SELECT CAST(id AS TEXT) FROM api_integration_usage_events
		    WHERE captured_at COLLATE ONWATCH_RFC3339 < ?
		  )
	`, compactedUsageReceiptTarget, cutoff); err != nil {
		return fmt.Errorf("retarget compacted usage receipts: %w", err)
	}

	if _, err := tx.Exec(`
		UPDATE ingest_receipts
		SET payload_json = onwatch_compact_usage_receipt(payload_json)
		WHERE target_table = ? AND event_kind = 'usage_event'
		  AND substr(payload_json, 1, ?) != ?
	`, compactedUsageReceiptTarget, len(compactedUsagePayloadPrefix), compactedUsagePayloadPrefix); err != nil {
		return fmt.Errorf("shrink compacted usage receipts: %w", err)
	}

	if _, err := tx.Exec(`
		DELETE FROM observation_provenance
		WHERE target_table = ?
		   OR (target_table = 'api_integration_usage_events' AND target_record_id IN (
			SELECT CAST(id AS TEXT) FROM api_integration_usage_events
			WHERE captured_at COLLATE ONWATCH_RFC3339 < ?
		   ))
	`, compactedUsageReceiptTarget, cutoff); err != nil {
		return fmt.Errorf("remove compacted usage provenance: %w", err)
	}
	return nil
}

// A fingerprint from a stable event key may match even when token values
// change. An existing receipt lets us reject that replay across devices too.
func matchesCompactedUsageReceipt(tx *sql.Tx, fingerprint, payload string) (bool, error) {
	projected, err := compactedUsagePayload(payload)
	if err != nil {
		return false, err
	}
	var matches bool
	err = tx.QueryRow(`
		SELECT COUNT(*) = 0 OR COALESCE(MAX(onwatch_compact_usage_receipt(payload_json) = ?), 0)
		FROM ingest_receipts
		WHERE target_table = ? AND target_record_id = ? AND status IN ('accepted', 'enriched')
	`, projected, compactedUsageReceiptTarget, fingerprint).Scan(&matches)
	return matches, err
}
