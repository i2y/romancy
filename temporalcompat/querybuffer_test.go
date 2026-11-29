package temporalcompat_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	commandpb "go.temporal.io/api/command/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	querypb "go.temporal.io/api/query/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/i2y/romancy/temporalcompat"
)

// The tests in this file follow a query that waits in its run's registry,
// as on a Temporal server (queryworkflow.Invoke, handleBufferedQueries):
// the hand worker sees the query in the workflow task's Queries and
// answers it in QueryResults. The queries are sent as by a client that
// does not retry.

type queryOutcome struct {
	resp *workflowservice.QueryWorkflowResponse
	err  error
	took time.Duration
}

// queryOnce sends QueryWorkflow of queryType for the current run of wfID.
func queryOnce(e *env, wfID, queryType string, timeout time.Duration) queryOutcome {
	ctx, cancel := rpcCtx(timeout)
	defer cancel()
	start := time.Now()
	resp, err := e.client.WorkflowService().QueryWorkflow(ctx, &workflowservice.QueryWorkflowRequest{
		Namespace: temporalcompat.Namespace,
		Execution: &commonpb.WorkflowExecution{WorkflowId: wfID},
		Query:     &querypb.WorkflowQuery{QueryType: queryType},
	})
	return queryOutcome{resp: resp, err: asServiceError(err), took: time.Since(start)}
}

// queryAsync is queryOnce on its own goroutine.
func queryAsync(e *env, wfID, queryType string, timeout time.Duration) <-chan queryOutcome {
	ch := make(chan queryOutcome, 1)
	go func() { ch <- queryOnce(e, wfID, queryType, timeout) }()
	return ch
}

// waitBuffered waits until the query registry of runID holds n queries.
func waitBuffered(t *testing.T, e *env, runID string, n int) {
	t.Helper()
	waitForCondition(t, fmt.Sprintf("%d buffered queries", n), 10*time.Second, func() (bool, error) {
		return temporalcompat.BufferedQueries(e.frontend, runID) == n, nil
	})
}

// completeAnswering completes a workflow task with answers to the queries
// it carries.
func (h *handWorker) completeAnswering(wt *workflowservice.PollWorkflowTaskQueueResponse, answers map[string]*querypb.WorkflowQueryResult, commands ...*commandpb.Command) error {
	_, err := h.ws.RespondWorkflowTaskCompleted(h.ctx, &workflowservice.RespondWorkflowTaskCompletedRequest{
		Namespace: temporalcompat.Namespace, TaskToken: wt.GetTaskToken(), Identity: handIdentity,
		Commands: commands, QueryResults: answers,
	})
	return err
}

func answerOf(data string) *querypb.WorkflowQueryResult {
	return &querypb.WorkflowQueryResult{
		ResultType: enumspb.QUERY_RESULT_TYPE_ANSWERED,
		Answer:     &commonpb.Payloads{Payloads: []*commonpb.Payload{{Data: []byte(data)}}},
	}
}

// carriedQuery is the ID of the one query a workflow task carries.
func carriedQuery(t *testing.T, wt *workflowservice.PollWorkflowTaskQueueResponse, queryType string) string {
	t.Helper()
	qs := wt.GetQueries()
	if len(qs) != 1 {
		t.Fatalf("the workflow task carries %d queries, want 1: %v", len(qs), qs)
	}
	for id, q := range qs {
		if q.GetQueryType() != queryType {
			t.Fatalf("the workflow task carries query %q, want %q", q.GetQueryType(), queryType)
		}
		return id
	}
	return ""
}

func requireAnswer(t *testing.T, what string, o queryOutcome, want string) {
	t.Helper()
	if o.err != nil {
		t.Fatalf("%s: %v", what, o.err)
	}
	ps := o.resp.GetQueryResult().GetPayloads()
	if len(ps) != 1 || string(ps[0].GetData()) != want {
		t.Fatalf("%s: answer %v, want %q", what, ps, want)
	}
}

// refusedCommand is a command the server refuses (failWorkflowTask), with
// refusedMessage.
func refusedCommand() *commandpb.Command {
	return &commandpb.Command{
		CommandType: enumspb.COMMAND_TYPE_SCHEDULE_ACTIVITY_TASK,
		Attributes: &commandpb.Command_ScheduleActivityTaskCommandAttributes{ScheduleActivityTaskCommandAttributes: &commandpb.ScheduleActivityTaskCommandAttributes{
			ActivityId: "a1", TaskQueue: &taskqueuepb.TaskQueue{Name: idleTaskQueue},
			StartToCloseTimeout: durationpb.New(time.Hour),
		}},
	}
}

const refusedMessage = "BadScheduleActivityAttributes: ActivityType is not set on ScheduleActivityTaskCommand. ActivityID=a1"

// TestQueryRidesPendingWorkflowTask: as on a Temporal server, a query made
// while a workflow task is due waits for it: the task carries the query in
// Queries, and the worker's answer in the completion's QueryResults is the
// query's.
func TestQueryRidesPendingWorkflowTask(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "query-rides"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "query-workflow")
	if err := h.complete(h.poll(1), startTimerCommand("t")); err != nil {
		t.Fatalf("complete the first task: %v", err)
	}
	if err := h.signal(wfID, "go"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	ch := queryAsync(e, wfID, "state", 15*time.Second)
	waitBuffered(t, e, run.GetRunID(), 1)
	wt := h.poll(1)
	id := carriedQuery(t, wt, "state")
	if err := h.completeAnswering(wt, map[string]*querypb.WorkflowQueryResult{id: answerOf("after the signal")}); err != nil {
		t.Fatalf("complete with the answer: %v", err)
	}
	requireAnswer(t, "the query", receiveWithTimeout(t, ch, "the query's outcome"), "after the signal")
	if n := temporalcompat.BufferedQueries(e.frontend, run.GetRunID()); n != 0 {
		t.Fatalf("the registry holds %d queries after the answer, want none", n)
	}
}

// TestQueryBufferHoldsOne: as on a Temporal server
// (history.MaxBufferedQueryCount, 1), a query to a run whose registry
// holds one already fails at once with ErrConsistentQueryBufferExceeded,
// which the frontend does not try again (it is the namespace's
// ResourceExhausted). The first query still rides the task.
func TestQueryBufferHoldsOne(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "query-buffer-full"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "query-workflow")
	first := queryAsync(e, wfID, "first", 15*time.Second)
	waitBuffered(t, e, run.GetRunID(), 1)

	second := queryOnce(e, wfID, "second", 5*time.Second)
	const want = "consistent query buffer is full, this may be caused by too many queries and workflow not able to process query fast enough"
	var busy *serviceerror.ResourceExhausted
	if !errors.As(second.err, &busy) || busy.Message != want ||
		busy.Cause != enumspb.RESOURCE_EXHAUSTED_CAUSE_BUSY_WORKFLOW || busy.Scope != enumspb.RESOURCE_EXHAUSTED_SCOPE_NAMESPACE {
		t.Fatalf("second query: %v (%T), want the server's ResourceExhausted %q, BUSY_WORKFLOW, NAMESPACE", second.err, second.err, want)
	}
	if second.took > 2*time.Second {
		t.Fatalf("the second query failed after %s, want at once", second.took)
	}

	wt := h.poll(1)
	id := carriedQuery(t, wt, "first")
	if err := h.completeAnswering(wt, map[string]*querypb.WorkflowQueryResult{id: answerOf("first answer")}, startTimerCommand("t")); err != nil {
		t.Fatalf("complete with the answer: %v", err)
	}
	requireAnswer(t, "the first query", receiveWithTimeout(t, first, "the first query's outcome"), "first answer")
}

// TestQueryClearedByRefusedCompletion: as on a Temporal server, a
// completion the server refuses (failWorkflowTask) clears the run's
// registry, and its answers are not taken: the query fails with
// ErrBufferedQueryCleared, which the frontend's history client tries once
// more, 40-50ms later. The query tried again rides the next attempt; when
// that one is refused too, the client hears the server's Unavailable. Once
// the task is on its third attempt, a query fails at once.
func TestQueryClearedByRefusedCompletion(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "query-cleared"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "query-workflow")
	ch := queryAsync(e, wfID, "state", 20*time.Second)
	waitBuffered(t, e, run.GetRunID(), 1)
	wt := h.poll(1)
	refusedID := carriedQuery(t, wt, "state")
	err := h.completeAnswering(wt, map[string]*querypb.WorkflowQueryResult{refusedID: answerOf("refused")}, refusedCommand())
	requireInvalidArgumentMessage(t, "the refused completion", err, refusedMessage)
	waitBuffered(t, e, run.GetRunID(), 1)
	wt = h.poll(2)
	if id := carriedQuery(t, wt, "state"); id == refusedID {
		t.Fatalf("attempt 2 carries the query the refusal cleared (%s), want the one tried again", id)
	} else if err := h.completeAnswering(wt, map[string]*querypb.WorkflowQueryResult{id: answerOf("attempt 2")}, startTimerCommand("t")); err != nil {
		t.Fatalf("complete attempt 2 with the answer: %v", err)
	}
	requireAnswer(t, "the cleared query", receiveWithTimeout(t, ch, "the cleared query's outcome"), "attempt 2")

	if err := h.signal(wfID, "go"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	ch = queryAsync(e, wfID, "state", 20*time.Second)
	for attempt := int32(1); attempt <= 2; attempt++ {
		waitBuffered(t, e, run.GetRunID(), 1)
		wt = h.poll(attempt)
		carriedQuery(t, wt, "state")
		requireInvalidArgumentMessage(t, fmt.Sprintf("refused attempt %d", attempt), h.completeAnswering(wt, nil, refusedCommand()), refusedMessage)
	}
	o := receiveWithTimeout(t, ch, "the twice cleared query's outcome")
	var cleared *serviceerror.Unavailable
	if !errors.As(o.err, &cleared) || cleared.Message != "buffered query cleared, please retry" {
		t.Fatalf("twice cleared query: %v (%T), want the server's Unavailable %q", o.err, o.err, "buffered query cleared, please retry")
	}

	// The server dropped the refused attempt 2, which stays started; the
	// worker fails it, and attempt 3 is scheduled.
	h.fail(wt)
	const failing = "Unable to query workflow due to Workflow Task in failed state."
	var last error
	waitForCondition(t, "a query that fails at once", 10*time.Second, func() (bool, error) {
		last = queryOnce(e, wfID, "state", time.Second).err
		var notReady *serviceerror.WorkflowNotReady
		if errors.As(last, &notReady) && notReady.Message == failing {
			return true, nil
		}
		return false, fmt.Errorf("query: %v (%T)", last, last)
	})
	if n := temporalcompat.BufferedQueries(e.frontend, run.GetRunID()); n != 0 {
		t.Fatalf("the registry holds %d queries, want none (last: %v)", n, last)
	}
}

// TestQueryKeptAcrossFailedTask: as on a Temporal server, a workflow task
// the worker fails (RespondWorkflowTaskFailed) leaves the registry as it
// is: the next attempt carries the same query.
func TestQueryKeptAcrossFailedTask(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "query-kept"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "query-workflow")
	ch := queryAsync(e, wfID, "state", 15*time.Second)
	waitBuffered(t, e, run.GetRunID(), 1)
	wt := h.poll(1)
	id := carriedQuery(t, wt, "state")
	h.fail(wt)
	wt = h.poll(2)
	if got := carriedQuery(t, wt, "state"); got != id {
		t.Fatalf("attempt 2 carries query %s, want the one attempt 1 carried (%s)", got, id)
	}
	if err := h.completeAnswering(wt, map[string]*querypb.WorkflowQueryResult{id: answerOf("attempt 2")}, startTimerCommand("t")); err != nil {
		t.Fatalf("complete attempt 2 with the answer: %v", err)
	}
	requireAnswer(t, "the query", receiveWithTimeout(t, ch, "the query's outcome"), "attempt 2")
}

// TestQueryUnblockedByCompletion: as on a Temporal server
// (handleBufferedQueries), a completion that leaves no workflow task due
// unblocks the queries it did not answer, and they go to a worker as query
// tasks: one made after the worker started the task, and one the task
// carried whose answer is not a valid one (an answer with no payloads).
func TestQueryUnblockedByCompletion(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "query-unblocked"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "query-workflow")
	answerQueryTask := func(want, answer string) {
		t.Helper()
		qt := h.pollQueue(idleTaskQueue, enumspb.TASK_QUEUE_KIND_NORMAL, 1)
		if qt.GetQuery().GetQueryType() != want {
			t.Fatalf("polled %v, want a query task of %q", qt, want)
		}
		if _, err := h.ws.RespondQueryTaskCompleted(h.ctx, &workflowservice.RespondQueryTaskCompletedRequest{
			Namespace: temporalcompat.Namespace, TaskToken: qt.GetTaskToken(), CompletedType: enumspb.QUERY_RESULT_TYPE_ANSWERED,
			QueryResult: &commonpb.Payloads{Payloads: []*commonpb.Payload{{Data: []byte(answer)}}},
		}); err != nil {
			t.Fatalf("answer the query task: %v", err)
		}
	}

	wt := h.poll(1)
	ch := queryAsync(e, wfID, "after-start", 15*time.Second)
	waitBuffered(t, e, run.GetRunID(), 1)
	if err := h.complete(wt, startTimerCommand("t")); err != nil {
		t.Fatalf("complete the first task: %v", err)
	}
	answerQueryTask("after-start", "from the query task")
	requireAnswer(t, "the query made after the start", receiveWithTimeout(t, ch, "the query's outcome"), "from the query task")

	if err := h.signal(wfID, "go"); err != nil {
		t.Fatalf("signal: %v", err)
	}
	ch = queryAsync(e, wfID, "carried", 15*time.Second)
	waitBuffered(t, e, run.GetRunID(), 1)
	wt = h.poll(1)
	id := carriedQuery(t, wt, "carried")
	invalid := &querypb.WorkflowQueryResult{ResultType: enumspb.QUERY_RESULT_TYPE_ANSWERED}
	if err := h.completeAnswering(wt, map[string]*querypb.WorkflowQueryResult{id: invalid}); err != nil {
		t.Fatalf("complete with an invalid answer: %v", err)
	}
	answerQueryTask("carried", "answered again")
	requireAnswer(t, "the query answered invalidly", receiveWithTimeout(t, ch, "the query's outcome"), "answered again")
}

// TestQueryAnswerOverSizeLimit: as on a Temporal server
// (handleBufferedQueries), an answer over the blob size limit fails its
// query with ErrBlobSizeExceedsLimit.
func TestQueryAnswerOverSizeLimit(t *testing.T) {
	t.Parallel()
	e := newLimitEnv(t, func(worker.Registry) {})
	h := newHandWorker(t, e)
	const wfID = "query-answer-over-limit"
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID, TaskQueue: idleTaskQueue}, "query-workflow")
	ch := queryAsync(e, wfID, "state", 15*time.Second)
	waitBuffered(t, e, run.GetRunID(), 1)
	wt := h.poll(1)
	id := carriedQuery(t, wt, "state")
	big := &querypb.WorkflowQueryResult{ResultType: enumspb.QUERY_RESULT_TYPE_ANSWERED, Answer: oversizedPayloads(t)}
	if err := h.completeAnswering(wt, map[string]*querypb.WorkflowQueryResult{id: big}, startTimerCommand("t")); err != nil {
		t.Fatalf("complete with the oversized answer: %v", err)
	}
	o := receiveWithTimeout(t, ch, "the query's outcome")
	requireInvalidArgumentMessage(t, "the query answered over the limit", o.err, "Blob data size exceeds limit.")
}

// TestQueryRejectConditionsOnARunningWorkflow: as on a Temporal server, a
// reject condition applies only to a run that is not running.
func TestQueryRejectConditionsOnARunningWorkflow(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(reg worker.Registry) { registerWorkflow(reg, "counter", counterWF) })
	startWorkflow(t, e, client.StartWorkflowOptions{ID: "running-reject"}, "counter", false)
	for _, cond := range []enumspb.QueryRejectCondition{enumspb.QUERY_REJECT_CONDITION_NOT_OPEN, enumspb.QUERY_REJECT_CONDITION_NOT_COMPLETED_CLEANLY} {
		ctx, cancel := rpcCtx(10 * time.Second)
		res, err := e.client.QueryWorkflowWithOptions(ctx, &client.QueryWorkflowWithOptionsRequest{
			WorkflowID: "running-reject", QueryType: "sum", QueryRejectCondition: cond,
		})
		cancel()
		if err != nil {
			t.Fatalf("query with %s: %v", cond, err)
		}
		if res.QueryRejected != nil {
			t.Fatalf("%s on a running workflow was rejected: %+v", cond, res.QueryRejected)
		}
		var sum int
		if err := res.QueryResult.Get(&sum); err != nil || sum != 0 {
			t.Fatalf("query with %s: sum %d, %v; want 0", cond, sum, err)
		}
	}
}
