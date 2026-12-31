package parallel_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/hibiken/asynq"
	_ "github.com/lib/pq"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hussainpithawala/state-machine-amz-go/pkg/batch"
	"github.com/hussainpithawala/state-machine-amz-go/pkg/execution"
	"github.com/hussainpithawala/state-machine-amz-go/pkg/handler"
	"github.com/hussainpithawala/state-machine-amz-go/pkg/parallel"
	"github.com/hussainpithawala/state-machine-amz-go/pkg/queue"
	"github.com/hussainpithawala/state-machine-amz-go/pkg/repository"
	"github.com/hussainpithawala/state-machine-amz-go/pkg/statemachine"
	"github.com/hussainpithawala/state-machine-amz-go/pkg/statemachine/persistent"
	"github.com/hussainpithawala/state-machine-amz-go/pkg/types"
)

const parentSM = "parent"

// twoBranches runs tasks a and b in parallel, then task after.
const twoBranches = `{"StartAt":"P","States":{
	"P":{"Type":"Parallel","ResultPath":"$.results","Next":"After"%s,"Branches":[
		{"StartAt":"A","States":{"A":{"Type":"Task","Resource":"a","End":true}}},
		{"StartAt":"B","States":{"B":{"Type":"Task","Resource":"b","End":true}}}]},
	"After":{"Type":"Task","Resource":"after","End":true}}}`

var (
	waitForAll = fmt.Sprintf(twoBranches, "")
	failFast   = fmt.Sprintf(twoBranches, `,"FailurePolicy":"FAIL_FAST"`)
)

// ─── Scenarios ──────────────────────────────────────────────────────────────

func TestBranchesRunOnceAndResultsReachParent(t *testing.T) {
	forEachBackend(t, func(t *testing.T, m *repository.Manager) {
		e := newEnv(t, m, waitForAll)
		parent := e.start(map[string]interface{}{"order": "o-1"})
		require.Equal(t, persistent.PAUSED, parent.Status)
		require.Len(t, e.pending(), 2, "branches belong on the parent's queue, where a worker listens")

		// Finish in reverse order: results must still be in branch order.
		require.NoError(t, e.deliver(1))
		assert.Equal(t, persistent.PAUSED, e.status(parent.ID))
		require.NoError(t, e.deliver(0))

		assert.Equal(t, "SUCCEEDED", e.status(parent.ID))
		assert.Equal(t, map[string]int{"a": 1, "b": 1, "after": 1}, e.calls())
		original := map[string]interface{}{"order": "o-1"}
		assert.Equal(t, original, e.input("a"), "tasks must not see orchestration metadata")
		assert.Equal(t, original, e.input("b"))
		assert.Equal(t, map[string]interface{}{
			"order":   "o-1",
			"results": []interface{}{map[string]interface{}{"from": "a"}, map[string]interface{}{"from": "b"}},
		}, e.input("after"))
		assert.Empty(t, e.pending(), "resuming must not queue the branches again")
	})
}

func TestRetriedFailureDoesNotCountAsAnotherBranch(t *testing.T) {
	forEachBackend(t, func(t *testing.T, m *repository.Manager) {
		e := newEnv(t, m, waitForAll)
		e.fail("a", "boom")
		parent := e.start(nil)

		require.Error(t, e.deliver(0))
		require.Error(t, e.deliver(0), "the queue retries failed tasks")
		require.Equal(t, persistent.PAUSED, e.status(parent.ID), "branch 1 has not run yet")

		require.NoError(t, e.deliver(1))
		assert.Equal(t, "FAILED", e.status(parent.ID))
		assert.Contains(t, e.record(parent.ID).Error, "branch 0 failed")
		assert.Contains(t, e.record(parent.ID).Error, "boom")
		assert.Equal(t, map[string]int{"a": 1, "b": 1}, e.calls())
	})
}

// A worker can die after running a branch but before signaling. The redelivered
// task must report the original outcome, not "execution already exists".
func TestRedeliveryAfterLostSignalReportsOriginalOutcome(t *testing.T) {
	forEachBackend(t, func(t *testing.T, m *repository.Manager) {
		e := newEnv(t, m, waitForAll)
		parent := e.start(nil)

		payload := e.payload(0)
		sm, err := persistent.NewFromDefnId(e.ctx, payload.StateMachineID, m)
		require.NoError(t, err)
		_, err = sm.Execute(e.workerCtx(), nil, statemachine.WithExecutionName(payload.ExecutionName))
		require.NoError(t, err)

		_ = e.deliver(0)
		require.NoError(t, e.deliver(1))
		assert.Equal(t, "SUCCEEDED", e.status(parent.ID))
		assert.Equal(t, map[string]int{"a": 1, "b": 1, "after": 1}, e.calls())
	})
}

func TestFailFastResumesImmediatelyAndSkipsOtherBranches(t *testing.T) {
	forEachBackend(t, func(t *testing.T, m *repository.Manager) {
		e := newEnv(t, m, failFast)
		e.fail("a", "boom")
		parent := e.start(nil)

		require.Error(t, e.deliver(0))
		assert.Equal(t, "FAILED", e.status(parent.ID))

		require.NoError(t, e.deliver(1))
		assert.Equal(t, map[string]int{"a": 1}, e.calls())
		assert.Equal(t, "FAILED", e.status(parent.ID))
	})
}

func TestNonObjectInputAndOutputs(t *testing.T) {
	forEachBackend(t, func(t *testing.T, m *repository.Manager) {
		e := newEnv(t, m, strings.Replace(waitForAll, `"ResultPath":"$.results",`, "", 1))
		e.returns("a", "text")
		e.returns("b", []interface{}{1.0, 2.0})
		parent := e.start([]interface{}{"x", "y"})

		require.NoError(t, e.deliver(0))
		require.NoError(t, e.deliver(1))
		require.Equal(t, "SUCCEEDED", e.status(parent.ID))
		assert.Equal(t, []interface{}{"x", "y"}, e.input("a"))

		records, err := m.GetParallelExecutions(e.ctx, strings.TrimSuffix(e.lastBranchName, "-branch-1"))
		require.NoError(t, err)
		require.Len(t, records, 2)
		assert.Equal(t, "text", records[0].BranchOutput)
		assert.Equal(t, []interface{}{1.0, 2.0}, records[1].BranchOutput)
	})
}

// Branch 0 contains a Parallel state itself, so it pauses before it finishes.
func TestNestedParallel(t *testing.T) {
	const nested = `{"StartAt":"P","States":{"P":{"Type":"Parallel","Next":"After","ResultPath":"$.results","Branches":[
		{"StartAt":"Inner","States":{"Inner":{"Type":"Parallel","End":true,"ResultPath":"$.inner","Branches":[
			{"StartAt":"A","States":{"A":{"Type":"Task","Resource":"a","End":true}}}]}}},
		{"StartAt":"B","States":{"B":{"Type":"Task","Resource":"b","End":true}}}]},
		"After":{"Type":"Task","Resource":"after","End":true}}}`
	forEachBackend(t, func(t *testing.T, m *repository.Manager) {
		e := newEnv(t, m, nested)
		parent := e.start(map[string]interface{}{"k": "v"})
		e.runWorker()

		e.waitFor(parent.ID, "SUCCEEDED")
		assert.Equal(t, map[string]int{"a": 1, "b": 1, "after": 1}, e.calls())
		results := e.input("after").(map[string]interface{})["results"].([]interface{})
		assert.Equal(t, []interface{}{map[string]interface{}{"from": "a"}}, results[0].(map[string]interface{})["inner"])
	})
}

// Results are for one visit to the state: looping back must run it again.
func TestLoopingBackRunsBranchesAgain(t *testing.T) {
	const loop = `{"StartAt":"P","States":{
		"P":{"Type":"Parallel","ResultPath":"$.results","Next":"Count","Branches":[
			{"StartAt":"A","States":{"A":{"Type":"Task","Resource":"a","End":true}}}]},
		"Count":{"Type":"Task","Resource":"count","Next":"Again"},
		"Again":{"Type":"Choice","Choices":[{"Variable":"$.n","NumericLessThan":2,"Next":"P"}],"Default":"Done"},
		"Done":{"Type":"Succeed"}}}`
	forEachBackend(t, func(t *testing.T, m *repository.Manager) {
		e := newEnv(t, m, loop)
		n := 0.0
		e.handle("count", func(interface{}) (interface{}, error) {
			n++
			return map[string]interface{}{"n": n}, nil
		})
		parent := e.start(map[string]interface{}{})
		require.NoError(t, e.deliver(0))
		require.Equal(t, persistent.PAUSED, e.status(parent.ID))
		require.NoError(t, e.deliver(0))
		assert.Equal(t, "SUCCEEDED", e.status(parent.ID))
		assert.Equal(t, map[string]int{"a": 2, "count": 2}, e.calls())
	})
}

func TestConcurrentCompletionResumesParentOnce(t *testing.T) {
	branches := make([]string, 12)
	for i := range branches {
		branches[i] = `{"StartAt":"A","States":{"A":{"Type":"Task","Resource":"a","End":true}}}`
	}
	def := `{"StartAt":"P","States":{"P":{"Type":"Parallel","ResultPath":"$.results","Next":"After","Branches":[` +
		strings.Join(branches, ",") + `]},"After":{"Type":"Task","Resource":"after","End":true}}}`
	forEachBackend(t, func(t *testing.T, m *repository.Manager) {
		e := newEnv(t, m, def)
		// Start through the queue too, as a leader process would.
		_, err := e.queue.EnqueueExecution(&queue.ExecutionTaskPayload{
			StateMachineID: parentSM, ExecutionName: "queued-parent", Input: map[string]interface{}{},
		})
		require.NoError(t, err)
		e.runWorker()

		var id string
		require.Eventually(t, func() bool {
			rec, err := m.GetExecutionByName(e.ctx, parentSM, "queued-parent")
			if err != nil {
				return false
			}
			id = rec.ExecutionID
			return true
		}, 10*time.Second, 10*time.Millisecond)
		e.waitFor(id, "SUCCEEDED")
		assert.Equal(t, map[string]int{"a": 12, "after": 1}, e.calls())
	})
}

func TestBranchesAreQueuedOnlyAfterParentIsPaused(t *testing.T) {
	repo := newMemoryRepo()
	e := newEnv(t, repository.NewManagerWithRepository(repo), waitForAll)
	paused := false
	repo.onSave = func(rec *repository.ExecutionRecord) {
		if rec.Status == persistent.PAUSED {
			paused = true
			assert.Len(t, repo.correlations, 1)
			assert.Empty(t, e.pending())
		}
	}
	e.start(nil)
	assert.True(t, paused)
	assert.Len(t, e.pending(), 2)
}

func TestParentFailsWhenBranchesCannotBeQueued(t *testing.T) {
	forEachBackend(t, func(t *testing.T, m *repository.Manager) {
		e := newEnv(t, m, waitForAll)
		e.queueServer.Close()
		parent, err := e.sm.Execute(e.workerCtx(), map[string]interface{}{})
		require.Error(t, err)
		assert.Equal(t, "FAILED", e.status(parent.ID))
		assert.Empty(t, e.calls())
	})
}

func TestBranchWithoutOrchestratorIsAnError(t *testing.T) {
	e := newEnv(t, repository.NewManagerWithRepository(newMemoryRepo()), waitForAll)
	e.start(nil)
	h := handler.NewExecutionHandlerWithContext(e.manager, e.queue, e, nil)
	assert.ErrorContains(t, h.HandleExecution(e.ctx, e.payload(0)), "no parallel orchestrator")
}

func TestWorkerExtract(t *testing.T) {
	for _, input := range []interface{}{nil, "x", map[string]interface{}{"k": "v"}, map[string]interface{}{parallel.ParallelBranchInputKey: "bad"}} {
		_, ok := parallel.WorkerExtractMeta(input)
		assert.False(t, ok)
		assert.Equal(t, input, parallel.WorkerExtractInput(input))
	}
}

// ─── Environment ────────────────────────────────────────────────────────────

type taskFunc func(input interface{}) (interface{}, error)

type env struct {
	t              *testing.T
	ctx            context.Context
	manager        *repository.Manager
	sm             *persistent.StateMachine
	handler        *handler.ExecutionHandler
	queue          *queue.Client
	queueServer    *miniredis.Miniredis
	redisOpt       *asynq.RedisClientOpt
	inspector      *asynq.Inspector
	lastBranchName string

	mu     sync.Mutex
	tasks  map[string]taskFunc
	counts map[string]int
	inputs map[string]interface{}
}

func newEnv(t *testing.T, m *repository.Manager, definition string) *env {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)

	state, queueServer := miniredis.RunT(t), miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: state.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	cfg := queue.DefaultConfig()
	cfg.RedisClientOpt = &asynq.RedisClientOpt{Addr: queueServer.Addr()}
	client, err := queue.NewClient(cfg)
	require.NoError(t, err)
	inspector := asynq.NewInspector(cfg.RedisClientOpt)
	t.Cleanup(func() { _ = client.Close(); _ = inspector.Close() })

	e := &env{
		t: t, ctx: ctx, manager: m, queue: client, queueServer: queueServer,
		redisOpt: cfg.RedisClientOpt, inspector: inspector,
		tasks: map[string]taskFunc{}, counts: map[string]int{}, inputs: map[string]interface{}{},
	}
	for _, name := range []string{"a", "b"} {
		e.returns(name, map[string]interface{}{"from": name})
	}
	e.handle("after", func(input interface{}) (interface{}, error) { return input, nil })

	require.NoError(t, m.SaveStateMachine(ctx, &repository.StateMachineRecord{
		ID: parentSM, Name: parentSM, Definition: definition, Version: "1.0",
	}))
	e.sm, err = persistent.NewFromDefnId(ctx, parentSM, m)
	require.NoError(t, err)
	e.sm.SetQueueClient(client)

	// The factory sets up state machines the way examples/parallel_persistent does.
	orch, err := parallel.NewOrchestrator(ctx, rdb, m, client, func(ctx context.Context, id string, m *repository.Manager) (batch.StateMachine, error) {
		sm, err := persistent.NewFromDefnId(ctx, id, m)
		if err != nil {
			return nil, err
		}
		sm.SetQueueClient(client)
		return sm, sm.SetRedisClient(ctx, rdb)
	})
	require.NoError(t, err)
	e.sm.SetParallelOrchestrator(orch)
	e.handler = handler.NewExecutionHandlerWithContext(m, client, e, nil)
	e.handler.SetParallelOrchestrator(orch)
	return e
}

// GetTaskHandler implements types.ExecutionContext.
func (e *env) GetTaskHandler(name string) (func(context.Context, interface{}) (interface{}, error), bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	f, ok := e.tasks[name]
	return func(_ context.Context, input interface{}) (interface{}, error) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.counts[name]++
		e.inputs[name] = input
		return f(input)
	}, ok
}

func (e *env) handle(name string, f taskFunc) { e.tasks[name] = f }
func (e *env) returns(name string, value interface{}) {
	e.handle(name, func(interface{}) (interface{}, error) { return value, nil })
}
func (e *env) fail(name, message string) {
	e.handle(name, func(interface{}) (interface{}, error) { return nil, errors.New(message) })
}

func (e *env) calls() map[string]int {
	e.mu.Lock()
	defer e.mu.Unlock()
	calls := map[string]int{}
	for k, v := range e.counts {
		calls[k] = v
	}
	return calls
}

func (e *env) input(name string) interface{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.inputs[name]
}

func (e *env) workerCtx() context.Context {
	return context.WithValue(e.ctx, types.ExecutionContextKey, e)
}

func (e *env) start(input interface{}) *execution.Execution {
	e.t.Helper()
	exec, err := e.sm.Execute(e.workerCtx(), input)
	require.NoError(e.t, err)
	return exec
}

// pending returns the queued branch tasks, in branch order.
func (e *env) pending() []*queue.ExecutionTaskPayload {
	tasks, err := e.inspector.ListPendingTasks(parentSM)
	if errors.Is(err, asynq.ErrQueueNotFound) {
		return nil
	}
	require.NoError(e.t, err)
	payloads := make([]*queue.ExecutionTaskPayload, len(tasks))
	for i, task := range tasks {
		payloads[i] = &queue.ExecutionTaskPayload{}
		require.NoError(e.t, json.Unmarshal(task.Payload, payloads[i]))
	}
	sort.Slice(payloads, func(i, j int) bool { return payloads[i].ExecutionName < payloads[j].ExecutionName })
	return payloads
}

func (e *env) payload(branch int) *queue.ExecutionTaskPayload {
	e.t.Helper()
	for _, p := range e.pending() {
		if strings.HasSuffix(p.ExecutionName, fmt.Sprintf("-branch-%d", branch)) {
			return p
		}
	}
	require.Failf(e.t, "branch is not queued", "branch %d", branch)
	return nil
}

// deliver hands a branch task to the handler. Like the queue, it removes the
// task only if it was processed successfully.
func (e *env) deliver(branch int) error {
	e.t.Helper()
	p := e.payload(branch)
	e.lastBranchName = p.ExecutionName
	err := e.handler.HandleExecution(e.ctx, p)
	if err == nil {
		require.NoError(e.t, e.inspector.DeleteTask(parentSM, p.ExecutionName))
	}
	return err
}

// runWorker processes the parent's queue only, with a real worker.
func (e *env) runWorker() {
	e.t.Helper()
	server := asynq.NewServer(e.redisOpt, asynq.Config{
		Concurrency: 12, Queues: map[string]int{parentSM: 1}, LogLevel: asynq.FatalLevel,
		TaskCheckInterval: 50 * time.Millisecond,
	})
	require.NoError(e.t, server.Start(asynq.HandlerFunc(func(ctx context.Context, task *asynq.Task) error {
		payload := &queue.ExecutionTaskPayload{}
		if err := json.Unmarshal(task.Payload(), payload); err != nil {
			return err
		}
		err := e.handler.HandleExecution(ctx, payload)
		if err != nil {
			e.t.Logf("task %s: %v", payload.ExecutionName, err)
		}
		return err
	})))
	e.t.Cleanup(server.Shutdown)
}

func (e *env) record(id string) *repository.ExecutionRecord {
	e.t.Helper()
	rec, err := e.manager.GetExecution(e.ctx, id)
	require.NoError(e.t, err)
	return rec
}

func (e *env) status(id string) string { return e.record(id).Status }

func (e *env) waitFor(id, status string) {
	e.t.Helper()
	require.Eventually(e.t, func() bool {
		rec, err := e.manager.GetExecution(e.ctx, id)
		return err == nil && rec.Status == status
	}, 15*time.Second, 20*time.Millisecond)
}

// ─── Backends ───────────────────────────────────────────────────────────────

// forEachBackend runs a scenario in memory and, when a test database is
// configured, against both PostgreSQL repositories.
func forEachBackend(t *testing.T, scenario func(*testing.T, *repository.Manager)) {
	t.Run("memory", func(t *testing.T) {
		scenario(t, repository.NewManagerWithRepository(newMemoryRepo()))
	})
	for strategy, variable := range map[string]string{
		"postgres":      "POSTGRES_TEST_URL",
		"gorm-postgres": "POSTGRES_TEST_URL_GORM",
	} {
		t.Run(strategy, func(t *testing.T) {
			url := os.Getenv(variable)
			if url == "" {
				t.Skipf("%s is not set", variable)
			}
			scenario(t, newPostgresManager(t, strategy, url))
		})
	}
}

// newPostgresManager creates a repository in a schema of its own.
func newPostgresManager(t *testing.T, strategy, url string) *repository.Manager {
	t.Helper()
	admin, err := sql.Open("postgres", url)
	require.NoError(t, err)
	schema := fmt.Sprintf("parallel_test_%d", time.Now().UnixNano())
	_, err = admin.Exec("CREATE SCHEMA " + schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := admin.Exec("DROP SCHEMA " + schema + " CASCADE")
		assert.NoError(t, err)
		_ = admin.Close()
	})

	separator := "?"
	if strings.Contains(url, "?") {
		separator = "&"
	}
	m, err := repository.NewPersistenceManager(&repository.Config{
		Strategy:      strategy,
		ConnectionURL: url + separator + "search_path=" + schema,
		Options:       map[string]interface{}{"max_open_conns": 10, "search_path": ""},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = m.Close() })
	require.NoError(t, m.Initialize(context.Background()))
	return m
}

// memoryRepo implements the repository methods the parallel path uses. Values
// are copied through JSON, as a database would.
type memoryRepo struct {
	repository.Repository
	repository.MessageRepository

	mu           sync.Mutex
	definitions  map[string]*repository.StateMachineRecord
	executions   map[string]*repository.ExecutionRecord
	correlations map[string]*repository.MessageCorrelationRecord
	branches     map[string]*repository.ParallelExecutionRecord
	onSave       func(*repository.ExecutionRecord)
}

func newMemoryRepo() *memoryRepo {
	return &memoryRepo{
		definitions:  map[string]*repository.StateMachineRecord{},
		executions:   map[string]*repository.ExecutionRecord{},
		correlations: map[string]*repository.MessageCorrelationRecord{},
		branches:     map[string]*repository.ParallelExecutionRecord{},
	}
}

func viaJSON(value interface{}) interface{} {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	var out interface{}
	if err := json.Unmarshal(data, &out); err != nil {
		panic(err)
	}
	return out
}

func (r *memoryRepo) SaveStateMachine(_ context.Context, sm *repository.StateMachineRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.definitions[sm.ID] = sm
	return nil
}

func (r *memoryRepo) GetStateMachine(_ context.Context, id string) (*repository.StateMachineRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if sm, ok := r.definitions[id]; ok {
		return sm, nil
	}
	return nil, fmt.Errorf("state machine %s not found", id)
}

func (r *memoryRepo) SaveExecution(_ context.Context, exec *repository.ExecutionRecord) error {
	if r.onSave != nil {
		r.onSave(exec)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	record := *exec
	record.Input, record.Output = viaJSON(exec.Input), viaJSON(exec.Output)
	r.executions[exec.ExecutionID] = &record
	return nil
}

func (r *memoryRepo) GetExecution(_ context.Context, id string) (*repository.ExecutionRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if exec, ok := r.executions[id]; ok {
		return exec, nil
	}
	return nil, fmt.Errorf("execution %s not found", id)
}

func (r *memoryRepo) GetExecutionByName(_ context.Context, smID, name string) (*repository.ExecutionRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, exec := range r.executions {
		if exec.StateMachineID == smID && exec.Name == name {
			return exec, nil
		}
	}
	return nil, fmt.Errorf("execution %s not found", name)
}

func (r *memoryRepo) SaveStateHistory(context.Context, *repository.StateHistoryRecord) error {
	return nil
}

func (r *memoryRepo) SaveMessageCorrelation(_ context.Context, c *repository.MessageCorrelationRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.correlations[c.ID] = c
	return nil
}

func (r *memoryRepo) GetMessageCorrelation(_ context.Context, id string) (*repository.MessageCorrelationRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.correlations[id]; ok {
		record := *c
		return &record, nil
	}
	return nil, fmt.Errorf("correlation %s not found", id)
}

func (r *memoryRepo) UpdateCorrelationStatus(_ context.Context, id, status string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.correlations[id]; ok {
		c.Status = status
		return nil
	}
	return fmt.Errorf("correlation %s not found", id)
}

func (r *memoryRepo) SaveParallelExecution(_ context.Context, p *repository.ParallelExecutionRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.branches[p.ID] = p
	return nil
}

func (r *memoryRepo) GetParallelExecutions(_ context.Context, parallelID string) ([]*repository.ParallelExecutionRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var records []*repository.ParallelExecutionRecord
	for _, p := range r.branches {
		if p.ParallelID == parallelID {
			record := *p
			records = append(records, &record)
		}
	}
	sort.Slice(records, func(i, j int) bool { return records[i].BranchIndex < records[j].BranchIndex })
	return records, nil
}

func (r *memoryRepo) UpdateParallelBranchStatus(_ context.Context, parallelID string, index int, status string, output interface{}) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range r.branches {
		if p.ParallelID == parallelID && p.BranchIndex == index {
			if p.Status == parallel.StatusRunning {
				p.Status, p.BranchOutput = status, viaJSON(output)
			}
			return nil
		}
	}
	return fmt.Errorf("branch %d of %s not found", index, parallelID)
}
