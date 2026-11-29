package visibility

import (
	stdcmp "cmp"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	enumspb "go.temporal.io/api/enums/v1"
)

// Type is a search attribute type.
type Type = enumspb.IndexedValueType

// Record is one workflow execution's attribute values by attribute name.
// Value types: string (Keyword, Text), int64 (Int), float64 (Double),
// bool (Bool), time.Time (Datetime), []string (KeywordList).
// A missing key or a nil value is NULL.
type Record map[string]any

// SystemAttributes are Temporal's system search attributes and their types.
var SystemAttributes = map[string]Type{
	"WorkflowId":                         enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"RunId":                              enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"WorkflowType":                       enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"ExecutionStatus":                    enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"TaskQueue":                          enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"BatcherUser":                        enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"BatcherNamespace":                   enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"TemporalScheduledById":              enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"TemporalNamespaceDivision":          enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"ParentWorkflowId":                   enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"ParentRunId":                        enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"RootWorkflowId":                     enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"RootRunId":                          enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"TemporalWorkerDeploymentVersion":    enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"TemporalWorkerDeployment":           enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"TemporalWorkflowVersioningBehavior": enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"StartTime":                          enumspb.INDEXED_VALUE_TYPE_DATETIME,
	"ExecutionTime":                      enumspb.INDEXED_VALUE_TYPE_DATETIME,
	"CloseTime":                          enumspb.INDEXED_VALUE_TYPE_DATETIME,
	"TemporalScheduledStartTime":         enumspb.INDEXED_VALUE_TYPE_DATETIME,
	"HistoryLength":                      enumspb.INDEXED_VALUE_TYPE_INT,
	"HistorySizeBytes":                   enumspb.INDEXED_VALUE_TYPE_INT,
	"ExecutionDuration":                  enumspb.INDEXED_VALUE_TYPE_INT,
	"StateTransitionCount":               enumspb.INDEXED_VALUE_TYPE_INT,
	"TemporalSchedulePaused":             enumspb.INDEXED_VALUE_TYPE_BOOL,
	"TemporalChangeVersion":              enumspb.INDEXED_VALUE_TYPE_KEYWORD_LIST,
	"BinaryChecksums":                    enumspb.INDEXED_VALUE_TYPE_KEYWORD_LIST,
	"BuildIds":                           enumspb.INDEXED_VALUE_TYPE_KEYWORD_LIST,
}

// internalNames are the names a Temporal server keeps for its own fields
// (searchattribute's reserved).
var internalNames = map[string]bool{"NamespaceId": true, "MemoEncoding": true, "Memo": true, "VisibilityTaskKey": true}

// IsReserved reports whether name is one a Temporal server keeps for itself
// (searchattribute.IsReserved): a system or predefined search attribute, an
// internal field, or a name with the prefix Temporal.
func IsReserved(name string) bool {
	_, system := SystemAttributes[name]
	return system || internalNames[name] || strings.HasPrefix(name, "Temporal")
}

// Query is a parsed list filter.
type Query struct {
	root   expressionNode
	order  []orderKey
	fields []string // the attributes the query names, in the order it names them first
}

type orderKey struct {
	name string
	typ  Type
	desc bool
}

// Parse parses a list filter. types gives the type of every attribute the
// query may name. An empty or all-whitespace query matches every record.
func Parse(query string, types map[string]Type) (*Query, error) {
	tokens, err := lex(query)
	if err != nil {
		return nil, err
	}
	p := &parser{tokens: tokens, types: types}
	parsed := &Query{}
	if p.peek().kind != tokenEOF && p.peek().kind != tokenOrder {
		root, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		parsed.root = root
	}
	if p.peek().kind == tokenOrder {
		order, err := p.parseOrderBy()
		if err != nil {
			return nil, err
		}
		parsed.order = order
	}
	if p.peek().kind != tokenEOF {
		return nil, invalidQueryf("unexpected trailing token %s", describeToken(p.peek()))
	}
	parsed.fields = p.fields
	return parsed, nil
}

// Fields are the attributes the query names, in its filter or its order,
// each once, in the order it names them first.
func (q *Query) Fields() []string {
	if q == nil {
		return nil
	}
	return slices.Clone(q.fields)
}

// Match reports whether rec satisfies the filter.
func (q *Query) Match(rec Record) bool {
	if q == nil || q.root == nil {
		return true
	}
	return q.root.eval(rec) == truthTrue
}

// Compare orders two records by the query's ORDER BY clause, or by the
// default order when there is none. It returns a negative number when a
// comes first, positive when b comes first, 0 when equal.
func (q *Query) Compare(a, b Record) int {
	if q != nil && len(q.order) > 0 {
		for _, key := range q.order {
			if c := compareNullableTyped(a, b, key.name, key.typ, key.desc); c != 0 {
				return c
			}
		}
		return compareRunID(a, b)
	}
	return compareDefault(a, b)
}

// HasOrderBy reports whether the query has an ORDER BY clause.
func (q *Query) HasOrderBy() bool {
	return q != nil && len(q.order) > 0
}

func invalidQueryf(format string, args ...any) error {
	return errors.New("invalid query: " + fmt.Sprintf(format, args...))
}

type parser struct {
	tokens []token
	pos    int
	types  map[string]Type
	fields []string // the attributes named so far, each once
}

func (p *parser) peek() token {
	if p.pos >= len(p.tokens) {
		return token{kind: tokenEOF}
	}
	return p.tokens[p.pos]
}

func (p *parser) accept(kind tokenKind) bool {
	if p.peek().kind != kind {
		return false
	}
	p.pos++
	return true
}

func (p *parser) require(kind tokenKind, expected string) error {
	if p.accept(kind) {
		return nil
	}
	return invalidQueryf("expected %s, found %s", expected, describeToken(p.peek()))
}

func describeToken(t token) string {
	if t.kind == tokenEOF {
		return "end of query"
	}
	if t.text == "" {
		return fmt.Sprintf("token of kind %d", t.kind)
	}
	return strconv.Quote(t.text)
}

func (p *parser) parseExpr() (expressionNode, error) {
	left, err := p.parseTerm()
	if err != nil {
		return nil, err
	}
	for p.accept(tokenOr) {
		right, err := p.parseTerm()
		if err != nil {
			return nil, err
		}
		left = &orNode{left: left, right: right}
	}
	return left, nil
}

func (p *parser) parseTerm() (expressionNode, error) {
	left, err := p.parseFactor()
	if err != nil {
		return nil, err
	}
	for p.accept(tokenAnd) {
		right, err := p.parseFactor()
		if err != nil {
			return nil, err
		}
		left = &andNode{left: left, right: right}
	}
	return left, nil
}

func (p *parser) parseFactor() (expressionNode, error) {
	if p.accept(tokenNot) {
		inner, err := p.parseFactor()
		if err != nil {
			return nil, err
		}
		return &notNode{inner: inner}, nil
	}
	if p.accept(tokenLParen) {
		inner, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		if err := p.require(tokenRParen, "')'"); err != nil {
			return nil, err
		}
		return inner, nil
	}
	return p.parsePredicate()
}

func (p *parser) parsePredicate() (expressionNode, error) {
	nameToken := p.peek()
	if nameToken.kind != tokenIdent {
		return nil, invalidQueryf("expected attribute, found %s", describeToken(nameToken))
	}
	p.pos++
	name := nameToken.text
	typ, err := p.attributeType(name)
	if err != nil {
		return nil, err
	}

	if opToken := p.peek(); opToken.kind == tokenOperator {
		p.pos++
		value, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		return newPredicate(name, typ, parseComparisonOperator(opToken.text), opToken.text, []literal{value})
	}

	if p.accept(tokenIs) {
		negated := p.accept(tokenNot)
		if err := p.require(tokenNull, "NULL"); err != nil {
			return nil, err
		}
		op := opIsNull
		if negated {
			op = opIsNotNull
		}
		return &predicate{name: name, typ: typ, op: op}, nil
	}

	negated := p.accept(tokenNot)
	if p.accept(tokenIn) {
		if err := p.require(tokenLParen, "'('"); err != nil {
			return nil, err
		}
		if p.peek().kind == tokenRParen {
			return nil, invalidQueryf("empty IN list for attribute %q", name)
		}
		values := make([]literal, 0, 1)
		for {
			value, err := p.parseValue()
			if err != nil {
				return nil, err
			}
			values = append(values, value)
			if !p.accept(tokenComma) {
				break
			}
		}
		if err := p.require(tokenRParen, "')'"); err != nil {
			return nil, err
		}
		op := opIn
		opText := "IN"
		if negated {
			op = opNotIn
			opText = "NOT IN"
		}
		return newPredicate(name, typ, op, opText, values)
	}
	if p.accept(tokenBetween) {
		low, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		if err := p.require(tokenAnd, "AND"); err != nil {
			return nil, err
		}
		high, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		op := opBetween
		opText := "BETWEEN"
		if negated {
			op = opNotBetween
			opText = "NOT BETWEEN"
		}
		return newPredicate(name, typ, op, opText, []literal{low, high})
	}
	if p.accept(tokenStartsWith) {
		value, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		op := opStartsWith
		opText := "STARTS_WITH"
		if negated {
			op = opNotStartsWith
			opText = "NOT STARTS_WITH"
		}
		return newPredicate(name, typ, op, opText, []literal{value})
	}
	if negated {
		return nil, invalidQueryf("expected IN, BETWEEN, or STARTS_WITH after NOT, found %s", describeToken(p.peek()))
	}
	return nil, invalidQueryf("expected operator after attribute %q, found %s", name, describeToken(p.peek()))
}

func (p *parser) parseOrderBy() ([]orderKey, error) {
	if err := p.require(tokenOrder, "ORDER"); err != nil {
		return nil, err
	}
	if err := p.require(tokenBy, "BY"); err != nil {
		return nil, err
	}
	keys := make([]orderKey, 0, 1)
	for {
		nameToken := p.peek()
		if nameToken.kind != tokenIdent {
			return nil, invalidQueryf("expected attribute in ORDER BY, found %s", describeToken(nameToken))
		}
		p.pos++
		name := nameToken.text
		typ, err := p.attributeType(name)
		if err != nil {
			return nil, err
		}
		if typ == enumspb.INDEXED_VALUE_TYPE_TEXT || typ == enumspb.INDEXED_VALUE_TYPE_KEYWORD_LIST {
			return nil, invalidQueryf("ORDER BY is not supported for %s attribute %q", typeName(typ), name)
		}
		desc := false
		if p.accept(tokenAsc) {
			desc = false
		} else if p.accept(tokenDesc) {
			desc = true
		}
		keys = append(keys, orderKey{name: name, typ: typ, desc: desc})
		if !p.accept(tokenComma) {
			break
		}
	}
	return keys, nil
}

func (p *parser) attributeType(name string) (Type, error) {
	if !slices.Contains(p.fields, name) {
		p.fields = append(p.fields, name)
	}
	typ, ok := p.types[name]
	if !ok {
		return enumspb.INDEXED_VALUE_TYPE_UNSPECIFIED, invalidQueryf("unknown search attribute %q", name)
	}
	if typ == enumspb.INDEXED_VALUE_TYPE_UNSPECIFIED {
		return typ, invalidQueryf("search attribute %q has unspecified type", name)
	}
	return typ, nil
}

type literalKind uint8

const (
	literalString literalKind = iota
	literalNumber
	literalBool
)

type literal struct {
	kind    literalKind
	text    string
	boolean bool
}

func (p *parser) parseValue() (literal, error) {
	tok := p.peek()
	switch tok.kind {
	case tokenString:
		p.pos++
		return literal{kind: literalString, text: tok.text}, nil
	case tokenNumber:
		p.pos++
		return literal{kind: literalNumber, text: tok.text}, nil
	case tokenTrue:
		p.pos++
		return literal{kind: literalBool, boolean: true, text: "TRUE"}, nil
	case tokenFalse:
		p.pos++
		return literal{kind: literalBool, boolean: false, text: "FALSE"}, nil
	default:
		return literal{}, invalidQueryf("expected value, found %s", describeToken(tok))
	}
}

func (l literal) String() string {
	switch l.kind {
	case literalString:
		return strconv.Quote(l.text)
	case literalNumber:
		return l.text
	case literalBool:
		return l.text
	default:
		return "<invalid>"
	}
}

type predicateOperator uint8

const (
	opEqual predicateOperator = iota
	opNotEqual
	opGreater
	opGreaterEqual
	opLess
	opLessEqual
	opIn
	opNotIn
	opBetween
	opNotBetween
	opStartsWith
	opNotStartsWith
	opIsNull
	opIsNotNull
)

func parseComparisonOperator(text string) predicateOperator {
	switch text {
	case "=":
		return opEqual
	case "!=", "<>":
		return opNotEqual
	case ">":
		return opGreater
	case ">=":
		return opGreaterEqual
	case "<":
		return opLess
	case "<=":
		return opLessEqual
	default:
		return opEqual
	}
}

type predicate struct {
	name   string
	typ    Type
	op     predicateOperator
	values []any
}

func newPredicate(name string, typ Type, op predicateOperator, opText string, rawValues []literal) (expressionNode, error) {
	if !operatorSupported(typ, op) {
		return nil, invalidQueryf("operator %q is not supported for %s attribute %q", opText, typeName(typ), name)
	}
	values := make([]any, len(rawValues))
	for i, raw := range rawValues {
		converted, err := convertLiteral(name, typ, raw)
		if err != nil {
			return nil, err
		}
		values[i] = converted
	}
	return &predicate{name: name, typ: typ, op: op, values: values}, nil
}

func operatorSupported(typ Type, op predicateOperator) bool {
	switch typ {
	case enumspb.INDEXED_VALUE_TYPE_KEYWORD:
		switch op {
		case opEqual, opNotEqual, opGreater, opGreaterEqual, opLess, opLessEqual,
			opIn, opNotIn, opBetween, opNotBetween, opStartsWith, opNotStartsWith:
			return true
		}
	case enumspb.INDEXED_VALUE_TYPE_TEXT:
		switch op {
		case opEqual, opNotEqual, opIn, opNotIn:
			return true
		}
	case enumspb.INDEXED_VALUE_TYPE_KEYWORD_LIST:
		switch op {
		case opEqual, opNotEqual, opIn, opNotIn, opStartsWith, opNotStartsWith:
			return true
		}
	case enumspb.INDEXED_VALUE_TYPE_INT, enumspb.INDEXED_VALUE_TYPE_DOUBLE, enumspb.INDEXED_VALUE_TYPE_DATETIME:
		switch op {
		case opEqual, opNotEqual, opGreater, opGreaterEqual, opLess, opLessEqual,
			opIn, opNotIn, opBetween, opNotBetween:
			return true
		}
	case enumspb.INDEXED_VALUE_TYPE_BOOL:
		switch op {
		case opEqual, opNotEqual, opIn, opNotIn:
			return true
		}
	}
	return false
}

func convertLiteral(name string, typ Type, raw literal) (any, error) {
	invalid := func() (any, error) {
		return nil, invalidQueryf("literal %s is not valid for %s attribute %q", raw.String(), typeName(typ), name)
	}

	switch typ {
	case enumspb.INDEXED_VALUE_TYPE_KEYWORD:
		if raw.kind != literalString {
			return invalid()
		}
		if name == "ExecutionStatus" {
			canonical, ok := canonicalExecutionStatus(raw.text)
			if !ok {
				return nil, invalidQueryf("invalid ExecutionStatus value %q", raw.text)
			}
			return canonical, nil
		}
		return raw.text, nil
	case enumspb.INDEXED_VALUE_TYPE_TEXT, enumspb.INDEXED_VALUE_TYPE_KEYWORD_LIST:
		if raw.kind != literalString {
			return invalid()
		}
		return raw.text, nil
	case enumspb.INDEXED_VALUE_TYPE_INT:
		if raw.kind == literalNumber {
			if n, ok := integerNumber(raw.text); ok {
				return n, nil
			}
		}
		if name == "ExecutionDuration" && raw.kind == literalString {
			if d, err := time.ParseDuration(raw.text); err == nil {
				return int64(d), nil
			}
		}
		return invalid()
	case enumspb.INDEXED_VALUE_TYPE_DOUBLE:
		if raw.kind != literalNumber {
			return invalid()
		}
		f, err := strconv.ParseFloat(raw.text, 64)
		if err != nil {
			return invalid()
		}
		return f, nil
	case enumspb.INDEXED_VALUE_TYPE_BOOL:
		if raw.kind == literalBool {
			return raw.boolean, nil
		}
		if raw.kind == literalString {
			switch raw.text {
			case "true":
				return true, nil
			case "false":
				return false, nil
			}
		}
		return invalid()
	case enumspb.INDEXED_VALUE_TYPE_DATETIME:
		if raw.kind == literalString {
			if t, err := time.Parse(time.RFC3339Nano, raw.text); err == nil {
				return t, nil
			}
		}
		if raw.kind == literalNumber {
			if n, ok := integerNumber(raw.text); ok {
				return time.Unix(0, n).UTC(), nil
			}
		}
		return invalid()
	default:
		return invalid()
	}
}

func integerNumber(text string) (int64, bool) {
	if text == "" {
		return 0, false
	}
	i := 0
	negative := false
	if text[i] == '-' {
		negative = true
		i++
		if i == len(text) {
			return 0, false
		}
	}

	integerStart := i
	for i < len(text) && text[i] >= '0' && text[i] <= '9' {
		i++
	}
	if i == integerStart {
		return 0, false
	}
	integerPart := text[integerStart:i]

	fractionPart := ""
	if i < len(text) && text[i] == '.' {
		i++
		fractionStart := i
		for i < len(text) && text[i] >= '0' && text[i] <= '9' {
			i++
		}
		if i == fractionStart {
			return 0, false
		}
		fractionPart = text[fractionStart:i]
	}

	exponent := int64(0)
	if i < len(text) && (text[i] == 'e' || text[i] == 'E') {
		i++
		negativeExponent := false
		if i < len(text) && (text[i] == '+' || text[i] == '-') {
			negativeExponent = text[i] == '-'
			i++
		}
		exponentStart := i
		if exponentStart == len(text) || text[exponentStart] < '0' || text[exponentStart] > '9' {
			return 0, false
		}
		// The exact exponent is irrelevant once its magnitude is larger than
		// the input: a nonzero decimal cannot then become an int64. Saturate
		// it instead of materializing a huge integer.
		saturateAt := int64(len(text) + 64)
		for i < len(text) && text[i] >= '0' && text[i] <= '9' {
			digit := int64(text[i] - '0')
			if exponent < saturateAt {
				if exponent > (saturateAt-digit)/10 {
					exponent = saturateAt
				} else {
					exponent = exponent*10 + digit
				}
			}
			i++
		}
		if negativeExponent {
			exponent = -exponent
		}
	}
	if i != len(text) {
		return 0, false
	}

	digits := integerPart + fractionPart
	firstSignificant := 0
	for firstSignificant < len(digits) && digits[firstSignificant] == '0' {
		firstSignificant++
	}
	if firstSignificant == len(digits) {
		return 0, true
	}
	significant := digits[firstSignificant:]
	significantLen := int64(len(significant))
	scale := exponent - int64(len(fractionPart))

	var resultDigits string
	if scale >= 0 {
		if significantLen+scale > 19 {
			return 0, false
		}
		resultDigits = significant + strings.Repeat("0", int(scale))
	} else {
		zerosNeeded := -scale
		trailingZeros := int64(0)
		for trailingZeros < significantLen && significant[significantLen-1-trailingZeros] == '0' {
			trailingZeros++
		}
		if trailingZeros < zerosNeeded {
			return 0, false
		}
		resultLen := significantLen - zerosNeeded
		if resultLen > 19 {
			return 0, false
		}
		resultDigits = significant[:resultLen]
	}

	magnitude := uint64(0)
	for i := 0; i < len(resultDigits); i++ {
		magnitude = magnitude*10 + uint64(resultDigits[i]-'0')
	}
	limit := uint64(math.MaxInt64)
	if negative {
		limit++
	}
	if magnitude > limit {
		return 0, false
	}
	if negative {
		if magnitude == uint64(math.MaxInt64)+1 {
			return math.MinInt64, true
		}
		return -int64(magnitude), true
	}
	return int64(magnitude), true
}

var canonicalExecutionStatuses = map[string]string{
	"running":        "Running",
	"completed":      "Completed",
	"failed":         "Failed",
	"canceled":       "Canceled",
	"terminated":     "Terminated",
	"continuedasnew": "ContinuedAsNew",
	"timedout":       "TimedOut",
}

func canonicalExecutionStatus(value string) (string, bool) {
	canonical, ok := canonicalExecutionStatuses[strings.ToLower(value)]
	return canonical, ok
}

func typeName(typ Type) string {
	switch typ {
	case enumspb.INDEXED_VALUE_TYPE_TEXT:
		return "Text"
	case enumspb.INDEXED_VALUE_TYPE_KEYWORD:
		return "Keyword"
	case enumspb.INDEXED_VALUE_TYPE_INT:
		return "Int"
	case enumspb.INDEXED_VALUE_TYPE_DOUBLE:
		return "Double"
	case enumspb.INDEXED_VALUE_TYPE_BOOL:
		return "Bool"
	case enumspb.INDEXED_VALUE_TYPE_DATETIME:
		return "Datetime"
	case enumspb.INDEXED_VALUE_TYPE_KEYWORD_LIST:
		return "KeywordList"
	default:
		return "Unknown"
	}
}

type truthValue uint8

const (
	truthFalse truthValue = iota
	truthTrue
	truthUnknown
)

func truthOf(value bool) truthValue {
	if value {
		return truthTrue
	}
	return truthFalse
}

func andTruth(a, b truthValue) truthValue {
	if a == truthFalse || b == truthFalse {
		return truthFalse
	}
	if a == truthTrue && b == truthTrue {
		return truthTrue
	}
	return truthUnknown
}

func orTruth(a, b truthValue) truthValue {
	if a == truthTrue || b == truthTrue {
		return truthTrue
	}
	if a == truthFalse && b == truthFalse {
		return truthFalse
	}
	return truthUnknown
}

func notTruth(value truthValue) truthValue {
	switch value {
	case truthTrue:
		return truthFalse
	case truthFalse:
		return truthTrue
	default:
		return truthUnknown
	}
}

type expressionNode interface {
	eval(Record) truthValue
}

type andNode struct {
	left, right expressionNode
}

func (n *andNode) eval(rec Record) truthValue {
	return andTruth(n.left.eval(rec), n.right.eval(rec))
}

type orNode struct {
	left, right expressionNode
}

func (n *orNode) eval(rec Record) truthValue {
	return orTruth(n.left.eval(rec), n.right.eval(rec))
}

type notNode struct {
	inner expressionNode
}

func (n *notNode) eval(rec Record) truthValue {
	return notTruth(n.inner.eval(rec))
}

func (p *predicate) eval(rec Record) truthValue {
	value, exists := rec[p.name]
	isNull := !exists || nullValue(value)
	switch p.op {
	case opIsNull:
		return truthOf(isNull)
	case opIsNotNull:
		return truthOf(!isNull)
	}
	if isNull {
		return truthUnknown
	}

	switch p.typ {
	case enumspb.INDEXED_VALUE_TYPE_KEYWORD:
		return evalKeywordPredicate(p, value)
	case enumspb.INDEXED_VALUE_TYPE_TEXT:
		return evalTextPredicate(p, value)
	case enumspb.INDEXED_VALUE_TYPE_KEYWORD_LIST:
		return evalKeywordListPredicate(p, value)
	case enumspb.INDEXED_VALUE_TYPE_INT:
		return evalIntPredicate(p, value)
	case enumspb.INDEXED_VALUE_TYPE_DOUBLE:
		return evalDoublePredicate(p, value)
	case enumspb.INDEXED_VALUE_TYPE_BOOL:
		return evalBoolPredicate(p, value)
	case enumspb.INDEXED_VALUE_TYPE_DATETIME:
		return evalDatetimePredicate(p, value)
	default:
		return truthUnknown
	}
}

func nullValue(value any) bool {
	if value == nil {
		return true
	}
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}

func evalCompared(compare func(any) int, op predicateOperator, values []any) truthValue {
	var result bool
	switch op {
	case opEqual:
		result = compare(values[0]) == 0
	case opNotEqual:
		result = compare(values[0]) != 0
	case opGreater:
		result = compare(values[0]) > 0
	case opGreaterEqual:
		result = compare(values[0]) >= 0
	case opLess:
		result = compare(values[0]) < 0
	case opLessEqual:
		result = compare(values[0]) <= 0
	case opIn:
		for _, value := range values {
			if compare(value) == 0 {
				result = true
				break
			}
		}
	case opNotIn:
		result = true
		for _, value := range values {
			if compare(value) == 0 {
				result = false
				break
			}
		}
	case opBetween:
		result = compare(values[0]) >= 0 && compare(values[1]) <= 0
	case opNotBetween:
		result = compare(values[0]) < 0 || compare(values[1]) > 0
	default:
		return truthUnknown
	}
	return truthOf(result)
}

func evalSet(matches func(any) bool, op predicateOperator, values []any) truthValue {
	var result bool
	switch op {
	case opEqual:
		result = matches(values[0])
	case opNotEqual:
		result = !matches(values[0])
	case opIn:
		for _, value := range values {
			if matches(value) {
				result = true
				break
			}
		}
	case opNotIn:
		result = true
		for _, value := range values {
			if matches(value) {
				result = false
				break
			}
		}
	default:
		return truthUnknown
	}
	return truthOf(result)
}

func evalKeywordPredicate(p *predicate, value any) truthValue {
	keyword, ok := value.(string)
	if !ok {
		return truthUnknown
	}
	if p.op == opStartsWith || p.op == opNotStartsWith {
		hasPrefix := strings.HasPrefix(keyword, p.values[0].(string))
		if p.op == opNotStartsWith {
			hasPrefix = !hasPrefix
		}
		return truthOf(hasPrefix)
	}
	return evalCompared(func(literal any) int {
		return stdcmp.Compare(keyword, literal.(string))
	}, p.op, p.values)
}

func evalTextPredicate(p *predicate, value any) truthValue {
	text, ok := value.(string)
	if !ok {
		return truthUnknown
	}
	return evalSet(func(literal any) bool {
		return fullTextMatch(text, literal.(string))
	}, p.op, p.values)
}

func evalKeywordListPredicate(p *predicate, value any) truthValue {
	list, ok := value.([]string)
	if !ok {
		return truthUnknown
	}
	if p.op == opStartsWith || p.op == opNotStartsWith {
		prefix := p.values[0].(string)
		hasPrefix := false
		for _, element := range list {
			if strings.HasPrefix(element, prefix) {
				hasPrefix = true
				break
			}
		}
		if p.op == opNotStartsWith {
			hasPrefix = !hasPrefix
		}
		return truthOf(hasPrefix)
	}
	return evalSet(func(literal any) bool {
		want := literal.(string)
		for _, element := range list {
			if element == want {
				return true
			}
		}
		return false
	}, p.op, p.values)
}

func evalIntPredicate(p *predicate, value any) truthValue {
	number, ok := value.(int64)
	if !ok {
		return truthUnknown
	}
	return evalCompared(func(literal any) int {
		return stdcmp.Compare(number, literal.(int64))
	}, p.op, p.values)
}

func evalDoublePredicate(p *predicate, value any) truthValue {
	number, ok := value.(float64)
	if !ok {
		return truthUnknown
	}
	return evalCompared(func(literal any) int {
		return stdcmp.Compare(number, literal.(float64))
	}, p.op, p.values)
}

func evalBoolPredicate(p *predicate, value any) truthValue {
	boolean, ok := value.(bool)
	if !ok {
		return truthUnknown
	}
	return evalSet(func(literal any) bool {
		return boolean == literal.(bool)
	}, p.op, p.values)
}

func evalDatetimePredicate(p *predicate, value any) truthValue {
	instant, ok := value.(time.Time)
	if !ok {
		return truthUnknown
	}
	return evalCompared(func(literal any) int {
		return instant.Compare(literal.(time.Time))
	}, p.op, p.values)
}

func fullTextMatch(attribute, literal string) bool {
	attributeTokens := textTokenSet(attribute)
	for token := range textTokenSet(literal) {
		if _, ok := attributeTokens[token]; !ok {
			return false
		}
	}
	return true
}

func textTokenSet(text string) map[string]struct{} {
	tokens := make(map[string]struct{})
	var current strings.Builder
	flush := func() {
		if current.Len() == 0 {
			return
		}
		tokens[current.String()] = struct{}{}
		current.Reset()
	}
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			current.WriteRune(unicode.ToLower(r))
		} else {
			flush()
		}
	}
	flush()
	return tokens
}

func typedRecordValue(rec Record, name string, typ Type) (any, bool) {
	value, exists := rec[name]
	if !exists || nullValue(value) {
		return nil, false
	}
	switch typ {
	case enumspb.INDEXED_VALUE_TYPE_KEYWORD, enumspb.INDEXED_VALUE_TYPE_TEXT:
		if typed, ok := value.(string); ok {
			return typed, true
		}
	case enumspb.INDEXED_VALUE_TYPE_INT:
		if typed, ok := value.(int64); ok {
			return typed, true
		}
	case enumspb.INDEXED_VALUE_TYPE_DOUBLE:
		if typed, ok := value.(float64); ok {
			return typed, true
		}
	case enumspb.INDEXED_VALUE_TYPE_BOOL:
		if typed, ok := value.(bool); ok {
			return typed, true
		}
	case enumspb.INDEXED_VALUE_TYPE_DATETIME:
		if typed, ok := value.(time.Time); ok {
			return typed, true
		}
	case enumspb.INDEXED_VALUE_TYPE_KEYWORD_LIST:
		if typed, ok := value.([]string); ok {
			return typed, true
		}
	}
	return nil, false
}

func compareTypedValues(typ Type, a, b any) int {
	switch typ {
	case enumspb.INDEXED_VALUE_TYPE_KEYWORD, enumspb.INDEXED_VALUE_TYPE_TEXT:
		return stdcmp.Compare(a.(string), b.(string))
	case enumspb.INDEXED_VALUE_TYPE_INT:
		return stdcmp.Compare(a.(int64), b.(int64))
	case enumspb.INDEXED_VALUE_TYPE_DOUBLE:
		return stdcmp.Compare(a.(float64), b.(float64))
	case enumspb.INDEXED_VALUE_TYPE_BOOL:
		av, bv := a.(bool), b.(bool)
		if av == bv {
			return 0
		}
		if !av {
			return -1
		}
		return 1
	case enumspb.INDEXED_VALUE_TYPE_DATETIME:
		return a.(time.Time).Compare(b.(time.Time))
	default:
		return 0
	}
}

func compareNullableTyped(a, b Record, name string, typ Type, desc bool) int {
	av, aok := typedRecordValue(a, name, typ)
	bv, bok := typedRecordValue(b, name, typ)
	if !aok && !bok {
		return 0
	}
	if !aok {
		return 1
	}
	if !bok {
		return -1
	}
	result := compareTypedValues(typ, av, bv)
	if desc {
		return -result
	}
	return result
}

func compareRunID(a, b Record) int {
	return compareNullableTyped(a, b, "RunId", enumspb.INDEXED_VALUE_TYPE_KEYWORD, false)
}

func compareDefault(a, b Record) int {
	aClose, aClosed := typedRecordValue(a, "CloseTime", enumspb.INDEXED_VALUE_TYPE_DATETIME)
	bClose, bClosed := typedRecordValue(b, "CloseTime", enumspb.INDEXED_VALUE_TYPE_DATETIME)
	if aClosed != bClosed {
		if aClosed {
			return 1
		}
		return -1
	}
	if aClosed && bClosed {
		if c := -compareTypedValues(enumspb.INDEXED_VALUE_TYPE_DATETIME, aClose, bClose); c != 0 {
			return c
		}
	}
	if c := compareNullableTyped(a, b, "StartTime", enumspb.INDEXED_VALUE_TYPE_DATETIME, true); c != 0 {
		return c
	}
	return compareRunID(a, b)
}
