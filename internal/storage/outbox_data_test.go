package storage

import (
	"bytes"
	"context"
	"testing"
	"time"
)

// An outbox row's data is JSON (event_data) or bytes (event_data_binary),
// as its data_type says (SEMANTICS §3d). Every read that hands rows to a
// relayer returns the bytes of a binary row.
func TestOutboxRowsKeepTheirBytes(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, d *testDB) {
		blob := []byte("\xff\x00abc")
		if err := d.AddOutboxEvent(ctx, &OutboxEvent{
			EventID: "bin", EventType: "t", EventSource: "s",
			DataType: DataTypeBinary, EventDataBinary: blob,
			ContentType: "application/octet-stream", Status: "pending",
		}); err != nil {
			t.Fatalf("add a binary event: %v", err)
		}
		if err := d.AddOutboxEvent(ctx, &OutboxEvent{
			EventID: "json", EventType: "t", EventSource: "s",
			DataType: DataTypeJSON, EventData: []byte(`[1,2]`),
			ContentType: "application/json", Status: "pending",
		}); err != nil {
			t.Fatalf("add a JSON event: %v", err)
		}
		if got := d.queryString(t, ctx, `SELECT data_type FROM outbox_events WHERE event_id = 'bin'`); got != DataTypeBinary {
			t.Fatalf("data_type of the binary row = %q", got)
		}
		if got := d.queryString(t, ctx, `SELECT COALESCE(event_data, 'NULL') FROM outbox_events WHERE event_id = 'bin'`); got != "NULL" {
			t.Fatalf("event_data of the binary row = %q, want NULL", got)
		}

		check := func(t *testing.T, how string, events []*OutboxEvent) {
			t.Helper()
			if len(events) != 2 {
				t.Fatalf("%s: %d events, want 2", how, len(events))
			}
			for _, e := range events {
				switch e.EventID {
				case "bin":
					if e.DataType != DataTypeBinary || !bytes.Equal(e.EventDataBinary, blob) || e.EventData != nil {
						t.Fatalf("%s: binary row = %q %x %q", how, e.DataType, e.EventDataBinary, e.EventData)
					}
				case "json":
					if e.DataType != DataTypeJSON || string(e.EventData) != `[1,2]` || e.EventDataBinary != nil {
						t.Fatalf("%s: JSON row = %q %q %x", how, e.DataType, e.EventData, e.EventDataBinary)
					}
				default:
					t.Fatalf("%s: unexpected event %s", how, e.EventID)
				}
			}
		}
		pending, err := d.GetPendingOutboxEvents(ctx, 10)
		if err != nil {
			t.Fatalf("pending events: %v", err)
		}
		check(t, "GetPendingOutboxEvents", pending)
		claimed, err := d.ClaimOutboxEvents(ctx, time.Now().Add(-time.Minute), 10)
		if err != nil {
			t.Fatalf("claim events: %v", err)
		}
		check(t, "ClaimOutboxEvents", claimed)
	})
}

// A JSON row whose event_data is NULL is the JSON null: shikibu 0.4 and
// earlier wrote a nil payload that way.
func TestOutboxNullJSONRowsReadAsJSONNull(t *testing.T) {
	forEachBackend(t, func(t *testing.T, ctx context.Context, d *testDB) {
		d.exec(t, ctx, `INSERT INTO outbox_events (event_id, event_type, event_source, event_data, data_type, content_type, status)
			VALUES (?, ?, ?, NULL, ?, ?, ?)`, "json-null", "t", "s", DataTypeJSON, "application/json", "pending")

		check := func(t *testing.T, how string, events []*OutboxEvent) {
			t.Helper()
			if len(events) != 1 {
				t.Fatalf("%s: %d events, want 1", how, len(events))
			}
			e := events[0]
			if e.EventID != "json-null" || e.DataType != DataTypeJSON || string(e.EventData) != "null" || e.EventDataBinary != nil {
				t.Fatalf("%s: row = %q %q %q %x", how, e.EventID, e.DataType, e.EventData, e.EventDataBinary)
			}
		}
		pending, err := d.GetPendingOutboxEvents(ctx, 10)
		if err != nil {
			t.Fatalf("pending events: %v", err)
		}
		check(t, "GetPendingOutboxEvents", pending)
		claimed, err := d.ClaimOutboxEvents(ctx, time.Now().Add(-time.Minute), 10)
		if err != nil {
			t.Fatalf("claim events: %v", err)
		}
		check(t, "ClaimOutboxEvents", claimed)
	})
}
