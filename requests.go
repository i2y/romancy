package romancy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/i2y/romancy/internal/storage"
)

// Requests are point-to-point messages with a durable answer. They use
// framework channels: the request travels on the instance's direct channel of
// "durax.request.{name}", and the states of its answer are appended to
// "durax.reply:{instanceID}:{requestID}". The protocol is the same in edda
// and shikibu (SEMANTICS §3f), so a caller of any runtime reaches a workflow
// of any runtime. Channel names starting with "durax." or "romancy." are
// reserved for the frameworks.

const (
	requestChannelPrefix = "durax.request."
	replyChannelPrefix   = "durax.reply:"
)

// ErrRequestRejected matches the error Request returns for a request the workflow rejected.
var ErrRequestRejected = errors.New("request rejected")

// ErrRequestUnanswered matches the error Request returns when the instance ends without answering.
var ErrRequestUnanswered = errors.New("request unanswered")

// RequestRejectedError is the error Request returns for a rejected request
// (errors.Is(err, ErrRequestRejected)).
type RequestRejectedError struct {
	InstanceID string
	Name       string
	RequestID  string
	Reason     string
}

func (e *RequestRejectedError) Error() string {
	return fmt.Sprintf("request %q to instance %s under %q rejected: %s", e.RequestID, e.InstanceID, e.Name, e.Reason)
}

// Unwrap exposes ErrRequestRejected.
func (e *RequestRejectedError) Unwrap() error { return ErrRequestRejected }

// requestUnansweredError is the error of a request whose instance ended first.
type requestUnansweredError struct {
	InstanceID string
	Name       string
	RequestID  string
	Status     storage.WorkflowStatus
}

func (e *requestUnansweredError) Error() string {
	return fmt.Sprintf("request %q to instance %s under %q unanswered: instance ended with status %s",
		e.RequestID, e.InstanceID, e.Name, e.Status)
}

func (e *requestUnansweredError) Unwrap() error { return ErrRequestUnanswered }

// RequestOption configures a Request call.
type RequestOption func(*requestOptions)

type requestOptions struct {
	requestID    string
	hasRequestID bool
}

// WithRequestID gives a Request call its ID. Reusing the ID of an answered
// request returns the recorded answer instead of delivering the request again.
func WithRequestID(id string) RequestOption {
	return func(o *requestOptions) {
		o.requestID = id
		o.hasRequestID = true
	}
}

// IncomingRequest is a request ReceiveRequest returned.
type IncomingRequest[T any] struct {
	ID   string
	Data T

	replyChannel string
}

// requestWireMessage is a request as it travels on the request channel.
type requestWireMessage struct {
	ID   string          `json:"id"`
	Data json.RawMessage `json:"data"`
}

// requestReplyWire is one state message on a reply channel.
type requestReplyWire struct {
	State  string          `json:"state"`
	Data   json.RawMessage `json:"data,omitempty"`
	Reason string          `json:"reason,omitempty"`
}

type requestAcceptedWire struct {
	State string `json:"state"`
}

type requestDoneWire struct {
	State string          `json:"state"`
	Data  json.RawMessage `json:"data"`
}

type requestRejectedWire struct {
	State  string `json:"state"`
	Reason string `json:"reason"`
}

func requestChannelName(name string) string {
	return requestChannelPrefix + name
}

func requestReplyChannel(instanceID, requestID string) string {
	return replyChannelPrefix + instanceID + ":" + requestID
}

// Request sends req to instance instanceID under name and waits for the answer: the value the
// workflow passes to Respond, or a *RequestRejectedError if it rejects the request. It returns when
// ctx is done. A request carries an ID (a new UUID, or WithRequestID): a request whose ID the
// instance has already received is not delivered again, and Request with the ID of an answered
// request returns that answer, for as long as the channel messages are kept
// (WithChannelMessageRetention, 24 hours by default).
func Request[Req, Resp any](ctx context.Context, app *App, instanceID, name string, req Req, opts ...RequestOption) (Resp, error) {
	var zero Resp
	if app == nil {
		return zero, ErrAppNotRunning
	}
	if _, ok := app.beginEventWork(); !ok {
		return zero, ErrAppNotRunning
	}
	defer app.eventWG.Done()

	options := &requestOptions{}
	for _, opt := range opts {
		opt(options)
	}
	requestID := options.requestID
	if !options.hasRequestID {
		requestID = uuid.NewString()
	}
	if instanceID == "" {
		return zero, fmt.Errorf("%w: empty instance ID", ErrInvalidArgument)
	}
	if name == "" {
		return zero, fmt.Errorf("%w: empty request name", ErrInvalidArgument)
	}
	if requestID == "" {
		return zero, fmt.Errorf("%w: empty request ID", ErrInvalidArgument)
	}
	if len(requestID) > 200 {
		return zero, fmt.Errorf("%w: request ID is %d bytes, more than 200", ErrInvalidArgument, len(requestID))
	}
	data, err := json.Marshal(req)
	if err != nil {
		return zero, fmt.Errorf("%w: failed to serialize request: %w", ErrInvalidArgument, err)
	}

	return requestOnChannel[Resp](ctx, app, instanceID, name, requestChannelName(name), data, requestID)
}

// requestOnChannel is the caller side of Request with the request channel
// chosen by the caller: channel is the logical channel whose direct channel
// of instanceID carries the request. The reply channel, the answer states
// and the wait are the same as Request's.
func requestOnChannel[Resp any](
	ctx context.Context,
	app *App,
	instanceID, name, channel string,
	data json.RawMessage,
	requestID string,
) (Resp, error) {
	var zero Resp
	replyChannel := requestReplyChannel(instanceID, requestID)
	waiter := app.registerRequestWaiter(replyChannel)
	defer app.unregisterRequestWaiter(replyChannel, waiter)

	messages, err := readRequestReplies(ctx, app.storage, replyChannel)
	if err != nil {
		return zero, err
	}
	accepted, final := scanRequestReplies(messages)
	if final != nil {
		return decodeRequestAnswer[Resp](instanceID, name, requestID, final)
	}
	if !accepted {
		wire := requestWireMessage{ID: requestID, Data: data}
		if err := sendExternal(ctx, app, instanceID, channel, wire, true); err != nil {
			return zero, err
		}
	}
	return waitForRequestAnswer[Resp](ctx, app, instanceID, name, requestID, replyChannel, waiter.ch)
}

// ReceiveRequest waits for the next request sent to this instance under name, like Receive (it
// takes the same options, for example WithReceiveTimeout). It must be called from workflow code.
func ReceiveRequest[T any](ctx *WorkflowContext, name string, opts ...ReceiveOption) (*IncomingRequest[T], error) {
	if ctx.InActivity() {
		return nil, fmt.Errorf("%w: ReceiveRequest must be called from workflow code", ErrInvalidArgument)
	}
	channelName := requestChannelName(name)
	if err := Subscribe(ctx, channelName, ModeDirect); err != nil {
		return nil, err
	}
	for {
		message, err := Receive[json.RawMessage](ctx, channelName, opts...)
		if err != nil {
			return nil, err
		}
		var wire requestWireMessage
		if err := json.Unmarshal(message.Data, &wire); err != nil || wire.ID == "" || wire.Data == nil {
			slog.Warn("skipping malformed request message",
				"instance_id", ctx.InstanceID(), "channel", channelName, "message_id", message.ID)
			continue
		}

		replyChannel := requestReplyChannel(ctx.InstanceID(), wire.ID)
		accepted, err := acceptRequest(ctx, replyChannel)
		if err != nil {
			return nil, err
		}
		if !accepted {
			continue
		}
		var data T
		if err := json.Unmarshal(wire.Data, &data); err != nil {
			reason := fmt.Sprintf("failed to decode request data: %v", err)
			if rejectErr := rejectRequest(ctx, replyChannel, wire.ID, reason); rejectErr != nil {
				return nil, rejectErr
			}
			continue
		}
		return &IncomingRequest[T]{ID: wire.ID, Data: data, replyChannel: replyChannel}, nil
	}
}

// Respond answers the request with value. Reject answers it with an error. A request is answered
// once: a second Respond or Reject returns an error wrapping ErrInvalidArgument.
func (r *IncomingRequest[T]) Respond(ctx *WorkflowContext, value any) error {
	return respondRequest(ctx, r.replyChannel, r.ID, value)
}

// Reject answers the request with an error. A request is answered once: a second Respond or Reject
// returns an error wrapping ErrInvalidArgument.
func (r *IncomingRequest[T]) Reject(ctx *WorkflowContext, reason string) error {
	return rejectRequest(ctx, r.replyChannel, r.ID, reason)
}

// acceptRequest publishes the accepted state of a request, unless the reply
// channel already has a message: the request was then received before (a
// retry of its delivery or of the caller), and the duplicate is skipped.
func acceptRequest(ctx *WorkflowContext, replyChannel string) (bool, error) {
	return runEffect(ctx, "romancy.accept_request", func(tx *WorkflowContext) (bool, error) {
		s := tx.Storage()
		if s == nil {
			return false, fmt.Errorf("storage not available")
		}
		messages, err := s.ChannelMessagesAfter(tx.Context(), replyChannel, 0)
		if err != nil {
			return false, err
		}
		if len(messages) > 0 {
			return false, nil
		}
		if err := publishRequestReply(tx, replyChannel, requestAcceptedWire{State: "accepted"}, false); err != nil {
			return false, err
		}
		return true, nil
	})
}

// respondRequest publishes the done state of a request once, and wakes the
// caller of this process after the commit.
func respondRequest(ctx *WorkflowContext, replyChannel, requestID string, value any) error {
	return runEffectErr(ctx, "romancy.respond", func(tx *WorkflowContext) error {
		answered, err := requestAnswered(tx, replyChannel)
		if err != nil {
			return err
		}
		if answered {
			return fmt.Errorf("%w: request %q is already answered", ErrInvalidArgument, requestID)
		}
		data, err := json.Marshal(value)
		if err != nil {
			return fmt.Errorf("%w: failed to serialize response: %w", ErrInvalidArgument, err)
		}
		return publishRequestReply(tx, replyChannel, requestDoneWire{State: "done", Data: data}, true)
	})
}

// rejectRequest publishes the rejected state of a request once, and wakes the
// caller of this process after the commit.
func rejectRequest(ctx *WorkflowContext, replyChannel, requestID, reason string) error {
	return runEffectErr(ctx, "romancy.reject", func(tx *WorkflowContext) error {
		answered, err := requestAnswered(tx, replyChannel)
		if err != nil {
			return err
		}
		if answered {
			return fmt.Errorf("%w: request %q is already answered", ErrInvalidArgument, requestID)
		}
		return publishRequestReply(tx, replyChannel, requestRejectedWire{State: "rejected", Reason: reason}, true)
	})
}

// requestAnswered reports whether the reply channel already has a final
// answer. The accepted state is not an answer.
func requestAnswered(ctx *WorkflowContext, replyChannel string) (bool, error) {
	s := ctx.Storage()
	if s == nil {
		return false, fmt.Errorf("storage not available")
	}
	messages, err := s.ChannelMessagesAfter(ctx.Context(), replyChannel, 0)
	if err != nil {
		return false, err
	}
	_, final := scanRequestReplies(messages)
	return final != nil, nil
}

// publishRequestReply appends one state message to a reply channel. Nobody
// subscribes to that channel, so there is no subscriber wake; for a final
// answer it wakes a Request caller of this process after the commit instead.
func publishRequestReply(ctx *WorkflowContext, replyChannel string, payload any, wake bool) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("%w: failed to serialize request reply: %w", ErrInvalidArgument, err)
	}
	s := ctx.Storage()
	if s == nil {
		return fmt.Errorf("storage not available")
	}
	if _, err := s.PublishToChannel(ctx.Context(), replyChannel, data, nil); err != nil {
		return err
	}
	if !wake {
		return nil
	}
	wakeAfterCommit := func() error {
		if app := ctx.App(); app != nil {
			app.wakeRequestWaiter(replyChannel)
		}
		return nil
	}
	if s.InTransaction(ctx.Context()) {
		return s.RegisterPostCommitCallback(ctx.Context(), wakeAfterCommit)
	}
	return wakeAfterCommit()
}

// scanRequestReplies reads the states accumulated on a reply channel. It
// reports whether the request was accepted and its first final answer.
func scanRequestReplies(messages []*storage.ChannelMessage) (accepted bool, final *requestReplyWire) {
	for _, message := range messages {
		if message.IsBinary() {
			continue
		}
		var reply requestReplyWire
		if err := json.Unmarshal(message.Data, &reply); err != nil {
			continue
		}
		switch reply.State {
		case "accepted":
			accepted = true
		case "done", "rejected":
			if final == nil {
				answer := reply
				final = &answer
			}
		}
	}
	return accepted, final
}

// readRequestReplies reads a reply channel from outside workflow code.
func readRequestReplies(ctx context.Context, s storage.Storage, replyChannel string) ([]*storage.ChannelMessage, error) {
	messages, err := s.ChannelMessagesAfter(ctx, replyChannel, 0)
	if err != nil {
		return nil, fmt.Errorf("failed to read request reply channel: %w", err)
	}
	return messages, nil
}

// decodeRequestAnswer turns a final reply into Request's result.
func decodeRequestAnswer[Resp any](instanceID, name, requestID string, reply *requestReplyWire) (Resp, error) {
	var zero Resp
	switch reply.State {
	case "done":
		var out Resp
		if len(reply.Data) == 0 {
			return zero, fmt.Errorf("request %q answered without response data", requestID)
		}
		if err := json.Unmarshal(reply.Data, &out); err != nil {
			return zero, fmt.Errorf("failed to decode response of request %q: %w", requestID, err)
		}
		return out, nil
	case "rejected":
		return zero, &RequestRejectedError{InstanceID: instanceID, Name: name, RequestID: requestID, Reason: reply.Reason}
	default:
		return zero, fmt.Errorf("request %q has unknown reply state %q", requestID, reply.State)
	}
}

// Request polls for answers committed by other processes: first after
// requestPollMin, then less often, up to requestPollMax, so a request that
// waits for hours costs a few reads a second.
const (
	requestPollMin = 50 * time.Millisecond
	requestPollMax = 250 * time.Millisecond
)

// waitForRequestAnswer waits for the final state of one request. A Respond or
// Reject committed in this process wakes it through wake; otherwise it reads
// the reply channel from time to time (requestPollMin to requestPollMax), so
// answers of other workers arrive too. Each read also checks whether the
// instance ended without answering.
func waitForRequestAnswer[Resp any](
	ctx context.Context,
	app *App,
	instanceID, name, requestID, replyChannel string,
	wake chan struct{},
) (Resp, error) {
	var zero Resp
	poll := requestPollMin
	timer := time.NewTimer(poll)
	defer timer.Stop()

	for {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		messages, err := readRequestReplies(ctx, app.storage, replyChannel)
		if err != nil {
			if ctx.Err() != nil {
				return zero, ctx.Err()
			}
			return zero, err
		}
		_, final := scanRequestReplies(messages)
		if final != nil {
			return decodeRequestAnswer[Resp](instanceID, name, requestID, final)
		}

		instance, err := app.storage.GetInstance(ctx, instanceID)
		if err != nil {
			if ctx.Err() != nil {
				return zero, ctx.Err()
			}
			return zero, fmt.Errorf("failed to get workflow instance %s: %w", instanceID, err)
		}
		if instance == nil {
			return zero, &WorkflowNotFoundError{InstanceID: instanceID}
		}
		if storage.IsTerminalStatus(instance.Status) {
			// The answer and the terminal status are different commits. Read once
			// more after observing the terminal status: if the answer is still
			// absent now, the ended instance cannot publish it later.
			messages, err := readRequestReplies(ctx, app.storage, replyChannel)
			if err != nil {
				if ctx.Err() != nil {
					return zero, ctx.Err()
				}
				return zero, err
			}
			_, final := scanRequestReplies(messages)
			if final != nil {
				return decodeRequestAnswer[Resp](instanceID, name, requestID, final)
			}
			return zero, &requestUnansweredError{InstanceID: instanceID, Name: name, RequestID: requestID, Status: instance.Status}
		}
		if !appIsRunning(app) {
			return zero, ErrAppNotRunning
		}

		select {
		case <-ctx.Done():
			return zero, ctx.Err()
		case <-wake:
			// A closed waiter channel would otherwise wake every later select.
			wake = nil
		case <-timer.C:
			poll = min(2*poll, requestPollMax)
			timer.Reset(poll)
		}
	}
}

// appIsRunning reads the app's running bit under its mutex. Request polls it
// because Shutdown marks the app not running before it waits for tracked
// calls; the app context is cancelled only after that wait.
func appIsRunning(app *App) bool {
	app.mu.Lock()
	defer app.mu.Unlock()
	return app.running
}

// requestWaiter is the channel shared by the Request calls of this process
// waiting for one request (one reply channel), with the number of calls
// still using it.
type requestWaiter struct {
	ch   chan struct{}
	refs int
}

// registerRequestWaiter registers this process's wait for the answer on
// replyChannel and returns the waiter whose channel a final answer closes.
func (a *App) registerRequestWaiter(replyChannel string) *requestWaiter {
	a.requestWaitersMu.Lock()
	defer a.requestWaitersMu.Unlock()
	if a.requestWaiters == nil {
		a.requestWaiters = make(map[string]*requestWaiter)
	}
	waiter := a.requestWaiters[replyChannel]
	if waiter == nil {
		waiter = &requestWaiter{ch: make(chan struct{})}
		a.requestWaiters[replyChannel] = waiter
	}
	waiter.refs++
	return waiter
}

// unregisterRequestWaiter drops one Request call's registration. A waiter
// that an answer already woke has left the map, and a later call for the
// same request may have registered a new one: that one is not touched.
func (a *App) unregisterRequestWaiter(replyChannel string, waiter *requestWaiter) {
	a.requestWaitersMu.Lock()
	defer a.requestWaitersMu.Unlock()
	if a.requestWaiters[replyChannel] != waiter {
		return
	}
	waiter.refs--
	if waiter.refs <= 0 {
		delete(a.requestWaiters, replyChannel)
	}
}

// wakeRequestWaiter wakes every Request call of this process waiting for the
// answer on replyChannel. Closing the shared channel wakes them all; the
// entry is removed because a request has only one final answer.
func (a *App) wakeRequestWaiter(replyChannel string) {
	a.requestWaitersMu.Lock()
	defer a.requestWaitersMu.Unlock()
	waiter := a.requestWaiters[replyChannel]
	if waiter == nil {
		return
	}
	delete(a.requestWaiters, replyChannel)
	close(waiter.ch)
}
