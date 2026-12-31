package parallel

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
	"sort"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/hussainpithawala/state-machine-amz-go/internal/states"
	"github.com/hussainpithawala/state-machine-amz-go/pkg/batch"
	"github.com/hussainpithawala/state-machine-amz-go/pkg/execution"
	"github.com/hussainpithawala/state-machine-amz-go/pkg/queue"
	"github.com/hussainpithawala/state-machine-amz-go/pkg/repository"
	"github.com/hussainpithawala/state-machine-amz-go/pkg/types"
)

const (
	failFastRedisKey    = "parallel:%s:failed"
	resumeClaimRedisKey = "parallel:%s:resumed"
)

var branchExecName = regexp.MustCompile(`^(parallel-.+)-branch-\d+$`)

// ParallelOrchestrator runs the branches of a persistent Parallel state as
// separate queued executions and resumes the parent once they have finished.
//
// The branch records in the repository are the source of truth for completion,
// so signaling the same branch twice (for example on a queue retry) is safe.
// Redis only elects the single worker that resumes the parent.
type ParallelOrchestrator struct {
	rdb       *redis.Client
	repo      *repository.Manager
	queueCli  *queue.Client
	smFactory batch.StateMachineFactory
}

// NewOrchestrator creates a new ParallelOrchestrator.
func NewOrchestrator(ctx context.Context, rdb *redis.Client, repo *repository.Manager, queueCli *queue.Client, smFactory batch.StateMachineFactory) (*ParallelOrchestrator, error) {
	if err := rdb.Ping(ctx).Err(); err != nil {
		return nil, fmt.Errorf("parallel/orchestrator: connect to redis: %w", err)
	}
	return &ParallelOrchestrator{
		rdb:       rdb,
		repo:      repo,
		queueCli:  queueCli,
		smFactory: smFactory,
	}, nil
}

// PrepareBranches implements types.ParallelDispatcher. It accepts branches as
// interface{} (must be []states.Branch), saves a definition and a RUNNING
// record for each, and returns a function that queues them all.
func (o *ParallelOrchestrator) PrepareBranches(
	ctx context.Context,
	parallelID, parentExecID, parentSMID, parentStateName string,
	branches interface{},
	input interface{},
	failurePolicy string,
) (branchExecIDs []string, dispatch func(context.Context) error, err error) {
	typedBranches, ok := branches.([]states.Branch)
	if !ok {
		return nil, nil, fmt.Errorf("parallel/orchestrator: branches must be []states.Branch")
	}
	if failurePolicy != FailurePolicyWaitForAll && failurePolicy != FailurePolicyFailFast {
		return nil, nil, fmt.Errorf("parallel/orchestrator: unknown failure policy %q", failurePolicy)
	}

	branchExecIDs = make([]string, len(typedBranches))
	payloads := make([]*queue.ExecutionTaskPayload, len(typedBranches))

	for i, branch := range typedBranches {
		defnJSON, smID, err := CreateBranchDefinition(parentSMID, parentStateName, i, branch)
		if err != nil {
			return nil, nil, fmt.Errorf("parallel/orchestrator: create branch definition %d: %w", i, err)
		}

		now := time.Now().UTC()
		if err := o.repo.SaveStateMachine(ctx, &repository.StateMachineRecord{
			ID:         smID,
			Name:       smID,
			Definition: string(defnJSON),
			Version:    "1.0",
			CreatedAt:  now,
			UpdatedAt:  now,
		}); err != nil {
			return nil, nil, fmt.Errorf("parallel/orchestrator: save branch SM %d: %w", i, err)
		}

		execName := fmt.Sprintf("%s-branch-%d", parallelID, i)
		branchExecIDs[i] = execName

		if err := o.repo.SaveParallelExecution(ctx, &repository.ParallelExecutionRecord{
			ID:              fmt.Sprintf("pe-%s-%d", parallelID, i),
			ParallelID:      parallelID,
			ParentExecID:    parentExecID,
			ParentSMID:      parentSMID,
			ParentStateName: parentStateName,
			BranchIndex:     i,
			BranchExecID:    execName,
			BranchSMID:      smID,
			Status:          StatusRunning,
			FailurePolicy:   failurePolicy,
		}); err != nil {
			return nil, nil, fmt.Errorf("parallel/orchestrator: save branch record %d: %w", i, err)
		}

		payloads[i] = &queue.ExecutionTaskPayload{
			StateMachineID: smID,
			ExecutionName:  execName,
			Input: map[string]interface{}{
				ParallelBranchInputKey: map[string]interface{}{
					"parallel_id":       parallelID,
					"branch_index":      i,
					"parent_exec_id":    parentExecID,
					"parent_sm_id":      parentSMID,
					"parent_state_name": parentStateName,
					"failure_policy":    failurePolicy,
				},
				ParallelInputKey: input,
			},
		}
	}

	return branchExecIDs, func(ctx context.Context) error {
		return o.enqueueBranches(ctx, parallelID, parentSMID, payloads)
	}, nil
}

// enqueueBranches queues the prepared branches where a worker is known to be
// listening: the queue the parent itself is being processed from or, when it is
// not running in a worker, the queue named after the parent state machine.
func (o *ParallelOrchestrator) enqueueBranches(ctx context.Context, parallelID, parentSMID string, payloads []*queue.ExecutionTaskPayload) error {
	queueName, ok := queue.QueueFromContext(ctx)
	if !ok {
		queueName = parentSMID
	}

	var errs []error
	for i, payload := range payloads {
		if _, err := o.queueCli.EnqueueExecutionWithPriority(payload, queueName); err != nil {
			// This branch will never run: record that, or the parent waits forever.
			err = fmt.Errorf("parallel/orchestrator: enqueue branch %d: %w", i, err)
			errs = append(errs, err)
			if updErr := o.repo.UpdateParallelBranchStatus(ctx, parallelID, i, StatusFailed, errorOutput(err)); updErr != nil {
				errs = append(errs, updErr)
			}
		}
	}
	if len(errs) > 0 {
		errs = append(errs, o.resumeIfReady(ctx, parallelID))
	}
	return errors.Join(errs...)
}

// SignalBranchComplete records the outcome of a branch and resumes the parent
// if nothing is left to wait for. Only a branch's first outcome counts, so it
// can be called again for the same branch.
func (o *ParallelOrchestrator) SignalBranchComplete(
	ctx context.Context,
	meta *ParallelBranchMeta,
	branchOutput interface{},
	branchErr error,
) error {
	status := StatusSucceeded
	if branchErr != nil {
		status = StatusFailed
		branchOutput = errorOutput(branchErr)
	}

	if err := o.repo.UpdateParallelBranchStatus(ctx, meta.ParallelID, meta.BranchIndex, status, branchOutput); err != nil {
		return fmt.Errorf("parallel/orchestrator: update branch status: %w", err)
	}

	if branchErr != nil && meta.FailurePolicy == FailurePolicyFailFast {
		if err := o.rdb.Set(ctx, fmt.Sprintf(failFastRedisKey, meta.ParallelID), "1", batch.BarrierTTL).Err(); err != nil {
			// Siblings then run to completion, which is wasteful but not wrong.
			log.Printf("warn: parallel/orchestrator: set fail-fast flag: %v", err)
		}
	}

	return o.resumeIfReady(ctx, meta.ParallelID)
}

// SignalBranchAborted records that a branch was skipped because a FAIL_FAST
// sibling had already failed.
func (o *ParallelOrchestrator) SignalBranchAborted(ctx context.Context, meta *ParallelBranchMeta) error {
	if err := o.repo.UpdateParallelBranchStatus(ctx, meta.ParallelID, meta.BranchIndex, StatusAborted, nil); err != nil {
		return fmt.Errorf("parallel/orchestrator: update branch status: %w", err)
	}
	return o.resumeIfReady(ctx, meta.ParallelID)
}

// SignalResumedExecution signals branch completion for an execution that was
// paused and has now been resumed. It does nothing if the execution is not a
// parallel branch or has not reached a final state.
func (o *ParallelOrchestrator) SignalResumedExecution(ctx context.Context, exec *execution.Execution, execErr error) error {
	if exec == nil {
		return nil
	}
	match := branchExecName.FindStringSubmatch(exec.Name)
	if match == nil || (execErr == nil && exec.Status != StatusSucceeded) {
		return nil
	}

	records, err := o.repo.GetParallelExecutions(ctx, match[1])
	if err != nil {
		return fmt.Errorf("parallel/orchestrator: get branch records: %w", err)
	}
	for _, rec := range records {
		if rec.BranchExecID == exec.Name && rec.BranchSMID == exec.StateMachineID {
			return o.SignalBranchComplete(ctx, &ParallelBranchMeta{
				ParallelID:      rec.ParallelID,
				BranchIndex:     rec.BranchIndex,
				ParentExecID:    rec.ParentExecID,
				ParentSMID:      rec.ParentSMID,
				ParentStateName: rec.ParentStateName,
				FailurePolicy:   rec.FailurePolicy,
			}, exec.Output, execErr)
		}
	}
	return nil
}

// IsFailFast reports whether a parallel execution has already failed under the
// FAIL_FAST policy. Workers check this before starting a branch.
func (o *ParallelOrchestrator) IsFailFast(ctx context.Context, parallelID string) bool {
	val, err := o.rdb.Get(ctx, fmt.Sprintf(failFastRedisKey, parallelID)).Result()
	return err == nil && val == "1"
}

// resumeIfReady resumes the parent if its branches have finished, or one has
// failed under FAIL_FAST, and nobody has resumed it yet.
func (o *ParallelOrchestrator) resumeIfReady(ctx context.Context, parallelID string) error {
	records, err := o.repo.GetParallelExecutions(ctx, parallelID)
	if err != nil {
		return fmt.Errorf("parallel/orchestrator: get branch records: %w", err)
	}
	if len(records) == 0 {
		return fmt.Errorf("parallel/orchestrator: no branch records for %s", parallelID)
	}
	results, ready := collectResults(records)
	if !ready {
		return nil
	}

	correlation, err := o.repo.GetMessageCorrelation(ctx, CorrelationID(parallelID))
	if err != nil {
		return fmt.Errorf("parallel/orchestrator: get parent correlation: %w", err)
	}
	if correlation.Status != StatusWaiting {
		return nil // already resumed
	}

	claimKey := fmt.Sprintf(resumeClaimRedisKey, parallelID)
	claimed, err := o.rdb.SetNX(ctx, claimKey, "1", batch.BarrierTTL).Result()
	if err != nil {
		return fmt.Errorf("parallel/orchestrator: claim resume: %w", err)
	}
	if !claimed {
		return nil // another worker is resuming the parent
	}

	parent, sm, err := o.loadParent(ctx, records[0])
	if err == nil {
		err = o.repo.UpdateCorrelationStatus(ctx, CorrelationID(parallelID), CorrelationReceived)
	}
	if err != nil {
		// Nothing has run yet: give up the claim so that a retry can resume.
		o.rdb.Del(context.WithoutCancel(ctx), claimKey)
		return fmt.Errorf("parallel/orchestrator: prepare parent for resume: %w", err)
	}

	log.Printf("parallel/orchestrator: branches of %s finished, resuming parent %s", parallelID, parent.ID)
	if _, err := sm.ResumeExecution(context.WithValue(ctx, types.ParallelResultsKey, results), parent); err != nil {
		// The branch did its job. The parent's failure is recorded on the parent
		// and must not make the queue retry the branch.
		log.Printf("parallel/orchestrator: parent %s failed after resume: %v", parent.ID, err)
	}
	return nil
}

func (o *ParallelOrchestrator) loadParent(ctx context.Context, rec *repository.ParallelExecutionRecord) (*execution.Execution, batch.StateMachine, error) {
	record, err := o.repo.GetExecution(ctx, rec.ParentExecID)
	if err != nil {
		return nil, nil, fmt.Errorf("get parent execution: %w", err)
	}

	sm, err := o.smFactory(ctx, rec.ParentSMID, o.repo)
	if err != nil {
		return nil, nil, fmt.Errorf("load parent state machine: %w", err)
	}
	// The rest of the parent may contain Message or further Parallel states.
	if sm.GetQueueClient() == nil {
		sm.SetQueueClient(o.queueCli)
	}
	if p, ok := sm.(interface {
		SetParallelOrchestrator(*ParallelOrchestrator)
	}); ok {
		p.SetParallelOrchestrator(o)
	}

	// The parent saved the Parallel state's input as its output when it paused.
	input := unwrapValue(record.Output)
	exec := &execution.Execution{
		ID:                    record.ExecutionID,
		StateMachineID:        record.StateMachineID,
		Name:                  record.Name,
		Status:                record.Status,
		CurrentState:          record.CurrentState,
		Input:                 input,
		Output:                input,
		Metadata:              record.Metadata,
		HistorySequenceNumber: record.HistorySequenceNumber,
	}
	if record.StartTime != nil {
		exec.StartTime = *record.StartTime
	}
	return exec, sm, nil
}

// collectResults builds the Parallel state's results from its branch records.
// ready is false while the parent still has something to wait for.
func collectResults(records []*repository.ParallelExecutionRecord) (results *types.ParallelResults, ready bool) {
	sort.Slice(records, func(i, j int) bool {
		return records[i].BranchIndex < records[j].BranchIndex
	})

	results = &types.ParallelResults{
		ParallelID: records[0].ParallelID,
		StateName:  records[0].ParentStateName,
		Outputs:    make([]interface{}, len(records)),
	}
	running := false
	for i, rec := range records {
		results.Outputs[i] = rec.BranchOutput
		switch rec.Status {
		case StatusRunning:
			running = true
		case StatusFailed:
			if results.Error == "" {
				results.Error = fmt.Sprintf("branch %d failed: %s", rec.BranchIndex, errorText(rec.BranchOutput))
			}
		}
	}

	failedFast := results.Error != "" && records[0].FailurePolicy == FailurePolicyFailFast
	return results, !running || failedFast
}

func errorOutput(err error) map[string]interface{} {
	return map[string]interface{}{"error": err.Error()}
}

func errorText(output interface{}) string {
	if m, ok := output.(map[string]interface{}); ok {
		if text, ok := m["error"].(string); ok {
			return text
		}
	}
	return "unknown error"
}

// unwrapValue undoes the {"$": value} wrapping the GORM repository applies to
// values that are not JSON objects.
func unwrapValue(value interface{}) interface{} {
	if m, ok := value.(map[string]interface{}); ok && len(m) == 1 {
		if inner, wrapped := m["$"]; wrapped {
			return inner
		}
	}
	return value
}
