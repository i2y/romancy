---
title: "Child Workflows"
weight: 8
---

A child workflow is a workflow started by another workflow — its parent. Starting one is a recorded step, so a replay of the parent never starts the child twice, and the parent can wait for the child's result with a durable wait: the parent suspends and resumes when the child ends, on any worker.

## ExecuteChild

`ExecuteChild` starts a child and waits for its result:

```go
var chargeWorkflow = romancy.DefineWorkflow("charge",
    func(ctx *romancy.WorkflowContext, order Order) (Receipt, error) {
        // ...
    })

var orderWorkflow = romancy.DefineWorkflow("order",
    func(ctx *romancy.WorkflowContext, order Order) (string, error) {
        receipt, err := romancy.ExecuteChild(ctx, chargeWorkflow, order)
        if err != nil {
            return "", err
        }
        return receipt.ID, nil
    })
```

While the child runs, the parent is suspended in a channel wait; it does not poll. When the child reaches a terminal status, its DOWN notification is published right away — on the worker that ran it, or by `CancelWorkflow` — and the parent resumes within moments. The leader's periodic sweep is only the backstop for a worker that stopped in between.

The child does not have to be registered on the parent's worker: any worker sharing the database that registers it runs it. A sandboxed parent's child is sandboxed too.

## StartChild and Result

`StartChild` returns a handle without waiting, so a workflow can run several children concurrently and collect them in any order:

```go
var parentWorkflow = romancy.DefineWorkflow("fanout",
    func(ctx *romancy.WorkflowContext, order Order) ([]Receipt, error) {
        var children []*romancy.ChildWorkflow[Receipt]
        for _, item := range order.Items {
            child, err := romancy.StartChild(ctx, chargeWorkflow, item)
            if err != nil {
                return nil, err
            }
            children = append(children, child)
        }
        receipts := make([]Receipt, 0, len(children))
        for _, child := range children {
            receipt, err := child.Result(ctx) // suspends until this child ends
            if err != nil {
                return nil, err
            }
            receipts = append(receipts, receipt)
        }
        return receipts, nil
    })
```

`Result` is durable, like `Receive`: if the child already ended, it returns at once; if the worker restarts while the parent waits, the replayed parent waits again and no second child is started. Calling `Result` again on the same handle returns the same outcome.

## Errors

A child that failed or was cancelled does not fail the parent by itself — `Result` returns a `*ChildWorkflowError`:

```go
receipt, err := child.Result(ctx)
if errors.Is(err, romancy.ErrChildWorkflowFailed) {
    var childErr *romancy.ChildWorkflowError
    errors.As(err, &childErr)
    // childErr.InstanceID, childErr.Status ("failed"), childErr.Message
}
if errors.Is(err, romancy.ErrChildWorkflowCancelled) {
    // the child was cancelled
}
```

## When the parent ends first

By default a child is **linked**: if the parent ends — completes, fails or is cancelled — before the child does, the child is cancelled with the reason `parent workflow <id> ended`. A cancelled child cancels its own linked children in turn. `WithChildDetached` lets the child keep running; the parent can still wait for it with `Result`:

```go
child, err := romancy.StartChild(ctx, auditWorkflow, event,
    romancy.WithChildDetached())
```

`WithChildInstanceID` fixes the child's instance ID instead of a generated UUID. If an instance with that ID already exists, `StartChild` returns an error matching `ErrInstanceAlreadyExists` — recorded like every step outcome, so a replay takes the same branch:

```go
child, err := romancy.StartChild(ctx, chargeWorkflow, order,
    romancy.WithChildInstanceID("charge:"+order.ID))
```

The monitor channels children use start with `romancy.` — channel names with that prefix are reserved for the framework; do not subscribe or publish there.

## Handles and Recur

A handle is used within one iteration of the parent. A parent that calls `Recur` keeps its children running — a recur is not an end, so linked children are not cancelled and the monitors survive — but the next iteration cannot get the handles back: start children and collect their results in the same iteration, or use channels to talk to long-lived children across iterations.
