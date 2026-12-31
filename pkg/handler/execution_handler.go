// pkg/handler/execution_handler.go
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/hussainpithawala/state-machine-amz-go/pkg/batch"
	"github.com/hussainpithawala/state-machine-amz-go/pkg/execution"
	"github.com/hussainpithawala/state-machine-amz-go/pkg/parallel"
	"github.com/hussainpithawala/state-machine-amz-go/pkg/queue"
	"github.com/hussainpithawala/state-machine-amz-go/pkg/repository"
	statemachine2 "github.com/hussainpithawala/state-machine-amz-go/pkg/statemachine"
	"github.com/hussainpithawala/state-machine-amz-go/pkg/statemachine/persistent"
	"github.com/hussainpithawala/state-machine-amz-go/pkg/types"
)

const MinGroupConcurrency = 10
const MaxGroupConcurrency = 500

// ExecutionHandler implements queue.ExecutionHandler interface
// It handles all types of execution tasks from the queue including regular, chained, and timeout executions
type ExecutionHandler struct {
	repositoryManager    *repository.Manager
	queueClient          *queue.Client
	executionContext     types.ExecutionContext
	orchestrator         *batch.Orchestrator
	parallelOrchestrator *parallel.ParallelOrchestrator
}

// NewExecutionHandler creates a new execution handler
func NewExecutionHandler(repositoryManager *repository.Manager, queueClient *queue.Client) *ExecutionHandler {
	return &ExecutionHandler{
		repositoryManager: repositoryManager,
		queueClient:       queueClient,
		executionContext:  nil,
	}
}

// NewExecutionHandlerWithContext creates a new execution handler with an execution context
func NewExecutionHandlerWithContext(repositoryManager *repository.Manager, queueClient *queue.Client, execCtx types.ExecutionContext, orchestrator *batch.Orchestrator) *ExecutionHandler {
	return &ExecutionHandler{
		repositoryManager: repositoryManager,
		queueClient:       queueClient,
		executionContext:  execCtx,
		orchestrator:      orchestrator,
	}
}

// SetParallelOrchestrator enables persistent Parallel states: executions run by
// this handler queue their branches as separate executions, and finished
// branches resume their parent. Without it, branches run in-process.
func (h *ExecutionHandler) SetParallelOrchestrator(orch *parallel.ParallelOrchestrator) {
	h.parallelOrchestrator = orch
}

// HandleExecution processes a state machine execution task from the queue
// This method handles:
// 1. Regular executions with direct input
// 2. Chained executions from source executions
// 3. Timeout-triggered executions
func (h *ExecutionHandler) HandleExecution(ctx context.Context, payload *queue.ExecutionTaskPayload) error {
	// Load the state machine definition
	sm, err := h.loadStateMachine(ctx, payload.StateMachineID)
	if err != nil {
		return err
	}

	// Add execution context if available
	if h.executionContext != nil {
		ctx = context.WithValue(ctx, types.ExecutionContextKey, h.executionContext)
	}

	if skipped, err := h.skipAbortedBranch(ctx, payload); skipped {
		return err
	}

	// Route to appropriate handler based on execution type
	if payload.IsTimeout {
		return h.handleTimeoutExecution(ctx, sm, payload)
	}

	// Handle regular or chained execution
	return h.handleRegularExecution(ctx, sm, payload, h.orchestrator)
}

// handleRegularExecution handles regular or chained executions
func (h *ExecutionHandler) handleRegularExecution(ctx context.Context, sm *persistent.StateMachine, payload *queue.ExecutionTaskPayload, orchestrator *batch.Orchestrator) error {
	var input interface{}

	// Determine input source
	if payload.SourceExecutionID != "" {
		// Chained execution - derive input from source execution
		output, err := h.repositoryManager.GetExecutionOutput(ctx, payload.SourceExecutionID, payload.SourceStateName)
		if err != nil {
			err2 := h.processBatchBarrier(ctx, payload, err, orchestrator)

			if err2 != nil {
				return fmt.Errorf("failed to processBatch Barrier: %w", err2)
			}

			return fmt.Errorf("failed to get source execution output: %w", err)
		}
		input = output
	} else if payload.Input != nil {
		// Direct input provided
		if inputBytes, ok := payload.Input.([]byte); ok {
			if err := json.Unmarshal(inputBytes, &input); err != nil {
				return fmt.Errorf("failed to unmarshal input: %w", err)
			}
		} else {
			input = parallel.WorkerExtractInput(payload.Input)
		}
	}

	// Build execution options
	execOpts := []statemachine2.ExecutionOption{
		statemachine2.WithExecutionName(payload.ExecutionName),
	}

	// Add source execution option if this is a chained execution
	if payload.SourceExecutionID != "" {
		execOpts = append(execOpts,
			statemachine2.WithSourceExecution(payload.SourceExecutionID, payload.SourceStateName),
			statemachine2.WithUniqueness(payload.ApplyUnique),
			statemachine2.WithInputTransformerName(payload.InputTransformerName),
		)
	}

	// Execute the state machine
	exec, err := sm.Execute(ctx, input, execOpts...)

	err2 := h.processBatchBarrier(ctx, payload, err, orchestrator)
	if err2 != nil {
		return err2
	}

	// Signal parallel branch completion if this was a parallel branch task
	if err3 := h.processParallelBarrier(ctx, payload, exec, err); err3 != nil {
		// Fail the task so that the queue retries the signal.
		return fmt.Errorf("failed to signal parallel branch completion: %w", err3)
	}

	if err != nil {
		return fmt.Errorf("execution failed: %w", err)
	}

	// Check execution status
	if exec.Status == persistent.FAILED {
		return fmt.Errorf("execution completed with FAILED status: %v", exec.Error)
	}

	fmt.Printf("Execution completed: ID=%s, Status=%s\n", exec.ID, exec.Status)
	return nil
}

func (h *ExecutionHandler) processBatchBarrier(ctx context.Context, payload *queue.ExecutionTaskPayload, err error, orchestrator *batch.Orchestrator) error {
	if meta, ok := batch.WorkerExtractMeta(payload.Input); ok {
		outcome := batch.TaskOutcome{
			BatchID:      meta.BatchID,
			MicroBatchID: meta.MicroBatchID,
			TaskID:       payload.SourceExecutionID,
			Success:      err == nil,
			CompletedAt:  time.Now(),
		}
		log.Printf("info: micro-batch task completed for %s", meta.MicroBatchID)

		if err != nil {
			log.Printf("error: micro-batch task failed for %s: %v", meta.MicroBatchID, err)
			log.Print("Yet, barrier will be removed since batch progression cannot be affected")
		}
		errSignal := orchestrator.SignalMicroBatchComplete(ctx, meta, outcome)
		if errSignal != nil {
			fmt.Printf("warn: micro-batch orchestrator signal: %v\n", errSignal)
			return errSignal
		}
	}
	return nil
}

// loadStateMachine loads a definition and connects it to the queue, for timeouts
// and persistent Parallel states.
func (h *ExecutionHandler) loadStateMachine(ctx context.Context, id string) (*persistent.StateMachine, error) {
	sm, err := persistent.NewFromDefnId(ctx, id, h.repositoryManager)
	if err != nil {
		return nil, fmt.Errorf("failed to load state machine: %w", err)
	}
	sm.SetQueueClient(h.queueClient)
	if h.parallelOrchestrator != nil {
		sm.SetParallelOrchestrator(h.parallelOrchestrator)
	}
	return sm, nil
}

// skipAbortedBranch reports whether the task is a parallel branch that need not
// start because a FAIL_FAST sibling has already failed.
func (h *ExecutionHandler) skipAbortedBranch(ctx context.Context, payload *queue.ExecutionTaskPayload) (bool, error) {
	if h.parallelOrchestrator == nil {
		return false, nil
	}
	meta, ok := parallel.WorkerExtractMeta(payload.Input)
	if !ok || !h.parallelOrchestrator.IsFailFast(ctx, meta.ParallelID) {
		return false, nil
	}
	log.Printf("info: skipping parallel branch %d of %s: another branch failed", meta.BranchIndex, meta.ParallelID)
	return true, h.parallelOrchestrator.SignalBranchAborted(ctx, meta)
}

// processParallelBarrier signals the parallel orchestrator when a branch
// execution completes. If this was the last branch, the orchestrator resumes
// the parent execution.
func (h *ExecutionHandler) processParallelBarrier(ctx context.Context, payload *queue.ExecutionTaskPayload, exec *execution.Execution, execErr error) error {
	meta, ok := parallel.WorkerExtractMeta(payload.Input)
	if !ok {
		return nil
	}
	if h.parallelOrchestrator == nil {
		return fmt.Errorf("received branch %d of %s but no parallel orchestrator is set", meta.BranchIndex, meta.ParallelID)
	}

	var status string
	var branchOutput interface{}
	if exec != nil {
		status, branchOutput = exec.Status, exec.Output
	} else if record, err := h.repositoryManager.GetExecutionByName(ctx, payload.StateMachineID, payload.ExecutionName); err == nil {
		// The branch did not run because an earlier delivery of this task already
		// ran it. Signal the outcome of that run, not the duplicate-name error.
		status, branchOutput = record.Status, record.Output
		switch {
		case status == parallel.StatusSucceeded:
			execErr = nil
		case record.Error != "":
			execErr = errors.New(record.Error)
		}
	}

	// A branch waiting on a message or on its own branches is not finished. It
	// signals when it is resumed.
	if status == persistent.PAUSED {
		return nil
	}

	return h.parallelOrchestrator.SignalBranchComplete(ctx, meta, branchOutput, execErr)
}

// handleTimeoutExecution handles timeout-triggered executions
// This occurs when a Message state times out waiting for a correlation
func (h *ExecutionHandler) handleTimeoutExecution(ctx context.Context, sm *persistent.StateMachine, payload *queue.ExecutionTaskPayload) error {
	// Validate payload
	if payload.CorrelationID == "" {
		return fmt.Errorf("correlation ID is required for timeout execution")
	}

	// Get the correlation record
	correlation, err := h.repositoryManager.GetMessageCorrelation(ctx, payload.CorrelationID)
	if err != nil {
		return fmt.Errorf("failed to get correlation record: %w", err)
	}

	// Check if correlation is still waiting
	if correlation.Status != "WAITING" {
		// Already processed (message received), skip timeout processing
		fmt.Printf("Correlation %s already processed with status %s, skipping timeout\n",
			payload.CorrelationID, correlation.Status)
		return fmt.Errorf("correlation already processed")
	}

	// Verify execution exists
	_, err = h.repositoryManager.GetExecution(ctx, payload.ExecutionID)
	if err != nil {
		return fmt.Errorf("failed to get execution: %w", err)
	}

	// Process timeout trigger
	fmt.Printf("Processing timeout trigger: ExecutionID=%s, CorrelationID=%s\n",
		payload.ExecutionID, payload.CorrelationID)

	return sm.ProcessTimeoutTrigger(ctx, payload.CorrelationID)
}

// HandleTimeout processes a dedicated timeout task
// This is called when a timeout boundary event is triggered
func (h *ExecutionHandler) HandleTimeout(ctx context.Context, payload *queue.TimeoutTaskPayload) error {
	// Load the state machine definition
	sm, err := h.loadStateMachine(ctx, payload.StateMachineID)
	if err != nil {
		return err
	}

	// Add execution context if available
	if h.executionContext != nil {
		ctx = context.WithValue(ctx, types.ExecutionContextKey, h.executionContext)
	}

	// Get the correlation record
	correlation, err := h.repositoryManager.GetMessageCorrelation(ctx, payload.CorrelationID)
	if err != nil {
		return fmt.Errorf("failed to get correlation record: %w", err)
	}

	// Check if correlation is still waiting
	if correlation.Status != "WAITING" {
		// Already processed (message received), skip timeout processing
		fmt.Printf("Correlation %s already processed with status %s, skipping timeout\n",
			payload.CorrelationID, correlation.Status)
		return fmt.Errorf("correlation already processed")
	}

	// Verify execution exists and is in valid state
	execRecord, err := h.repositoryManager.GetExecution(ctx, payload.ExecutionID)
	if err != nil {
		return fmt.Errorf("failed to get execution: %w", err)
	}

	if execRecord.Status != persistent.PAUSED {
		fmt.Printf("Execution %s is not in PAUSED state (current: %s), skipping timeout\n",
			payload.ExecutionID, execRecord.Status)
		return fmt.Errorf("execution not in PAUSED state")
	}

	// Process timeout trigger
	fmt.Printf("Processing timeout boundary event: ExecutionID=%s, StateName=%s, CorrelationID=%s\n",
		payload.ExecutionID, payload.StateName, payload.CorrelationID)

	return sm.ProcessTimeoutTrigger(ctx, payload.CorrelationID)
}

// HandleBatchExecution processes an aggregated batch task from the queue.
// This method processes all individual tasks in the batch concurrently using
// goroutines, with controlled parallelism and barrier completion signaling.
func (h *ExecutionHandler) HandleBatchExecution(ctx context.Context, payload *queue.BatchTaskPayload) error {
	log.Printf("Processing batch execution: GroupID=%s, TaskCount=%d", payload.GroupID, payload.TaskCount)

	// Determine concurrency limit (default to number of tasks or reasonable max)
	groupConcurrency := payload.GroupConcurrency

	if groupConcurrency > MaxGroupConcurrency {
		groupConcurrency = MaxGroupConcurrency
		log.Printf("Capping group concurrency to maximum allowed: %d", MaxGroupConcurrency)
	}

	if groupConcurrency <= MinGroupConcurrency {
		groupConcurrency = MinGroupConcurrency
		log.Printf("Capping group concurrency to minimum allowed: %d", MinGroupConcurrency)
	}

	// Semaphore to limit concurrent goroutines
	semaphore := make(chan struct{}, groupConcurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var failures []string

	// Process each individual task in the batch concurrently
	for i, taskData := range payload.Tasks {
		// Parse the individual task payload
		var execPayload queue.ExecutionTaskPayload
		if err := json.Unmarshal(taskData, &execPayload); err != nil {
			return fmt.Errorf("failed to unmarshal task %d in batch %s: %w", i, payload.GroupID, err)
		}

		wg.Add(1)
		go func(index int, taskPayload queue.ExecutionTaskPayload) {
			defer wg.Done()

			// Acquire semaphore
			semaphore <- struct{}{}
			defer func() { <-semaphore }()

			log.Printf("Processing batch task %d/%d: ExecutionName=%s, SourceExecutionID=%s",
				index+1, payload.TaskCount, taskPayload.ExecutionName, taskPayload.SourceExecutionID)

			// Process this individual task using the same logic as regular execution
			skipped, err := h.skipAbortedBranch(ctx, &taskPayload)
			if !skipped {
				err = h.processBatchTask(ctx, &taskPayload)
			}
			if err != nil {
				log.Printf("Batch task %d/%d failed: ExecutionName=%s, Error=%v",
					index+1, payload.TaskCount, taskPayload.ExecutionName, err)

				// Track failure (thread-safe)
				mu.Lock()
				failures = append(failures, fmt.Sprintf("task %d/%d (%s): %v",
					index+1, payload.TaskCount, taskPayload.ExecutionName, err))
				mu.Unlock()
				// Continue processing remaining tasks - don't fail the entire batch
				// This ensures partial completion is tracked
			}
		}(i, execPayload)
	}

	// Wait for all goroutines to complete
	wg.Wait()

	// Report results
	if len(failures) > 0 {
		log.Printf("Batch execution completed with failures: GroupID=%s, Succeeded=%d/%d, Failed=%d",
			payload.GroupID, payload.TaskCount-len(failures), payload.TaskCount, len(failures))
		for _, failure := range failures {
			log.Printf("  - %s", failure)
		}
		return fmt.Errorf("batch execution completed with %d/%d failures in group %s",
			len(failures), payload.TaskCount, payload.GroupID)
	}

	log.Printf("Batch execution completed successfully: GroupID=%s, Processed=%d/%d tasks",
		payload.GroupID, payload.TaskCount, payload.TaskCount)
	return nil
}

// processBatchTask processes a single task within a batch execution context
func (h *ExecutionHandler) processBatchTask(ctx context.Context, payload *queue.ExecutionTaskPayload) error {
	// Load the state machine definition
	sm, err := h.loadStateMachine(ctx, payload.StateMachineID)
	if err != nil {
		return err
	}

	// Add execution context if available
	if h.executionContext != nil {
		ctx = context.WithValue(ctx, types.ExecutionContextKey, h.executionContext)
	}

	// Build execution options
	execOpts := []statemachine2.ExecutionOption{
		statemachine2.WithExecutionName(payload.ExecutionName),
	}

	// Add source execution option if this is a chained execution
	if payload.SourceExecutionID != "" {
		execOpts = append(execOpts,
			statemachine2.WithSourceExecution(payload.SourceExecutionID, payload.SourceStateName),
			statemachine2.WithUniqueness(payload.ApplyUnique),
			statemachine2.WithInputTransformerName(payload.InputTransformerName),
		)
	}

	// Prepare input
	var input interface{}
	if payload.SourceExecutionID != "" {
		// Chained execution - derive input from source execution
		output, err := h.repositoryManager.GetExecutionOutput(ctx, payload.SourceExecutionID, payload.SourceStateName)
		if err != nil {
			// Still signal barrier even on failure
			if barrierErr := h.processBatchBarrier(ctx, payload, err, h.orchestrator); barrierErr != nil {
				fmt.Printf("warn: processBatchBarrier failed: %v\n", barrierErr)
			}
			return fmt.Errorf("failed to get source execution output: %w", err)
		}
		input = output
	} else if payload.Input != nil {
		// Direct input provided
		if inputBytes, ok := payload.Input.([]byte); ok {
			if err := json.Unmarshal(inputBytes, &input); err != nil {
				return fmt.Errorf("failed to unmarshal input: %w", err)
			}
		} else {
			input = parallel.WorkerExtractInput(payload.Input)
		}
	}

	// Execute the state machine
	exec, err := sm.Execute(ctx, input, execOpts...)

	// Process barrier for micro-batch tracking
	if barrierErr := h.processBatchBarrier(ctx, payload, err, h.orchestrator); barrierErr != nil {
		fmt.Printf("warn: processBatchBarrier failed: %v\n", barrierErr)
	}

	// Signal parallel branch completion
	if err3 := h.processParallelBarrier(ctx, payload, exec, err); err3 != nil {
		return fmt.Errorf("failed to signal parallel branch completion: %w", err3)
	}

	if err != nil {
		return fmt.Errorf("execution failed: %w", err)
	}

	// Check execution status
	if exec.Status == persistent.FAILED {
		return fmt.Errorf("execution completed with FAILED status: %v", exec.Error)
	}

	fmt.Printf("Batch task execution completed: ID=%s, Status=%s\n", exec.ID, exec.Status)
	return nil
}

// SetExecutionContext sets the execution context for the handler
func (h *ExecutionHandler) SetExecutionContext(execCtx types.ExecutionContext) {
	h.executionContext = execCtx
}

// GetRepositoryManager returns the repository manager
func (h *ExecutionHandler) GetRepositoryManager() *repository.Manager {
	return h.repositoryManager
}

// GetQueueClient returns the queue client
func (h *ExecutionHandler) GetQueueClient() *queue.Client {
	return h.queueClient
}
