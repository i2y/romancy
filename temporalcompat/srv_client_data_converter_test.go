package temporalcompat_test

// Ported from the functional tests of Temporal server v1.28.1 (MIT
// license; see NOTICE.md).

// Ported from go.temporal.io/server tests/client_data_converter_test.go
// (v1.28.1, MIT license). Every test in the server file is disabled by the
// server test itself (SkipNow); they are represented by those skips, so the
// custom test data converter they would use is not needed at run time. Its
// exact testcore implementation is not present in the reference inputs.

import "testing"

func TestSrvClientDataConverterClientDataConverter(t *testing.T) {
	t.Skip("server test disabled: SkipNow")
}

func TestSrvClientDataConverterClientDataConverterFailed(t *testing.T) {
	t.Skip("server test disabled: SkipNow")
}

func TestSrvClientDataConverterClientDataConverterWithChild(t *testing.T) {
	t.Skip("server test disabled: SkipNow")
}
