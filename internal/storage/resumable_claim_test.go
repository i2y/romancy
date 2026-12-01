package storage

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// SEMANTICS §1: concurrent resumption claims take disjoint batches. A claim
// holds the rows it claims until it commits, and a claim meanwhile takes the
// next candidates. MySQL locks every row a locking read reads: a claim that
// sorted its candidates locked them all, and the other claim got none.
func TestStorage_ConcurrentResumptionClaimsTakeDisjointBatches(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, d *testDB) {
		if _, sqlite := d.Storage.(*SQLiteStorage); sqlite {
			t.Skip("SQLite has one writer: its claims never run at once")
		}
		versions := []WorkflowVersion{{Name: "claim_wf", SourceHash: "h1"}}
		base := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
		for i := range 10 {
			at := base.Add(time.Duration(i) * time.Second)
			if err := d.CreateInstance(ctx, &WorkflowInstance{
				InstanceID: fmt.Sprintf("r%02d", i), WorkflowName: "claim_wf", SourceHash: "h1",
				Framework: "go", Status: StatusRunning, InputData: []byte(`{}`), StartedAt: at, UpdatedAt: at,
			}); err != nil {
				t.Fatal(err)
			}
		}
		// The first claim's lease update sleeps, so the claim keeps its rows
		// locked while the second one runs.
		slowLeaseUpdates(t, ctx, d, "slow#")

		type claimed struct {
			got []*ResumableWorkflow
			err error
		}
		first := make(chan claimed, 1)
		go func() {
			got, err := d.ClaimResumableWorkflows(ctx, "slow#1", versions, 300, 2)
			first <- claimed{got, err}
		}()
		waitForSleepingLeaseUpdate(t, ctx, d)

		second, err := d.ClaimResumableWorkflows(ctx, "fast#1", versions, 300, 2)
		if err != nil {
			t.Fatal(err)
		}
		if len(second) != 2 {
			t.Fatalf("a claim got %d instances while another claim held 2 of 10", len(second))
		}
		var r claimed
		select {
		case r = <-first:
		case <-time.After(10 * time.Second):
			t.Fatal("the first claim did not return")
		}
		if r.err != nil {
			t.Fatal(r.err)
		}
		if len(r.got) != 2 {
			t.Fatalf("the first claim got %d instances, want 2", len(r.got))
		}
		seen := map[string]bool{}
		for _, wf := range append(r.got, second...) {
			if seen[wf.InstanceID] {
				t.Fatalf("both claims got %s", wf.InstanceID)
			}
			seen[wf.InstanceID] = true
		}
		// The oldest first: the first claim took r00 and r01.
		if !seen["r00"] || !seen["r01"] {
			t.Fatalf("the claims skipped the oldest instances: %v", seen)
		}
	})
}

// slowLeaseUpdates makes each update that leases an instance to a holder
// starting with prefix sleep for half a second.
func slowLeaseUpdates(t *testing.T, ctx context.Context, d *testDB, prefix string) {
	t.Helper()
	var stmts []string
	switch d.Storage.(type) {
	case *MySQLStorage:
		stmts = []string{fmt.Sprintf(`
			CREATE TRIGGER slow_lease BEFORE UPDATE ON workflow_instances FOR EACH ROW
			BEGIN
				IF NEW.locked_by LIKE '%s%%' THEN
					SET @slept = SLEEP(0.5);
				END IF;
			END`, prefix)}
	case *PostgresStorage:
		stmts = []string{fmt.Sprintf(`
			CREATE FUNCTION slow_lease() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				IF NEW.locked_by LIKE '%s%%' THEN
					PERFORM pg_sleep(0.5);
				END IF;
				RETURN NEW;
			END $$`, prefix),
			`CREATE TRIGGER slow_lease BEFORE UPDATE ON workflow_instances
			FOR EACH ROW EXECUTE FUNCTION slow_lease()`}
	default:
		t.Fatalf("no slow lease trigger for %T", d.Storage)
	}
	for _, stmt := range stmts {
		if _, err := d.db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
}

// waitForSleepingLeaseUpdate waits until a session sleeps in the trigger of
// slowLeaseUpdates, that is, until a claim has selected its rows and is
// leasing them.
func waitForSleepingLeaseUpdate(t *testing.T, ctx context.Context, d *testDB) {
	t.Helper()
	query := `SELECT COUNT(*) FROM pg_stat_activity WHERE wait_event = 'PgSleep'`
	if _, mysql := d.Storage.(*MySQLStorage); mysql {
		query = `SELECT COUNT(*) FROM information_schema.PROCESSLIST WHERE STATE = 'User sleep'`
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var n int
		if err := d.db.QueryRowContext(ctx, query).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("no claim reached its lease update")
}
