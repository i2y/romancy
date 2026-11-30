package outbox

import (
	"context"
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/i2y/romancy/internal/storage"
)

// An outbox event's data is JSON or bytes, and the relayer sends every row
// the way the ingress reads it back, whichever runtime wrote it (SEMANTICS
// §3d).

type storageContext struct{ s storage.Storage }

func (c storageContext) Context() interface{ Done() <-chan struct{} } { return context.Background() }
func (c storageContext) InstanceID() string                           { return "outbox-data-test" }
func (c storageContext) Storage() storage.Storage                     { return c.s }

func newOutboxDataStorage(t *testing.T) (storage.Storage, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "outbox.db")
	s, err := storage.NewSQLiteStorage(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	require.NoError(t, storage.InitializeTestSchema(context.Background(), s))
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return s, db
}

type outboxRow struct {
	dataType    string
	data        sql.NullString
	binary      []byte
	contentType string
}

func readOutboxRow(t *testing.T, db *sql.DB) outboxRow {
	t.Helper()
	var row outboxRow
	require.NoError(t, db.QueryRow(`SELECT data_type, event_data, event_data_binary, content_type FROM outbox_events`).
		Scan(&row.dataType, &row.data, &row.binary, &row.contentType))
	return row
}

func TestSendEventTransactional_DataKinds(t *testing.T) {
	cases := []struct {
		name        string
		send        func(ctx WorkflowContext) error
		dataType    string
		data        string // JSON text, or "" for NULL
		binary      []byte
		contentType string
	}{
		{"bytes", func(ctx WorkflowContext) error {
			return SendEventTransactional(ctx, "t", "s", []byte("\xff\x00abc"))
		}, "binary", "", []byte("\xff\x00abc"), "application/octet-stream"},
		{"bytes with a type", func(ctx WorkflowContext) error {
			return SendEventTransactional(ctx, "t", "s", []byte("<a/>"), WithContentType("application/xml"))
		}, "binary", "", []byte("<a/>"), "application/xml"},
		{"list", func(ctx WorkflowContext) error {
			return SendEventTransactional(ctx, "t", "s", []int{1, 2})
		}, "json", "[1,2]", nil, "application/json"},
		{"string with a type", func(ctx WorkflowContext) error {
			return SendEventTransactional(ctx, "t", "s", "hello", WithContentType("text/plain"))
		}, "json", `"hello"`, nil, "text/plain"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, db := newOutboxDataStorage(t)
			require.NoError(t, tc.send(storageContext{s}))
			row := readOutboxRow(t, db)
			require.Equal(t, tc.dataType, row.dataType)
			require.Equal(t, tc.contentType, row.contentType)
			if tc.data == "" {
				require.False(t, row.data.Valid, "event_data of a binary row is NULL")
			} else {
				require.Equal(t, tc.data, row.data.String)
			}
			require.Equal(t, tc.binary, row.binary)
		})
	}
}

type sentRequest struct {
	header http.Header
	body   []byte
}

func relayOneRow(t *testing.T, s storage.Storage) sentRequest {
	t.Helper()
	sent := make(chan sentRequest, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sent <- sentRequest{header: r.Header.Clone(), body: body}
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(srv.Close)
	relayer := NewRelayer(s, RelayerConfig{TargetURL: srv.URL})
	n, err := relayer.RelayOnce(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, n)
	select {
	case req := <-sent:
		return req
	case <-time.After(5 * time.Second):
		t.Fatal("the relayer sent nothing")
		return sentRequest{}
	}
}

func TestRelayer_SendsEachRowAsWritten(t *testing.T) {
	cases := []struct {
		name        string
		write       func(t *testing.T, s storage.Storage, db *sql.DB)
		contentType string
		body        string
	}{
		{"bytes", func(t *testing.T, s storage.Storage, _ *sql.DB) {
			require.NoError(t, SendEventTransactional(storageContext{s}, "t", "s", []byte("\xff\x00abc")))
		}, "application/octet-stream", "\xff\x00abc"},
		{"JSON keeps its numbers", func(t *testing.T, s storage.Storage, _ *sql.DB) {
			require.NoError(t, SendEventTransactional(storageContext{s}, "t", "s",
				map[string]any{"n": jsonNumber("12345678901234567890")}))
		}, "application/json", `{"n":12345678901234567890}`},
		{"a string with text/plain is its text", func(t *testing.T, s storage.Storage, _ *sql.DB) {
			require.NoError(t, SendEventTransactional(storageContext{s}, "t", "s", "hello", WithContentType("text/plain")))
		}, "text/plain", "hello"},
		{"an object with text/plain is its JSON text", func(t *testing.T, s storage.Storage, _ *sql.DB) {
			require.NoError(t, SendEventTransactional(storageContext{s}, "t", "s", map[string]int{"a": 1}, WithContentType("text/plain")))
		}, "text/plain", `{"a":1}`},
		{"null with text/plain is its JSON text", func(t *testing.T, s storage.Storage, _ *sql.DB) {
			require.NoError(t, SendEventTransactional(storageContext{s}, "t", "s", any(nil), WithContentType("text/plain")))
		}, "text/plain", "null"},
		{"a row with an empty data_type is JSON", func(t *testing.T, _ storage.Storage, db *sql.DB) {
			_, err := db.Exec(`INSERT INTO outbox_events (event_id, event_type, event_source, event_data, data_type, content_type, status)
				VALUES ('e1', 't', 's', '{"a":1}', '', 'application/json', 'pending')`)
			require.NoError(t, err)
		}, "application/json", `{"a":1}`},
		{"a NULL JSON row is the JSON null", func(t *testing.T, _ storage.Storage, db *sql.DB) {
			_, err := db.Exec(`INSERT INTO outbox_events (event_id, event_type, event_source, event_data, data_type, content_type, status)
				VALUES ('e1', 't', 's', NULL, 'json', 'application/json', 'pending')`)
			require.NoError(t, err)
		}, "application/json", "null"},
		{"a NULL JSON row with text/plain is its JSON text", func(t *testing.T, _ storage.Storage, db *sql.DB) {
			_, err := db.Exec(`INSERT INTO outbox_events (event_id, event_type, event_source, event_data, data_type, content_type, status)
				VALUES ('e1', 't', 's', NULL, 'json', 'text/plain', 'pending')`)
			require.NoError(t, err)
		}, "text/plain", "null"},
		{"a binary row of another runtime", func(t *testing.T, _ storage.Storage, db *sql.DB) {
			_, err := db.Exec(`INSERT INTO outbox_events (event_id, event_type, event_source, event_data_binary, data_type, content_type, status)
				VALUES ('e1', 't', 's', ?, 'binary', 'image/png', 'pending')`, []byte("\x89PNG"))
			require.NoError(t, err)
		}, "image/png", "\x89PNG"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, db := newOutboxDataStorage(t)
			tc.write(t, s, db)
			req := relayOneRow(t, s)
			require.Equal(t, tc.contentType, req.header.Get("Content-Type"))
			require.Equal(t, tc.body, string(req.body))
			require.Equal(t, "t", req.header.Get("Ce-Type"))
			require.Equal(t, "s", req.header.Get("Ce-Source"))
			require.NotEmpty(t, req.header.Get("Ce-Id"))
			require.NotEmpty(t, req.header.Get("Ce-Time"))
			var status string
			require.NoError(t, db.QueryRow(`SELECT status FROM outbox_events`).Scan(&status))
			require.Equal(t, "published", status)
		})
	}
}

// jsonNumber is a JSON number that a float64 cannot hold.
type jsonNumber string

func (n jsonNumber) MarshalJSON() ([]byte, error) { return []byte(n), nil }
