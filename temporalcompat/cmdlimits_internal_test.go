package temporalcompat

import (
	"testing"

	commandpb "go.temporal.io/api/command/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
)

// TestMergePayloadsAsServer: the server's payload.MergeMapOfPayload removes
// a key whose new data is empty or an empty list, whatever its encoding,
// and keeps JSON null.
func TestMergePayloadsAsServer(t *testing.T) {
	jsonPlain := map[string][]byte{"encoding": []byte("json/plain")}
	got := mergePayloads(map[string]*commonpb.Payload{
		"kept": {Data: []byte(`"a"`)}, "null": {Data: []byte(`"b"`)}, "list": {Data: []byte(`["c"]`)}, "nil": {Data: []byte(`1`)},
	}, map[string]*commonpb.Payload{
		"null": {Metadata: jsonPlain, Data: []byte("null")},
		"list": {Metadata: jsonPlain, Data: []byte("[]")},
		"nil":  {Metadata: map[string][]byte{"encoding": []byte("binary/null")}},
		"new":  {Metadata: jsonPlain, Data: []byte(`2`)},
	})
	if len(got) != 3 || string(got["kept"].GetData()) != `"a"` || string(got["null"].GetData()) != "null" || string(got["new"].GetData()) != "2" {
		t.Fatalf("merged = %v, want kept, null (JSON null) and new", got)
	}
}

func TestCommandSequenceUnknownType(t *testing.T) {
	err := commandSequence([]*commandpb.Command{{CommandType: enumspb.COMMAND_TYPE_UNSPECIFIED}})
	bad, ok := err.(*badCommand)
	if !ok || !bad.drop || bad.msg != "unknown command type: Unspecified" {
		t.Fatalf("commandSequence = %#v, want the server's refusal of an unknown command", err)
	}
}
