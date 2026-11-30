package romancy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/i2y/romancy/internal/storage"
)

func startChildrenTestApp(t *testing.T, opts ...Option) (*App, func()) {
	t.Helper()
	base := []Option{
		WithWorkflowResumptionInterval(20 * time.Millisecond),
		WithRecurCheckInterval(20 * time.Millisecond),
		WithStaleLockInterval(time.Hour),
		WithTimerCheckInterval(time.Hour),
		WithEventTimeoutInterval(time.Hour),
		WithMessageCheckInterval(time.Hour),
	}
	app, cleanup := createTestApp(t, append(base, opts...)...)
	require.NoError(t, app.Start(context.Background()))
	return app, cleanup
}

func childTestOutput(t *testing.T, inst *storage.WorkflowInstance) string {
	t.Helper()
	var out string
	require.NoError(t, json.Unmarshal(inst.OutputData, &out))
	return out
}

func requireCompleted(t *testing.T, app *App, id string) *storage.WorkflowInstance {
	t.Helper()
	require.True(t, waitForStatus(t, context.Background(), app, id, storage.StatusCompleted, 5*time.Second), "instance %s did not complete", id)
	inst, err := app.Storage().GetInstance(context.Background(), id)
	require.NoError(t, err)
	return inst
}

func TestExecuteChildReturnsOutputPromptly(t *testing.T) {
	app, cleanup := startChildrenTestApp(t)
	defer cleanup()
	ctx := context.Background()
	child := DefineWorkflow("child_exec_echo", func(ctx *WorkflowContext, in string) (string, error) {
		return "child:" + in, nil
	})
	parent := DefineWorkflow("child_exec_parent", func(ctx *WorkflowContext, in string) (string, error) {
		return ExecuteChild(ctx, child, in)
	})
	RegisterWorkflow(app, child)
	RegisterWorkflow(app, parent)

	started := time.Now()
	id, err := StartWorkflow(ctx, app, parent, "seven")
	require.NoError(t, err)
	inst := requireCompleted(t, app, id)
	require.Equal(t, "child:seven", childTestOutput(t, inst))
	require.Less(t, time.Since(started), 5*time.Second, "the parent waited for a leader sweep")
}

func TestExecuteChildFailedAndCancelled(t *testing.T) {
	t.Run("failed", func(t *testing.T) {
		app, cleanup := startChildrenTestApp(t)
		defer cleanup()
		ctx := context.Background()
		child := DefineWorkflow("child_failing", func(ctx *WorkflowContext, _ string) (string, error) {
			return "", errors.New("boom child")
		})
		parent := DefineWorkflow("child_failing_parent", func(ctx *WorkflowContext, _ string) (string, error) {
			_, err := ExecuteChild(ctx, child, "x")
			if !errors.Is(err, ErrChildWorkflowFailed) {
				return "", fmt.Errorf("errors.Is failed: %w", err)
			}
			var childErr *ChildWorkflowError
			if !errors.As(err, &childErr) {
				return "", fmt.Errorf("errors.As failed: %w", err)
			}
			return childErr.Status + "|" + childErr.Message, nil
		})
		RegisterWorkflow(app, child)
		RegisterWorkflow(app, parent)
		id, err := StartWorkflow(ctx, app, parent, "x")
		require.NoError(t, err)
		require.Equal(t, "failed|boom child", childTestOutput(t, requireCompleted(t, app, id)))
	})

	t.Run("cancelled", func(t *testing.T) {
		app, cleanup := startChildrenTestApp(t)
		defer cleanup()
		ctx := context.Background()
		const childID = "child-cancel-target"
		child := DefineWorkflow("child_cancellable", func(ctx *WorkflowContext, _ string) (string, error) {
			if err := Subscribe(ctx, "child-cancel-release", ModeBroadcast); err != nil {
				return "", err
			}
			_, err := Receive[string](ctx, "child-cancel-release")
			return "", err
		})
		parent := DefineWorkflow("child_cancellable_parent", func(ctx *WorkflowContext, _ string) (string, error) {
			_, err := ExecuteChild(ctx, child, "x", WithChildInstanceID(childID))
			if !errors.Is(err, ErrChildWorkflowCancelled) {
				return "", fmt.Errorf("errors.Is failed: %w", err)
			}
			var childErr *ChildWorkflowError
			if !errors.As(err, &childErr) || childErr.InstanceID != childID || childErr.Status != "cancelled" {
				return "", fmt.Errorf("wrong child error: %w", err)
			}
			return "cancelled-ok", nil
		})
		RegisterWorkflow(app, child)
		RegisterWorkflow(app, parent)
		id, err := StartWorkflow(ctx, app, parent, "x")
		require.NoError(t, err)
		require.True(t, waitForStatus(t, ctx, app, childID, storage.StatusWaitingForMessage, 5*time.Second))
		require.NoError(t, CancelWorkflow(ctx, app, childID, "test cancel"))
		require.Equal(t, "cancelled-ok", childTestOutput(t, requireCompleted(t, app, id)))
	})
}

func TestStartChildResultsInReverseOrder(t *testing.T) {
	app, cleanup := startChildrenTestApp(t)
	defer cleanup()
	ctx := context.Background()
	child := DefineWorkflow("child_reverse_echo", func(ctx *WorkflowContext, in string) (string, error) {
		return "done:" + in, nil
	})
	parent := DefineWorkflow("child_reverse_parent", func(ctx *WorkflowContext, _ string) (string, error) {
		a, err := StartChild(ctx, child, "a")
		if err != nil {
			return "", err
		}
		b, err := StartChild(ctx, child, "b")
		if err != nil {
			return "", err
		}
		c, err := StartChild(ctx, child, "c")
		if err != nil {
			return "", err
		}
		rc, err := c.Result(ctx)
		if err != nil {
			return "", err
		}
		rb, err := b.Result(ctx)
		if err != nil {
			return "", err
		}
		ra, err := a.Result(ctx)
		if err != nil {
			return "", err
		}
		return rc + "," + rb + "," + ra, nil
	})
	RegisterWorkflow(app, child)
	RegisterWorkflow(app, parent)
	id, err := StartWorkflow(ctx, app, parent, "x")
	require.NoError(t, err)
	require.Equal(t, "done:c,done:b,done:a", childTestOutput(t, requireCompleted(t, app, id)))
}

func TestChildResultAfterChildAlreadyEnded(t *testing.T) {
	app, cleanup := startChildrenTestApp(t)
	defer cleanup()
	ctx := context.Background()
	delay := DefineActivity("child_delay_before_result", func(ctx context.Context, _ string) (string, error) {
		time.Sleep(150 * time.Millisecond)
		return "waited", nil
	}, WithTransactional[string, string](false))
	child := DefineWorkflow("child_early_echo", func(ctx *WorkflowContext, in string) (string, error) {
		return "early:" + in, nil
	})
	parent := DefineWorkflow("child_early_parent", func(ctx *WorkflowContext, in string) (string, error) {
		handle, err := StartChild(ctx, child, in)
		if err != nil {
			return "", err
		}
		if _, err := delay.Execute(ctx, ""); err != nil {
			return "", err
		}
		return handle.Result(ctx)
	})
	RegisterWorkflow(app, child)
	RegisterWorkflow(app, parent)
	id, err := StartWorkflow(ctx, app, parent, "done")
	require.NoError(t, err)
	require.Equal(t, "early:done", childTestOutput(t, requireCompleted(t, app, id)))
}

func TestStartChildReplayStartsExactlyOneChild(t *testing.T) {
	app, cleanup := startChildrenTestApp(t)
	defer cleanup()
	ctx := context.Background()
	child := DefineWorkflow("child_replay_wait", func(ctx *WorkflowContext, _ string) (string, error) {
		if err := Subscribe(ctx, "child-replay-release", ModeBroadcast); err != nil {
			return "", err
		}
		msg, err := Receive[string](ctx, "child-replay-release")
		if err != nil {
			return "", err
		}
		return "child:" + msg.Data, nil
	})
	sender := DefineWorkflow("child_replay_sender", func(ctx *WorkflowContext, _ string) (bool, error) {
		return true, Publish(ctx, "child-replay-release", "released")
	})
	parent := DefineWorkflow("child_replay_parent", func(ctx *WorkflowContext, _ string) (string, error) {
		return ExecuteChild(ctx, child, "x")
	})
	RegisterWorkflow(app, child)
	RegisterWorkflow(app, sender)
	RegisterWorkflow(app, parent)
	parentID, err := StartWorkflow(ctx, app, parent, "x")
	require.NoError(t, err)
	require.True(t, waitForStatus(t, ctx, app, parentID, storage.StatusWaitingForMessage, 5*time.Second))
	// The parent waits as soon as it has started the child, which may not have
	// subscribed yet: a broadcast subscription misses what was published before.
	childID := waitForOnlyInstanceOf(t, app, child.Name())
	require.True(t, waitForStatus(t, ctx, app, childID, storage.StatusWaitingForMessage, 5*time.Second))
	_, err = StartWorkflow(ctx, app, sender, "x")
	require.NoError(t, err)
	require.Equal(t, "child:released", childTestOutput(t, requireCompleted(t, app, parentID)))
	list, err := app.Storage().ListInstances(ctx, storage.ListInstancesOptions{WorkflowNameFilter: child.Name(), Limit: 20})
	require.NoError(t, err)
	require.Len(t, list.Instances, 1, "replay started the child again")
}

func TestStartChildExistingInstanceIDIsRecorded(t *testing.T) {
	app, cleanup := startChildrenTestApp(t)
	defer cleanup()
	ctx := context.Background()
	const existingID = "child-existing-id"
	child := DefineWorkflow("child_existing_echo", func(ctx *WorkflowContext, in string) (string, error) { return in, nil })
	sender := DefineWorkflow("child_existing_sender", func(ctx *WorkflowContext, _ string) (bool, error) {
		return true, Publish(ctx, "child-existing-release", "go")
	})
	parent := DefineWorkflow("child_existing_parent", func(ctx *WorkflowContext, _ string) (string, error) {
		_, err := StartChild(ctx, child, "x", WithChildInstanceID(existingID))
		if !errors.Is(err, ErrInstanceAlreadyExists) {
			return "", fmt.Errorf("errors.Is failed: %w", err)
		}
		if err := Subscribe(ctx, "child-existing-release", ModeBroadcast); err != nil {
			return "", err
		}
		if _, err := Receive[string](ctx, "child-existing-release"); err != nil {
			return "", err
		}
		return "exists-ok", nil
	})
	RegisterWorkflow(app, child)
	RegisterWorkflow(app, sender)
	RegisterWorkflow(app, parent)
	first, err := StartWorkflow(ctx, app, child, "occupant", WithInstanceID(existingID))
	require.NoError(t, err)
	require.Equal(t, existingID, first)
	requireCompleted(t, app, existingID)
	parentID, err := StartWorkflow(ctx, app, parent, "x")
	require.NoError(t, err)
	require.True(t, waitForStatus(t, ctx, app, parentID, storage.StatusWaitingForMessage, 5*time.Second))
	_, err = StartWorkflow(ctx, app, sender, "x")
	require.NoError(t, err)
	require.Equal(t, "exists-ok", childTestOutput(t, requireCompleted(t, app, parentID)))
	count := 0
	rows, err := app.Storage().ListInstances(ctx, storage.ListInstancesOptions{InstanceIDFilter: existingID, Limit: 20})
	require.NoError(t, err)
	for range rows.Instances {
		count++
	}
	require.Equal(t, 1, count)
}

func TestChildInstanceIDWithColon(t *testing.T) {
	app, cleanup := startChildrenTestApp(t)
	defer cleanup()
	ctx := context.Background()
	const childID = "order:42:charge"
	child := DefineWorkflow("child_colon_echo", func(ctx *WorkflowContext, in string) (string, error) { return "colon:" + in, nil })
	parent := DefineWorkflow("child_colon_parent", func(ctx *WorkflowContext, in string) (string, error) {
		return ExecuteChild(ctx, child, in, WithChildInstanceID(childID))
	})
	RegisterWorkflow(app, child)
	RegisterWorkflow(app, parent)
	id, err := StartWorkflow(ctx, app, parent, "ok")
	require.NoError(t, err)
	require.Equal(t, "colon:ok", childTestOutput(t, requireCompleted(t, app, id)))
}

func TestParentCancelledCancelsLinkedChildButNotDetached(t *testing.T) {
	t.Run("linked", func(t *testing.T) {
		app, cleanup := startChildrenTestApp(t)
		defer cleanup()
		ctx := context.Background()
		const childID = "linked-child-cancelled-with-parent"
		child := blockingChildWorkflow("linked-cancel-release")
		parent := DefineWorkflow("linked_cancel_parent", func(ctx *WorkflowContext, _ string) (string, error) {
			return ExecuteChild(ctx, child, "x", WithChildInstanceID(childID))
		})
		RegisterWorkflow(app, child)
		RegisterWorkflow(app, parent)
		parentID, err := StartWorkflow(ctx, app, parent, "x")
		require.NoError(t, err)
		require.True(t, waitForStatus(t, ctx, app, parentID, storage.StatusWaitingForMessage, 5*time.Second))
		require.NoError(t, CancelWorkflow(ctx, app, parentID, "test cancel"))
		require.True(t, waitForStatus(t, ctx, app, childID, storage.StatusCancelled, 3*time.Second), "linked child was not cancelled promptly")
	})

	t.Run("detached", func(t *testing.T) {
		app, cleanup := startChildrenTestApp(t)
		defer cleanup()
		ctx := context.Background()
		const childID = "detached-child-survives-parent"
		child := blockingChildWorkflow("detached-cancel-release")
		sender := DefineWorkflow("detached_cancel_sender", func(ctx *WorkflowContext, _ string) (bool, error) {
			return true, Publish(ctx, "detached-cancel-release", "go")
		})
		parent := DefineWorkflow("detached_cancel_parent", func(ctx *WorkflowContext, _ string) (string, error) {
			return ExecuteChild(ctx, child, "x", WithChildInstanceID(childID), WithChildDetached())
		})
		RegisterWorkflow(app, child)
		RegisterWorkflow(app, sender)
		RegisterWorkflow(app, parent)
		parentID, err := StartWorkflow(ctx, app, parent, "x")
		require.NoError(t, err)
		require.True(t, waitForStatus(t, ctx, app, parentID, storage.StatusWaitingForMessage, 5*time.Second))
		// The child must have subscribed before the sender publishes.
		require.True(t, waitForStatus(t, ctx, app, childID, storage.StatusWaitingForMessage, 5*time.Second))
		require.NoError(t, CancelWorkflow(ctx, app, parentID, "test cancel"))
		time.Sleep(150 * time.Millisecond)
		inst, err := app.Storage().GetInstance(ctx, childID)
		require.NoError(t, err)
		require.NotEqual(t, storage.StatusCancelled, inst.Status)
		// The detached child keeps running and can complete.
		_, err = StartWorkflow(ctx, app, sender, "x")
		require.NoError(t, err)
		requireCompleted(t, app, childID)
	})
}

// waitForOnlyInstanceOf returns the ID of the one instance of a workflow,
// once it exists.
func waitForOnlyInstanceOf(t *testing.T, app *App, workflowName string) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		list, err := app.Storage().ListInstances(context.Background(), storage.ListInstancesOptions{WorkflowNameFilter: workflowName, Limit: 20})
		require.NoError(t, err)
		require.LessOrEqual(t, len(list.Instances), 1, "more than one instance of %s", workflowName)
		if len(list.Instances) == 1 {
			return list.Instances[0].InstanceID
		}
		require.True(t, time.Now().Before(deadline), "no instance of %s", workflowName)
		time.Sleep(10 * time.Millisecond)
	}
}

func blockingChildWorkflow(channel string) *WorkflowFunc[string, string] {
	return DefineWorkflow("blocking_child_"+channel, func(ctx *WorkflowContext, _ string) (string, error) {
		if err := Subscribe(ctx, channel, ModeBroadcast); err != nil {
			return "", err
		}
		_, err := Receive[string](ctx, channel)
		return "", err
	})
}

// TestLinkedChildCancelRetriesWhileItsLockIsHeld: a parent that ends while
// its linked child is in the middle of a run (the child's lock is held)
// cancels the child once the lock is released, without the leader sweep,
// which runs once an hour in this test app.
func TestLinkedChildCancelRetriesWhileItsLockIsHeld(t *testing.T) {
	app, cleanup := startChildrenTestApp(t)
	defer cleanup()
	ctx := context.Background()
	const childID = "linked-child-locked-when-parent-ends"
	child := blockingChildWorkflow("linked-locked-release")
	parent := DefineWorkflow("linked_locked_parent", func(ctx *WorkflowContext, _ string) (string, error) {
		return ExecuteChild(ctx, child, "x", WithChildInstanceID(childID))
	})
	RegisterWorkflow(app, child)
	RegisterWorkflow(app, parent)
	parentID, err := StartWorkflow(ctx, app, parent, "x")
	require.NoError(t, err)
	require.True(t, waitForStatus(t, ctx, app, parentID, storage.StatusWaitingForMessage, 5*time.Second))
	require.True(t, waitForStatus(t, ctx, app, childID, storage.StatusWaitingForMessage, 5*time.Second))

	// Hold the child's lock, as a run of the child in progress does.
	holder := storage.NewLockIdentity("another-worker")
	acquired, err := app.Storage().TryAcquireLock(ctx, childID, holder, 300)
	require.NoError(t, err)
	require.True(t, acquired)

	require.NoError(t, CancelWorkflow(ctx, app, parentID, "test cancel"))
	time.Sleep(200 * time.Millisecond)
	inst, err := app.Storage().GetInstance(ctx, childID)
	require.NoError(t, err)
	require.Equal(t, storage.StatusWaitingForMessage, inst.Status, "the child's lock is held, so it cannot be cancelled yet")

	require.NoError(t, app.Storage().ReleaseLock(ctx, childID, holder))
	require.True(t, waitForStatus(t, ctx, app, childID, storage.StatusCancelled, 3*time.Second),
		"the linked child was not cancelled once its lock was released")
}

func TestParentEndCancelsLinkedChild(t *testing.T) {
	for _, tc := range []struct {
		name      string
		parentEnd func(handle *ChildWorkflow[string], ctx *WorkflowContext) (string, error)
	}{
		{"completes", func(handle *ChildWorkflow[string], ctx *WorkflowContext) (string, error) { return "parent-done", nil }},
		{"fails", func(handle *ChildWorkflow[string], ctx *WorkflowContext) (string, error) {
			return "", errors.New("parent fails")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, cleanup := startChildrenTestApp(t)
			defer cleanup()
			ctx := context.Background()
			childID := "linked-end-child-" + tc.name
			release := "parent-end-release-" + tc.name
			child := blockingChildWorkflow("end-release-" + tc.name)
			sender := DefineWorkflow("parent_end_sender_"+tc.name, func(ctx *WorkflowContext, _ string) (bool, error) {
				return true, Publish(ctx, release, "go")
			})
			parent := DefineWorkflow("parent_end_"+tc.name, func(ctx *WorkflowContext, _ string) (string, error) {
				handle, err := StartChild(ctx, child, "x", WithChildInstanceID(childID))
				if err != nil {
					return "", err
				}
				// The test releases the parent once the child is parked in
				// its Receive: a cancel while the child's run holds the lock
				// is the backstop sweep's case, not the prompt path's.
				if err := Subscribe(ctx, release, ModeBroadcast); err != nil {
					return "", err
				}
				if _, err := Receive[string](ctx, release); err != nil {
					return "", err
				}
				return tc.parentEnd(handle, ctx)
			})
			RegisterWorkflow(app, child)
			RegisterWorkflow(app, sender)
			RegisterWorkflow(app, parent)
			parentID, err := StartWorkflow(ctx, app, parent, "x")
			require.NoError(t, err)
			require.True(t, waitForStatus(t, ctx, app, childID, storage.StatusWaitingForMessage, 5*time.Second), "child did not park in Receive")
			require.True(t, waitForStatus(t, ctx, app, parentID, storage.StatusWaitingForMessage, 5*time.Second), "parent did not park in Receive")
			_, err = StartWorkflow(ctx, app, sender, "x")
			require.NoError(t, err)
			require.True(t, waitForStatus(t, ctx, app, childID, storage.StatusCancelled, 5*time.Second), "linked child was not cancelled after parent %s", tc.name)
		})
	}

	t.Run("detached survives completion", func(t *testing.T) {
		app, cleanup := startChildrenTestApp(t)
		defer cleanup()
		ctx := context.Background()
		const childID = "detached-end-child"
		child := blockingChildWorkflow("detached-end-release")
		sender := DefineWorkflow("detached_end_sender", func(ctx *WorkflowContext, _ string) (bool, error) {
			return true, Publish(ctx, "detached-parent-release", "go")
		})
		parent := DefineWorkflow("detached_end_parent", func(ctx *WorkflowContext, _ string) (string, error) {
			if _, err := StartChild(ctx, child, "x", WithChildInstanceID(childID), WithChildDetached()); err != nil {
				return "", err
			}
			if err := Subscribe(ctx, "detached-parent-release", ModeBroadcast); err != nil {
				return "", err
			}
			if _, err := Receive[string](ctx, "detached-parent-release"); err != nil {
				return "", err
			}
			return "done", nil
		})
		RegisterWorkflow(app, child)
		RegisterWorkflow(app, sender)
		RegisterWorkflow(app, parent)
		parentID, err := StartWorkflow(ctx, app, parent, "x")
		require.NoError(t, err)
		require.True(t, waitForStatus(t, ctx, app, childID, storage.StatusWaitingForMessage, 5*time.Second))
		require.True(t, waitForStatus(t, ctx, app, parentID, storage.StatusWaitingForMessage, 5*time.Second))
		_, err = StartWorkflow(ctx, app, sender, "x")
		require.NoError(t, err)
		requireCompleted(t, app, parentID)
		time.Sleep(150 * time.Millisecond)
		inst, err := app.Storage().GetInstance(ctx, childID)
		require.NoError(t, err)
		require.NotEqual(t, storage.StatusCancelled, inst.Status)
		require.NoError(t, CancelWorkflow(ctx, app, childID, "test cleanup"))
	})
}

func TestLinkedChildBackstopSweep(t *testing.T) {
	app, cleanup := startChildrenTestApp(t)
	defer cleanup()
	ctx := context.Background()
	now := time.Now()
	for _, id := range []string{"backstop-parent", "backstop-child"} {
		require.NoError(t, app.Storage().CreateInstance(ctx, &storage.WorkflowInstance{
			InstanceID: id, WorkflowName: "backstop_wf", Status: storage.StatusRunning,
			InputData: []byte(`null`), StartedAt: now, UpdatedAt: now,
		}))
	}
	require.NoError(t, app.Storage().MonitorActor(ctx, "backstop-parent", "backstop-child", "romancy.link.backstop-child:backstop-parent"))
	_, err := app.Storage().Conn(ctx).ExecContext(ctx, `UPDATE workflow_instances SET status = 'completed' WHERE instance_id = 'backstop-parent'`)
	require.NoError(t, err)
	require.NoError(t, app.cleanupStaleLocks())
	inst, err := app.Storage().GetInstance(ctx, "backstop-child")
	require.NoError(t, err)
	require.Equal(t, storage.StatusCancelled, inst.Status)
}

func TestRecurKeepsLinkedChildRunning(t *testing.T) {
	app, cleanup := startChildrenTestApp(t)
	defer cleanup()
	ctx := context.Background()
	const childID = "recur-linked-child"
	child := blockingChildWorkflow("recur-child-release")
	type iteration struct{ N int }
	parent := DefineWorkflow("recur_linked_parent", func(ctx *WorkflowContext, in iteration) (string, error) {
		if in.N == 0 {
			if _, err := StartChild(ctx, child, "x", WithChildInstanceID(childID)); err != nil {
				return "", err
			}
			_, err := Recur(ctx, iteration{N: 1})
			return "", err
		}
		if err := Subscribe(ctx, "recur-parent-never", ModeBroadcast); err != nil {
			return "", err
		}
		_, err := Receive[string](ctx, "recur-parent-never")
		return "", err
	})
	RegisterWorkflow(app, child)
	RegisterWorkflow(app, parent)
	parentID, err := StartWorkflow(ctx, app, parent, iteration{})
	require.NoError(t, err)
	require.True(t, waitForStatus(t, ctx, app, parentID, storage.StatusWaitingForMessage, 5*time.Second))
	time.Sleep(150 * time.Millisecond)
	inst, err := app.Storage().GetInstance(ctx, childID)
	require.NoError(t, err)
	require.NotEqual(t, storage.StatusCancelled, inst.Status)
	require.NoError(t, CancelWorkflow(ctx, app, parentID, "test cleanup"))
	require.NoError(t, CancelWorkflow(ctx, app, childID, "test cleanup"))
}

func TestMonitorDownArrivesPromptly(t *testing.T) {
	app, cleanup := startChildrenTestApp(t)
	defer cleanup()
	ctx := context.Background()
	target := DefineWorkflow("monitor_prompt_target", func(ctx *WorkflowContext, _ string) (string, error) { return "done", nil })
	watcher := DefineWorkflow("monitor_prompt_watcher", func(ctx *WorkflowContext, targetID string) (string, error) {
		if err := Subscribe(ctx, "monitor-prompt-down", ModeDirect); err != nil {
			return "", err
		}
		if err := Monitor(ctx, targetID, "monitor-prompt-down"); err != nil {
			return "", err
		}
		msg, err := Receive[map[string]any](ctx, "monitor-prompt-down")
		if err != nil {
			return "", err
		}
		return fmt.Sprint(msg.Data["status"]), nil
	})
	RegisterWorkflow(app, target)
	RegisterWorkflow(app, watcher)
	// The watcher monitors the target before it starts, so the monitor is
	// registered when the target ends (a late monitor is the sweep's case,
	// not the prompt path's).
	targetID := "monitor-prompt-target-id"
	watcherID, err := StartWorkflow(ctx, app, watcher, targetID)
	require.NoError(t, err)
	require.True(t, waitForStatus(t, ctx, app, watcherID, storage.StatusWaitingForMessage, 5*time.Second))
	startedTargetID, err := StartWorkflow(ctx, app, target, "x", WithInstanceID(targetID))
	require.NoError(t, err)
	require.Equal(t, targetID, startedTargetID)
	require.Equal(t, "completed", childTestOutput(t, requireCompleted(t, app, watcherID)))
}

func TestSandboxedParentChildIsSandboxed(t *testing.T) {
	app, cleanup := startChildrenTestApp(t)
	defer cleanup()
	ctx := context.Background()
	child := DefineWorkflow("sandboxed_child_echo", func(ctx *WorkflowContext, in string) (string, error) { return in, nil })
	parent := DefineWorkflow("sandboxed_child_parent", func(ctx *WorkflowContext, in string) (string, error) {
		return ExecuteChild(ctx, child, in, WithChildInstanceID("sandboxed-child-instance"))
	})
	RegisterWorkflow(app, child)
	RegisterWorkflow(app, parent)
	parentID, err := StartWorkflow(ctx, app, parent, "ok", WithSandboxed(true))
	require.NoError(t, err)
	requireCompleted(t, app, parentID)
	inst, err := app.Storage().GetInstance(ctx, "sandboxed-child-instance")
	require.NoError(t, err)
	require.True(t, inst.Sandboxed)
}
