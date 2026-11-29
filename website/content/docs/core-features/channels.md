---
title: "Channels"
weight: 3
---

Romancy provides a powerful channel-based message passing system for communication between workflows. This enables patterns like pub/sub, work queues, and direct messaging between workflow instances.

## Overview

Channels allow workflows to:

- **Subscribe** to named channels with different delivery modes
- **Receive** messages asynchronously (workflow suspends while waiting)
- **Publish** messages to all subscribers
- **Send directly** to specific workflow instances

## Delivery Modes

Romancy supports three delivery modes:

| Mode | Description | Use Case |
|------|-------------|----------|
| `ModeBroadcast` | All subscribers receive every message | Notifications, events |
| `ModeCompeting` | Each message goes to exactly one subscriber | Work queues, load balancing |
| `ModeDirect` | Receives messages sent via SendTo to this instance | Point-to-point, request-response |

## Basic Usage

### Subscribe to a Channel

```go
import "github.com/i2y/romancy"

var myWorkflow = romancy.DefineWorkflow("my_workflow",
    func(ctx *romancy.WorkflowContext, input MyInput) (MyResult, error) {
        // Subscribe to receive all messages (broadcast mode)
        if err := romancy.Subscribe(ctx, "notifications", romancy.ModeBroadcast); err != nil {
            return MyResult{}, err
        }

        // Or subscribe in competing mode (work queue)
        if err := romancy.Subscribe(ctx, "tasks", romancy.ModeCompeting); err != nil {
            return MyResult{}, err
        }

        return MyResult{Status: "subscribed"}, nil
    },
)
```

### Receive Messages

```go
// Define message type
type ChatMessage struct {
    From    string    `json:"from"`
    Content string    `json:"content"`
    Time    time.Time `json:"time"`
}

var chatWorkflow = romancy.DefineWorkflow("chat_workflow",
    func(ctx *romancy.WorkflowContext, input ChatInput) (ChatResult, error) {
        // Subscribe to channel
        if err := romancy.Subscribe(ctx, "chat", romancy.ModeBroadcast); err != nil {
            return ChatResult{}, err
        }

        // Wait for a message (workflow suspends here)
        msg, err := romancy.Receive[ChatMessage](ctx, "chat")
        if err != nil {
            return ChatResult{}, err
        }

        fmt.Printf("Received: %s from %s\n", msg.Data.Content, msg.Data.From)
        return ChatResult{LastMessage: msg.Data.Content}, nil
    },
)
```

### Receive with Timeout

```go
// Wait for message with timeout
msg, err := romancy.Receive[ChatMessage](ctx, "chat",
    romancy.WithReceiveTimeout(30*time.Second),
)
if err != nil {
    // Check for timeout
    var timeoutErr *romancy.ChannelMessageTimeoutError
    if errors.As(err, &timeoutErr) {
        fmt.Println("No message received within timeout")
        return ChatResult{Status: "timeout"}, nil
    }
    return ChatResult{}, err
}

fmt.Println("received:", msg.Data)
```

### Publish Messages

```go
var publisherWorkflow = romancy.DefineWorkflow("publisher",
    func(ctx *romancy.WorkflowContext, input PublishInput) (PublishResult, error) {
        message := ChatMessage{
            From:    "system",
            Content: input.Message,
            Time:    time.Now(),
        }

        // Publish to all subscribers
        if err := romancy.Publish(ctx, "chat", message); err != nil {
            return PublishResult{}, err
        }

        return PublishResult{Status: "published"}, nil
    },
)
```

### Publish with Metadata

```go
// Attach metadata to messages
if err := romancy.Publish(ctx, "events", eventData,
    romancy.WithMetadata(map[string]any{
        "priority": "high",
        "source":   "order-service",
    }),
); err != nil {
    return MyResult{}, err
}
```

### Publish Bytes

Data of type `[]byte` is published as bytes, not as JSON. A `Receive` gets them as a `[]byte`, a `string` or an `any` (which holds a `[]byte`). A workflow of Edda receives them as `bytes`, and one of Shikibu as a String in the binary encoding (`ASCII-8BIT`). Any other data, a `string` among it, is published as JSON. `SendTo` does the same.

```go
// Publish the bytes of an image
if err := romancy.Publish(ctx, "thumbnails", pngBytes); err != nil {
    return MyResult{}, err
}

// Receive them
msg, err := romancy.Receive[[]byte](ctx, "thumbnails")
```

A Receive of bytes into another type returns an error. The history records them in base64, and the replay returns the same bytes.

### Send to Specific Instance (SendTo)

`SendTo` sends a message directly to a specific workflow instance. Use `ModeDirect` on the receiver side for easy setup.

```go
// === Receiver Workflow ===
// Subscribe with ModeDirect to receive SendTo messages
// This automatically subscribes to "notifications:instanceID"
if err := romancy.Subscribe(ctx, "notifications", romancy.ModeDirect); err != nil {
    return MyResult{}, err
}

// Receive works normally - ModeDirect handles the channel name internally
msg, err := romancy.Receive[MyMessage](ctx, "notifications")
if err != nil {
    return MyResult{}, err
}
fmt.Println("received:", msg.Data)

// === Sender Workflow ===
// Send directly to a specific workflow instance
targetInstanceID := "wf-12345"
if err := romancy.SendTo(ctx, targetInstanceID, "notifications", message); err != nil {
    return MyResult{}, err
}
```

This design matches Erlang/Elixir's mailbox semantics where each process has its own mailbox identified by its PID. Like a mailbox, the direct channel keeps what is sent to it: a `ModeDirect` subscription also receives the messages sent to the instance before it subscribed.

## Unsubscribe

```go
// Remove subscription when no longer needed
if err := romancy.Unsubscribe(ctx, "notifications"); err != nil {
    return MyResult{}, err
}
```

## Transactional Message Passing

When `Publish` or `SendTo` is called within an activity (inside a database transaction), Romancy ensures transactional consistency:

| Scenario | Behavior |
|----------|----------|
| Inside TX → Commit | Message saved, delivery after commit |
| Inside TX → Rollback | Message not saved, no delivery |
| Outside TX | Message saved, immediate delivery |

This guarantees that:
- Messages are only delivered if the transaction commits successfully
- Rollbacks prevent any message delivery (consistency)
- No duplicate messages or lost messages

### Example: Transactional Publish

```go
var orderActivity = romancy.DefineActivity("process_order",
    func(ctx context.Context, order Order) (OrderResult, error) {
        // This runs inside a transaction by default
        wfCtx := romancy.GetWorkflowContext(ctx)

        // Database operations...
        session := wfCtx.Session()
        _, err := session.ExecContext(ctx,
            "INSERT INTO orders (id, status) VALUES (?, ?)",
            order.ID, "processing",
        )
        if err != nil {
            return OrderResult{}, err // Rollback - no message sent
        }

        // Message is queued but NOT delivered yet
        if err := romancy.Publish(wfCtx, "order-events", OrderEvent{
            OrderID: order.ID,
            Status:  "processing",
        }); err != nil {
            return OrderResult{}, err // Rollback - no message sent
        }

        return OrderResult{Status: "ok"}, nil
        // Commit happens here - message delivered after commit
    },
)
```

### A Publish Holds the Channel Until Commit

Every publish takes the channel's insert lock and keeps it until its transaction ends (see [Delivery Guarantees](#delivery-guarantees)). A publish inside an activity therefore holds the channel until the activity commits or rolls back, and other publishers to that channel (other activities, workflow code, CloudEvents) wait for it:

- In a long activity, publish at the end rather than at the start.
- A transaction that publishes to two channels can deadlock with one that publishes to them in the other order. The database aborts one of them. An activity attempt it aborts runs again in a new transaction, without counting as a retry, even if the activity ignores the error of the publish: the transaction is over by then, and every later statement in it fails with `sql.ErrTxDone`. A publish from workflow code that it aborts ends the run, and a later run replays the workflow. Publishing to several channels in a fixed order avoids the deadlock.
- On PostgreSQL, each channel a transaction publishes to takes an entry of the shared lock table until the transaction ends (`max_locks_per_transaction` × `max_connections`, 6,400 entries by default). A transaction that publishes to thousands of channels needs `max_locks_per_transaction` raised.
- Publishes to one channel commit one at a time, so the publish rate of a single channel is bounded by the database's commit latency. Different channels do not wait for each other.

## Replay Safety

Called from workflow code, `Publish` and `SendTo` are recorded steps. The message and a history record of the publish commit together, and when the workflow is replayed after a suspension or a crash, the call returns the recorded outcome instead of publishing again. A refusal on a sealed channel (`ErrChannelForbidden`) is recorded the same way, so a replay takes the same branch even if the grants changed in the meantime.

The step first proves that the run still holds the instance lock. A run that has lost its lease to another worker publishes nothing and gets `ErrLockNotHeld`.

Inside an activity, `Publish` and `SendTo` run directly, in the activity's transaction (see above); there the activity is the unit that is recorded and replayed.

## Delivery Guarantees

- **Broadcast**: a subscription starts after the latest message on the channel, and the subscriber then sees every later message once.
- **Direct**: a subscription to the instance's own direct channel (`ModeDirect`) starts at the first message sent to it, so nothing sent before the subscription is lost.
- **Competing**: each message is consumed at most once. Claiming the message, recording the receive in history and deleting the message commit in one transaction. A message is handed only to a subscriber that is waiting for it, so it cannot be lost on an instance that is busy elsewhere.
- **Stranded claims**: if a consumer dies after claiming a message, the claim is taken over once it is 300 seconds old, or as soon as the consumer is completed, failed or cancelled.
- **No missed wakeups**: registering a wait re-checks for pending messages in the same transaction, so a message published while the workflow suspends still wakes it.
- **Nothing is skipped**: the messages of one channel commit in the order of their IDs. Every publish takes the channel's insert lock before the message gets its ID and keeps it until its transaction ends (PostgreSQL: a transaction-scoped advisory lock; MySQL: the channel's row in `channel_publish_locks`; SQLite: its single writer), so a subscriber's position, or the ID a `ReadChannelAfter` caller keeps, never passes a message that commits later.

## Sealed Channels

A channel is open until a capability grant exists for it. Once `IssueCapability` has issued a `channel_pub` grant for a channel, publishing to it requires a token. The same applies to `channel_sub` and receiving:

```go
token, _, err := romancy.IssueCapability(ctx, "channel_pub", "orders")
if err != nil {
    return MyResult{}, err
}

// Without the token, Publish and SendTo on "orders" fail with ErrChannelForbidden
if err := romancy.Publish(ctx, "orders", order, romancy.WithPublishCapability(token)); err != nil {
    return MyResult{}, err
}

// A channel sealed for channel_sub requires the token on Receive (and ReadChannelSince)
msg, err := romancy.Receive[Order](ctx, "orders", romancy.WithReceiveCapability(subToken))
if err != nil {
    return MyResult{}, err
}
fmt.Println("received order:", msg.Data)
```

The seal also covers the direct channels derived from the name: `SendTo(ctx, target, "orders", ...)` and a `Publish` to the physical name `"orders:<instanceID>"` need the same token.

- **Expiry does not unseal.** `IssueCapability(ctx, kind, target, romancy.WithCapabilityTTL(time.Hour))` issues a grant that stops validating after an hour, but the channel stays sealed: the cleanup of expired grants always keeps a channel's newest grant. Only revoking the last grant re-opens a channel.
- **Only the issuer revokes.** `RevokeCapability` from another instance fails with `ErrNotOwner`; an unknown capability ID is a no-op.
- **CloudEvents need the token too.** An event posted to the CloudEvents endpoint for a channel sealed for `channel_pub` must carry the token in the `capabilitytoken` extension attribute (binary mode: the `ce-capabilitytoken` header). Without a valid token the endpoint answers `403 Forbidden` and publishes nothing. The attribute is not stored with the message.
- **Tokens and history.** Without a capability key, the issued token is recorded in the issuing workflow's history (a replay returns it from there). With `romancy.WithCapabilityKey(key)`, or the `DURAX_CAPABILITY_KEY` environment variable, the secret is derived from the capability ID and history holds no token. Give every worker the same key and do not change it while instances that issued capabilities are running.

## Direct Channels Are Private

Whatever the seal state, an instance cannot subscribe to, receive from or read another instance's direct channel: `Subscribe`, `Receive`, `ReadChannelSince` and `ReadChannelAfter` on `"orders:<other instance ID>"` fail with `ErrChannelForbidden`. Sending to it (`SendTo`, or `Publish` to the physical name) stays allowed.

## Reading a Channel as a Log

`ReadChannelSince` and `ReadChannelAfter` read a channel's messages without subscribing, as a recorded step:

```go
// After a message ID read earlier; ErrCursorNotFound once that message is gone
msgs, err := romancy.ReadChannelSince(ctx, "events", lastMessageID)

// After the numeric ID of the last message read; keeps working after it is deleted
msgs, err = romancy.ReadChannelAfter(ctx, "events", lastID)
```

Both need a `channel_sub` token on a sealed channel (`romancy.WithReceiveCapability(token)`). Pass `""` or `0` to read from the beginning.

## ReceivedMessage Structure

When receiving a message, you get a `ReceivedMessage[T]` struct:

```go
type ReceivedMessage[T any] struct {
    ID               int64          // Message ID
    ChannelName      string         // Channel name
    Data             T              // Your message data (JSON, or bytes: see Publish Bytes)
    Metadata         map[string]any // Optional metadata
    SenderInstanceID string         // Sender's instance ID (if sent via SendTo)
    CreatedAt        time.Time      // When message was created
}
```

## Complete Example

Here's a complete example showing consumer and producer workflows:

```go
package main

import (
    "context"
    "errors"
    "fmt"
    "log"
    "time"

    "github.com/i2y/romancy"
)

// Message types
type TaskMessage struct {
    TaskID  string `json:"task_id"`
    Payload string `json:"payload"`
}

type TaskResult struct {
    TaskID string `json:"task_id"`
    Status string `json:"status"`
}

// Consumer workflow - processes tasks from queue
var taskConsumer = romancy.DefineWorkflow("task_consumer",
    func(ctx *romancy.WorkflowContext, input struct{}) ([]TaskResult, error) {
        var results []TaskResult

        // Subscribe in competing mode (work queue)
        if err := romancy.Subscribe(ctx, "tasks", romancy.ModeCompeting); err != nil {
            return nil, err
        }

        // Process up to 10 tasks
        for i := 0; i < 10; i++ {
            msg, err := romancy.Receive[TaskMessage](ctx, "tasks",
                romancy.WithReceiveTimeout(5*time.Second),
            )
            if err != nil {
                var timeoutErr *romancy.ChannelMessageTimeoutError
                if errors.As(err, &timeoutErr) {
                    break // No more tasks
                }
                return nil, err
            }

            log.Printf("Processing task: %s", msg.Data.TaskID)
            results = append(results, TaskResult{
                TaskID: msg.Data.TaskID,
                Status: "completed",
            })
        }

        return results, nil
    },
)

// Producer workflow - creates tasks
var taskProducer = romancy.DefineWorkflow("task_producer",
    func(ctx *romancy.WorkflowContext, tasks []TaskMessage) (int, error) {
        for _, task := range tasks {
            if err := romancy.Publish(ctx, "tasks", task); err != nil {
                return 0, err
            }
        }
        return len(tasks), nil
    },
)

func main() {
    app := romancy.NewApp(
        romancy.WithDatabase("channels.db"),
        romancy.WithWorkerID("worker-1"),
    )

    romancy.RegisterWorkflow(app, taskConsumer)
    romancy.RegisterWorkflow(app, taskProducer)

    ctx := context.Background()
    if err := app.Start(ctx); err != nil {
        log.Fatal(err)
    }
    defer app.Shutdown(ctx)

    // Start a consumer
    consumerID, _ := romancy.StartWorkflow(ctx, app, taskConsumer, struct{}{})
    fmt.Printf("Started consumer: %s\n", consumerID)

    // Start a producer with tasks
    tasks := []TaskMessage{
        {TaskID: "task-1", Payload: "data1"},
        {TaskID: "task-2", Payload: "data2"},
        {TaskID: "task-3", Payload: "data3"},
    }
    producerID, _ := romancy.StartWorkflow(ctx, app, taskProducer, tasks)
    fmt.Printf("Started producer: %s\n", producerID)

    // Wait for processing...
    time.Sleep(10 * time.Second)
}
```

## Use Cases

### Fan-Out (Broadcast)

Send notifications to all interested workflows:

```go
// All subscribers receive the notification
romancy.Subscribe(ctx, "system-alerts", romancy.ModeBroadcast)
if err := romancy.Publish(ctx, "system-alerts", AlertMessage{Text: "deploy finished"}); err != nil {
    return MyResult{}, err
}
```

### Work Queue (Competing)

Distribute work across multiple workers:

```go
// Only one subscriber receives each task
romancy.Subscribe(ctx, "work-queue", romancy.ModeCompeting)
msg, _ := romancy.Receive[WorkItem](ctx, "work-queue")
fmt.Println("received task:", msg.Data)
```

### Direct Messaging (SendTo)

Point-to-point communication with specific workflow instances:

```go
// === Receiver Workflow ===
// Subscribe with ModeDirect to receive SendTo messages
romancy.Subscribe(ctx, "messages", romancy.ModeDirect)

// Receive works with the original channel name
msg, _ := romancy.Receive[Message](ctx, "messages")
fmt.Printf("Received from %s: %s\n", msg.Data.From, msg.Data.Content)

// === Sender Workflow ===
// Send directly to a specific instance
romancy.SendTo(ctx, targetInstanceID, "messages", Message{
    From:    ctx.InstanceID(),
    Content: "Hello!",
})
```

## Sending from outside a workflow

Workflow code publishes with `Publish` and `SendTo`. Code outside workflows — an HTTP handler, a CLI command, or a test — uses `SendToWorkflow` and `PublishToChannel`. Both functions require a running app and return once the message is stored; delivery to a waiting workflow follows right after.

`SendToWorkflow` writes to the instance's direct channel. The workflow receives it with `Receive` after `Subscribe(ctx, "approval", romancy.ModeDirect)`, or with `WaitEvent(ctx, "approval")`:

```go
func approvalHandler(app *romancy.App) http.HandlerFunc {
    return func(w http.ResponseWriter, r *http.Request) {
        instanceID := r.PathValue("instanceID")

        var body struct {
            Approved bool   `json:"approved"`
            Note     string `json:"note"`
        }
        if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
            http.Error(w, "invalid JSON", http.StatusBadRequest)
            return
        }

        err := romancy.SendToWorkflow(r.Context(), app, instanceID, "approval", body)
        if err != nil {
            var notFound *romancy.WorkflowNotFoundError
            switch {
            case errors.As(err, &notFound):
                http.Error(w, "workflow not found", http.StatusNotFound)
            case errors.Is(err, romancy.ErrWorkflowAlreadyCompleted):
                http.Error(w, "workflow already completed", http.StatusConflict)
            default:
                http.Error(w, "could not send approval", http.StatusInternalServerError)
            }
            return
        }
        w.WriteHeader(http.StatusAccepted)
    }
}
```

`PublishToChannel` writes to the channel itself, with the same delivery rules as `Publish`: every broadcast subscriber receives the message, and exactly one competing subscriber does:

```go
err := romancy.PublishToChannel(ctx, app, "orders", OrderAccepted{OrderID: "order-42"})
if err != nil {
    return err
}
```

`WithMetadata` attaches metadata as it does for workflow code. On a sealed channel, pass `WithPublishCapability(token)`; without a valid capability the message is refused. If the context carries a Romancy storage transaction, the message commits or rolls back with that transaction.

Errors include:

- `romancy.ErrAppNotRunning`: the app has not started, or shutdown has begun
- `romancy.ErrInvalidArgument`: an empty channel or instance ID, or data that cannot be encoded
- `*romancy.WorkflowNotFoundError`: `SendToWorkflow`'s instance does not exist
- `romancy.ErrWorkflowAlreadyCompleted`, `romancy.ErrWorkflowAlreadyFailed`, or `romancy.ErrWorkflowAlreadyCancelled`: the target instance is terminal
- `romancy.ErrChannelForbidden`: the channel is sealed and the capability is missing or invalid

No message is stored for these errors.

When the outside caller needs an answer rather than only delivering a message, use `Request` and the workflow's `ReceiveRequest` loop; see **[Requests & Values](/docs/core-features/requests-and-values)**.

## See Also

- **[Event Waiting](/docs/core-features/events/wait-event)**: Wait for external CloudEvents
- **[Workflows & Activities](/docs/core-features/workflows-activities)**: Core workflow concepts
- **[Transactional Outbox](/docs/core-features/transactional-outbox)**: Reliable event publishing
