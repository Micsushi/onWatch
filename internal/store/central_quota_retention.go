package store

import (
	"database/sql"
	"fmt"
	"strings"
	"time"
)

const quotaRetentionCursor = "central_quota_retention_next_day"

func quotaRetentionDay(timestamp string) string {
	day := strings.ReplaceAll(chartSourceHour, "%dT%H:00:00Z", "%dT00:00:00Z")
	return strings.ReplaceAll(day, "TIME", timestamp)
}

func (s *Store) ensureQuotaRetentionQueue() error {
	if _, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS quota_retention_dirty_days (
		day TEXT PRIMARY KEY
	) WITHOUT ROWID`); err != nil {
		return err
	}
	day := quotaRetentionDay("NEW.captured_at")
	for _, table := range []string{"central_quota_snapshots", "subscription_meter_observations"} {
		if _, err := s.db.Exec(`CREATE TRIGGER IF NOT EXISTS queue_quota_retention_` + table + `
			AFTER INSERT ON ` + table + ` BEGIN
				INSERT OR IGNORE INTO quota_retention_dirty_days(day)
				SELECT ` + day + ` WHERE ` + day + ` < COALESCE(
					(SELECT value FROM settings WHERE key = '` + quotaRetentionCursor + `'),
					''
				);
			END`); err != nil {
			return err
		}
	}
	return nil
}

type quotaRetentionSource struct {
	snapshots, metrics string
	table              string
	children           []string
	central            bool
}

var quotaRetentionSources = []quotaRetentionSource{
	{
		table: "central_quota_snapshots", children: []string{"central_quota_values"}, central: true,
		snapshots: `SELECT s.id, s.captured_at, json_array(s.provider, s.external_account_id) AS series,
			json_array(s.account_label, (SELECT CASE WHEN json_valid(r.payload_json) THEN json_extract(r.payload_json,'$.plan') END
				FROM ingest_receipts r WHERE r.target_table='central_quota_snapshots'
				AND r.target_record_id=CAST(s.id AS TEXT) AND r.status='accepted' LIMIT 1)) AS plan
			FROM central_quota_snapshots s WHERE s.captured_at COLLATE ONWATCH_RFC3339 < ?`,
		metrics: `SELECT v.snapshot_id, v.metric_name, v.value, v.resets_at,
			json_array(v.limit_value, v.unit, v.status, json_extract(metric.value,'$.group'), json_extract(metric.value,'$.window'))
			FROM central_quota_values v JOIN snapshots s ON s.id=v.snapshot_id
			LEFT JOIN ingest_receipts r ON r.target_table='central_quota_snapshots' AND r.target_record_id=CAST(s.id AS TEXT)
				AND r.status='accepted' AND s.series LIKE '["antigravity",%'
			LEFT JOIN json_each(CASE WHEN json_valid(r.payload_json) THEN r.payload_json ELSE '{}' END,'$.metrics') metric
				ON json_extract(metric.value,'$.name')=v.metric_name`,
	},
	{
		table: "anthropic_snapshots", children: []string{"anthropic_quota_values"},
		snapshots: `SELECT id, captured_at, '' AS series, '' AS plan FROM anthropic_snapshots
			WHERE captured_at COLLATE ONWATCH_RFC3339 < ?
			AND (SELECT COUNT(DISTINCT external_account_id) FROM central_quota_snapshots WHERE provider='anthropic') <= 1`,
		metrics: `SELECT v.snapshot_id, v.quota_name, v.utilization, v.resets_at, ''
			FROM anthropic_quota_values v JOIN snapshots s ON s.id=v.snapshot_id`,
	},
	{
		table: "codex_snapshots", children: []string{"codex_quota_values"},
		snapshots: `SELECT id, captured_at, CAST(account_id AS TEXT) AS series, COALESCE(plan_type,'') AS plan
			FROM codex_snapshots WHERE captured_at COLLATE ONWATCH_RFC3339 < ?`,
		metrics: `SELECT v.snapshot_id, v.quota_name, v.utilization, v.resets_at, COALESCE(v.status,'')
			FROM codex_quota_values v JOIN snapshots s ON s.id=v.snapshot_id`,
	},
	{
		table: "antigravity_snapshots", children: []string{"antigravity_model_values", "antigravity_quota_summary_buckets"},
		// The collector mirror has no account key. Its per-account history is selected
		// from central_quota_snapshots, and ambiguous mirror rows are left intact.
		snapshots: `SELECT id, captured_at, trim(email) AS series, COALESCE(plan_name,'') AS plan
			FROM antigravity_snapshots WHERE captured_at COLLATE ONWATCH_RFC3339 < ? AND trim(email)<>''`,
		metrics: `SELECT v.snapshot_id, json_array('model',v.model_id), 100-v.remaining_percent, v.reset_time,
				COALESCE(v.label,'')
			FROM antigravity_model_values v JOIN snapshots s ON s.id=v.snapshot_id
			UNION ALL
			SELECT v.snapshot_id, json_array(v.group_key,v.window_kind,v.bucket_id), 100-v.remaining_percent, v.reset_time,
				json_array(v.group_display_name,v.bucket_display_name)
			FROM antigravity_quota_summary_buckets v JOIN snapshots s ON s.id=v.snapshot_id`,
	},
	{
		table: "subscription_meter_observations",
		snapshots: `SELECT id, captured_at, json_array(provider,account_name,quota) AS series, plan
			FROM subscription_meter_observations WHERE captured_at COLLATE ONWATCH_RFC3339 < ?`,
		metrics: `SELECT v.id, v.quota, v.utilization, v.resets_at, ''
			FROM subscription_meter_observations v JOIN snapshots s ON s.id=v.id`,
	},
}

// CompactOldQuotaObservations retains complete observations in the original
// tables, so historical readers use the same values and account identities.
func (s *Store) CompactOldQuotaObservations(cutoff time.Time) (int64, error) {
	tx, err := s.beginHistoryWrite()
	if err != nil {
		return 0, fmt.Errorf("begin quota retention: %w", err)
	}
	defer tx.Rollback()
	return compactQuotaObservations(tx, time.Time{}, cutoff, false)
}

// CompactCentralQuotaBatch advances historical retention one UTC day at a time.
func (s *Store) CompactCentralQuotaBatch(cutoff time.Time) (int64, error) {
	end := cutoff.UTC().Truncate(24 * time.Hour)
	tx, err := s.beginHistoryWrite()
	if err != nil {
		return 0, fmt.Errorf("begin quota retention batch: %w", err)
	}
	defer tx.Rollback()
	var dirty sql.NullString
	if err := tx.QueryRow(`SELECT MIN(day) FROM quota_retention_dirty_days WHERE day < ?`,
		end.Format(time.RFC3339Nano)).Scan(&dirty); err != nil {
		return 0, err
	}
	if dirty.Valid {
		day, err := time.Parse(time.RFC3339Nano, dirty.String)
		if err != nil {
			return 0, fmt.Errorf("parse quota retention revisit day: %w", err)
		}
		return compactQuotaObservations(tx, day, day.AddDate(0, 0, 1), false)
	}
	var next sql.NullString
	if err := tx.QueryRow(`SELECT (SELECT value FROM settings WHERE key = ?)`, quotaRetentionCursor).Scan(&next); err != nil {
		return 0, err
	}
	if !next.Valid || next.String == "" {
		scans := make([]string, 0, len(quotaRetentionSources))
		for _, source := range quotaRetentionSources {
			scans = append(scans, "SELECT MIN("+quotaRetentionDay("captured_at")+") AS day FROM "+source.table)
		}
		query := "SELECT MIN(day) FROM (" + strings.Join(scans, " UNION ALL ") + ")"
		if err := tx.QueryRow(query).Scan(&next); err != nil || !next.Valid {
			return 0, err
		}
	}
	start, err := time.Parse(time.RFC3339Nano, next.String)
	if err != nil {
		return 0, fmt.Errorf("parse quota retention progress: %w", err)
	}
	start = start.UTC().Truncate(24 * time.Hour)
	if !start.Before(end) {
		return 0, nil
	}
	return compactQuotaObservations(tx, start, start.AddDate(0, 0, 1), true)
}

func compactQuotaObservations(tx *sql.Tx, start, cutoff time.Time, advanceCursor bool) (int64, error) {
	if cutoff.IsZero() {
		return 0, fmt.Errorf("quota retention requires a cutoff")
	}
	hour := cutoff.UTC().Truncate(time.Hour).Format(time.RFC3339Nano)
	if _, err := tx.Exec(`CREATE TEMP TABLE quota_retention_discard_ids (id INTEGER PRIMARY KEY)`); err != nil {
		return 0, fmt.Errorf("initialize quota retention: %w", err)
	}
	var removed int64
	for _, source := range quotaRetentionSources {
		count, err := compactQuotaSource(tx, source, start.UTC().Format(time.RFC3339Nano), hour)
		if err != nil {
			return 0, fmt.Errorf("retain hourly %s: %w", source.table, err)
		}
		removed += count
	}
	if _, err := tx.Exec(`DROP TABLE quota_retention_discard_ids`); err != nil {
		return 0, fmt.Errorf("finish quota retention: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM quota_retention_dirty_days WHERE day >= ? AND day < ?`,
		start.UTC().Format(time.RFC3339Nano), cutoff.UTC().Truncate(24*time.Hour).Format(time.RFC3339Nano)); err != nil {
		return 0, fmt.Errorf("clear completed quota retention days: %w", err)
	}
	if advanceCursor {
		if _, err := tx.Exec(`INSERT INTO settings(key, value) VALUES(?, ?)
			ON CONFLICT(key) DO UPDATE SET value=excluded.value WHERE settings.value < excluded.value`,
			quotaRetentionCursor, hour); err != nil {
			return 0, fmt.Errorf("advance quota retention progress: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit quota retention: %w", err)
	}
	return removed, nil
}

func compactQuotaSource(tx *sql.Tx, source quotaRetentionSource, start, cutoff string) (int64, error) {
	// Retain imported identities and their children so a repeated portable
	// import can still resolve references to the same local IDs.
	imported := ` OR EXISTS (SELECT 1 FROM data_transfer_records d
		WHERE d.table_name='` + source.table + `' AND d.local_record_id=CAST(s.id AS TEXT))`
	for _, child := range source.children {
		imported += ` OR EXISTS (SELECT 1 FROM ` + child + ` child
			CROSS JOIN data_transfer_records d ON d.table_name='` + child + `' AND d.local_record_id=CAST(child.id AS TEXT)
			WHERE child.snapshot_id=s.id)`
	}
	query := `WITH candidates AS MATERIALIZED (` + source.snapshots + ` AND captured_at COLLATE ONWATCH_RFC3339 >= ?),
	snapshots AS MATERIALIZED (
		SELECT *, strftime('%Y-%m-%dT%H:00Z', substr(captured_at,1,19) ||
			CASE WHEN substr(captured_at,-1)='Z' THEN 'Z' ELSE substr(captured_at,-6) END) AS hour
		FROM candidates
	),
	snapshot_ranks AS (
		SELECT id, LAG(id) OVER timeline AS prior, plan, LAG(plan) OVER timeline AS prior_plan,
			ROW_NUMBER() OVER (PARTITION BY series,hour ORDER BY captured_at COLLATE ONWATCH_RFC3339 DESC,id DESC) AS rank,
			ROW_NUMBER() OVER timeline AS first
		FROM snapshots WHERE hour IS NOT NULL
		WINDOW timeline AS (PARTITION BY series ORDER BY captured_at COLLATE ONWATCH_RFC3339,id)
	),
	metric_source(snapshot_id, metric, used, resets_at, state) AS (` + source.metrics + `),
	metric_ranks AS (
		SELECT s.id, m.used, NULLIF(m.resets_at,'') AS resets_at, m.state, s.captured_at,
			LAG(s.id) OVER timeline AS prior, LAG(m.used) OVER timeline AS prior_used,
			LAG(NULLIF(m.resets_at,'')) OVER timeline AS prior_reset,
			LAG(m.state) OVER timeline AS prior_state, LAG(s.captured_at) OVER timeline AS prior_at,
			ROW_NUMBER() OVER (PARTITION BY s.series,m.metric,s.hour
				ORDER BY s.captured_at COLLATE ONWATCH_RFC3339 DESC,s.id DESC) AS rank,
			ROW_NUMBER() OVER timeline AS first
		FROM metric_source m JOIN snapshots s ON s.id=m.snapshot_id WHERE s.hour IS NOT NULL
		WINDOW timeline AS (PARTITION BY s.series,m.metric ORDER BY s.captured_at COLLATE ONWATCH_RFC3339,s.id)
	),
	changes AS MATERIALIZED (
		SELECT id, prior FROM snapshot_ranks WHERE prior IS NOT NULL AND plan IS NOT prior_plan
		UNION ALL
		SELECT id, prior FROM metric_ranks WHERE prior IS NOT NULL AND (
			used < prior_used OR state IS NOT prior_state
			OR (resets_at IS NULL) <> (prior_reset IS NULL)
			OR ABS(unixepoch(resets_at)-unixepoch(prior_reset)) > 60
			OR (prior_at COLLATE ONWATCH_RFC3339 < prior_reset AND captured_at COLLATE ONWATCH_RFC3339 >= prior_reset)
		)
	),
	keep(id) AS (
		SELECT id FROM snapshot_ranks WHERE rank=1 OR first=1
		UNION SELECT id FROM metric_ranks WHERE rank=1 OR first=1
		UNION SELECT id FROM changes
		UNION SELECT prior FROM changes
	)
	INSERT INTO quota_retention_discard_ids
		SELECT s.id FROM snapshots s
		WHERE s.hour IS NOT NULL AND NOT (s.id IN (SELECT id FROM keep)` + imported + `)`
	result, err := tx.Exec(query, cutoff, start)
	if err != nil {
		return 0, err
	}
	count, err := result.RowsAffected()
	if err != nil || count == 0 {
		return count, err
	}
	var statements []string
	if source.central {
		// Keep compact receipt digests for idempotent collector retries. Drop
		// provenance only for observations that no longer have a stored point.
		statements = append(statements,
			`DELETE FROM observation_provenance WHERE target_table='central_quota_snapshots'
				AND target_record_id IN (SELECT CAST(id AS TEXT) FROM quota_retention_discard_ids)`,
			`UPDATE ingest_receipts SET payload_json='{}', target_table='retired_quota_snapshot', target_record_id=''
				WHERE target_table='central_quota_snapshots'
				AND target_record_id IN (SELECT CAST(id AS TEXT) FROM quota_retention_discard_ids)`,
		)
	}
	for _, child := range source.children {
		statements = append(statements, `DELETE FROM `+child+` WHERE snapshot_id IN (SELECT id FROM quota_retention_discard_ids)`)
	}
	statements = append(statements,
		`DELETE FROM `+source.table+` WHERE id IN (SELECT id FROM quota_retention_discard_ids)`,
		`DELETE FROM quota_retention_discard_ids`,
	)
	for _, statement := range statements {
		if _, err := tx.Exec(statement); err != nil {
			return 0, err
		}
	}
	return count, nil
}
