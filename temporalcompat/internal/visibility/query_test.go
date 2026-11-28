package visibility

import (
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
)

func testTypes() map[string]Type {
	types := make(map[string]Type, len(SystemAttributes)+8)
	for name, typ := range SystemAttributes {
		types[name] = typ
	}
	types["CustomKeywordField"] = enumspb.INDEXED_VALUE_TYPE_KEYWORD
	types["CustomTextField"] = enumspb.INDEXED_VALUE_TYPE_TEXT
	types["CustomIntField"] = enumspb.INDEXED_VALUE_TYPE_INT
	types["CustomDoubleField"] = enumspb.INDEXED_VALUE_TYPE_DOUBLE
	types["CustomBoolField"] = enumspb.INDEXED_VALUE_TYPE_BOOL
	types["CustomDatetimeField"] = enumspb.INDEXED_VALUE_TYPE_DATETIME
	types["CustomKeywordListField"] = enumspb.INDEXED_VALUE_TYPE_KEYWORD_LIST
	types["Name With Space"] = enumspb.INDEXED_VALUE_TYPE_KEYWORD
	types["weird.name"] = enumspb.INDEXED_VALUE_TYPE_KEYWORD
	return types
}

func mustParse(t *testing.T, query string) *Query {
	t.Helper()
	parsed, err := Parse(query, testTypes())
	if err != nil {
		t.Fatalf("Parse(%q) returned error: %v", query, err)
	}
	return parsed
}

func TestSystemAttributes(t *testing.T) {
	keyword := enumspb.INDEXED_VALUE_TYPE_KEYWORD
	datetime := enumspb.INDEXED_VALUE_TYPE_DATETIME
	integer := enumspb.INDEXED_VALUE_TYPE_INT
	boolean := enumspb.INDEXED_VALUE_TYPE_BOOL
	keywordList := enumspb.INDEXED_VALUE_TYPE_KEYWORD_LIST
	expected := map[string]Type{
		"WorkflowId":                         keyword,
		"RunId":                              keyword,
		"WorkflowType":                       keyword,
		"ExecutionStatus":                    keyword,
		"TaskQueue":                          keyword,
		"BatcherUser":                        keyword,
		"BatcherNamespace":                   keyword,
		"TemporalScheduledById":              keyword,
		"TemporalNamespaceDivision":          keyword,
		"ParentWorkflowId":                   keyword,
		"ParentRunId":                        keyword,
		"RootWorkflowId":                     keyword,
		"RootRunId":                          keyword,
		"TemporalWorkerDeploymentVersion":    keyword,
		"TemporalWorkerDeployment":           keyword,
		"TemporalWorkflowVersioningBehavior": keyword,
		"StartTime":                          datetime,
		"ExecutionTime":                      datetime,
		"CloseTime":                          datetime,
		"TemporalScheduledStartTime":         datetime,
		"HistoryLength":                      integer,
		"HistorySizeBytes":                   integer,
		"ExecutionDuration":                  integer,
		"StateTransitionCount":               integer,
		"TemporalSchedulePaused":             boolean,
		"TemporalChangeVersion":              keywordList,
		"BinaryChecksums":                    keywordList,
		"BuildIds":                           keywordList,
	}
	if !reflect.DeepEqual(SystemAttributes, expected) {
		t.Fatalf("SystemAttributes mismatch\ngot:  %#v\nwant: %#v", SystemAttributes, expected)
	}
}

func TestParseValidForms(t *testing.T) {
	queries := []string{
		"",
		" \t\n ",
		"CustomKeywordField = 'a'",
		"CustomKeywordField != 'a'",
		"CustomKeywordField <> 'a'",
		"CustomKeywordField > 'a'",
		"CustomKeywordField >= 'a'",
		"CustomKeywordField < 'a'",
		"CustomKeywordField <= 'a'",
		"CustomKeywordField IN ('a', 'b')",
		"CustomKeywordField NOT IN ('a', 'b')",
		"CustomIntField BETWEEN 1 AND 10",
		"CustomIntField NOT BETWEEN 1 AND 10",
		"CustomKeywordField STARTS_WITH 'pre'",
		"CustomKeywordField NOT STARTS_WITH 'pre'",
		"CustomKeywordListField STARTS_WITH 'pre'",
		"CustomKeywordField IS NULL",
		"CustomKeywordField IS NOT NULL",
		"CustomBoolField = TRUE",
		"CustomBoolField = false",
		"CustomDoubleField = -1.5e2",
		"ExecutionStatus = 'timedout'",
		"NOT (CustomKeywordField = 'a')",
		"(CustomKeywordField = 'a' OR CustomIntField = 1) AND CustomBoolField = TRUE",
		"ORDER BY StartTime",
		"ORDER BY StartTime ASC, CloseTime DESC",
		"CustomKeywordField = 'a' ORDER BY StartTime DESC",
		"order by StartTime desc",
		"weird.name = 'dot'",
		"`Name With Space` = 'space'",
	}
	for _, query := range queries {
		t.Run(query, func(t *testing.T) {
			if _, err := Parse(query, testTypes()); err != nil {
				t.Fatalf("Parse(%q) returned error: %v", query, err)
			}
		})
	}
}

func TestParseErrors(t *testing.T) {
	tests := []struct {
		name  string
		query string
		exact string
	}{
		{
			name:  "unknown attribute",
			query: "Foo = 'x'",
			exact: `invalid query: unknown search attribute "Foo"`,
		},
		{
			name:  "unsupported text range operator",
			query: "CustomTextField > 'x'",
			exact: `invalid query: operator ">" is not supported for Text attribute "CustomTextField"`,
		},
		{
			name:  "unsupported int starts with",
			query: "CustomIntField STARTS_WITH '1'",
		},
		{
			name:  "unsupported bool range operator",
			query: "CustomBoolField > TRUE",
		},
		{
			name:  "unsupported keyword list between",
			query: "CustomKeywordListField BETWEEN 'a' AND 'z'",
		},
		{
			name:  "unsupported datetime starts with",
			query: "StartTime STARTS_WITH '2026-01-01T00:00:00Z'",
		},
		{
			name:  "number literal for keyword",
			query: "WorkflowType = 3",
		},
		{
			name:  "string literal for int",
			query: "CustomIntField = '3'",
		},
		{
			name:  "fractional literal for int",
			query: "CustomIntField = 1.5",
		},
		{
			name:  "string literal for double",
			query: "CustomDoubleField = '1.5'",
		},
		{
			name:  "bad bool string",
			query: "CustomBoolField = 'yes'",
		},
		{
			name:  "bad datetime string",
			query: "StartTime = 'not a time'",
		},
		{
			name:  "bad execution status",
			query: "ExecutionStatus = 'Foo'",
			exact: `invalid query: invalid ExecutionStatus value "Foo"`,
		},
		{
			name:  "unterminated string",
			query: "WorkflowType = 'abc",
		},
		{
			name:  "unterminated backtick name",
			query: "`WorkflowType = 'abc'",
		},
		{
			name:  "trailing tokens",
			query: "WorkflowType = 'abc' extra",
		},
		{
			name:  "and with nothing after it",
			query: "WorkflowType = 'abc' AND",
		},
		{
			name:  "empty in list",
			query: "WorkflowType IN ()",
		},
		{
			name:  "order by text",
			query: "ORDER BY CustomTextField",
		},
		{
			name:  "order by keyword list",
			query: "ORDER BY CustomKeywordListField",
		},
		{
			name:  "order without by",
			query: "WorkflowType = 'abc' ORDER StartTime",
		},
		{
			name:  "order by without attribute",
			query: "ORDER BY",
		},
		{
			name:  "invalid number",
			query: "CustomDoubleField = 1e",
		},
		{
			name:  "missing in right parenthesis",
			query: "WorkflowType IN ('a'",
		},
		{
			name:  "missing between and",
			query: "CustomIntField BETWEEN 1 2",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse(tt.query, testTypes())
			if err == nil {
				t.Fatalf("Parse(%q) succeeded; want error", tt.query)
			}
			if !strings.HasPrefix(err.Error(), "invalid query: ") {
				t.Fatalf("Parse(%q) error %q does not start with invalid query prefix", tt.query, err)
			}
			if tt.exact != "" && err.Error() != tt.exact {
				t.Fatalf("Parse(%q) error = %q, want %q", tt.query, err, tt.exact)
			}
		})
	}
}

func TestMatch(t *testing.T) {
	instant := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	tests := []struct {
		name   string
		query  string
		record Record
		want   bool
	}{
		{
			name:   "keyword equality true",
			query:  "CustomKeywordField = 'alpha'",
			record: Record{"CustomKeywordField": "alpha"},
			want:   true,
		},
		{
			name:   "keyword equality is case sensitive",
			query:  "CustomKeywordField = 'alpha'",
			record: Record{"CustomKeywordField": "Alpha"},
			want:   false,
		},
		{
			name:   "keyword not equal true",
			query:  "CustomKeywordField != 'alpha'",
			record: Record{"CustomKeywordField": "beta"},
			want:   true,
		},
		{
			name:   "keyword angle bracket not equal false",
			query:  "CustomKeywordField <> 'alpha'",
			record: Record{"CustomKeywordField": "alpha"},
			want:   false,
		},
		{
			name:   "keyword greater lexical true",
			query:  "CustomKeywordField > 'alpha'",
			record: Record{"CustomKeywordField": "beta"},
			want:   true,
		},
		{
			name:   "keyword less lexical false",
			query:  "CustomKeywordField < 'alpha'",
			record: Record{"CustomKeywordField": "beta"},
			want:   false,
		},
		{
			name:   "keyword between inclusive",
			query:  "CustomKeywordField BETWEEN 'b' AND 'd'",
			record: Record{"CustomKeywordField": "d"},
			want:   true,
		},
		{
			name:   "keyword not between",
			query:  "CustomKeywordField NOT BETWEEN 'b' AND 'd'",
			record: Record{"CustomKeywordField": "z"},
			want:   true,
		},
		{
			name:   "keyword in true",
			query:  "CustomKeywordField IN ('a', 'b')",
			record: Record{"CustomKeywordField": "b"},
			want:   true,
		},
		{
			name:   "keyword in false",
			query:  "CustomKeywordField IN ('a', 'b')",
			record: Record{"CustomKeywordField": "c"},
			want:   false,
		},
		{
			name:   "keyword not in true",
			query:  "CustomKeywordField NOT IN ('a', 'b')",
			record: Record{"CustomKeywordField": "c"},
			want:   true,
		},
		{
			name:   "keyword starts with true",
			query:  "CustomKeywordField STARTS_WITH 'order-'",
			record: Record{"CustomKeywordField": "order-42"},
			want:   true,
		},
		{
			name:   "keyword starts with false",
			query:  "CustomKeywordField STARTS_WITH 'order-'",
			record: Record{"CustomKeywordField": "invoice-42"},
			want:   false,
		},
		{
			name:   "keyword not starts with true",
			query:  "CustomKeywordField NOT STARTS_WITH 'order-'",
			record: Record{"CustomKeywordField": "invoice-42"},
			want:   true,
		},
		{
			name:   "execution status canonicalized",
			query:  "ExecutionStatus = 'rUnNiNg'",
			record: Record{"ExecutionStatus": "Running"},
			want:   true,
		},
		{
			name:   "execution status in canonicalized",
			query:  "ExecutionStatus IN ('completed', 'FAILED')",
			record: Record{"ExecutionStatus": "Failed"},
			want:   true,
		},
		{
			name:   "text equality matches tokens in any order",
			query:  "CustomTextField = 'fox quick'",
			record: Record{"CustomTextField": "The quick-brown FOX jumped"},
			want:   true,
		},
		{
			name:   "text equality requires whole tokens",
			query:  "CustomTextField = 'fox'",
			record: Record{"CustomTextField": "foxes"},
			want:   false,
		},
		{
			name:   "text equality requires every literal token",
			query:  "CustomTextField = 'fox missing'",
			record: Record{"CustomTextField": "quick fox"},
			want:   false,
		},
		{
			name:   "text not equal",
			query:  "CustomTextField != 'fox'",
			record: Record{"CustomTextField": "quick brown"},
			want:   true,
		},
		{
			name:   "text in",
			query:  "CustomTextField IN ('missing', 'fox quick')",
			record: Record{"CustomTextField": "quick fox"},
			want:   true,
		},
		{
			name:   "text not in",
			query:  "CustomTextField NOT IN ('missing', 'fox quick')",
			record: Record{"CustomTextField": "quick brown"},
			want:   true,
		},
		{
			name:   "keyword list equality means contains",
			query:  "CustomKeywordListField = 'beta'",
			record: Record{"CustomKeywordListField": []string{"alpha", "beta"}},
			want:   true,
		},
		{
			name:   "keyword list equality false",
			query:  "CustomKeywordListField = 'gamma'",
			record: Record{"CustomKeywordListField": []string{"alpha", "beta"}},
			want:   false,
		},
		{
			name:   "keyword list not equal true",
			query:  "CustomKeywordListField != 'gamma'",
			record: Record{"CustomKeywordListField": []string{"alpha", "beta"}},
			want:   true,
		},
		{
			name:   "keyword list in any",
			query:  "CustomKeywordListField IN ('gamma', 'beta')",
			record: Record{"CustomKeywordListField": []string{"alpha", "beta"}},
			want:   true,
		},
		{
			name:   "keyword list not in",
			query:  "CustomKeywordListField NOT IN ('gamma', 'delta')",
			record: Record{"CustomKeywordListField": []string{"alpha", "beta"}},
			want:   true,
		},
		{
			name:   "keyword list starts with any element",
			query:  "CustomKeywordListField STARTS_WITH 'be'",
			record: Record{"CustomKeywordListField": []string{"alpha", "beta"}},
			want:   true,
		},
		{
			name:   "keyword list not starts with",
			query:  "CustomKeywordListField NOT STARTS_WITH 'ga'",
			record: Record{"CustomKeywordListField": []string{"alpha", "beta"}},
			want:   true,
		},
		{
			name:   "int equality",
			query:  "CustomIntField = 42",
			record: Record{"CustomIntField": int64(42)},
			want:   true,
		},
		{
			name:   "int range",
			query:  "CustomIntField >= 42",
			record: Record{"CustomIntField": int64(42)},
			want:   true,
		},
		{
			name:   "int less false",
			query:  "CustomIntField < 42",
			record: Record{"CustomIntField": int64(42)},
			want:   false,
		},
		{
			name:   "int between",
			query:  "CustomIntField BETWEEN 1 AND 10",
			record: Record{"CustomIntField": int64(10)},
			want:   true,
		},
		{
			name:   "int in",
			query:  "CustomIntField IN (1, 42, 100)",
			record: Record{"CustomIntField": int64(42)},
			want:   true,
		},
		{
			name:   "execution duration hour minute string",
			query:  "ExecutionDuration = '1h30m'",
			record: Record{"ExecutionDuration": int64(90 * time.Minute)},
			want:   true,
		},
		{
			name:   "execution duration seconds string",
			query:  "ExecutionDuration = '90s'",
			record: Record{"ExecutionDuration": int64(90 * time.Second)},
			want:   true,
		},
		{
			name:   "double exponent equality",
			query:  "CustomDoubleField = 2.5e2",
			record: Record{"CustomDoubleField": float64(250)},
			want:   true,
		},
		{
			name:   "double comparison",
			query:  "CustomDoubleField < 2.5",
			record: Record{"CustomDoubleField": float64(2.25)},
			want:   true,
		},
		{
			name:   "bool true literal",
			query:  "CustomBoolField = TRUE",
			record: Record{"CustomBoolField": true},
			want:   true,
		},
		{
			name:   "bool false literal lowercase keyword",
			query:  "CustomBoolField = false",
			record: Record{"CustomBoolField": false},
			want:   true,
		},
		{
			name:   "bool string literal",
			query:  "CustomBoolField = 'true'",
			record: Record{"CustomBoolField": true},
			want:   true,
		},
		{
			name:   "bool in",
			query:  "CustomBoolField IN (TRUE)",
			record: Record{"CustomBoolField": true},
			want:   true,
		},
		{
			name:   "datetime equality across zones",
			query:  "CustomDatetimeField = '2026-01-02T12:04:05+09:00'",
			record: Record{"CustomDatetimeField": instant},
			want:   true,
		},
		{
			name:   "datetime range",
			query:  "CustomDatetimeField > '2026-01-01T00:00:00Z'",
			record: Record{"CustomDatetimeField": instant},
			want:   true,
		},
		{
			name:   "datetime unix nanoseconds",
			query:  "CustomDatetimeField = 123456789",
			record: Record{"CustomDatetimeField": time.Unix(0, 123456789).UTC()},
			want:   true,
		},
		{
			name:   "datetime between",
			query:  "CustomDatetimeField BETWEEN '2026-01-01T00:00:00Z' AND '2026-01-03T00:00:00Z'",
			record: Record{"CustomDatetimeField": instant},
			want:   true,
		},
		{
			name:   "is null missing",
			query:  "CustomKeywordField IS NULL",
			record: Record{},
			want:   true,
		},
		{
			name:   "is null nil",
			query:  "CustomKeywordField IS NULL",
			record: Record{"CustomKeywordField": nil},
			want:   true,
		},
		{
			name:   "is null false for present value",
			query:  "CustomKeywordField IS NULL",
			record: Record{"CustomKeywordField": "alpha"},
			want:   false,
		},
		{
			name:   "is not null true",
			query:  "CustomKeywordField IS NOT NULL",
			record: Record{"CustomKeywordField": "alpha"},
			want:   true,
		},
		{
			name:   "is not null false",
			query:  "CustomKeywordField IS NOT NULL",
			record: Record{},
			want:   false,
		},
		{
			name:   "not equal on null is false",
			query:  "CustomKeywordField != 'alpha'",
			record: Record{},
			want:   false,
		},
		{
			name:   "not equality on null is false",
			query:  "NOT (CustomKeywordField = 'alpha')",
			record: Record{},
			want:   false,
		},
		{
			name:   "not equality on nonnull different value is true",
			query:  "NOT (CustomKeywordField = 'alpha')",
			record: Record{"CustomKeywordField": "beta"},
			want:   true,
		},
		{
			name:   "unknown or true is true",
			query:  "CustomKeywordField = 'x' OR CustomIntField = 1",
			record: Record{"CustomIntField": int64(1)},
			want:   true,
		},
		{
			name:   "unknown and true does not match",
			query:  "CustomKeywordField = 'x' AND CustomIntField = 1",
			record: Record{"CustomIntField": int64(1)},
			want:   false,
		},
		{
			name:   "and has higher precedence than or",
			query:  "CustomKeywordField = 'yes' OR CustomIntField = 1 AND CustomBoolField = TRUE",
			record: Record{"CustomKeywordField": "yes", "CustomIntField": int64(1), "CustomBoolField": false},
			want:   true,
		},
		{
			name:   "parentheses override precedence",
			query:  "(CustomKeywordField = 'yes' OR CustomIntField = 1) AND CustomBoolField = TRUE",
			record: Record{"CustomKeywordField": "yes", "CustomIntField": int64(1), "CustomBoolField": false},
			want:   false,
		},
		{
			name:   "keywords are case insensitive",
			query:  "CustomKeywordField = 'yes' aNd CustomIntField = 1 oR CustomBoolField = TRUE",
			record: Record{"CustomKeywordField": "yes", "CustomIntField": int64(1)},
			want:   true,
		},
		{
			name:   "backtick attribute name",
			query:  "`Name With Space` = ' spaced '",
			record: Record{"Name With Space": " spaced "},
			want:   true,
		},
		{
			name:   "dotted attribute name",
			query:  "weird.name = 'dots'",
			record: Record{"weird.name": "dots"},
			want:   true,
		},
		{
			name:   "single quote doubled escape",
			query:  "CustomKeywordField = 'it''s'",
			record: Record{"CustomKeywordField": "it's"},
			want:   true,
		},
		{
			name:   "single quote backslash escape",
			query:  "CustomKeywordField = 'it\\'s'",
			record: Record{"CustomKeywordField": "it's"},
			want:   true,
		},
		{
			name:   "double quote doubled escape",
			query:  `CustomKeywordField = "a""b"`,
			record: Record{"CustomKeywordField": `a"b`},
			want:   true,
		},
		{
			name:   "double quote backslash escape",
			query:  `CustomKeywordField = "a\"b"`,
			record: Record{"CustomKeywordField": `a"b`},
			want:   true,
		},
		{
			name:   "backslash escape",
			query:  `CustomKeywordField = 'a\\b'`,
			record: Record{"CustomKeywordField": `a\b`},
			want:   true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parsed := mustParse(t, tt.query)
			if got := parsed.Match(tt.record); got != tt.want {
				t.Fatalf("Match(%q, %#v) = %v, want %v", tt.query, tt.record, got, tt.want)
			}
		})
	}
}

func TestRealisticQueries(t *testing.T) {
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	record := Record{
		"WorkflowType":       "OrderWorkflow",
		"ExecutionStatus":    "Running",
		"StartTime":          start,
		"WorkflowId":         "order-42",
		"CustomKeywordField": "b",
		"CustomIntField":     int64(7),
	}
	queries := []string{
		"WorkflowType = 'OrderWorkflow' AND ExecutionStatus = 'Running' AND StartTime > '2026-01-01T00:00:00Z'",
		"WorkflowId STARTS_WITH 'order-' ORDER BY StartTime DESC",
		"CustomKeywordField IN ('a', 'b') AND CustomIntField BETWEEN 1 AND 10",
	}
	for _, query := range queries {
		t.Run(query, func(t *testing.T) {
			parsed := mustParse(t, query)
			if !parsed.Match(record) {
				t.Fatalf("Match(%q) = false, want true", query)
			}
		})
	}
}

func TestHasOrderBy(t *testing.T) {
	withOrder := mustParse(t, "WorkflowType = 'x' ORDER BY StartTime DESC")
	if !withOrder.HasOrderBy() {
		t.Fatal("HasOrderBy() = false, want true")
	}
	withoutOrder := mustParse(t, "WorkflowType = 'x'")
	if withoutOrder.HasOrderBy() {
		t.Fatal("HasOrderBy() = true, want false")
	}
	orderOnly := mustParse(t, "ORDER BY StartTime")
	if !orderOnly.HasOrderBy() {
		t.Fatal("HasOrderBy() = false for ORDER BY-only query, want true")
	}
}

func TestCompareDefaultOrder(t *testing.T) {
	parsed := mustParse(t, "")
	at := func(hour int) time.Time {
		return time.Date(2026, 1, 2, hour, 0, 0, 0, time.UTC)
	}
	records := []Record{
		{"RunId": "closed-old", "CloseTime": at(1), "StartTime": at(4)},
		{"RunId": "closed-mid-b", "CloseTime": at(2), "StartTime": at(1)},
		{"RunId": "closed-mid-newstart", "CloseTime": at(2), "StartTime": at(3)},
		{"RunId": "open-old", "StartTime": at(1)},
		{"RunId": "closed-new", "CloseTime": at(4), "StartTime": at(1)},
		{"RunId": "closed-mid-a", "CloseTime": at(2), "StartTime": at(1)},
		{"RunId": "open-new", "StartTime": at(3)},
	}
	sort.Slice(records, func(i, j int) bool {
		return parsed.Compare(records[i], records[j]) < 0
	})
	got := recordIDs(records)
	want := []string{"open-new", "open-old", "closed-new", "closed-mid-newstart", "closed-mid-a", "closed-mid-b", "closed-old"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("default order = %v, want %v", got, want)
	}
}

func TestCompareOrderBy(t *testing.T) {
	parsed := mustParse(t, "ORDER BY CustomIntField ASC, CustomKeywordField DESC")
	records := []Record{
		{"RunId": "null-int", "CustomKeywordField": "z"},
		{"RunId": "x", "CustomIntField": int64(1), "CustomKeywordField": "x"},
		{"RunId": "y", "CustomIntField": int64(1), "CustomKeywordField": "y"},
		{"RunId": "two", "CustomIntField": int64(2), "CustomKeywordField": "a"},
		{"RunId": "a", "CustomIntField": int64(1), "CustomKeywordField": "y"},
	}
	sort.Slice(records, func(i, j int) bool {
		return parsed.Compare(records[i], records[j]) < 0
	})
	got := recordIDs(records)
	want := []string{"a", "y", "x", "two", "null-int"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ORDER BY order = %v, want %v", got, want)
	}
}

func TestCompareOrderByDescNullsLast(t *testing.T) {
	parsed := mustParse(t, "ORDER BY CustomIntField DESC")
	records := []Record{
		{"RunId": "missing"},
		{"RunId": "low", "CustomIntField": int64(1)},
		{"RunId": "high", "CustomIntField": int64(3)},
	}
	sort.Slice(records, func(i, j int) bool {
		return parsed.Compare(records[i], records[j]) < 0
	})
	got := recordIDs(records)
	want := []string{"high", "low", "missing"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("DESC order = %v, want %v", got, want)
	}
}

func recordIDs(records []Record) []string {
	ids := make([]string, 0, len(records))
	for _, record := range records {
		ids = append(ids, record["RunId"].(string))
	}
	return ids
}

func TestMatchOperatorCoverage(t *testing.T) {
	tests := make([]struct {
		name   string
		query  string
		record Record
		want   bool
	}, 0, 160)
	add := func(name, field, operator string, value any, want bool) {
		tests = append(tests, struct {
			name   string
			query  string
			record Record
			want   bool
		}{
			name:   name,
			query:  field + " " + operator,
			record: Record{field: value},
			want:   want,
		})
	}
	addOrdered := func(label, field, one, inList, betweenBounds string, equal, lower, higher any) {
		add(label+" = true", field, "= "+one, equal, true)
		add(label+" = false", field, "= "+one, higher, false)
		add(label+" != true", field, "!= "+one, higher, true)
		add(label+" != false", field, "!= "+one, equal, false)
		add(label+" <> true", field, "<> "+one, higher, true)
		add(label+" <> false", field, "<> "+one, equal, false)
		add(label+" > true", field, "> "+one, higher, true)
		add(label+" > false", field, "> "+one, equal, false)
		add(label+" >= true", field, ">= "+one, equal, true)
		add(label+" >= false", field, ">= "+one, lower, false)
		add(label+" < true", field, "< "+one, lower, true)
		add(label+" < false", field, "< "+one, equal, false)
		add(label+" <= true", field, "<= "+one, equal, true)
		add(label+" <= false", field, "<= "+one, higher, false)
		add(label+" IN true", field, "IN "+inList, equal, true)
		add(label+" IN false", field, "IN "+inList, higher, false)
		add(label+" NOT IN true", field, "NOT IN "+inList, higher, true)
		add(label+" NOT IN false", field, "NOT IN "+inList, equal, false)
		add(label+" BETWEEN true", field, "BETWEEN "+betweenBounds, equal, true)
		add(label+" BETWEEN false", field, "BETWEEN "+betweenBounds, higher, false)
		add(label+" NOT BETWEEN true", field, "NOT BETWEEN "+betweenBounds, higher, true)
		add(label+" NOT BETWEEN false", field, "NOT BETWEEN "+betweenBounds, equal, false)
	}

	addOrdered("keyword", "CustomKeywordField", "'m'", "('l', 'm')", "'l' AND 'n'", "m", "a", "z")
	addOrdered("int", "CustomIntField", "5", "(4, 5)", "4 AND 6", int64(5), int64(1), int64(9))
	addOrdered("double", "CustomDoubleField", "5.0", "(4.5, 5.0)", "4.5 AND 5.5", float64(5), float64(1), float64(9))
	instant := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	addOrdered(
		"datetime",
		"CustomDatetimeField",
		"'2026-01-02T03:04:05Z'",
		"('2026-01-02T03:04:04Z', '2026-01-02T03:04:05Z')",
		"'2026-01-02T03:04:04Z' AND '2026-01-02T03:04:06Z'",
		instant,
		instant.Add(-time.Hour),
		instant.Add(time.Hour),
	)

	add("keyword STARTS_WITH true", "CustomKeywordField", "STARTS_WITH 'pre'", "prefix-value", true)
	add("keyword STARTS_WITH false", "CustomKeywordField", "STARTS_WITH 'pre'", "value", false)
	add("keyword NOT STARTS_WITH true", "CustomKeywordField", "NOT STARTS_WITH 'pre'", "value", true)
	add("keyword NOT STARTS_WITH false", "CustomKeywordField", "NOT STARTS_WITH 'pre'", "prefix-value", false)

	textValue := "the quick brown fox"
	add("text = true", "CustomTextField", "= 'brown fox'", textValue, true)
	add("text = false", "CustomTextField", "= 'brown fox'", "quick fox", false)
	add("text != true", "CustomTextField", "!= 'brown fox'", "quick fox", true)
	add("text != false", "CustomTextField", "!= 'brown fox'", textValue, false)
	add("text <> true", "CustomTextField", "<> 'brown fox'", "quick fox", true)
	add("text <> false", "CustomTextField", "<> 'brown fox'", textValue, false)
	add("text IN true", "CustomTextField", "IN ('missing', 'brown fox')", textValue, true)
	add("text IN false", "CustomTextField", "IN ('missing', 'brown fox')", "quick fox", false)
	add("text NOT IN true", "CustomTextField", "NOT IN ('missing', 'brown fox')", "quick fox", true)
	add("text NOT IN false", "CustomTextField", "NOT IN ('missing', 'brown fox')", textValue, false)

	withBeta := []string{"alpha", "beta"}
	withoutBeta := []string{"alpha", "gamma"}
	add("keyword list = true", "CustomKeywordListField", "= 'beta'", withBeta, true)
	add("keyword list = false", "CustomKeywordListField", "= 'beta'", withoutBeta, false)
	add("keyword list != true", "CustomKeywordListField", "!= 'beta'", withoutBeta, true)
	add("keyword list != false", "CustomKeywordListField", "!= 'beta'", withBeta, false)
	add("keyword list <> true", "CustomKeywordListField", "<> 'beta'", withoutBeta, true)
	add("keyword list <> false", "CustomKeywordListField", "<> 'beta'", withBeta, false)
	add("keyword list IN true", "CustomKeywordListField", "IN ('delta', 'beta')", withBeta, true)
	add("keyword list IN false", "CustomKeywordListField", "IN ('delta', 'beta')", withoutBeta, false)
	add("keyword list NOT IN true", "CustomKeywordListField", "NOT IN ('delta', 'beta')", withoutBeta, true)
	add("keyword list NOT IN false", "CustomKeywordListField", "NOT IN ('delta', 'beta')", withBeta, false)
	add("keyword list STARTS_WITH true", "CustomKeywordListField", "STARTS_WITH 'be'", withBeta, true)
	add("keyword list STARTS_WITH false", "CustomKeywordListField", "STARTS_WITH 'be'", withoutBeta, false)
	add("keyword list NOT STARTS_WITH true", "CustomKeywordListField", "NOT STARTS_WITH 'be'", withoutBeta, true)
	add("keyword list NOT STARTS_WITH false", "CustomKeywordListField", "NOT STARTS_WITH 'be'", withBeta, false)

	add("bool = true", "CustomBoolField", "= TRUE", true, true)
	add("bool = false", "CustomBoolField", "= TRUE", false, false)
	add("bool != true", "CustomBoolField", "!= TRUE", false, true)
	add("bool != false", "CustomBoolField", "!= TRUE", true, false)
	add("bool <> true", "CustomBoolField", "<> TRUE", false, true)
	add("bool <> false", "CustomBoolField", "<> TRUE", true, false)
	add("bool IN true", "CustomBoolField", "IN (TRUE)", true, true)
	add("bool IN false", "CustomBoolField", "IN (TRUE)", false, false)
	add("bool NOT IN true", "CustomBoolField", "NOT IN (TRUE)", false, true)
	add("bool NOT IN false", "CustomBoolField", "NOT IN (TRUE)", true, false)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parsed := mustParse(t, tt.query)
			if got := parsed.Match(tt.record); got != tt.want {
				t.Fatalf("Match(%q, %#v) = %v, want %v", tt.query, tt.record, got, tt.want)
			}
		})
	}
}

func TestIntegerNumber(t *testing.T) {
	tests := []struct {
		text  string
		want  int64
		valid bool
	}{
		{text: "0", want: 0, valid: true},
		{text: "-0", want: 0, valid: true},
		{text: "00042", want: 42, valid: true},
		{text: "-42", want: -42, valid: true},
		{text: "1e3", want: 1000, valid: true},
		{text: "1.0", want: 1, valid: true},
		{text: "1.5", valid: false},
		{text: "1000e-3", want: 1, valid: true},
		{text: "0.001e3", want: 1, valid: true},
		{text: "0.001e2", valid: false},
		{text: "9223372036854775807", want: 9223372036854775807, valid: true},
		{text: "9223372036854775808", valid: false},
		{text: "-9223372036854775808", want: -9223372036854775808, valid: true},
		{text: "-9223372036854775809", valid: false},
		{text: "9e18", want: 9000000000000000000, valid: true},
		{text: "1e19", valid: false},
		{text: "1e999999999", valid: false},
		{text: "1e-999999999", valid: false},
		{text: "0e999999999", want: 0, valid: true},
	}
	for _, tt := range tests {
		t.Run(tt.text, func(t *testing.T) {
			got, valid := integerNumber(tt.text)
			if valid != tt.valid {
				t.Fatalf("integerNumber(%q) valid = %v, want %v", tt.text, valid, tt.valid)
			}
			if valid && got != tt.want {
				t.Fatalf("integerNumber(%q) = %d, want %d", tt.text, got, tt.want)
			}
		})
	}
}
