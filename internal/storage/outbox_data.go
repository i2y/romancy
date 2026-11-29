package storage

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
