package storage

import "database/sql"

// outboxDataColumns are the event_data and event_data_binary values and the
// data_type of an outbox row (SEMANTICS §3d): a binary row keeps its bytes
// in event_data_binary, any other row is JSON, with its text in event_data.
func outboxDataColumns(event *OutboxEvent) (data, binary any, dataType string) {
	if event.DataType == DataTypeBinary {
		bytes := event.EventDataBinary
		if bytes == nil {
			bytes = []byte{}
		}
		return nil, bytes, DataTypeBinary
	}
	return string(event.EventData), nil, DataTypeJSON
}

// outboxEventData is the EventData of an outbox row read from its
// event_data column. In a row whose data_type is not binary, NULL is the
// JSON null: shikibu 0.4 and earlier wrote a nil payload that way. A binary
// row has no JSON data, so its EventData stays nil.
func outboxEventData(dataType string, eventData sql.NullString) []byte {
	if dataType == DataTypeBinary {
		return nil
	}
	if eventData.Valid {
		return []byte(eventData.String)
	}
	return []byte("null")
}
