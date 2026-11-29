package storage

import (
	"context"
	"testing"
)

// GetHistoryStats counts the live history and the bytes of both payload
// columns, on every backend the conformance suite runs on.
func TestStorage_GetHistoryStats(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, s *testDB) {
		createTestInstance(t, ctx, s, "stats", "wf")

		events, bytes, err := s.GetHistoryStats(ctx, "stats")
		if err != nil {
			t.Fatalf("empty stats: %v", err)
		}
		if events != 0 || bytes != 0 {
			t.Fatalf("empty stats = (%d, %d), want (0, 0)", events, bytes)
		}

		jsonData := []byte(`{"a":1}`) // 7 bytes
		binaryData := []byte{0, 1, 2, 255}
		if err := s.AppendHistory(ctx, &HistoryEvent{
			InstanceID: "stats", ActivityID: "step:1", EventType: HistoryActivityCompleted,
			EventData: jsonData, DataType: "json",
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.AppendHistory(ctx, &HistoryEvent{
			InstanceID: "stats", ActivityID: "step:2", EventType: HistoryActivityCompleted,
			EventDataBinary: binaryData, DataType: "binary",
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.AppendHistory(ctx, &HistoryEvent{
			InstanceID: "stats", ActivityID: "step:3", EventType: HistoryActivityCompleted,
			EventData: []byte(`"xy"`), DataType: "json", // 4 bytes
		}); err != nil {
			t.Fatal(err)
		}
		unicodeData := []byte(`"é"`) // 4 bytes, 3 characters
		if err := s.AppendHistory(ctx, &HistoryEvent{
			InstanceID: "stats", ActivityID: "step:4", EventType: HistoryActivityCompleted,
			EventData: unicodeData, DataType: "json",
		}); err != nil {
			t.Fatal(err)
		}

		events, bytes, err = s.GetHistoryStats(ctx, "stats")
		if err != nil {
			t.Fatalf("stats: %v", err)
		}
		wantBytes := int64(len(jsonData) + len(binaryData) + len(`"xy"`) + len(unicodeData))
		if events != 4 || bytes != wantBytes {
			t.Fatalf("stats = (%d, %d), want (4, %d)", events, bytes, wantBytes)
		}

		// A NULL payload counts as zero bytes (the rows of other runtimes can
		// be NULL even though this driver's append writes empty slices).
		s.exec(t, ctx, `INSERT INTO workflow_history (instance_id, activity_id, event_type, event_data, event_data_binary, data_type)
			VALUES (?, 'null:1', 'ActivityCompleted', NULL, NULL, 'json')`, "stats")
		events, bytes, err = s.GetHistoryStats(ctx, "stats")
		if err != nil {
			t.Fatalf("stats with NULL payloads: %v", err)
		}
		if events != 5 || bytes != wantBytes {
			t.Fatalf("stats with NULL payloads = (%d, %d), want (5, %d)", events, bytes, wantBytes)
		}

		// Archived history does not count.
		if err := s.ArchiveHistory(ctx, "stats"); err != nil {
			t.Fatal(err)
		}
		events, bytes, err = s.GetHistoryStats(ctx, "stats")
		if err != nil {
			t.Fatalf("stats after archive: %v", err)
		}
		if events != 0 || bytes != 0 {
			t.Fatalf("stats after archive = (%d, %d), want (0, 0)", events, bytes)
		}
		if err := s.AppendHistory(ctx, &HistoryEvent{
			InstanceID: "stats", ActivityID: "step:1", EventType: HistoryActivityCompleted,
			EventData: []byte(`{}`), DataType: "json",
		}); err != nil {
			t.Fatal(err)
		}
		events, bytes, err = s.GetHistoryStats(ctx, "stats")
		if err != nil {
			t.Fatalf("stats of new history: %v", err)
		}
		if events != 1 || bytes != 2 {
			t.Fatalf("stats of new history = (%d, %d), want (1, 2)", events, bytes)
		}

		// The method uses the transaction's executor: inside a transaction it
		// sees the transaction's uncommitted append, and a rollback drops it.
		if err := s.ArchiveHistory(ctx, "stats"); err != nil {
			t.Fatal(err)
		}
		txCtx, err := s.BeginTransaction(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.AppendHistory(txCtx, &HistoryEvent{
			InstanceID: "stats", ActivityID: "tx:1", EventType: HistoryActivityCompleted,
			EventData: []byte(`1`), DataType: "json",
		}); err != nil {
			_ = s.RollbackTransaction(txCtx)
			t.Fatal(err)
		}
		events, bytes, err = s.GetHistoryStats(txCtx, "stats")
		if err != nil {
			_ = s.RollbackTransaction(txCtx)
			t.Fatalf("stats in transaction: %v", err)
		}
		if events != 1 || bytes != 1 {
			_ = s.RollbackTransaction(txCtx)
			t.Fatalf("stats in transaction = (%d, %d), want (1, 1)", events, bytes)
		}
		if err := s.RollbackTransaction(txCtx); err != nil {
			t.Fatal(err)
		}
		events, bytes, err = s.GetHistoryStats(ctx, "stats")
		if err != nil {
			t.Fatal(err)
		}
		if events != 0 || bytes != 0 {
			t.Fatalf("stats after rollback = (%d, %d), want (0, 0)", events, bytes)
		}
	})
}
