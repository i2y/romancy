package visibility

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strconv"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
)

// DecodeSearchAttributes turns the payloads of a Temporal SearchAttributes
// message into Record values. It returns the record and the type it used for
// each field.
func DecodeSearchAttributes(sa *commonpb.SearchAttributes, types map[string]Type) (Record, map[string]Type, error) {
	record := make(Record)
	decodedTypes := make(map[string]Type)
	if sa == nil {
		return record, decodedTypes, nil
	}

	fields := sa.GetIndexedFields()
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		payload := fields[name]
		if payload == nil {
			continue
		}
		data := bytes.TrimSpace(payload.GetData())
		if len(data) == 0 || string(data) == "null" {
			continue
		}

		decoded, err := decodePayloadJSON(data)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid search attribute %q: malformed JSON: %w", name, err)
		}
		typ, err := payloadValueType(name, payload, decoded, types)
		if err != nil {
			return nil, nil, err
		}
		value, err := convertPayloadValue(name, typ, decoded)
		if err != nil {
			return nil, nil, err
		}
		record[name] = value
		decodedTypes[name] = typ
	}
	return record, decodedTypes, nil
}

func decodePayloadJSON(data []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("multiple JSON values")
		}
		return nil, err
	}
	return value, nil
}

func payloadValueType(name string, payload *commonpb.Payload, decoded any, types map[string]Type) (Type, error) {
	if types != nil {
		if typ, ok := types[name]; ok {
			return typ, nil
		}
	}
	if rawType, ok := payload.GetMetadata()["type"]; ok {
		metadataType := string(rawType)
		typ, err := enumspb.IndexedValueTypeFromString(metadataType)
		if err != nil || typ == enumspb.INDEXED_VALUE_TYPE_UNSPECIFIED {
			return enumspb.INDEXED_VALUE_TYPE_UNSPECIFIED, fmt.Errorf("invalid search attribute %q: invalid type metadata %q", name, metadataType)
		}
		return typ, nil
	}
	return inferPayloadType(name, decoded)
}

func inferPayloadType(name string, value any) (Type, error) {
	switch typed := value.(type) {
	case string:
		return enumspb.INDEXED_VALUE_TYPE_KEYWORD, nil
	case json.Number:
		if _, ok := integerNumber(typed.String()); ok {
			return enumspb.INDEXED_VALUE_TYPE_INT, nil
		}
		return enumspb.INDEXED_VALUE_TYPE_DOUBLE, nil
	case bool:
		return enumspb.INDEXED_VALUE_TYPE_BOOL, nil
	case []any:
		for _, element := range typed {
			if _, ok := element.(string); !ok {
				return enumspb.INDEXED_VALUE_TYPE_UNSPECIFIED, fmt.Errorf("invalid search attribute %q: cannot infer a type from a mixed array", name)
			}
		}
		return enumspb.INDEXED_VALUE_TYPE_KEYWORD_LIST, nil
	default:
		return enumspb.INDEXED_VALUE_TYPE_UNSPECIFIED, fmt.Errorf("invalid search attribute %q: cannot infer a search attribute type", name)
	}
}

func convertPayloadValue(name string, typ Type, value any) (any, error) {
	mismatch := func() (any, error) {
		return nil, fmt.Errorf("invalid search attribute %q: JSON value %v does not match type %s", name, value, typeName(typ))
	}

	switch typ {
	case enumspb.INDEXED_VALUE_TYPE_KEYWORD, enumspb.INDEXED_VALUE_TYPE_TEXT:
		typed, ok := value.(string)
		if !ok {
			return mismatch()
		}
		return typed, nil
	case enumspb.INDEXED_VALUE_TYPE_INT:
		number, ok := value.(json.Number)
		if !ok {
			return mismatch()
		}
		integer, ok := integerNumber(number.String())
		if !ok {
			return mismatch()
		}
		return integer, nil
	case enumspb.INDEXED_VALUE_TYPE_DOUBLE:
		number, ok := value.(json.Number)
		if !ok {
			return mismatch()
		}
		float, err := strconv.ParseFloat(number.String(), 64)
		if err != nil {
			return mismatch()
		}
		return float, nil
	case enumspb.INDEXED_VALUE_TYPE_BOOL:
		typed, ok := value.(bool)
		if !ok {
			return mismatch()
		}
		return typed, nil
	case enumspb.INDEXED_VALUE_TYPE_DATETIME:
		typed, ok := value.(string)
		if !ok {
			return mismatch()
		}
		instant, err := time.Parse(time.RFC3339Nano, typed)
		if err != nil {
			return mismatch()
		}
		return instant, nil
	case enumspb.INDEXED_VALUE_TYPE_KEYWORD_LIST:
		array, ok := value.([]any)
		if !ok {
			return mismatch()
		}
		list := make([]string, 0, len(array))
		for _, element := range array {
			text, ok := element.(string)
			if !ok {
				return mismatch()
			}
			list = append(list, text)
		}
		return list, nil
	default:
		return nil, fmt.Errorf("invalid search attribute %q: unsupported type %s", name, typeName(typ))
	}
}
