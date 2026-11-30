---
title: "Requests & Values"
weight: 9
---

Workflows can publish small values for outside readers, and outside code can send a request to a workflow and wait for its answer. Use values for state a UI or operator reads; use requests when the caller needs the workflow's decision.

## Values

`SetValue` publishes the latest value of a key. `GetValue` reads it from outside the workflow, including while the workflow is suspended and after the instance has ended. A value survives `Recur`.

```go
type Progress struct {
    Step    int `json:"step"`
    Message string `json:"message"`
}

var importWorkflow = romancy.DefineWorkflow("import_records",
    func(ctx *romancy.WorkflowContext, input ImportInput) (ImportResult, error) {
        if err := romancy.SetValue(ctx, "progress", Progress{Step: 1, Message: "reading input"}); err != nil {
            return ImportResult{}, err
        }

        // ... activities and waits ...

        if err := romancy.SetValue(ctx, "progress", Progress{Step: 2, Message: "writing records"}); err != nil {
            return ImportResult{}, err
        }
        return ImportResult{}, nil
    },
)

func progressHandler(app *romancy.App) http.HandlerFunc {
    return func(w http.ResponseWriter, r *http.Request) {
        progress, ok, err := romancy.GetValue[Progress](r.Context(), app, r.PathValue("instanceID"), "progress")
        if err != nil {
            http.Error(w, err.Error(), http.StatusInternalServerError)
            return
        }
        if !ok {
            http.Error(w, "no progress published", http.StatusNotFound)
            return
        }
        _ = json.NewEncoder(w).Encode(progress)
    }
}
```

From workflow code `SetValue` is a recorded step: a replay does not write the value again. Inside an activity body it writes in the activity's transaction, so a failing and rolled-back activity does not publish it. Keys are non-empty, at most 200 bytes, and cannot contain `/`.

Values are files of the instance's [actor filesystem](/docs/actor-os), under `/actor/{instanceID}/.durax/values/`, as the value's JSON. `FSList` of the instance's own directory lists them; leave that directory to `SetValue`. edda and shikibu use the same files, so `GetValue` reads the values of their workflows too, and theirs read the values of romancy's.

## Requests

`Request` sends a request to an instance and waits for its answer. The workflow receives it durably with `ReceiveRequest`, then calls `Respond` or `Reject`.

```go
type Add struct {
    N int `json:"n"`
}

var counterWorkflow = romancy.DefineWorkflow("counter",
    func(ctx *romancy.WorkflowContext, _ struct{}) (string, error) {
        total := 0
        for {
            req, err := romancy.ReceiveRequest[Add](ctx, "add")
            if err != nil {
                return "", err
            }
            total += req.Data.N
            if err := req.Respond(ctx, total); err != nil {
                return "", err
            }
        }
    },
)
```

An HTTP handler can wait for the answer with the HTTP request's context:

```go
func addHandler(app *romancy.App, instanceID string) http.HandlerFunc {
    return func(w http.ResponseWriter, r *http.Request) {
        var body Add
        if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
            http.Error(w, "invalid JSON", http.StatusBadRequest)
            return
        }

        total, err := romancy.Request[Add, int](r.Context(), app, instanceID, "add", body)
        if err != nil {
            var rejected *romancy.RequestRejectedError
            var notFound *romancy.WorkflowNotFoundError
            switch {
            case errors.As(err, &rejected):
                http.Error(w, rejected.Reason, http.StatusConflict)
            case errors.As(err, &notFound):
                http.Error(w, "workflow not found", http.StatusNotFound)
            case errors.Is(err, romancy.ErrWorkflowAlreadyCompleted):
                http.Error(w, "workflow already completed", http.StatusConflict)
            case errors.Is(err, romancy.ErrRequestUnanswered):
                http.Error(w, "workflow ended without answering", http.StatusConflict)
            default:
                http.Error(w, "request failed", http.StatusInternalServerError)
            }
            return
        }
        _ = json.NewEncoder(w).Encode(map[string]int{"total": total})
    }
}
```

If the workflow cannot use the request, it rejects it with a reason:

```go
if req.Data.N < 0 {
    if err := req.Reject(ctx, "negative increments are not accepted"); err != nil {
        return "", err
    }
    continue
}
```

The caller receives a `*romancy.RequestRejectedError`; `errors.Is(err, romancy.ErrRequestRejected)` is true. If the request data does not decode into the workflow's `T`, Romancy rejects it with the decode error and the workflow continues with the next request.

A workflow that serves requests in a loop records every request and answer in its history, so it should `Recur` from time to time ([`GetHistoryStats`](/docs/core-features/recur) tells it when). Requests sent while it recurs wait on its direct channel and reach the next iteration's `ReceiveRequest`.

An answer committed by the caller's own process wakes `Request` at once. An answer committed by another worker is seen at the caller's next read of the reply channel, within a quarter of a second.

## Request IDs and retries

Every request has an ID. `Request` generates a UUID by default; pass `WithRequestID` when the caller already has an idempotency key:

```go
total, err := romancy.Request[Add, int](ctx, app, instanceID, "add", body,
    romancy.WithRequestID("add-order-1042"),
)
```

A request ID the instance has already received, under any name, is not delivered again. A retry with the ID of an answered request returns the first answer without sending the request again. This is kept for as long as channel messages are kept (`WithChannelMessageRetention`, 24 hours by default).

## When the instance ends first

A workflow can end after receiving a request but before answering it. The waiting `Request` then returns an error wrapping `romancy.ErrRequestUnanswered`, with the instance's terminal status in the error message. Sending a new request to a completed, failed or cancelled instance returns the corresponding terminal-state error, as `SendToWorkflow` does.

## Reserved channel names

Requests are built on framework channels named `durax.request.{name}` and `durax.reply:{instanceID}:{requestID}`. edda and shikibu speak the same protocol, so a request can go from an app of one runtime to a workflow of another. Do not publish or subscribe to these channels directly. Channel names starting with `durax.` or `romancy.` are reserved for the frameworks.

## See Also

- **[Channels](/docs/core-features/channels)**: Publish/subscribe and direct messages
- **[Event Waiting](/docs/core-features/events/wait-event)**: Wait for external CloudEvents
- **[Recur Pattern](/docs/core-features/recur)**: Bounding workflow history
