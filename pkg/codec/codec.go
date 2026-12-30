package codec

import (
	jsonv1 "encoding/json"
	"encoding/json/v2"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"sync"

	"github.com/fxamacker/cbor/v2"
)

type Codec interface {
	Marshal(any) ([]byte, error)
	Unmarshal([]byte, any) error
}

func New(name string) (Codec, error) {
	switch name {
	case "json":
		return jsonCodec{}, nil
	case "cbor":
		return sharedCBOR()
	default:
		return nil, fmt.Errorf("unknown encoding: %q", name)
	}
}

var (
	cborOnce   sync.Once
	cborShared cborCodec
	cborErr    error
)

// sharedCBOR builds the CBOR codec once; its modes are safe for concurrent use.
func sharedCBOR() (Codec, error) {
	cborOnce.Do(func() { cborShared, cborErr = newCBORCodec() })
	if cborErr != nil {
		return nil, cborErr
	}
	return cborShared, nil
}

type jsonCodec struct{}

func (jsonCodec) Marshal(v any) ([]byte, error) {
	return json.Marshal(v, json.Deterministic(true), json.FormatNilMapAsNull(true), json.FormatNilSliceAsNull(true))
}

func (jsonCodec) Unmarshal(data []byte, v any) error {
	return json.Unmarshal(data, v)
}

type cborCodec struct {
	enc cbor.EncMode
	dec cbor.DecMode
}

func newCBORCodec() (cborCodec, error) {
	encOpts := cbor.CanonicalEncOptions()
	enc, err := encOpts.EncMode()
	if err != nil {
		return cborCodec{}, fmt.Errorf("cbor enc mode: %w", err)
	}

	decOpts := cbor.DecOptions{
		DefaultMapType: reflect.TypeFor[map[string]any](),
	}
	dec, err := decOpts.DecMode()
	if err != nil {
		return cborCodec{}, fmt.Errorf("cbor dec mode: %w", err)
	}

	return cborCodec{enc: enc, dec: dec}, nil
}

func (c cborCodec) Marshal(v any) ([]byte, error) {
	nv, _ := normalizeCBORValue(v)
	return c.enc.Marshal(nv)
}

// parseJSONNumber converts encoding/json.Number into a numeric Go value so
// fxamacker/cbor encodes it as a CBOR integer/float instead of a text string.
func parseJSONNumber(n jsonv1.Number) any {
	if i, err := n.Int64(); err == nil {
		return i
	}
	if u, err := strconv.ParseUint(string(n), 10, 64); err == nil {
		return u
	}
	if f, err := n.Float64(); err == nil {
		return f
	}
	return string(n)
}

func normalizeCBORValue(v any) (any, bool) {
	if v == nil {
		return nil, false
	}
	switch val := v.(type) {
	case jsonv1.Number:
		return parseJSONNumber(val), true
	case map[string]any:
		var out map[string]any
		for k, elem := range val {
			if nv, changed := normalizeCBORValue(elem); changed {
				if out == nil {
					out = maps.Clone(val)
				}
				out[k] = nv
			}
		}
		if out != nil {
			return out, true
		}
		return v, false
	case []any:
		var out []any
		for i := range val {
			if nv, changed := normalizeCBORValue(val[i]); changed {
				if out == nil {
					out = slices.Clone(val)
				}
				out[i] = nv
			}
		}
		if out != nil {
			return out, true
		}
		return v, false
	case bool, string,
		int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64, uintptr,
		float32, float64:
		return v, false
	}

	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Map:
		if rv.IsNil() || rv.Len() == 0 {
			return v, false
		}
		switch rv.Type().Elem().Kind() {
		case reflect.Interface, reflect.Map, reflect.Slice, reflect.Struct, reflect.Pointer:
		default:
			return v, false
		}
		var out reflect.Value
		iter := rv.MapRange()
		for iter.Next() {
			mk := iter.Key()
			mv := iter.Value()
			if !mv.CanInterface() {
				continue
			}
			nv, changed := normalizeCBORValue(mv.Interface())
			if !changed {
				continue
			}
			if !out.IsValid() {
				out = reflect.MakeMapWithSize(rv.Type(), rv.Len())
				copyIter := rv.MapRange()
				for copyIter.Next() {
					out.SetMapIndex(copyIter.Key(), copyIter.Value())
				}
			}
			if nv == nil {
				out.SetMapIndex(mk, reflect.Zero(rv.Type().Elem()))
			} else if nrv := reflect.ValueOf(nv); nrv.Type().AssignableTo(rv.Type().Elem()) {
				out.SetMapIndex(mk, nrv)
			}
		}
		if out.IsValid() {
			return out.Interface(), true
		}
		return v, false
	case reflect.Slice:
		if rv.IsNil() || rv.Len() == 0 {
			return v, false
		}
		switch rv.Type().Elem().Kind() {
		case reflect.Interface, reflect.Map, reflect.Slice, reflect.Struct, reflect.Pointer:
		default:
			return v, false
		}
		var out reflect.Value
		for i := range rv.Len() {
			ev := rv.Index(i)
			if !ev.CanInterface() {
				continue
			}
			nv, changed := normalizeCBORValue(ev.Interface())
			if !changed {
				continue
			}
			if !out.IsValid() {
				out = reflect.MakeSlice(rv.Type(), rv.Len(), rv.Len())
				reflect.Copy(out, rv)
			}
			if nv == nil {
				out.Index(i).Set(reflect.Zero(rv.Type().Elem()))
			} else if nrv := reflect.ValueOf(nv); nrv.Type().AssignableTo(rv.Type().Elem()) {
				out.Index(i).Set(nrv)
			}
		}
		if out.IsValid() {
			return out.Interface(), true
		}
		return v, false
	case reflect.Pointer:
		if rv.IsNil() || rv.Elem().Kind() != reflect.Struct {
			return v, false
		}
		norm, changed := normalizeCBORStruct(rv.Elem())
		if !changed {
			return v, false
		}
		ptr := reflect.New(rv.Elem().Type())
		ptr.Elem().Set(norm)
		return ptr.Interface(), true
	case reflect.Struct:
		norm, changed := normalizeCBORStruct(rv)
		if !changed {
			return v, false
		}
		return norm.Interface(), true
	default:
		return v, false
	}
}

func normalizeCBORStruct(rv reflect.Value) (reflect.Value, bool) {
	rt := rv.Type()
	var out reflect.Value
	for i := range rv.NumField() {
		if !rt.Field(i).IsExported() {
			continue
		}
		fv := rv.Field(i)
		switch fv.Kind() {
		case reflect.Interface, reflect.Map, reflect.Slice, reflect.Struct, reflect.Pointer:
		default:
			continue
		}
		if !fv.CanInterface() {
			continue
		}
		nv, changed := normalizeCBORValue(fv.Interface())
		if !changed {
			continue
		}
		if !out.IsValid() {
			out = reflect.New(rt).Elem()
			out.Set(rv)
		}
		if nv == nil {
			out.Field(i).Set(reflect.Zero(fv.Type()))
		} else if nrv := reflect.ValueOf(nv); nrv.Type().AssignableTo(fv.Type()) {
			out.Field(i).Set(nrv)
		}
	}
	if out.IsValid() {
		return out, true
	}
	return rv, false
}

func (c cborCodec) Unmarshal(data []byte, v any) error {
	return c.dec.Unmarshal(data, v)
}
