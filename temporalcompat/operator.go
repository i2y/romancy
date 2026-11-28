package temporalcompat

import (
	"context"
	"fmt"
	"maps"
	"slices"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/operatorservice/v1"
	"go.temporal.io/api/serviceerror"

	"github.com/i2y/romancy/temporalcompat/internal/visibility"
)

// operatorService is the cluster operator API the temporal CLI and SDKs use
// for search attribute registration.
type operatorService struct {
	operatorservice.UnimplementedOperatorServiceServer
	f *Frontend
}

// searchAttributeFile is the persisted registry of run-time custom search
// attributes: attribute name to indexed value type name.
type searchAttributeFile map[string]string

func searchAttributesPath(ns string) string {
	return "/temporal/" + nsKey(ns) + "/search_attributes"
}

// decodeSearchAttributeFile decodes the persisted type names.
func decodeSearchAttributeFile(rec *searchAttributeFile) (map[string]enumspb.IndexedValueType, error) {
	out := map[string]enumspb.IndexedValueType{}
	if rec == nil {
		return out, nil
	}
	for name, typeName := range *rec {
		typ, err := enumspb.IndexedValueTypeFromString(typeName)
		if err != nil || typ == enumspb.INDEXED_VALUE_TYPE_UNSPECIFIED {
			return nil, fmt.Errorf("decode search attribute %q: invalid type %q", name, typeName)
		}
		out[name] = typ
	}
	return out, nil
}

// runtimeSearchAttributes reads the attributes registered at run time.
func (f *Frontend) runtimeSearchAttributes(ctx context.Context) (map[string]enumspb.IndexedValueType, error) {
	rec, err := readRecord[searchAttributeFile](ctx, f.app.Storage(), searchAttributesPath(f.opts.Namespace))
	if err != nil {
		return nil, err
	}
	return decodeSearchAttributeFile(rec)
}

func (o *operatorService) ListSearchAttributes(ctx context.Context, req *operatorservice.ListSearchAttributesRequest) (*operatorservice.ListSearchAttributesResponse, error) {
	if err := o.f.checkNamespace(req.GetNamespace()); err != nil {
		return nil, err
	}
	runtime, err := o.f.runtimeSearchAttributes(ctx)
	if err != nil {
		return nil, err
	}
	custom := make(map[string]enumspb.IndexedValueType, len(o.f.opts.SearchAttributes)+len(runtime))
	maps.Copy(custom, o.f.opts.SearchAttributes)
	for name, typ := range runtime {
		if _, ok := custom[name]; !ok {
			custom[name] = typ
		}
	}
	return &operatorservice.ListSearchAttributesResponse{
		CustomAttributes: custom,
		SystemAttributes: maps.Clone(visibility.SystemAttributes),
		StorageSchema:    map[string]string{},
	}, nil
}

func (o *operatorService) AddSearchAttributes(ctx context.Context, req *operatorservice.AddSearchAttributesRequest) (*operatorservice.AddSearchAttributesResponse, error) {
	if err := o.f.checkNamespace(req.GetNamespace()); err != nil {
		return nil, err
	}
	attrs := req.GetSearchAttributes()
	err := o.f.inTx(ctx, func(tx context.Context) error {
		st := o.f.app.Storage()
		path := searchAttributesPath(o.f.opts.Namespace)
		rec, version, err := lockRecord[searchAttributeFile](tx, st, path)
		if err != nil {
			return err
		}
		runtime, err := decodeSearchAttributeFile(rec)
		if err != nil {
			return err
		}

		// Validate the whole request before changing anything.
		for _, name := range slices.Sorted(maps.Keys(attrs)) {
			typ := attrs[name]
			switch {
			case name == "":
				return serviceerror.NewInvalidArgumentf("search attribute name must not be empty")
			case typ == enumspb.INDEXED_VALUE_TYPE_UNSPECIFIED:
				return serviceerror.NewInvalidArgumentf("search attribute %q has no type", name)
			}
			if _, ok := visibility.SystemAttributes[name]; ok {
				return serviceerror.NewInvalidArgumentf("search attribute %q is a system attribute", name)
			}
			if existing, ok := o.f.opts.SearchAttributes[name]; ok && existing != typ {
				return serviceerror.NewInvalidArgumentf("search attribute %q is already registered with type %s", name, existing)
			}
			if existing, ok := runtime[name]; ok && existing != typ {
				return serviceerror.NewInvalidArgumentf("search attribute %q is already registered with type %s", name, existing)
			}
		}

		changed := false
		for name, typ := range attrs {
			if existing, ok := o.f.opts.SearchAttributes[name]; ok && existing == typ {
				continue
			}
			if existing, ok := runtime[name]; ok && existing == typ {
				continue
			}
			if rec == nil {
				rec = &searchAttributeFile{}
			}
			if *rec == nil {
				*rec = searchAttributeFile{}
			}
			(*rec)[name] = typ.String()
			changed = true
		}
		if !changed {
			return nil
		}
		return writeRecord(tx, st, path, rec, version)
	})
	if err != nil {
		return nil, err
	}
	return &operatorservice.AddSearchAttributesResponse{}, nil
}

func (o *operatorService) RemoveSearchAttributes(ctx context.Context, req *operatorservice.RemoveSearchAttributesRequest) (*operatorservice.RemoveSearchAttributesResponse, error) {
	if err := o.f.checkNamespace(req.GetNamespace()); err != nil {
		return nil, err
	}
	names := req.GetSearchAttributes()
	err := o.f.inTx(ctx, func(tx context.Context) error {
		st := o.f.app.Storage()
		path := searchAttributesPath(o.f.opts.Namespace)
		rec, version, err := lockRecord[searchAttributeFile](tx, st, path)
		if err != nil {
			return err
		}
		runtime, err := decodeSearchAttributeFile(rec)
		if err != nil {
			return err
		}

		// Validate the whole request before changing anything: configured
		// and system attributes are not removable, and every other missing
		// name is not found.
		for _, name := range slices.Sorted(slices.Values(names)) {
			if _, ok := visibility.SystemAttributes[name]; ok {
				return serviceerror.NewInvalidArgumentf("search attribute %q is a system attribute", name)
			}
			if _, ok := o.f.opts.SearchAttributes[name]; ok {
				return serviceerror.NewInvalidArgumentf("search attribute %q is registered in the frontend options", name)
			}
		}
		for _, name := range slices.Sorted(slices.Values(names)) {
			if _, ok := runtime[name]; !ok {
				return serviceerror.NewNotFoundf("search attribute %q is not registered", name)
			}
		}
		if len(names) == 0 {
			return nil
		}
		for _, name := range names {
			delete(*rec, name)
		}
		return writeRecord(tx, st, path, rec, version)
	})
	if err != nil {
		return nil, err
	}
	return &operatorservice.RemoveSearchAttributesResponse{}, nil
}
