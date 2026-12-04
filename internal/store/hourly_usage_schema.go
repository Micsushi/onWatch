package store

const apiIntegrationHourlyTable = `		CREATE TABLE IF NOT EXISTS api_integration_usage_hourly (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			origin_scope TEXT NOT NULL DEFAULT 'local',
			hour_start TEXT NOT NULL,
			integration_name TEXT NOT NULL,
			provider TEXT NOT NULL,
			account_name TEXT NOT NULL,
			model TEXT NOT NULL,
			reasoning_effort TEXT NOT NULL,
			mode TEXT NOT NULL,
			speed_mode TEXT NOT NULL,
			request_count INTEGER NOT NULL,
			prompt_tokens INTEGER NOT NULL,
			completion_tokens INTEGER NOT NULL,
			total_tokens INTEGER NOT NULL,
			input_tokens INTEGER NOT NULL,
			cached_input_tokens INTEGER NOT NULL,
			cache_creation_input_tokens INTEGER NOT NULL,
			output_tokens INTEGER NOT NULL,
			reasoning_output_tokens INTEGER NOT NULL,
			total_cost_usd REAL NOT NULL,
			first_captured_at TEXT NOT NULL,
			last_captured_at TEXT NOT NULL,
			priced_requests INTEGER NOT NULL DEFAULT 0,
			unpriced_tokens INTEGER NOT NULL DEFAULT 0,
			cache_creation_1h_input_tokens INTEGER,
			source_device TEXT NOT NULL DEFAULT '',
			subscription_plan TEXT NOT NULL DEFAULT '',
			speed_source TEXT NOT NULL DEFAULT '',
			detail_kind TEXT NOT NULL DEFAULT '',
			UNIQUE (
				origin_scope, hour_start, integration_name, provider, account_name,
				model, reasoning_effort, mode, speed_mode, source_device, subscription_plan, speed_source, detail_kind
			)
		);
`
const apiIntegrationHourlyIndexes = `		CREATE INDEX IF NOT EXISTS idx_api_integration_usage_hourly_range
			ON api_integration_usage_hourly(hour_start, integration_name);
		CREATE INDEX IF NOT EXISTS idx_api_integration_usage_hourly_range_time
			ON api_integration_usage_hourly(hour_start, last_captured_at COLLATE ONWATCH_RFC3339);

`

func (s *Store) migrateAPIIntegrationHourlyBreakdown() error {
	var current bool
	if err := s.db.QueryRow(`SELECT EXISTS (
        SELECT 1 FROM pragma_table_info('api_integration_usage_hourly') WHERE name = 'source_device'
    )`).Scan(&current); err != nil || current {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	const legacyColumns = `id, origin_scope, hour_start, integration_name, provider, account_name,
        model, reasoning_effort, mode, speed_mode, request_count, prompt_tokens, completion_tokens,
        total_tokens, input_tokens, cached_input_tokens, cache_creation_input_tokens, output_tokens,
        reasoning_output_tokens, total_cost_usd, first_captured_at, last_captured_at`
	if _, err := tx.Exec(`
        ALTER TABLE api_integration_usage_hourly RENAME TO api_integration_usage_hourly_legacy;
    ` + apiIntegrationHourlyTable + `
        INSERT INTO api_integration_usage_hourly (` + legacyColumns + `)
            SELECT ` + legacyColumns + ` FROM api_integration_usage_hourly_legacy;
        DROP TABLE api_integration_usage_hourly_legacy;
    ` + apiIntegrationHourlyIndexes); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) ensureCompactedUsageHourlyID() error {
	var exists bool
	if err := s.db.QueryRow(`SELECT EXISTS (
		SELECT 1 FROM pragma_table_info('api_integration_usage_compacted_fingerprints') WHERE name = 'hourly_id'
	)`).Scan(&exists); err != nil || exists {
		return err
	}
	_, err := s.db.Exec(`ALTER TABLE api_integration_usage_compacted_fingerprints ADD COLUMN hourly_id INTEGER`)
	return err
}
