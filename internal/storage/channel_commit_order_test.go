package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
)

// SEMANTICS §3: the ids of one channel commit in id order. Every insert into
// channel_messages takes the channel's insert lock until its transaction
// ends (channel_lock.go), so a reader that moves a position over a channel
// never passes a message that commits later.

// blockedFor is how long a test lets an insert run before it takes the
// insert to be waiting for an open transaction.
const blockedFor = 300 * time.Millisecond

// channelTx is an open transaction that inserts into one channel.
type channelTx struct {
	insert   func(data string) error
	commit   func() error
	rollback func()
}

// openChannelTx opens a transaction that inserts into ch.
type openChannelTx func(ctx context.Context, d *testDB, ch string) (*channelTx, error)

// publishTx inserts with PublishToChannel, in a transaction of the Storage.
func publishTx(ctx context.Context, d *testDB, ch string) (*channelTx, error) {
	txCtx, err := d.BeginTransaction(ctx)
	if err != nil {
		return nil, err
	}
	return &channelTx{
		insert: func(data string) error {
			_, err := d.PublishToChannel(txCtx, ch, []byte(data), nil)
			return err
		},
		commit:   func() error { return d.CommitTransaction(txCtx) },
		rollback: func() { _ = d.RollbackTransaction(txCtx) },
	}, nil
}

// plainInsertTx inserts with a plain INSERT, without the insert lock, as
// every insert did before it.
func plainInsertTx(ctx context.Context, d *testDB, ch string) (*channelTx, error) {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	return &channelTx{
		insert: func(data string) error {
			_, err := tx.ExecContext(ctx, d.rebind(`
				INSERT INTO channel_messages (channel, data, message_id, data_type)
				VALUES (?, ?, ?, 'json')`), ch, data, uuid.NewString())
			return err
		},
		commit:   tx.Commit,
		rollback: func() { _ = tx.Rollback() },
	}, nil
}

// channelReader reads a channel as one of the kernel's readers does. start
// sets the reader up on a channel named after base and returns the channel
// and poll, which takes what the reader can take now and returns the data of
// the messages it took, in the order it took them.
type channelReader struct {
	name string
	// writes is set for a reader whose read writes even when it finds
	// nothing (a subscription, a delivery's instance lock). SQLite has one
	// writer, which the open transaction holds, so such a read would wait
	// for it; SQLite needs no lock for the race anyway.
	writes bool
	// unlocked is what the reader takes in lateCommit when the inserts take
	// no insert lock.
	unlocked []string
	start    func(t *testing.T, ctx context.Context, d *testDB, base string) (ch string, poll func() []string)
}

var channelReaders = []channelReader{
	{name: "broadcast cursor", unlocked: []string{"b"}, start: cursorReader(false)},
	{name: "mailbox", unlocked: []string{"b"}, start: cursorReader(true)},
	{name: "delivery to a waiter", writes: true, unlocked: []string{"b"}, start: waiterReader},
	// It subscribes after B's commit and A's message commits after that,
	// so it should get a. Its cursor starts past a.
	{name: "subscription start", writes: true, unlocked: nil, start: lateSubscriber},
	{name: "read after id", unlocked: []string{"b"}, start: afterReader},
	// Claims, not a position: nothing is lost, in commit order.
	{name: "competing", unlocked: []string{"b", "a"}, start: competingReader},
}

// cursorReader takes messages as Receive does on a broadcast subscription,
// moving the delivery cursor past each. direct reads the instance's own
// direct channel, whose cursor starts at 0 (a mailbox).
func cursorReader(direct bool) func(t *testing.T, ctx context.Context, d *testDB, base string) (string, func() []string) {
	return func(t *testing.T, ctx context.Context, d *testDB, base string) (string, func() []string) {
		inst, ch := base+"-sub", base
		if direct {
			ch = base + ":" + inst
		}
		createTestInstance(t, ctx, d, inst, "wf")
		if err := d.SubscribeToChannel(ctx, inst, ch, ChannelModeBroadcast); err != nil {
			t.Fatal(err)
		}
		return ch, func() []string { return takePending(t, ctx, d, inst, ch) }
	}
}

// waiterReader: the instance waits in Receive, and a poll is the wake that a
// publish makes (DeliverChannelMessageWithLock). The woken run takes what
// else is pending and waits again.
func waiterReader(t *testing.T, ctx context.Context, d *testDB, base string) (string, func() []string) {
	inst, ch := base+"-waiter", base
	createTestInstance(t, ctx, d, inst, "wf")
	waitOn(t, ctx, d, inst, ch, ChannelModeBroadcast, nil)
	waits := 1
	return ch, func() []string {
		t.Helper()
		var took []string
		for {
			res, err := d.DeliverChannelMessageWithLock(ctx, inst, ch, &ChannelMessage{Channel: ch}, NewLockIdentity("w"), 300)
			if err != nil {
				t.Fatalf("delivery: %v", err)
			}
			if res == nil {
				return took
			}
			data := d.queryString(t, ctx, `SELECT data FROM channel_messages WHERE id = ?`, res.MessageID)
			took = append(took, messageText(t, []byte(data)))
			holder := NewLockIdentity("run")
			mustAcquire(t, ctx, d, inst, holder)
			took = append(took, takePending(t, ctx, d, inst, ch)...)
			waits++
			activityID := fmt.Sprintf("receive_%s:%d", ch, waits)
			if registered, err := d.RegisterChannelReceiveAndReleaseLock(ctx, inst, ch, holder, activityID, nil); err != nil || !registered {
				t.Fatalf("wait again = %v, %v", registered, err)
			}
		}
	}
}

// lateSubscriber subscribes at its first poll, in the middle of the race:
// its cursor starts at the channel's MAX(id).
func lateSubscriber(t *testing.T, ctx context.Context, d *testDB, base string) (string, func() []string) {
	inst, ch := base+"-late", base
	createTestInstance(t, ctx, d, inst, "wf")
	subscribed := false
	return ch, func() []string {
		t.Helper()
		if !subscribed {
			if err := d.SubscribeToChannel(ctx, inst, ch, ChannelModeBroadcast); err != nil {
				t.Fatal(err)
			}
			subscribed = true
		}
		return takePending(t, ctx, d, inst, ch)
	}
}

// afterReader reads by row id, as a ReadChannelAfter caller does, keeping
// the id of the last message it read.
func afterReader(t *testing.T, ctx context.Context, d *testDB, base string) (string, func() []string) {
	var last int64
	return base, func() []string {
		t.Helper()
		msgs, err := d.ChannelMessagesAfter(ctx, base, last)
		if err != nil {
			t.Fatal(err)
		}
		took := make([]string, 0, len(msgs))
		for _, m := range msgs {
			took = append(took, messageText(t, m.Data))
			last = m.ID
		}
		return took
	}
}

// competingReader claims and consumes messages as a competing Receive does.
func competingReader(t *testing.T, ctx context.Context, d *testDB, base string) (string, func() []string) {
	inst, ch := base+"-worker", base
	createTestInstance(t, ctx, d, inst, "wf")
	if err := d.SubscribeToChannel(ctx, inst, ch, ChannelModeCompeting); err != nil {
		t.Fatal(err)
	}
	return ch, func() []string {
		t.Helper()
		pending, err := d.GetPendingChannelMessagesForInstance(ctx, inst, ch)
		if err != nil {
			t.Fatal(err)
		}
		var took []string
		for _, m := range pending {
			claimed, err := d.ClaimChannelMessage(ctx, m.ID, inst)
			if err != nil {
				t.Fatal(err)
			}
			if !claimed {
				continue
			}
			took = append(took, messageText(t, m.Data))
			if err := d.DeleteChannelMessage(ctx, m.ID); err != nil {
				t.Fatal(err)
			}
		}
		return took
	}
}

// takePending takes the messages pending for inst on ch, as Receive does on
// a broadcast subscription, moving the cursor past each.
func takePending(t *testing.T, ctx context.Context, d *testDB, inst, ch string) []string {
	t.Helper()
	pending, err := d.GetPendingChannelMessagesForInstance(ctx, inst, ch)
	if err != nil {
		t.Fatal(err)
	}
	took := make([]string, 0, len(pending))
	for _, m := range pending {
		took = append(took, messageText(t, m.Data))
		if err := d.UpdateDeliveryCursor(ctx, inst, ch, m.ID); err != nil {
			t.Fatal(err)
		}
	}
	return took
}

// messageText decodes the JSON string that a test message holds.
func messageText(t *testing.T, data []byte) string {
	t.Helper()
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		t.Fatalf("message data %q: %v", data, err)
	}
	return s
}

// lateCommit races two transactions that insert into the reader's channel:
// A inserts "a" first, and B opens and inserts "b" while A is open. The
// reader polls once while A is still open (after B's commit, unless B waits
// for A), and once after both have committed. It returns what the reader
// took and whether B waited for A.
func lateCommit(t *testing.T, ctx context.Context, d *testDB, open openChannelTx, r channelReader, base string) (took []string, bWaited bool) {
	t.Helper()
	ch, poll := r.start(t, ctx, d, base)

	a, err := open(ctx, d, ch)
	if err != nil {
		t.Fatal(err)
	}
	defer a.rollback()
	if err := a.insert(`"a"`); err != nil {
		t.Fatal(err)
	}

	bDone := make(chan error, 1)
	go func() {
		b, err := open(ctx, d, ch)
		if err != nil {
			bDone <- err
			return
		}
		defer b.rollback()
		if err := b.insert(`"b"`); err != nil {
			bDone <- err
			return
		}
		bDone <- b.commit()
	}()
	select {
	case err := <-bDone:
		if err != nil {
			t.Fatalf("B: %v", err)
		}
	case <-time.After(blockedFor):
		bWaited = true
	}

	took = poll()
	if err := a.commit(); err != nil {
		t.Fatal(err)
	}
	if bWaited {
		select {
		case err := <-bDone:
			if err != nil {
				t.Fatalf("B: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("B still waits after A committed")
		}
	}
	return append(took, poll()...), bWaited
}

// Without the insert lock, B takes the larger id and commits while A is
// open, the reader moves its position past b, and a, committed after, is
// behind the position for good. With the lock, B's insert waits for A's
// commit, and every reader takes a, then b.
func TestStorage_ChannelLateCommit(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, d *testDB) {
		_, sqlite := d.Storage.(*SQLiteStorage)
		for i, r := range channelReaders {
			t.Run(r.name, func(t *testing.T) {
				if sqlite && r.writes {
					t.Skip("SQLite has one writer, which A holds: the read would wait for A, and B cannot race A")
				}
				took, bWaited := lateCommit(t, ctx, d, publishTx, r, "late"+strconv.Itoa(i))
				if !bWaited {
					t.Fatal("B inserted into the channel while A, which inserted into it first, was open")
				}
				if want := []string{"a", "b"}; !slices.Equal(took, want) {
					t.Fatalf("the reader took %q; want %q, each once and in id order", took, want)
				}
			})
		}
	})
}

// The same race with inserts that take no lock, as before the fix: every
// reader that keeps a position loses a, so TestStorage_ChannelLateCommit
// fails without the lock. A competing reader keeps no position and loses
// nothing.
func TestStorage_ChannelLateCommitWithoutTheLock(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, d *testDB) {
		if _, ok := d.Storage.(*SQLiteStorage); ok {
			t.Skip("SQLite has one writer: B waits for A without any lock")
		}
		for i, r := range channelReaders {
			t.Run(r.name, func(t *testing.T) {
				took, bWaited := lateCommit(t, ctx, d, plainInsertTx, r, "plain"+strconv.Itoa(i))
				if bWaited {
					t.Fatal("B waited for A without the insert lock")
				}
				if !slices.Equal(took, r.unlocked) {
					t.Fatalf("the reader took %q; want %q", took, r.unlocked)
				}
			})
		}
	})
}

// maxMessageID is the largest id on ch that ctx (a transaction or not) sees.
func maxMessageID(t *testing.T, ctx context.Context, d *testDB, ch string) int64 {
	t.Helper()
	var id int64
	if err := d.Conn(ctx).QueryRowContext(ctx, d.rebind(`SELECT COALESCE(MAX(id), 0) FROM channel_messages WHERE channel = ?`), ch).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// Every insert path takes the channel's insert lock: it waits for an open
// transaction that inserted into the channel, and takes a larger id. Outside
// a transaction, the insert runs in a short transaction of its own.
func TestStorage_ChannelInsertsWaitForAnOpenInserter(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, d *testDB) {
		// Every path inserts into base+":tasks", where task notices go.
		type holder struct {
			name   string
			insert func(txCtx context.Context, base string) error
		}
		holders := []holder{
			{"publish", func(txCtx context.Context, base string) error {
				_, err := d.PublishToChannel(txCtx, base+":tasks", []byte(`"held"`), nil)
				return err
			}},
			{"binary publish", func(txCtx context.Context, base string) error {
				_, err := d.PublishBinaryToChannel(txCtx, base+":tasks", []byte{0xff, 0x00}, nil)
				return err
			}},
			{"task notice", func(txCtx context.Context, base string) error {
				return d.PostTask(txCtx, &ActorTask{ID: base + "-held", Channel: base, Data: []byte(`{}`), State: "open"})
			}},
		}
		type inserter struct {
			name   string
			setup  func(t *testing.T, base string)
			insert func(base string) error
		}
		inserters := []inserter{
			{name: "publish", insert: func(base string) error {
				_, err := d.PublishToChannel(ctx, base+":tasks", []byte(`"next"`), nil)
				return err
			}},
			{name: "binary publish", insert: func(base string) error {
				_, err := d.PublishBinaryToChannel(ctx, base+":tasks", []byte{0x01}, nil)
				return err
			}},
			{name: "publish in a transaction", insert: func(base string) error {
				txCtx, err := d.BeginTransaction(ctx)
				if err != nil {
					return err
				}
				if _, err := d.PublishToChannel(txCtx, base+":tasks", []byte(`"next"`), nil); err != nil {
					_ = d.RollbackTransaction(txCtx)
					return err
				}
				return d.CommitTransaction(txCtx)
			}},
			{name: "task notice", insert: func(base string) error {
				return d.PostTask(ctx, &ActorTask{ID: base + "-next", Channel: base, Data: []byte(`{}`), State: "open"})
			}},
			{name: "DOWN", setup: func(t *testing.T, base string) {
				createTestInstance(t, ctx, d, base+"-watcher", "wf")
				createTestInstance(t, ctx, d, base+"-target", "wf")
				if err := d.MonitorActor(ctx, base+"-watcher", base+"-target", base+":tasks"); err != nil {
					t.Fatal(err)
				}
				d.exec(t, ctx, `UPDATE workflow_instances SET status = 'completed' WHERE instance_id = ?`, base+"-target")
			}, insert: func(string) error {
				n, err := d.EmitActorDownForTerminated(ctx)
				if err == nil && n != 1 {
					err = fmt.Errorf("emitted %d DOWNs; want 1", n)
				}
				return err
			}},
		}
		type pair struct {
			h  holder
			in inserter
		}
		pairs := make([]pair, 0, len(holders)+len(inserters)-1)
		for _, h := range holders {
			pairs = append(pairs, pair{h, inserters[0]})
		}
		for _, in := range inserters[1:] {
			pairs = append(pairs, pair{holders[0], in})
		}
		for i, p := range pairs {
			t.Run(p.h.name+" then "+p.in.name, func(t *testing.T) {
				base := "ins" + strconv.Itoa(i)
				if p.in.setup != nil {
					p.in.setup(t, base)
				}
				txCtx, err := d.BeginTransaction(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = d.RollbackTransaction(txCtx) }()
				if err := p.h.insert(txCtx, base); err != nil {
					t.Fatal(err)
				}
				held := maxMessageID(t, txCtx, d, base+":tasks")

				done := make(chan error, 1)
				go func() { done <- p.in.insert(base) }()
				select {
				case err := <-done:
					t.Fatalf("the %s ended (%v) while a transaction that inserted into its channel was open", p.in.name, err)
				case <-time.After(blockedFor):
				}
				if err := d.CommitTransaction(txCtx); err != nil {
					t.Fatal(err)
				}
				select {
				case err := <-done:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(10 * time.Second):
					t.Fatalf("the %s still waits after the commit", p.in.name)
				}
				if next := maxMessageID(t, ctx, d, base+":tasks"); next <= held {
					t.Fatalf("the %s took id %d; want one after %d", p.in.name, next, held)
				}
			})
		}
	})
}

// SEMANTICS §9: two transactions that publish to two channels in opposite
// orders deadlock on the channels' insert locks. The database aborts one,
// with an error that IsWriteConflict recognizes (an activity attempt it
// aborts runs again), and the other goes on once the victim has ended. The
// victim's transaction ends with the error (EndOnConflict), so a caller that
// ignores it writes nothing more through it: on MySQL, which rolled the
// transaction back, its later statements would commit on their own.
func TestStorage_ChannelLockDeadlock(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, d *testDB) {
		if _, ok := d.Storage.(*SQLiteStorage); ok {
			t.Skip("SQLite takes no channel lock, and its one writer cannot deadlock")
		}
		var txs [2]context.Context
		for i := range txs {
			txCtx, err := d.BeginTransaction(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = d.RollbackTransaction(txCtx) }()
			txs[i] = txCtx
		}
		channels := [2]string{"dl-x", "dl-y"}
		for i, txCtx := range txs {
			if _, err := d.PublishToChannel(txCtx, channels[i], []byte(`1`), nil); err != nil {
				t.Fatal(err)
			}
		}
		type result struct {
			tx  int
			err error
		}
		done := make(chan result, 2)
		for i, txCtx := range txs {
			go func() {
				_, err := d.PublishToChannel(txCtx, channels[1-i], []byte(`2`), nil)
				done <- result{i, err}
			}()
		}
		victim := -1
		deadline := time.After(30 * time.Second)
		for range 2 {
			select {
			case r := <-done:
				if r.err == nil {
					continue
				}
				if !IsWriteConflict(r.err) {
					t.Fatalf("transaction %d: %v; want a deadlock", r.tx, r.err)
				}
				if victim >= 0 {
					t.Fatalf("both transactions failed: %v", r.err)
				}
				// The survivor goes on without the victim's rollback:
				// EndOnConflict rolled its transaction back already.
				victim = r.tx
			case <-deadline:
				t.Fatal("the transactions still wait: no deadlock was detected")
			}
		}
		if victim < 0 {
			t.Fatal("both transactions published to both channels: no deadlock")
		}
		victimCtx := txs[victim]
		if _, err := d.PublishToChannel(victimCtx, "dl-z", []byte(`3`), nil); !IsWriteConflict(err) {
			t.Fatalf("a publish in the victim's transaction after the deadlock: %v; want the deadlock", err)
		}
		if _, err := d.Conn(victimCtx).ExecContext(ctx, d.rebind(`
			INSERT INTO channel_messages (channel, data, message_id, data_type)
			VALUES (?, ?, ?, 'json')`), "dl-z", "4", uuid.NewString()); !errors.Is(err, sql.ErrTxDone) {
			t.Fatalf("a statement in the victim's transaction after the deadlock: %v; want sql.ErrTxDone", err)
		}
		if err := d.CommitTransaction(victimCtx); !IsWriteConflict(err) {
			t.Fatalf("the victim's commit: %v; want the deadlock", err)
		}
		if err := TransactionConflict(victimCtx); !IsWriteConflict(err) {
			t.Fatalf("TransactionConflict = %v; want the deadlock", err)
		}
		if err := d.CommitTransaction(txs[1-victim]); err != nil {
			t.Fatal(err)
		}
		for _, ch := range channels {
			if n := d.queryString(t, ctx, `SELECT COUNT(*) FROM channel_messages WHERE channel = ?`, ch); n != "1" {
				t.Fatalf("%s has %s messages; want 1, the survivor's", ch, n)
			}
		}
		if n := d.queryString(t, ctx, `SELECT COUNT(*) FROM channel_messages WHERE channel = ?`, "dl-z"); n != "0" {
			t.Fatalf("dl-z has %s messages; want none: the victim's transaction wrote after the deadlock", n)
		}
	})
}

// MySQL keeps a lock row per channel (channel_publish_locks). The message
// cleanup removes the rows of channels without a message, and the next
// publish to such a channel creates its row again.
func TestStorage_ChannelLockRowsCleanup(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, d *testDB) {
		if _, ok := d.Storage.(*MySQLStorage); !ok {
			t.Skip("only MySQL keeps lock rows")
		}
		lockRows := func() string {
			t.Helper()
			return d.queryString(t, ctx, `SELECT COALESCE(GROUP_CONCAT(channel ORDER BY channel), '') FROM channel_publish_locks`)
		}
		for _, ch := range []string{"kept", "emptied"} {
			if _, err := d.PublishToChannel(ctx, ch, []byte(`1`), nil); err != nil {
				t.Fatal(err)
			}
		}
		if got := lockRows(); got != "emptied,kept" {
			t.Fatalf("lock rows = %q; want emptied,kept", got)
		}
		d.exec(t, ctx, `DELETE FROM channel_messages WHERE channel = ?`, "emptied")
		if err := d.CleanupOldChannelMessages(ctx, time.Hour); err != nil {
			t.Fatal(err)
		}
		if got := lockRows(); got != "kept" {
			t.Fatalf("lock rows after the cleanup = %q; want kept", got)
		}
		if _, err := d.PublishToChannel(ctx, "emptied", []byte(`2`), nil); err != nil {
			t.Fatal(err)
		}
		if got := lockRows(); got != "emptied,kept" {
			t.Fatalf("lock rows after a new publish = %q; want emptied,kept", got)
		}
	})
}

// The DOWN sweep runs in transactions of downSweepBatch monitors each (on
// PostgreSQL every DOWN channel takes an entry of the shared lock table
// until its transaction ends), and frees the target's names with its DOWNs.
func TestStorage_DownSweepBatches(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, d *testDB) {
		createTestInstance(t, ctx, d, "bt-target", "wf")
		if err := d.RegisterActorName(ctx, "bt-name", "bt-target", "go"); err != nil {
			t.Fatal(err)
		}
		watchers := 2*downSweepBatch + 1
		for i := range watchers {
			watcher := fmt.Sprintf("bt-w%d", i)
			createTestInstance(t, ctx, d, watcher, "wf")
			if err := d.MonitorActor(ctx, watcher, "bt-target", "down:"+watcher); err != nil {
				t.Fatal(err)
			}
		}
		d.exec(t, ctx, `UPDATE workflow_instances SET status = 'failed' WHERE instance_id = ?`, "bt-target")

		if n, err := d.EmitActorDownForTerminated(ctx); err != nil || n != watchers {
			t.Fatalf("emit = %d, %v; want %d", n, err, watchers)
		}
		if n := d.queryString(t, ctx, `SELECT COUNT(DISTINCT channel) FROM channel_messages WHERE channel LIKE 'down:bt-w%'`); n != strconv.Itoa(watchers) {
			t.Fatalf("DOWNs reached %s watchers; want %d", n, watchers)
		}
		if n := d.queryString(t, ctx, `SELECT COUNT(*) FROM actor_monitors`); n != "0" {
			t.Fatalf("%s monitors left; want 0", n)
		}
		if id, err := d.WhereisActor(ctx, "bt-name"); err != nil || id != "" {
			t.Fatalf("whereis = %q, %v; want the name free", id, err)
		}
		if n, err := d.EmitActorDownForTerminated(ctx); err != nil || n != 0 {
			t.Fatalf("second sweep = %d, %v; want 0", n, err)
		}
	})
}
