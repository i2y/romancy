package temporalcompat

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"
	"unicode/utf8"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/converter"
)

// Search attribute validation, after the server's
// common/searchattribute package. The SQL visibility store's
// ValidateCustomSearchAttributes accepts every decoded value, so these
// checks end with DecodeValue.

const searchAttributeMetadataType = "type"

var (
	errInvalidSearchAttributeName = errors.New("invalid search attribute name")
	errInvalidSearchAttributeType = errors.New("invalid search attribute type")
	errInvalidSearchAttributeUTF8 = errors.New("SearchAttribute value is not a valid UTF-8 string")
)

// systemSearchAttributes and predefinedSearchAttributes are the server's
// system, predefined and predefinedWhiteList maps
// (common/searchattribute/defs.go).
var systemSearchAttributes = map[string]enumspb.IndexedValueType{
	"WorkflowId":           enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"RunId":                enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"WorkflowType":         enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"StartTime":            enumspb.INDEXED_VALUE_TYPE_DATETIME,
	"ExecutionTime":        enumspb.INDEXED_VALUE_TYPE_DATETIME,
	"CloseTime":            enumspb.INDEXED_VALUE_TYPE_DATETIME,
	"ExecutionStatus":      enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"TaskQueue":            enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"HistoryLength":        enumspb.INDEXED_VALUE_TYPE_INT,
	"ExecutionDuration":    enumspb.INDEXED_VALUE_TYPE_INT,
	"StateTransitionCount": enumspb.INDEXED_VALUE_TYPE_INT,
	"HistorySizeBytes":     enumspb.INDEXED_VALUE_TYPE_INT,
	"ParentWorkflowId":     enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"ParentRunId":          enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"RootWorkflowId":       enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"RootRunId":            enumspb.INDEXED_VALUE_TYPE_KEYWORD,
}

var predefinedSearchAttributeWhiteList = map[string]enumspb.IndexedValueType{
	"TemporalChangeVersion":      enumspb.INDEXED_VALUE_TYPE_KEYWORD_LIST,
	"BinaryChecksums":            enumspb.INDEXED_VALUE_TYPE_KEYWORD_LIST,
	"BuildIds":                   enumspb.INDEXED_VALUE_TYPE_KEYWORD_LIST,
	"BatcherNamespace":           enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"BatcherUser":                enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"TemporalScheduledStartTime": enumspb.INDEXED_VALUE_TYPE_DATETIME,
	"TemporalScheduledById":      enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"TemporalSchedulePaused":     enumspb.INDEXED_VALUE_TYPE_BOOL,
	"TemporalNamespaceDivision":  enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"TemporalPauseInfo":          enumspb.INDEXED_VALUE_TYPE_KEYWORD_LIST,
}

var predefinedSearchAttributes = map[string]enumspb.IndexedValueType{
	"TemporalChangeVersion":              enumspb.INDEXED_VALUE_TYPE_KEYWORD_LIST,
	"BinaryChecksums":                    enumspb.INDEXED_VALUE_TYPE_KEYWORD_LIST,
	"BuildIds":                           enumspb.INDEXED_VALUE_TYPE_KEYWORD_LIST,
	"BatcherNamespace":                   enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"BatcherUser":                        enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"TemporalScheduledStartTime":         enumspb.INDEXED_VALUE_TYPE_DATETIME,
	"TemporalScheduledById":              enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"TemporalSchedulePaused":             enumspb.INDEXED_VALUE_TYPE_BOOL,
	"TemporalNamespaceDivision":          enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"TemporalPauseInfo":                  enumspb.INDEXED_VALUE_TYPE_KEYWORD_LIST,
	"TemporalWorkerDeploymentVersion":    enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"TemporalWorkflowVersioningBehavior": enumspb.INDEXED_VALUE_TYPE_KEYWORD,
	"TemporalWorkerDeployment":           enumspb.INDEXED_VALUE_TYPE_KEYWORD,
}

type searchAttributeCategory int32

const (
	systemSearchAttributeCategory searchAttributeCategory = 1 << iota
	predefinedSearchAttributeCategory
	customSearchAttributeCategory
)

// isMappableSearchAttribute is the server's IsMappable.
func isMappableSearchAttribute(name string) bool {
	if _, ok := systemSearchAttributes[name]; ok {
		return false
	}
	if _, ok := predefinedSearchAttributes[name]; ok {
		return false
	}
	return true
}

// searchAttributeType is the server's NameTypeMap.getType and its system,
// predefined and custom categories.
func searchAttributeType(custom map[string]enumspb.IndexedValueType, name string, cat searchAttributeCategory) (enumspb.IndexedValueType, error) {
	if cat|customSearchAttributeCategory == cat && len(custom) != 0 {
		if typ, ok := custom[name]; ok {
			return typ, nil
		}
	}
	if cat|predefinedSearchAttributeCategory == cat {
		if typ, ok := predefinedSearchAttributes[name]; ok {
			return typ, nil
		}
	}
	if cat|systemSearchAttributeCategory == cat {
		if typ, ok := systemSearchAttributes[name]; ok {
			return typ, nil
		}
	}
	return enumspb.INDEXED_VALUE_TYPE_UNSPECIFIED, fmt.Errorf("%w: %s", errInvalidSearchAttributeName, name)
}

// customSearchAttributeTypes is the custom map of the server's NameTypeMap:
// system and predefined attributes live in its other categories, not in this
// one.
func (f *Frontend) customSearchAttributeTypes(ctx context.Context) (map[string]enumspb.IndexedValueType, error) {
	all, err := f.searchAttributeTypes(ctx)
	if err != nil {
		return nil, err
	}
	custom := make(map[string]enumspb.IndexedValueType, len(all))
	for name, typ := range all {
		if isMappableSearchAttribute(name) {
			custom[name] = typ
		}
	}
	return custom, nil
}

// searchAttributeFieldName is CustomSearchAttributesMapper.GetFieldName for a
// namespace whose registered custom search attributes are their own field
// names.
func searchAttributeFieldName(types map[string]enumspb.IndexedValueType, namespace, alias string) (string, error) {
	if _, ok := types[alias]; !ok {
		return "", serviceerror.NewInvalidArgumentf("Namespace %s has no mapping defined for search attribute %s", namespace, alias)
	}
	return alias, nil
}

// searchAttributeAlias is CustomSearchAttributesMapper.GetAlias for the same
// identity mapping.
func searchAttributeAlias(types map[string]enumspb.IndexedValueType, namespace, fieldName string) (string, error) {
	if _, ok := types[fieldName]; !ok {
		return "", serviceerror.NewInvalidArgumentf("Namespace %s has no mapping defined for field name %s", namespace, fieldName)
	}
	return fieldName, nil
}

// unaliasSearchAttributes is the server's searchattribute.UnaliasFields for
// this SQL visibility namespace. The namespace has no distinct field names:
// a registered custom search attribute is its own field name and alias. The
// server's backCompMapper_v1_20 fallback admits a pre-v1.20 field that is in
// the empty index's type map although it has no namespace mapping; this
// frontend has no such second registry, so every registered name is in the
// namespace's mapping and every other mappable name is refused by
// CustomSearchAttributesMapper.GetFieldName. The server ranges over the
// field map, so which of several bad names it reports is map order; the
// names are sorted here for a deterministic answer.
func (f *Frontend) unaliasSearchAttributes(ctx context.Context, attributes *commonpb.SearchAttributes) (*commonpb.SearchAttributes, error) {
	types, err := f.customSearchAttributeTypes(ctx)
	if err != nil {
		return nil, err
	}
	fields := attributes.GetIndexedFields()
	if len(fields) == 0 {
		return attributes, nil
	}

	newIndexedFields := make(map[string]*commonpb.Payload, len(fields))
	mapped := false
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		payload := fields[name]
		if !isMappableSearchAttribute(name) {
			newIndexedFields[name] = payload
			continue
		}
		fieldName, err := searchAttributeFieldName(types, f.opts.Namespace, name)
		if err != nil {
			return nil, err
		}
		if fieldName != name {
			mapped = true
		}
		newIndexedFields[fieldName] = payload
	}
	if !mapped {
		return attributes, nil
	}
	return &commonpb.SearchAttributes{IndexedFields: newIndexedFields}, nil
}

// validateSearchAttributeValues is the server's Validator.Validate. Its
// settings are the dev server's dynamic config defaults:
// system.visibilityAllowList is true and
// system.suppressErrorSetSystemSearchAttribute is false. The server ranges
// over the field map, so which of several bad values it reports is map
// order; the names are sorted here for a deterministic answer.
func (f *Frontend) validateSearchAttributeValues(ctx context.Context, attributes *commonpb.SearchAttributes) error {
	fields := attributes.GetIndexedFields()
	if len(fields) == 0 {
		return nil
	}
	if len(fields) > searchAttributesNumberOfKeysLimit {
		return serviceerror.NewInvalidArgumentf("number of search attributes %d exceeds limit %d", len(fields), searchAttributesNumberOfKeysLimit)
	}

	types, err := f.customSearchAttributeTypes(ctx)
	if err != nil {
		return serviceerror.NewUnavailablef("unable to get search attributes from cluster metadata: %v", err)
	}

	decoded := make(map[string]any, len(fields))
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		payload := fields[name]
		// A user search attribute cannot be a system search attribute.
		if _, err = searchAttributeType(types, name, systemSearchAttributeCategory); err == nil {
			// system.suppressErrorSetSystemSearchAttribute is false.
			return serviceerror.NewInvalidArgumentf("%s attribute can't be set in SearchAttributes", name)
		}

		saType, err := searchAttributeType(types, name, customSearchAttributeCategory|predefinedSearchAttributeCategory)
		if err != nil {
			if errors.Is(err, errInvalidSearchAttributeName) {
				return searchAttributeValidationError(types, f.opts.Namespace, "search attribute %s is not defined", name)
			}
			return searchAttributeValidationError(types, f.opts.Namespace,
				fmt.Sprintf("unable to get %s search attribute type: %v", "%s", err), name)
		}

		// A predefined search attribute outside the server's white list is
		// internal-only, like a system search attribute.
		if _, ok := predefinedSearchAttributes[name]; ok {
			if _, ok = predefinedSearchAttributeWhiteList[name]; !ok {
				return serviceerror.NewInvalidArgumentf("%s attribute can't be set in SearchAttributes", name)
			}
		}
		value, err := decodeSearchAttributeValue(payload, saType, true)
		if err != nil {
			var invalidValue any
			if err = decodeSearchAttributePayload(payload, &invalidValue); err != nil {
				invalidValue = fmt.Sprintf("value from <%s>", payload.String())
			}
			return searchAttributeValidationError(types, f.opts.Namespace,
				fmt.Sprintf("invalid value for search attribute %s of type %s: %v", "%s", saType, invalidValue), name)
		}
		decoded[name] = value
	}

	// The SQL visibility store's ValidateCustomSearchAttributes returns its
	// input and nil, so the decoded map has no further validation.
	_ = decoded
	return nil
}

// validateSearchAttributes is the frontend's unaliasedSearchAttributesFrom:
// UnaliasFields, then validateSearchAttributes (Validator.Validate followed
// by Validator.ValidateSize). UnaliasFields looks up the namespace's mapper
// first, so another namespace is NamespaceNotFound before anything else,
// with search attributes or without.
func (f *Frontend) validateSearchAttributes(ctx context.Context, ns string, attributes *commonpb.SearchAttributes) (*commonpb.SearchAttributes, error) {
	if err := f.checkNamespace(ns); err != nil {
		return nil, err
	}
	unaliased, err := f.unaliasSearchAttributes(ctx, attributes)
	if err != nil {
		return nil, err
	}
	if err := f.validateSearchAttributeValues(ctx, unaliased); err != nil {
		return nil, err
	}
	if err := validateSearchAttributeSizes(unaliased); err != nil {
		return nil, err
	}
	return unaliased, nil
}

// searchAttributeValidationError is the server's Validator.validationError
// and getAlias. Known custom search attributes are their own aliases here.
func searchAttributeValidationError(types map[string]enumspb.IndexedValueType, namespace, msg, fieldName string) error {
	alias := fieldName
	if isMappableSearchAttribute(fieldName) {
		var err error
		alias, err = searchAttributeAlias(types, namespace, fieldName)
		if err != nil {
			return err
		}
	}
	return serviceerror.NewInvalidArgumentf(msg, alias)
}

func decodeSearchAttributePayload(payload *commonpb.Payload, valuePtr any) error {
	// The server's common/payload.Decode uses the SDK's default data
	// converter for these payloads.
	return converter.GetDefaultDataConverter().FromPayload(payload, valuePtr)
}

// decodeSearchAttributeValue is the server's DecodeValue.
func decodeSearchAttributeValue(value *commonpb.Payload, typ enumspb.IndexedValueType, allowList bool) (any, error) {
	if typ == enumspb.INDEXED_VALUE_TYPE_UNSPECIFIED {
		var err error
		typ, err = enumspb.IndexedValueTypeFromString(string(value.GetMetadata()[searchAttributeMetadataType]))
		if err != nil {
			return nil, fmt.Errorf("%w: %v", errInvalidSearchAttributeType, typ)
		}
	}

	switch typ {
	case enumspb.INDEXED_VALUE_TYPE_BOOL:
		return decodeSearchAttributeValueTyped[bool](value, allowList)
	case enumspb.INDEXED_VALUE_TYPE_DATETIME:
		return decodeSearchAttributeValueTyped[time.Time](value, allowList)
	case enumspb.INDEXED_VALUE_TYPE_DOUBLE:
		return decodeSearchAttributeValueTyped[float64](value, allowList)
	case enumspb.INDEXED_VALUE_TYPE_INT:
		return decodeSearchAttributeValueTyped[int64](value, allowList)
	case enumspb.INDEXED_VALUE_TYPE_KEYWORD:
		return validateSearchAttributeStrings(decodeSearchAttributeValueTyped[string](value, allowList))
	case enumspb.INDEXED_VALUE_TYPE_TEXT:
		return validateSearchAttributeStrings(decodeSearchAttributeValueTyped[string](value, allowList))
	case enumspb.INDEXED_VALUE_TYPE_KEYWORD_LIST:
		return validateSearchAttributeStrings(decodeSearchAttributeValueTyped[[]string](value, false))
	default:
		return nil, fmt.Errorf("%w: %v", errInvalidSearchAttributeType, typ)
	}
}

func validateSearchAttributeStrings(value any, err error) (any, error) {
	if err != nil {
		return value, err
	}
	switch typed := value.(type) {
	case string:
		if !utf8.ValidString(typed) {
			return nil, fmt.Errorf("%w: %s", errInvalidSearchAttributeUTF8, typed)
		}
	case []string:
		for _, item := range typed {
			if !utf8.ValidString(item) {
				return nil, fmt.Errorf("%w: %s", errInvalidSearchAttributeUTF8, item)
			}
		}
	}
	return value, nil
}

// decodeSearchAttributeValueTyped is the server's decodeValueTyped: decode
// the scalar first, then a list of the scalar type. Lists of one are scalar
// values, empty lists and nils are removals, and only visibilityAllowList
// (true here) admits a longer list for a scalar type.
func decodeSearchAttributeValueTyped[T any](value *commonpb.Payload, allowList bool) (any, error) {
	var val *T
	if err := decodeSearchAttributePayload(value, &val); err != nil {
		var listVal []T
		if err := decodeSearchAttributePayload(value, &listVal); err != nil {
			return nil, err
		}
		if len(listVal) == 0 {
			return nil, nil
		}
		if allowList {
			return listVal, nil
		}
		if len(listVal) == 1 {
			return listVal[0], nil
		}
		return nil, fmt.Errorf("list of values not allowed for type %T", listVal[0])
	}
	if val == nil {
		return nil, nil
	}
	return *val, nil
}
