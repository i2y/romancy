package romancy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/i2y/romancy/internal/storage"
	"github.com/i2y/romancy/retry"
)

func TestSetValueAndGetValueAcrossStates(t *testing.T) {
	app, cleanup := startChildrenTestApp(t)
	defer cleanup()
	ctx := context.Background()

	wf := DefineWorkflow("values_set_twice", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		if err := SetValue(ctx, "progress", "first"); err != nil {
			return "", err
		}
		if err := Subscribe(ctx, "values.release", ModeDirect); err != nil {
			return "", err
		}
		if _, err := Receive[string](ctx, "values.release"); err != nil {
			return "", err
		}
		if err := SetValue(ctx, "progress", "second"); err != nil {
			return "", err
		}
		return "done", nil
	})
	RegisterWorkflow(app, wf)
	id, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		value, ok, err := GetValue[string](ctx, app, id, "progress")
		return err == nil && ok && value == "first"
	}, 2*time.Second, 10*time.Millisecond, "the first value was not readable while the workflow waited")

	require.NoError(t, SendToWorkflow(ctx, app, id, "values.release", "go"))
	requireStatus(t, app, id, storage.StatusCompleted)

	value, ok, err := GetValue[string](ctx, app, id, "progress")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "second", value)
}

func TestSetValueReplayDoesNotWriteAgain(t *testing.T) {
	app, cleanup := startChildrenTestApp(t)
	defer cleanup()
	ctx := context.Background()

	wf := DefineWorkflow("values_replay_write_once", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		if err := SetValue(ctx, "progress", "written"); err != nil {
			return "", err
		}
		if err := Subscribe(ctx, "values.replay.release", ModeDirect); err != nil {
			return "", err
		}
		if _, err := Receive[string](ctx, "values.replay.release"); err != nil {
			return "", err
		}
		return "done", nil
	})
	RegisterWorkflow(app, wf)
	id, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)

	path := fmt.Sprintf("/actor/%s/.romancy/values/%s", id, "progress")
	require.Eventually(t, func() bool {
		obj, err := app.Storage().FSGet(ctx, path)
		return err == nil && obj != nil && obj.Version == 1
	}, 2*time.Second, 10*time.Millisecond, "the value was not written")

	require.NoError(t, SendToWorkflow(ctx, app, id, "values.replay.release", "go"))
	requireStatus(t, app, id, storage.StatusCompleted)

	obj, err := app.Storage().FSGet(ctx, path)
	require.NoError(t, err)
	require.NotNil(t, obj)
	require.Equal(t, int64(1), obj.Version, "the replay wrote the value again")
}

func TestSetValueSurvivesRecur(t *testing.T) {
	app, cleanup := startChildrenTestApp(t)
	defer cleanup()
	ctx := context.Background()

	wf := DefineWorkflow("values_recur_carry", func(ctx *WorkflowContext, iteration int) (string, error) {
		if iteration == 0 {
			if err := SetValue(ctx, "carried", "across-recur"); err != nil {
				return "", err
			}
			_, err := Recur(ctx, 1)
			return "", err
		}
		if err := Subscribe(ctx, "values.recur.release", ModeDirect); err != nil {
			return "", err
		}
		_, err := Receive[string](ctx, "values.recur.release")
		return "done", err
	})
	RegisterWorkflow(app, wf)
	id, err := StartWorkflow(ctx, app, wf, 0)
	require.NoError(t, err)

	requireStatus(t, app, id, storage.StatusWaitingForMessage)
	value, ok, err := GetValue[string](ctx, app, id, "carried")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "across-recur", value)

	require.NoError(t, SendToWorkflow(ctx, app, id, "values.recur.release", "go"))
	requireStatus(t, app, id, storage.StatusCompleted)
}

func TestSetValueInsideActivityRollsBack(t *testing.T) {
	app, cleanup := startChildrenTestApp(t)
	defer cleanup()
	ctx := context.Background()

	setThenFail := DefineActivity("values_activity_set_then_fail", func(ctx context.Context, _ struct{}) (bool, error) {
		wfCtx := GetWorkflowContext(ctx)
		if wfCtx == nil {
			return false, errors.New("workflow context not available")
		}
		if err := SetValue(wfCtx, "activity", "written"); err != nil {
			return false, err
		}
		return false, errors.New("fail after setting the value")
	}, WithRetryPolicy[struct{}, bool](retry.NoRetry()))
	wf := DefineWorkflow("values_activity_rollback", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		_, err := setThenFail.Execute(ctx, struct{}{})
		if err == nil {
			return "", errors.New("the activity unexpectedly succeeded")
		}
		return "", err
	})
	RegisterWorkflow(app, wf)
	id, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	requireStatus(t, app, id, storage.StatusFailed)

	_, ok, err := GetValue[string](ctx, app, id, "activity")
	require.NoError(t, err)
	require.False(t, ok, "the value survived the activity's rollback")
}

func TestSetValueInvalidArgumentsAreRecorded(t *testing.T) {
	app, cleanup := startChildrenTestApp(t)
	defer cleanup()
	ctx := context.Background()

	wf := DefineWorkflow("values_invalid_arguments", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		if err := SetValue(ctx, "bad/key", "x"); !errors.Is(err, ErrInvalidArgument) {
			return "", fmt.Errorf("a key with a slash: %w", err)
		}
		if err := SetValue(ctx, "unserializable", func() {}); !errors.Is(err, ErrInvalidArgument) {
			return "", fmt.Errorf("an unserializable value: %w", err)
		}
		return "invalid-ok", nil
	})
	RegisterWorkflow(app, wf)
	id, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	requireStatus(t, app, id, storage.StatusCompleted)
	result, err := GetWorkflowResult[string](ctx, app, id)
	require.NoError(t, err)
	require.Equal(t, "invalid-ok", result.Output)
}

func TestGetValueErrors(t *testing.T) {
	app, cleanup := startChildrenTestApp(t)
	defer cleanup()
	ctx := context.Background()

	wf := DefineWorkflow("values_get_errors", func(ctx *WorkflowContext, _ struct{}) (string, error) {
		if err := SetValue(ctx, "string-value", "text"); err != nil {
			return "", err
		}
		if err := Subscribe(ctx, "values.errors.release", ModeDirect); err != nil {
			return "", err
		}
		_, err := Receive[string](ctx, "values.errors.release")
		return "done", err
	})
	RegisterWorkflow(app, wf)
	id, err := StartWorkflow(ctx, app, wf, struct{}{})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		_, ok, err := GetValue[string](ctx, app, id, "string-value")
		return err == nil && ok
	}, 2*time.Second, 10*time.Millisecond)

	_, ok, err := GetValue[string](ctx, app, id, "never-set")
	require.NoError(t, err)
	require.False(t, ok)

	_, _, err = GetValue[string](ctx, app, "missing.values", "string-value")
	var notFound *WorkflowNotFoundError
	require.ErrorAs(t, err, &notFound)
	require.Equal(t, "missing.values", notFound.InstanceID)

	_, _, err = GetValue[string](ctx, app, "", "string-value")
	require.ErrorIs(t, err, ErrInvalidArgument)
	for _, key := range []string{"", "bad/key", strings.Repeat("x", 201)} {
		_, _, err = GetValue[string](ctx, app, id, key)
		require.ErrorIs(t, err, ErrInvalidArgument, "key %q", key)
	}

	_, _, err = GetValue[int](ctx, app, id, "string-value")
	require.Error(t, err, "a string value decoded into an int")
}

func TestGetValueAppNotRunning(t *testing.T) {
	app, cleanup := createTestApp(t)
	defer cleanup()
	ctx := context.Background()

	_, _, err := GetValue[string](ctx, app, "missing", "key")
	require.ErrorIs(t, err, ErrAppNotRunning)

	require.NoError(t, app.Start(ctx))
	require.NoError(t, app.Shutdown(ctx))
	_, _, err = GetValue[string](ctx, app, "missing", "key")
	require.ErrorIs(t, err, ErrAppNotRunning)
}
