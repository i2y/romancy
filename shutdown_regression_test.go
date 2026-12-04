package romancy

import (
	"context"
	"net"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/i2y/romancy/internal/storage"
	"github.com/i2y/romancy/outbox"
)

// hangingBroker is a TCP listener that accepts connections and never
// answers them, like a broker whose receive queue is stuck.
type hangingBroker struct {
	listener net.Listener
	accepted chan struct{}

	mu     sync.Mutex
	conns  []net.Conn
	closed bool
}

func newHangingBroker(t *testing.T) *hangingBroker {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	b := &hangingBroker{listener: listener, accepted: make(chan struct{})}
	var acceptOnce sync.Once
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			b.mu.Lock()
			b.conns = append(b.conns, conn)
			b.mu.Unlock()
			acceptOnce.Do(func() { close(b.accepted) })
		}
	}()
	t.Cleanup(b.close)
	return b
}

func (b *hangingBroker) url() string {
	return "http://" + b.listener.Addr().String()
}

func (b *hangingBroker) close() {
	_ = b.listener.Close()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.closed = true
	for _, conn := range b.conns {
		_ = conn.Close()
	}
}

// A broker that never answers must not keep Shutdown past its deadline, and
// the event the relayer was sending must be claimable again at once.
func TestShutdownReturnsWithinDeadlineWhileBrokerHangs(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "outbox.db")
	broker := newHangingBroker(t)
	app := NewApp(
		WithDatabase(dbPath),
		WithOutbox(true),
		WithBrokerURL(broker.url()),
		WithShutdownTimeout(2*time.Second),
	)
	require.NoError(t, app.Start(context.Background()))

	ctx := outboxStorageContext{app.storage}
	require.NoError(t, outbox.SendEventTransactional(ctx, "test.hanging", "test", map[string]string{"k": "v"}, outbox.WithEventID("hanging-event")))
	select {
	case <-broker.accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("the relayer did not connect to the broker")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	started := time.Now()
	go func() { done <- app.Shutdown(shutdownCtx) }()
	select {
	case <-done:
		require.Less(t, time.Since(started), 5*time.Second, "Shutdown passed its deadline")
	case <-time.After(8 * time.Second):
		broker.close()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
		t.Fatal("Shutdown was still blocked by the hanging broker after 8 seconds")
	}

	check, err := storage.NewSQLiteStorage(dbPath)
	require.NoError(t, err)
	defer func() { _ = check.Close() }()
	var status string
	require.NoError(t, check.DB().QueryRowContext(context.Background(),
		`SELECT status FROM outbox_events WHERE event_id = ?`, "hanging-event").Scan(&status))
	require.Equal(t, "pending", status, "the event whose send Shutdown interrupted stayed claimed")
}

// Shutdown cancels a run before it waits for accepted event work, so the
// cancelled run has handed its instance lock back even when the event work
// lasts past the deadline.
func TestShutdownHandsBackRunLocksBeforeWaitingForEventWork(t *testing.T) {
	app, cleanup := createTestApp(t, WithShutdownTimeout(time.Second))
	defer cleanup()
	defer func() {
		if app.storage != nil {
			_ = app.storage.Close()
		}
	}()

	entered := make(chan struct{})
	var enter sync.Once
	block := DefineActivity("shutdown_locks_block", func(ctx context.Context, in struct{}) (struct{}, error) {
		enter.Do(func() { close(entered) })
		<-ctx.Done()
		return struct{}{}, ctx.Err()
	}, WithTransactional[struct{}, struct{}](false))
	wf := DefineWorkflow("shutdown_locks_workflow", func(ctx *WorkflowContext, in struct{}) (struct{}, error) {
		return block.Execute(ctx, in)
	})
	RegisterWorkflow(app, wf)
	require.NoError(t, app.Start(context.Background()))

	instanceID, err := StartWorkflow(context.Background(), app, wf, struct{}{})
	require.NoError(t, err)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the workflow activity did not start")
	}

	eventWorkCtx, ok := app.beginEventWork()
	require.True(t, ok)
	require.NotNil(t, eventWorkCtx)
	defer app.eventWG.Done()

	done := make(chan error, 1)
	go func() { done <- app.Shutdown(context.Background()) }()
	var shutdownErr error
	select {
	case shutdownErr = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown did not return at its deadline")
	}
	require.Error(t, shutdownErr)
	require.Contains(t, shutdownErr.Error(), "shutdown timed out")

	instance, err := app.storage.GetInstance(context.Background(), instanceID)
	require.NoError(t, err)
	require.NotNil(t, instance)
	require.Equal(t, storage.StatusRunning, instance.Status)
	require.Empty(t, instance.LockedBy, "the cancelled run still held its instance lock when Shutdown returned")
}

// Processes configured with the same worker ID still have distinct leader
// claims: one process leads and the other waits for the lease.
func TestLeaderElection_SameWorkerIDHasOneLeader(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "leader.db")
	store, err := storage.NewSQLiteStorage(dbPath)
	require.NoError(t, err)
	require.NoError(t, storage.InitializeTestSchema(context.Background(), store))
	require.NoError(t, store.Close())

	const heartbeat = 50 * time.Millisecond
	mkApp := func() *App {
		return NewApp(
			WithDatabase(dbPath),
			WithAutoMigrate(false),
			WithWorkerID("order-service"),
			WithLeaderHeartbeatInterval(heartbeat),
			WithLeaderLeaseDuration(2*time.Second),
		)
	}
	app1 := mkApp()
	app2 := mkApp()
	require.NoError(t, app1.Start(context.Background()))
	require.NoError(t, app2.Start(context.Background()))
	t.Cleanup(func() {
		_ = app1.Shutdown(context.Background())
		_ = app2.Shutdown(context.Background())
	})

	time.Sleep(8 * heartbeat)
	leaders := 0
	if app1.isLeader.Load() {
		leaders++
	}
	if app2.isLeader.Load() {
		leaders++
	}
	require.Equal(t, 1, leaders, "two processes with one worker ID were leaders at once")

	require.NoError(t, app1.Shutdown(context.Background()))
	require.NoError(t, app2.Shutdown(context.Background()))
}
