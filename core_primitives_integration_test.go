//go:build integration

package romancy

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/i2y/romancy/internal/storage"
)

// The core primitives end to end on PostgreSQL and MySQL: the SQLite tests
// of each feature cover the details, and these check that the drivers carry
// them.
func TestIntegration_CorePrimitives(t *testing.T) {
	backends := []struct {
		name   string
		create func(*testing.T, ...Option) (*App, func())
	}{
		{"postgres", createTestAppWithPostgres},
		{"mysql", createTestAppWithMySQL},
	}
	for _, b := range backends {
		t.Run(b.name, func(t *testing.T) {
			// The periodic sweeps are an hour apart, so nothing here waits
			// for them: timers, receive timeouts and Recur must not need
			// them, and neither must the other primitives.
			app, cleanup := b.create(t,
				WithWorkflowResumptionInterval(20*time.Millisecond),
				WithRecurCheckInterval(time.Hour),
				WithMessageCheckInterval(time.Hour),
				WithEventTimeoutInterval(time.Hour),
				WithTimerCheckInterval(time.Hour),
				WithStaleLockInterval(time.Hour),
			)
			defer cleanup()
			ctx := context.Background()

			waiter := DefineWorkflow("it_wait_direct", func(ctx *WorkflowContext, _ string) (string, error) {
				if err := Subscribe(ctx, "approval", ModeDirect); err != nil {
					return "", err
				}
				msg, err := Receive[string](ctx, "approval")
				if err != nil {
					return "", err
				}
				return msg.Data, nil
			})
			listener := DefineWorkflow("it_wait_broadcast", func(ctx *WorkflowContext, _ string) (string, error) {
				if err := Subscribe(ctx, "it-news", ModeBroadcast); err != nil {
					return "", err
				}
				msg, err := Receive[string](ctx, "it-news")
				if err != nil {
					return "", err
				}
				return msg.Data, nil
			})
			step := DefineActivity("it_stats_step", func(ctx context.Context, _ string) (string, error) {
				return "ok", nil
			})
			stats := DefineWorkflow("it_history_stats", func(ctx *WorkflowContext, _ string) ([]HistoryStats, error) {
				first, err := GetHistoryStats(ctx)
				if err != nil {
					return nil, err
				}
				if _, err := step.Execute(ctx, ""); err != nil {
					return nil, err
				}
				second, err := GetHistoryStats(ctx)
				if err != nil {
					return nil, err
				}
				return []HistoryStats{first, second}, nil
			})
			child := DefineWorkflow("it_child", func(ctx *WorkflowContext, in string) (string, error) {
				if in == "fail" {
					return "", errors.New("child failed on purpose")
				}
				return "child:" + in, nil
			})
			parent := DefineWorkflow("it_parent", func(ctx *WorkflowContext, in string) (string, error) {
				out, err := ExecuteChild(ctx, child, in, WithChildInstanceID("it-child:"+in))
				if errors.Is(err, ErrChildWorkflowFailed) {
					var childErr *ChildWorkflowError
					if errors.As(err, &childErr) {
						return "failed: " + childErr.Message, nil
					}
				}
				return out, err
			})
			blocked := DefineWorkflow("it_blocked_child", func(ctx *WorkflowContext, _ string) (string, error) {
				if err := Subscribe(ctx, "it-never", ModeBroadcast); err != nil {
					return "", err
				}
				_, err := Receive[string](ctx, "it-never")
				return "", err
			})
			linker := DefineWorkflow("it_linking_parent", func(ctx *WorkflowContext, _ string) (string, error) {
				if _, err := StartChild(ctx, blocked, "", WithChildInstanceID("it-linked-child")); err != nil {
					return "", err
				}
				if err := Subscribe(ctx, "it-never", ModeBroadcast); err != nil {
					return "", err
				}
				_, err := Receive[string](ctx, "it-never")
				return "", err
			})
			sleeper := DefineWorkflow("it_sleep", func(ctx *WorkflowContext, _ string) (string, error) {
				if err := Sleep(ctx, 1200*time.Millisecond); err != nil {
					return "", err
				}
				return "awake", nil
			})
			timeout := DefineWorkflow("it_receive_timeout", func(ctx *WorkflowContext, _ string) (string, error) {
				if err := Subscribe(ctx, "it-quiet", ModeBroadcast); err != nil {
					return "", err
				}
				_, err := Receive[string](ctx, "it-quiet", WithReceiveTimeout(time.Second))
				var timeoutErr *ChannelMessageTimeoutError
				if errors.As(err, &timeoutErr) {
					return "timed out", nil
				}
				return "", err
			})
			counter := DefineWorkflow("it_recur", func(ctx *WorkflowContext, n int) (int, error) {
				if n < 3 {
					return Recur(ctx, n+1)
				}
				return n, nil
			})
			scheduled := DefineWorkflow("it_scheduled", func(ctx *WorkflowContext, in string) (string, error) {
				return "ran:" + in, nil
			})
			adder := DefineWorkflow("it_request_counter", func(ctx *WorkflowContext, _ string) (int, error) {
				total := 0
				for {
					req, err := ReceiveRequest[int](ctx, "add")
					if err != nil {
						return 0, err
					}
					if req.Data < 0 {
						if err := req.Reject(ctx, "negative"); err != nil {
							return 0, err
						}
						continue
					}
					total += req.Data
					if err := SetValue(ctx, "total", total); err != nil {
						return 0, err
					}
					if err := req.Respond(ctx, total); err != nil {
						return 0, err
					}
					if total >= 10 {
						return total, nil
					}
				}
			})
			echoer := DefineWorkflow("it_request_echo", func(ctx *WorkflowContext, _ string) (string, error) {
				for {
					req, err := ReceiveRequest[int](ctx, "echo")
					if err != nil {
						return "", err
					}
					if err := req.Respond(ctx, req.Data); err != nil {
						return "", err
					}
				}
			})
			RegisterWorkflow(app, echoer)
			RegisterWorkflow(app, scheduled)
			RegisterWorkflow(app, adder)
			RegisterWorkflow(app, sleeper)
			RegisterWorkflow(app, timeout)
			RegisterWorkflow(app, counter)
			RegisterWorkflow(app, waiter)
			RegisterWorkflow(app, listener)
			RegisterWorkflow(app, stats)
			RegisterWorkflow(app, child)
			RegisterWorkflow(app, parent)
			RegisterWorkflow(app, blocked)
			RegisterWorkflow(app, linker)
			require.NoError(t, app.Start(ctx))

			output := func(t *testing.T, id string, out any) {
				t.Helper()
				require.True(t, waitForStatus(t, ctx, app, id, storage.StatusCompleted, 20*time.Second), "instance %s did not complete", id)
				inst, err := app.Storage().GetInstance(ctx, id)
				require.NoError(t, err)
				require.NoError(t, json.Unmarshal(inst.OutputData, out))
			}

			t.Run("SendToWorkflow and PublishToChannel", func(t *testing.T) {
				id, err := StartWorkflow(ctx, app, waiter, "")
				require.NoError(t, err)
				require.True(t, waitForStatus(t, ctx, app, id, storage.StatusWaitingForMessage, 20*time.Second))
				require.NoError(t, SendToWorkflow(ctx, app, id, "approval", "yes"))
				var got string
				output(t, id, &got)
				require.Equal(t, "yes", got)

				id, err = StartWorkflow(ctx, app, listener, "")
				require.NoError(t, err)
				require.True(t, waitForStatus(t, ctx, app, id, storage.StatusWaitingForMessage, 20*time.Second))
				require.NoError(t, PublishToChannel(ctx, app, "it-news", "hello"))
				output(t, id, &got)
				require.Equal(t, "hello", got)
			})

			t.Run("GetHistoryStats", func(t *testing.T) {
				id, err := StartWorkflow(ctx, app, stats, "")
				require.NoError(t, err)
				var got []HistoryStats
				output(t, id, &got)
				require.Len(t, got, 2)
				require.Equal(t, 0, got[0].Events)
				require.Equal(t, 2, got[1].Events)
				require.Greater(t, got[1].Bytes, int64(0))
			})

			t.Run("ExecuteChild", func(t *testing.T) {
				id, err := StartWorkflow(ctx, app, parent, "x")
				require.NoError(t, err)
				var got string
				output(t, id, &got)
				require.Equal(t, "child:x", got)

				id, err = StartWorkflow(ctx, app, parent, "fail")
				require.NoError(t, err)
				output(t, id, &got)
				require.Equal(t, "failed: child failed on purpose", got)
			})

			t.Run("timers, receive timeouts and Recur need no sweep", func(t *testing.T) {
				started := time.Now()
				sleepID, err := StartWorkflow(ctx, app, sleeper, "")
				require.NoError(t, err)
				timeoutID, err := StartWorkflow(ctx, app, timeout, "")
				require.NoError(t, err)
				recurID, err := StartWorkflow(ctx, app, counter, 0)
				require.NoError(t, err)

				var got string
				output(t, sleepID, &got)
				require.Equal(t, "awake", got)
				output(t, timeoutID, &got)
				require.Equal(t, "timed out", got)
				var n int
				output(t, recurID, &n)
				require.Equal(t, 3, n)
				require.GreaterOrEqual(t, time.Since(started), 1200*time.Millisecond)
				require.Less(t, time.Since(started), 5*time.Second)
			})

			t.Run("schedules", func(t *testing.T) {
				require.NoError(t, CreateSchedule(ctx, app, Schedule{
					ID: "it-every", Workflow: "it_scheduled", Input: "x", Every: 2 * time.Second,
				}))
				require.ErrorIs(t, CreateSchedule(ctx, app, Schedule{
					ID: "it-every", Workflow: "it_scheduled", Every: time.Minute,
				}), ErrScheduleExists)

				var desc *ScheduleDescription
				require.Eventually(t, func() bool {
					d, err := DescribeSchedule(ctx, app, "it-every")
					if err != nil || len(d.Recent) == 0 {
						return false
					}
					desc = d
					return true
				}, 10*time.Second, 50*time.Millisecond, "the schedule started no run")
				var got string
				output(t, desc.Recent[0].InstanceID, &got)
				require.Equal(t, "ran:x", got)

				require.NoError(t, TriggerSchedule(ctx, app, "it-every"))
				require.Eventually(t, func() bool {
					d, err := DescribeSchedule(ctx, app, "it-every")
					if err != nil {
						return false
					}
					for _, run := range d.Recent {
						if run.Triggered {
							return true
						}
					}
					return false
				}, 10*time.Second, 50*time.Millisecond, "the trigger started no run")

				list, err := ListSchedules(ctx, app)
				require.NoError(t, err)
				require.Len(t, list, 1)
				require.NoError(t, DeleteSchedule(ctx, app, "it-every"))
				_, err = DescribeSchedule(ctx, app, "it-every")
				require.ErrorIs(t, err, ErrScheduleNotFound)
			})

			t.Run("requests and values", func(t *testing.T) {
				id, err := StartWorkflow(ctx, app, adder, "")
				require.NoError(t, err)
				total, err := Request[int, int](ctx, app, id, "add", 2)
				require.NoError(t, err)
				require.Equal(t, 2, total)

				_, err = Request[int, int](ctx, app, id, "add", -1)
				var rejected *RequestRejectedError
				require.ErrorAs(t, err, &rejected)
				require.Equal(t, "negative", rejected.Reason)

				value, found, err := GetValue[int](ctx, app, id, "total")
				require.NoError(t, err)
				require.True(t, found)
				require.Equal(t, 2, value)

				total, err = Request[int, int](ctx, app, id, "add", 8, WithRequestID("it-add-8"))
				require.NoError(t, err)
				require.Equal(t, 10, total)
				again, err := Request[int, int](ctx, app, id, "add", 8, WithRequestID("it-add-8"))
				require.NoError(t, err)
				require.Equal(t, 10, again)

				var n int
				output(t, id, &n)
				require.Equal(t, 10, n)

				// Requests sent as soon as the previous answer arrives reach
				// the workflow while it registers its next wait: none waits
				// for the requeue sweep, which is an hour away here.
				echo, err := StartWorkflow(ctx, app, echoer, "")
				require.NoError(t, err)
				for i := 0; i < 20; i++ {
					reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
					got, err := Request[int, int](reqCtx, app, echo, "echo", i)
					cancel()
					require.NoError(t, err, "request %d", i)
					require.Equal(t, i, got)
				}
			})

			t.Run("a linked child is cancelled with its parent", func(t *testing.T) {
				id, err := StartWorkflow(ctx, app, linker, "")
				require.NoError(t, err)
				require.True(t, waitForStatus(t, ctx, app, id, storage.StatusWaitingForMessage, 20*time.Second))
				require.True(t, waitForStatus(t, ctx, app, "it-linked-child", storage.StatusWaitingForMessage, 20*time.Second))
				require.NoError(t, CancelWorkflow(ctx, app, id, "test"))
				require.True(t, waitForStatus(t, ctx, app, "it-linked-child", storage.StatusCancelled, 20*time.Second))
			})
		})
	}
}
