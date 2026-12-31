// Package repository pkg/repository/postgres.go
package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/lib/pq"
)

const NULL = "null"

type PostgresRepository struct {
	db     *sql.DB
	config *Config
}

func (ps *PostgresRepository) ListNonLinkedExecutions(ctx context.Context, executionFilter *ExecutionFilter, linkedExecutionFilter *LinkedExecutionFilter) ([]*ExecutionRecord, error) {
	// TODO implement me
	panic("implement me")
}

// PostgresConfig extends Config with PostgreSQL-specific options
type PostgresConfig struct {
	MaxOpenConns     int
	MaxIdleConns     int
	ConnMaxLifetime  time.Duration
	ConnMaxIdleTime  time.Duration
	EnableWAL        bool   // Write-Ahead Logging
	StatementTimeout string // e.g., "30s"
	SearchPath       string // Schema search path
}

// NewPostgresRepository creates a new PostgreSQL repository repository
func NewPostgresRepository(config *Config) (*PostgresRepository, error) {
	if config.ConnectionURL == "" {
		return nil, errors.New("connection URL is required for PostgreSQL repository")
	}

	db, err := sql.Open("postgres", config.ConnectionURL)
	if err != nil {
		return nil, fmt.Errorf("failed to open postgres connection: %w", err)
	}

	// Parse PostgreSQL-specific configuration
	pgConfig := parsePostgresConfig(config.Options)

	// Configure connection pool
	db.SetMaxOpenConns(pgConfig.MaxOpenConns)
	db.SetMaxIdleConns(pgConfig.MaxIdleConns)
	db.SetConnMaxLifetime(pgConfig.ConnMaxLifetime)
	db.SetConnMaxIdleTime(pgConfig.ConnMaxIdleTime)

	strategy := &PostgresRepository{
		db:     db,
		config: config,
	}

	return strategy, nil
}

// parsePostgresConfig extracts PostgreSQL-specific options
func parsePostgresConfig(options map[string]interface{}) *PostgresConfig {
	config := &PostgresConfig{
		MaxOpenConns:     25,
		MaxIdleConns:     5,
		ConnMaxLifetime:  5 * time.Minute,
		ConnMaxIdleTime:  5 * time.Minute,
		EnableWAL:        true,
		StatementTimeout: "30s",
		SearchPath:       "public",
	}

	if options == nil {
		return config
	}

	if v, ok := options["max_open_conns"].(int); ok {
		config.MaxOpenConns = v
	}
	if v, ok := options["max_idle_conns"].(int); ok {
		config.MaxIdleConns = v
	}
	if v, ok := options["conn_max_lifetime"].(time.Duration); ok {
		config.ConnMaxLifetime = v
	}
	if v, ok := options["conn_max_idle_time"].(time.Duration); ok {
		config.ConnMaxIdleTime = v
	}
	if v, ok := options["enable_wal"].(bool); ok {
		config.EnableWAL = v
	}
	if v, ok := options["statement_timeout"].(string); ok {
		config.StatementTimeout = v
	}
	if v, ok := options["search_path"].(string); ok {
		config.SearchPath = v
	}

	return config
}

// Initialize creates the necessary database schema with optimizations
func (ps *PostgresRepository) Initialize(ctx context.Context) error {
	// Set statement timeout for DDL operations
	pgConfig := parsePostgresConfig(ps.config.Options)

	_, err := ps.db.ExecContext(ctx, fmt.Sprintf("SET statement_timeout = '%s'", pgConfig.StatementTimeout))
	if err != nil {
		return fmt.Errorf("failed to set statement timeout: %w", err)
	}

	// Create search path if specified
	if pgConfig.SearchPath != "public" && pgConfig.SearchPath != "" {
		schemaQuery := fmt.Sprintf("CREATE SCHEMA IF NOT EXISTS %s", pgConfig.SearchPath)
		if _, err := ps.db.ExecContext(ctx, schemaQuery); err != nil {
			return fmt.Errorf("failed to create schema: %w", err)
		}

		// Set search path
		setPathQuery := fmt.Sprintf("SET search_path TO %s", pgConfig.SearchPath)
		if _, err := ps.db.ExecContext(ctx, setPathQuery); err != nil {
			return fmt.Errorf("failed to set search path: %w", err)
		}
	}

	stateMachinesSchema := `
	CREATE TABLE IF NOT EXISTS state_machines (
		id VARCHAR(255) PRIMARY KEY,
		name VARCHAR(255) NOT NULL,
		description TEXT,
		definition TEXT NOT NULL,
		type VARCHAR(50),
		version VARCHAR(50) NOT NULL,
		metadata JSONB DEFAULT '{}'::jsonb,
		created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
		updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
	);

	CREATE INDEX IF NOT EXISTS idx_state_machines_name ON state_machines(name);
	`

	historySchema := `
	CREATE TABLE IF NOT EXISTS state_history (
		id VARCHAR(255) NOT NULL,
		execution_id VARCHAR(255) NOT NULL,
		execution_start_time TIMESTAMP NOT NULL,
		state_name VARCHAR(255) NOT NULL,
		state_type VARCHAR(50) NOT NULL,
		input JSONB,
		output JSONB,
		status VARCHAR(50) NOT NULL CHECK (status IN ('SUCCEEDED', 'FAILED', 'RUNNING', 'CANCELLED', 'TIMED_OUT', 'RETRYING', 'WAITING')),
		start_time TIMESTAMP NOT NULL,
		end_time TIMESTAMP,
		error TEXT,
		retry_count INTEGER DEFAULT 0 CHECK (retry_count >= 0),
		sequence_number INTEGER NOT NULL CHECK (sequence_number >= 0),
		metadata JSONB DEFAULT '{}'::jsonb,
		created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
		PRIMARY KEY (id, start_time),
		CONSTRAINT fk_execution FOREIGN KEY (execution_id, execution_start_time) 
			REFERENCES executions(execution_id, start_time) 
			ON DELETE CASCADE
			ON UPDATE CASCADE
	) PARTITION BY RANGE (start_time);

	-- Create default partition
	CREATE TABLE IF NOT EXISTS state_history_default PARTITION OF state_history DEFAULT;

	-- Indexes for common queries
	CREATE INDEX IF NOT EXISTS idx_state_history_execution ON state_history(execution_id, start_time);
	CREATE INDEX IF NOT EXISTS idx_state_history_sequence ON state_history(execution_id, sequence_number);
	CREATE INDEX IF NOT EXISTS idx_state_history_start_time ON state_history(start_time DESC);
	CREATE INDEX IF NOT EXISTS idx_state_history_state_name ON state_history(state_name);
	CREATE INDEX IF NOT EXISTS idx_state_history_status ON state_history(status) WHERE status IN ('FAILED', 'RETRYING');
	`
	// Create executions table with partitioning support
	executionsSchema := `
	CREATE TABLE IF NOT EXISTS executions (
		execution_id VARCHAR(255) NOT NULL,
		state_machine_id VARCHAR(255) NOT NULL,
		name VARCHAR(255) NOT NULL,
		input JSONB,
		output JSONB,
		status VARCHAR(50) NOT NULL CHECK (status IN ('RUNNING', 'SUCCEEDED', 'FAILED', 'CANCELLED', 'TIMED_OUT', 'ABORTED', 'PAUSED')),
		start_time TIMESTAMP NOT NULL,
		end_time TIMESTAMP,
		current_state VARCHAR(255) NOT NULL,
		error TEXT,
		metadata JSONB DEFAULT '{}'::jsonb,
	    history_sequence_number INTEGER NOT NULL CHECK (history_sequence_number >= 0) DEFAULT 0,
		created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
		updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
		PRIMARY KEY (execution_id, start_time)
	) PARTITION BY RANGE (start_time);

	-- Create default partition for current month
	CREATE TABLE IF NOT EXISTS executions_default PARTITION OF executions DEFAULT;

	-- Indexes for performance
	CREATE INDEX IF NOT EXISTS idx_executions_status ON executions(status) WHERE status IN ('RUNNING', 'FAILED');
	CREATE INDEX IF NOT EXISTS idx_executions_start_time ON executions(start_time DESC);
	CREATE INDEX IF NOT EXISTS idx_executions_state_machine ON executions(state_machine_id, start_time DESC);
	CREATE INDEX IF NOT EXISTS idx_executions_end_time ON executions(end_time DESC) WHERE end_time IS NOT NULL;
	CREATE INDEX IF NOT EXISTS idx_executions_name ON executions(name) WHERE name IS NOT NULL;
	CREATE INDEX IF NOT EXISTS idx_executions_state_machine_name ON executions(state_machine_id, name);
	CREATE INDEX IF NOT EXISTS idx_state_machine_current_state_start_time ON executions(state_machine_id, current_state, start_time);
	CREATE INDEX IF NOT EXISTS idx_state_machine_current_state_start_time_status ON executions(state_machine_id, current_state, start_time, status);
    CREATE INDEX IF NOT EXISTS idx_state_machine_status_start_time ON executions(state_machine_id, status, start_time);
    CREATE INDEX IF NOT EXISTS idx_state_machine_status_start_time_current_state ON executions(state_machine_id, status, start_time, current_state);

	-- Composite index for filtered execution count/list queries
	CREATE INDEX IF NOT EXISTS idx_executions_filter ON executions(state_machine_id, status, start_time);

	-- JSONB indexes for metadata queries
	CREATE INDEX IF NOT EXISTS idx_executions_metadata_gin ON executions USING GIN (metadata);
	`

	// Create state_history table with partitioning

	// Create function for automatic updated_at timestamp
	triggerFunction := `
	CREATE OR REPLACE FUNCTION update_updated_at_column()
	RETURNS TRIGGER AS $$
	BEGIN
		NEW.updated_at = CURRENT_TIMESTAMP;
		RETURN NEW;
	END;
	$$ language 'plpgsql';
	`

	// Create trigger for executions table
	executionsTrigger := `
	DROP TRIGGER IF EXISTS update_executions_updated_at ON executions;
	CREATE TRIGGER update_executions_updated_at
		BEFORE UPDATE ON executions
		FOR EACH ROW
		EXECUTE FUNCTION update_updated_at_column();
	`

	// Create materialized view for execution statistics
	statsView := `
	CREATE MATERIALIZED VIEW IF NOT EXISTS execution_statistics AS
	SELECT 
		state_machine_id,
		status,
		COUNT(*) as execution_count,
		AVG(EXTRACT(EPOCH FROM (end_time - start_time))) as avg_duration_seconds,
		MIN(start_time) as first_execution,
		MAX(start_time) as last_execution
	FROM executions
	WHERE end_time IS NOT NULL
	GROUP BY state_machine_id, status;

	CREATE UNIQUE INDEX IF NOT EXISTS idx_execution_stats_unique 
		ON execution_statistics(state_machine_id, status);
	`

	// Create function to refresh statistics
	refreshStatsFunction := `
	CREATE OR REPLACE FUNCTION refresh_execution_statistics()
	RETURNS void AS $$
	BEGIN
		REFRESH MATERIALIZED VIEW CONCURRENTLY execution_statistics;
	END;
	$$ LANGUAGE plpgsql;
	`

	// Create linked_executions table
	linkedExecutionsSchema := `
	CREATE TABLE IF NOT EXISTS linked_executions (
		id VARCHAR(255) PRIMARY KEY,
		source_state_machine_id VARCHAR(255) NOT NULL,
		source_execution_id VARCHAR(255) NOT NULL,
		source_state_name VARCHAR(255),
		input_transformer_name VARCHAR(255),
		target_state_machine_name VARCHAR(255) NOT NULL,
		target_execution_id VARCHAR(255) NOT NULL,
		created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
	);

	-- Indexes for common queries
	CREATE INDEX IF NOT EXISTS idx_linked_source_sm ON linked_executions(source_state_machine_id);
	CREATE INDEX IF NOT EXISTS idx_linked_source_exec ON linked_executions(source_execution_id);
	CREATE INDEX IF NOT EXISTS idx_linked_target_exec ON linked_executions(target_execution_id);

	-- Composite index for NOT EXISTS subquery with filters
	CREATE INDEX IF NOT EXISTS idx_linked_exec_composite
		ON linked_executions(source_execution_id, source_state_machine_id, source_state_name);
	`

	// Create parallel_executions table (branches of persistent Parallel states)
	parallelExecutionsSchema := `
	CREATE TABLE IF NOT EXISTS parallel_executions (
		id VARCHAR(255) PRIMARY KEY,
		parallel_id VARCHAR(255) NOT NULL,
		parent_exec_id VARCHAR(255) NOT NULL,
		parent_sm_id VARCHAR(255) NOT NULL,
		parent_state_name VARCHAR(255) NOT NULL,
		branch_index INTEGER NOT NULL,
		branch_exec_id VARCHAR(255) NOT NULL,
		branch_sm_id VARCHAR(255) NOT NULL,
		status VARCHAR(50) NOT NULL DEFAULT 'RUNNING',
		branch_output JSONB,
		failure_policy VARCHAR(50) NOT NULL DEFAULT 'WAIT_FOR_ALL',
		created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
		updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
	);

	CREATE INDEX IF NOT EXISTS idx_parallel_id ON parallel_executions(parallel_id);
	CREATE INDEX IF NOT EXISTS idx_parallel_parent_exec ON parallel_executions(parent_exec_id);
	CREATE INDEX IF NOT EXISTS idx_parallel_branch_exec ON parallel_executions(branch_exec_id);
	`

	// Execute all schema creation statements
	schemas := []string{
		stateMachinesSchema,
		executionsSchema,
		historySchema,
		triggerFunction,
		executionsTrigger,
		statsView,
		refreshStatsFunction,
		linkedExecutionsSchema,
		parallelExecutionsSchema,
	}

	for i, schema := range schemas {
		if _, err := ps.db.ExecContext(ctx, schema); err != nil {
			return fmt.Errorf("failed to execute schema statement %d: %w", i+1, err)
		}
	}

	// Migrate existing tables to include new statuses if they exist
	migrationQueries := []string{
		`DO $$ 
		BEGIN 
			BEGIN
				ALTER TABLE executions 
				DROP CONSTRAINT IF EXISTS executions_status_check,
				ADD CONSTRAINT executions_status_check CHECK (status IN ('RUNNING', 'SUCCEEDED', 'FAILED', 'CANCELLED', 'TIMED_OUT', 'ABORTED', 'PAUSED'));
			EXCEPTION WHEN OTHERS THEN 
				-- Ignore errors if table doesn't exist yet (though it should after the above loop)
			END;
			BEGIN
				ALTER TABLE state_history 
				DROP CONSTRAINT IF EXISTS state_history_status_check,
				ADD CONSTRAINT state_history_status_check CHECK (status IN ('SUCCEEDED', 'FAILED', 'RUNNING', 'CANCELLED', 'TIMED_OUT', 'RETRYING', 'WAITING'));
			EXCEPTION WHEN OTHERS THEN 
				-- Ignore errors
			END;
		END $$;`,
	}

	for _, query := range migrationQueries {
		if _, err := ps.db.ExecContext(ctx, query); err != nil {
			fmt.Printf("Warning: failed to run migration query: %v\n", err)
		}
	}

	// Initialize message correlation table
	if err := ps.InitializeMessageCorrelationTable(ctx); err != nil {
		return fmt.Errorf("failed to initialize message correlation table: %w", err)
	}

	return nil
}

// Close closes the database connection gracefully
func (ps *PostgresRepository) Close() error {
	if ps.db != nil {
		return ps.db.Close()
	}
	return nil
}

// SaveStateMachine saves a state machine definition
func (ps *PostgresRepository) SaveStateMachine(ctx context.Context, record *StateMachineRecord) error {
	if record.ID == "" {
		return errors.New("state machine id is required")
	}

	metadataJSON, err := json.Marshal(record.Metadata)
	if err != nil {
		return fmt.Errorf("failed to marshal metadata: %w", err)
	}

	query := `
		INSERT INTO state_machines (
			id, name, description, definition, type, version, metadata, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (id) DO UPDATE SET
			name = EXCLUDED.name,
			description = EXCLUDED.description,
			definition = EXCLUDED.definition,
			type = EXCLUDED.type,
			version = EXCLUDED.version,
			metadata = EXCLUDED.metadata,
			updated_at = CURRENT_TIMESTAMP
	`

	_, err = ps.db.ExecContext(ctx, query,
		record.ID,
		record.Name,
		record.Description,
		record.Definition,
		record.Type,
		record.Version,
		metadataJSON,
		record.CreatedAt,
		record.UpdatedAt,
	)

	if err != nil {
		return fmt.Errorf("failed to save state machine: %w", err)
	}

	return nil
}

// GetStateMachine retrieves a state machine by ID
func (ps *PostgresRepository) GetStateMachine(ctx context.Context, stateMachineID string) (*StateMachineRecord, error) {
	query := `
		SELECT id, name, description, definition, type, version, metadata, created_at, updated_at
		FROM state_machines
		WHERE id = $1
	`

	var record StateMachineRecord
	var metadataJSON []byte

	err := ps.db.QueryRowContext(ctx, query, stateMachineID).Scan(
		&record.ID,
		&record.Name,
		&record.Description,
		&record.Definition,
		&record.Type,
		&record.Version,
		&metadataJSON,
		&record.CreatedAt,
		&record.UpdatedAt,
	)

	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("state machine '%s' not found", stateMachineID)
		}
		return nil, fmt.Errorf("failed to get state machine: %w", err)
	}

	if len(metadataJSON) > 0 {
		if err := json.Unmarshal(metadataJSON, &record.Metadata); err != nil {
			return nil, fmt.Errorf("failed to unmarshal metadata: %w", err)
		}
	}

	return &record, nil
}

// ListStateMachines lists all state machines with filtering
func (ps *PostgresRepository) ListStateMachines(ctx context.Context, filter *DefinitionFilter) ([]*StateMachineRecord, error) {
	query := `
		SELECT id, name, description, definition, type, version, metadata, created_at, updated_at
		FROM state_machines
		WHERE 1=1
	`
	args := []interface{}{}
	argCount := 0

	// Apply filters
	if filter != nil {
		if filter.StateMachineID != "" {
			argCount++
			query += fmt.Sprintf(" AND id = $%d", argCount)
			args = append(args, filter.StateMachineID)
		}
		if filter.Name != "" {
			argCount++
			query += fmt.Sprintf(" AND name ILIKE $%d", argCount)
			args = append(args, "%"+filter.Name+"%")
		}
	}

	// Order by created_at descending
	query += " ORDER BY created_at DESC"

	rows, err := ps.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to list state machines: %w", err)
	}
	defer func(rows *sql.Rows) {
		err := rows.Close()
		if err != nil {
			log.Printf("Warning: failed to close state machine rows: %v\n", err)
		}
	}(rows)

	var records []*StateMachineRecord
	for rows.Next() {
		var record StateMachineRecord
		var metadataJSON []byte

		err := rows.Scan(
			&record.ID,
			&record.Name,
			&record.Description,
			&record.Definition,
			&record.Type,
			&record.Version,
			&metadataJSON,
			&record.CreatedAt,
			&record.UpdatedAt,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan state machine record: %w", err)
		}

		if len(metadataJSON) > 0 && string(metadataJSON) != NULL {
			if err := json.Unmarshal(metadataJSON, &record.Metadata); err != nil {
				return nil, fmt.Errorf("failed to unmarshal metadata: %w", err)
			}
		}

		records = append(records, &record)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating state machine rows: %w", err)
	}

	return records, nil
}

// SaveExecution saves or updates an execution record with UPSERT
func (ps *PostgresRepository) SaveExecution(ctx context.Context, record *ExecutionRecord) error {
	if record.ExecutionID == "" {
		return errors.New("execution_id is required")
	}

	// Marshal JSON fields
	inputJSON, outputJSON, metadataJSON, err := ps.marshalExecutionRecord(record)
	if err != nil {
		return fmt.Errorf("failed to marhshal the execution record: %w", err)
	}

	// Use INSERT ... ON CONFLICT for UPSERT behavior
	query := `
		INSERT INTO executions (
			execution_id, state_machine_id, name, input, output, status,
			start_time, end_time, current_state, error, metadata, history_sequence_number
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		ON CONFLICT (execution_id, start_time) DO UPDATE SET
			output = EXCLUDED.output,
			status = EXCLUDED.status,
			end_time = EXCLUDED.end_time,
			current_state = EXCLUDED.current_state,
			error = EXCLUDED.error,
			metadata = EXCLUDED.metadata,
		    history_sequence_number = EXCLUDED.history_sequence_number,
			updated_at = CURRENT_TIMESTAMP
		RETURNING execution_id
	`

	var returnedID string

	err = ps.db.QueryRowContext(ctx, query,
		record.ExecutionID,
		record.StateMachineID,
		record.Name,
		inputJSON,
		outputJSON,
		record.Status,
		record.StartTime,
		record.EndTime,
		record.CurrentState,
		record.Error,
		metadataJSON,
		record.HistorySequenceNumber,
	).Scan(&returnedID)

	if err != nil {
		return fmt.Errorf("failed to save execution: %w", err)
	}

	return nil
}

func (ps *PostgresRepository) CountExecutions(ctx context.Context, filter *ExecutionFilter) (int64, error) {
	var conditions []string
	var args []interface{}

	// Delegate filter building to a helper
	conditions, args = ps.buildExecutionFilters(filter, conditions, args)

	// Build final query
	query := "SELECT COUNT(*) FROM executions"
	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}

	var count int64
	// Execute query
	err := ps.db.QueryRowContext(ctx, query, args...).Scan(&count)
	if err != nil {
		return -1, fmt.Errorf("failed to scan count: %w", err)
	}

	return count, nil
}

func (ps *PostgresRepository) marshalExecutionRecord(record *ExecutionRecord) (
	inputJSON, outputJSON, metadataJSON []byte,
	err error,
) {
	inputJSON, err = json.Marshal(record.Input)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to marshal input: %w", err)
	}

	outputJSON, err = json.Marshal(record.Output)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to marshal output: %w", err)
	}

	metadataJSON = []byte("{}")
	if record.Metadata != nil {
		metadataJSON, err = json.Marshal(record.Metadata)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("failed to marshal metadata: %w", err)
		}
	}

	return inputJSON, outputJSON, metadataJSON, nil
}

// GetExecution retrieves an execution by ID with proper error handling
func (ps *PostgresRepository) GetExecution(ctx context.Context, executionID string) (*ExecutionRecord, error) {
	if executionID == "" {
		return nil, errors.New("execution_id is required")
	}

	query := `
		SELECT
			execution_id, state_machine_id, name, input, output, status,
			start_time, end_time, current_state, error, metadata
		FROM executions
		WHERE execution_id = $1
		ORDER BY start_time DESC
		LIMIT 1
	`

	row := ps.db.QueryRowContext(ctx, query, executionID)

	record := &ExecutionRecord{}
	var inputJSON, outputJSON, metadataJSON []byte
	var endTime sql.NullTime
	var errorStr sql.NullString

	err := row.Scan(
		&record.ExecutionID,
		&record.StateMachineID,
		&record.Name,
		&inputJSON,
		&outputJSON,
		&record.Status,
		&record.StartTime,
		&endTime,
		&record.CurrentState,
		&errorStr,
		&metadataJSON,
	)

	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("execution not found: %s", executionID)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get execution: %w", err)
	}

	// Unmarshal JSON fields
	executionRecord, err2 := processJson(inputJSON, record, outputJSON, metadataJSON, endTime, errorStr)
	if err2 != nil {
		return executionRecord, err2
	}

	return record, nil
}

// GetExecutionByName retrieves an execution by name with proper error handling
func (ps *PostgresRepository) GetExecutionByName(ctx context.Context, stateMachineID, name string) (*ExecutionRecord, error) {
	if stateMachineID == "" {
		return nil, errors.New("state_machine_id is required")
	}
	if name == "" {
		return nil, errors.New("name is required")
	}

	query := `
		SELECT
			execution_id, state_machine_id, name, input, output, status,
			start_time, end_time, current_state, error, metadata
		FROM executions
		WHERE state_machine_id = $1 AND name = $2
		ORDER BY start_time DESC
		LIMIT 1
	`

	row := ps.db.QueryRowContext(ctx, query, stateMachineID, name)

	record := &ExecutionRecord{}
	var inputJSON, outputJSON, metadataJSON []byte
	var endTime sql.NullTime
	var errorStr sql.NullString

	err := row.Scan(
		&record.ExecutionID,
		&record.StateMachineID,
		&record.Name,
		&inputJSON,
		&outputJSON,
		&record.Status,
		&record.StartTime,
		&endTime,
		&record.CurrentState,
		&errorStr,
		&metadataJSON,
	)

	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("execution not found: name=%s, state_machine_id=%s", name, stateMachineID)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get execution by name: %w", err)
	}

	// Unmarshal JSON fields
	executionRecord, err2 := processJson(inputJSON, record, outputJSON, metadataJSON, endTime, errorStr)
	if err2 != nil {
		return executionRecord, err2
	}

	return record, nil
}

func processJson(inputJSON []byte, record *ExecutionRecord, outputJSON, metadataJSON []byte, endTime sql.NullTime, errorStr sql.NullString) (*ExecutionRecord, error) {
	if len(inputJSON) > 0 && string(inputJSON) != NULL {
		if err := json.Unmarshal(inputJSON, &record.Input); err != nil {
			return nil, fmt.Errorf("failed to unmarshal input: %w", err)
		}
	}

	if len(outputJSON) > 0 && string(outputJSON) != NULL {
		if err := json.Unmarshal(outputJSON, &record.Output); err != nil {
			return nil, fmt.Errorf("failed to unmarshal output: %w", err)
		}
	}

	if len(metadataJSON) > 0 && string(metadataJSON) != NULL && string(metadataJSON) != "{}" {
		if err := json.Unmarshal(metadataJSON, &record.Metadata); err != nil {
			return nil, fmt.Errorf("failed to unmarshal metadata: %w", err)
		}
	}

	if endTime.Valid {
		record.EndTime = &endTime.Time
	}

	if errorStr.Valid {
		record.Error = errorStr.String
	}
	return nil, nil
}

// SaveStateHistory saves a state execution to history
func (ps *PostgresRepository) SaveStateHistory(ctx context.Context, record *StateHistoryRecord) error {
	if record.ExecutionID == "" {
		return errors.New("execution_id is required")
	}
	if record.ID == "" {
		return errors.New("history id is required")
	}

	// Marshal JSON fields
	inputJSON, err := json.Marshal(record.Input)
	if err != nil {
		return fmt.Errorf("failed to marshal input: %w", err)
	}

	outputJSON, err := json.Marshal(record.Output)
	if err != nil {
		return fmt.Errorf("failed to marshal output: %w", err)
	}

	metadataJSON := []byte("{}")
	if record.Metadata != nil {
		metadataJSON, err = json.Marshal(record.Metadata)
		if err != nil {
			return fmt.Errorf("failed to marshal metadata: %w", err)
		}
	}

	query := `
		INSERT INTO state_history (
			id, execution_id, execution_start_time, state_name, state_type, input, output,
			status, start_time, end_time, error, retry_count, sequence_number, metadata
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
		ON CONFLICT (id, start_time) DO UPDATE SET
			output = EXCLUDED.output,
			status = EXCLUDED.status,
			end_time = EXCLUDED.end_time,
			error = EXCLUDED.error,
			retry_count = EXCLUDED.retry_count
	`

	_, err = ps.db.ExecContext(ctx, query,
		record.ID,
		record.ExecutionID,
		record.ExecutionStartTime,
		record.StateName,
		record.StateType,
		inputJSON,
		outputJSON,
		record.Status,
		record.StartTime,
		record.EndTime,
		record.Error,
		record.RetryCount,
		record.SequenceNumber,
		metadataJSON,
	)

	if err != nil {
		return fmt.Errorf("failed to save state history: %w", err)
	}

	return nil
}

// GetStateHistory retrieves all state history for an execution ordered by sequence
func (ps *PostgresRepository) GetStateHistory(ctx context.Context, executionID string) ([]*StateHistoryRecord, error) {
	if executionID == "" {
		return nil, errors.New("execution_id is required")
	}

	query := `
		SELECT 
			id, execution_id, state_name, state_type, input, output,
			status, start_time, end_time, error, retry_count, sequence_number, metadata
		FROM state_history
		WHERE execution_id = $1
		ORDER BY sequence_number ASC, start_time ASC
	`

	rows, err := ps.db.QueryContext(ctx, query, executionID)
	if err != nil {
		return nil, fmt.Errorf("failed to query state history: %w", err)
	}
	defer func(rows *sql.Rows) {
		err := rows.Close()
		if err != nil {
			fmt.Println("Failed to close state history rows")
		}
	}(rows)

	var history []*StateHistoryRecord

	for rows.Next() {
		record := &StateHistoryRecord{}
		var inputJSON, outputJSON, metadataJSON []byte
		var endTime sql.NullTime
		var errorStr sql.NullString

		err := rows.Scan(
			&record.ID,
			&record.ExecutionID,
			&record.StateName,
			&record.StateType,
			&inputJSON,
			&outputJSON,
			&record.Status,
			&record.StartTime,
			&endTime,
			&errorStr,
			&record.RetryCount,
			&record.SequenceNumber,
			&metadataJSON,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan state history: %w", err)
		}

		// Delegate JSON and null handling
		if err := record.unmarshalFields(inputJSON, outputJSON, metadataJSON); err != nil {
			return nil, err
		}

		record.setNullableFields(endTime, errorStr)

		history = append(history, record)
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating state history: %w", err)
	}

	return history, nil
}

// unmarshalFields handles unmarshaling JSON fields safely
func (r *StateHistoryRecord) unmarshalFields(input, output, metadata []byte) error {
	if len(input) > 0 && string(input) != NULL {
		if err := json.Unmarshal(input, &r.Input); err != nil {
			return fmt.Errorf("failed to unmarshal input: %w", err)
		}
	}
	if len(output) > 0 && string(output) != NULL {
		if err := json.Unmarshal(output, &r.Output); err != nil {
			return fmt.Errorf("failed to unmarshal output: %w", err)
		}
	}
	if len(metadata) > 0 && string(metadata) != NULL && string(metadata) != "{}" {
		if err := json.Unmarshal(metadata, &r.Metadata); err != nil {
			return fmt.Errorf("failed to unmarshal metadata: %w", err)
		}
	}
	return nil
}

// setNullableFields handles nullable SQL types
func (r *StateHistoryRecord) setNullableFields(endTime sql.NullTime, errorStr sql.NullString) {
	if endTime.Valid {
		r.EndTime = &endTime.Time
	}
	if errorStr.Valid {
		r.Error = errorStr.String
	}
}

func (ps *PostgresRepository) ListExecutions(ctx context.Context, filter *ExecutionFilter) ([]*ExecutionRecord, error) {
	query, args := ps.buildListExecutionsQuery(filter)

	rows, err := ps.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query executions: %w", err)
	}
	defer func(rows *sql.Rows) {
		err := rows.Close()
		if err != nil {
			fmt.Println("Failed to close executions rows")
		}
	}(rows) // Safe: log in production if needed, but defer is fine

	var results []*ExecutionRecord
	for rows.Next() {
		record, err := ps.scanExecutionRow(rows)
		if err != nil {
			return nil, err
		}
		results = append(results, record)
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating executions: %w", err)
	}

	return results, nil
}

// ListExecutionIDs returns only execution IDs matching the filter (more efficient than ListExecutions)
func (ps *PostgresRepository) ListExecutionIDs(ctx context.Context, filter *ExecutionFilter) ([]string, error) {
	query, args := ps.buildListExecutionIDsQuery(filter)

	rows, err := ps.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query execution IDs: %w", err)
	}
	defer func(rows *sql.Rows) {
		err := rows.Close()
		if err != nil {
			fmt.Println("Failed to close execution IDs rows")
		}
	}(rows)

	var results []string
	for rows.Next() {
		var executionID string
		if err := rows.Scan(&executionID); err != nil {
			return nil, fmt.Errorf("failed to scan execution ID: %w", err)
		}
		results = append(results, executionID)
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating execution IDs: %w", err)
	}

	return results, nil
}

func (ps *PostgresRepository) buildListExecutionIDsQuery(filter *ExecutionFilter) (query string, args []interface{}) {
	baseQuery := `
		SELECT DISTINCT execution_id
		FROM executions
	`

	var conditions []string
	args = []interface{}{}

	if filter != nil {
		conditions, args = ps.buildExecutionFilters(filter, conditions, args)
	}

	query = baseQuery
	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}
	query += " ORDER BY execution_id"

	// Handle pagination
	if filter != nil {
		if filter.Limit > 0 {
			query += fmt.Sprintf(" LIMIT $%d", len(args)+1)
			args = append(args, filter.Limit)
		}
		if filter.Offset > 0 {
			query += fmt.Sprintf(" OFFSET $%d", len(args)+1)
			args = append(args, filter.Offset)
		}
	}

	return query, args
}

func (ps *PostgresRepository) buildListExecutionsQuery(filter *ExecutionFilter) (query string, args []interface{}) {
	baseQuery := `
		SELECT DISTINCT ON (execution_id)
			execution_id, state_machine_id, name, input, output, status,
			start_time, end_time, current_state, error, metadata
		FROM executions
	`

	var conditions []string
	args = []interface{}{} // initialize args since it's a named return

	if filter != nil {
		conditions, args = ps.buildExecutionFilters(filter, conditions, args)
	}

	query = baseQuery
	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}

	sortColumn := "start_time"
	if filter != nil {
		switch filter.SortBy {
		case "endTime":
			sortColumn = "end_time"
		case "status":
			sortColumn = "status"
		}
	}
	direction := orderDESC
	if filter != nil && strings.EqualFold(filter.Order, "asc") {
		direction = orderASC
	}
	query += fmt.Sprintf(" ORDER BY execution_id, %s %s", sortColumn, direction)

	// Handle pagination
	if filter != nil {
		if filter.Limit > 0 {
			query += fmt.Sprintf(" LIMIT $%d", len(args)+1)
			args = append(args, filter.Limit)
		}
		if filter.Offset > 0 {
			query += fmt.Sprintf(" OFFSET $%d", len(args)+1)
			args = append(args, filter.Offset)
		}
	}

	return query, args
}

func (ps *PostgresRepository) scanExecutionRow(rows *sql.Rows) (*ExecutionRecord, error) {
	record := &ExecutionRecord{}
	var inputJSON, outputJSON, metadataJSON []byte
	var endTime sql.NullTime
	var errorStr sql.NullString

	err := rows.Scan(
		&record.ExecutionID,
		&record.StateMachineID,
		&record.Name,
		&inputJSON,
		&outputJSON,
		&record.Status,
		&record.StartTime,
		&endTime,
		&record.CurrentState,
		&errorStr,
		&metadataJSON,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to scan execution: %w", err)
	}

	if err := ps.unmarshalJSONField(inputJSON, &record.Input); err != nil {
		return nil, fmt.Errorf("unmarshal input: %w", err)
	}
	if err := ps.unmarshalJSONField(outputJSON, &record.Output); err != nil {
		return nil, fmt.Errorf("unmarshal output: %w", err)
	}
	if err := ps.unmarshalJSONField(metadataJSON, &record.Metadata); err != nil {
		return nil, fmt.Errorf("unmarshal metadata: %w", err)
	}

	if endTime.Valid {
		record.EndTime = &endTime.Time
	}
	if errorStr.Valid {
		record.Error = errorStr.String
	}

	return record, nil
}

// Helper to safely unmarshal JSON, treating empty or "null" as skip
func (ps *PostgresRepository) unmarshalJSONField(data []byte, target interface{}) error {
	if len(data) == 0 {
		return nil
	}
	asStr := string(data)
	if asStr == "null" || asStr == "{}" {
		return nil
	}
	return json.Unmarshal(data, target)
}

// buildExecutionFilters constructs WHERE conditions and args from filters
func (ps *PostgresRepository) buildExecutionFilters(
	filter *ExecutionFilter,
	conditions []string,
	args []interface{},
) (newConditions []string, newArgs []interface{}) {
	if filter == nil {
		return conditions, args
	}

	argCount := len(args) + 1

	if filter.Status != "" {
		conditions = append(conditions, fmt.Sprintf("status = $%d", argCount))
		args = append(args, filter.Status)
		argCount++
	}

	if filter.CurrentState != "" {
		conditions = append(conditions, fmt.Sprintf("current_state = $%d", argCount))
		args = append(args, filter.CurrentState)
		argCount++
	}

	if filter.StateMachineID != "" {
		conditions = append(conditions, fmt.Sprintf("state_machine_id = $%d", argCount))
		args = append(args, filter.StateMachineID)
		argCount++
	}

	if filter.Name != "" {
		conditions = append(conditions, fmt.Sprintf("name ILIKE $%d", argCount))
		args = append(args, "%"+filter.Name+"%")
		argCount++
	}

	if !filter.StartAfter.IsZero() {
		conditions = append(conditions, fmt.Sprintf("start_time >= $%d", argCount))
		args = append(args, filter.StartAfter)
		argCount++
	}

	if !filter.StartBefore.IsZero() {
		conditions = append(conditions, fmt.Sprintf("start_time <= $%d", argCount))
		args = append(args, filter.StartBefore)
		argCount++
	}

	if filter.ExecutionID != "" {
		conditions = append(conditions, fmt.Sprintf("execution_id = $%d", argCount))
		args = append(args, filter.ExecutionID)
		argCount++
	}

	if filter.StateName != "" || filter.StateStatus != "" {
		existsSQL := "EXISTS (SELECT 1 FROM state_history sh WHERE sh.execution_id = executions.execution_id AND sh.execution_start_time = executions.start_time"
		if filter.StateName != "" {
			existsSQL += fmt.Sprintf(" AND sh.state_name = $%d", argCount)
			args = append(args, filter.StateName)
			argCount++
		}
		if filter.StateStatus != "" {
			existsSQL += fmt.Sprintf(" AND sh.status = $%d", argCount)
			args = append(args, filter.StateStatus)
		}
		existsSQL += ")"
		conditions = append(conditions, existsSQL)
	}

	return conditions, args
}

// DeleteExecution removes an execution and its history (cascade)
func (ps *PostgresRepository) DeleteExecution(ctx context.Context, executionID string) error {
	if executionID == "" {
		return errors.New("execution_id is required")
	}

	query := `DELETE FROM executions WHERE execution_id = $1`

	result, err := ps.db.ExecContext(ctx, query, executionID)
	if err != nil {
		return fmt.Errorf("failed to delete execution: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to get rows affected: %w", err)
	}

	if rowsAffected == 0 {
		return fmt.Errorf("execution not found: %s", executionID)
	}

	return nil
}

// HealthCheck verifies the database connection is alive and responsive
func (ps *PostgresRepository) HealthCheck(ctx context.Context) error {
	// Simple ping
	if err := ps.db.PingContext(ctx); err != nil {
		return fmt.Errorf("database ping failed: %w", err)
	}

	// Check if we can query
	var result int
	err := ps.db.QueryRowContext(ctx, "SELECT 1").Scan(&result)
	if err != nil {
		return fmt.Errorf("database query failed: %w", err)
	}

	if result != 1 {
		return errors.New("database health check returned unexpected result")
	}

	return nil
}

// Additional utility methods

// GetExecutionStats returns statistics for a state machine
func (ps *PostgresRepository) GetExecutionStats(ctx context.Context, stateMachineID string) (map[string]interface{}, error) {
	query := `
		SELECT 
			status,
			COUNT(*) as count,
			AVG(EXTRACT(EPOCH FROM (end_time - start_time))) as avg_duration_seconds,
			MIN(start_time) as first_execution,
			MAX(start_time) as last_execution
		FROM executions
		WHERE state_machine_id = $1
		AND end_time IS NOT NULL
		GROUP BY status
	`

	rows, err := ps.db.QueryContext(ctx, query, stateMachineID)
	if err != nil {
		return nil, fmt.Errorf("failed to get execution stats: %w", err)
	}
	defer func(rows *sql.Rows) {
		err := rows.Close()
		if err != nil {
			fmt.Println("Failed to close execution stats rows")
		}
	}(rows)

	stats := make(map[string]interface{})
	stats["by_status"] = make(map[string]interface{})

	for rows.Next() {
		var status string
		var count int
		var avgDuration sql.NullFloat64
		var firstExec, lastExec time.Time

		if err := rows.Scan(&status, &count, &avgDuration, &firstExec, &lastExec); err != nil {
			return nil, fmt.Errorf("failed to scan stats: %w", err)
		}

		statusStats := map[string]interface{}{
			"count":           count,
			"first_execution": firstExec,
			"last_execution":  lastExec,
		}

		if avgDuration.Valid {
			statusStats["avg_duration_seconds"] = avgDuration.Float64
		}

		stats["by_status"].(map[string]interface{})[status] = statusStats
	}

	return stats, nil
}

// CreatePartition creates a new partition for a time range
func (ps *PostgresRepository) CreatePartition(ctx context.Context, tableName string, startTime, endTime time.Time) error {
	partitionName := fmt.Sprintf("%s_%s", tableName, startTime.Format("200601"))

	query := fmt.Sprintf(`
		CREATE TABLE IF NOT EXISTS %s PARTITION OF %s
		FOR VALUES FROM ('%s') TO ('%s')
	`, partitionName, tableName,
		startTime.Format("2006-01-02"),
		endTime.Format("2006-01-02"))

	_, err := ps.db.ExecContext(ctx, query)
	if err != nil {
		return fmt.Errorf("failed to create partition: %w", err)
	}

	return nil
}

// ArchiveOldExecutions moves old executions to an archive table
func (ps *PostgresRepository) ArchiveOldExecutions(ctx context.Context, olderThan time.Time) (int64, error) {
	// Create an archive table if not exists
	archiveSchema := `
	CREATE TABLE IF NOT EXISTS executions_archive (LIKE executions INCLUDING ALL);
	CREATE TABLE IF NOT EXISTS state_history_archive (LIKE state_history INCLUDING ALL);
	`

	if _, err := ps.db.ExecContext(ctx, archiveSchema); err != nil {
		return 0, fmt.Errorf("failed to create archive tables: %w", err)
	}

	// Begin transaction
	tx, err := ps.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func(tx *sql.Tx) {
		err := tx.Rollback()
		if err != nil {
			fmt.Printf("failed to rollback transaction: %v\n", err)
		}
	}(tx)

	// Move executions to archive
	moveExecQuery := `
		WITH moved AS (
			DELETE FROM executions
			WHERE start_time < $1
			RETURNING *
		)
		INSERT INTO executions_archive SELECT * FROM moved
	`

	result, err := tx.ExecContext(ctx, moveExecQuery, olderThan)
	if err != nil {
		return 0, fmt.Errorf("failed to archive executions: %w", err)
	}

	rowsAffected, _ := result.RowsAffected()

	// Move state history to archive
	moveHistoryQuery := `
		WITH moved AS (
			DELETE FROM state_history
			WHERE start_time < $1
			RETURNING *
		)
		INSERT INTO state_history_archive SELECT * FROM moved
	`

	if _, err := tx.ExecContext(ctx, moveHistoryQuery, olderThan); err != nil {
		return 0, fmt.Errorf("failed to archive state history: %w", err)
	}

	// Commit transaction
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("failed to commit archive transaction: %w", err)
	}

	return rowsAffected, nil
}

// VacuumTables runs VACUUM ANALYZE on the main tables for maintenance
func (ps *PostgresRepository) VacuumTables(ctx context.Context) error {
	tables := []string{"executions", "state_history"}

	for _, table := range tables {
		query := fmt.Sprintf("VACUUM ANALYZE %s", table)
		if _, err := ps.db.ExecContext(ctx, query); err != nil {
			return fmt.Errorf("failed to vacuum table %s: %w", table, err)
		}
	}

	return nil
}

// RefreshStatistics refreshes the materialized view for statistics
func (ps *PostgresRepository) RefreshStatistics(ctx context.Context) error {
	_, err := ps.db.ExecContext(ctx, "SELECT refresh_execution_statistics()")
	if err != nil {
		return fmt.Errorf("failed to refresh statistics: %w", err)
	}
	return nil
}

// GetExecutionOutput retrieves output from an execution (final or specific state)
// If stateName is empty, returns the final execution output
// If stateName is provided, returns the output of that specific state
func (ps *PostgresRepository) GetExecutionOutput(ctx context.Context, executionID, stateName string) (interface{}, error) {
	if stateName == "" {
		// Get final execution output
		query := `SELECT output FROM executions WHERE execution_id = $1`
		var outputJSON []byte
		err := ps.db.QueryRowContext(ctx, query, executionID).Scan(&outputJSON)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, fmt.Errorf("execution '%s' not found", executionID)
			}
			return nil, fmt.Errorf("failed to get execution output: %w", err)
		}

		if len(outputJSON) == 0 || string(outputJSON) == NULL {
			return nil, nil
		}

		var output interface{}
		if err := json.Unmarshal(outputJSON, &output); err != nil {
			return nil, fmt.Errorf("failed to unmarshal execution output: %w", err)
		}
		return output, nil
	}

	// Get specific state output (most recent if state was executed multiple times)
	query := `
		SELECT output FROM state_history
		WHERE execution_id = $1 AND state_name = $2
		ORDER BY sequence_number DESC
		LIMIT 1
	`
	var outputJSON []byte
	err := ps.db.QueryRowContext(ctx, query, executionID, stateName).Scan(&outputJSON)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("state '%s' not found in execution '%s'", stateName, executionID)
		}
		return nil, fmt.Errorf("failed to get state output: %w", err)
	}

	if len(outputJSON) == 0 || string(outputJSON) == NULL {
		return nil, nil
	}

	var output interface{}
	if err := json.Unmarshal(outputJSON, &output); err != nil {
		return nil, fmt.Errorf("failed to unmarshal state output: %w", err)
	}
	return output, nil
}

// SaveLinkedExecution saves a linked execution record
func (ps *PostgresRepository) SaveLinkedExecution(ctx context.Context, linkedExec *LinkedExecutionRecord) error {
	if linkedExec.ID == "" {
		return errors.New("linked execution id is required")
	}
	if linkedExec.SourceExecutionID == "" {
		return errors.New("source execution id is required")
	}
	if linkedExec.TargetExecutionID == "" {
		return errors.New("target execution id is required")
	}

	query := `
		INSERT INTO linked_executions (
			id, source_state_machine_id, source_execution_id, source_state_name,
			input_transformer_name, target_state_machine_name, target_execution_id
		) VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (id) DO NOTHING
	`

	_, err := ps.db.ExecContext(ctx, query,
		linkedExec.ID,
		linkedExec.SourceStateMachineID,
		linkedExec.SourceExecutionID,
		linkedExec.SourceStateName,
		linkedExec.InputTransformerName,
		linkedExec.TargetStateMachineName,
		linkedExec.TargetExecutionID,
	)

	if err != nil {
		return fmt.Errorf("failed to save linked execution: %w", err)
	}

	return nil
}

// ListLinkedExecutions lists linked executions with filtering and pagination
func (ps *PostgresRepository) ListLinkedExecutions(ctx context.Context, filter *LinkedExecutionFilter) ([]*LinkedExecutionRecord, error) {
	query, args := ps.buildLinkedExecutionsQuery(filter)

	rows, err := ps.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to list linked executions: %w", err)
	}
	defer ps.closeRows(rows)

	var records []*LinkedExecutionRecord
	for rows.Next() {
		record := &LinkedExecutionRecord{}
		err := rows.Scan(
			&record.ID,
			&record.SourceStateMachineID,
			&record.SourceExecutionID,
			&record.SourceStateName,
			&record.InputTransformerName,
			&record.TargetStateMachineName,
			&record.TargetExecutionID,
			&record.CreatedAt,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan linked execution: %w", err)
		}
		records = append(records, record)
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating linked executions: %w", err)
	}

	return records, nil
}

func (ps *PostgresRepository) buildLinkedExecutionsQuery(filter *LinkedExecutionFilter) (query string, args []interface{}) {
	var conditions []string
	argPos := 1

	needsJoin := filter != nil && filter.SourceExecutionStatus != ""

	if filter != nil {
		argPos = ps.addLinkedExecutionFilterConditions(filter, &conditions, &args, argPos)
	}

	if needsJoin {
		query = `
			SELECT le.id, le.source_state_machine_id, le.source_execution_id, le.source_state_name,
				   le.input_transformer_name, le.target_state_machine_name, le.target_execution_id, le.created_at
			FROM linked_executions le
			INNER JOIN executions e ON le.source_execution_id = e.execution_id
		`
	} else {
		query = `
			SELECT id, source_state_machine_id, source_execution_id, source_state_name,
				   input_transformer_name, target_state_machine_name, target_execution_id, created_at
			FROM linked_executions le
		`
	}

	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}

	leSortColumn := "le.created_at"
	if filter != nil {
		switch filter.SortBy {
		case "sourceStateMachineId":
			leSortColumn = "le.source_state_machine_id"
		case "targetStateMachineName":
			leSortColumn = "le.target_state_machine_name"
		}
	}
	leDirection := orderDESC
	if filter != nil && strings.EqualFold(filter.Order, "asc") {
		leDirection = orderASC
	}
	query += fmt.Sprintf(" ORDER BY %s %s", leSortColumn, leDirection)

	if filter != nil {
		if filter.Limit > 0 {
			query += fmt.Sprintf(" LIMIT $%d", argPos)
			args = append(args, filter.Limit)
			argPos++
		}
		if filter.Offset > 0 {
			query += fmt.Sprintf(" OFFSET $%d", argPos)
			args = append(args, filter.Offset)
		}
	}

	return query, args
}

func (ps *PostgresRepository) addLinkedExecutionFilterConditions(filter *LinkedExecutionFilter, conditions *[]string, args *[]interface{}, argPos int) int {
	type filterField struct {
		value  string
		column string
	}
	fields := []filterField{
		{filter.SourceStateMachineID, "le.source_state_machine_id = $%d"},
		{filter.SourceExecutionID, "le.source_execution_id = $%d"},
		{filter.SourceStateName, "le.source_state_name = $%d"},
		{filter.SourceExecutionStatus, "e.status = $%d"},
		{filter.InputTransformerName, "le.input_transformer_name = $%d"},
		{filter.TargetStateMachineName, "le.target_state_machine_name = $%d"},
		{filter.TargetExecutionID, "le.target_execution_id = $%d"},
	}
	for _, f := range fields {
		if f.value != "" {
			*conditions = append(*conditions, fmt.Sprintf(f.column, argPos))
			*args = append(*args, f.value)
			argPos++
		}
	}
	if !filter.CreatedAfter.IsZero() {
		*conditions = append(*conditions, fmt.Sprintf("le.created_at >= $%d", argPos))
		*args = append(*args, filter.CreatedAfter)
		argPos++
	}
	if !filter.CreatedBefore.IsZero() {
		*conditions = append(*conditions, fmt.Sprintf("le.created_at <= $%d", argPos))
		*args = append(*args, filter.CreatedBefore)
		argPos++
	}
	return argPos
}

// CountLinkedExecutions returns the count of linked executions matching the filter
func (ps *PostgresRepository) CountLinkedExecutions(ctx context.Context, filter *LinkedExecutionFilter) (int64, error) {
	var conditions []string
	var args []interface{}
	argPos := 1

	// Determine if we need to join with executions table for status filtering
	needsJoin := filter != nil && filter.SourceExecutionStatus != ""

	// Build WHERE clause
	if filter != nil {
		if filter.SourceStateMachineID != "" {
			conditions = append(conditions, fmt.Sprintf("le.source_state_machine_id = $%d", argPos))
			args = append(args, filter.SourceStateMachineID)
			argPos++
		}
		if filter.SourceExecutionID != "" {
			conditions = append(conditions, fmt.Sprintf("le.source_execution_id = $%d", argPos))
			args = append(args, filter.SourceExecutionID)
			argPos++
		}
		if filter.SourceStateName != "" {
			conditions = append(conditions, fmt.Sprintf("le.source_state_name = $%d", argPos))
			args = append(args, filter.SourceStateName)
			argPos++
		}
		if filter.SourceExecutionStatus != "" {
			conditions = append(conditions, fmt.Sprintf("e.status = $%d", argPos))
			args = append(args, filter.SourceExecutionStatus)
			argPos++
		}
		if filter.InputTransformerName != "" {
			conditions = append(conditions, fmt.Sprintf("le.input_transformer_name = $%d", argPos))
			args = append(args, filter.InputTransformerName)
			argPos++
		}
		if filter.TargetStateMachineName != "" {
			conditions = append(conditions, fmt.Sprintf("le.target_state_machine_name = $%d", argPos))
			args = append(args, filter.TargetStateMachineName)
			argPos++
		}
		if filter.TargetExecutionID != "" {
			conditions = append(conditions, fmt.Sprintf("le.target_execution_id = $%d", argPos))
			args = append(args, filter.TargetExecutionID)
			argPos++
		}
		if !filter.CreatedAfter.IsZero() {
			conditions = append(conditions, fmt.Sprintf("le.created_at >= $%d", argPos))
			args = append(args, filter.CreatedAfter)
			argPos++
		}
		if !filter.CreatedBefore.IsZero() {
			conditions = append(conditions, fmt.Sprintf("le.created_at <= $%d", argPos))
			args = append(args, filter.CreatedBefore)
		}
	}

	// Build query
	var query string
	if needsJoin {
		query = "SELECT COUNT(*) FROM linked_executions le INNER JOIN executions e ON le.source_execution_id = e.execution_id"
	} else {
		query = "SELECT COUNT(*) FROM linked_executions le"
	}

	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}

	var count int64
	err := ps.db.QueryRowContext(ctx, query, args...).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("failed to count linked executions: %w", err)
	}

	return count, nil
}

// ListNonLinkedExecutions lists executions that have no linked executions matching the filter criteria
// This allows finding executions that don't have specific types of linked executions
// For example: executions with no SUCCEEDED linked executions from a specific state
//

func (ps *PostgresRepository) ListNonLinkedExecutionsAnyState(ctx context.Context, executionFilter *ExecutionFilter, linkedExecutionFilter *LinkedExecutionFilter) ([]*ExecutionRecord, error) {
	query, args := ps.buildNonLinkedExecutionsQuery(executionFilter, linkedExecutionFilter)
	return ps.executeNonLinkedExecutionsQuery(ctx, query, args)
}

func (ps *PostgresRepository) buildNonLinkedExecutionsQuery(executionFilter *ExecutionFilter, linkedExecutionFilter *LinkedExecutionFilter) (query string, args []interface{}) {
	builder := newNonLinkedExecutionsQueryBuilder(executionFilter, linkedExecutionFilter)
	return builder.build()
}

type nonLinkedExecutionsQueryBuilder struct {
	linkedFilter *LinkedExecutionFilter
	execFilter   *ExecutionFilter
	args         []interface{}
	argPos       int
}

func newNonLinkedExecutionsQueryBuilder(executionFilter *ExecutionFilter, linkedExecutionFilter *LinkedExecutionFilter) *nonLinkedExecutionsQueryBuilder {
	return &nonLinkedExecutionsQueryBuilder{
		linkedFilter: linkedExecutionFilter,
		execFilter:   executionFilter,
		args:         make([]interface{}, 0),
		argPos:       1,
	}
}

func (ps *PostgresRepository) executeNonLinkedExecutionsQuery(ctx context.Context, query string, args []interface{}) ([]*ExecutionRecord, error) {
	rows, err := ps.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to list non-linked executions: %w", err)
	}
	defer ps.closeRows(rows)

	return ps.scanExecutionRows(rows)
}

func (ps *PostgresRepository) closeRows(rows *sql.Rows) {
	if err := rows.Close(); err != nil {
		log.Printf("Failed to close rows: %v\n", err)
	}
}

func (ps *PostgresRepository) scanExecutionRows(rows *sql.Rows) ([]*ExecutionRecord, error) {
	var executions []*ExecutionRecord

	for rows.Next() {
		exec, err := ps.scanSingleExecution(rows)
		if err != nil {
			return nil, err
		}
		executions = append(executions, exec)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating executions: %w", err)
	}

	return executions, nil
}

func (ps *PostgresRepository) scanSingleExecution(rows *sql.Rows) (*ExecutionRecord, error) {
	var exec ExecutionRecord
	var inputJSON, outputJSON, metadataJSON, recoveryMetadataJSON []byte
	var endTime sql.NullTime
	var errorMsg sql.NullString
	var historySequenceNumber int
	var createdAt, updatedAt sql.NullTime

	err := rows.Scan(
		&exec.ExecutionID,
		&exec.StateMachineID,
		&exec.Name,
		&inputJSON,
		&outputJSON,
		&exec.Status,
		&exec.StartTime,
		&endTime,
		&exec.CurrentState,
		&errorMsg,
		&metadataJSON,
		&recoveryMetadataJSON,
		&historySequenceNumber,
		&createdAt,
		&updatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to scan execution: %w", err)
	}

	if err := ps.unmarshalExecutionJSON(&exec, inputJSON, outputJSON, metadataJSON); err != nil {
		return nil, err
	}

	if len(recoveryMetadataJSON) > 0 {
		var recoveryMeta RecoveryMetadata
		if err := json.Unmarshal(recoveryMetadataJSON, &recoveryMeta); err != nil {
			return nil, fmt.Errorf("failed to unmarshal recovery metadata: %w", err)
		}
		exec.RecoveryMetadata = &recoveryMeta
	}

	if endTime.Valid {
		exec.EndTime = &endTime.Time
	}
	if errorMsg.Valid {
		exec.Error = errorMsg.String
	}
	if createdAt.Valid {
		exec.CreatedAt = createdAt.Time
	}
	if updatedAt.Valid {
		exec.UpdatedAt = updatedAt.Time
	}

	exec.HistorySequenceNumber = historySequenceNumber

	return &exec, nil
}

func (ps *PostgresRepository) unmarshalExecutionJSON(exec *ExecutionRecord, inputJSON, outputJSON, metadataJSON []byte) error {
	if inputJSON != nil {
		if err := json.Unmarshal(inputJSON, &exec.Input); err != nil {
			return fmt.Errorf("failed to unmarshal input: %w", err)
		}
	}
	if outputJSON != nil {
		if err := json.Unmarshal(outputJSON, &exec.Output); err != nil {
			return fmt.Errorf("failed to unmarshal output: %w", err)
		}
	}
	if metadataJSON != nil {
		if err := json.Unmarshal(metadataJSON, &exec.Metadata); err != nil {
			return fmt.Errorf("failed to unmarshal metadata: %w", err)
		}
	}
	return nil
}

func (b *nonLinkedExecutionsQueryBuilder) addPagination(baseQuery string) string {
	if b.execFilter == nil {
		baseQuery += " ORDER BY e.execution_id, e.start_time DESC"
		return baseQuery
	}

	// Add ordering first - must include execution_id for DISTINCT ON
	baseQuery += " ORDER BY e.execution_id, e.start_time DESC"

	// Add limit
	if b.execFilter.Limit > 0 {
		baseQuery += fmt.Sprintf(" LIMIT $%d", b.argPos)
		b.args = append(b.args, b.execFilter.Limit)
		b.argPos++
	}

	// Add offset
	if b.execFilter.Offset > 0 {
		baseQuery += fmt.Sprintf(" OFFSET $%d", b.argPos)
		b.args = append(b.args, b.execFilter.Offset)
		b.argPos++
	}

	// Add additional execution filters from execFilter
	baseQuery = b.addExecutionFilterConditions(baseQuery)

	return baseQuery
}

func (b *nonLinkedExecutionsQueryBuilder) addExecutionFilterConditions(baseQuery string) string {
	if b.execFilter == nil {
		return baseQuery
	}

	if b.execFilter.Name != "" {
		baseQuery += fmt.Sprintf(" AND e.name ILIKE $%d", b.argPos)
		b.args = append(b.args, "%"+b.execFilter.Name+"%")
		b.argPos++
	}

	if !b.execFilter.StartAfter.IsZero() {
		baseQuery += fmt.Sprintf(" AND e.start_time >= $%d", b.argPos)
		b.args = append(b.args, b.execFilter.StartAfter)
		b.argPos++
	}

	if !b.execFilter.StartBefore.IsZero() {
		baseQuery += fmt.Sprintf(" AND e.start_time <= $%d", b.argPos)
		b.args = append(b.args, b.execFilter.StartBefore)
		b.argPos++
	}

	return baseQuery
}

func (b *nonLinkedExecutionsQueryBuilder) buildBaseQuery(subQuery string) string {
	return fmt.Sprintf(`
        SELECT DISTINCT ON (e.execution_id)
            e.execution_id,
            e.state_machine_id,
            e.name,
            e.input,
            e.output,
            e.status,
            e.start_time,
            e.end_time,
            e.current_state,
            e.error,
            e.metadata,
            e.recovery_metadata,
            e.history_sequence_number,
            e.created_at,
            e.updated_at
        FROM executions e
        LEFT JOIN (%s) AS filtered_links ON e.execution_id = filtered_links.source_execution_id
        WHERE filtered_links.source_execution_id IS NULL
    `, subQuery)
}

func (b *nonLinkedExecutionsQueryBuilder) addExecutionFilters(baseQuery string) string {
	if b.linkedFilter == nil {
		return baseQuery
	}

	var execConditions []string

	b.addExecutionCondition(&execConditions, b.linkedFilter.SourceStateMachineID != "",
		"e.state_machine_id = $%d", b.linkedFilter.SourceStateMachineID)
	b.addExecutionCondition(&execConditions, b.linkedFilter.SourceExecutionID != "",
		"e.execution_id = $%d", b.linkedFilter.SourceExecutionID)
	b.addExecutionCondition(&execConditions, b.linkedFilter.SourceExecutionStatus != "",
		"e.status = $%d", b.linkedFilter.SourceExecutionStatus)

	if len(execConditions) > 0 {
		baseQuery += " AND " + strings.Join(execConditions, " AND ")
	}

	return baseQuery
}

func (b *nonLinkedExecutionsQueryBuilder) addExecutionCondition(conditions *[]string, add bool, format string, value interface{}) {
	if add {
		*conditions = append(*conditions, fmt.Sprintf(format, b.argPos))
		b.args = append(b.args, value)
		b.argPos++
	}
}

func (b *nonLinkedExecutionsQueryBuilder) build() (query string, args []interface{}) {
	b.argPos = 1
	b.args = make([]interface{}, 0)

	subQuery := b.buildSubquery()
	baseQuery := b.buildBaseQuery(subQuery)
	baseQuery = b.addStateHistoryFilter(baseQuery)
	baseQuery = b.addExecutionFilters(baseQuery)
	baseQuery = b.addPagination(baseQuery)

	return baseQuery, b.args
}

func (b *nonLinkedExecutionsQueryBuilder) buildSubquery() string {
	if b.linkedFilter == nil {
		return "SELECT le.source_execution_id FROM linked_executions le"
	}

	var subConditions []string

	b.addSubqueryCondition(&subConditions, b.linkedFilter.SourceStateName != "",
		"le.source_state_name = $%d", b.linkedFilter.SourceStateName)
	b.addSubqueryCondition(&subConditions, b.linkedFilter.InputTransformerName != "",
		"le.input_transformer_name = $%d", b.linkedFilter.InputTransformerName)
	b.addSubqueryCondition(&subConditions, b.linkedFilter.TargetStateMachineName != "",
		"le.target_state_machine_name = $%d", b.linkedFilter.TargetStateMachineName)
	b.addSubqueryCondition(&subConditions, !b.linkedFilter.CreatedAfter.IsZero(),
		"le.created_at >= $%d", b.linkedFilter.CreatedAfter)
	b.addSubqueryCondition(&subConditions, !b.linkedFilter.CreatedBefore.IsZero(),
		"le.created_at <= $%d", b.linkedFilter.CreatedBefore)

	if len(subConditions) == 0 {
		return "SELECT le.source_execution_id FROM linked_executions le"
	}

	return "SELECT le.source_execution_id FROM linked_executions le WHERE " +
		strings.Join(subConditions, " AND ")
}

func (b *nonLinkedExecutionsQueryBuilder) addSubqueryCondition(conditions *[]string, add bool, format string, value interface{}) {
	if add {
		*conditions = append(*conditions, fmt.Sprintf(format, b.argPos))
		b.args = append(b.args, value)
		b.argPos++
	}
}

func (b *nonLinkedExecutionsQueryBuilder) addStateHistoryFilter(baseQuery string) string {
	// Add INNER JOIN with state_history to filter only executions that have corresponding states
	if b.linkedFilter != nil && b.linkedFilter.SourceStateName != "" {
		// Filter by specific state name
		baseQuery = strings.Replace(baseQuery, "FROM executions e",
			fmt.Sprintf("FROM executions e INNER JOIN state_history sh ON e.execution_id = sh.execution_id AND sh.state_name = $%d", b.argPos), 1)
		b.args = append(b.args, b.linkedFilter.SourceStateName)
		b.argPos++
	} else {
		// Filter executions that have any state history
		baseQuery = strings.Replace(baseQuery, "FROM executions e",
			"FROM executions e INNER JOIN state_history sh ON e.execution_id = sh.execution_id", 1)
	}
	return baseQuery
}

// ListStateHistory retrieves paginated state history with cursor support.
func (ps *PostgresRepository) ListStateHistory(ctx context.Context, executionID string, afterSequenceNumber *int, limit int, order string) ([]*StateHistoryRecord, int64, error) {
	if executionID == "" {
		return nil, 0, errors.New("execution_id is required")
	}

	var totalCount int64
	countQuery := "SELECT COUNT(*) FROM state_history WHERE execution_id = $1"
	if err := ps.db.QueryRowContext(ctx, countQuery, executionID).Scan(&totalCount); err != nil {
		return nil, 0, fmt.Errorf("failed to count state history: %w", err)
	}

	dir := orderASC
	if strings.EqualFold(order, "desc") {
		dir = orderDESC
	}

	query := `
		SELECT id, execution_id, state_name, state_type, input, output,
			status, start_time, end_time, error, retry_count, sequence_number, metadata
		FROM state_history
		WHERE execution_id = $1
	`
	args := []interface{}{executionID}
	argPos := 2

	if afterSequenceNumber != nil {
		query += fmt.Sprintf(" AND sequence_number > $%d", argPos)
		args = append(args, *afterSequenceNumber)
		argPos++
	}

	query += fmt.Sprintf(" ORDER BY sequence_number %s", dir)

	if limit > 0 {
		query += fmt.Sprintf(" LIMIT $%d", argPos)
		args = append(args, limit)
	}

	rows, err := ps.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to query state history: %w", err)
	}
	defer ps.closeRows(rows)

	var history []*StateHistoryRecord
	for rows.Next() {
		record := &StateHistoryRecord{}
		var inputJSON, outputJSON, metadataJSON []byte
		var endTime sql.NullTime
		var errorStr sql.NullString

		err := rows.Scan(
			&record.ID, &record.ExecutionID, &record.StateName, &record.StateType,
			&inputJSON, &outputJSON, &record.Status, &record.StartTime,
			&endTime, &errorStr, &record.RetryCount, &record.SequenceNumber, &metadataJSON,
		)
		if err != nil {
			return nil, 0, fmt.Errorf("failed to scan state history: %w", err)
		}

		if err := record.unmarshalFields(inputJSON, outputJSON, metadataJSON); err != nil {
			return nil, 0, err
		}
		record.setNullableFields(endTime, errorStr)

		history = append(history, record)
	}

	if err = rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("error iterating state history: %w", err)
	}

	return history, totalCount, nil
}

// GetDashboardStats returns aggregated dashboard statistics.
func (ps *PostgresRepository) GetDashboardStats(ctx context.Context) (*DashboardStats, error) {
	stats := &DashboardStats{}

	// 1. Status counts (30 days)
	statusRows, err := ps.db.QueryContext(ctx, `
		SELECT status, COUNT(*) as cnt
		FROM executions
		WHERE start_time >= NOW() - INTERVAL '30 days'
		GROUP BY status
		HAVING COUNT(*) > 0
	`)
	if err != nil {
		return nil, fmt.Errorf("failed to query status counts: %w", err)
	}
	defer ps.closeRows(statusRows)

	for statusRows.Next() {
		var sc StatusCount
		if err := statusRows.Scan(&sc.Status, &sc.Count); err != nil {
			return nil, fmt.Errorf("failed to scan status count: %w", err)
		}
		stats.StatusCounts = append(stats.StatusCounts, sc)
	}
	if err := statusRows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating status counts: %w", err)
	}

	// 2. Duration stats (7 days, SUCCEEDED only)
	var avgDur, maxDur, minDur sql.NullFloat64
	err = ps.db.QueryRowContext(ctx, `
		SELECT
			AVG(EXTRACT(EPOCH FROM (end_time - start_time))),
			MAX(EXTRACT(EPOCH FROM (end_time - start_time))),
			MIN(EXTRACT(EPOCH FROM (end_time - start_time)))
		FROM executions
		WHERE status = 'SUCCEEDED'
		  AND start_time >= NOW() - INTERVAL '7 days'
		  AND end_time IS NOT NULL
	`).Scan(&avgDur, &maxDur, &minDur)
	if err != nil {
		return nil, fmt.Errorf("failed to query duration stats: %w", err)
	}
	if avgDur.Valid {
		stats.DurationStats = &DurationStats{
			AvgDuration: &avgDur.Float64,
			MaxDuration: &maxDur.Float64,
			MinDuration: &minDur.Float64,
		}
	}

	// 3. Total executions (30 days)
	err = ps.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM executions
		WHERE start_time >= NOW() - INTERVAL '30 days'
	`).Scan(&stats.TotalExecutions)
	if err != nil {
		return nil, fmt.Errorf("failed to count total executions: %w", err)
	}

	// 4. Recent failures
	stats.RecentFailures, err = ps.queryRecentFailures(ctx)
	if err != nil {
		return nil, err
	}

	// 5. Total state machines (all time)
	err = ps.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM state_machines").Scan(&stats.TotalStateMachines)
	if err != nil {
		return nil, fmt.Errorf("failed to count state machines: %w", err)
	}

	// 6. Timestamp
	err = ps.db.QueryRowContext(ctx, "SELECT NOW()").Scan(&stats.Timestamp)
	if err != nil {
		return nil, fmt.Errorf("failed to get timestamp: %w", err)
	}

	return stats, nil
}

func (ps *PostgresRepository) queryRecentFailures(ctx context.Context) ([]*DashboardFailure, error) {
	failRows, err := ps.db.QueryContext(ctx, `
		SELECT execution_id, state_machine_id, name, status, start_time, current_state, error
		FROM executions
		WHERE status = 'FAILED'
		ORDER BY start_time DESC
		LIMIT 10
	`)
	if err != nil {
		return nil, fmt.Errorf("failed to query recent failures: %w", err)
	}
	defer ps.closeRows(failRows)

	var failures []*DashboardFailure
	for failRows.Next() {
		f := &DashboardFailure{}
		var startTime sql.NullTime
		var errorStr sql.NullString
		if err := failRows.Scan(&f.ExecutionID, &f.StateMachineID, &f.Name, &f.Status, &startTime, &f.CurrentState, &errorStr); err != nil {
			return nil, fmt.Errorf("failed to scan failure: %w", err)
		}
		if startTime.Valid {
			f.StartTime = &startTime.Time
		}
		if errorStr.Valid {
			f.Error = errorStr.String
		}
		failures = append(failures, f)
	}
	if err := failRows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating failures: %w", err)
	}
	return failures, nil
}

// GetDistinctStateStatuses returns distinct (state_name, status) pairs from state_history.
func (ps *PostgresRepository) GetDistinctStateStatuses(ctx context.Context, stateMachineID string, executionLimit int) ([]*StateStatusPair, error) {
	query := `
		SELECT DISTINCT sh.state_name, sh.status
		FROM state_history sh
		WHERE sh.execution_id IN (
			SELECT execution_id
			FROM executions
			WHERE state_machine_id = $1
			ORDER BY start_time DESC
			LIMIT $2
		)
	`

	rows, err := ps.db.QueryContext(ctx, query, stateMachineID, executionLimit)
	if err != nil {
		return nil, fmt.Errorf("failed to query distinct state statuses: %w", err)
	}
	defer ps.closeRows(rows)

	var pairs []*StateStatusPair
	for rows.Next() {
		p := &StateStatusPair{}
		if err := rows.Scan(&p.StateName, &p.Status); err != nil {
			return nil, fmt.Errorf("failed to scan state status pair: %w", err)
		}
		pairs = append(pairs, p)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating state status pairs: %w", err)
	}

	return pairs, nil
}

// DeleteLinkedExecutions deletes linked-execution records by IDs or by filter.
func (ps *PostgresRepository) DeleteLinkedExecutions(ctx context.Context, ids []string, filter *LinkedExecutionFilter) (deleted int64, deletedIDs []string, err error) {
	if len(ids) == 0 && (filter == nil || *filter == (LinkedExecutionFilter{})) {
		return 0, nil, fmt.Errorf("refusing wide delete: both ids and filter are empty")
	}

	if len(ids) > 0 {
		query := "DELETE FROM linked_executions WHERE id = ANY($1)"
		result, err := ps.db.ExecContext(ctx, query, pq.Array(ids))
		if err != nil {
			return 0, nil, fmt.Errorf("failed to delete linked executions by ids: %w", err)
		}
		count, _ := result.RowsAffected()
		return count, ids, nil
	}

	// Delete by filter
	var conditions []string
	var args []interface{}

	_ = ps.addLinkedExecutionFilterConditions(filter, &conditions, &args, 1)

	query := "DELETE FROM linked_executions le"
	needsJoin := filter.SourceExecutionStatus != ""
	if needsJoin {
		query = "DELETE FROM linked_executions le USING executions e WHERE le.source_execution_id = e.execution_id"
		if len(conditions) > 0 {
			query += " AND " + strings.Join(conditions, " AND ")
		}
	} else if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}

	result, err := ps.db.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, nil, fmt.Errorf("failed to delete linked executions by filter: %w", err)
	}
	count, _ := result.RowsAffected()
	return count, nil, nil
}

// GetExecutionStartTime returns the earliest state-history execution_start_time.
func (ps *PostgresRepository) GetExecutionStartTime(ctx context.Context, executionID string) (*time.Time, error) {
	query := `
		SELECT execution_start_time
		FROM state_history
		WHERE execution_id = $1
		ORDER BY sequence_number ASC
		LIMIT 1
	`

	var t time.Time
	err := ps.db.QueryRowContext(ctx, query, executionID).Scan(&t)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("no state history found for execution: %s", executionID)
		}
		return nil, fmt.Errorf("failed to get execution start time: %w", err)
	}

	return &t, nil
}

// FindOrphanedExecutions finds executions that have been RUNNING longer than the specified threshold
func (ps *PostgresRepository) FindOrphanedExecutions(ctx context.Context, stateMachineID string, threshold time.Duration) ([]*ExecutionRecord, error) {
	cutoffTime := time.Now().Add(-threshold)

	query := `
		SELECT 
			execution_id,
			state_machine_id,
			name,
			input,
			output,
			status,
			start_time,
			end_time,
			current_state,
			error,
			metadata,
			recovery_metadata
		FROM executions
		WHERE status = $1
		  AND start_time < $2
	`
	args := []interface{}{StatusRunning, cutoffTime}

	if stateMachineID != "" {
		query += " AND state_machine_id = $3"
		args = append(args, stateMachineID)
	}

	query += " ORDER BY start_time ASC"

	rows, err := ps.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query orphaned executions: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			log.Printf("Warning: failed to close rows: %v\n", err)
		}
	}()

	executions, err := ps.scanExecutionRows(rows)
	if err != nil {
		return nil, fmt.Errorf("failed to scan execution rows: %w", err)
	}

	return executions, nil
}

// The rest of the builder methods as defined above...

// SaveParallelExecution saves a parallel branch record. An existing record is kept.
func (ps *PostgresRepository) SaveParallelExecution(ctx context.Context, record *ParallelExecutionRecord) error {
	outputJSON, err := marshalBranchOutput(record.BranchOutput)
	if err != nil {
		return err
	}

	_, err = ps.db.ExecContext(ctx, `
		INSERT INTO parallel_executions (
			id, parallel_id, parent_exec_id, parent_sm_id, parent_state_name,
			branch_index, branch_exec_id, branch_sm_id, status, branch_output, failure_policy
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		ON CONFLICT (id) DO NOTHING`,
		record.ID, record.ParallelID, record.ParentExecID, record.ParentSMID, record.ParentStateName,
		record.BranchIndex, record.BranchExecID, record.BranchSMID, record.Status, outputJSON, record.FailurePolicy,
	)
	if err != nil {
		return fmt.Errorf("failed to save parallel execution: %w", err)
	}
	return nil
}

// GetParallelExecutions retrieves all branch records of a parallel execution in branch order.
func (ps *PostgresRepository) GetParallelExecutions(ctx context.Context, parallelID string) ([]*ParallelExecutionRecord, error) {
	rows, err := ps.db.QueryContext(ctx, `
		SELECT id, parallel_id, parent_exec_id, parent_sm_id, parent_state_name,
			branch_index, branch_exec_id, branch_sm_id, status, branch_output, failure_policy
		FROM parallel_executions
		WHERE parallel_id = $1
		ORDER BY branch_index ASC`, parallelID)
	if err != nil {
		return nil, fmt.Errorf("failed to get parallel executions: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			log.Printf("Warning: failed to close rows: %v\n", err)
		}
	}()

	var records []*ParallelExecutionRecord
	for rows.Next() {
		record := &ParallelExecutionRecord{}
		var outputJSON []byte
		if err := rows.Scan(
			&record.ID, &record.ParallelID, &record.ParentExecID, &record.ParentSMID, &record.ParentStateName,
			&record.BranchIndex, &record.BranchExecID, &record.BranchSMID, &record.Status, &outputJSON, &record.FailurePolicy,
		); err != nil {
			return nil, fmt.Errorf("failed to scan parallel execution: %w", err)
		}
		if len(outputJSON) > 0 {
			if err := json.Unmarshal(outputJSON, &record.BranchOutput); err != nil {
				return nil, fmt.Errorf("failed to unmarshal branch output: %w", err)
			}
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to read parallel executions: %w", err)
	}
	return records, nil
}

// UpdateParallelBranchStatus moves a RUNNING branch to a final status and stores
// its output. A branch that already has a final status is left as is.
func (ps *PostgresRepository) UpdateParallelBranchStatus(ctx context.Context, parallelID string, branchIndex int, status string, output interface{}) error {
	outputJSON, err := marshalBranchOutput(output)
	if err != nil {
		return err
	}

	result, err := ps.db.ExecContext(ctx, `
		UPDATE parallel_executions
		SET status = $1, branch_output = COALESCE($2::jsonb, branch_output), updated_at = CURRENT_TIMESTAMP
		WHERE parallel_id = $3 AND branch_index = $4 AND status = $5`,
		status, outputJSON, parallelID, branchIndex, parallelBranchRunning)
	if err != nil {
		return fmt.Errorf("failed to update parallel branch status: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to update parallel branch status: %w", err)
	}
	if affected > 0 {
		return nil
	}

	var exists bool
	if err := ps.db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM parallel_executions WHERE parallel_id = $1 AND branch_index = $2)`,
		parallelID, branchIndex).Scan(&exists); err != nil {
		return fmt.Errorf("failed to check parallel branch: %w", err)
	}
	if !exists {
		return fmt.Errorf("parallel branch not found: parallel_id=%s, branch_index=%d", parallelID, branchIndex)
	}
	return nil
}

// marshalBranchOutput encodes a branch output, mapping nil to SQL NULL.
func marshalBranchOutput(output interface{}) (sql.NullString, error) {
	if output == nil {
		return sql.NullString{}, nil
	}
	data, err := json.Marshal(output)
	if err != nil {
		return sql.NullString{}, fmt.Errorf("failed to marshal branch output: %w", err)
	}
	return sql.NullString{String: string(data), Valid: true}, nil
}
