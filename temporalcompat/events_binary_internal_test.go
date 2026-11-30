package temporalcompat

import (
	"testing"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	historypb "go.temporal.io/api/history/v1"
	"google.golang.org/protobuf/proto"
)

// TestEncodeEventsRoundTrip: encodeEvents and decodeEvents keep a list of
// history events exactly, payloads, failure, search attributes and header
// included; an empty list has no events.
func TestEncodeEventsRoundTrip(t *testing.T) {
	t.Parallel()
	at := time.Unix(1_800_000_000, 123_000_000).UTC()
	payload := &commonpb.Payload{Metadata: map[string][]byte{"encoding": []byte("json/plain")}, Data: []byte(`"input"`)}
	headerPayload := &commonpb.Payload{Metadata: map[string][]byte{"encoding": []byte("binary/null")}, Data: []byte("header")}
	searchPayload := &commonpb.Payload{Metadata: map[string][]byte{"encoding": []byte("json/plain"), "type": []byte("Keyword")}, Data: []byte(`"blue"`)}
	events := []*historypb.HistoryEvent{
		newEvent(at, &historypb.WorkflowExecutionSignaledEventAttributes{
			SignalName: "signal", Input: &commonpb.Payloads{Payloads: []*commonpb.Payload{payload}},
			Header: &commonpb.Header{Fields: map[string]*commonpb.Payload{"h": headerPayload}}, Identity: "tester",
		}),
		newEvent(at, &historypb.ActivityTaskFailedEventAttributes{
			Failure: &failurepb.Failure{Message: "boom", FailureInfo: &failurepb.Failure_ApplicationFailureInfo{
				ApplicationFailureInfo: &failurepb.ApplicationFailureInfo{Type: "test-failure", NonRetryable: true},
			}},
			ScheduledEventId: 5, Identity: "worker", RetryState: enumspb.RETRY_STATE_NON_RETRYABLE_FAILURE,
		}),
		newEvent(at, &historypb.UpsertWorkflowSearchAttributesEventAttributes{
			WorkflowTaskCompletedEventId: 4,
			SearchAttributes:             &commonpb.SearchAttributes{IndexedFields: map[string]*commonpb.Payload{"CustomKeywordField": searchPayload}},
		}),
	}
	for i, event := range events {
		event.EventId = int64(i + 1)
		event.TaskId = int64(100 + i)
	}

	got, err := decodeEvents(encodeEvents(events))
	if err != nil {
		t.Fatalf("decode the encoded events: %v", err)
	}
	if len(got) != len(events) {
		t.Fatalf("decoded %d events, want %d", len(got), len(events))
	}
	for i := range events {
		if !proto.Equal(got[i], events[i]) {
			t.Fatalf("event %d decoded as\n%v\nwant\n%v", i+1, got[i], events[i])
		}
	}
	for name, encoded := range map[string][]byte{"an empty list": encodeEvents(nil), "nil input": nil} {
		got, err := decodeEvents(encoded)
		if err != nil {
			t.Fatalf("decode %s: %v", name, err)
		}
		if len(got) != 0 {
			t.Fatalf("decode %s: %d events, want none", name, len(got))
		}
	}
}
