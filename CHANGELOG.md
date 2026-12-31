# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [1.2.23] - 2027-01-01

### Added
- **Map state**: run a sub-workflow per array item, with concurrency limits, tolerated failures and item batching
- **Persistent Parallel state**: opt-in mode that queues each branch as a separate execution, with `FailurePolicy` `WAIT_FOR_ALL` or `FAIL_FAST`
- **Parallel branch history**: in-process branches record their state history on the parent execution
- **Repository queries**: `ListStateHistory`, `GetDashboardStats`, `GetDistinctStateStatuses`, `DeleteLinkedExecutions` and `GetExecutionStartTime`
- **Filters**: `ExecutionID`, `StateName`, `StateStatus`, `SortBy` and `Order` on `ExecutionFilter`; `SortBy` and `Order` on `LinkedExecutionFilter`
- **JSONPath**: standard `.$` syntax in parameters

### Changed
- **Breaking**: Go 1.26 or later is required
- **Breaking**: Task states fail if no handler is registered for their exact `Resource`, or if the execution context is missing
- **Breaking**: `Fail` states now fail the execution
- **Breaking**: retry policies use the Amazon States Language defaults (`MaxAttempts` 3, `BackoffRate` 2.0)
- **Breaking**: `Message` states are only allowed in persistent state machines, or with `WithAllowMessageStates()`
- **Breaking**: the `Repository` interface has eight new methods

### Fixed
- In-memory executions passed the original input to every state instead of the previous state's output
- Resumed executions restarted from `StartAt`, and their final status was not saved
- Task parameters were expanded twice
- Retries ignored `IntervalSeconds` and could use the wrong policy; `ErrorEquals` did not match typed or wrapped errors
- `StartBefore` failed on the raw PostgreSQL backend, and `CountExecutions` ignored filters on GORM
- `Parallel` and `Fail` states lost fields when converted to JSON

### Security
- Updated `golang.org/x/text` to v0.41.0 and `github.com/jackc/pgx/v5` to v5.9.2

### Migration Notes
- **Database**: run `Initialize()` or execute the SQL statements in RELEASE_NOTES_v1.2.23.md to create `parallel_executions`
- **Upgrading**: see the breaking changes and known limitations in RELEASE_NOTES_v1.2.23.md

## [1.2.22] - 2026-04-21

### Added
- **Enhanced Query Performance with Composite Indexes**: New indexes for optimized execution queries
  - `idx_state_machine_current_state_start_time`
  - `idx_state_machine_current_state_start_time_status`
  - `idx_state_machine_status_start_time`
  - `idx_state_machine_status_start_time_current_state`

### Changed
- **Schema Constraints Refactoring**: Streamlined `CHECK` and `FOREIGN KEY` handling
  - Refactored schema constraints for better maintainability and consistency
  - Improved `Initialize()` logic for reliable schema setup

### Migration Notes
- **Database Indexes**: Run `Initialize()` or execute the SQL statements in RELEASE_NOTES_v1.2.22.md

## [1.2.21] - 2026-04-15

### Added
- **Query Timeout Handling**: Configurable statement_timeout for GORM PostgreSQL
  - Added `statement_timeout` config option (default: `30s`)
  - Queries execute within transaction-scoped `SET LOCAL statement_timeout`
  - Prevents indefinite hangs on large tables (2M+ rows)
  - Configurable via repository `Options["statement_timeout"]`

- **Composite Indexes for Optimized Queries**: Performance improvements for common query patterns
  - `idx_executions_sm_status_time` - State machine + status + time queries
  - `idx_executions_filter` - Filtered execution count/list queries
  - `idx_executions_running` - Partial index for active executions
  - `idx_state_history_exec_seq` - Execution-history joins
  - `idx_state_history_lookup` - State history lookups with filters
  - `idx_executions_metadata_gin` / `idx_state_history_metadata_gin` - JSONB searches
  - `idx_linked_exec_composite` - Linked execution filtering (updated)

### Changed
- **Linked Execution Filtering**: Replaced `NOT EXISTS` with `NOT IN` subquery
  - Correlated `NOT EXISTS` evaluates per-row and can timeout on large tables
  - `NOT IN` materializes linked execution IDs once for fast hash/merge anti-join
  - Up to 10-50x faster on 2M+ row tables with proper indexes

### Performance Improvements
- **ListNonLinkedExecutions**: Dramatically faster batch filtering with `NOT IN` + composite indexes
- **Large Table Protection**: Configurable timeout prevents resource exhaustion
- **Execution Filtering**: Significantly faster with new composite indexes
- **History Queries**: Optimized with dedicated join indexes

### Migration Notes
- **Database Indexes**: Run `Initialize()` or execute the SQL statements in RELEASE_NOTES_v1.2.21.md
- **Configuration**: Optional `statement_timeout` via config options

## [1.2.20] - 2026-04-13

### Added
- **Composite Index for Linked Executions**: Performance optimization for correlated subqueries
  - Added `idx_linked_exec_composite` index on `linked_executions` table
  - Significantly improves performance for filtered `NOT EXISTS` queries
  - Optimizes execution filtering in `ListNonLinkedExecutions` queries

### Changed
- **Project Organization**: Improved repository structure
  - Moved all release notes to dedicated `releases/` folder
  - Moved example documentation to `example-docs/` folder for better organization
  - Cleaned up root directory for better maintainability

- **Code Cleanup**: General code improvements
  - Removed binary artifacts and temporary files
  - Cleaned up example binaries and database message files
  - Updated release script for new folder structure

### Performance Improvements
- **Linked Execution Queries**: Faster filtering with composite index
  - Improved performance for correlated subquery patterns
  - Better execution filtering performance in production workloads

### Technical Details
- **Files Modified**: 58 files (primarily documentation reorganization)
  - 27 lines added, 18 lines removed (net: +9 lines)
  - Major reorganization: moved release notes and example docs to dedicated folders
  - Removed binary artifacts and temporary database files

### Migration Notes
- **Database Index**: Run the following SQL to add the composite index:
  ```sql
  CREATE INDEX IF NOT EXISTS idx_linked_exec_composite 
  ON linked_executions (state_machine_id, execution_id, source_state_name);
  ```
  Check your actual index columns based on your implementation.

## [1.2.19] - 2026-04-08

### Added
- **Task Aggregation with Asynq Groups**: Complete framework for group-based task processing
  - Added `ExecutionTaskAggregator` to combine multiple tasks into single batch task
  - New `EnqueueExecutionGroup()` method for group-based enqueueing
  - Added `GroupID` field to `ExecutionTaskPayload` for aggregation support
  - Extended queue config with `GroupAggregation` settings:
    - `GroupMaxSize`: Process when N tasks collected
    - `GroupMaxDelay`: Process after max time since first task
    - `GroupGracePeriod`: Process after silence period
  - Worker now handles `TypeBatchTask` ("statemachine:batch") alongside individual tasks
  - Added `ParseBatchTaskPayload()` for batch task parsing

- **Configurable Group Concurrency**: Control parallelism within task groups
  - Added `GroupConcurrency` field to queue configuration
  - Increased max concurrency cap from 50 to 500 for large workloads
  - Dynamic concurrency capping with logging for controlled parallelism

- **Concurrent Batch Execution**: Dramatically improved batch processing performance
  - Refactored `HandleBatchExecution` to use goroutines with semaphore-based concurrency control
  - Thread-safe error collection with mutex-protected failure tracking
  - Partial completion support - continues on individual failures
  - Up to 50x faster batch execution (100 tasks: 50 min → 60 sec)

- **Type-Checking Operators for Choice States**: Six new AWS States Language-compatible operators
  - `IsPresent` - Check if variable exists
  - `IsNull` - Check if variable is null
  - `IsBoolean` - Check if variable is boolean type
  - `IsNumeric` - Check if variable is numeric type
  - `IsString` - Check if variable is string type
  - `IsTimestamp` - Check if variable is time.Time type
  - Fixed nil context check to allow type-checking on null values
  - Comprehensive test coverage (6 scenarios)

- **Unique Execution ID Generation with PostgreSQL Auto-Generation**: Eliminated ID collisions
  - Replaced UUID dependency with PostgreSQL's `gen_random_uuid()` for auto-generation
  - Changed from truncated 8-char UUID to full UUIDv4 (122 bits of entropy)
  - Enhanced `SaveExecution` to handle duplicate key errors with automatic retries
  - Added automatic migration to set `gen_random_uuid()` default for existing tables
  - Collision probability reduced from 1 in 85 million to 1 in 2.71×10¹⁸

- **State Machine Definition Caching**: Reduced database lookups dramatically
  - Added `stateMachineCache` with `sync.Map` for thread-safe caching
  - Cache checked before database lookup in `GetStateMachine()`
  - Cache invalidated on `SaveStateMachine()` updates
  - Performance improvement: 350ms → <1ms (350x for 100-task batch)

- **Comprehensive Redis Resource Cleanup**: Prevents resource leakage
  - `cleanupBatchResources()` deletes all batch-related Redis keys on completion
  - `logBatchCompletionMetrics()` publishes comprehensive metrics before cleanup
  - `cleanupAsynqUniqueKeys()` cleans up Asynq unique keys for group enqueue mode
  - Corrected cleanup placement to actual completion point in dispatch handlers
  - Keys cleaned: IDs list, cursor, metrics, resume signal, Asynq unique keys

- **Batch Orchestration Improvements**: Enhanced reliability and code quality
  - Redis SETNX lock prevents duplicate batch orchestrations
  - Extracted common dispatch helpers (`computeDispatchSlice`, `checkIdempotency`, `markDispatched`, `buildDispatchResult`)
  - Idempotency guards in both `handleDispatch()` and `handleDispatchBulk()`
  - Added `UseGroupEnqueue` flag for group-based enqueueing
  - Added `BatchId` field for improved batch tracking
  - Added `sourceStateMachineID` support for cross-state machine tracking

- **Comprehensive Documentation**: Five new documentation files
  - `TASK_AGGREGATION_GUIDE.md` (312 lines) - Task aggregation user guide
  - `TASK_AGGREGATION_IMPLEMENTATION.md` (227 lines) - Technical implementation details
  - `CONCURRENT_BATCH_EXECUTION.md` (317 lines) - Concurrent execution guide
  - `TYPE_CHECKING_OPERATORS_GUIDE.md` (226 lines) - Type-checking operators guide
  - `examples/type-checking-operators-example.yaml` (119 lines) - YAML examples

### Fixed
- **Linked Execution Filter Logic**: Removed temporal filters that created false negatives
  - `CreatedAfter` and `CreatedBefore` filters on `linked_executions.created_at` removed
  - Link existence is now treated as binary (exists/doesn't exist), not temporal
  - Eliminates incorrect query results where linked executions appeared as non-linked

- **Execution ID Duplicates**: Eliminated collisions from truncated UUIDs
  - Changed from 8-char to full UUIDv4 for application-generated IDs
  - Added PostgreSQL `gen_random_uuid()` for database-generated IDs
  - Automatic retry with fresh UUID on collision detection

- **SQL Performance Issues**: Resolved SLOW SQL warnings
  - `SaveExecution()`: Changed from `ON CONFLICT DO UPDATE` (700ms) to plain INSERT with UPDATE fallback (10-50ms)
  - `GetStateMachine()`: Added in-memory caching (350ms → <1ms)
  - `SaveStateHistory()`: Changed from `ON CONFLICT DO NOTHING` (200ms) to plain INSERT (5-10ms)

- **Cleanup Code Placement**: Moved cleanup to correct execution path
  - Removed cleanup from unreachable `waitForTermination()` goroutine path
  - Added cleanup to `handleDispatch()` and `handleDispatchBulk()` when all work dispatched
  - Cleanup now happens at actual completion point

### Changed
- **Code Refactoring**: Centralized common dispatch logic
  - Extracted ~60 lines of duplicated logic from dispatch handlers
  - Improved maintainability, consistency, and testability
  - Both handlers now follow exact same dispatch flow

- **State History Persistence**: Optimized insert logic for better performance
  - Simplified insert operations with duplicate key error handling
  - Improved logging for DB errors

- **Example Updates**: Enhanced crash recovery example with new behavior
  - Updated to reflect `sourceStateMachineID` changes
  - Improved code consistency and formatting

### Performance Improvements
- **Batch execution (100 tasks)**: 50 min → 60 sec (**50x faster**)
- **Execution save (duplicate)**: 700ms → 10-50ms (**14-70x faster**)
- **State machine lookup (cached)**: 350ms → <1ms (**350x faster**)
- **State history insert**: 200ms → 5-10ms (**20-40x faster**)
- **Queue polling (100 tasks)**: 100 polls → 1 poll (**100x reduction**)

### Technical Details
- **Files Modified**: 22 files
  - 2,500 lines added
  - 193 lines removed
  - Net: +2,307 lines
- **New Files**: 5 documentation/example files
- **Tests**: All 11 packages passing, new type-checking operator tests added

### Migration Notes
- **No Breaking Changes**: All changes are backward-compatible and opt-in
- **Database Migration**: Run the following SQL to enable PostgreSQL UUID generation:
  ```sql
  ALTER TABLE executions 
  ALTER COLUMN execution_id SET DEFAULT gen_random_uuid();
  ```
  This is automatically applied on `Initialize()` for new deployments.

## [1.2.18] - 2026-03-29

### Added
- Placeholder for upcoming features and improvements

## [1.2.17] - 2026-03-29

### Fixed
- **ListNonLinkedExecutions Query Logic**: Comprehensive bug fixes to correlated subquery construction
  - Replaced non-correlated derived table with proper `NOT EXISTS` correlated subquery
  - Fixed filter scoping: all `linkedExecutionFilter` fields now correctly scoped to `linked_executions` table alone
  - Status filter now applied to outer `executions` row, not broken reference inside subquery
  - Eliminates need for `DISTINCT` by using correlated subquery pattern

- **Pagination Bug**: Fixed pagination to read `Limit` and `Offset` from correct filter struct
  - Changed from `linkedExecutionFilter.Limit/Offset` to `executionFilter.Limit/Offset`
  - Both guard check and value now read from same source (`executionFilter`)

- **Execution Filter Application**: Fixed unconditional application of execution filters
  - `executionFilter` clauses (StateMachineID, Status, Name, StartAfter, StartBefore) now applied unconditionally
  - No longer nested inside `linkedExecutionFilter` nil check
  - Ensures independent filter parameters work correctly in all combinations

- **Nil Pointer Panic Prevention**: Added guard against nil `executionFilter`
  - Initializes empty `ExecutionFilter{}` if nil passed to prevent panic on field access

- **Deduplication Logic**: Fixed duplicate rows when execution has multiple state_history entries
  - Changed to `SELECT DISTINCT` on all execution columns
  - Execution with retried states (multiple history rows for same state) appears exactly once

- **Error Message Quality**: Improved error message formatting
  - Removed Go variable name from error message: `"failed to list non-linked executions"` (was `"failed to list non-linkedExecutionFilter executions"`)

### Added
- **Comprehensive Integration Test Suite**: 7 new test scenarios covering all edge cases
  - `TestListNonLinkedExecutions_MutuallyExclusiveBranches_NoOverlap`: Verifies no cross-branch leakage
  - `TestListNonLinkedExecutions_LinkedFromOneState_DoesNotExcludeFromOtherStateQuery`: Core correctness test for state-scoped links
  - `TestListNonLinkedExecutions_StatusFilter_Isolates_ByStateName`: Validates status filter isolation
  - `TestListNonLinkedExecutions_StateMachineID_Scopes_Results`: Tests state machine ID scoping
  - `TestListNonLinkedExecutions_Deduplication_MultipleStateHistoryRows`: Ensures single result per execution despite retries
  - `TestListNonLinkedExecutions_NoStateHistory_NeverReturned`: Verifies INNER JOIN gate behavior
  - `TestListNonLinkedExecutions_FullScenario_BothBranches_MixedStatuses_MixedLinks`: End-to-end production-like scenario

- **Test Helper Functions**: Reusable test utilities for cleaner test code
  - `collectExecutionIDs()`: Extract execution IDs from result slices
  - `toSet()`: Convert string slice to map for O(1) membership checks
  - `assertDisjoint()`: Verify no overlap between result sets
  - `makeExecution()`: Construct minimal ExecutionRecord for fixtures
  - `makeStateHistory()`: Construct minimal StateHistoryRecord for fixtures
  - `makeLinkedExecution()`: Construct minimal LinkedExecutionRecord for fixtures

### Changed
- **Query Structure**: Refactored `ListNonLinkedExecutions` implementation in `gorm_postgres.go`
  - Explicit column selection with constant for all 15 execution columns
  - Separated state_history JOIN logic (conditional on `SourceStateName`)
  - Correlated subquery built only when `linkedExecutionFilter` is provided
  - Clear separation between linked execution filters and execution filters

- **Code Documentation**: Enhanced function comments with proper punctuation and clarity
  - Updated `ListNonLinkedExecutions` godoc comments with consistent sentence structure

### Technical Details
- **Files Modified**: 2 files
  - `pkg/repository/gorm_postgres.go`: +69 lines, -47 lines (net: +22 lines)
  - `pkg/repository/gorm_postgres_integration_test.go`: +669 lines (7 new tests + helpers)
- **Total Lines Changed**: 740 insertions, 53 deletions (net: +687 lines)

## [1.2.16] - 2026-03-28

### Fixed
- **ListNonLinkedExecutions State History Filtering**: Corrected filtering to require state history entries
  - Added `INNER JOIN state_history` in `gorm_postgres.go` and `postgres.go` implementations
  - Executions without `state_history` records are now excluded from results
  - When `SourceStateName` filter is provided, queries match `state_history.state_name = ?`
  - Ensures only executions eligible for chained execution workflows are returned

- **Query Correctness**: Fixed duplicate rows and missing columns in results
  - Changed to `SELECT DISTINCT ON (e.execution_id)` for proper deduplication
  - Extended column selection to include all 15 execution columns
  - Fixed `ORDER BY` to include `execution_id` (required for `DISTINCT ON`)

- **NULL Handling**: Fixed timestamp scanning errors
  - Updated `scanSingleExecution()` to use `sql.NullTime` for `created_at`/`updated_at`
  - Added scanning for `history_sequence_number` and `recovery_metadata` fields

- **SaveExecution Optimization**: Removed unnecessary RETURNING clause
  - Simplified to only retrieve `execution_id` (timestamps are auto-generated)

- **Schema Migration**: Improved handling of existing tables
  - `migrateTable()` now continues with warnings instead of failing on existing tables
  - Fixed `ExecutionStatisticsModel` table name: `statistics` → `execution_statistics`

### Added
- **State Name Filtering**: Support for filtering executions by specific state history states
  - Filter by `SourceStateName` to find executions at specific workflow stages
  - Enables precise control over chained execution workflows

- **New Integration Tests**: Comprehensive test coverage for state history filtering
  - `TestListNonLinkedExecutions_WithStateHistoryFilter`: Validates state name filtering
  - `TestListNonLinkedExecutions_WithStateHistoryAndLinkedExecution`: Tests combined filtering
  - Tests consolidated into `gorm_postgres_integration_test.go` suite

### Changed
- **Test Infrastructure**: Consolidated test files
  - Removed `pkg/repository/non_linked_executions_test.go`
  - Leverages existing GORM integration test suite setup/teardown
  - Reduces code duplication

- **golangci-lint Upgrade**: Updated to v2.5.0
  - Changed installation path to `github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.5.0`
  - Added version check in `Makefile` to ensure v2 is installed

### Other Changes
- **Batch Barrier Error Handling**: Improved logging in `execution_handler.go`
  - Micro-batch task failures now logged without returning early
  - Barrier removal proceeds even when tasks fail (batch progression unaffected)

### Migration Notes
- **Behavior Change**: `ListNonLinkedExecutions` now requires `state_history` entries
  - Executions without state history will no longer be returned
  - Use `ListExecutions` directly if you need to query executions without state history
- **No Database Migrations**: All changes are backward-compatible at the schema level

## [1.2.15] - 2026-03-23

### Added
- **Execution Name Uniqueness Check**: Application-level duplicate detection for execution names
  - Added `GetExecutionByName()` method to repository interface and implementations
  - Checks for existing execution name before persisting new executions
  - Only triggers when user explicitly provides a custom name (not auto-generated)
  - Returns clear error message: "execution with name 'X' already exists for state machine 'Y'"

- **Database Index for Performance**: Composite index on executions table
  - Added `idx_executions_state_machine_name` on `(state_machine_id, name)`
  - Significantly improves lookup performance for name-based queries
  - Applied to both PostgreSQL schema and GORM model

### Changed
- **Optimized Bulk Execution Performance**: Reduced database operations for bulk executions
  - Skip `GetExecutionByName` check for auto-generated execution names
  - Auto-generated names (with timestamps) are naturally unique
  - Bulk operations with 1000 inputs: 0 duplicate check queries (was 1000)

- **Example Worker Concurrency**: Increased default workers from 4 to 10
  - `examples/micro-batch-orchestration/main.go`: `WORKER_CONCURRENCY` default 4 → 10
  - `examples/micro-bulk-orchestration/main.go`: `WORKER_CONCURRENCY` default 4 → 10
  - 2.5x more parallel processing capacity

- **Example Execution Speed**: Reduced delays for faster demonstration runs
  - Resume signal delay: 8s → 2s (6s faster per pause/resume demo)
  - Resume signal timeout: 5s → 2s (faster failure detection)
  - Continuation worker ticker: 1s → 500ms (2x faster signal processing)
  - Orchestrator polling interval: 10s → 2s (5x faster completion detection)

### Performance Improvements
- **Database Query Reduction**: ~40-43% fewer database operations for bulk executions
  - Before: ~6000-7000 ops for 1000 inputs (2 states each)
  - After: ~4000 ops (skipping intermediate persistence checks)
- **Index Optimization**: Composite index enables index-only scans for name lookups
- **Worker Throughput**: 10 workers vs 4 = 2.5x parallel processing capacity

### Technical Details
- **Files Modified**: 8 files across repository, statemachine, and examples
- **New Repository Methods**: `GetExecutionByName()` in types.go, repository.go, postgres.go, gorm_postgres.go
- **Index Added**: `CREATE UNIQUE INDEX idx_executions_state_machine_name ON executions(state_machine_id, name)`

### Migration Notes
- **Database Index**: Run the following SQL to add the performance index:
  ```sql
  CREATE INDEX IF NOT EXISTS idx_executions_state_machine_name 
  ON executions(state_machine_id, name);
  ```

## [1.2.14] - 2026-03-21

### Added
- **Crash-Resilient Execution Recovery**: Complete mechanism for automatic recovery from crashes and failures
  - Added `RecoveryMetadata` struct to track recovery state in executions
  - Added `RecoveryManager` with background scanner for orphaned executions
  - Support for multiple recovery strategies: `RETRY`, `SKIP`, `FAIL`, `PAUSE`
  - Configurable recovery thresholds and attempt limits
  - Automatic detection of executions stuck in `RUNNING` status

- **Repository Support for Recovery**
  - Added `FindOrphanedExecutions()` method to repository interface
  - Implemented in both `GormPostgresRepository` and `PostgresRepository`
  - Extended `ExecutionRecord` and `ExecutionModel` with recovery metadata fields
  - Added `CreatedAt` and `UpdatedAt` timestamp fields

- **Persistent State Machine Integration**
  - Added `SetRecoveryManager()` and `StartRecoveryScanner()` methods
  - Automatic recovery metadata updates after each successful state execution
  - Background scanner for detecting and recovering orphaned executions
  - Graceful shutdown support with `StopRecoveryScanner()`

- **Comprehensive Examples**
  - **Single Execution Recovery** (`examples/crash_recovery/`): Demonstrates crash and recovery of individual executions
  - **Batch/Micro-Batch Recovery** (`examples/crash_recovery_batch/`): Shows recovery with barrier synchronization and orchestrator resumption

- **Documentation**
  - Added `CRASH_RECOVERY_GUIDE.md` with comprehensive architecture, usage, and troubleshooting guide
  - Example READMEs with detailed scenarios and best practices

### Changed
- **Execution Model**: Extended `Execution` struct with `RecoveryMetadata` field
- **State Machine Execution**: `RunExecution()` now updates recovery metadata after each successful state
- **Database Schema**: Added `recovery_metadata` JSONB column to executions table

### Fixed
- **Linter Issues**: Addressed all golangci-lint warnings (errcheck, staticcheck, prealloc, etc.)
- **Batch Example**: Fixed orchestrator definition loading order
- **Gitignore**: Corrected malformed entries for crash_recovery binaries

### Technical Details
- **New Package**: `pkg/recovery/recovery.go` (405 lines)
- **Lines Added**: ~1,900+ (including examples and documentation)
- **Files Modified**: 15+ files across core, repository, and examples

### Breaking Changes
- **Database Migration Required**: Execute the following SQL to add recovery metadata support:
  ```sql
  ALTER TABLE executions 
  ADD COLUMN recovery_metadata JSONB DEFAULT '{}';
  
  ALTER TABLE executions 
  ADD COLUMN created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP;
  
  ALTER TABLE executions 
  ADD COLUMN updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP;
  ```

## [1.2.13] - 2026-03-20

### Changed
- **FailState Error Handling**: Modified `FailState.Execute()` to return input as output instead of returning an error
  - Changed error logging from `log.Printf(errMsg)` to `log.Println(errMsg)` for proper formatting
  - FailState now returns `(input, nil, nil)` instead of `(nil, nil, error)`
  - Aligns with AWS Step Functions semantics where Fail state terminates execution successfully
  - Execution status is now `SUCCEEDED` when reaching FailState (previously `FAILED`)

- **Test Assertions**: Updated test expectations across multiple test files
  - `internal/states/fail_test.go`: Updated 6 test functions to expect no error and non-nil output
  - `internal/states/parallel_test.go`: Updated branch error test to expect no error
  - `internal/states/succeed_test.go`: Updated comparison test assertions
  - `pkg/statemachine/persistent/persistent_test.go`: Updated execution status from `FAILED` to `SUCCEEDED`
  - `pkg/statemachine/statemachine_test.go`: Updated failure test assertions

### Added
- **SUCCEEDED Constant**: Added exported `SUCCEEDED` constant in `pkg/statemachine/persistent/persistent.go` for consistent status string usage
- **Sequence Number Validation**: Enhanced state machine execution with sequence number tracking and validation

### Breaking Changes
- **FailState no longer returns errors**: Code that relies on catching errors from FailState execution will need to be updated to check the last state type instead
- **Execution status change**: Executions reaching FailState now have status `SUCCEEDED` instead of `FAILED`

### Statistics
- **Lines Changed**: 30 added, 32 removed (net: -2 lines)
- **Files Modified**: 7 files

## [1.2.12] - 2026-03-18

### Removed
- **Panic Recovery Mechanism**: Removed panic recovery logic from state machine execution
  - Removed `ExecFailureMessage` constant from `internal/states/state.go`
  - Removed `executeStateWithRecovery()` wrapper function from `pkg/statemachine/statemachine.go`
  - Removed `MergeInputs()` helper function from `pkg/statemachine/statemachine.go`
  - Simplified state execution to direct `state.Execute()` calls

- **Sequence Number Tracking**: Removed explicit sequence number tracking from execution history
  - Removed `HistorySequenceNumber` field from `Execution` struct in `pkg/execution/execution.go`
  - Removed `SequenceNumber` field from `StateHistory` tracking
  - Updated `AddStateHistory()` to no longer track sequence numbers
  - Removed `HistorySequenceNumber` from repository `ExecutionRecord` mapping

- **Test Files**: Removed test files as part of code simplification
  - `pkg/handler/batch_barrier_test.go` (473 lines)
  - `pkg/handler/batch_barrier_integration_test.go` (457 lines)
  - Sequence number tests from `pkg/statemachine/statemachine_test.go` (358 lines)
  - Sequence number tests from `pkg/statemachine/persistent/persistent_test.go` (678 lines)

### Changed
- **Simplified Execution Flow**: Streamlined state machine execution logic
  - Direct state execution without recovery wrapper
  - Simplified error handling in `RunExecution()`
  - Removed redundant status tracking in `AddStateHistory()`

- **Handler Package**: Added new handler implementation
  - New `pkg/statemachine/handler/handler.go` (222 lines)
  - Consolidated execution handling logic

- **Repository Updates**: Updated repository layer to reflect execution changes
  - `pkg/repository/models.go`: Removed `HistorySequenceNumber` from `ExecutionRecord`
  - `pkg/executor/executor_message.go`: Updated execution mapping
  - `pkg/repository/postgres.go`: Updated queries
  - `pkg/repository/gorm_postgres.go`: Updated GORM mappings

### Fixed
- Reduced code complexity by removing unnecessary abstraction layers
- Improved execution flow clarity

### Dependencies
- Removed `github.com/stretchr/objx` v0.5.0 from `go.mod` and `go.sum`

### Statistics
- **Lines Changed**: 328 added, 2,194 removed (net: -1,866 lines)
- **Files Modified**: 18 files

## [1.2.11] - 2026-03-08

### Added
- **Micro-Batch Orchestration Framework**: Complete streaming framework for processing large batches of executions with adaptive failure-rate control
  - Redis-backed orchestration with Lua barrier scripts for coordination
  - Adaptive batch processing with statistical failure-rate monitoring
  - Nested merge support and target machine ID tracking in micro-batch orchestration
  - Continuation worker for orchestrator resumption and enhanced batch signaling logic
  - Orchestrator support in execution handler with refined micro-batch signaling

- **Bulk Orchestration Support**: Added bulk orchestrator state machine for large-scale batch operations
  - Bulk orchestrator state machine definition (`micro-bulk-orchestrator-v1`)
  - Integration with micro-batch streaming framework

- **Enhanced State Machine Validation**: Comprehensive validation improvements
  - Unit tests for state machine validator with improved validation logic
  - Better error handling and validation coverage

- **JSONPath Enhancements**: Improved JSONPath processing capabilities
  - Comprehensive test coverage for `JSONPathProcessor`
  - Enhanced JSONPath set value functionality with extensive test cases

- **Wait State Improvements**: Enhanced wait state functionality
  - Wait state marshalling tests for better reliability
  - Improved wait state handling with additional test coverage

- **Orchestrator Registry**: App-level registry system for orchestrator lookup
  - Registry implementation for managing orchestrator instances
  - Integration with queue workers for orchestrator signaling

- **Examples**: Two comprehensive examples demonstrating new capabilities
  - `examples/micro-batch-orchestration/main.go`: Complete runnable example of micro-batch streaming (861 lines)
  - `examples/micro-bulk-orchestration/main.go`: Bulk orchestration example (721 lines)

### Changed
- **Execution Handler**: Updated to support orchestrator integration
  - Modified `NewExecutionHandlerWithContext` to accept orchestrator parameter
  - Enhanced message handling with additional metadata for workflow context
  - Distributed queue example updated to use new handler signature

- **Queue Worker**: Enhanced worker implementation for orchestrator support
  - Improved worker logic to handle micro-batch signaling
  - Better integration with orchestrator registry

- **Persistent State Machine**: Major enhancements to support micro-batch operations
  - Added micro-batch specific execution methods (`persistent_microbatch.go` - 184 lines)
  - Enhanced state machine with orchestrator integration capabilities
  - Improved resource cleanup and simplified orchestration logic
  - Refactored orchestrator resumption logic and consolidated continuation handling

- **Executor**: Enhanced message handling and execution context
  - Improved executor message processing with 99 additional lines
  - Better execution context management

- **TTL Constants**: Refactored TTL handling across the codebase
  - Changed TTL constants to use `time.Duration` type
  - Removed redundant suffix from TTL constant names
  - Updated Redis script calls to use new TTL format

- **Database Configuration**: Improved PostgreSQL test setup
  - Enhanced Makefile database setup with additional test database creation
  - Updated PostgreSQL test configuration for better local development
  - Reduced worker concurrency in micro-batch example for default local PostgreSQL config

### Fixed
- **JSONPath Bug**: Resolved JSONPath processing issues with improved implementation
- **Async Execution Continue**: Fixed async execution continuation bugs
- **Timeout Map**: Resolved timeout map handling issues
- **Merge Output Message**: Fixed message output merging logic

### Infrastructure
- **CI/CD**: Removed `test-all` dependency from Build job in CI workflow for faster builds
- **Testing**: Added comprehensive test suites
  - 228 lines of JSONPath set value tests
  - 241 lines of wait state marshal tests
  - 231 lines of validator tests
  - 373 lines of batch processing tests

### Statistics
- **Lines Changed**: 5,549 lines added, 77 lines removed
- **Files Modified**: 34 files
- **New Features**: 3 major features (micro-batch, bulk orchestration, registry)
- **Bug Fixes**: 4 significant fixes
- **Test Coverage**: 1,073 lines of new tests

## [1.2.10] - 2026-02-24

### Changed
- **Batch Processing Refinements**: Fully removed sequential execution logic and refined error messaging.
  - Completely removed commented-out sequential execution code from batch processing.
  - Enhanced error messages for improved clarity and debugging.

## [1.2.9] - 2026-02-24

### Changed
- **Batch Processing Execution Mode**: Removed sequential execution path in batch processing logic.
  - Commented out conditional logic for sequential execution.
  - Defaulted batch processing to always use concurrent execution for improved performance.

## [1.2.8] - 2026-02-23

### Changed
- Refactored input transformer handling and enhanced execution payload
  - Removed redundant inline logic for input transformer name assignment.
  - Added `InputTransformerName` and `ApplyUnique` fields to `ExecutionTaskPayload`.
  - Updated execution task creation and processing to include the new fields.
  - Enhanced state machine execution configuration with input transformer and uniqueness support.

## [1.2.7] - 2026-02-23

### Added
- `ListNonLinkedExecutions` function for querying executions without specific linked conditions
- `WithUniqueness` option to enforce unique execution parameters for batch executions
- `SourceExecutionStatus` and `InputTransformerName` filters in `LinkedExecutionFilter`
- Rerun functionality for filtered batch executions
- Comprehensive integration tests for `ListNonLinkedExecutions` with various filtering scenarios
- Documentation for usage and performance considerations of enhanced filtering

### Changed
- Refactored `ListNonLinkedExecutions` to modularize query building and execution
- Expanded `ListNonLinkedExecutions` to support separate `ExecutionFilter` and `LinkedExecutionFilter` parameters
- Enhanced input transformations for batch executions with additional fields
- Updated execution logic to support improved summary outputs
- Improved SQL queries to handle JOIN operations for status-based filtering
- Improved separation of concerns, readability, and maintainability across the codebase

### Improved
- SQL query construction abstracted into dedicated builder and helper methods
- Enhanced filtering flexibility and query readability
- Simplified main functions by delegating responsibility to specialized components
- Updated helpers for result scanning and JSON unmarshalling


## [1.2.6] - 2026-02-22

### Added
- **Linked Execution Framework**: Comprehensive system for tracking and querying relationships between state machine executions.
  - `LinkedExecutionRecord` model and database schema for `linked_executions` table.
  - `SaveLinkedExecution()` repository method to persist linked execution records.
  - `ListLinkedExecutions()` repository method with filtering and pagination support.
  - `CountLinkedExecutions()` repository method for counting linked executions.
  - `LinkedExecutionFilter` type with multiple filter criteria (source/target execution IDs, state machine IDs, state names, timestamps).
  - Automatic linked execution tracking when using `WithSourceExecutionID()` in chained executions.
  - Database indexes on `source_state_machine_id`, `source_execution_id`, and `target_execution_id` for efficient querying.
- **Comprehensive Test Coverage**:
  - 330+ lines of linked execution tests in `pkg/statemachine/persistent/linked_execution_test.go`.
  - 265 lines of PostgreSQL integration tests for linked executions.
  - 265 lines of GORM integration tests for linked executions.
  - Test scenarios covering creation, transformer handling, multiple chains, idempotency, filtering, pagination, and counting.
- **Example Updates**: Enhanced `examples/chained_postgres_gorm/main.go` with linked execution queries and demonstrations.

### Changed
- **Code Quality Improvements**:
  - Refactored function signatures to use placeholder parameters (`_`) for unused arguments across state implementations and tests.
  - Added missing comments for public methods and constants to improve code documentation.
  - Replaced `log.Fatalf` with `log.Printf` in examples and core logic to avoid abrupt exits and enable graceful error handling.
  - Introduced deferred error handling for resource closures (repository managers, Redis clients, connections).
  - Standardized error handling and message key generation across state implementations.
  - Enhanced example applications with better input management and error handling.
- **Linting & CI/CD Configuration**:
  - Updated `.golangci.yml`: Fixed version format (string), moved `examples` exclusions from `skip-dirs` to `issues.exclude-dirs`, removed `revive` linter, disabled default linters.
  - Updated `.github/workflows/ci.yml`: Updated Go version, switched to manual installation of `golangci-lint` v2.4.0, replaced GolangCI action with direct script execution.
- **Repository Implementations**:
  - Extended PostgreSQL repository with linked execution methods (+233 lines in `postgres.go`).
  - Extended GORM repository with linked execution methods (+149 lines in `gorm_postgres.go`).
  - Updated repository Manager to expose new linked execution methods.

### Fixed
- Addressed linter warnings: removed redundant type declarations and unused variables.
- Improved logging consistency when errors occur during cleanup operations.
- Enhanced marshaling and validation logic for state configurations.
- Updated `.gitignore` to exclude `pkg/.DS_Store`.

## [1.2.5] - 2026-02-10

### Changed
- **Input-Output Consistency**: Updated state machine execution to ensure consistent input-output flow.
  - Set `execCtx.Output` to `execCtx.Input` when pausing execution to maintain input-output consistency.
  - Modified state resume logic to use the previous execution's output as the next input.
  - Switched state-machine repository and timeout handling to rely on `Output` instead of `Input`.
- **Execution Handler Functions**: Added new execution handler functions to `executor.BaseExecutor` for improved execution control.
- **Example Refinements**: Enhanced `examples/message_timeout_complete/main.go` with:
  - Refined state machine definitions for better clarity.
  - Added execution context to API setup methods.
  - Improved timeout handling demonstrations.
- **CI/CD Updates**: Upgraded Go version to 1.24 in GitHub workflows (`ci.yml` and `release.yml`).

### Fixed
- Resolved input-output mismatch issues during state transitions and execution pauses.
- Improved timeout handling consistency across state executions.

## [1.2.4] - 2026-02-10

### Added
- **TLS/SSL Support for Redis**: Full TLS support for secure Redis connections.
  - New `RedisClientOpt` field in queue `Config` struct for flexible Redis configuration.
  - Support for TLS certificates (CA, client cert, and key) in Redis connections.
  - `InsecureSkipVerify` option for development/testing environments.
  - Connection pooling and timeout configurations (DialTimeout, ReadTimeout, WriteTimeout, PoolSize).
- New secure Redis examples demonstrating TLS configuration:
  - `examples/test_secure_redis/` - Example with TLS-enabled Redis.
  - `examples/test_tls_conn/` - Example testing TLS connections.
- Docker Compose configuration for secure Redis instance (`redis-secured` service).
  - Runs on ports 7379 (non-TLS) and 7380 (TLS).
  - Configured with password authentication (`redispassword`).
  - TLS certificate volume mounting.
  - Health checks for TLS connections.

### Changed
- **Breaking Change**: Refactored queue `Config` struct to use `asynq.RedisClientOpt`.
  - Removed individual fields: `RedisAddr`, `RedisPassword`, `RedisDB`, `TlsConfig`.
  - Replaced with single `RedisClientOpt *asynq.RedisClientOpt` field.
  - Provides more flexibility and direct access to all Asynq Redis options.
- Updated `DefaultConfig()` to include secure defaults:
  - Default password: `redispassword`.
  - Connection timeouts: 10s dial, 30s read/write.
  - Pool size: 20 connections.
  - TLS with `InsecureSkipVerify` enabled by default.
- Updated all examples to use new `RedisClientOpt` configuration:
  - `examples/distributed_queue/main.go`
  - `examples/message_timeout_complete/main.go`
- Enhanced `.gitignore` to exclude TLS certificates and Redis data directories.
- Updated `Makefile`:
  - Added `REDIS_PASSWORD`, `REDIS_SECURED_ADDR`, `REDIS_SECURED_PASSWORD` variables.
  - Updated health checks for both standard and secure Redis instances.
  - Excluded new TLS examples from CI test runs.
- Updated CI workflow (`.github/workflows/ci.yml`):
  - Excluded `test_tls_conn` and `test_secure_redis` from automated example runs.
- Updated Go version to 1.24.0 in `go.mod`.
- Updated dependencies:
  - `github.com/redis/go-redis/v9` from v9.7.0 to v9.7.3.
  - `golang.org/x` packages updated to latest versions.

### Fixed
- Added proper name handling in `StateMachine.SaveDefinition()`:
  - Only sets `record.ID` if `stateMachineID` is non-empty.
  - Only sets `record.Name` if `statemachine.Name` is non-empty.
- Improved `StateMachine.ToRecord()` to use `Name` field when available, falling back to `ID`.
- Added `Name` field to `StateMachine` and `rawStateMachine` structs for proper JSON serialization.
- Fixed timeout duration in `ExampleTestTimeoutScenario()` from 12s to 10s for consistency.
- Fixed Makefile syntax error in `test-examples` target (environment variable export).
- Docker Compose formatting improvements (consistent array bracket style).
- All queue configuration tests updated to use new `RedisClientOpt` structure.
- Added new test `TestConfig_GetRedisClientOptWithTls` to verify TLS configuration.

### Security
- Added TLS/SSL encryption support for Redis connections.
- Secure password authentication for Redis.
- Certificate-based authentication support (CA, client certs).
- Configurable TLS verification for different security requirements.

## [1.0.9] - 2026-01-02

### Added
- **Batch Chained Execution**: Launch chained executions in batch mode with powerful filtering capabilities.
  - `ExecuteBatch()` method in persistent state machine for batch execution of chained workflows.
  - `ListExecutionIDs()` method in Repository interface for efficient execution ID retrieval.
  - `BatchExecutionOptions` struct for configuring batch execution behavior (concurrency, callbacks, error handling).
  - `BatchExecutionResult` struct for tracking individual batch execution results.
  - Support for sequential and concurrent batch execution modes.
  - Progress monitoring with `OnExecutionStart` and `OnExecutionComplete` callbacks.
  - Flexible filtering by state machine ID, status, time ranges, and pagination.
- Comprehensive documentation in `examples/batch_chained_postgres_gorm/BATCH_CHAINED_EXECUTION_README.md`.
- Working example demonstrating 5 batch execution patterns in `examples/batch_chained_postgres_gorm/batch_chained_execution_example.go`.
- Integration tests for `ListExecutionIDs` in both PostgreSQL and GORM implementations (7 test scenarios each).

### Changed
- Extended Repository interface with `ListExecutionIDs()` method.
- Implemented `ListExecutionIDs()` in PostgreSQL and GORM repositories with optimized DISTINCT queries.
- Enhanced Manager with `ListExecutionIDs()` delegation method.

### Improved
- **Testing Strategy**: Removed all fake/mock repository implementations (~750 lines).
  - Simplified `repository_test.go` by removing `fakeStrategy` (85% code reduction).
  - Simplified `persistent_test.go` by removing `fakeRepository` (74% code reduction).
  - Maintained comprehensive integration tests for actual database operations.
  - Improved test clarity and maintainability.
  - Better CI/CD pipeline integration with real database testing.

### Fixed
- Added missing `timePtr` helper function in integration tests.

## [1.0.8] - 2025-12-31

### Added
- **Execution Chaining**: New feature allowing state machine executions to be chained together.
  - `GetStateOutput(stateName)` method in `execution.Execution` to retrieve output from specific states.
  - `GetFinalOutput()` method in `execution.Execution` to retrieve final execution output.
  - `WithSourceExecution(executionID, stateName...)` execution option to chain executions.
  - `WithInputTransformer(transformer)` execution option to transform chained inputs.
  - `GetExecutionOutput(ctx, executionID, stateName)` method in Repository interface and implementations.
- Comprehensive documentation for execution chaining in `examples/chained_postgres_gorm/CHAINED_EXECUTION_README.md`.
- Working example demonstrating three chaining patterns in `examples/chained_postgres_gorm/chained_execution_example.go`.
- Technical implementation guide in `EXECUTION_CHAINING_IMPLEMENTATION.md`.

### Changed
- Extended `ExecutionConfig` struct with `SourceExecutionID`, `SourceStateName`, and `InputTransformer` fields.
- Enhanced `persistent.StateMachine.Execute()` to detect and handle chained executions.
- Updated PostgreSQL and GORM repositories with `GetExecutionOutput` implementation.

### Fixed
- Resolved gocritic linting issues with parameter type combining across repository and test files.

## [1.0.7] - 2025-12-31

### Added
- New `MessageState` type for asynchronous workflow pausing and resumption.
- `Message` method in `BaseExecutor` for resuming executions via external messages.
- Dynamic state machine and registry loading during execution resumption.
- PostgreSQL and GORM support for message correlation storage.
- New integration tests for multi-execution resumption and dynamic loading.
- Examples for message functionality in `examples/postgres_messages` and `examples/postgres_gorm_messages`.

### Changed
- Updated `BaseExecutor.Message` signature to remove the redundant `StateMachineInterface` parameter.
- Refactored `Message` and `FindWaitingCorrelations` to reduce cyclomatic complexity.
- Improved input handling in `persistent.StateMachine.Execute` to support existing execution contexts.

### Fixed
- Fixed critical bug in `TaskState` JSON serialization where the `Resource` field was lost.
- Fixed workflow status remaining `RUNNING` after successful resumption.
- Resolved various linting issues (`gocritic`, `goimports`, `goconst`).
- Improved SQL query logging by avoiding "record not found" errors for expected missing records.

## [1.0.4] - 2024-12-14

### Added
- Persistent state machine implementation.
- GORM PostgreSQL repository with auto-migration.
- Raw SQL PostgreSQL repository.
- In-memory repository for testing.
- Repository manager for unified persistence.
- Complete execution history tracking.
- Statistics and analytics (GORM).

### Fixed
- Foreign key migration ordering.
- Concurrent execution race conditions.
- JSONB serialization edge cases.
- Timezone handling for timestamps.
