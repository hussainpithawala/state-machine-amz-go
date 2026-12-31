# Release Notes v1.2.23

**Release Date**: 2027-01-01

## Overview

Version 1.2.23 adds the Map state, distributed execution of Parallel branches, and new repository queries for building APIs and dashboards. It also fixes several bugs where the engine did not follow the Amazon States Language.

**Some of those fixes change behavior, and Go 1.26 is now required. Read [Breaking Changes](#breaking-changes) before upgrading.**

## What's New

### Map state

Run a sub-workflow for each item of an array:

- `ItemsPath`, `ItemSelector` (or `Parameters`), and `ItemProcessor` (or the deprecated `Iterator`)
- `MaxConcurrency` and `MaxConcurrencyPath`
- `ToleratedFailurePercentage` and `ToleratedFailureCount`, with their `Path` variants
- `ItemBatcher` with `MaxItemsPerBatch` and `MaxInputBytesPerBatch`
- `ResultSelector`, `Retry` and `Catch`

### Parallel state: two execution modes

- **In-process (default)**: branches run in goroutines, can use registered task handlers, and record their state history on the parent as `ParallelState/BranchState`.
- **Persistent (opt-in)**: each branch is a separate queued execution that any worker can pick up. The parent pauses and resumes when its branches finish. Branch records are stored in the new `parallel_executions` table.

Enable persistent mode on the worker:

```go
smFactory := func(ctx context.Context, id string, m *repository.Manager) (batch.StateMachine, error) {
    sm, err := persistent.NewFromDefnId(ctx, id, m)
    if err != nil {
        return nil, err
    }
    sm.SetQueueClient(queueClient)
    // Needed so that a resumed execution can queue, or report to, other branches.
    if err := sm.SetRedisClient(ctx, redisClient); err != nil {
        return nil, err
    }
    return sm, nil
}

orch, err := parallel.NewOrchestrator(ctx, redisClient, manager, queueClient, smFactory)
if err != nil {
    log.Fatal(err)
}
execHandler.SetParallelOrchestrator(orch)
```

`FailurePolicy` on a Parallel state controls what happens when a branch fails:

- `WAIT_FOR_ALL` (default): wait for every branch, then fail the parent.
- `FAIL_FAST`: fail the parent immediately and skip branches that have not started. Branches already running are not interrupted.

Branches use the queue their parent was picked up from. If the parent was not started from a queue, they use the queue named after its state machine ID, so a worker must listen on that queue.

Examples: [parallel_express](../examples/parallel_express/main.go), [parallel_persistent](../examples/parallel_persistent/main.go)

### Repository queries

New on `repository.Manager`, for both PostgreSQL backends:

| Method | Purpose |
|--------|---------|
| `ListStateHistory` | State history with cursor pagination |
| `GetDashboardStats` | Status counts, durations and recent failures |
| `GetDistinctStateStatuses` | Distinct state/status pairs |
| `DeleteLinkedExecutions` | Delete by ID or filter; refuses to run if both are empty |
| `GetExecutionStartTime` | Earliest start time recorded in the state history |

- `ExecutionFilter` adds `ExecutionID`, `StateName`, `StateStatus`, `SortBy` and `Order`.
- `LinkedExecutionFilter` adds `SortBy` and `Order`.

### Standard `.$` JSONPath syntax

`"orderId.$": "$.order.id"` now works in parameters. The older form without the suffix still works.

## Bug Fixes

- **State input**: in-memory executions passed the original input to every state. Each state now receives the previous state's output.
- **Resume**: resumed executions restarted from `StartAt`. They now continue from the saved state, and their final status is saved.
- **Fail states**: executions that reached a `Fail` state were marked `SUCCEEDED`. They are now `FAILED`.
- **Parameters**: task parameters were expanded twice, which broke nested paths.
- **Retries**: each error now uses the retry policy that matches it, including `IntervalSeconds`. `ErrorEquals` also matches typed and wrapped errors.
- **Filters**: `StartBefore` on the raw PostgreSQL backend used a column that does not exist, and `CountExecutions` on GORM ignored its filters.
- **Saved definitions**: `Parallel` states lost their type and branches, and `Fail` states lost their `Cause`, when converted to JSON.

## Breaking Changes

1. **Go 1.26 or later is required** (previously 1.24).
2. **Task handlers must be registered under the exact `Resource` value.** A missing handler or execution context used to pass the input through silently. It is now an error.

   ```go
   // Resource: "arn:aws:lambda:::process:order"
   exec.RegisterGoFunction("arn:aws:lambda:::process:order", processOrder)

   ctx = context.WithValue(ctx, types.ExecutionContextKey, executor.NewExecutionContextAdapter(exec))
   ```

3. **`Fail` states now fail the execution** and return an error.
4. **Retry defaults follow the specification.** A policy without `MaxAttempts` retries 3 times (previously once), `MaxAttempts: 0` means no retries, and the default `BackoffRate` is 2.0.
5. **`Message` states need a persistent state machine.** `statemachine.New` rejects them unless given `WithAllowMessageStates()`. The `persistent` constructors allow them.
6. **The `repository.Repository` interface has eight new methods.** This only affects custom implementations.

## Migration Guide

1. Update to Go 1.26 or later.
2. Check that every `RegisterGoFunction` name matches its `Resource`.
3. Review workflows that use `Fail` states or `Retry` policies.
4. Run `manager.Initialize(ctx)` to create the new table, or run this SQL:

```sql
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
```

## Known Limitations

- If a persistent branch waits on a `Message` state, the state machine that resumes it must have a parallel orchestrator set. Otherwise the parent stays paused.
- If a worker crashes while it is resuming a parent, crash recovery may run that parent's branches again. Make branch tasks idempotent.

## Security

- `golang.org/x/text` v0.31.0 → v0.41.0 (GO-2026-5970, GO-2026-6629)
- `github.com/jackc/pgx/v5` v5.6.0 → v5.9.2 (GO-2026-5004)

Go 1.26.0 itself has known vulnerabilities in its standard library. Build with the latest 1.26 patch release.

**Full Changelog**: [v1.2.22...v1.2.23](https://github.com/hussainpithawala/state-machine-amz-go/compare/v1.2.22...v1.2.23)
