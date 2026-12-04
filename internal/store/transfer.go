package store

import (
	"archive/zip"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"

	apiintegrations "github.com/onllm-dev/onwatch/v2/internal/api_integrations"
	"github.com/onllm-dev/onwatch/v2/internal/ingest"
)

const TransferFormatVersion = 3

const (
	maxTransferArchiveSize  int64 = 1 << 30
	maxTransferDatabaseSize int64 = 4 << 30
)

type ExportOptions struct {
	AppVersion string
}

type TransferManifest struct {
	FormatVersion  int            `json:"format_version"`
	AppVersion     string         `json:"app_version"`
	ExportedAt     time.Time      `json:"exported_at"`
	InstallationID string         `json:"installation_id"`
	Counts         map[string]int `json:"counts"`
	DatabaseSHA256 string         `json:"database_sha256"`
}

type ImportTableSummary struct {
	Inserted int `json:"inserted"`
	Updated  int `json:"updated"`
	Skipped  int `json:"skipped"`
}

type ImportSummary struct {
	Tables             map[string]ImportTableSummary `json:"tables"`
	Total              ImportTableSummary            `json:"total"`
	Origins            []string                      `json:"origins"`
	EarliestObservedAt *time.Time                    `json:"earliest_observed_at,omitempty"`
	LatestObservedAt   *time.Time                    `json:"latest_observed_at,omitempty"`
}

type transferTable struct {
	name          string
	id            string
	columns       []string
	parentTable   string
	parentColumn  string
	accountColumn string
	textID        bool
	mutable       bool
}

var transferTables = []transferTable{
	{name: "subscription_meter_observations", id: "id", columns: []string{"provider", "account_name", "plan", "quota", "captured_at", "resets_at", "utilization"}},
	{
		name: "quota_snapshots",
		id:   "id",
		columns: []string{
			"provider", "captured_at", "sub_limit", "sub_requests", "sub_renews_at",
			"search_limit", "search_requests", "search_renews_at",
			"tool_limit", "tool_requests", "tool_renews_at",
		},
	},
	{name: "reset_cycles", id: "id", columns: []string{"provider", "quota_type", "cycle_start", "cycle_end", "renews_at", "peak_requests", "total_delta"}, mutable: true},
	{name: "sessions", id: "id", columns: []string{"provider", "started_at", "ended_at", "poll_interval", "max_sub_requests", "max_search_requests", "max_tool_requests", "start_sub_requests", "start_search_requests", "start_tool_requests", "snapshot_count"}, textID: true, mutable: true},
	{name: "zai_snapshots", id: "id", columns: []string{"provider", "captured_at", "time_limit", "time_unit", "time_number", "time_usage", "time_current_value", "time_remaining", "time_percentage", "time_usage_details", "tokens_limit", "tokens_unit", "tokens_number", "tokens_usage", "tokens_current_value", "tokens_remaining", "tokens_percentage", "tokens_next_reset"}},
	{name: "zai_hourly_usage", id: "id", columns: []string{"provider", "hour", "model_calls", "tokens_used", "network_searches", "web_reads", "zreads", "fetched_at"}},
	{name: "zai_reset_cycles", id: "id", columns: []string{"quota_type", "cycle_start", "cycle_end", "next_reset", "peak_value", "total_delta"}, mutable: true},
	{name: "anthropic_snapshots", id: "id", columns: []string{"captured_at", "raw_json", "quota_count"}},
	{name: "anthropic_quota_values", id: "id", columns: []string{"snapshot_id", "quota_name", "utilization", "resets_at"}, parentTable: "anthropic_snapshots", parentColumn: "snapshot_id"},
	{name: "anthropic_reset_cycles", id: "id", columns: []string{"quota_name", "cycle_start", "cycle_end", "resets_at", "peak_utilization", "total_delta"}, mutable: true},
	{name: "copilot_snapshots", id: "id", columns: []string{"captured_at", "copilot_plan", "reset_date", "raw_json", "quota_count"}},
	{name: "copilot_quota_values", id: "id", columns: []string{"snapshot_id", "quota_name", "entitlement", "remaining", "percent_remaining", "unlimited", "overage_count"}, parentTable: "copilot_snapshots", parentColumn: "snapshot_id"},
	{name: "copilot_reset_cycles", id: "id", columns: []string{"quota_name", "cycle_start", "cycle_end", "reset_date", "peak_used", "total_delta"}, mutable: true},
	{name: "codex_snapshots", id: "id", columns: []string{"captured_at", "account_id", "plan_type", "credits_balance", "raw_json", "quota_count"}, accountColumn: "account_id"},
	{name: "codex_quota_values", id: "id", columns: []string{"snapshot_id", "quota_name", "utilization", "resets_at", "status"}, parentTable: "codex_snapshots", parentColumn: "snapshot_id"},
	{name: "codex_reset_cycles", id: "id", columns: []string{"account_id", "quota_name", "cycle_start", "cycle_end", "resets_at", "peak_utilization", "total_delta"}, accountColumn: "account_id", mutable: true},
	{name: "antigravity_snapshots", id: "id", columns: []string{"captured_at", "email", "plan_name", "prompt_credits", "monthly_credits", "raw_json", "model_count"}},
	{name: "antigravity_model_values", id: "id", columns: []string{"snapshot_id", "model_id", "label", "remaining_fraction", "remaining_percent", "is_exhausted", "reset_time"}, parentTable: "antigravity_snapshots", parentColumn: "snapshot_id"},
	{name: "antigravity_quota_summary_buckets", id: "id", columns: []string{"snapshot_id", "group_key", "group_display_name", "group_description", "bucket_id", "bucket_display_name", "bucket_description", "window_kind", "remaining_fraction", "remaining_percent", "reset_time"}, parentTable: "antigravity_snapshots", parentColumn: "snapshot_id"},
	{name: "antigravity_reset_cycles", id: "id", columns: []string{"model_id", "cycle_start", "cycle_end", "reset_time", "peak_usage", "total_delta"}, mutable: true},
	{name: "minimax_snapshots", id: "id", columns: []string{"captured_at", "raw_json", "model_count", "account_id"}, accountColumn: "account_id"},
	{name: "minimax_model_values", id: "id", columns: []string{"snapshot_id", "model_name", "total", "remain", "used", "used_percent", "reset_at", "window_start", "window_end", "weekly_total", "weekly_remain", "weekly_used", "weekly_used_percent", "weekly_reset_at", "weekly_window_start", "weekly_window_end"}, parentTable: "minimax_snapshots", parentColumn: "snapshot_id"},
	{name: "minimax_reset_cycles", id: "id", columns: []string{"model_name", "cycle_start", "cycle_end", "reset_at", "peak_used", "total_delta", "account_id"}, accountColumn: "account_id", mutable: true},
	{name: "gemini_snapshots", id: "id", columns: []string{"captured_at", "tier", "project_id", "raw_json", "quota_count"}},
	{name: "gemini_quota_values", id: "id", columns: []string{"snapshot_id", "model_id", "remaining_fraction", "usage_percent", "reset_time"}, parentTable: "gemini_snapshots", parentColumn: "snapshot_id"},
	{name: "gemini_reset_cycles", id: "id", columns: []string{"model_id", "cycle_start", "cycle_end", "reset_time", "peak_usage", "total_delta"}, mutable: true},
	{name: "openrouter_snapshots", id: "id", columns: []string{"captured_at", "label", "usage", "usage_daily", "usage_weekly", "usage_monthly", "credit_limit", "limit_remaining", "is_free_tier", "rate_limit_requests", "rate_limit_interval"}},
	{name: "openrouter_reset_cycles", id: "id", columns: []string{"quota_type", "cycle_start", "cycle_end", "peak_usage", "total_delta"}, mutable: true},
	{name: "cursor_snapshots", id: "id", columns: []string{"captured_at", "raw_json", "account_type", "plan_name", "quota_count"}},
	{name: "cursor_quota_values", id: "id", columns: []string{"snapshot_id", "quota_name", "used", "limit_value", "utilization", "format", "resets_at"}, parentTable: "cursor_snapshots", parentColumn: "snapshot_id"},
	{name: "cursor_reset_cycles", id: "id", columns: []string{"quota_name", "cycle_start", "cycle_end", "resets_at", "peak_utilization", "total_delta"}, mutable: true},
	{name: "api_integration_usage_events", id: "id", columns: []string{"captured_at", "integration_name", "provider", "account_name", "model", "request_id", "prompt_tokens", "completion_tokens", "total_tokens", "cost_usd", "latency_ms", "metadata_json", "source_path", "fingerprint", "created_at"}},
	{name: "api_integration_usage_hourly", id: "id", columns: []string{"origin_scope", "hour_start", "integration_name", "provider", "account_name", "model", "reasoning_effort", "mode", "speed_mode", "request_count", "prompt_tokens", "completion_tokens", "total_tokens", "input_tokens", "cached_input_tokens", "cache_creation_input_tokens", "output_tokens", "reasoning_output_tokens", "total_cost_usd", "first_captured_at", "last_captured_at", "priced_requests", "unpriced_tokens", "cache_creation_1h_input_tokens", "source_device", "subscription_plan", "speed_source", "detail_kind"}},
	{name: "central_quota_snapshots", id: "id", columns: []string{"provider", "external_account_id", "account_label", "captured_at", "created_at"}},
	{name: "central_quota_values", id: "id", columns: []string{"snapshot_id", "metric_name", "value", "limit_value", "unit", "resets_at", "status"}, parentTable: "central_quota_snapshots", parentColumn: "snapshot_id"},
}

var transferSettingKeys = []string{
	"timezone",
	"hidden_insights",
	"fork_preferences",
	"provider_visibility",
	"api_integrations_visibility",
	"menubar",
	"notifications",
	"provider_settings",
}

var safeProviderSettingFields = map[string]bool{
	"display_mode": true,
	"pace_mode":    true,
	"source":       true,
	"cc_detection": true,
	"region":       true,
}

type transferOrigin struct {
	OriginID       string
	OriginRecordID string
}

type transferUsageOverlap struct {
	compactedOrigins    map[transferOrigin]struct{}
	retainedHourlyRows  map[transferOrigin]struct{}
	legacyRetainedHours map[string]struct{}
	importedHourlyRows  map[transferOrigin]transferHourlyRow
}

type transferHourlyRow struct {
	localID   string
	hourStart string
}

// TransferInstallationID returns the stable random ID used to distinguish
// records produced by this installation from records produced elsewhere.
func (s *Store) TransferInstallationID() (string, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return "", fmt.Errorf("store.TransferInstallationID: begin: %w", err)
	}
	defer tx.Rollback()

	var id string
	err = tx.QueryRow(`SELECT value FROM data_transfer_state WHERE key = 'installation_id'`).Scan(&id)
	if err == nil {
		return id, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("store.TransferInstallationID: read: %w", err)
	}

	randomID := make([]byte, 16)
	if _, err := rand.Read(randomID); err != nil {
		return "", fmt.Errorf("store.TransferInstallationID: random ID: %w", err)
	}
	id = hex.EncodeToString(randomID)
	if _, err := tx.Exec(`INSERT OR IGNORE INTO data_transfer_state (key, value) VALUES ('installation_id', ?)`, id); err != nil {
		return "", fmt.Errorf("store.TransferInstallationID: save: %w", err)
	}
	if err := tx.QueryRow(`SELECT value FROM data_transfer_state WHERE key = 'installation_id'`).Scan(&id); err != nil {
		return "", fmt.Errorf("store.TransferInstallationID: reread: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("store.TransferInstallationID: commit: %w", err)
	}
	return id, nil
}

func recordImportedOrigin(tx *sql.Tx, table, localID string, origin transferOrigin) error {
	_, err := tx.Exec(`
		INSERT INTO data_transfer_records (table_name, local_record_id, origin_id, origin_record_id)
		VALUES (?, ?, ?, ?)
	`, table, localID, origin.OriginID, origin.OriginRecordID)
	if err != nil {
		return fmt.Errorf("store.recordImportedOrigin: %w", err)
	}
	return nil
}

func findImportedLocalID(tx *sql.Tx, table string, origin transferOrigin, localInstallationID string) (string, bool, error) {
	var localID string
	err := tx.QueryRow(`
		SELECT local_record_id
		FROM data_transfer_records
		WHERE table_name = ? AND origin_id = ? AND origin_record_id = ?
	`, table, origin.OriginID, origin.OriginRecordID).Scan(&localID)
	if errors.Is(err, sql.ErrNoRows) {
		if origin.OriginID != localInstallationID {
			return "", false, nil
		}
		query := fmt.Sprintf(`SELECT CAST(id AS TEXT) FROM %s WHERE id = ?`, table)
		err = tx.QueryRow(query, origin.OriginRecordID).Scan(&localID)
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, nil
		}
		if err != nil {
			return "", false, fmt.Errorf("store.findImportedLocalID: find local origin: %w", err)
		}
		return localID, true, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("store.findImportedLocalID: %w", err)
	}
	return localID, true, nil
}

// ExportData writes a versioned, secret-safe transfer archive.
func (s *Store) ExportData(w io.Writer, opts ExportOptions) (TransferManifest, error) {
	installationID, err := s.TransferInstallationID()
	if err != nil {
		return TransferManifest{}, err
	}
	_, err = s.prepareTransferProvenance(installationID)
	if err != nil {
		return TransferManifest{}, err
	}

	sourceTx, err := s.db.Begin()
	if err != nil {
		return TransferManifest{}, err
	}
	defer sourceTx.Rollback()
	var importedCount int
	if err := sourceTx.QueryRow("SELECT COUNT(*) FROM data_transfer_records").Scan(&importedCount); err != nil {
		return TransferManifest{}, err
	}
	hasImportedProvenance := importedCount > 0
	formatVersion := 2
	var extendedUsage bool
	if err := sourceTx.QueryRow(`SELECT
		EXISTS(SELECT 1 FROM api_integration_usage_compacted_fingerprints) OR
		EXISTS(SELECT 1 FROM api_integration_usage_hourly h
			WHERE priced_requests <> 0 OR unpriced_tokens <> 0 OR cache_creation_1h_input_tokens IS NOT NULL
			   OR source_device <> '' OR subscription_plan <> '' OR speed_source <> '' OR detail_kind <> ''
			   OR (origin_scope <> 'local' AND origin_scope <> COALESCE((
				SELECT origin_id FROM data_transfer_records
				WHERE table_name='api_integration_usage_hourly' AND local_record_id=CAST(h.id AS TEXT)
				ORDER BY origin_id, origin_record_id LIMIT 1
			   ), ?)))`, installationID).Scan(&extendedUsage); err != nil {
		return TransferManifest{}, fmt.Errorf("store.ExportData: determine transfer format: %w", err)
	}
	if extendedUsage {
		formatVersion = TransferFormatVersion
	}

	temp, err := os.CreateTemp("", "onwatch-transfer-*.sqlite")
	if err != nil {
		return TransferManifest{}, fmt.Errorf("store.ExportData: create temporary database: %w", err)
	}
	tempPath := temp.Name()
	if err := temp.Close(); err != nil {
		_ = os.Remove(tempPath)
		return TransferManifest{}, fmt.Errorf("store.ExportData: close temporary database: %w", err)
	}
	defer os.Remove(tempPath)

	transferDB, err := sql.Open("sqlite", tempPath)
	if err != nil {
		return TransferManifest{}, fmt.Errorf("store.ExportData: open temporary database: %w", err)
	}
	transferDB.SetMaxOpenConns(1)
	if _, err := transferDB.Exec(`PRAGMA journal_mode=DELETE; PRAGMA synchronous=FULL;`); err != nil {
		transferDB.Close()
		return TransferManifest{}, fmt.Errorf("store.ExportData: configure temporary database: %w", err)
	}
	if err := createTransferDatabase(transferDB); err != nil {
		transferDB.Close()
		return TransferManifest{}, err
	}
	exportTx, err := transferDB.Begin()
	if err != nil {
		transferDB.Close()
		return TransferManifest{}, fmt.Errorf("store.ExportData: begin transfer transaction: %w", err)
	}

	counts := make(map[string]int)
	if err := s.exportTransferAccounts(sourceTx, exportTx, installationID, hasImportedProvenance, counts); err != nil {
		exportTx.Rollback()
		transferDB.Close()
		return TransferManifest{}, err
	}
	for _, table := range transferTables {
		if formatVersion < 3 && table.name == "api_integration_usage_hourly" {
			legacyColumns := make([]string, 0, len(table.columns))
			for _, column := range table.columns {
				if !isAddedHourlyTransferColumn(column) {
					legacyColumns = append(legacyColumns, column)
				}
			}
			table.columns = legacyColumns
		}
		if err := s.exportTransferTable(sourceTx, exportTx, table, installationID, hasImportedProvenance, counts); err != nil {
			exportTx.Rollback()
			transferDB.Close()
			return TransferManifest{}, err
		}
	}
	if err := s.exportTransferSettings(sourceTx, exportTx, counts); err != nil {
		exportTx.Rollback()
		transferDB.Close()
		return TransferManifest{}, err
	}
	if err := s.exportCentralTransferMetadata(sourceTx, exportTx, installationID, counts); err != nil {
		exportTx.Rollback()
		transferDB.Close()
		return TransferManifest{}, err
	}
	if formatVersion >= 3 {
		if err := exportCompactedUsageFingerprints(sourceTx, exportTx, installationID, counts); err != nil {
			exportTx.Rollback()
			transferDB.Close()
			return TransferManifest{}, err
		}
	}
	if err := exportTx.Commit(); err != nil {
		transferDB.Close()
		return TransferManifest{}, fmt.Errorf("store.ExportData: commit transfer transaction: %w", err)
	}
	if err := transferDB.Close(); err != nil {
		return TransferManifest{}, fmt.Errorf("store.ExportData: close temporary database: %w", err)
	}

	databaseHash, err := hashFile(tempPath)
	if err != nil {
		return TransferManifest{}, err
	}
	manifest := TransferManifest{
		FormatVersion:  formatVersion,
		AppVersion:     opts.AppVersion,
		ExportedAt:     time.Now().UTC(),
		InstallationID: installationID,
		Counts:         counts,
		DatabaseSHA256: databaseHash,
	}
	if err := writeTransferZIP(w, tempPath, manifest); err != nil {
		return TransferManifest{}, err
	}
	return manifest, nil
}

func (s *Store) prepareTransferProvenance(installationID string) (bool, error) {
	// A local row's fallback identity is already stable. Remove redundant
	// explicit copies left by older development builds so export does not pay
	// for a provenance lookup on every local history row.
	if _, err := s.db.Exec(`
		DELETE FROM data_transfer_records
		WHERE origin_id = ? AND origin_record_id = local_record_id
	`, installationID); err != nil {
		return false, fmt.Errorf("store.ExportData: prune redundant provenance: %w", err)
	}
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM data_transfer_records`).Scan(&count); err != nil {
		return false, fmt.Errorf("store.ExportData: count imported provenance: %w", err)
	}
	return count > 0, nil
}

func createTransferDatabase(db *sql.DB) error {
	_, err := db.Exec(`
		CREATE TABLE transfer_accounts (
			origin_id TEXT NOT NULL,
			origin_record_id TEXT NOT NULL,
			provider TEXT NOT NULL,
			name TEXT NOT NULL,
			created_at TEXT NOT NULL,
			metadata TEXT NOT NULL DEFAULT '',
			deleted_at TEXT,
			external_id TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (origin_id, origin_record_id)
		);
		CREATE TABLE transfer_rows (
			table_name TEXT NOT NULL,
			origin_id TEXT NOT NULL,
			origin_record_id TEXT NOT NULL,
			payload_json TEXT NOT NULL,
			parent_origin_id TEXT,
			parent_origin_record_id TEXT,
			account_origin_id TEXT,
			account_origin_record_id TEXT,
			PRIMARY KEY (table_name, origin_id, origin_record_id)
		);
		CREATE TABLE transfer_settings (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		);
		CREATE TABLE transfer_devices (
			device_id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			platform TEXT NOT NULL,
			created_at TEXT NOT NULL,
			revoked_at TEXT
		);
		CREATE TABLE transfer_observation_provenance (
			target_table TEXT NOT NULL,
			target_origin_id TEXT NOT NULL,
			target_origin_record_id TEXT NOT NULL,
			device_id TEXT NOT NULL,
			event_id TEXT NOT NULL,
			observed_at TEXT NOT NULL,
			PRIMARY KEY(device_id, event_id)
		);
		CREATE TABLE transfer_poll_owners (
			origin_record_id TEXT PRIMARY KEY,
			provider TEXT NOT NULL,
			external_account_id TEXT NOT NULL,
			owner_kind TEXT NOT NULL,
			device_id TEXT,
			effective_at TEXT NOT NULL,
			ended_at TEXT
		);
	`)
	if err != nil {
		return fmt.Errorf("store.ExportData: create transfer schema: %w", err)
	}
	return nil
}

func (s *Store) exportTransferAccounts(source *sql.Tx, dest *sql.Tx, installationID string, hasImportedProvenance bool, counts map[string]int) error {
	query := `
		SELECT p.id, p.provider, p.name, p.created_at, COALESCE(p.metadata, ''), p.deleted_at,
		       COALESCE(p.external_id, ''), ?, CAST(p.id AS TEXT)
		FROM provider_accounts AS p
		ORDER BY p.id`
	if hasImportedProvenance {
		query = `
			SELECT p.id, p.provider, p.name, p.created_at, COALESCE(p.metadata, ''), p.deleted_at,
			       COALESCE(p.external_id, ''), COALESCE(r.origin_id, ?), COALESCE(r.origin_record_id, CAST(p.id AS TEXT))
			FROM provider_accounts AS p
			LEFT JOIN data_transfer_records AS r
			  ON r.table_name = 'provider_accounts' AND r.local_record_id = CAST(p.id AS TEXT)
			ORDER BY p.id, r.origin_id, r.origin_record_id`
	}
	rows, err := source.Query(query, installationID)
	if err != nil {
		return fmt.Errorf("store.ExportData: query accounts: %w", err)
	}
	defer rows.Close()
	insert, err := dest.Prepare(`
		INSERT INTO transfer_accounts (
			origin_id, origin_record_id, provider, name, created_at, metadata, deleted_at, external_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		return fmt.Errorf("store.ExportData: prepare account insert: %w", err)
	}
	defer insert.Close()

	for rows.Next() {
		var id int64
		var provider, name, createdAt, metadata, externalID, originID, originRecordID string
		var deletedAt sql.NullString
		if err := rows.Scan(&id, &provider, &name, &createdAt, &metadata, &deletedAt, &externalID, &originID, &originRecordID); err != nil {
			return fmt.Errorf("store.ExportData: scan account: %w", err)
		}
		safeMetadata := sanitizeAccountMetadata(metadata)
		if _, err := insert.Exec(originID, originRecordID, provider, name, createdAt, safeMetadata, nullableStringValue(deletedAt), externalID); err != nil {
			return fmt.Errorf("store.ExportData: save account %d: %w", id, err)
		}
		counts["provider_accounts"]++
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("store.ExportData: iterate accounts: %w", err)
	}
	return nil
}

func (s *Store) exportTransferTable(source *sql.Tx, dest *sql.Tx, table transferTable, installationID string, hasImportedProvenance bool, counts map[string]int) error {
	dataColumns := append([]string{table.id}, table.columns...)
	selectColumns := make([]string, 0, len(dataColumns)+6)
	for _, column := range dataColumns {
		if table.name == "api_integration_usage_events" && column == "metadata_json" {
			selectColumns = append(selectColumns, apiIntegrationMetadataJSONExpression("source")+" AS metadata_json")
		} else {
			selectColumns = append(selectColumns, "source."+column)
		}
	}
	joins := ""
	args := make([]any, 0, 3)
	if hasImportedProvenance {
		selectColumns = append(selectColumns, "record.origin_id", "record.origin_record_id")
		joins = `
			LEFT JOIN data_transfer_records AS record ON record.rowid = (
				SELECT candidate.rowid FROM data_transfer_records AS candidate
				WHERE candidate.table_name = ? AND candidate.local_record_id = CAST(source.` + table.id + ` AS TEXT)
				ORDER BY candidate.origin_id, candidate.origin_record_id LIMIT 1
			)`
		args = append(args, table.name)
	} else {
		selectColumns = append(selectColumns, "?", "CAST(source."+table.id+" AS TEXT)")
		args = append(args, installationID)
	}
	if table.parentColumn != "" {
		if hasImportedProvenance {
			selectColumns = append(selectColumns, "parent_record.origin_id", "parent_record.origin_record_id")
			joins += `
				LEFT JOIN data_transfer_records AS parent_record ON parent_record.rowid = (
					SELECT candidate.rowid FROM data_transfer_records AS candidate
					WHERE candidate.table_name = ? AND candidate.local_record_id = CAST(source.` + table.parentColumn + ` AS TEXT)
					ORDER BY candidate.origin_id, candidate.origin_record_id LIMIT 1
				)`
			args = append(args, table.parentTable)
		} else {
			selectColumns = append(selectColumns, "?", "CAST(source."+table.parentColumn+" AS TEXT)")
			args = append(args, installationID)
		}
	}
	if table.accountColumn != "" {
		if hasImportedProvenance {
			selectColumns = append(selectColumns, "account_record.origin_id", "account_record.origin_record_id")
			joins += `
				LEFT JOIN data_transfer_records AS account_record ON account_record.rowid = (
					SELECT candidate.rowid FROM data_transfer_records AS candidate
					WHERE candidate.table_name = 'provider_accounts' AND candidate.local_record_id = CAST(source.` + table.accountColumn + ` AS TEXT)
					ORDER BY candidate.origin_id, candidate.origin_record_id LIMIT 1
				)`
		} else {
			selectColumns = append(selectColumns, "?", "CAST(source."+table.accountColumn+" AS TEXT)")
			args = append(args, installationID)
		}
	}
	query := fmt.Sprintf("SELECT %s FROM %s AS source %s ORDER BY source.%s", strings.Join(selectColumns, ", "), table.name, joins, table.id)
	rows, err := source.Query(query, args...)
	if err != nil {
		return fmt.Errorf("store.ExportData: query %s: %w", table.name, err)
	}
	defer rows.Close()
	insert, err := dest.Prepare(`
		INSERT INTO transfer_rows (
			table_name, origin_id, origin_record_id, payload_json,
			parent_origin_id, parent_origin_record_id, account_origin_id, account_origin_record_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		return fmt.Errorf("store.ExportData: prepare %s insert: %w", table.name, err)
	}
	defer insert.Close()

	for rows.Next() {
		values := make([]any, len(selectColumns))
		destinations := make([]any, len(values))
		for i := range values {
			destinations[i] = &values[i]
		}
		if err := rows.Scan(destinations...); err != nil {
			return fmt.Errorf("store.ExportData: scan %s: %w", table.name, err)
		}
		localID := sqlValueString(values[0])
		position := len(dataColumns)
		origin := transferOrigin{
			OriginID:       transferStringOr(values[position], installationID),
			OriginRecordID: transferStringOr(values[position+1], localID),
		}
		position += 2
		payload := make(map[string]any, len(table.columns))
		var parentOrigin, accountOrigin *transferOrigin
		for i, column := range table.columns {
			value := normalizeSQLValue(values[i+1])
			switch column {
			case table.parentColumn:
				resolved := transferOrigin{
					OriginID:       transferStringOr(values[position], installationID),
					OriginRecordID: transferStringOr(values[position+1], sqlValueString(value)),
				}
				parentOrigin = &resolved
				position += 2
			case table.accountColumn:
				resolved := transferOrigin{
					OriginID:       transferStringOr(values[position], installationID),
					OriginRecordID: transferStringOr(values[position+1], sqlValueString(value)),
				}
				accountOrigin = &resolved
				position += 2
			default:
				payload[column] = value
			}
		}
		payloadJSON, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("store.ExportData: encode %s %s: %w", table.name, localID, err)
		}
		var parentOriginID, parentRecordID, accountOriginID, accountRecordID any
		if parentOrigin != nil {
			parentOriginID = parentOrigin.OriginID
			parentRecordID = parentOrigin.OriginRecordID
		}
		if accountOrigin != nil {
			accountOriginID = accountOrigin.OriginID
			accountRecordID = accountOrigin.OriginRecordID
		}
		if _, err := insert.Exec(table.name, origin.OriginID, origin.OriginRecordID, string(payloadJSON),
			parentOriginID, parentRecordID, accountOriginID, accountRecordID); err != nil {
			return fmt.Errorf("store.ExportData: save %s %s: %w", table.name, localID, err)
		}
		counts[table.name]++
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("store.ExportData: iterate %s: %w", table.name, err)
	}
	return nil
}

func (s *Store) exportTransferSettings(source *sql.Tx, dest *sql.Tx, counts map[string]int) error {
	insert, err := dest.Prepare(`INSERT INTO transfer_settings (key, value) VALUES (?, ?)`)
	if err != nil {
		return fmt.Errorf("store.ExportData: prepare setting insert: %w", err)
	}
	defer insert.Close()
	for _, key := range transferSettingKeys {
		var value string
		err := source.QueryRow("SELECT value FROM settings WHERE key = ?", key).Scan(&value)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return fmt.Errorf("store.ExportData: read setting %s: %w", key, err)
		}
		if value == "" {
			continue
		}
		sanitized, ok := sanitizeTransferSetting(key, value)
		if !ok {
			continue
		}
		if _, err := insert.Exec(key, sanitized); err != nil {
			return fmt.Errorf("store.ExportData: save setting %s: %w", key, err)
		}
		counts["settings"]++
	}
	return nil
}

func (s *Store) exportCentralTransferMetadata(source *sql.Tx, dest *sql.Tx, installationID string, counts map[string]int) error {
	deviceRows, err := source.Query(`SELECT device_id, name, platform, created_at, revoked_at FROM devices ORDER BY created_at, device_id`)
	if err != nil {
		return fmt.Errorf("store.ExportData: query devices: %w", err)
	}
	deviceInsert, err := dest.Prepare(`INSERT INTO transfer_devices(device_id, name, platform, created_at, revoked_at) VALUES(?, ?, ?, ?, ?)`)
	if err != nil {
		deviceRows.Close()
		return err
	}
	for deviceRows.Next() {
		var id, name, platform, created string
		var revoked sql.NullString
		if err := deviceRows.Scan(&id, &name, &platform, &created, &revoked); err != nil {
			deviceInsert.Close()
			deviceRows.Close()
			return err
		}
		if _, err := deviceInsert.Exec(id, name, platform, created, nullableStringValue(revoked)); err != nil {
			deviceInsert.Close()
			deviceRows.Close()
			return err
		}
		counts["devices"]++
	}
	deviceInsert.Close()
	if err := deviceRows.Close(); err != nil {
		return err
	}

	provenanceRows, err := source.Query(`
		SELECT p.target_table, COALESCE(r.origin_id, ?), COALESCE(r.origin_record_id, p.target_record_id),
		       p.device_id, p.event_id, p.observed_at
		FROM observation_provenance p
		LEFT JOIN data_transfer_records r
		  ON r.rowid = (SELECT candidate.rowid FROM data_transfer_records candidate
		    WHERE candidate.table_name=p.target_table AND candidate.local_record_id=p.target_record_id
		    ORDER BY candidate.origin_id, candidate.origin_record_id LIMIT 1)
		WHERE p.target_table IN ('api_integration_usage_events', 'central_quota_snapshots')
		  AND ((p.target_table='api_integration_usage_events' AND EXISTS(SELECT 1 FROM api_integration_usage_events e WHERE e.id=CAST(p.target_record_id AS INTEGER)))
		    OR (p.target_table='central_quota_snapshots' AND EXISTS(SELECT 1 FROM central_quota_snapshots q WHERE q.id=CAST(p.target_record_id AS INTEGER))))
		ORDER BY p.id`, installationID)
	if err != nil {
		return fmt.Errorf("store.ExportData: query observation provenance: %w", err)
	}
	provenanceInsert, err := dest.Prepare(`INSERT INTO transfer_observation_provenance(target_table, target_origin_id, target_origin_record_id, device_id, event_id, observed_at) VALUES(?, ?, ?, ?, ?, ?)`)
	if err != nil {
		provenanceRows.Close()
		return err
	}
	for provenanceRows.Next() {
		var table, originID, recordID, deviceID, eventID, observed string
		if err := provenanceRows.Scan(&table, &originID, &recordID, &deviceID, &eventID, &observed); err != nil {
			provenanceInsert.Close()
			provenanceRows.Close()
			return err
		}
		if _, err := provenanceInsert.Exec(table, originID, recordID, deviceID, eventID, observed); err != nil {
			provenanceInsert.Close()
			provenanceRows.Close()
			return err
		}
		counts["observation_provenance"]++
	}
	provenanceInsert.Close()
	if err := provenanceRows.Close(); err != nil {
		return err
	}

	ownerRows, err := source.Query(`SELECT id, provider, external_account_id, owner_kind, device_id, effective_at, ended_at FROM provider_poll_owners ORDER BY id`)
	if err != nil {
		return fmt.Errorf("store.ExportData: query poll ownership: %w", err)
	}
	defer ownerRows.Close()
	ownerInsert, err := dest.Prepare(`INSERT INTO transfer_poll_owners(origin_record_id, provider, external_account_id, owner_kind, device_id, effective_at, ended_at) VALUES(?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer ownerInsert.Close()
	for ownerRows.Next() {
		var id int64
		var provider, externalID, ownerKind, effective string
		var deviceID, ended sql.NullString
		if err := ownerRows.Scan(&id, &provider, &externalID, &ownerKind, &deviceID, &effective, &ended); err != nil {
			return err
		}
		if _, err := ownerInsert.Exec(strconv.FormatInt(id, 10), provider, externalID, ownerKind, nullableStringValue(deviceID), effective, nullableStringValue(ended)); err != nil {
			return err
		}
		counts["provider_poll_owners"]++
	}
	return ownerRows.Err()
}

func exportCompactedUsageFingerprints(source, dest *sql.Tx, installationID string, counts map[string]int) error {
	if _, err := dest.Exec(`CREATE TABLE transfer_compacted_usage_fingerprints (
		fingerprint TEXT PRIMARY KEY,
		captured_at TEXT NOT NULL,
		hourly_origin_id TEXT,
		hourly_origin_record_id TEXT,
		CHECK ((hourly_origin_id IS NULL) = (hourly_origin_record_id IS NULL))
	) WITHOUT ROWID`); err != nil {
		return fmt.Errorf("store.ExportData: create compacted usage fingerprint section: %w", err)
	}
	rows, err := source.Query(`SELECT f.fingerprint, f.captured_at, f.hourly_id,
		CASE WHEN h.id IS NOT NULL THEN COALESCE(r.origin_id, ?) END,
		CASE WHEN h.id IS NOT NULL THEN COALESCE(r.origin_record_id, CAST(h.id AS TEXT)) END
		FROM api_integration_usage_compacted_fingerprints f
		LEFT JOIN api_integration_usage_hourly h ON h.id=f.hourly_id
		LEFT JOIN data_transfer_records r ON r.rowid = (
			SELECT candidate.rowid FROM data_transfer_records candidate
			WHERE candidate.table_name='api_integration_usage_hourly' AND candidate.local_record_id=CAST(h.id AS TEXT)
			ORDER BY candidate.origin_id, candidate.origin_record_id LIMIT 1)
		ORDER BY f.fingerprint`, installationID)
	if err != nil {
		return fmt.Errorf("store.ExportData: read compacted usage fingerprints: %w", err)
	}
	defer rows.Close()
	insert, err := dest.Prepare(`INSERT INTO transfer_compacted_usage_fingerprints
		(fingerprint, captured_at, hourly_origin_id, hourly_origin_record_id) VALUES (?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer insert.Close()
	for rows.Next() {
		var fingerprint, capturedAt string
		var localHour sql.NullInt64
		var originID, recordID sql.NullString
		if err := rows.Scan(&fingerprint, &capturedAt, &localHour, &originID, &recordID); err != nil {
			return err
		}
		if localHour.Valid && (!originID.Valid || !recordID.Valid) {
			return fmt.Errorf("store.ExportData: compacted usage fingerprint references a missing hourly row")
		}
		if _, err := insert.Exec(fingerprint, capturedAt, nullableStringValue(originID), nullableStringValue(recordID)); err != nil {
			return fmt.Errorf("store.ExportData: save compacted usage fingerprint: %w", err)
		}
		counts["api_integration_usage_compacted_fingerprints"]++
	}
	return rows.Err()
}

func importCompactedUsageFingerprints(tx *sql.Tx, source *sql.DB, hasMembership bool, usageOverlap transferUsageOverlap, summary *ImportSummary) error {
	columns := "NULL, NULL"
	if hasMembership {
		columns = "hourly_origin_id, hourly_origin_record_id"
	}
	rows, err := source.Query(`SELECT fingerprint, captured_at, ` + columns + ` FROM transfer_compacted_usage_fingerprints ORDER BY fingerprint`)
	if err != nil {
		return fmt.Errorf("store.ImportData: read compacted usage fingerprints: %w", err)
	}
	defer rows.Close()
	check, err := tx.Prepare(`SELECT
		EXISTS(SELECT 1 FROM api_integration_usage_events WHERE fingerprint=?),
		EXISTS(SELECT 1 FROM api_integration_usage_compacted_fingerprints
			WHERE fingerprint=? AND captured_at COLLATE ONWATCH_RFC3339 <> ?)
	`)
	if err != nil {
		return err
	}
	defer check.Close()
	insert, err := tx.Prepare(`INSERT INTO api_integration_usage_compacted_fingerprints (fingerprint, captured_at)
		VALUES (?, ?) ON CONFLICT(fingerprint) DO NOTHING`)
	if err != nil {
		return err
	}
	defer insert.Close()
	for rows.Next() {
		var fingerprint, capturedAt string
		var originID, recordID sql.NullString
		if err := rows.Scan(&fingerprint, &capturedAt, &originID, &recordID); err != nil {
			return err
		}
		if originID.Valid != recordID.Valid || (originID.Valid && (originID.String == "" || recordID.String == "")) {
			return fmt.Errorf("store.ImportData: incomplete compacted usage fingerprint membership")
		}
		decoded, err := hex.DecodeString(fingerprint)
		if err != nil || len(decoded) != sha256.Size || fingerprint != strings.ToLower(fingerprint) {
			return fmt.Errorf("store.ImportData: invalid compacted usage fingerprint")
		}
		captured, err := time.Parse(time.RFC3339Nano, capturedAt)
		if err != nil {
			return fmt.Errorf("store.ImportData: invalid compacted usage timestamp: %w", err)
		}
		// A portable import adds history. It cannot replace existing raw rows
		// with an archived representation without an explicit reconciliation.
		var hasRaw, conflicts bool
		if err := check.QueryRow(fingerprint, fingerprint, capturedAt).Scan(&hasRaw, &conflicts); err != nil {
			return err
		}
		if hasRaw {
			return fmt.Errorf("store.ImportData: raw and hourly history overlap for the same usage event; reconcile the source archive before importing")
		}
		if conflicts {
			return fmt.Errorf("store.ImportData: conflicting compacted usage timestamp")
		}
		result, err := insert.Exec(fingerprint, capturedAt)
		if err != nil {
			return fmt.Errorf("store.ImportData: save compacted usage fingerprint: %w", err)
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if changed == 1 {
			incrementImportSummary(summary, "api_integration_usage_compacted_fingerprints", "inserted")
		} else {
			if originID.Valid {
				usageOverlap.retainedHourlyRows[transferOrigin{OriginID: originID.String, OriginRecordID: recordID.String}] = struct{}{}
			} else {
				usageOverlap.legacyRetainedHours[captured.UTC().Format(chartHourLayout)] = struct{}{}
			}
			incrementImportSummary(summary, "api_integration_usage_compacted_fingerprints", "skipped")
		}
	}
	return rows.Err()
}

func transferCompactedUsageHasMembership(source *sql.DB) (bool, error) {
	var columns int
	if err := source.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('transfer_compacted_usage_fingerprints')
		WHERE name IN ('hourly_origin_id', 'hourly_origin_record_id')`).Scan(&columns); err != nil {
		return false, err
	}
	if columns == 1 {
		return false, fmt.Errorf("store.ImportData: incomplete compacted usage fingerprint schema")
	}
	return columns == 2, nil
}

func linkImportedCompactedUsageFingerprints(tx *sql.Tx, source *sql.DB, hourlyRows map[transferOrigin]transferHourlyRow) error {
	rows, err := source.Query(`SELECT fingerprint, captured_at, hourly_origin_id, hourly_origin_record_id
		FROM transfer_compacted_usage_fingerprints WHERE hourly_origin_id IS NOT NULL ORDER BY fingerprint`)
	if err != nil {
		return err
	}
	defer rows.Close()
	link, err := tx.Prepare(`UPDATE api_integration_usage_compacted_fingerprints SET hourly_id=?
		WHERE fingerprint=? AND hourly_id IS NULL`)
	if err != nil {
		return err
	}
	defer link.Close()
	check, err := tx.Prepare(`SELECT EXISTS(SELECT 1 FROM api_integration_usage_compacted_fingerprints
		WHERE fingerprint=? AND hourly_id=?)`)
	if err != nil {
		return err
	}
	defer check.Close()
	for rows.Next() {
		var fingerprint, capturedAt string
		var origin transferOrigin
		if err := rows.Scan(&fingerprint, &capturedAt, &origin.OriginID, &origin.OriginRecordID); err != nil {
			return err
		}
		hourly, found := hourlyRows[origin]
		captured, err := time.Parse(time.RFC3339Nano, capturedAt)
		if !found || err != nil || hourly.hourStart != captured.UTC().Format(chartHourLayout) {
			return fmt.Errorf("store.ImportData: compacted usage fingerprint has no matching hourly row")
		}
		result, err := link.Exec(hourly.localID, fingerprint)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if changed == 0 {
			var matches bool
			if err := check.QueryRow(fingerprint, hourly.localID).Scan(&matches); err != nil {
				return err
			}
			if !matches {
				return fmt.Errorf("store.ImportData: compacted usage fingerprint belongs to a different hourly row")
			}
		}
	}
	return rows.Err()
}

func sanitizeTransferSetting(key, value string) (string, bool) {
	switch key {
	case "notifications":
		var decoded map[string]any
		if json.Unmarshal([]byte(value), &decoded) != nil {
			return "", false
		}
		decoded["channels"] = map[string]bool{"email": false, "push": false, "discord": false}
		encoded, err := json.Marshal(decoded)
		return string(encoded), err == nil
	case "provider_settings":
		var providers map[string]any
		if json.Unmarshal([]byte(value), &providers) != nil {
			return "", false
		}
		safeProviders := make(map[string]any)
		for provider, raw := range providers {
			fields, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			safeFields := make(map[string]any)
			for field, fieldValue := range fields {
				if safeProviderSettingFields[field] {
					safeFields[field] = fieldValue
				}
			}
			if len(safeFields) > 0 {
				safeProviders[provider] = safeFields
			}
		}
		encoded, err := json.Marshal(safeProviders)
		return string(encoded), err == nil
	default:
		return value, true
	}
}

func sanitizeAccountMetadata(value string) string {
	var metadata map[string]any
	if json.Unmarshal([]byte(value), &metadata) != nil {
		return ""
	}
	safe := make(map[string]any)
	if region, ok := metadata["region"]; ok {
		safe["region"] = region
	}
	if len(safe) == 0 {
		return ""
	}
	encoded, err := json.Marshal(safe)
	if err != nil {
		return ""
	}
	return string(encoded)
}

func hashFile(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("store.ExportData: open database for checksum: %w", err)
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", fmt.Errorf("store.ExportData: checksum database: %w", err)
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func writeTransferZIP(w io.Writer, databasePath string, manifest TransferManifest) error {
	zw := zip.NewWriter(w)
	manifestEntry, err := zw.Create("manifest.json")
	if err != nil {
		return fmt.Errorf("store.ExportData: create manifest entry: %w", err)
	}
	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		return fmt.Errorf("store.ExportData: encode manifest: %w", err)
	}
	if _, err := manifestEntry.Write(manifestJSON); err != nil {
		return fmt.Errorf("store.ExportData: write manifest: %w", err)
	}

	databaseEntry, err := zw.Create("history.sqlite")
	if err != nil {
		return fmt.Errorf("store.ExportData: create database entry: %w", err)
	}
	database, err := os.Open(databasePath)
	if err != nil {
		return fmt.Errorf("store.ExportData: open database entry: %w", err)
	}
	_, copyErr := io.Copy(databaseEntry, database)
	closeErr := database.Close()
	if copyErr != nil {
		return fmt.Errorf("store.ExportData: write database: %w", copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("store.ExportData: close database entry: %w", closeErr)
	}
	if err := zw.Close(); err != nil {
		return fmt.Errorf("store.ExportData: close archive: %w", err)
	}
	return nil
}

func normalizeSQLValue(value any) any {
	if raw, ok := value.([]byte); ok {
		return string(raw)
	}
	return value
}

func sqlValueString(value any) string {
	switch value := normalizeSQLValue(value).(type) {
	case string:
		return value
	case int64:
		return strconv.FormatInt(value, 10)
	case float64:
		return strconv.FormatFloat(value, 'f', -1, 64)
	default:
		return fmt.Sprint(value)
	}
}

func transferStringOr(value any, fallback string) string {
	if value == nil {
		return fallback
	}
	resolved := sqlValueString(value)
	if resolved == "" {
		return fallback
	}
	return resolved
}

func nullableStringValue(value sql.NullString) any {
	if !value.Valid {
		return nil
	}
	return value.String
}

// ImportData validates and additively merges one portable transfer archive.
func (s *Store) ImportData(r io.Reader) (ImportSummary, error) {
	summary := ImportSummary{Tables: make(map[string]ImportTableSummary)}
	databasePath, manifest, cleanup, err := unpackTransferData(r)
	if cleanup != nil {
		defer cleanup()
	}
	if err != nil {
		return summary, err
	}
	if manifest.FormatVersion < 1 || manifest.FormatVersion > TransferFormatVersion {
		return summary, fmt.Errorf("store.ImportData: unsupported transfer format version %d", manifest.FormatVersion)
	}
	checksum, err := hashFile(databasePath)
	if err != nil {
		return summary, err
	}
	if checksum != manifest.DatabaseSHA256 {
		return summary, fmt.Errorf("store.ImportData: transfer database checksum mismatch")
	}

	source, err := sql.Open("sqlite", databasePath)
	if err != nil {
		return summary, fmt.Errorf("store.ImportData: open transfer database: %w", err)
	}
	source.SetMaxOpenConns(1)
	defer source.Close()
	if err := validateTransferDatabase(source, manifest.FormatVersion); err != nil {
		return summary, err
	}
	summary.Origins, summary.EarliestObservedAt, summary.LatestObservedAt, err = inspectTransferHistory(source)
	if err != nil {
		return summary, err
	}
	localInstallationID, err := s.TransferInstallationID()
	if err != nil {
		return summary, err
	}

	tx, err := s.db.Begin()
	if err != nil {
		return summary, fmt.Errorf("store.ImportData: begin destination transaction: %w", err)
	}
	defer tx.Rollback()

	accountMap, err := importTransferAccounts(tx, source, localInstallationID, &summary)
	if err != nil {
		return summary, err
	}
	usageOverlap := transferUsageOverlap{
		compactedOrigins:    make(map[transferOrigin]struct{}),
		retainedHourlyRows:  make(map[transferOrigin]struct{}),
		legacyRetainedHours: make(map[string]struct{}),
		importedHourlyRows:  make(map[transferOrigin]transferHourlyRow),
	}
	var hasFingerprintMembership bool
	if manifest.FormatVersion >= 3 {
		hasFingerprintMembership, err = transferCompactedUsageHasMembership(source)
		if err != nil {
			return summary, err
		}
		if err := importCompactedUsageFingerprints(tx, source, hasFingerprintMembership, usageOverlap, &summary); err != nil {
			return summary, err
		}
	}
	for _, table := range transferTables {
		if err := importTransferTable(tx, source, table, accountMap, localInstallationID, usageOverlap, &summary); err != nil {
			return summary, err
		}
	}
	if hasFingerprintMembership {
		if err := linkImportedCompactedUsageFingerprints(tx, source, usageOverlap.importedHourlyRows); err != nil {
			return summary, err
		}
	}
	if err := importTransferSettings(tx, source, &summary); err != nil {
		return summary, err
	}
	if manifest.FormatVersion >= 2 {
		if err := importCentralTransferMetadata(tx, source, localInstallationID, manifest.InstallationID, usageOverlap.compactedOrigins, &summary); err != nil {
			return summary, err
		}
	}
	// Imported hourly rows may overlap raw usage without a membership proof.
	// Locally compacted rows retain fingerprints and can accept new late events.
	var overlap int
	err = tx.QueryRow(`SELECT EXISTS (
		SELECT 1 FROM api_integration_usage_hourly h
		CROSS JOIN api_integration_usage_events e ON e.integration_name=h.integration_name
			AND e.provider=h.provider AND e.account_name=h.account_name AND e.model=h.model
			AND e.reasoning_effort=h.reasoning_effort AND e.mode=h.mode AND e.speed_mode=h.speed_mode
			AND e.captured_at COLLATE ONWATCH_RFC3339>=h.first_captured_at COLLATE ONWATCH_RFC3339
			AND e.captured_at COLLATE ONWATCH_RFC3339<=h.last_captured_at COLLATE ONWATCH_RFC3339
		CROSS JOIN data_transfer_records d ON d.table_name='api_integration_usage_events'
			AND d.local_record_id=CAST(e.id AS TEXT)
		WHERE d.origin_id=h.origin_scope AND EXISTS (
			SELECT 1 FROM data_transfer_records imported
			WHERE imported.table_name='api_integration_usage_hourly'
				AND imported.local_record_id=CAST(h.id AS TEXT)
		)
	)`).Scan(&overlap)
	if err != nil {
		return summary, err
	}
	if overlap != 0 {
		return summary, fmt.Errorf("store.ImportData: raw and hourly history overlap for the same origin; reconcile the source archive before importing")
	}
	if err := tx.Commit(); err != nil {
		return summary, fmt.Errorf("store.ImportData: commit destination transaction: %w", err)
	}
	if summary.Tables["api_integration_usage_events"].Inserted+summary.Tables["api_integration_usage_events"].Updated > 0 ||
		summary.Tables["api_integration_usage_hourly"].Inserted > 0 {
		s.apiIntegrationUsageVersion.Add(1)
	}
	return summary, nil
}

func unpackTransferData(r io.Reader) (databasePath string, manifest TransferManifest, cleanup func(), err error) {
	dir, err := os.MkdirTemp("", "onwatch-import-*")
	if err != nil {
		return "", manifest, nil, fmt.Errorf("store.ImportData: create temporary directory: %w", err)
	}
	cleanup = func() { _ = os.RemoveAll(dir) }
	archivePath := filepath.Join(dir, "archive.onwatch.zip")
	archive, err := os.OpenFile(archivePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		cleanup()
		return "", manifest, nil, fmt.Errorf("store.ImportData: create temporary archive: %w", err)
	}
	written, copyErr := io.Copy(archive, io.LimitReader(r, maxTransferArchiveSize+1))
	closeErr := archive.Close()
	if copyErr != nil {
		cleanup()
		return "", manifest, nil, fmt.Errorf("store.ImportData: copy archive: %w", copyErr)
	}
	if closeErr != nil {
		cleanup()
		return "", manifest, nil, fmt.Errorf("store.ImportData: close archive: %w", closeErr)
	}
	if written > maxTransferArchiveSize {
		cleanup()
		return "", manifest, nil, fmt.Errorf("store.ImportData: archive exceeds 1 GiB limit")
	}

	archiveReader, err := zip.OpenReader(archivePath)
	if err != nil {
		cleanup()
		return "", manifest, nil, fmt.Errorf("store.ImportData: invalid ZIP archive: %w", err)
	}
	defer archiveReader.Close()
	seen := make(map[string]bool)
	databasePath = filepath.Join(dir, "history.sqlite")
	for _, entry := range archiveReader.File {
		if seen[entry.Name] {
			cleanup()
			return "", manifest, nil, fmt.Errorf("store.ImportData: duplicate ZIP entry %q", entry.Name)
		}
		seen[entry.Name] = true
		switch entry.Name {
		case "manifest.json":
			if entry.UncompressedSize64 > 1<<20 {
				cleanup()
				return "", manifest, nil, fmt.Errorf("store.ImportData: manifest exceeds 1 MiB limit")
			}
			entryReader, openErr := entry.Open()
			if openErr != nil {
				cleanup()
				return "", manifest, nil, fmt.Errorf("store.ImportData: open manifest: %w", openErr)
			}
			decodeErr := json.NewDecoder(io.LimitReader(entryReader, 1<<20)).Decode(&manifest)
			entryReader.Close()
			if decodeErr != nil {
				cleanup()
				return "", manifest, nil, fmt.Errorf("store.ImportData: invalid manifest: %w", decodeErr)
			}
		case "history.sqlite":
			entryReader, openErr := entry.Open()
			if openErr != nil {
				cleanup()
				return "", manifest, nil, fmt.Errorf("store.ImportData: open transfer database: %w", openErr)
			}
			database, createErr := os.OpenFile(databasePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if createErr != nil {
				entryReader.Close()
				cleanup()
				return "", manifest, nil, fmt.Errorf("store.ImportData: create transfer database: %w", createErr)
			}
			expanded, copyErr := io.Copy(database, io.LimitReader(entryReader, maxTransferDatabaseSize+1))
			databaseCloseErr := database.Close()
			entryReader.Close()
			if copyErr != nil || databaseCloseErr != nil {
				cleanup()
				if copyErr != nil {
					return "", manifest, nil, fmt.Errorf("store.ImportData: extract transfer database: %w", copyErr)
				}
				return "", manifest, nil, fmt.Errorf("store.ImportData: close transfer database: %w", databaseCloseErr)
			}
			if expanded > maxTransferDatabaseSize {
				cleanup()
				return "", manifest, nil, fmt.Errorf("store.ImportData: expanded database exceeds 4 GiB limit")
			}
		default:
			cleanup()
			return "", manifest, nil, fmt.Errorf("store.ImportData: unexpected ZIP entry %q", entry.Name)
		}
	}
	if !seen["manifest.json"] || !seen["history.sqlite"] {
		cleanup()
		return "", manifest, nil, fmt.Errorf("store.ImportData: archive must contain manifest.json and history.sqlite")
	}
	return databasePath, manifest, cleanup, nil
}

func validateTransferDatabase(db *sql.DB, formatVersion int) error {
	var integrity string
	if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&integrity); err != nil {
		return fmt.Errorf("store.ImportData: check transfer database integrity: %w", err)
	}
	if integrity != "ok" {
		return fmt.Errorf("store.ImportData: transfer database integrity check failed: %s", integrity)
	}
	required := map[string]bool{"transfer_accounts": false, "transfer_rows": false, "transfer_settings": false}
	if formatVersion >= 2 {
		required["transfer_devices"] = false
		required["transfer_observation_provenance"] = false
		required["transfer_poll_owners"] = false
	}
	if formatVersion >= 3 {
		required["transfer_compacted_usage_fingerprints"] = false
	}
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		return fmt.Errorf("store.ImportData: inspect transfer schema: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return fmt.Errorf("store.ImportData: scan transfer schema: %w", err)
		}
		if _, ok := required[name]; !ok {
			return fmt.Errorf("store.ImportData: unexpected transfer table %q", name)
		}
		required[name] = true
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("store.ImportData: iterate transfer schema: %w", err)
	}
	for name, found := range required {
		if !found {
			return fmt.Errorf("store.ImportData: missing transfer table %q", name)
		}
	}
	knownTables := make(map[string]bool, len(transferTables))
	for _, table := range transferTables {
		knownTables[table.name] = true
	}
	rowNames, err := db.Query(`SELECT DISTINCT table_name FROM transfer_rows`)
	if err != nil {
		return fmt.Errorf("store.ImportData: inspect transfer row tables: %w", err)
	}
	defer rowNames.Close()
	for rowNames.Next() {
		var name string
		if err := rowNames.Scan(&name); err != nil {
			return fmt.Errorf("store.ImportData: scan transfer row table: %w", err)
		}
		if !knownTables[name] {
			return fmt.Errorf("store.ImportData: unsupported history table %q", name)
		}
	}
	if err := rowNames.Err(); err != nil {
		return fmt.Errorf("store.ImportData: iterate transfer row tables: %w", err)
	}
	return validateTransferTableColumns(db, formatVersion)
}

func validateTransferTableColumns(db *sql.DB, formatVersion int) error {
	requiredColumns := map[string][]string{
		"transfer_accounts": {"origin_id", "origin_record_id", "provider", "name", "created_at", "metadata", "deleted_at", "external_id"},
		"transfer_rows":     {"table_name", "origin_id", "origin_record_id", "payload_json", "parent_origin_id", "parent_origin_record_id", "account_origin_id", "account_origin_record_id"},
		"transfer_settings": {"key", "value"},
	}
	if formatVersion >= 2 {
		requiredColumns["transfer_devices"] = []string{"device_id", "name", "platform", "created_at", "revoked_at"}
		requiredColumns["transfer_observation_provenance"] = []string{"target_table", "target_origin_id", "target_origin_record_id", "device_id", "event_id", "observed_at"}
		requiredColumns["transfer_poll_owners"] = []string{"origin_record_id", "provider", "external_account_id", "owner_kind", "device_id", "effective_at", "ended_at"}
	}
	if formatVersion >= 3 {
		requiredColumns["transfer_compacted_usage_fingerprints"] = []string{"fingerprint", "captured_at"}
	}
	for table, columns := range requiredColumns {
		rows, err := db.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
		if err != nil {
			return fmt.Errorf("store.ImportData: inspect %s columns: %w", table, err)
		}
		found := make(map[string]bool, len(columns))
		for rows.Next() {
			var cid, notNull, primaryKey int
			var name, columnType string
			var defaultValue any
			if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
				rows.Close()
				return fmt.Errorf("store.ImportData: scan %s columns: %w", table, err)
			}
			found[name] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("store.ImportData: iterate %s columns: %w", table, err)
		}
		rows.Close()
		for _, column := range columns {
			if !found[column] {
				return fmt.Errorf("store.ImportData: transfer table %q missing column %q", table, column)
			}
		}
	}
	return nil
}

func importTransferAccounts(tx *sql.Tx, source *sql.DB, localInstallationID string, summary *ImportSummary) (map[string]string, error) {
	accountMap := make(map[string]string)
	rows, err := source.Query(`
		SELECT origin_id, origin_record_id, provider, name, created_at, metadata, deleted_at, external_id
		FROM transfer_accounts ORDER BY origin_id, origin_record_id
	`)
	if err != nil {
		return nil, fmt.Errorf("store.ImportData: query accounts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var origin, provider, name, createdAt, metadata, externalID string
		var originRecordID string
		var deletedAt sql.NullString
		if err := rows.Scan(&origin, &originRecordID, &provider, &name, &createdAt, &metadata, &deletedAt, &externalID); err != nil {
			return nil, fmt.Errorf("store.ImportData: scan account: %w", err)
		}
		provenance := transferOrigin{OriginID: origin, OriginRecordID: originRecordID}
		key := transferOriginKey(provenance)
		if localID, ok, err := findImportedLocalID(tx, "provider_accounts", provenance, localInstallationID); err != nil {
			return nil, err
		} else if ok {
			accountMap[key] = localID
			incrementImportSummary(summary, "provider_accounts", "skipped")
			continue
		}

		localID, found, err := findDestinationAccount(tx, provider, name, externalID)
		if err != nil {
			return nil, err
		}
		if !found {
			result, err := tx.Exec(`
				INSERT INTO provider_accounts (provider, name, created_at, metadata, deleted_at, external_id)
				VALUES (?, ?, ?, ?, ?, ?)
			`, provider, name, createdAt, sanitizeAccountMetadata(metadata), nullableStringValue(deletedAt), emptyStringAsNil(externalID))
			if err != nil {
				return nil, fmt.Errorf("store.ImportData: insert account %s/%s: %w", provider, name, err)
			}
			insertedID, err := result.LastInsertId()
			if err != nil {
				return nil, fmt.Errorf("store.ImportData: account ID %s/%s: %w", provider, name, err)
			}
			localID = strconv.FormatInt(insertedID, 10)
			incrementImportSummary(summary, "provider_accounts", "inserted")
		} else {
			incrementImportSummary(summary, "provider_accounts", "skipped")
		}
		if err := recordImportedOrigin(tx, "provider_accounts", localID, provenance); err != nil {
			return nil, err
		}
		accountMap[key] = localID
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store.ImportData: iterate accounts: %w", err)
	}
	return accountMap, nil
}

func findDestinationAccount(tx *sql.Tx, provider, name, externalID string) (string, bool, error) {
	var localID string
	var err error
	if externalID != "" {
		err = tx.QueryRow(`SELECT CAST(id AS TEXT) FROM provider_accounts WHERE provider = ? AND external_id = ? LIMIT 1`, provider, externalID).Scan(&localID)
		if err == nil {
			return localID, true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", false, fmt.Errorf("store.ImportData: find account external identity: %w", err)
		}
		var existingExternalID sql.NullString
		err = tx.QueryRow(`SELECT CAST(id AS TEXT), external_id FROM provider_accounts WHERE provider = ? AND name = ? LIMIT 1`, provider, name).Scan(&localID, &existingExternalID)
		if err == nil {
			if !existingExternalID.Valid || existingExternalID.String == "" {
				empty, emptyErr := destinationAccountHasNoHistory(tx, localID)
				if emptyErr != nil {
					return "", false, emptyErr
				}
				if empty {
					if _, updateErr := tx.Exec(`UPDATE provider_accounts SET external_id = ? WHERE id = ?`, externalID, localID); updateErr != nil {
						return "", false, fmt.Errorf("store.ImportData: adopt account external identity: %w", updateErr)
					}
					return localID, true, nil
				}
			}
			return "", false, fmt.Errorf("store.ImportData: account conflict for %s/%s: external identity %q does not match destination %q", provider, name, externalID, existingExternalID.String)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", false, fmt.Errorf("store.ImportData: find account name conflict: %w", err)
		}
		return "", false, nil
	}
	err = tx.QueryRow(`SELECT CAST(id AS TEXT) FROM provider_accounts WHERE provider = ? AND name = ? LIMIT 1`, provider, name).Scan(&localID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("store.ImportData: find account name: %w", err)
	}
	return localID, true, nil
}

func destinationAccountHasNoHistory(tx *sql.Tx, accountID string) (bool, error) {
	for _, table := range transferTables {
		if table.accountColumn == "" {
			continue
		}
		var count int
		query := fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE %s = ?`, table.name, table.accountColumn)
		if err := tx.QueryRow(query, accountID).Scan(&count); err != nil {
			return false, fmt.Errorf("store.ImportData: inspect account history: %w", err)
		}
		if count != 0 {
			return false, nil
		}
	}
	return true, nil
}

func inspectTransferHistory(source *sql.DB) ([]string, *time.Time, *time.Time, error) {
	originRows, err := source.Query(`
		SELECT origin_id FROM transfer_accounts
		UNION SELECT origin_id FROM transfer_rows
		ORDER BY origin_id`)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("store.ImportData: inspect origins: %w", err)
	}
	var origins []string
	for originRows.Next() {
		var origin string
		if err := originRows.Scan(&origin); err != nil {
			originRows.Close()
			return nil, nil, nil, fmt.Errorf("store.ImportData: scan origin: %w", err)
		}
		origins = append(origins, origin)
	}
	if err := originRows.Close(); err != nil {
		return nil, nil, nil, err
	}

	rows, err := source.Query(`SELECT payload_json FROM transfer_rows`)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("store.ImportData: inspect date span: %w", err)
	}
	dateFields := map[string]bool{
		"captured_at": true, "hour_start": true, "first_captured_at": true,
		"last_captured_at": true, "observed_at": true, "started_at": true,
		"ended_at": true, "cycle_start": true, "cycle_end": true,
	}
	var earliest, latest *time.Time
	for rows.Next() {
		var encoded string
		if err := rows.Scan(&encoded); err != nil {
			rows.Close()
			return nil, nil, nil, fmt.Errorf("store.ImportData: scan date span: %w", err)
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(encoded), &payload); err != nil {
			rows.Close()
			return nil, nil, nil, fmt.Errorf("store.ImportData: decode date span: %w", err)
		}
		for field, value := range payload {
			if !dateFields[field] {
				continue
			}
			text, ok := value.(string)
			if !ok || text == "" {
				continue
			}
			parsed, err := time.Parse(time.RFC3339Nano, text)
			if err != nil {
				continue
			}
			parsed = parsed.UTC()
			if earliest == nil || parsed.Before(*earliest) {
				copy := parsed
				earliest = &copy
			}
			if latest == nil || parsed.After(*latest) {
				copy := parsed
				latest = &copy
			}
		}
	}
	if err := rows.Close(); err != nil {
		return nil, nil, nil, err
	}
	return origins, earliest, latest, nil
}

func importTransferTable(tx *sql.Tx, source *sql.DB, table transferTable, accountMap map[string]string, localInstallationID string, usageOverlap transferUsageOverlap, summary *ImportSummary) error {
	rows, err := source.Query(`
		SELECT origin_id, origin_record_id, payload_json,
		       parent_origin_id, parent_origin_record_id, account_origin_id, account_origin_record_id
		FROM transfer_rows WHERE table_name = ? ORDER BY origin_id, origin_record_id
	`, table.name)
	if err != nil {
		return fmt.Errorf("store.ImportData: query %s: %w", table.name, err)
	}
	defer rows.Close()
	for rows.Next() {
		var originID, originRecordID, payloadJSON string
		var parentOriginID, parentRecordID, accountOriginID, accountRecordID sql.NullString
		if err := rows.Scan(&originID, &originRecordID, &payloadJSON, &parentOriginID, &parentRecordID, &accountOriginID, &accountRecordID); err != nil {
			return fmt.Errorf("store.ImportData: scan %s: %w", table.name, err)
		}
		origin := transferOrigin{OriginID: originID, OriginRecordID: originRecordID}
		payload, err := decodeTransferPayload(payloadJSON)
		if err != nil {
			return fmt.Errorf("store.ImportData: decode %s %s: %w", table.name, originRecordID, err)
		}
		if table.name == "api_integration_usage_events" {
			fingerprint, ok := payload["fingerprint"].(string)
			decoded, err := hex.DecodeString(fingerprint)
			if !ok || err != nil || len(decoded) != sha256.Size || fingerprint != strings.ToLower(fingerprint) {
				return fmt.Errorf("store.ImportData: invalid usage fingerprint")
			}
		}
		if table.name == "api_integration_usage_hourly" {
			scope, ok := payload["origin_scope"].(string)
			if !ok || scope == "" {
				return fmt.Errorf("store.ImportData: invalid hourly origin scope")
			}
			if scope == "local" && origin.OriginID != localInstallationID {
				payload["origin_scope"] = origin.OriginID
			}
		}
		if localID, ok, err := findImportedLocalID(tx, table.name, origin, localInstallationID); err != nil {
			return err
		} else if ok {
			if table.name == "api_integration_usage_events" {
				updated, err := canonicalizeImportedUsageEvent(tx, localID, origin, localInstallationID, payload)
				if err != nil {
					return err
				}
				if updated {
					incrementImportSummary(summary, table.name, "updated")
				} else {
					incrementImportSummary(summary, table.name, "skipped")
				}
				continue
			}
			if table.name == "api_integration_usage_hourly" {
				if err := verifyImportedHourlyUsage(tx, table.columns, localID, payload); err != nil {
					return err
				}
				hour, _ := payload["hour_start"].(string)
				usageOverlap.importedHourlyRows[origin] = transferHourlyRow{localID: localID, hourStart: hour}
			}
			if table.mutable {
				updated, err := mergeMutableTransferRow(tx, table, localID, payload)
				if err != nil {
					return err
				}
				if updated {
					incrementImportSummary(summary, table.name, "updated")
				} else {
					incrementImportSummary(summary, table.name, "skipped")
				}
			} else {
				incrementImportSummary(summary, table.name, "skipped")
			}
			continue
		}
		if table.name == "api_integration_usage_hourly" {
			hour, _ := payload["hour_start"].(string)
			_, exact := usageOverlap.retainedHourlyRows[origin]
			_, legacy := usageOverlap.legacyRetainedHours[hour]
			if exact || legacy {
				return fmt.Errorf("store.ImportData: hourly history may cover already-compacted usage; reconcile the source archive before importing")
			}
		}
		// Meter observations also arrive through live usage telemetry. Match their
		// natural key and preserve the first observation, just like live insertion.
		if table.name == "subscription_meter_observations" {
			var liveID int64
			err := tx.QueryRow(`SELECT id FROM subscription_meter_observations WHERE provider=? AND account_name=? AND plan=? AND quota=? AND captured_at=?`, payload["provider"], payload["account_name"], payload["plan"], payload["quota"], payload["captured_at"]).Scan(&liveID)
			if err == nil {
				if err := recordImportedOrigin(tx, table.name, strconv.FormatInt(liveID, 10), origin); err != nil {
					return err
				}
				incrementImportSummary(summary, table.name, "skipped")
				continue
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		// Live collectors and portable history can contain the same stable event.
		// Reuse its fingerprint before adding an import namespace.
		if table.name == "api_integration_usage_events" {
			var liveID int64
			err := tx.QueryRow(`SELECT id FROM api_integration_usage_events WHERE fingerprint=?`, payload["fingerprint"]).Scan(&liveID)
			if err == nil {
				if err := validateImportedUsageIdentity(tx, strconv.FormatInt(liveID, 10), payload); err != nil {
					return err
				}
				if err := recordImportedOrigin(tx, table.name, strconv.FormatInt(liveID, 10), origin); err != nil {
					return err
				}
				updated, err := fillImportedUsageCost(tx, strconv.FormatInt(liveID, 10), payload)
				if err != nil {
					return err
				}
				if updated {
					incrementImportSummary(summary, table.name, "updated")
				} else {
					incrementImportSummary(summary, table.name, "skipped")
				}
				continue
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		columns := make([]string, 0, len(table.columns)+1)
		values := make([]any, 0, len(table.columns)+1)
		if table.textID {
			columns = append(columns, table.id)
			values = append(values, importedTextID(origin))
		}
		for _, column := range table.columns {
			switch column {
			case table.parentColumn:
				if !parentOriginID.Valid || !parentRecordID.Valid {
					return fmt.Errorf("store.ImportData: %s %s missing parent provenance", table.name, originRecordID)
				}
				parentID, ok, err := findImportedLocalID(tx, table.parentTable, transferOrigin{OriginID: parentOriginID.String, OriginRecordID: parentRecordID.String}, localInstallationID)
				if err != nil {
					return err
				}
				if !ok {
					return fmt.Errorf("store.ImportData: %s %s parent not found", table.name, originRecordID)
				}
				columns = append(columns, column)
				values = append(values, parentID)
			case table.accountColumn:
				if !accountOriginID.Valid || !accountRecordID.Valid {
					return fmt.Errorf("store.ImportData: %s %s missing account provenance", table.name, originRecordID)
				}
				accountID, ok := accountMap[transferOriginKey(transferOrigin{OriginID: accountOriginID.String, OriginRecordID: accountRecordID.String})]
				if !ok {
					return fmt.Errorf("store.ImportData: %s %s account not found", table.name, originRecordID)
				}
				columns = append(columns, column)
				values = append(values, accountID)
			default:
				value, ok := payload[column]
				if !ok {
					if table.name == "api_integration_usage_hourly" && isAddedHourlyTransferColumn(column) {
						continue // Older archives use the database defaults for these fields.
					}
					return fmt.Errorf("store.ImportData: %s %s missing column %s", table.name, originRecordID, column)
				}
				columns = append(columns, column)
				values = append(values, value)
			}
		}
		if table.name == "api_integration_usage_events" {
			namespaceAPIIntegrationPayload(payload, origin)
			fingerprint, ok := payload["fingerprint"].(string)
			if !ok || fingerprint == "" {
				return fmt.Errorf("store.ImportData: invalid usage fingerprint")
			}
			legacyFingerprint := sha256.Sum256([]byte(origin.OriginID + ":" + fingerprint))
			var compacted int
			if err := tx.QueryRow(`SELECT COUNT(*) FROM api_integration_usage_compacted_fingerprints WHERE fingerprint IN (?,?)`, payload["fingerprint"], hex.EncodeToString(legacyFingerprint[:])).Scan(&compacted); err != nil {
				return err
			}
			if compacted > 0 {
				usageOverlap.compactedOrigins[origin] = struct{}{}
				incrementImportSummary(summary, table.name, "skipped")
				continue
			}
			for index, column := range columns {
				if column == "fingerprint" || column == "source_path" {
					values[index] = payload[column]
				}
			}
			event := &apiintegrations.UsageEvent{
				PromptTokens:     transferInteger(payload["prompt_tokens"]),
				CompletionTokens: transferInteger(payload["completion_tokens"]),
			}
			if metadataJSON, ok := payload["metadata_json"].(string); ok {
				event.MetadataJSON = metadataJSON
			}
			metadata, storedMetadataJSON := normalizedAPIIntegrationMetadata(event)
			for index, column := range columns {
				if column == "metadata_json" {
					values[index] = storedMetadataJSON
				}
			}
			columns = append(
				columns,
				"session_id",
				"reasoning_effort",
				"mode",
				"speed_mode",
				"input_tokens",
				"cached_input_tokens",
				"cache_creation_input_tokens",
				"output_tokens",
				"reasoning_output_tokens",
			)
			values = append(
				values,
				metadata.SessionID,
				metadata.ReasoningEffort,
				metadata.Mode,
				metadata.SpeedMode,
				normalizedTokenValue(metadata.InputTokens, event.PromptTokens),
				normalizedTokenValue(metadata.CachedInputTokens, 0),
				normalizedTokenValue(metadata.CacheCreationInputTokens, 0),
				normalizedTokenValue(metadata.OutputTokens, event.CompletionTokens),
				normalizedTokenValue(metadata.ReasoningOutputTokens, 0),
			)
		}
		placeholders := strings.TrimRight(strings.Repeat("?,", len(columns)), ",")
		query := fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", table.name, strings.Join(columns, ","), placeholders)
		result, err := tx.Exec(query, values...)
		if err != nil {
			return fmt.Errorf("store.ImportData: insert %s %s: %w", table.name, originRecordID, err)
		}
		localID := ""
		if table.textID {
			localID = values[0].(string)
		} else {
			insertedID, err := result.LastInsertId()
			if err != nil {
				return fmt.Errorf("store.ImportData: local ID %s %s: %w", table.name, originRecordID, err)
			}
			localID = strconv.FormatInt(insertedID, 10)
		}
		if err := recordImportedOrigin(tx, table.name, localID, origin); err != nil {
			return err
		}
		if table.name == "api_integration_usage_hourly" {
			hour, _ := payload["hour_start"].(string)
			usageOverlap.importedHourlyRows[origin] = transferHourlyRow{localID: localID, hourStart: hour}
		}
		incrementImportSummary(summary, table.name, "inserted")
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("store.ImportData: iterate %s: %w", table.name, err)
	}
	return nil
}

func isAddedHourlyTransferColumn(column string) bool {
	switch column {
	case "priced_requests", "unpriced_tokens", "cache_creation_1h_input_tokens", "source_device", "subscription_plan", "speed_source", "detail_kind":
		return true
	default:
		return false
	}
}

func verifyImportedHourlyUsage(tx *sql.Tx, columns []string, localID string, payload map[string]any) error {
	conditions := []string{"id=?"}
	args := []any{localID}
	for _, column := range columns {
		value, ok := payload[column]
		if !ok {
			if isAddedHourlyTransferColumn(column) {
				continue
			}
			return fmt.Errorf("store.ImportData: hourly usage missing column %s", column)
		}
		conditions = append(conditions, column+" IS ?")
		args = append(args, value)
	}
	var matches bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM api_integration_usage_hourly WHERE "+strings.Join(conditions, " AND ")+")", args...).Scan(&matches); err != nil {
		return err
	}
	if !matches {
		return fmt.Errorf("store.ImportData: hourly usage changed since it was imported; reconcile the source archive before importing")
	}
	return nil
}

func mergeMutableTransferRow(tx *sql.Tx, table transferTable, localID string, payload map[string]any) (bool, error) {
	terminalFields := []string{"ended_at", "cycle_end", "next_reset", "resets_at", "reset_date", "reset_time", "reset_at"}
	maximumFields := []string{
		"max_sub_requests", "max_search_requests", "max_tool_requests", "snapshot_count",
		"peak_requests", "peak_value", "peak_utilization", "peak_used", "peak_usage", "total_delta",
	}
	allowed := make(map[string]bool, len(table.columns))
	for _, column := range table.columns {
		allowed[column] = true
	}
	setClauses := make([]string, 0)
	args := make([]any, 0)
	for _, field := range terminalFields {
		value, ok := payload[field]
		if !ok || !allowed[field] {
			continue
		}
		setClauses = append(setClauses, fmt.Sprintf(`%s = CASE
			WHEN ? IS NULL OR ? = '' THEN %s
			WHEN %s IS NULL OR %s = '' OR ? > %s THEN ?
			ELSE %s END`, field, field, field, field, field, field))
		args = append(args, value, value, value, value)
	}
	for _, field := range maximumFields {
		value, ok := payload[field]
		if !ok || !allowed[field] || value == nil {
			continue
		}
		setClauses = append(setClauses, fmt.Sprintf(`%s = MAX(%s, ?)`, field, field))
		args = append(args, value)
	}
	if len(setClauses) == 0 {
		return false, nil
	}
	before, err := mutableTransferValues(tx, table, localID, terminalFields, maximumFields)
	if err != nil {
		return false, err
	}
	args = append(args, localID)
	query := fmt.Sprintf(`UPDATE %s SET %s WHERE %s = ?`, table.name, strings.Join(setClauses, ", "), table.id)
	if _, err := tx.Exec(query, args...); err != nil {
		return false, fmt.Errorf("store.ImportData: merge %s %s: %w", table.name, localID, err)
	}
	after, err := mutableTransferValues(tx, table, localID, terminalFields, maximumFields)
	if err != nil {
		return false, err
	}
	return !reflect.DeepEqual(before, after), nil
}

func mutableTransferValues(tx *sql.Tx, table transferTable, localID string, fieldGroups ...[]string) ([]any, error) {
	allowed := make(map[string]bool, len(table.columns))
	for _, column := range table.columns {
		allowed[column] = true
	}
	fields := make([]string, 0)
	for _, group := range fieldGroups {
		for _, field := range group {
			if allowed[field] {
				fields = append(fields, field)
			}
		}
	}
	if len(fields) == 0 {
		return nil, nil
	}
	values := make([]any, len(fields))
	destinations := make([]any, len(fields))
	for index := range values {
		destinations[index] = &values[index]
	}
	query := fmt.Sprintf("SELECT %s FROM %s WHERE %s = ?", strings.Join(fields, ","), table.name, table.id)
	if err := tx.QueryRow(query, localID).Scan(destinations...); err != nil {
		return nil, fmt.Errorf("store.ImportData: read mutable %s %s: %w", table.name, localID, err)
	}
	for index := range values {
		values[index] = normalizeSQLValue(values[index])
	}
	return values, nil
}

func importTransferSettings(tx *sql.Tx, source *sql.DB, summary *ImportSummary) error {
	rows, err := source.Query(`SELECT key, value FROM transfer_settings ORDER BY key`)
	if err != nil {
		return fmt.Errorf("store.ImportData: query settings: %w", err)
	}
	defer rows.Close()
	allowed := make(map[string]bool, len(transferSettingKeys))
	for _, key := range transferSettingKeys {
		allowed[key] = true
	}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return fmt.Errorf("store.ImportData: scan setting: %w", err)
		}
		if !allowed[key] {
			return fmt.Errorf("store.ImportData: unsupported setting %q", key)
		}
		sanitized, ok := sanitizeTransferSetting(key, value)
		if !ok {
			return fmt.Errorf("store.ImportData: invalid setting %q", key)
		}
		var exists int
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM settings WHERE key = ?)`, key).Scan(&exists); err != nil {
			return fmt.Errorf("store.ImportData: check setting %s: %w", key, err)
		}
		if exists != 0 {
			incrementImportSummary(summary, "settings", "skipped")
			continue
		}
		if _, err := tx.Exec(`INSERT INTO settings (key, value) VALUES (?, ?)`, key, sanitized); err != nil {
			return fmt.Errorf("store.ImportData: insert setting %s: %w", key, err)
		}
		incrementImportSummary(summary, "settings", "inserted")
	}
	return rows.Err()
}

func importCentralTransferMetadata(tx *sql.Tx, source *sql.DB, localInstallationID, originID string, compactedUsageOrigins map[transferOrigin]struct{}, summary *ImportSummary) error {
	deviceRows, err := source.Query(`SELECT device_id, name, platform, created_at, revoked_at FROM transfer_devices ORDER BY created_at, device_id`)
	if err != nil {
		return fmt.Errorf("store.ImportData: query devices: %w", err)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for deviceRows.Next() {
		var deviceID, name, platform, created string
		var sourceRevoked sql.NullString
		if err := deviceRows.Scan(&deviceID, &name, &platform, &created, &sourceRevoked); err != nil {
			deviceRows.Close()
			return err
		}
		if err := ingest.ValidateDeviceID(deviceID); err != nil {
			deviceRows.Close()
			return fmt.Errorf("store.ImportData: invalid device ID")
		}
		var existingName, existingPlatform string
		err := tx.QueryRow(`SELECT name, platform FROM devices WHERE device_id = ?`, deviceID).Scan(&existingName, &existingPlatform)
		if err == nil {
			if existingName != name || existingPlatform != platform {
				deviceRows.Close()
				return fmt.Errorf("store.ImportData: conflicting device identity %s", deviceID)
			}
			incrementImportSummary(summary, "devices", "skipped")
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			deviceRows.Close()
			return err
		}
		digest := sha256.Sum256([]byte("onwatch-imported-device:" + originID + ":" + deviceID))
		revoked := now
		if sourceRevoked.Valid && sourceRevoked.String != "" {
			revoked = sourceRevoked.String
		}
		if _, err := tx.Exec(`INSERT INTO devices(device_id, name, token_digest, platform, created_at, revoked_at, desired_config_json) VALUES(?, ?, ?, ?, ?, ?, '{"revision":0}')`, deviceID, name, digest[:], platform, created, revoked); err != nil {
			deviceRows.Close()
			return fmt.Errorf("store.ImportData: insert device %s: %w", deviceID, err)
		}
		incrementImportSummary(summary, "devices", "inserted")
	}
	if err := deviceRows.Close(); err != nil {
		return err
	}

	provenanceRows, err := source.Query(`SELECT target_table, target_origin_id, target_origin_record_id, device_id, event_id, observed_at FROM transfer_observation_provenance ORDER BY device_id, event_id`)
	if err != nil {
		return fmt.Errorf("store.ImportData: query observation provenance: %w", err)
	}
	for provenanceRows.Next() {
		var table, targetOriginID, targetRecordID, deviceID, eventID, observed string
		if err := provenanceRows.Scan(&table, &targetOriginID, &targetRecordID, &deviceID, &eventID, &observed); err != nil {
			provenanceRows.Close()
			return err
		}
		if table != "api_integration_usage_events" && table != "central_quota_snapshots" {
			provenanceRows.Close()
			return fmt.Errorf("store.ImportData: unsupported provenance table %q", table)
		}
		origin := transferOrigin{OriginID: targetOriginID, OriginRecordID: targetRecordID}
		if _, compacted := compactedUsageOrigins[origin]; table == "api_integration_usage_events" && compacted {
			incrementImportSummary(summary, "observation_provenance", "skipped")
			continue
		}
		localID, found, err := findImportedLocalID(tx, table, origin, localInstallationID)
		if err != nil || !found {
			provenanceRows.Close()
			if err != nil {
				return err
			}
			return fmt.Errorf("store.ImportData: provenance target not found")
		}
		result, err := tx.Exec(`INSERT OR IGNORE INTO observation_provenance(target_table, target_record_id, device_id, event_id, observed_at) VALUES(?, ?, ?, ?, ?)`, table, localID, deviceID, eventID, observed)
		if err != nil {
			provenanceRows.Close()
			return err
		}
		if changed, _ := result.RowsAffected(); changed == 1 {
			incrementImportSummary(summary, "observation_provenance", "inserted")
		} else {
			incrementImportSummary(summary, "observation_provenance", "skipped")
		}
	}
	if err := provenanceRows.Close(); err != nil {
		return err
	}

	ownerRows, err := source.Query(`SELECT origin_record_id, provider, external_account_id, owner_kind, device_id, effective_at, ended_at FROM transfer_poll_owners ORDER BY origin_record_id`)
	if err != nil {
		return fmt.Errorf("store.ImportData: query poll ownership: %w", err)
	}
	defer ownerRows.Close()
	for ownerRows.Next() {
		var recordID, provider, externalID, ownerKind, effective string
		var deviceID, ended sql.NullString
		if err := ownerRows.Scan(&recordID, &provider, &externalID, &ownerKind, &deviceID, &effective, &ended); err != nil {
			return err
		}
		origin := transferOrigin{OriginID: originID, OriginRecordID: recordID}
		if _, found, err := findImportedLocalID(tx, "provider_poll_owners", origin, localInstallationID); err != nil {
			return err
		} else if found {
			incrementImportSummary(summary, "provider_poll_owners", "skipped")
			continue
		}
		endedAt := now
		if ended.Valid && ended.String != "" {
			endedAt = ended.String
		}
		result, err := tx.Exec(`INSERT INTO provider_poll_owners(provider, external_account_id, owner_kind, device_id, effective_at, ended_at) VALUES(?, ?, ?, ?, ?, ?)`, provider, externalID, ownerKind, nullableStringValue(deviceID), effective, endedAt)
		if err != nil {
			return err
		}
		id, err := result.LastInsertId()
		if err != nil {
			return err
		}
		if err := recordImportedOrigin(tx, "provider_poll_owners", strconv.FormatInt(id, 10), origin); err != nil {
			return err
		}
		incrementImportSummary(summary, "provider_poll_owners", "inserted")
	}
	return ownerRows.Err()
}

func decodeTransferPayload(value string) (map[string]any, error) {
	decoder := json.NewDecoder(strings.NewReader(value))
	decoder.UseNumber()
	var payload map[string]any
	if err := decoder.Decode(&payload); err != nil {
		return nil, err
	}
	for key, raw := range payload {
		if number, ok := raw.(json.Number); ok {
			if integer, err := number.Int64(); err == nil {
				payload[key] = integer
			} else if decimal, err := number.Float64(); err == nil {
				payload[key] = decimal
			} else {
				return nil, fmt.Errorf("invalid number for %s", key)
			}
		}
	}
	return payload, nil
}

func namespaceAPIIntegrationPayload(payload map[string]any, origin transferOrigin) {
	// The source fingerprint already identifies the event. Changing it here
	// prevents a later live collector replay from recognizing imported history.
	sourcePath, _ := payload["source_path"].(string)
	shortOrigin := origin.OriginID
	if len(shortOrigin) > 8 {
		shortOrigin = shortOrigin[:8]
	}
	payload["source_path"] = "import:" + shortOrigin + "/" + filepath.Base(sourcePath)
}

// Source paths, pricing and optional descriptive metadata can change in transit.
// Account, request and token identity must agree before two stored rows merge.
func validateImportedUsageIdentity(tx *sql.Tx, localID string, payload map[string]any) error {
	columns := []string{"captured_at", "integration_name", "provider", "account_name", "model", "request_id", "prompt_tokens", "completion_tokens", "total_tokens", "input_tokens", "cached_input_tokens", "cache_creation_input_tokens", "output_tokens", "reasoning_output_tokens", "metadata_json"}
	metadataJSON, _ := payload["metadata_json"].(string)
	metadata, _ := normalizedAPIIntegrationMetadata(&apiintegrations.UsageEvent{MetadataJSON: metadataJSON})
	expected := make(map[string]any, len(columns))
	for _, column := range columns {
		expected[column] = payload[column]
	}
	expected["input_tokens"] = int64(normalizedTokenValue(metadata.InputTokens, transferInteger(payload["prompt_tokens"])))
	expected["cached_input_tokens"] = int64(normalizedTokenValue(metadata.CachedInputTokens, 0))
	expected["cache_creation_input_tokens"] = int64(normalizedTokenValue(metadata.CacheCreationInputTokens, 0))
	expected["output_tokens"] = int64(normalizedTokenValue(metadata.OutputTokens, transferInteger(payload["completion_tokens"])))
	expected["reasoning_output_tokens"] = int64(normalizedTokenValue(metadata.ReasoningOutputTokens, 0))
	values := make([]any, len(columns))
	dest := make([]any, len(columns))
	for i := range values {
		dest[i] = &values[i]
	}
	if err := tx.QueryRow(`SELECT `+strings.Join(columns, ",")+` FROM api_integration_usage_events WHERE id=?`, localID).Scan(dest...); err != nil {
		return err
	}
	for i, column := range columns {
		if column == "metadata_json" {
			// The one-hour cache token count has no normalized column. Other
			// metadata remains enrichable and must not define event identity.
			var actual, wanted struct {
				CacheCreation1h int64 `json:"cache_creation_1h_input_tokens"`
			}
			actualJSON, wantedJSON := sqlValueString(values[i]), sqlValueString(expected[column])
			if actualJSON == "" {
				actualJSON = "{}"
			}
			if wantedJSON == "" {
				wantedJSON = "{}"
			}
			if json.Unmarshal([]byte(actualJSON), &actual) == nil && json.Unmarshal([]byte(wantedJSON), &wanted) == nil && actual == wanted {
				continue
			}
		} else if column == "captured_at" {
			actualTime, actualErr := time.Parse(time.RFC3339Nano, sqlValueString(values[i]))
			expectedTime, expectedErr := time.Parse(time.RFC3339Nano, sqlValueString(expected[column]))
			if actualErr == nil && expectedErr == nil && actualTime.Equal(expectedTime) {
				continue
			}
		} else if reflect.DeepEqual(values[i], expected[column]) {
			continue
		}
		return fmt.Errorf("store.ImportData: usage fingerprint identity conflict in %s", column)
	}
	return nil
}

func fillImportedUsageCost(tx *sql.Tx, localID string, payload map[string]any) (bool, error) {
	result, err := tx.Exec(`UPDATE api_integration_usage_events SET cost_usd=? WHERE id=? AND cost_usd IS NULL AND ? IS NOT NULL`, payload["cost_usd"], localID, payload["cost_usd"])
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count > 0, err
}

func canonicalizeImportedUsageEvent(tx *sql.Tx, localID string, origin transferOrigin, localInstallationID string, payload map[string]any) (bool, error) {
	fingerprint, _ := payload["fingerprint"].(string)
	legacy := sha256.Sum256([]byte(origin.OriginID + ":" + fingerprint))
	var current string
	if err := tx.QueryRow(`SELECT fingerprint FROM api_integration_usage_events WHERE id=?`, localID).Scan(&current); err != nil {
		return false, err
	}
	if err := validateImportedUsageIdentity(tx, localID, payload); err != nil {
		return false, err
	}
	// Only rewrite the exact legacy alias proven by this source archive.
	if current != hex.EncodeToString(legacy[:]) {
		return fillImportedUsageCost(tx, localID, payload)
	}
	if _, err := fillImportedUsageCost(tx, localID, payload); err != nil {
		return false, err
	}
	var canonicalID string
	err := tx.QueryRow(`SELECT CAST(id AS TEXT) FROM api_integration_usage_events WHERE fingerprint=?`, fingerprint).Scan(&canonicalID)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = tx.Exec(`UPDATE api_integration_usage_events SET fingerprint=? WHERE id=?`, fingerprint, localID)
		return err == nil, err
	}
	if err != nil {
		return false, err
	}
	if err := validateImportedUsageIdentity(tx, canonicalID, payload); err != nil {
		return false, err
	}
	// Export also gives every otherwise-local row an implicit installation/ID
	// identity. Retain that identity before deleting the duplicate row.
	var implicitTarget string
	err = tx.QueryRow(`SELECT local_record_id FROM data_transfer_records WHERE table_name='api_integration_usage_events' AND origin_id=? AND origin_record_id=?`, localInstallationID, localID).Scan(&implicitTarget)
	if errors.Is(err, sql.ErrNoRows) {
		err = recordImportedOrigin(tx, "api_integration_usage_events", localID, transferOrigin{OriginID: localInstallationID, OriginRecordID: localID})
	} else if err == nil && implicitTarget != localID {
		err = fmt.Errorf("store.ImportData: conflicting local usage origin")
	}
	if err != nil {
		return false, err
	}
	// Preserve every receipt and origin while collapsing the proven duplicate.
	for _, query := range []string{
		`UPDATE data_transfer_records SET local_record_id=? WHERE table_name='api_integration_usage_events' AND local_record_id=?`,
		`UPDATE observation_provenance SET target_record_id=? WHERE target_table='api_integration_usage_events' AND target_record_id=?`,
		`UPDATE ingest_receipts SET target_record_id=? WHERE target_table='api_integration_usage_events' AND target_record_id=?`,
	} {
		if _, err := tx.Exec(query, canonicalID, localID); err != nil {
			return false, err
		}
	}
	if _, err := tx.Exec(`UPDATE api_integration_usage_events SET cost_usd=COALESCE(cost_usd,(SELECT cost_usd FROM api_integration_usage_events WHERE id=?)) WHERE id=?`, localID, canonicalID); err != nil {
		return false, err
	}
	_, err = tx.Exec(`DELETE FROM api_integration_usage_events WHERE id=?`, localID)
	return err == nil, err
}

func transferInteger(value any) int {
	switch typed := value.(type) {
	case int:
		return typed
	case int64:
		return int(typed)
	case float64:
		return int(typed)
	case json.Number:
		parsed, _ := strconv.Atoi(typed.String())
		return parsed
	case string:
		parsed, _ := strconv.Atoi(typed)
		return parsed
	default:
		return 0
	}
}

func importedTextID(origin transferOrigin) string {
	hash := sha256.Sum256([]byte(origin.OriginID + ":" + origin.OriginRecordID))
	return "import-" + hex.EncodeToString(hash[:16])
}

func transferOriginKey(origin transferOrigin) string {
	return origin.OriginID + "\x00" + origin.OriginRecordID
}

func incrementImportSummary(summary *ImportSummary, table, field string) {
	row := summary.Tables[table]
	switch field {
	case "inserted":
		row.Inserted++
		summary.Total.Inserted++
	case "updated":
		row.Updated++
		summary.Total.Updated++
	case "skipped":
		row.Skipped++
		summary.Total.Skipped++
	}
	summary.Tables[table] = row
}

func emptyStringAsNil(value string) any {
	if value == "" {
		return nil
	}
	return value
}
