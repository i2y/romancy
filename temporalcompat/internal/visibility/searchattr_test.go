package visibility

import (
	"reflect"
	"strings"
	"testing"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
)

func testPayload(data string, payloadType string) *commonpb.Payload {
	metadata := map[string][]byte{
		"encoding": []byte("json/plain"),
	}
	if payloadType != "" {
		metadata["type"] = []byte(payloadType)
	}
	return &commonpb.Payload{
		Metadata: metadata,
		Data:     []byte(data),
	}
}

func searchAttributes(fields map[string]*commonpb.Payload) *commonpb.SearchAttributes {
	return &commonpb.SearchAttributes{IndexedFields: fields}
}

func TestDecodeSearchAttributesWithMetadataTypes(t *testing.T) {
	instant := time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.UTC)
	tests := []struct {
		name         string
		payloadType  string
		data         string
		wantValue    any
		wantType     Type
		wantTypeName string
	}{
		{
			name:        "keyword",
			payloadType: "Keyword",
			data:        `"x"`,
			wantValue:   "x",
			wantType:    enumspb.INDEXED_VALUE_TYPE_KEYWORD,
		},
		{
			name:        "text",
			payloadType: "Text",
			data:        `"hello world"`,
			wantValue:   "hello world",
			wantType:    enumspb.INDEXED_VALUE_TYPE_TEXT,
		},
		{
			name:        "int",
			payloadType: "Int",
			data:        `42`,
			wantValue:   int64(42),
			wantType:    enumspb.INDEXED_VALUE_TYPE_INT,
		},
		{
			name:        "double",
			payloadType: "Double",
			data:        `1.5`,
			wantValue:   float64(1.5),
			wantType:    enumspb.INDEXED_VALUE_TYPE_DOUBLE,
		},
		{
			name:        "bool",
			payloadType: "Bool",
			data:        `true`,
			wantValue:   true,
			wantType:    enumspb.INDEXED_VALUE_TYPE_BOOL,
		},
		{
			name:        "datetime",
			payloadType: "Datetime",
			data:        `"2026-01-02T03:04:05.123456789Z"`,
			wantValue:   instant,
			wantType:    enumspb.INDEXED_VALUE_TYPE_DATETIME,
		},
		{
			name:        "keyword list",
			payloadType: "KeywordList",
			data:        `["a","b"]`,
			wantValue:   []string{"a", "b"},
			wantType:    enumspb.INDEXED_VALUE_TYPE_KEYWORD_LIST,
		},
		{
			name:        "screaming enum metadata",
			payloadType: "INDEXED_VALUE_TYPE_KEYWORD",
			data:        `"x"`,
			wantValue:   "x",
			wantType:    enumspb.INDEXED_VALUE_TYPE_KEYWORD,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			record, types, err := DecodeSearchAttributes(searchAttributes(map[string]*commonpb.Payload{
				"Field": testPayload(tt.data, tt.payloadType),
			}), nil)
			if err != nil {
				t.Fatalf("DecodeSearchAttributes returned error: %v", err)
			}
			if got := record["Field"]; !reflect.DeepEqual(got, tt.wantValue) {
				t.Fatalf("record[Field] = %#v, want %#v", got, tt.wantValue)
			}
			if got := types["Field"]; got != tt.wantType {
				t.Fatalf("types[Field] = %v, want %v", got, tt.wantType)
			}
		})
	}
}

func TestDecodeSearchAttributesTypesMapPrecedence(t *testing.T) {
	record, types, err := DecodeSearchAttributes(searchAttributes(map[string]*commonpb.Payload{
		"Field": testPayload(`7`, "Keyword"),
	}), map[string]Type{"Field": enumspb.INDEXED_VALUE_TYPE_INT})
	if err != nil {
		t.Fatalf("DecodeSearchAttributes returned error: %v", err)
	}
	if got := record["Field"]; got != int64(7) {
		t.Fatalf("record[Field] = %#v, want int64(7)", got)
	}
	if got := types["Field"]; got != enumspb.INDEXED_VALUE_TYPE_INT {
		t.Fatalf("types[Field] = %v, want Int", got)
	}
}

func TestDecodeSearchAttributesInference(t *testing.T) {
	record, types, err := DecodeSearchAttributes(searchAttributes(map[string]*commonpb.Payload{
		"String":        testPayload(`"x"`, ""),
		"Integer":       testPayload(`42`, ""),
		"IntegralFloat": testPayload(`1.0`, ""),
		"Float":         testPayload(`1.5`, ""),
		"Bool":          testPayload(`false`, ""),
		"List":          testPayload(`["a","b"]`, ""),
		"EmptyList":     testPayload(`[]`, ""),
	}), nil)
	if err != nil {
		t.Fatalf("DecodeSearchAttributes returned error: %v", err)
	}
	wantRecord := Record{
		"String":        "x",
		"Integer":       int64(42),
		"IntegralFloat": int64(1),
		"Float":         float64(1.5),
		"Bool":          false,
		"List":          []string{"a", "b"},
		"EmptyList":     []string{},
	}
	if !reflect.DeepEqual(record, wantRecord) {
		t.Fatalf("record = %#v, want %#v", record, wantRecord)
	}
	wantTypes := map[string]Type{
		"String":        enumspb.INDEXED_VALUE_TYPE_KEYWORD,
		"Integer":       enumspb.INDEXED_VALUE_TYPE_INT,
		"IntegralFloat": enumspb.INDEXED_VALUE_TYPE_INT,
		"Float":         enumspb.INDEXED_VALUE_TYPE_DOUBLE,
		"Bool":          enumspb.INDEXED_VALUE_TYPE_BOOL,
		"List":          enumspb.INDEXED_VALUE_TYPE_KEYWORD_LIST,
		"EmptyList":     enumspb.INDEXED_VALUE_TYPE_KEYWORD_LIST,
	}
	if !reflect.DeepEqual(types, wantTypes) {
		t.Fatalf("types = %#v, want %#v", types, wantTypes)
	}
}

func TestDecodeSearchAttributesSkipsNullAndEmptyPayloads(t *testing.T) {
	record, types, err := DecodeSearchAttributes(searchAttributes(map[string]*commonpb.Payload{
		"Null":       testPayload(`null`, "Keyword"),
		"SpacedNull": testPayload(" \tnull\n", "Keyword"),
		"Empty":      testPayload(``, "Keyword"),
		"NilPayload": nil,
		"Present":    testPayload(`"x"`, "Keyword"),
	}), nil)
	if err != nil {
		t.Fatalf("DecodeSearchAttributes returned error: %v", err)
	}
	want := Record{"Present": "x"}
	if !reflect.DeepEqual(record, want) {
		t.Fatalf("record = %#v, want %#v", record, want)
	}
	if len(types) != 1 || types["Present"] != enumspb.INDEXED_VALUE_TYPE_KEYWORD {
		t.Fatalf("types = %#v, want only Present as Keyword", types)
	}
}

func TestDecodeSearchAttributesNilAndEmpty(t *testing.T) {
	record, types, err := DecodeSearchAttributes(nil, nil)
	if err != nil {
		t.Fatalf("DecodeSearchAttributes(nil) returned error: %v", err)
	}
	if len(record) != 0 || len(types) != 0 {
		t.Fatalf("DecodeSearchAttributes(nil) = %#v, %#v; want empty results", record, types)
	}
}

func TestDecodeSearchAttributesErrors(t *testing.T) {
	tests := []struct {
		name    string
		payload *commonpb.Payload
		types   map[string]Type
	}{
		{
			name:    "malformed JSON",
			payload: testPayload(`{`, "Keyword"),
		},
		{
			name:    "trailing JSON value",
			payload: testPayload(`"x" "y"`, "Keyword"),
		},
		{
			name:    "invalid metadata type",
			payload: testPayload(`"x"`, "NotAType"),
		},
		{
			name:    "unspecified metadata type",
			payload: testPayload(`"x"`, "Unspecified"),
		},
		{
			name:    "keyword type with number",
			payload: testPayload(`1`, "Keyword"),
		},
		{
			name:    "int type with string",
			payload: testPayload(`"1"`, "Int"),
		},
		{
			name:    "int type with fraction",
			payload: testPayload(`1.5`, "Int"),
		},
		{
			name:    "double type with bool",
			payload: testPayload(`true`, "Double"),
		},
		{
			name:    "bool type with string",
			payload: testPayload(`"true"`, "Bool"),
		},
		{
			name:    "bad datetime",
			payload: testPayload(`"tomorrow"`, "Datetime"),
		},
		{
			name:    "keyword list with mixed elements",
			payload: testPayload(`["a",1]`, "KeywordList"),
		},
		{
			name:    "mixed array has no inferable type",
			payload: testPayload(`["a",1]`, ""),
		},
		{
			name:    "object has no inferable type",
			payload: testPayload(`{"x":1}`, ""),
		},
		{
			name:    "types map unspecified type",
			payload: testPayload(`"x"`, ""),
			types:   map[string]Type{"Field": enumspb.INDEXED_VALUE_TYPE_UNSPECIFIED},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := DecodeSearchAttributes(searchAttributes(map[string]*commonpb.Payload{
				"Field": tt.payload,
			}), tt.types)
			if err == nil {
				t.Fatal("DecodeSearchAttributes succeeded; want error")
			}
			if !strings.Contains(err.Error(), "Field") {
				t.Fatalf("error %q does not identify the field", err)
			}
		})
	}
}
