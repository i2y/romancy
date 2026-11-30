package romancy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/i2y/romancy/hooks"
	"github.com/i2y/romancy/internal/replay"
	"github.com/i2y/romancy/internal/storage"
)

// patchWorkflowCode is the package-level deployment switch the patching
// workflows read: storing a new value simulates deploying new workflow code
// while their instances are running.
var patchWorkflowCode sync.Map

func patchTestKey(t *testing.T) string {
	t.Helper()
	return strings.NewReplacer("/", "-", " ", "-").Replace(t.Name())
}

func patchCodeVersion(key string) string {
	if version, ok := patchWorkflowCode.Load(key); ok {
		return version.(string)
	}
	return "old"
}

func setPatchCodeVersion(t *testing.T, key, version string) {
	t.Helper()
	patchWorkflowCode.Store(key, version)
}

func initPatchCodeVersion(t *testing.T, key, version string) {
	t.Helper()
	patchWorkflowCode.Store(key, version)
	t.Cleanup(func() { patchWorkflowCode.Delete(key) })
}

func patchHistoryEvents(t *testing.T, app *App, instanceID string) []*storage.HistoryEvent {
	t.Helper()
	events, _, err := app.Storage().GetHistoryPaginated(context.Background(), instanceID, 0, 1000)
	require.NoError(t, err)
	return events
}

func patchMarkerCount(t *testing.T, app *App, instanceID, patchID string) int {
	t.Helper()
	count := 0
	for _, event := range patchHistoryEvents(t, app, instanceID) {
		if event.EventType != storage.HistoryPatchMarker {
			continue
		}
		if patchID == "" || event.ActivityID == replay.PatchMarkerActivityPrefix+patchID {
			count++
		}
	}
	return count
}

func patchMarkerCountQuiet(app *App, instanceID, patchID string) int {
	events, _, err := app.Storage().GetHistoryPaginated(context.Background(), instanceID, 0, 1000)
	if err != nil {
		return -1
	}
	count := 0
	for _, event := range events {
		if event.EventType != storage.HistoryPatchMarker {
			continue
		}
		if patchID == "" || event.ActivityID == replay.PatchMarkerActivityPrefix+patchID {
			count++
		}
	}
	return count
}

func waitForPatchMarkerCount(t *testing.T, app *App, instanceID, patchID string, want int) {
	t.Helper()
	require.Eventually(t, func() bool {
		return patchMarkerCountQuiet(app, instanceID, patchID) == want
	}, 2*time.Second, 10*time.Millisecond, "patch marker count for %q did not become %d", patchID, want)
}

func patchOutputString(t *testing.T, instance *storage.WorkflowInstance) string {
	t.Helper()
	var out string
	require.NoError(t, json.Unmarshal(instance.OutputData, &out))
	return out
}

func patchMarkerEvent(t *testing.T, rowID int64, patchID string) *storage.HistoryEvent {
	t.Helper()
	data, err := json.Marshal(map[string]string{"patch_id": patchID})
	require.NoError(t, err)
	return &storage.HistoryEvent{
		ID:         rowID,
		ActivityID: replay.PatchMarkerActivityPrefix + patchID,
		EventType:  storage.HistoryPatchMarker,
		EventData:  data,
		DataType:   "json",
	}
}

func TestPatchNewInstanceMarkerAndReplay(t *testing.T) {
	app, cleanup := startTimingTestApp(t)
	defer cleanup()
	ctx := context.Background()
	key := patchTestKey(t)
	initPatchCodeVersion(t, key, "new")
	patchID := "new-instance"

	var newRuns, oldRuns atomic.Int32
	newBranch := DefineActivity("patch1_new_"+key, func(context.Context, string) (string, error) {
		newRuns.Add(1)
		return "new", nil
	})
	oldBranch := DefineActivity("patch1_old_"+key, func(context.Context, string) (string, error) {
		oldRuns.Add(1)
		return "old", nil
	})
	channel := "patch1-resume"
	wf := DefineWorkflow("patch1_wf_"+key, func(ctx *WorkflowContext, _ string) (string, error) {
		branch := "old"
		if patchCodeVersion(key) == "new" && Patched(ctx, patchID) {
			branch = "new"
			if _, err := newBranch.Execute(ctx, "x"); err != nil {
				return "", err
			}
		} else {
			if _, err := oldBranch.Execute(ctx, "x"); err != nil {
				return "", err
			}
		}
		if err := Subscribe(ctx, channel, ModeDirect); err != nil {
			return "", err
		}
		msg, err := Receive[string](ctx, channel)
		if err != nil {
			return "", err
		}
		return branch + ":" + msg.Data, nil
	})
	RegisterWorkflow(app, wf)

	id, err := StartWorkflow(ctx, app, wf, "input")
	require.NoError(t, err)
	require.True(t, waitForStatus(t, ctx, app, id, storage.StatusWaitingForMessage, 3*time.Second), "instance did not suspend")
	require.Equal(t, int32(1), newRuns.Load())
	require.Equal(t, int32(0), oldRuns.Load())
	require.Equal(t, 1, patchMarkerCount(t, app, id, patchID))

	var marker *storage.HistoryEvent
	for _, event := range patchHistoryEvents(t, app, id) {
		if event.EventType == storage.HistoryPatchMarker {
			marker = event
		}
	}
	require.NotNil(t, marker)
	require.Equal(t, replay.PatchMarkerActivityPrefix+patchID, marker.ActivityID)
	require.Equal(t, "json", marker.DataType)
	require.JSONEq(t, `{"patch_id":"new-instance"}`, string(marker.EventData))

	require.NoError(t, SendToWorkflow(ctx, app, id, channel, "go"))
	instance := completedInstance(t, ctx, app, id, 3*time.Second)
	require.Equal(t, "new:go", patchOutputString(t, instance))
	require.Equal(t, int32(1), newRuns.Load(), "the patched activity ran again instead of replaying")
	require.Equal(t, int32(0), oldRuns.Load())
	require.Equal(t, 1, patchMarkerCount(t, app, id, patchID), "the replay wrote a second marker")
}

func TestPatchOldInstancePastCallKeepsOldBranch(t *testing.T) {
	app, cleanup := startTimingTestApp(t)
	defer cleanup()
	ctx := context.Background()
	key := patchTestKey(t)
	initPatchCodeVersion(t, key, "old")
	patchID := "past-call"

	var aRuns, bRuns, cRuns atomic.Int32
	activityA := DefineActivity("patch2_a_"+key, func(context.Context, string) (string, error) {
		aRuns.Add(1)
		return "a", nil
	})
	activityB := DefineActivity("patch2_b_"+key, func(context.Context, string) (string, error) {
		bRuns.Add(1)
		return "b", nil
	})
	activityC := DefineActivity("patch2_c_"+key, func(context.Context, string) (string, error) {
		cRuns.Add(1)
		return "c", nil
	})
	channel := "patch2-resume"
	wf := DefineWorkflow("patch2_wf_"+key, func(ctx *WorkflowContext, _ string) (string, error) {
		if _, err := activityA.Execute(ctx, "x"); err != nil {
			return "", err
		}
		if patchCodeVersion(key) == "new" && Patched(ctx, patchID) {
			if _, err := activityC.Execute(ctx, "x"); err != nil {
				return "", err
			}
		}
		if _, err := activityB.Execute(ctx, "x"); err != nil {
			return "", err
		}
		if err := Subscribe(ctx, channel, ModeDirect); err != nil {
			return "", err
		}
		msg, err := Receive[string](ctx, channel)
		if err != nil {
			return "", err
		}
		return "done:" + msg.Data, nil
	})
	RegisterWorkflow(app, wf)

	id, err := StartWorkflow(ctx, app, wf, "input")
	require.NoError(t, err)
	require.True(t, waitForStatus(t, ctx, app, id, storage.StatusWaitingForMessage, 3*time.Second), "instance did not suspend")
	require.Equal(t, int32(1), aRuns.Load())
	require.Equal(t, int32(1), bRuns.Load())

	setPatchCodeVersion(t, key, "new")
	require.NoError(t, SendToWorkflow(ctx, app, id, channel, "resume"))
	instance := completedInstance(t, ctx, app, id, 3*time.Second)
	require.Equal(t, "done:resume", patchOutputString(t, instance))
	require.Equal(t, int32(1), aRuns.Load(), "A was re-run during replay")
	require.Equal(t, int32(1), bRuns.Load(), "B was re-run during replay")
	require.Equal(t, int32(0), cRuns.Load(), "the new branch ran for an instance already past the patch")
	require.Equal(t, 0, patchMarkerCount(t, app, id, patchID), "a marker was written for the old branch")
}

func TestPatchOldInstanceStoppedBeforeCallSeesFutureHistory(t *testing.T) {
	app, cleanup := startTimingTestApp(t)
	defer cleanup()
	ctx := context.Background()
	key := patchTestKey(t)
	initPatchCodeVersion(t, key, "old")
	patchID := "before-receive"

	var aRuns, cRuns, dRuns atomic.Int32
	activityA := DefineActivity("patch3_a_"+key, func(context.Context, string) (string, error) {
		aRuns.Add(1)
		return "a", nil
	})
	activityC := DefineActivity("patch3_c_"+key, func(context.Context, string) (string, error) {
		cRuns.Add(1)
		return "c", nil
	})
	activityD := DefineActivity("patch3_d_"+key, func(context.Context, string) (string, error) {
		dRuns.Add(1)
		return "d", nil
	})
	channel := "patch3-resume"
	wf := DefineWorkflow("patch3_wf_"+key, func(ctx *WorkflowContext, _ string) (string, error) {
		if _, err := activityA.Execute(ctx, "x"); err != nil {
			return "", err
		}
		if patchCodeVersion(key) == "new" && Patched(ctx, patchID) {
			if _, err := activityC.Execute(ctx, "x"); err != nil {
				return "", err
			}
		}
		if err := Subscribe(ctx, channel, ModeDirect); err != nil {
			return "", err
		}
		if _, err := Receive[string](ctx, channel); err != nil {
			return "", err
		}
		if _, err := activityD.Execute(ctx, "x"); err != nil {
			return "", err
		}
		return "done", nil
	})
	RegisterWorkflow(app, wf)

	id, err := StartWorkflow(ctx, app, wf, "input")
	require.NoError(t, err)
	require.True(t, waitForStatus(t, ctx, app, id, storage.StatusWaitingForMessage, 3*time.Second), "instance did not suspend")
	require.Equal(t, int32(1), aRuns.Load())

	setPatchCodeVersion(t, key, "new")
	require.NoError(t, SendToWorkflow(ctx, app, id, channel, "resume"))
	instance := completedInstance(t, ctx, app, id, 3*time.Second)
	require.Equal(t, "done", patchOutputString(t, instance))
	require.Equal(t, int32(1), aRuns.Load(), "A was re-run during replay")
	require.Equal(t, int32(0), cRuns.Load(), "the new branch ran although the message after the patch point was already recorded")
	require.Equal(t, int32(1), dRuns.Load(), "D did not run after the replayed receive")
	require.Equal(t, 0, patchMarkerCount(t, app, id, patchID))
}

func TestPatchMemoSameIDOneMarker(t *testing.T) {
	app, cleanup := startTimingTestApp(t)
	defer cleanup()
	ctx := context.Background()
	key := patchTestKey(t)
	patchID := "memo"

	var newRuns, oldRuns atomic.Int32
	newBranch := DefineActivity("patch4_new_"+key, func(context.Context, string) (string, error) {
		newRuns.Add(1)
		return "new", nil
	})
	oldBranch := DefineActivity("patch4_old_"+key, func(context.Context, string) (string, error) {
		oldRuns.Add(1)
		return "old", nil
	})
	wf := DefineWorkflow("patch4_wf_"+key, func(ctx *WorkflowContext, _ string) (string, error) {
		first := Patched(ctx, patchID)
		second := Patched(ctx, patchID)
		if first != second {
			return "", fmt.Errorf("same patch ID answered %t and then %t", first, second)
		}
		if first {
			if _, err := newBranch.Execute(ctx, "x"); err != nil {
				return "", err
			}
		} else {
			if _, err := oldBranch.Execute(ctx, "x"); err != nil {
				return "", err
			}
		}
		return fmt.Sprintf("%t/%t", first, second), nil
	})
	RegisterWorkflow(app, wf)

	id, err := StartWorkflow(ctx, app, wf, "input")
	require.NoError(t, err)
	instance := completedInstance(t, ctx, app, id, 3*time.Second)
	require.Equal(t, "true/true", patchOutputString(t, instance))
	require.Equal(t, int32(1), newRuns.Load())
	require.Equal(t, int32(0), oldRuns.Load())
	require.Equal(t, 1, patchMarkerCount(t, app, id, patchID))
}

func TestPatchRemovedMarkerDoesNotAnswerForNewPatch(t *testing.T) {
	app, cleanup := startTimingTestApp(t)
	defer cleanup()
	ctx := context.Background()
	key := patchTestKey(t)
	initPatchCodeVersion(t, key, "v1")

	var aRuns, cRuns, oldRuns atomic.Int32
	activityA := DefineActivity("patch5_a_"+key, func(context.Context, string) (string, error) {
		aRuns.Add(1)
		return "a", nil
	})
	activityC := DefineActivity("patch5_c_"+key, func(context.Context, string) (string, error) {
		cRuns.Add(1)
		return "c", nil
	})
	oldBranch := DefineActivity("patch5_old_"+key, func(context.Context, string) (string, error) {
		oldRuns.Add(1)
		return "old", nil
	})
	channel := "patch5-resume"
	wf := DefineWorkflow("patch5_wf_"+key, func(ctx *WorkflowContext, _ string) (string, error) {
		if _, err := activityA.Execute(ctx, "x"); err != nil {
			return "", err
		}
		version := patchCodeVersion(key)
		if version == "v1" {
			if !Patched(ctx, "p1") {
				return "", errors.New("p1 did not answer true on its first run")
			}
		}
		if err := Subscribe(ctx, channel, ModeDirect); err != nil {
			return "", err
		}
		msg, err := Receive[string](ctx, channel)
		if err != nil {
			return "", err
		}
		if version == "v2" {
			branch := "old"
			if Patched(ctx, "p2") {
				branch = "new"
				if _, err := activityC.Execute(ctx, "x"); err != nil {
					return "", err
				}
			} else {
				if _, err := oldBranch.Execute(ctx, "x"); err != nil {
					return "", err
				}
			}
			return branch + ":" + msg.Data, nil
		}
		return "unexpected", nil
	})
	RegisterWorkflow(app, wf)

	id, err := StartWorkflow(ctx, app, wf, "input")
	require.NoError(t, err)
	require.True(t, waitForStatus(t, ctx, app, id, storage.StatusWaitingForMessage, 3*time.Second), "instance did not suspend")
	require.Equal(t, 1, patchMarkerCount(t, app, id, "p1"))

	setPatchCodeVersion(t, key, "v2")
	require.NoError(t, SendToWorkflow(ctx, app, id, channel, "resume"))
	instance := completedInstance(t, ctx, app, id, 3*time.Second)
	require.Equal(t, "new:resume", patchOutputString(t, instance))
	require.Equal(t, int32(1), aRuns.Load(), "A was re-run during replay")
	require.Equal(t, int32(1), cRuns.Load(), "p2 did not take its new branch after all recorded history")
	require.Equal(t, int32(0), oldRuns.Load())
	require.Equal(t, 1, patchMarkerCount(t, app, id, "p1"))
	require.Equal(t, 1, patchMarkerCount(t, app, id, "p2"))
}

func TestPatchDecisionTable(t *testing.T) {
	tests := []struct {
		name       string
		setup      func(*replay.PatchHistory)
		hits       []string
		patchID    string
		wantAnswer bool
		wantWrite  bool
	}{
		{
			name:       "no history answers true and writes the marker",
			patchID:    "p",
			wantAnswer: true,
			wantWrite:  true,
		},
		{
			name: "a recorded entry after replayedSeq answers false",
			setup: func(h *replay.PatchHistory) {
				h.NoteRecorded("a", 10)
			},
			patchID:    "p",
			wantAnswer: false,
			wantWrite:  false,
		},
		{
			name: "an unread entry before replayedSeq does not answer false",
			setup: func(h *replay.PatchHistory) {
				h.NoteRecorded("removed-call", 3)
				h.NoteRecorded("current", 5)
			},
			hits:       []string{"current"},
			patchID:    "p",
			wantAnswer: true,
			wantWrite:  true,
		},
		{
			name: "the same marker answers true without another write",
			setup: func(h *replay.PatchHistory) {
				h.NoteRecorded("a", 10)
				h.NoteMarker(patchMarkerEvent(t, 11, "p"))
			},
			patchID:    "p",
			wantAnswer: true,
			wantWrite:  false,
		},
		{
			name: "another patch's marker does not answer for this one",
			setup: func(h *replay.PatchHistory) {
				h.NoteMarker(patchMarkerEvent(t, 1, "other"))
			},
			patchID:    "p",
			wantAnswer: true,
			wantWrite:  true,
		},
		{
			name: "markers do not count in maxRecordedSeq",
			setup: func(h *replay.PatchHistory) {
				h.NoteRecorded("a", 1)
				h.NoteMarker(patchMarkerEvent(t, 2, "old"))
			},
			hits:       []string{"a"},
			patchID:    "p",
			wantAnswer: true,
			wantWrite:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			history := replay.NewPatchHistory()
			if tt.setup != nil {
				tsetup := tt.setup
				tsetup(history)
			}
			decider := replay.NewPatchDecider(history)
			for _, hit := range tt.hits {
				decider.NoteCacheHit(hit)
			}
			answer, write := decider.Decide(tt.patchID)
			require.Equal(t, tt.wantAnswer, answer)
			require.Equal(t, tt.wantWrite, write)
		})
	}

	t.Run("markers leave maxRecordedSeq unchanged", func(t *testing.T) {
		history := replay.NewPatchHistory()
		history.NoteRecorded("a", 1)
		history.NoteMarker(patchMarkerEvent(t, 2, "p"))
		require.Equal(t, int64(1), history.MaxRecordedSeq())
	})

	t.Run("memo does not ask for a second marker", func(t *testing.T) {
		decider := replay.NewPatchDecider(replay.NewPatchHistory())
		answer, write := decider.Decide("p")
		require.True(t, answer)
		require.True(t, write)
		answer, write = decider.Decide("p")
		require.True(t, answer)
		require.False(t, write)
	})

	t.Run("memo keeps the first answer after replay advances", func(t *testing.T) {
		history := replay.NewPatchHistory()
		history.NoteRecorded("a", 1)
		history.NoteRecorded("b", 2)
		decider := replay.NewPatchDecider(history)
		decider.NoteCacheHit("a")
		answer, write := decider.Decide("p")
		require.False(t, answer)
		require.False(t, write)
		decider.NoteCacheHit("b")
		answer, write = decider.Decide("p")
		require.False(t, answer, "the second answer changed although the run had already answered")
		require.False(t, write)
	})
}

func TestPatchInsideActivityAnswersTrueWithoutMarker(t *testing.T) {
	app, cleanup := startTimingTestApp(t)
	defer cleanup()
	ctx := context.Background()
	key := patchTestKey(t)
	patchID := "inside-activity"

	probe := DefineActivity("patch7_probe_"+key, func(ctx context.Context, _ string) (bool, error) {
		wfCtx := GetWorkflowContext(ctx)
		if wfCtx == nil {
			return false, errors.New("workflow context not available in activity")
		}
		return Patched(wfCtx, patchID), nil
	})
	wf := DefineWorkflow("patch7_wf_"+key, func(ctx *WorkflowContext, _ string) (string, error) {
		answer, err := probe.Execute(ctx, "x")
		if err != nil {
			return "", err
		}
		if !answer {
			return "", errors.New("Patched answered false inside an activity")
		}
		return "done", nil
	})
	RegisterWorkflow(app, wf)

	id, err := StartWorkflow(ctx, app, wf, "input")
	require.NoError(t, err)
	instance := completedInstance(t, ctx, app, id, 3*time.Second)
	require.Equal(t, "done", patchOutputString(t, instance))
	require.Equal(t, 0, patchMarkerCount(t, app, id, patchID), "an activity body wrote a patch marker")
}

type patchRecurInput struct {
	Iteration int    `json:"iteration"`
	Branch    string `json:"branch"`
}

func TestPatchRecurStartsFresh(t *testing.T) {
	app, cleanup := startTimingTestApp(t)
	defer cleanup()
	ctx := context.Background()
	key := patchTestKey(t)
	initPatchCodeVersion(t, key, "old")
	patchID := "recur-patch"

	var aRuns, oldRuns, nextRuns atomic.Int32
	activityA := DefineActivity("patch8_a_"+key, func(context.Context, string) (string, error) {
		aRuns.Add(1)
		return "a", nil
	})
	oldBranch := DefineActivity("patch8_old_"+key, func(context.Context, string) (string, error) {
		oldRuns.Add(1)
		return "old", nil
	})
	nextIteration := DefineActivity("patch8_next_"+key, func(context.Context, string) (string, error) {
		nextRuns.Add(1)
		return "next", nil
	})
	channel := "patch8-resume"
	wf := DefineWorkflow("patch8_wf_"+key, func(ctx *WorkflowContext, in patchRecurInput) (string, error) {
		if in.Iteration > 0 {
			if !Patched(ctx, patchID) {
				return "false:" + in.Branch, nil
			}
			if _, err := nextIteration.Execute(ctx, "x"); err != nil {
				return "", err
			}
			return "true:" + in.Branch, nil
		}

		if _, err := activityA.Execute(ctx, "x"); err != nil {
			return "", err
		}
		branch := "none"
		if patchCodeVersion(key) == "new" {
			if Patched(ctx, patchID) {
				branch = "new"
			} else {
				branch = "old"
				if _, err := oldBranch.Execute(ctx, "x"); err != nil {
					return "", err
				}
			}
		}
		if err := Subscribe(ctx, channel, ModeDirect); err != nil {
			return "", err
		}
		if _, err := Receive[string](ctx, channel); err != nil {
			return "", err
		}
		_, err := Recur(ctx, patchRecurInput{Iteration: in.Iteration + 1, Branch: branch})
		return "", err
	})
	RegisterWorkflow(app, wf)

	id, err := StartWorkflow(ctx, app, wf, patchRecurInput{})
	require.NoError(t, err)
	require.True(t, waitForStatus(t, ctx, app, id, storage.StatusWaitingForMessage, 3*time.Second), "instance did not suspend")

	setPatchCodeVersion(t, key, "new")
	require.NoError(t, SendToWorkflow(ctx, app, id, channel, "resume"))
	instance := completedInstance(t, ctx, app, id, 5*time.Second)
	require.Equal(t, "true:old", patchOutputString(t, instance))
	require.Equal(t, int32(1), aRuns.Load(), "A was re-run during replay")
	require.Equal(t, int32(1), oldRuns.Load(), "the first iteration did not keep the old branch")
	require.Equal(t, int32(1), nextRuns.Load(), "the next iteration did not take the new branch")
	require.Equal(t, 1, patchMarkerCount(t, app, id, patchID))
}

type patchMarkerFailStorage struct {
	storage.Storage
	err error
}

func (s *patchMarkerFailStorage) AppendHistoryIfLocked(ctx context.Context, event *storage.HistoryEvent, workerID string) error {
	if event.EventType == storage.HistoryPatchMarker {
		return s.err
	}
	return s.Storage.AppendHistoryIfLocked(ctx, event, workerID)
}

func TestPatchMarkerAppendFailureAbortsRun(t *testing.T) {
	ctx := context.Background()
	store := &patchMarkerFailStorage{
		Storage: newAbortTestStore(t, "patch-append-failure"),
		err:     errors.New("append failed"),
	}
	engine := replay.NewEngine(store, &hooks.NoOpHooks{}, "worker-1")

	var answer, memoAnswer bool
	runner := func(execCtx *replay.ExecutionContext) (any, error) {
		wfCtx := NewWorkflowContextFromExecution(execCtx)
		answer = Patched(wfCtx, "append-fails")
		memoAnswer = Patched(wfCtx, "append-fails")
		return "success the engine must discard", nil
	}
	err := engine.StartWorkflow(ctx, "patch-append-failure", "patch_append_failure", nil, runner)
	require.Error(t, err)
	require.ErrorIs(t, err, ErrRunAborted)
	require.ErrorIs(t, err, store.err)
	require.True(t, answer, "Patched still answers true when its marker append fails")
	require.True(t, memoAnswer, "the same call in the aborted run returns the memoized answer")

	instance, err := store.GetInstance(ctx, "patch-append-failure")
	require.NoError(t, err)
	require.Equal(t, storage.StatusRunning, instance.Status)
	require.Empty(t, instance.OutputData)
	require.Empty(t, patchHistoryEvents(t, &App{storage: store}, "patch-append-failure"))
}

func TestPatchWithoutEngineAnswersTrue(t *testing.T) {
	wfCtx := NewWorkflowContext(context.Background(), "bare", "worker", "bare", nil, false)
	require.True(t, Patched(wfCtx, "bare-context"))
	require.True(t, Patched(wfCtx, ""), "the no-engine case answers true before workflow validation")
}

func TestPatchInvalidIDAbortsRun(t *testing.T) {
	tests := []struct {
		name string
		id   string
	}{
		{name: "empty", id: ""},
		{name: "too long", id: strings.Repeat("x", maxPatchIDBytes+1)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app, cleanup := startTimingTestApp(t)
			defer cleanup()
			ctx := context.Background()
			key := patchTestKey(t)

			var runs atomic.Int32
			wf := DefineWorkflow("patch9_wf_"+key, func(ctx *WorkflowContext, _ string) (string, error) {
				runs.Add(1)
				if Patched(ctx, tt.id) {
					return "new", nil
				}
				return "old", nil
			})
			RegisterWorkflow(app, wf)

			id, err := StartWorkflow(ctx, app, wf, "input")
			require.NoError(t, err)
			require.Eventually(t, func() bool { return runs.Load() > 0 }, time.Second, 10*time.Millisecond, "the workflow did not start")
			time.Sleep(150 * time.Millisecond)

			instance, err := app.Storage().GetInstance(ctx, id)
			require.NoError(t, err)
			require.NotNil(t, instance)
			require.Equal(t, storage.StatusRunning, instance.Status, "an invalid patch ID completed or failed the instance")
			require.Empty(t, instance.OutputData, "an invalid patch ID committed workflow output")
			require.Equal(t, 0, patchMarkerCount(t, app, id, ""), "an invalid patch ID wrote a marker")
		})
	}
}
