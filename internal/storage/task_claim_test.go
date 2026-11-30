package storage

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"testing"
	"time"
)

// SEMANTICS §4: concurrent claims on one channel take different tasks, and
// none of them returns no task while open tasks remain. Each claimant claims
// in a transaction of its own and holds it open for a while. The claims
// still commit one at a time (each takes the insert lock of the notice
// channel). On MySQL, a pick without the claim order in its index locks
// every open task of the channel, and the other claims find none.
func TestStorage_ConcurrentClaimsTakeDifferentTasks(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, d *testDB) {
		if _, sqlite := d.Storage.(*SQLiteStorage); sqlite {
			t.Skip("SQLite has one writer: its claims never run at once")
		}
		const ch, tasks, claimants = "tasks:concurrent", 10, 6
		for i := range tasks {
			if err := d.PostTask(ctx, &ActorTask{ID: fmt.Sprintf("t%02d", i), Channel: ch, Data: []byte(`{}`)}); err != nil {
				t.Fatal(err)
			}
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		got := make([]*ActorTask, claimants)
		errs := make([]error, claimants)
		for i := range claimants {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				txCtx, err := d.BeginTransaction(ctx)
				if err != nil {
					errs[i] = err
					return
				}
				task, err := d.ClaimTask(txCtx, ch, fmt.Sprintf("wf-%d", i))
				if err != nil {
					_ = d.RollbackTransaction(txCtx)
					errs[i] = err
					return
				}
				time.Sleep(blockedFor)
				if err := d.CommitTransaction(txCtx); err != nil {
					errs[i] = err
					return
				}
				got[i] = task
			}()
		}
		close(start)
		wg.Wait()

		seen := map[string]int{}
		for i := range claimants {
			if errs[i] != nil {
				t.Fatalf("claimant %d: %v", i, errs[i])
			}
			if got[i] == nil {
				t.Fatalf("claimant %d got no task while open tasks remained", i)
			}
			if j, dup := seen[got[i].ID]; dup {
				t.Fatalf("claimants %d and %d both claimed %s", j, i, got[i].ID)
			}
			seen[got[i].ID] = i
		}
	})
}

// A claim skips the open tasks that claims in progress hold, instead of
// waiting for them (SEMANTICS §4). Here three transactions take the oldest
// tasks one after another while a claim runs. A pick that waited lost each of
// them in turn, and the claim returned no task while t03 and later were open.
func TestStorage_ClaimSkipsTasksHeldByClaimsInProgress(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, d *testDB) {
		if _, sqlite := d.Storage.(*SQLiteStorage); sqlite {
			t.Skip("SQLite has one writer: no claim is in progress while another runs")
		}
		const ch = "tasks:held"
		for i := range 6 {
			if err := d.PostTask(ctx, &ActorTask{ID: fmt.Sprintf("t%02d", i), Channel: ch, Data: []byte(`{}`)}); err != nil {
				t.Fatal(err)
			}
		}
		// hold claims id in a transaction it leaves open: a claim in
		// progress (without the notice, which would make the claim below
		// wait for its commit).
		hold := func(id string) *sql.Tx {
			t.Helper()
			tx, err := d.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(ctx, d.rebind(`
				UPDATE actor_tasks SET state = 'claimed', claimed_by = 'other'
				WHERE id = ? AND state = 'open'`), id); err != nil {
				_ = tx.Rollback()
				t.Fatal(err)
			}
			return tx
		}
		commit := func(tx *sql.Tx) {
			t.Helper()
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		}

		type claimed struct {
			task *ActorTask
			err  error
		}
		done := make(chan claimed, 1)
		x1 := hold("t00")
		go func() {
			txCtx, err := d.BeginTransaction(ctx)
			if err != nil {
				done <- claimed{err: err}
				return
			}
			task, err := d.ClaimTask(txCtx, ch, "wf-1")
			if err == nil {
				err = d.CommitTransaction(txCtx)
			} else {
				_ = d.RollbackTransaction(txCtx)
			}
			done <- claimed{task, err}
		}()
		// Each held task is released once a waiting pick would have moved
		// on to the next one.
		time.Sleep(blockedFor)
		x2 := hold("t01")
		commit(x1)
		time.Sleep(blockedFor)
		x3 := hold("t02")
		commit(x2)
		time.Sleep(blockedFor)
		commit(x3)

		select {
		case r := <-done:
			if r.err != nil {
				t.Fatal(r.err)
			}
			if r.task == nil {
				t.Fatal("the claim returned no task while t03 and later were open")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the claim did not return")
		}
	})
}
