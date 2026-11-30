---
title: "Patching"
weight: 10
---

Romancy recovers a running workflow by replaying its code. Activities, receives and other recorded steps do not run again: each returns the outcome recorded under its ID, and the IDs follow the order of the calls. Changing the code of a workflow while instances of it are still running can therefore break those instances: the new code may make its calls in a different order, or reach a recorded outcome the old code wrote for a different call.

`Patched` lets the new code keep both paths long enough for the instances that started before the deploy to finish. It is Romancy's counterpart of Temporal's patching.

## Using Patched

Suppose a running version of an order workflow ends with:

```go
if _, err := reserveStock.Execute(ctx, order); err != nil {
    return "", err
}
if _, err := chargeCustomer.Execute(ctx, order); err != nil {
    return "", err
}
```

A deploy now adds `sendReceipt` between the two activities. Add a patch with both branches:

```go
if _, err := reserveStock.Execute(ctx, order); err != nil {
    return "", err
}
if romancy.Patched(ctx, "send-receipt") {
    if _, err := sendReceipt.Execute(ctx, order); err != nil {
        return "", err
    }
}
if _, err := chargeCustomer.Execute(ctx, order); err != nil {
    return "", err
}
```

The first time an instance reaches the call it takes the new branch and records a patch marker in its history. Later runs of the instance see the marker and answer true again, so the new branch replays with the rest of the history.

There is one exception: if an earlier run of the instance had already gone past the call before the deploy (it had charged the customer, say, and now waits for something later), the history after the call was written by the old code. `Patched` then answers false and records nothing, and the instance keeps the old branch for the rest of that iteration, so it does not run `sendReceipt` after a charge it already recorded. An instance that had recorded nothing after the call, because it stopped right before it, takes the new branch.

A patch ID identifies one change point. Use a stable, descriptive ID; do not reuse it for an unrelated change in the same workflow.

## Lifecycle of a patch

1. Deploy the new code with `Patched` and both branches.
2. Leave the patch in place until every instance that was running at that deploy has completed, failed, been cancelled, or recurred. A `Recur` starts a fresh iteration with fresh history, so the next iteration can take the new branch.
3. Delete the old branch and the `Patched` call, keeping only the new code.

No separate deprecation step is needed. Once the call is gone, the marker left in an old instance's history is ignored; markers do not make unrelated patch calls answer either true or false.

## Rules

- Call `Patched` only from workflow code, and only from the workflow's own goroutine. Its answer depends on the order in which the workflow reaches the call and replayed history; do not call it from goroutines the workflow starts.
- Inside an activity body or a compensation it always answers true and records nothing. Activity bodies are not replayed, so they already run the code of the worker that runs them.
- IDs must be non-empty and at most 200 bytes. An invalid ID logs an error and aborts the run without recording a marker; the instance stays running so a fixed deployment can run it again.
- `Patched` does not use or advance an activity ID counter, so adding the call does not shift the IDs of activities around it.

## The other approach: pin instances to a code version

`WithWorkflowSourceHash` is the alternative when old instances must continue to run exactly the code they started with:

```go
romancy.RegisterWorkflow(app, orderWorkflow,
    romancy.WithWorkflowSourceHash("order-v1"))
```

An instance carries the hash of the code it started with. A worker registered with a different hash leaves the instance for a worker that has that version. Run workers of the old version until every old instance has ended, then retire them.

Use source hashes when the change is too large for a branch at each changed point. Use `Patched` when one worker can safely run both the old and new paths.

## See also

- **[Deterministic Replay](/docs/core-features/durable-execution/replay)**: how Romancy replays workflow history
- **[Recur Pattern](/docs/core-features/recur)**: bounding history and starting a fresh iteration
- **[Workflows & Activities](/docs/core-features/workflows-activities)**: activities, IDs and workflow structure
