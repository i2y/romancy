package romancy

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/i2y/romancy/internal/storage"
	"github.com/i2y/romancy/outbox"
)

// What the outbox relayer sends, the CloudEvents ingress reads back as it
// was written (SEMANTICS §3c, §3d): bytes as bytes, JSON as the same JSON,
// and a string sent with text/plain as the same string.

type outboxStorageContext struct{ s storage.Storage }

func (c outboxStorageContext) Context() interface{ Done() <-chan struct{} } {
	return context.Background()
}
func (c outboxStorageContext) InstanceID() string       { return "outbox-roundtrip" }
func (c outboxStorageContext) Storage() storage.Storage { return c.s }

func TestOutboxRoundTripThroughTheIngress(t *testing.T) {
	app := startTargetedTestApp(t, func(app *App) {})
	srv := httptest.NewServer(app.Handler())
	t.Cleanup(srv.Close)

	ctx := outboxStorageContext{app.storage}
	require.NoError(t, outbox.SendEventTransactional(ctx, "rt.bytes", "test", []byte("\xff\x00abc")))
	require.NoError(t, outbox.SendEventTransactional(ctx, "rt.json", "test", map[string]any{"a": []int{1, 2}}))
	require.NoError(t, outbox.SendEventTransactional(ctx, "rt.text", "test", "hello", outbox.WithContentType("text/plain")))

	relayer := outbox.NewRelayer(app.storage, outbox.RelayerConfig{TargetURL: srv.URL})
	sent, err := relayer.RelayOnce(context.Background())
	require.NoError(t, err)
	require.Equal(t, 3, sent)

	require.Equal(t, "bytes ff00616263", storedData(t, app, "rt.bytes"))
	require.Equal(t, `json {"a":[1,2]}`, storedData(t, app, "rt.json"))
	require.Equal(t, `json "hello"`, storedData(t, app, "rt.text"))
	contentTypes := map[string]string{
		"rt.bytes": "application/octet-stream",
		"rt.json":  "application/json",
		"rt.text":  "text/plain",
	}
	for channel, contentType := range contentTypes {
		messages := storedMessages(t, app, channel)
		var metadata map[string]any
		require.NoError(t, json.Unmarshal(messages[0].Metadata, &metadata), channel)
		require.Equal(t, "test", metadata["ce_source"], channel)
		require.Equal(t, contentType, metadata["ce_datacontenttype"], channel)
		require.NotEmpty(t, metadata["ce_time"], channel)
	}
}
