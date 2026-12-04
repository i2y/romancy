package outbox

import (
	"context"
	"net"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/i2y/romancy/internal/storage"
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

func newRelayerTestStorage(t *testing.T) *storage.SQLiteStorage {
	t.Helper()
	store, err := storage.NewSQLiteStorage(filepath.Join(t.TempDir(), "outbox.db"))
	require.NoError(t, err)
	require.NoError(t, storage.InitializeTestSchema(context.Background(), store))
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func addRelayerTestEvent(t *testing.T, store storage.Storage, id string) {
	t.Helper()
	require.NoError(t, store.AddOutboxEvent(context.Background(), &storage.OutboxEvent{
		EventID:     id,
		EventType:   "test.event",
		EventSource: "test",
		EventData:   []byte(`{}`),
		DataType:    storage.DataTypeJSON,
		ContentType: "application/json",
		Status:      "pending",
	}))
}

func outboxStatusAndAttempts(t *testing.T, store *storage.SQLiteStorage, id string) (string, int) {
	t.Helper()
	var status string
	var attempts int
	require.NoError(t, store.DB().QueryRowContext(context.Background(),
		`SELECT status, retry_count FROM outbox_events WHERE event_id = ?`, id).Scan(&status, &attempts))
	return status, attempts
}

// A broker that never answers reaches the send timeout; the attempt counts
// and the event is pending for the next one.
func TestRelayerSendTimeoutReturnsEventToPending(t *testing.T) {
	store := newRelayerTestStorage(t)
	addRelayerTestEvent(t, store, "timeout-event")
	broker := newHangingBroker(t)
	relayer := NewRelayer(store, RelayerConfig{
		TargetURL:   broker.url(),
		SendTimeout: 200 * time.Millisecond,
	})

	type result struct {
		processed int
		err       error
		elapsed   time.Duration
	}
	done := make(chan result, 1)
	go func() {
		started := time.Now()
		processed, err := relayer.RelayOnce(context.Background())
		done <- result{processed: processed, err: err, elapsed: time.Since(started)}
	}()
	select {
	case got := <-done:
		require.NoError(t, got.err)
		require.Equal(t, 1, got.processed)
		require.Less(t, got.elapsed, time.Second, "the send outlived its timeout")
	case <-time.After(time.Second):
		broker.close()
		<-done
		t.Fatal("RelayOnce did not return within a second")
	}

	status, attempts := outboxStatusAndAttempts(t, store, "timeout-event")
	require.Equal(t, "pending", status)
	require.Equal(t, 1, attempts)
}

// Stop in the middle of a batch hands every claimed event back: the one
// whose send was cut short and the ones the batch never reached. Stop alone
// cuts the send short, as the app's cancel does.
func TestRelayerStopHandsBackUnsentBatch(t *testing.T) {
	for _, tc := range []struct {
		name        string
		cancelFirst bool
	}{
		{name: "stop", cancelFirst: false},
		{name: "cancel then stop", cancelFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newRelayerTestStorage(t)
			for _, id := range []string{"stop-1", "stop-2", "stop-3"} {
				addRelayerTestEvent(t, store, id)
			}
			broker := newHangingBroker(t)
			relayer := NewRelayer(store, RelayerConfig{
				TargetURL:    broker.url(),
				BatchSize:    3,
				PollInterval: 10 * time.Millisecond,
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			relayer.Start(ctx)

			select {
			case <-broker.accepted:
			case <-time.After(5 * time.Second):
				t.Fatal("the relayer did not connect to the broker")
			}
			if tc.cancelFirst {
				cancel()
			}
			stopped := make(chan struct{})
			go func() {
				relayer.Stop()
				close(stopped)
			}()
			select {
			case <-stopped:
			case <-time.After(5 * time.Second):
				broker.close()
				<-stopped
				t.Fatal("Stop waited for the hanging send")
			}

			for _, id := range []string{"stop-1", "stop-2", "stop-3"} {
				status, _ := outboxStatusAndAttempts(t, store, id)
				require.Equal(t, "pending", status, "%s stayed claimed", id)
			}
		})
	}
}

// blockingClaimStorage holds the first claim until release is closed.
type blockingClaimStorage struct {
	storage.Storage
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *blockingClaimStorage) ClaimOutboxEvents(ctx context.Context, staleBefore time.Time, limit int) ([]*storage.OutboxEvent, error) {
	s.once.Do(func() { close(s.entered) })
	<-s.release
	return s.Storage.ClaimOutboxEvents(ctx, staleBefore, limit)
}

// A claim still running when the relayer stops hands its events back once it
// returns, and Stop waits for that: nothing is left claimed after Stop.
func TestRelayerStopHandsBackAClaimStillRunning(t *testing.T) {
	store := newRelayerTestStorage(t)
	addRelayerTestEvent(t, store, "late-claim")
	blocking := &blockingClaimStorage{Storage: store, entered: make(chan struct{}), release: make(chan struct{})}
	relayer := NewRelayer(blocking, RelayerConfig{
		TargetURL:    "http://127.0.0.1:1",
		PollInterval: 10 * time.Millisecond,
	})
	relayer.Start(context.Background())
	select {
	case <-blocking.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the relayer did not claim")
	}

	stopped := make(chan struct{})
	go func() {
		relayer.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
		t.Fatal("Stop returned while the claim it hands back was still running")
	case <-time.After(100 * time.Millisecond):
	}
	close(blocking.release)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return after the claim finished")
	}

	status, _ := outboxStatusAndAttempts(t, store, "late-claim")
	require.Equal(t, "pending", status)
}
