package romancy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/i2y/romancy/internal/storage"
)

type testAddRequest struct {
	N int `json:"n"`
}

type requestInvalidFunc func()

type requestCallResult[T any] struct {
	value T
	err   error
}

func requestReplyChannelForTest(instanceID, requestID string) string {
	return "romancy.reply:" + instanceID + ":" + requestID
}

func requestReplyStatesForTest(t *testing.T, app *App, channel string) []string {
	t.Helper()
	messages, err := app.Storage().ChannelMessagesAfter(context.Background(), channel, 0)
	require.NoError(t, err)
	states := make([]string, 0, len(messages))
	for _, message := range messages {
		var reply struct {
			State string `json:"state"`
		}
		require.NoError(t, json.Unmarshal(message.Data, &reply))
		states = append(states, reply.State)
	}
	return states
}

func TestRequestAnswersInOrder(t *testing.T) {
	app, cleanup := startChildrenTestApp(t)
	defer cleanup()
	ctx := context.Background()

	wf := DefineWorkflow("requests_counter_loop", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		total := 0
		for {
			req, err := ReceiveRequest[testAddRequest](ctx, "add")
			if err != nil {
				return "", err
			}
			total += req.Data.N
			if err := req.Respond(ctx, total); err != nil {
				return "", err
			}
		}
	})
	RegisterWorkflow(app, wf)
	id, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	requireStatus(t, app, id, storage.StatusWaitingForMessage)

	want := 0
	for _, n := range []int{2, 3, 5} {
		want += n
		answer, err := Request[testAddRequest, int](ctx, app, id, "add", testAddRequest{N: n})
		require.NoError(t, err)
		require.Equal(t, want, answer)
	}
}

func TestRequestReject(t *testing.T) {
	app, cleanup := startChildrenTestApp(t)
	defer cleanup()
	ctx := context.Background()

	wf := DefineWorkflow("requests_reject", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		req, err := ReceiveRequest[testAddRequest](ctx, "add")
		if err != nil {
			return "", err
		}
		if err := req.Reject(ctx, "not today"); err != nil {
			return "", err
		}
		return "rejected", nil
	})
	RegisterWorkflow(app, wf)
	id, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	requireStatus(t, app, id, storage.StatusWaitingForMessage)

	const requestID = "reject-request-id"
	_, err = Request[testAddRequest, int](ctx, app, id, "add", testAddRequest{N: 1}, WithRequestID(requestID))
	require.ErrorIs(t, err, ErrRequestRejected)
	var rejected *RequestRejectedError
	require.ErrorAs(t, err, &rejected)
	require.Equal(t, id, rejected.InstanceID)
	require.Equal(t, "add", rejected.Name)
	require.Equal(t, requestID, rejected.RequestID)
	require.Equal(t, "not today", rejected.Reason)
}

func TestRequestWithSameIDReturnsFirstAnswer(t *testing.T) {
	app, cleanup := startChildrenTestApp(t)
	defer cleanup()
	ctx := context.Background()

	var deliveries atomic.Int32
	countDelivery := DefineActivity("requests_count_delivery_reuse", func(ctx context.Context, _ struct{}) (int, error) {
		return int(deliveries.Add(1)), nil
	}, WithTransactional[struct{}, int](false))
	wf := DefineWorkflow("requests_id_reuse_loop", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		for {
			req, err := ReceiveRequest[testAddRequest](ctx, "add")
			if err != nil {
				return "", err
			}
			delivery, err := countDelivery.Execute(ctx, struct{}{})
			if err != nil {
				return "", err
			}
			if err := req.Respond(ctx, delivery); err != nil {
				return "", err
			}
		}
	})
	RegisterWorkflow(app, wf)
	id, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	requireStatus(t, app, id, storage.StatusWaitingForMessage)

	const requestID = "reused-request-id"
	first, err := Request[testAddRequest, int](ctx, app, id, "add", testAddRequest{N: 1}, WithRequestID(requestID))
	require.NoError(t, err)
	require.Equal(t, 1, first)
	second, err := Request[testAddRequest, int](ctx, app, id, "add", testAddRequest{N: 100}, WithRequestID(requestID))
	require.NoError(t, err)
	require.Equal(t, first, second)

	time.Sleep(150 * time.Millisecond)
	require.Equal(t, int32(1), deliveries.Load(), "the workflow received the reused request ID again")
	messages, err := app.Storage().ChannelMessagesAfter(ctx, "romancy.request.add:"+id, 0)
	require.NoError(t, err)
	require.Len(t, messages, 1, "the answered request was sent again")
}

func TestRequestRetryWithSameIDIsNotDeliveredAgain(t *testing.T) {
	app, cleanup := startChildrenTestApp(t)
	defer cleanup()
	ctx := context.Background()

	var deliveries atomic.Int32
	countDelivery := DefineActivity("requests_count_delivery_retry", func(ctx context.Context, _ struct{}) (int, error) {
		return int(deliveries.Add(1)), nil
	}, WithTransactional[struct{}, int](false))
	wf := DefineWorkflow("requests_retry_held_answer", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		if err := Subscribe(ctx, "requests.answer.gate", ModeDirect); err != nil {
			return "", err
		}
		for {
			req, err := ReceiveRequest[testAddRequest](ctx, "add")
			if err != nil {
				return "", err
			}
			if _, err := countDelivery.Execute(ctx, struct{}{}); err != nil {
				return "", err
			}
			if _, err := Receive[string](ctx, "requests.answer.gate"); err != nil {
				return "", err
			}
			if err := req.Respond(ctx, "answered"); err != nil {
				return "", err
			}
		}
	})
	RegisterWorkflow(app, wf)
	id, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	requireStatus(t, app, id, storage.StatusWaitingForMessage)

	const requestID = "retried-request-id"
	requestCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	firstCh := make(chan requestCallResult[string], 1)
	go func() {
		answer, err := Request[testAddRequest, string](requestCtx, app, id, "add", testAddRequest{N: 1}, WithRequestID(requestID))
		firstCh <- requestCallResult[string]{value: answer, err: err}
	}()
	require.Eventually(t, func() bool {
		return deliveries.Load() == 1
	}, 2*time.Second, 10*time.Millisecond, "the first request was not received")

	secondCh := make(chan requestCallResult[string], 1)
	go func() {
		answer, err := Request[testAddRequest, string](requestCtx, app, id, "add", testAddRequest{N: 1}, WithRequestID(requestID))
		secondCh <- requestCallResult[string]{value: answer, err: err}
	}()

	require.NoError(t, SendToWorkflow(ctx, app, id, "requests.answer.gate", "go"))
	for _, ch := range []chan requestCallResult[string]{firstCh, secondCh} {
		select {
		case result := <-ch:
			require.NoError(t, result.err)
			require.Equal(t, "answered", result.value)
		case <-time.After(2 * time.Second):
			t.Fatal("a request call did not return")
		}
	}

	time.Sleep(150 * time.Millisecond)
	require.Equal(t, int32(1), deliveries.Load(), "the retry was delivered to the workflow again")
}

func TestRequestDecodeFailureIsRejectedAndLoopContinues(t *testing.T) {
	app, cleanup := startChildrenTestApp(t)
	defer cleanup()
	ctx := context.Background()

	wf := DefineWorkflow("requests_decode_failure_loop", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		total := 0
		for {
			req, err := ReceiveRequest[testAddRequest](ctx, "add")
			if err != nil {
				return "", err
			}
			total += req.Data.N
			if err := req.Respond(ctx, total); err != nil {
				return "", err
			}
		}
	})
	RegisterWorkflow(app, wf)
	id, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	requireStatus(t, app, id, storage.StatusWaitingForMessage)

	_, err = Request[string, int](ctx, app, id, "add", "not an add request")
	require.ErrorIs(t, err, ErrRequestRejected)
	var rejected *RequestRejectedError
	require.ErrorAs(t, err, &rejected)
	require.Contains(t, rejected.Reason, "cannot unmarshal")

	answer, err := Request[testAddRequest, int](ctx, app, id, "add", testAddRequest{N: 7})
	require.NoError(t, err)
	require.Equal(t, 7, answer)
}

func TestRequestUnansweredAndTerminalInstanceErrors(t *testing.T) {
	app, cleanup := startChildrenTestApp(t)
	defer cleanup()
	ctx := context.Background()

	wf := DefineWorkflow("requests_unanswered_complete", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		if _, err := ReceiveRequest[testAddRequest](ctx, "add"); err != nil {
			return "", err
		}
		return "completed without answering", nil
	})
	RegisterWorkflow(app, wf)
	id, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	requireStatus(t, app, id, storage.StatusWaitingForMessage)

	requestCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, err = Request[testAddRequest, int](requestCtx, app, id, "add", testAddRequest{N: 1})
	require.ErrorIs(t, err, ErrRequestUnanswered)
	require.Contains(t, err.Error(), "completed")

	_, err = Request[testAddRequest, int](ctx, app, id, "add", testAddRequest{N: 1})
	require.ErrorIs(t, err, ErrWorkflowAlreadyCompleted)

	_, err = Request[testAddRequest, int](ctx, app, "missing.requests", "add", testAddRequest{N: 1})
	var notFound *WorkflowNotFoundError
	require.ErrorAs(t, err, &notFound)
	require.Equal(t, "missing.requests", notFound.InstanceID)
}

func TestRequestContextDeadline(t *testing.T) {
	app, cleanup := startChildrenTestApp(t)
	defer cleanup()
	ctx := context.Background()

	wf := DefineWorkflow("requests_never_answer", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		if _, err := ReceiveRequest[testAddRequest](ctx, "add"); err != nil {
			return "", err
		}
		if err := Subscribe(ctx, "requests.never", ModeDirect); err != nil {
			return "", err
		}
		_, err := Receive[string](ctx, "requests.never")
		return "done", err
	})
	RegisterWorkflow(app, wf)
	id, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	requireStatus(t, app, id, storage.StatusWaitingForMessage)

	requestCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	_, err = Request[testAddRequest, int](requestCtx, app, id, "add", testAddRequest{N: 1})
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestRespondTwice(t *testing.T) {
	app, cleanup := startChildrenTestApp(t)
	defer cleanup()
	ctx := context.Background()

	wf := DefineWorkflow("requests_respond_twice", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		req, err := ReceiveRequest[testAddRequest](ctx, "add")
		if err != nil {
			return "", err
		}
		if err := req.Respond(ctx, 1); err != nil {
			return "", err
		}
		if err := req.Respond(ctx, 2); !errors.Is(err, ErrInvalidArgument) {
			return "", fmt.Errorf("the second Respond: %w", err)
		}
		return "second-invalid", nil
	})
	RegisterWorkflow(app, wf)
	id, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	requireStatus(t, app, id, storage.StatusWaitingForMessage)

	answer, err := Request[testAddRequest, int](ctx, app, id, "add", testAddRequest{N: 1})
	require.NoError(t, err)
	require.Equal(t, 1, answer)
	requireStatus(t, app, id, storage.StatusCompleted)
	result, err := GetWorkflowResult[string](ctx, app, id)
	require.NoError(t, err)
	require.Equal(t, "second-invalid", result.Output)
}

func TestRequestAnswerArrivesPromptly(t *testing.T) {
	app, cleanup := startChildrenTestApp(t,
		WithWorkflowResumptionInterval(time.Hour),
		WithRecurCheckInterval(time.Hour),
		WithStaleLockInterval(time.Hour),
		WithTimerCheckInterval(time.Hour),
		WithEventTimeoutInterval(time.Hour),
		WithMessageCheckInterval(time.Hour),
	)
	defer cleanup()
	ctx := context.Background()

	wf := DefineWorkflow("requests_prompt_answer", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		req, err := ReceiveRequest[testAddRequest](ctx, "add")
		if err != nil {
			return "", err
		}
		if err := req.Respond(ctx, "prompt"); err != nil {
			return "", err
		}
		return "done", nil
	})
	RegisterWorkflow(app, wf)
	id, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	requireStatus(t, app, id, storage.StatusWaitingForMessage)

	started := time.Now()
	answer, err := Request[testAddRequest, string](ctx, app, id, "add", testAddRequest{N: 1})
	require.NoError(t, err)
	require.Equal(t, "prompt", answer)
	require.Less(t, time.Since(started), 2*time.Second, "the answer waited for a periodic sweep")
}

func TestRequestReplayPublishesAnswerOnce(t *testing.T) {
	app, cleanup := startChildrenTestApp(t)
	defer cleanup()
	ctx := context.Background()

	wf := DefineWorkflow("requests_replay_answer_once", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		req, err := ReceiveRequest[testAddRequest](ctx, "add")
		if err != nil {
			return "", err
		}
		if err := req.Respond(ctx, "answered"); err != nil {
			return "", err
		}
		if err := Subscribe(ctx, "requests.replay.gate", ModeDirect); err != nil {
			return "", err
		}
		_, err = Receive[string](ctx, "requests.replay.gate")
		return "done", err
	})
	RegisterWorkflow(app, wf)
	id, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	requireStatus(t, app, id, storage.StatusWaitingForMessage)

	const requestID = "replay-request-id"
	answer, err := Request[testAddRequest, string](ctx, app, id, "add", testAddRequest{N: 1}, WithRequestID(requestID))
	require.NoError(t, err)
	require.Equal(t, "answered", answer)

	replyChannel := requestReplyChannelForTest(id, requestID)
	require.Equal(t, []string{"accepted", "done"}, requestReplyStatesForTest(t, app, replyChannel))

	require.NoError(t, SendToWorkflow(ctx, app, id, "requests.replay.gate", "go"))
	requireStatus(t, app, id, storage.StatusCompleted)
	require.Equal(t, []string{"accepted", "done"}, requestReplyStatesForTest(t, app, replyChannel), "the replay published again")
}

func TestRequestInvalidArguments(t *testing.T) {
	app, cleanup := startChildrenTestApp(t)
	defer cleanup()
	ctx := context.Background()

	wf := DefineWorkflow("requests_invalid_args_wait", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		_, err := ReceiveRequest[testAddRequest](ctx, "add")
		return "done", err
	})
	RegisterWorkflow(app, wf)
	id, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	requireStatus(t, app, id, storage.StatusWaitingForMessage)

	_, err = Request[testAddRequest, int](ctx, app, "", "add", testAddRequest{N: 1})
	require.ErrorIs(t, err, ErrInvalidArgument)
	_, err = Request[testAddRequest, int](ctx, app, id, "", testAddRequest{N: 1})
	require.ErrorIs(t, err, ErrInvalidArgument)
	_, err = Request[testAddRequest, int](ctx, app, id, "add", testAddRequest{N: 1}, WithRequestID(""))
	require.ErrorIs(t, err, ErrInvalidArgument)
	_, err = Request[testAddRequest, int](ctx, app, id, "add", testAddRequest{N: 1}, WithRequestID(strings.Repeat("x", 201)))
	require.ErrorIs(t, err, ErrInvalidArgument)
	_, err = Request[requestInvalidFunc, int](ctx, app, id, "add", requestInvalidFunc(nil))
	require.ErrorIs(t, err, ErrInvalidArgument)
}

func TestRequestAppNotRunning(t *testing.T) {
	app, cleanup := createTestApp(t)
	defer cleanup()
	ctx := context.Background()

	_, err := Request[testAddRequest, int](ctx, app, "missing", "add", testAddRequest{N: 1})
	require.ErrorIs(t, err, ErrAppNotRunning)

	require.NoError(t, app.Start(ctx))
	require.NoError(t, app.Shutdown(ctx))
	_, err = Request[testAddRequest, int](ctx, app, "missing", "add", testAddRequest{N: 1})
	require.ErrorIs(t, err, ErrAppNotRunning)
}

func TestRequestReturnsWhenAppShutsDown(t *testing.T) {
	app, cleanup := startChildrenTestApp(t, WithShutdownTimeout(2*time.Second))
	defer cleanup()
	ctx := context.Background()

	wf := DefineWorkflow("requests_shutdown_wait", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		if _, err := ReceiveRequest[testAddRequest](ctx, "add"); err != nil {
			return "", err
		}
		if err := Subscribe(ctx, "requests.shutdown.never", ModeDirect); err != nil {
			return "", err
		}
		_, err := Receive[string](ctx, "requests.shutdown.never")
		return "done", err
	})
	RegisterWorkflow(app, wf)
	id, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	requireStatus(t, app, id, storage.StatusWaitingForMessage)

	const requestID = "shutdown-request-id"
	requestErr := make(chan error, 1)
	go func() {
		_, err := Request[testAddRequest, int](context.Background(), app, id, "add", testAddRequest{N: 1}, WithRequestID(requestID))
		requestErr <- err
	}()
	replyChannel := requestReplyChannelForTest(id, requestID)
	require.Eventually(t, func() bool {
		messages, err := app.Storage().ChannelMessagesAfter(ctx, replyChannel, 0)
		return err == nil && len(messages) > 0
	}, 2*time.Second, 10*time.Millisecond, "the request was not accepted")

	shutdownErr := make(chan error, 1)
	go func() {
		shutdownErr <- app.Shutdown(context.Background())
	}()
	select {
	case err := <-requestErr:
		require.ErrorIs(t, err, ErrAppNotRunning)
	case <-time.After(time.Second):
		t.Fatal("Request did not return when shutdown began")
	}
	select {
	case err := <-shutdownErr:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("Shutdown did not wait for Request to return")
	}
}
