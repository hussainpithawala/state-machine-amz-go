// pkg/statemachine/persistent.go (Modified)
package persistent

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/hussainpithawala/state-machine-amz-go/pkg/executor"
	"github.com/redis/go-redis/v9"

	// Project-specific/Internal imports
	"github.com/hussainpithawala/state-machine-amz-go/internal/states"
	"github.com/hussainpithawala/state-machine-amz-go/pkg/batch"
	"github.com/hussainpithawala/state-machine-amz-go/pkg/execution"
	"github.com/hussainpithawala/state-machine-amz-go/pkg/parallel"
	"github.com/hussainpithawala/state-machine-amz-go/pkg/queue"
	"github.com/hussainpithawala/state-machine-amz-go/pkg/recovery"
	"github.com/hussainpithawala/state-machine-amz-go/pkg/repository"
	statemachine2 "github.com/hussainpithawala/state-machine-amz-go/pkg/statemachine"
	"github.com/hussainpithawala/state-machine-amz-go/pkg/types"
)

const SUCCEEDED = "SUCCEEDED"
const FAILED = "FAILED"
const PAUSED = "PAUSED"
const WAITING = "WAITING"

// StateMachine Persistence.StateMachine represents a state machine with an optional repositoryManager
type StateMachine struct {
	statemachine         *statemachine2.StateMachine
	repositoryManager    *repository.Manager
	stateMachineID       string
	queueClient          *queue.Client
	executor             *executor.BaseExecutor // nil = default executor
	recoveryManager      *recovery.RecoveryManager
	parallelOrchestrator *parallel.ParallelOrchestrator
}

// Option allows configuring the state machine
type Option func(*StateMachine)

// New creates a new state machine with options
func New(definition []byte, isJson bool, stateMachineId string, manager *repository.Manager) (*StateMachine, error) {
	sm, err := statemachine2.New(definition, isJson, statemachine2.WithAllowMessageStates())
	if err != nil {
		return nil, fmt.Errorf("failed to create state machine: %w", err)
	}

	var smId string

	if stateMachineId == "" {
		smId = fmt.Sprintf("sm-%d", time.Now().Unix())
	} else {
		smId = stateMachineId
	}

	return &StateMachine{
		statemachine:      sm,
		stateMachineID:    smId,
		repositoryManager: manager,
	}, nil
}

// NewFromDefnId creates a new state machine by fetching its definition from the repository
func NewFromDefnId(ctx context.Context, stateMachineID string, manager *repository.Manager) (*StateMachine, error) {
	record, err := manager.GetStateMachine(ctx, stateMachineID)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch state machine definition: %w", err)
	}

	return New([]byte(record.Definition), true, record.ID, manager)
}

// Execute runs an execution of the state machine with repositoryManager
func (pm *StateMachine) Execute(ctx context.Context, input interface{}, opts ...statemachine2.ExecutionOption) (*execution.Execution, error) {
	var execCtx *execution.Execution

	// Process execution options
	config := &statemachine2.ExecutionConfig{}
	for _, opt := range opts {
		opt(config)
	}

	// Handle chained executions - derive input from source execution if specified
	if config.SourceExecutionID != "" {
		derivedInput, err := pm.deriveInputFromExecution(ctx, config)
		if err != nil {
			return nil, fmt.Errorf("failed to derive input from source execution: %w", err)
		}
		input = derivedInput
	}

	// If input is already an Execution context, use it
	if existingExec, ok := input.(*execution.Execution); ok {
		execCtx = existingExec
		// If ID is not set, leave it empty - PostgreSQL will auto-generate via gen_random_uuid()
		// The generated ID will be returned after SaveExecution
		// Set StateMachineID if not set
		if execCtx.StateMachineID == "" {
			execCtx.StateMachineID = pm.stateMachineID
		}
		// If StartAt is not set, use state machine's StartAt
		if execCtx.CurrentState == "" {
			execCtx.CurrentState = pm.statemachine.StartAt
		}
		input = execCtx.Input
	} else {
		// Create execution context
		execName := fmt.Sprintf("execution-%d", time.Now().Unix())
		if config.Name != "" {
			execName = config.Name
		}

		execCtx = execution.NewContext(execName, pm.statemachine.StartAt, input)
		// Leave ID empty - PostgreSQL will auto-generate via gen_random_uuid()
		// The generated ID will be returned after SaveExecution
		execCtx.StateMachineID = pm.stateMachineID
	}

	execCtx.HistorySequenceNumber = 0

	// Check if execution with the same name already exists (before persisting)
	// Only check when a custom name is explicitly provided (not auto-generated)
	// Auto-generated names include timestamps and are naturally unique
	if pm.repositoryManager != nil && execCtx.Name != "" && config.Name != "" {
		if _, err := pm.repositoryManager.GetExecutionByName(ctx, pm.stateMachineID, execCtx.Name); err == nil {
			return nil, fmt.Errorf("execution with name '%s' already exists for state machine '%s'", execCtx.Name, pm.stateMachineID)
		}
	}

	// Save initial execution state if repositoryManager is enabled
	pm.persistExecution(ctx, execCtx)

	// If SourceExecutionID exists, create LinkedExecution record (only once at start)
	if config.SourceExecutionID != "" {
		pm.saveLinkedExecution(ctx, execCtx, config)
	}

	return pm.RunExecution(ctx, input, execCtx)
}

// deriveInputFromExecution retrieves output from a source execution and applies optional transformation
func (pm *StateMachine) deriveInputFromExecution(ctx context.Context, config *statemachine2.ExecutionConfig) (interface{}, error) {
	// Get output from the source execution
	output, err := pm.repositoryManager.GetExecutionOutput(ctx, config.SourceExecutionID, config.SourceStateName)
	if err != nil {
		return nil, err
	}

	// Apply transformation if provided
	if config.InputTransformer != nil {
		return config.InputTransformer(output)
	}

	return output, nil
}

// RunExecution executes the state machine with repositoryManager hooks
func (pm *StateMachine) RunExecution(ctx context.Context, input interface{}, execCtx *execution.Execution) (*execution.Execution, error) {
	if input != nil {
		execCtx.Input = input
	}
	currentStateName := pm.GetStartAt()

	if execCtx.CurrentState != "" {
		currentStateName = execCtx.CurrentState
	}

	// Set when a Parallel state's branches have finished. Consumed once: a
	// workflow may loop back to the same Parallel state and must run it afresh.
	branchResults := parallelResultsFrom(ctx)
	if branchResults != nil {
		// Do not leak them into executions that tasks may start with this context.
		ctx = context.WithValue(ctx, types.ParallelResultsKey, nil)
	}

	for {
		if err := pm.checkContext(ctx, execCtx); err != nil {
			return execCtx, err
		}

		state, err := pm.getState(currentStateName)
		if err != nil {
			execCtx.MarkFailed(err)
			execCtx.EndTime = time.Now()
			pm.persistExecution(ctx, execCtx)
			return execCtx, err
		}

		history := pm.newStateHistory(currentStateName, state, execCtx)

		output, nextState, err := pm.runState(ctx, state, execCtx, currentStateName, &branchResults)

		// Handle WAITING message state early
		if pm.isWaitingMessageState(output) {
			return pm.handleWaitingState(ctx, execCtx, history, output, state, currentStateName)
		}

		// Handle WAITING parallel state
		if pm.isWaitingParallelState(output) {
			return pm.handleWaitingParallelState(ctx, execCtx, history, output, currentStateName)
		}

		// Finalize history & update execution context
		pm.finalizeHistory(history, output, err)
		execCtx.History = append(execCtx.History, *history)
		saveHistory(ctx, execCtx, pm, history)

		if err != nil {
			execCtx.MarkFailed(err)
			execCtx.EndTime = time.Now()
			pm.persistExecution(ctx, execCtx)
			return execCtx, err
		}

		// Update recovery metadata after successful state execution
		execCtx.UpdateRecoveryMetadata(currentStateName, output)

		if state.IsEnd() {
			execCtx.Status = "SUCCEEDED"
			execCtx.Output = output
			execCtx.EndTime = time.Now()
			pm.persistExecution(ctx, execCtx)
			return execCtx, nil
		}

		if nextState == nil || *nextState == "" {
			err := fmt.Errorf("non-terminal state %s did not provide next state", currentStateName)
			execCtx.MarkFailed(err)
			execCtx.EndTime = time.Now()
			pm.persistExecution(ctx, execCtx)
			return execCtx, err
		}

		currentStateName = *nextState
		execCtx.CurrentState = currentStateName
		mergeOutput, errMerge := pm.MergeInputs(&states.JSONPathProcessor{}, execCtx.Input, output)
		if errMerge != nil {
			return execCtx, errMerge
		}
		execCtx.Input = mergeOutput
	}
}

func (pm *StateMachine) checkContext(ctx context.Context, execCtx *execution.Execution) error {
	select {
	case <-ctx.Done():
		execCtx.Status = "CANCELLED"
		execCtx.Error = ctx.Err()
		execCtx.EndTime = time.Now()
		pm.persistExecution(ctx, execCtx)
		return ctx.Err()
	default:
		return nil
	}
}

func (pm *StateMachine) getState(stateName string) (states.State, error) {
	state, exists := pm.statemachine.States[stateName]
	if !exists {
		return nil, fmt.Errorf("state not found: %s", stateName)
	}
	return state, nil
}

func (pm *StateMachine) newStateHistory(stateName string, state states.State, execCtx *execution.Execution) *execution.StateHistory {
	execCtx.HistorySequenceNumber += 1
	return &execution.StateHistory{
		StateName:      stateName,
		StateType:      state.GetType(),
		Input:          execCtx.Input,
		StartTime:      time.Now(),
		SequenceNumber: execCtx.HistorySequenceNumber,
	}
}

// executeStateWithRecovery executes the state and recovers from panics
func (pm *StateMachine) executeStateWithRecovery(ctx context.Context, state states.State, input interface{}, stateName string) (output interface{}, nextState *string, err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("ERROR: Panic recovered during state execution [state=%s]: %v", stateName, r)
			err = fmt.Errorf("state execution panic in %s: %v", stateName, r)
			errorMessageKey := fmt.Sprintf("%s_%s", states.ExecFailureMessage, state.GetName())
			execFailureInput := map[string]interface{}{
				errorMessageKey: map[string]interface{}{
					"error": r,
				},
			}
			processor := states.JSONPathProcessor{}
			mergedOutput, err := pm.MergeInputs(&processor, input, execFailureInput)
			if err != nil {
				log.Printf("ERROR: Failed to merge exec failure input [state=%s]: %v", stateName, err)
				output = input
			} else {
				output = mergedOutput
				nextState = nil
			}
		}
	}()

	output, nextState, err = state.Execute(ctx, input)
	if err != nil {
		log.Printf("ERROR: State execution failed [state=%s]: %v", stateName, err)
		if output == nil {
			output = input
		}
	}
	return output, nextState, err
}

func (pm *StateMachine) isWaitingMessageState(output interface{}) bool {
	msgResult, ok := output.(*states.MessageStateResult)
	return ok && msgResult != nil && msgResult.Status == WAITING
}

// runState executes a state or, for a Parallel state whose branches have
// finished, completes it with their results. It clears results once used.
func (pm *StateMachine) runState(ctx context.Context, state states.State, execCtx *execution.Execution, stateName string, results **types.ParallelResults) (output interface{}, nextState *string, err error) {
	if ps, ok := state.(*states.ParallelState); ok && *results != nil && (*results).StateName == stateName {
		finished := *results
		*results = nil
		return completeParallelState(ps, execCtx.Input, finished)
	}
	return pm.executeStateWithRecovery(pm.withParallelMode(ctx, state, execCtx), state, execCtx.Input, stateName)
}

// withParallelMode makes Parallel states queue their branches as separate
// executions, instead of running them in-process, if an orchestrator is set.
func (pm *StateMachine) withParallelMode(ctx context.Context, state states.State, execCtx *execution.Execution) context.Context {
	if state.GetType() != "Parallel" || pm.parallelOrchestrator == nil {
		return ctx
	}
	return context.WithValue(ctx, types.ParallelModeKey, &types.ParallelMode{
		IsPersistent: true,
		ParentExecID: execCtx.ID,
		ParentSMID:   pm.stateMachineID,
		Dispatcher:   pm.parallelOrchestrator,
	})
}

// completeParallelState finishes a paused Parallel state with its branches' results.
func completeParallelState(state *states.ParallelState, input interface{}, results *types.ParallelResults) (output interface{}, nextState *string, err error) {
	if results.Error != "" {
		return nil, nil, fmt.Errorf("parallel state '%s' failed: %s", results.StateName, results.Error)
	}
	return state.CompleteBranches(input, results.Outputs)
}

func parallelResultsFrom(ctx context.Context) *types.ParallelResults {
	results, _ := ctx.Value(types.ParallelResultsKey).(*types.ParallelResults)
	return results
}

func (pm *StateMachine) isWaitingParallelState(output interface{}) bool {
	result, ok := output.(*states.ParallelExecutionResult)
	return ok && result != nil && result.Status == parallel.StatusWaiting
}

func (pm *StateMachine) handleWaitingParallelState(
	ctx context.Context,
	execCtx *execution.Execution,
	history *execution.StateHistory,
	output interface{},
	currentStateName string,
) (*execution.Execution, error) {
	history.EndTime = time.Now()
	history.Output = output
	history.Status = WAITING
	execCtx.History = append(execCtx.History, *history)
	saveHistory(ctx, execCtx, pm, history)

	parallelResult := output.(*states.ParallelExecutionResult)

	correlationID := parallel.CorrelationID(parallelResult.ParallelID)
	correlationRecord := &repository.MessageCorrelationRecord{
		ID:                 correlationID,
		ExecutionID:        execCtx.ID,
		ExecutionStartTime: &execCtx.StartTime,
		StateMachineID:     pm.stateMachineID,
		StateName:          currentStateName,
		CorrelationKey:     parallel.ParallelCorrelationKey,
		CorrelationValue:   parallelResult.ParallelID,
		CreatedAt:          time.Now().Unix(),
		Status:             WAITING,
	}

	if err := pm.repositoryManager.SaveMessageCorrelation(ctx, correlationRecord); err != nil {
		return pm.failParallelState(ctx, execCtx, fmt.Errorf("failed to save parallel correlation: %w", err))
	}

	execCtx.Status = PAUSED
	execCtx.CurrentState = currentStateName
	execCtx.Output = execCtx.Input
	if err := pm.repositoryManager.SaveExecution(ctx, execCtx); err != nil {
		return pm.failParallelState(ctx, execCtx, fmt.Errorf("failed to save paused execution: %w", err))
	}

	// Only now may branches start: the last one to finish resumes this execution.
	if err := parallelResult.Dispatch(ctx); err != nil {
		return execCtx, fmt.Errorf("failed to dispatch parallel branches: %w", err)
	}

	return execCtx, nil
}

func (pm *StateMachine) failParallelState(ctx context.Context, execCtx *execution.Execution, err error) (*execution.Execution, error) {
	execCtx.MarkFailed(err)
	execCtx.EndTime = time.Now()
	pm.persistExecution(ctx, execCtx)
	return execCtx, err
}

func (pm *StateMachine) handleWaitingState(
	ctx context.Context,
	execCtx *execution.Execution,
	history *execution.StateHistory,
	output interface{},
	state states.State,
	currentStateName string,
) (*execution.Execution, error) {
	history.EndTime = time.Now()
	history.Output = output
	history.Status = WAITING
	execCtx.History = append(execCtx.History, *history)
	saveHistory(ctx, execCtx, pm, history)

	correlationID := fmt.Sprintf("corr-%s-%s", execCtx.ID, currentStateName)

	msgResult := output.(*states.MessageStateResult)
	correlationRecord := &repository.MessageCorrelationRecord{
		ID:                 correlationID,
		ExecutionID:        execCtx.ID,
		ExecutionStartTime: &execCtx.StartTime,
		StateMachineID:     pm.stateMachineID,
		StateName:          currentStateName,
		CorrelationKey:     msgResult.CorrelationData.CorrelationKey,
		CorrelationValue:   msgResult.CorrelationData.CorrelationValue,
		CreatedAt:          time.Now().Unix(),
		Status:             WAITING,
	}
	if msgResult.CorrelationData.TimeoutAt != nil {
		correlationRecord.TimeoutAt = msgResult.CorrelationData.TimeoutAt
	}

	if err := pm.repositoryManager.SaveMessageCorrelation(ctx, correlationRecord); err != nil {
		fmt.Printf("Warning: failed to save message correlation: %v\n", err)
	}

	if msgState, ok := state.(*states.MessageState); ok {
		if scheduleReq := msgState.CreateTimeoutScheduleRequest(execCtx.ID, pm.stateMachineID, correlationID); scheduleReq != nil {
			if err := pm.scheduleTimeoutExecution(ctx, scheduleReq, execCtx); err != nil {
				fmt.Printf("Warning: failed to schedule timeout execution: %v\n", err)
			}
		}
	}

	execCtx.Status = PAUSED
	execCtx.CurrentState = currentStateName
	// since we are going to pause the current execCtx.Output should be set to the input
	execCtx.Output = execCtx.Input
	pm.persistExecution(ctx, execCtx)

	return execCtx, nil
}

func (pm *StateMachine) finalizeHistory(history *execution.StateHistory, output interface{}, err error) {
	history.EndTime = time.Now()
	history.Output = output
	if err != nil {
		history.Status = FAILED
		history.Error = err
	} else {
		history.Status = "SUCCEEDED"
	}
}

// scheduleTimeoutExecution schedules an async execution to handle timeout boundary event
func (pm *StateMachine) scheduleTimeoutExecution(ctx context.Context, req *states.TimeoutScheduleRequest, execCtx *execution.Execution) error {
	if pm.queueClient == nil {
		return fmt.Errorf("queue client not configured for timeout scheduling")
	}

	// Create timeout task payload
	payload := &queue.TimeoutTaskPayload{
		ExecutionID:    req.ExecutionID,
		StateMachineID: req.StateMachineID,
		StateName:      req.StateName,
		CorrelationID:  req.CorrelationID,
		TimeoutSeconds: req.TimeoutSeconds,
		ScheduledAt:    time.Now().Unix(),
	}

	// Schedule the task with delay
	delay := time.Duration(req.TimeoutSeconds) * time.Second
	taskInfo, err := pm.queueClient.ScheduleTimeout(payload, delay)
	if err != nil {
		return fmt.Errorf("failed to schedule timeout execution: %w", err)
	}

	fmt.Printf("Scheduled timeout execution: TaskID=%s, ExecutionID=%s, Delay=%ds, CorrelationID=%s\n",
		taskInfo.ID, req.ExecutionID, req.TimeoutSeconds, req.CorrelationID)

	return nil
}

func saveHistory(ctx context.Context, execCtx *execution.Execution, sm *StateMachine, history *execution.StateHistory) {
	if persistErr := sm.repositoryManager.SaveStateHistory(ctx, execCtx, history); persistErr != nil {
		// Log error but don't fail the execution
		fmt.Printf("Warning: failed to persist state history: %v\n", persistErr)
	}
}

// persistExecution is a helper to persist execution state
func (pm *StateMachine) persistExecution(ctx context.Context, execCtx *execution.Execution) {
	if err := pm.repositoryManager.SaveExecution(ctx, execCtx); err != nil {
		fmt.Printf("Warning: failed to persist execution state: %v\n", err)
	}
}

// saveLinkedExecution creates and persists a LinkedExecution record
func (pm *StateMachine) saveLinkedExecution(ctx context.Context, execCtx *execution.Execution, config *statemachine2.ExecutionConfig) {
	// Get source execution details to retrieve source state machine ID
	sourceExec, err := pm.repositoryManager.GetExecution(ctx, config.SourceExecutionID)
	if err != nil {
		fmt.Printf("Warning: failed to get source execution for linked record: %v\n", err)
		return
	}

	// Create linked execution record
	linkedRecord := &repository.LinkedExecutionRecord{
		ID:                     fmt.Sprintf("link-%s-%s", config.SourceExecutionID, execCtx.ID),
		SourceStateMachineID:   sourceExec.StateMachineID,
		SourceExecutionID:      config.SourceExecutionID,
		SourceStateName:        config.SourceStateName,
		InputTransformerName:   config.InputTransformerName,
		TargetStateMachineName: pm.statemachine.Name,
		TargetExecutionID:      execCtx.ID,
		CreatedAt:              time.Now().UTC(),
	}

	// Save the linked execution record
	if err := pm.repositoryManager.SaveLinkedExecution(ctx, linkedRecord); err != nil {
		fmt.Printf("Warning: failed to persist linked execution record: %v\n", err)
	}
}

// GetExecutionHistory retrieves execution history from repositoryManager
func (pm *StateMachine) GetExecutionHistory(ctx context.Context, executionID string) ([]*repository.StateHistoryRecord, error) {
	return pm.repositoryManager.GetStateHistory(ctx, executionID)
}

// GetExecution retrieves an execution from repositoryManager
func (pm *StateMachine) GetExecution(ctx context.Context, executionID string) (*repository.ExecutionRecord, error) {
	return pm.repositoryManager.GetExecution(ctx, executionID)
}

// GetDefinition retrieves a state machine definition from repositoryManager
func (pm *StateMachine) GetDefinition(ctx context.Context, stateMachineID string) (*repository.StateMachineRecord, error) {
	return pm.repositoryManager.GetStateMachine(ctx, stateMachineID)
}

// ListExecutions lists executions from repositoryManager
func (pm *StateMachine) ListExecutions(ctx context.Context, filter *repository.ExecutionFilter) ([]*repository.ExecutionRecord, error) {
	if filter != nil {
		filter.StateMachineID = pm.stateMachineID
	}

	return pm.repositoryManager.ListExecutions(ctx, filter)
}

func (pm *StateMachine) ListNonLinkedExecutions(ctx context.Context, executionFilter repository.ExecutionFilter, linkedExecutionFilter repository.LinkedExecutionFilter) ([]*repository.ExecutionRecord, error) {
	return pm.repositoryManager.ListNonLinkedExecutions(ctx, &executionFilter, &linkedExecutionFilter)
}

func (pm *StateMachine) CountExecutions(ctx context.Context, filter *repository.ExecutionFilter) (int64, error) {
	if filter != nil {
		filter.StateMachineID = pm.stateMachineID
	}
	return pm.repositoryManager.CountExecutions(ctx, filter)
}

// FindWaitingExecutionsByCorrelation finds executions waiting for a specific correlation
func (pm *StateMachine) FindWaitingExecutionsByCorrelation(ctx context.Context, correlationKey string, correlationValue interface{}) ([]*repository.ExecutionRecord, error) {
	return pm.repositoryManager.FindWaitingExecutionsByCorrelation(ctx, correlationKey, correlationValue)
}

// ResumeExecution resumes a paused execution (either from message or timeout)
func (pm *StateMachine) ResumeExecution(ctx context.Context, execCtx *execution.Execution) (*execution.Execution, error) {
	// Ensure execution is in a valid state for resumption
	if execCtx.Status != PAUSED && execCtx.Status != "RUNNING" {
		return nil, fmt.Errorf("cannot resume execution with status: %s", execCtx.Status)
	}

	// Check if this is a timeout resumption
	isTimeout := false
	if inputMap, ok := execCtx.Input.(map[string]interface{}); ok {
		trigger_key := fmt.Sprintf("%s_%s", types.TriggerTimeoutBase, execCtx.CurrentState)
		if _, exists := inputMap[trigger_key]; exists {
			isTimeout = true
		}
		log.Printf("Info: timeout condition is %v :\n", isTimeout)
	}

	// Update correlation status
	correlationID := fmt.Sprintf("corr-%s-%s", execCtx.ID, execCtx.CurrentState)

	switch {
	case parallelResultsFrom(ctx) != nil:
		// The parallel orchestrator has already closed its own correlation.
		log.Printf("Info: resuming execution %s with parallel branch results\n", execCtx.ID)
	case isTimeout:
		// For timeout, update status to TIMEOUT and cancel the correlation
		if err := pm.repositoryManager.UpdateCorrelationStatus(ctx, correlationID, "TIMEOUT"); err != nil {
			fmt.Printf("Warning: failed to update correlation status to TIMEOUT: %v\n", err)
		}
	default:
		// For message received, update status to RECEIVED
		if err := pm.repositoryManager.UpdateCorrelationStatus(ctx, correlationID, "RECEIVED"); err != nil {
			fmt.Printf("Warning: failed to update correlation status to RECEIVED: %v\n", err)
		}

		// Cancel any pending timeout task if message was received
		if pm.queueClient != nil {
			// Try to cancel the timeout task (best effort)
			if err := pm.cancelTimeoutTask(ctx, correlationID); err != nil {
				fmt.Printf("Warning: failed to cancel timeout task: %v\n", err)
			}
		}
	}

	// Update status to RUNNING if it was PAUSED
	if execCtx.Status == PAUSED {
		execCtx.Status = "RUNNING"
		pm.persistExecution(ctx, execCtx)
	}

	// Continue execution from the current state and hence use the output of the previous execution as the input
	result, err := pm.RunExecution(ctx, execCtx.Output, execCtx)

	// This execution may itself be a branch that paused (a Message state or a
	// nested Parallel state) and has only now finished.
	if pm.parallelOrchestrator != nil {
		if sigErr := pm.parallelOrchestrator.SignalResumedExecution(ctx, result, err); sigErr != nil {
			log.Printf("ERROR: failed to signal parallel branch completion [execution=%s]: %v", result.ID, sigErr)
		}
	}

	if err != nil {
		return nil, fmt.Errorf("failed to run execution: %w", err)
	}

	// FIX: Persist the final execution state (SUCCEEDED or FAILED) to the database!
	// RunExecution updates the result in memory, but we must save it to the DB.
	pm.persistExecution(ctx, result)

	return result, nil
}

// cancelTimeoutTask attempts to cancel a scheduled timeout task
func (pm *StateMachine) cancelTimeoutTask(ctx context.Context, correlationID string) error {
	if pm.queueClient == nil {
		return nil // No queue client configured, nothing to cancel
	}

	cancelled, err := pm.queueClient.CancelTimeout(correlationID)
	if err != nil {
		return fmt.Errorf("failed to cancel timeout task: %w", err)
	}

	if cancelled {
		fmt.Printf("Successfully cancelled timeout task for correlation: %s\n", correlationID)
	} else {
		fmt.Printf("Timeout task already processed or not found for correlation: %s\n", correlationID)
	}

	return nil
}

func (sm *StateMachine) MergeInputs(processor *states.JSONPathProcessor,
	processedInput interface{}, result interface{}) (op2 interface{}, op4 error) {
	output := result
	var err error

	if processedInput == nil {
		return output, nil
	}
	if result == nil {
		return processedInput, nil
	}

	// Apply result path
	output, err = processor.ApplyResultPath(processedInput, output, states.StringPtr("$."))
	return output, err
}

// ProcessTimeoutTrigger processes a timeout trigger from the scheduled task
func (pm *StateMachine) ProcessTimeoutTrigger(ctx context.Context, correlationID string) error {
	// Get the correlation record
	correlation, err := pm.repositoryManager.GetMessageCorrelation(ctx, correlationID)
	if err != nil {
		return fmt.Errorf("failed to get correlation record: %w", err)
	}

	// Check if correlation is still waiting
	if correlation.Status != WAITING {
		// Already processed (message received), skip timeout processing
		fmt.Printf("Correlation %s already processed with status %s, skipping timeout\n", correlationID, correlation.Status)
		return nil
	}

	// Get the executionRecord
	executionRecord, err := pm.repositoryManager.GetExecution(ctx, correlation.ExecutionID)
	if err != nil {
		return fmt.Errorf("failed to get executionRecord: %w", err)
	}
	triggerKey := fmt.Sprintf("%s_%s", types.TriggerTimeoutBase, executionRecord.CurrentState)
	// Prepare timeout input
	timeoutInput := map[string]interface{}{
		triggerKey:       true,
		"correlation_id": correlationID,
		"execution_id":   correlation.ExecutionID,
		"state_name":     correlation.StateName,
	}

	processor := states.JSONPathProcessor{}
	// use last execution(s) output as the exec.Input
	mergedInput, err := pm.MergeInputs(&processor, executionRecord.Output, timeoutInput)

	if err != nil {
		return fmt.Errorf("failed to merge inputs: %w", err)
	}

	// Create executionRecord context for resumption
	execCtx := execution.Execution{
		ID:                    executionRecord.ExecutionID,
		StateMachineID:        executionRecord.StateMachineID,
		Name:                  executionRecord.Name,
		Status:                executionRecord.Status,
		CurrentState:          executionRecord.CurrentState,
		Input:                 mergedInput,
		StartTime:             *executionRecord.StartTime,
		HistorySequenceNumber: executionRecord.HistorySequenceNumber,
	}

	// Resume executionRecord with timeout trigger
	_, err = pm.ResumeExecution(ctx, &execCtx)
	return err
}

func (pm *StateMachine) GetRepositoryManager() *repository.Manager {
	return pm.repositoryManager
}

func (pm *StateMachine) GetID() string {
	return pm.stateMachineID
}

// SetQueueClient sets the queue client for distributed execution
func (pm *StateMachine) SetQueueClient(client *queue.Client) {
	pm.queueClient = client
}

// GetQueueClient returns the queue client
func (pm *StateMachine) GetQueueClient() *queue.Client {
	return pm.queueClient
}

// SetParallelOrchestrator sets the parallel orchestrator for distributed
// parallel branch execution.
func (pm *StateMachine) SetParallelOrchestrator(orch *parallel.ParallelOrchestrator) {
	pm.parallelOrchestrator = orch
}

// GetParallelOrchestrator returns the parallel orchestrator.
func (pm *StateMachine) GetParallelOrchestrator() *parallel.ParallelOrchestrator {
	return pm.parallelOrchestrator
}

// SetRedisClient configures the Redis client and initializes the parallel
// orchestrator. Call this after SetQueueClient for parallel state support.
func (pm *StateMachine) SetRedisClient(ctx context.Context, rdb *redis.Client) error {
	if pm.queueClient == nil {
		return fmt.Errorf("queue client must be set before Redis client")
	}

	smFactory := func(ctx2 context.Context, smID string, mgr *repository.Manager) (batch.StateMachine, error) {
		sm, err := NewFromDefnId(ctx2, smID, mgr)
		return sm, err
	}

	orch, err := parallel.NewOrchestrator(ctx, rdb, pm.repositoryManager, pm.queueClient, smFactory)
	if err != nil {
		return fmt.Errorf("failed to create parallel orchestrator: %w", err)
	}
	pm.parallelOrchestrator = orch
	return nil
}

// SetRecoveryManager sets the recovery manager for crash-resilient execution
func (pm *StateMachine) SetRecoveryManager(manager *recovery.RecoveryManager) {
	pm.recoveryManager = manager
}

// GetRecoveryManager returns the recovery manager
func (pm *StateMachine) GetRecoveryManager() *recovery.RecoveryManager {
	return pm.recoveryManager
}

// StartRecoveryScanner starts the background recovery scanner
func (pm *StateMachine) StartRecoveryScanner(config *recovery.RecoveryConfig) error {
	if pm.recoveryManager == nil {
		pm.recoveryManager = recovery.NewRecoveryManager(pm.repositoryManager, config)
	}

	// Create recovery function that wraps RunExecution
	recoveryFunc := func(ctx context.Context, execCtx *execution.Execution) (*execution.Execution, error) {
		return pm.RunExecution(ctx, execCtx.Input, execCtx)
	}

	return pm.recoveryManager.StartBackgroundScanner(recoveryFunc)
}

// StopRecoveryScanner stops the background recovery scanner
func (pm *StateMachine) StopRecoveryScanner() error {
	if pm.recoveryManager == nil {
		return nil
	}
	return pm.recoveryManager.StopBackgroundScanner()
}

func (pm *StateMachine) GetStartAt() string {
	return pm.statemachine.GetStartAt()
}

func (pm *StateMachine) GetState(name string) (states.State, error) {
	return pm.statemachine.GetState(name)
}

func (pm *StateMachine) IsTimeout(startTime time.Time) bool {
	return pm.statemachine.IsTimeout(startTime)
}

func (pm *StateMachine) SaveDefinition(ctx context.Context) error {
	record, err := pm.statemachine.ToRecord()
	if err != nil {
		return err
	}

	// Use the explicit stateMachineID if it was provided to New
	if pm.stateMachineID != "" {
		record.ID = pm.stateMachineID
	}
	if pm.statemachine.Name != "" {
		record.Name = pm.statemachine.Name
	}

	return pm.repositoryManager.SaveStateMachine(ctx, record)
}

// BatchExecutionResult represents the result of a batch execution
type BatchExecutionResult struct {
	SourceExecutionID string
	Execution         *execution.Execution
	Error             error
	Index             int
}

// ExecuteBatch launches chained executions for multiple source executions in batch
// It retrieves source execution IDs based on the filter and launches chained executions for each
func (pm *StateMachine) ExecuteBatch(
	ctx context.Context,
	filter *repository.ExecutionFilter,
	sourceStateName string,
	opts *statemachine2.BatchExecutionOptions,
	execOpts ...statemachine2.ExecutionOption,
) ([]*BatchExecutionResult, error) {
	// Set defaults for batch options
	if opts == nil {
		opts = &statemachine2.BatchExecutionOptions{
			NamePrefix:        fmt.Sprintf("batch-exec-%d", time.Now().Unix()),
			ConcurrentBatches: 1,
			StopOnError:       false,
		}
	}

	linkedExecutionFilter := &repository.LinkedExecutionFilter{}
	config := &statemachine2.ExecutionConfig{}
	for _, execOpt := range execOpts {
		execOpt(config)
	}

	if config.ApplyUnique {
		linkedExecutionFilter.SourceStateMachineID = filter.StateMachineID
		if sourceStateName != "" {
			linkedExecutionFilter.SourceStateName = sourceStateName
		}
		if config.InputTransformerName != "" {
			linkedExecutionFilter.InputTransformerName = config.InputTransformerName
		}

		sourceStateMachineId := filter.StateMachineID

		sourceExecutionIDs, err := pm.repositoryManager.ListNonLinkedExecutions(ctx, filter, linkedExecutionFilter)
		if err != nil {
			return nil, fmt.Errorf("failed to list non-linked-source executions: %w", err)
		}

		if len(sourceExecutionIDs) == 0 {
			return []*BatchExecutionResult{}, nil
		}

		stringExecutionIDs := make([]string, len(sourceExecutionIDs))
		for i, v := range sourceExecutionIDs {
			stringExecutionIDs[i] = v.ExecutionID
		}

		return pm.executeBatchConcurrent(ctx, sourceStateMachineId, stringExecutionIDs, pm.GetID(), sourceStateName, opts, execOpts...)
	}
	// Retrieve source execution IDs based on filter
	sourceStateMachineId := filter.StateMachineID
	sourceExecutionIDs, err := pm.repositoryManager.ListExecutionIDs(ctx, filter)
	if err != nil {
		return nil, fmt.Errorf("failed to list source-executions: %w", err)
	}

	if len(sourceExecutionIDs) == 0 {
		return []*BatchExecutionResult{}, nil
	}

	return pm.executeBatchConcurrent(ctx, sourceStateMachineId, sourceExecutionIDs, pm.GetID(), sourceStateName, opts, execOpts...)
}

// executeBatchConcurrent executes chained executions concurrently with controlled parallelism
// If a queue client is configured, tasks are enqueued to the distributed queue
// Otherwise, tasks are executed locally with goroutines
func (pm *StateMachine) executeBatchConcurrent(
	ctx context.Context,
	sourceStateMachineId string,
	sourceExecutionIDs []string,
	targetMachineID string,
	sourceStateName string,
	opts *statemachine2.BatchExecutionOptions,
	execOpts ...statemachine2.ExecutionOption,
) ([]*BatchExecutionResult, error) {
	// If queue client is configured, use distributed execution
	if opts.DoMicroBatch && opts.MicroBatchSize > 0 {
		return pm.executeMicroBatch(ctx, sourceStateMachineId, sourceExecutionIDs, targetMachineID, sourceStateName, opts, execOpts...)
	}

	// micro batching not requested follow general course of action
	if pm.queueClient != nil {
		return pm.executeBatchViaQueue(ctx, sourceExecutionIDs, sourceStateName, opts, execOpts...)
	}
	// Otherwise, execute locally (original implementation)
	return pm.executeBatchLocal(ctx, sourceExecutionIDs, sourceStateName, opts, execOpts...)
}

// executeBatchViaQueue enqueues execution tasks to the distributed queue
func (pm *StateMachine) executeBatchViaQueue(
	ctx context.Context,
	sourceExecutionIDs []string,
	sourceStateName string,
	opts *statemachine2.BatchExecutionOptions,
	execOpts ...statemachine2.ExecutionOption,
) ([]*BatchExecutionResult, error) {
	results := make([]*BatchExecutionResult, len(sourceExecutionIDs))

	for idx, sourceExecID := range sourceExecutionIDs {
		// Notify start
		if opts.OnExecutionStart != nil {
			opts.OnExecutionStart(sourceExecID, idx)
		}
		config := &statemachine2.ExecutionConfig{}
		for _, execOpt := range execOpts {
			execOpt(config)
		}

		// Create task payload
		payload := &queue.ExecutionTaskPayload{
			StateMachineID:       pm.stateMachineID,
			SourceExecutionID:    sourceExecID,
			SourceStateName:      sourceStateName,
			InputTransformerName: config.InputTransformerName,
			ExecutionName:        fmt.Sprintf("%s-%d", opts.NamePrefix, idx),
			ExecutionIndex:       idx,
			Input:                nil, // Input will be derived from source execution
		}

		// Enqueue the task
		taskInfo, err := pm.queueClient.EnqueueExecution(payload)

		result := &BatchExecutionResult{
			SourceExecutionID: sourceExecID,
			Execution:         nil, // Execution will be processed by worker
			Error:             err,
			Index:             idx,
		}
		results[idx] = result

		// Notify completion (task enqueued, not executed)
		if opts.OnExecutionComplete != nil {
			opts.OnExecutionComplete(sourceExecID, idx, err)
		}

		if err != nil {
			if opts.StopOnError {
				return results, fmt.Errorf("failed to enqueue task at index %d: %w", idx, err)
			}
		} else {
			fmt.Printf("Enqueued execution task: TaskID=%s, Queue=%s, SourceExecutionID=%s\n",
				taskInfo.ID, taskInfo.Queue, sourceExecID)
		}
	}

	return results, nil
}

// executeBatchLocal executes chained executions locally with goroutines
func (pm *StateMachine) executeBatchLocal(
	ctx context.Context,
	sourceExecutionIDs []string,
	sourceStateName string,
	opts *statemachine2.BatchExecutionOptions,
	execOpts ...statemachine2.ExecutionOption,
) ([]*BatchExecutionResult, error) {
	results := make([]*BatchExecutionResult, len(sourceExecutionIDs))
	var mu sync.Mutex
	var wg sync.WaitGroup

	// Create semaphore for controlling concurrency
	semaphore := make(chan struct{}, opts.ConcurrentBatches)
	errChan := make(chan error, 1)
	stopProcessing := false

	for idx, sourceExecID := range sourceExecutionIDs {
		// Check if we should stop processing
		if stopProcessing {
			break
		}

		wg.Add(1)
		go func(index int, srcExecID string) {
			defer wg.Done()

			// Acquire semaphore
			semaphore <- struct{}{}
			defer func() { <-semaphore }()

			// Check if we should stop
			if stopProcessing {
				return
			}

			// Notify start
			if opts.OnExecutionStart != nil {
				opts.OnExecutionStart(srcExecID, index)
			}

			// Prepare execution options
			chainedOpts := make([]statemachine2.ExecutionOption, 0, len(execOpts)+2)
			chainedOpts = append(chainedOpts, execOpts...)
			chainedOpts = append(chainedOpts,
				statemachine2.WithExecutionName(fmt.Sprintf("%s-%d", opts.NamePrefix, index)),
				statemachine2.WithSourceExecution(srcExecID, sourceStateName),
			)

			// Execute chained execution
			exec, err := pm.Execute(ctx, nil, chainedOpts...)

			result := &BatchExecutionResult{
				SourceExecutionID: srcExecID,
				Execution:         exec,
				Error:             err,
				Index:             index,
			}

			// Store result
			mu.Lock()
			results[index] = result
			mu.Unlock()

			// Notify completion
			if opts.OnExecutionComplete != nil {
				opts.OnExecutionComplete(srcExecID, index, err)
			}

			// Handle error
			if err != nil && opts.StopOnError {
				select {
				case errChan <- fmt.Errorf("batch execution failed at index %d: %w", index, err):
					stopProcessing = true
				default:
				}
			}
		}(idx, sourceExecID)
	}

	// Wait for all goroutines to complete
	wg.Wait()
	close(errChan)

	// Check if there was a stop error
	if err := <-errChan; err != nil {
		return results, err
	}

	return results, nil
}

// SetExecutor attaches a custom executor (with local Go functions registered)
// to this state machine.  Call before Execute.
func (pm *StateMachine) SetExecutor(exec *executor.BaseExecutor) {
	pm.executor = exec
}

// ExecuteBulk executes a bulk of inputs directly without querying repository
// Unlike ExecuteBatch which uses filters to find source executions,
// ExecuteBulk takes input data directly and schedules executions on the queue
// or executes locally
func (pm *StateMachine) ExecuteBulk(
	ctx context.Context,
	inputs []interface{},
	opts *statemachine2.BulkExecutionOptions,
	execOpts ...statemachine2.ExecutionOption,
) ([]*BatchExecutionResult, error) {
	if opts == nil {
		opts = &statemachine2.BulkExecutionOptions{
			NamePrefix:        fmt.Sprintf("bulk-exec-%d", time.Now().Unix()),
			ConcurrentBatches: 1,
			StopOnError:       false,
		}
	}

	if len(inputs) == 0 {
		return []*BatchExecutionResult{}, nil
	}

	// Micro-batch path
	if opts.DoMicroBatch && opts.MicroBatchSize > 0 {
		return pm.executeBulkMicroBatch(ctx, inputs, opts, execOpts...)
	}

	// If queue client is configured, use distributed execution
	if pm.queueClient != nil {
		return pm.executeBulkViaQueue(ctx, inputs, opts, execOpts...)
	}

	// Otherwise, execute locally
	return pm.executeBulkLocal(ctx, inputs, opts, execOpts...)
}

// executeBulkViaQueue enqueues bulk execution tasks to the distributed queue
func (pm *StateMachine) executeBulkViaQueue(
	ctx context.Context,
	inputs []interface{},
	opts *statemachine2.BulkExecutionOptions,
	execOpts ...statemachine2.ExecutionOption,
) ([]*BatchExecutionResult, error) {
	results := make([]*BatchExecutionResult, len(inputs))

	for idx, input := range inputs {
		if opts.OnExecutionStart != nil {
			opts.OnExecutionStart(input, idx)
		}

		config := &statemachine2.ExecutionConfig{}
		for _, execOpt := range execOpts {
			execOpt(config)
		}

		payload := &queue.ExecutionTaskPayload{
			StateMachineID:       pm.stateMachineID,
			SourceExecutionID:    "",
			SourceStateName:      "",
			InputTransformerName: config.InputTransformerName,
			ApplyUnique:          config.ApplyUnique,
			ExecutionName:        fmt.Sprintf("%s-%d", opts.NamePrefix, idx),
			ExecutionIndex:       idx,
			Input:                input,
		}

		taskInfo, err := pm.queueClient.EnqueueExecution(payload)

		result := &BatchExecutionResult{
			SourceExecutionID: "",
			Execution:         nil,
			Error:             err,
			Index:             idx,
		}
		results[idx] = result

		if opts.OnExecutionComplete != nil {
			opts.OnExecutionComplete(input, idx, err)
		}

		if err != nil {
			if opts.StopOnError {
				return results, fmt.Errorf("failed to enqueue bulk task at index %d: %w", idx, err)
			}
		} else {
			fmt.Printf("Enqueued bulk execution task: TaskID=%s, Queue=%s, Index=%d\n",
				taskInfo.ID, taskInfo.Queue, idx)
		}
	}

	return results, nil
}

// executeBulkLocal executes bulk inputs locally with goroutines
func (pm *StateMachine) executeBulkLocal(
	ctx context.Context,
	inputs []interface{},
	opts *statemachine2.BulkExecutionOptions,
	execOpts ...statemachine2.ExecutionOption,
) ([]*BatchExecutionResult, error) {
	results := make([]*BatchExecutionResult, len(inputs))
	var mu sync.Mutex
	var wg sync.WaitGroup

	semaphore := make(chan struct{}, opts.ConcurrentBatches)
	errChan := make(chan error, 1)
	stopProcessing := false

	for idx, input := range inputs {
		if stopProcessing {
			break
		}

		wg.Add(1)
		go func(index int, inputData interface{}) {
			defer wg.Done()

			semaphore <- struct{}{}
			defer func() { <-semaphore }()

			if stopProcessing {
				return
			}

			if opts.OnExecutionStart != nil {
				opts.OnExecutionStart(inputData, index)
			}

			execOptsCopy := make([]statemachine2.ExecutionOption, 0, len(execOpts)+1)
			execOptsCopy = append(execOptsCopy, execOpts...)
			execOptsCopy = append(execOptsCopy,
				statemachine2.WithExecutionName(fmt.Sprintf("%s-%d", opts.NamePrefix, index)),
			)

			exec, err := pm.Execute(ctx, inputData, execOptsCopy...)

			result := &BatchExecutionResult{
				SourceExecutionID: "",
				Execution:         exec,
				Error:             err,
				Index:             index,
			}

			mu.Lock()
			results[index] = result
			mu.Unlock()

			if opts.OnExecutionComplete != nil {
				opts.OnExecutionComplete(inputData, index, err)
			}

			if err != nil && opts.StopOnError {
				select {
				case errChan <- fmt.Errorf("bulk execution failed at index %d: %w", index, err):
					stopProcessing = true
				default:
				}
			}
		}(idx, input)
	}

	wg.Wait()
	close(errChan)

	if len(errChan) > 0 {
		if err := <-errChan; err != nil {
			return results, err
		}
	}

	return results, nil
}

// executeBulkMicroBatch executes bulk inputs using micro-batch streaming pattern
// It uses the bulk orchestrator state machine to manage the micro-batch lifecycle
func (pm *StateMachine) executeBulkMicroBatch(
	ctx context.Context,
	inputs []interface{},
	opts *statemachine2.BulkExecutionOptions,
	execOpts ...statemachine2.ExecutionOption,
) ([]*BatchExecutionResult, error) {
	if opts.RedisClient == nil {
		return nil, fmt.Errorf("executeBulkMicroBatch: opts.RedisClient must be set when DoMicroBatch=true")
	}

	rdb, ok := opts.RedisClient.(*redis.Client)
	if !ok {
		return nil, fmt.Errorf("executeBulkMicroBatch: opts.RedisClient must be *redis.Client")
	}

	smFactory := func(ctx context.Context, smID string, mgr *repository.Manager) (batch.StateMachine, error) {
		sm, err := NewFromDefnId(ctx, smID, mgr)
		return sm, err
	}
	smCreator := func(def []byte, isJSON bool, smID string, mgr *repository.Manager) (batch.StateMachine, error) {
		sm, err := New(def, isJSON, smID, mgr)
		return sm, err
	}

	orch, err := batch.NewOrchestrator(ctx, rdb, pm, smFactory, smCreator)
	if err != nil {
		return nil, fmt.Errorf("executeBulkMicroBatch: new orchestrator: %w", err)
	}

	defJSON := batch.BulkOrchestratorDefinitionJSON()
	if err := orch.EnsureDefinition(ctx, defJSON, batch.BulkOrchestratorStateMachineID); err != nil {
		return nil, fmt.Errorf("executeBulkMicroBatch: ensure definition: %w", err)
	}

	batchID := fmt.Sprintf("bulk-mb-%s-%d", pm.GetID(), time.Now().UnixNano())

	doneCh, err := orch.RunBulk(ctx, batchID, inputs, pm.GetID(), opts, execOpts)
	if err != nil {
		return nil, fmt.Errorf("executeBulkMicroBatch: launch: %w", err)
	}

	result := &BatchExecutionResult{
		SourceExecutionID: batchID,
		Execution:         nil,
		Error:             nil,
		Index:             0,
	}

	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		if orchErr := <-doneCh; orchErr != nil {
			result.Error = orchErr
		}
	}

	return []*BatchExecutionResult{result}, nil
}
