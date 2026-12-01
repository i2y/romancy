package replay

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/i2y/romancy/hooks"
)

func TestEngineLockRefreshIntervalIsFifthOfLease(t *testing.T) {
	old := lockRefreshEvery
	lockRefreshEvery = 0
	t.Cleanup(func() { lockRefreshEvery = old })

	engine := NewEngine(nil, &hooks.NoOpHooks{}, "worker-1")
	engine.SetLockLease(10 * time.Second)
	require.Equal(t, 2*time.Second, engine.lockRefreshInterval())
}
