package romancy

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// Values are small pieces of workflow state published for code outside the
// workflow: progress, a human-readable status, or anything an operator or a
// UI reads. They live in the instance's actor filesystem, so they survive a
// Recur and remain readable after the instance ends.

// valuePath is the actor-FS path of the value instanceID publishes under key.
func valuePath(instanceID, key string) string {
	return fmt.Sprintf("/actor/%s/.romancy/values/%s", instanceID, key)
}

// validateValueKey rejects the keys that cannot name one value file.
func validateValueKey(key string) error {
	if key == "" {
		return fmt.Errorf("%w: empty value key", ErrInvalidArgument)
	}
	if len(key) > 200 {
		return fmt.Errorf("%w: value key is %d bytes, more than 200", ErrInvalidArgument, len(key))
	}
	if strings.Contains(key, "/") {
		return fmt.Errorf("%w: value key %q contains '/'", ErrInvalidArgument, key)
	}
	return nil
}

// SetValue publishes value under key for code outside the workflow, which reads it with GetValue.
// From workflow code it is a recorded step: a replay does not write again. Inside an activity body
// it is part of the activity's transaction. The latest value is kept, across Recur and after the
// instance ends.
func SetValue[T any](ctx *WorkflowContext, key string, value T) error {
	return runEffectErr(ctx, "romancy.set_value", func(tx *WorkflowContext) error {
		if err := validateValueKey(key); err != nil {
			return err
		}
		data, err := json.Marshal(value)
		if err != nil {
			return fmt.Errorf("%w: failed to serialize value for key %q: %w", ErrInvalidArgument, key, err)
		}
		s := tx.Storage()
		if s == nil {
			return fmt.Errorf("storage not available")
		}
		path := valuePath(tx.InstanceID(), key)
		object, err := s.FSGet(tx.Context(), path)
		if err != nil {
			return fmt.Errorf("failed to read value %q: %w", key, err)
		}
		var version int64
		if object != nil {
			version = object.Version
		}
		if err := s.FSPut(tx.Context(), path, data, tx.InstanceID(), version); err != nil {
			return fmt.Errorf("failed to store value %q: %w", key, err)
		}
		return nil
	})
}

// GetValue returns the latest value instance instanceID published under key, and false if it has
// published none.
func GetValue[T any](ctx context.Context, app *App, instanceID, key string) (value T, found bool, err error) {
	if app == nil {
		return value, false, ErrAppNotRunning
	}
	if _, ok := app.beginEventWork(); !ok {
		return value, false, ErrAppNotRunning
	}
	defer app.eventWG.Done()

	if instanceID == "" {
		return value, false, fmt.Errorf("%w: empty instance ID", ErrInvalidArgument)
	}
	if err := validateValueKey(key); err != nil {
		return value, false, err
	}
	s := app.Storage()
	if s == nil {
		return value, false, ErrAppNotRunning
	}
	instance, err := s.GetInstance(ctx, instanceID)
	if err != nil {
		return value, false, fmt.Errorf("failed to get workflow instance %s: %w", instanceID, err)
	}
	if instance == nil {
		return value, false, &WorkflowNotFoundError{InstanceID: instanceID}
	}
	object, err := s.FSGet(ctx, valuePath(instanceID, key))
	if err != nil {
		return value, false, fmt.Errorf("failed to read value %q: %w", key, err)
	}
	if object == nil {
		return value, false, nil
	}
	if err := json.Unmarshal(object.Data, &value); err != nil {
		return value, false, fmt.Errorf("failed to decode value %q of instance %s: %w", key, instanceID, err)
	}
	return value, true, nil
}
