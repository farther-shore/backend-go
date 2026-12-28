package backend

import (
	"encoding/json"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// What analytics stores of the properties of a measurement and of an event.
//
// Analytics is sent after the call that gave it, often after the handler has
// returned, and some frameworks (Fiber is one) lend strings that are only
// good until then. So what is kept is copied here: keepStorable copies the
// names, and plainValue the text.

// keepStorable returns the properties analytics can store, up to limit of them
// taken in name order, and the names of the others, in name order. stored
// gives the value to keep for a property, and false for one that cannot be
// kept. kept is nil when nothing is. Analytics never fails its caller, so
// nothing here does.
func keepStorable(given map[string]any, limit int, stored func(value any) (any, bool)) (kept map[string]any, dropped []string) {
	for _, name := range slices.SortedFunc(maps.Keys(given), compareUTF16) {
		value, ok := stored(given[name])
		if len(kept) == limit || !propertyPattern.MatchString(name) || !ok {
			dropped = append(dropped, name)
			continue
		}
		if kept == nil {
			kept = map[string]any{}
		}
		kept[strings.Clone(name)] = value
	}
	return kept, dropped
}

// compareUTF16 orders names by UTF-16 code unit, as every backend SDK does:
// it decides which properties are kept when there are too many.
func compareUTF16(a, b string) int {
	return slices.Compare(utf16.Encode([]rune(a)), utf16.Encode([]rune(b)))
}

// plainTypes are the types a property is stored as, by the kind of the value
// given.
var plainTypes = map[reflect.Kind]reflect.Type{
	reflect.String: reflect.TypeFor[string](), reflect.Bool: reflect.TypeFor[bool](),
	reflect.Int: reflect.TypeFor[int](), reflect.Int8: reflect.TypeFor[int8](),
	reflect.Int16: reflect.TypeFor[int16](), reflect.Int32: reflect.TypeFor[int32](),
	reflect.Int64: reflect.TypeFor[int64](), reflect.Uint: reflect.TypeFor[uint](),
	reflect.Uint8: reflect.TypeFor[uint8](), reflect.Uint16: reflect.TypeFor[uint16](),
	reflect.Uint32: reflect.TypeFor[uint32](), reflect.Uint64: reflect.TypeFor[uint64](),
	reflect.Float32: reflect.TypeFor[float32](), reflect.Float64: reflect.TypeFor[float64](),
}

// plainValue returns the string, bool or number that value holds. A value of
// a type defined over one of those, such as `type Format string` or an
// int-based enum, is the plain value under it, and a [json.Number] is the
// number it spells. Text is returned as a copy. ok is false for anything else.
func plainValue(value any) (plain any, ok bool) {
	if number, isNumber := value.(json.Number); isNumber {
		parsed, err := number.Float64()
		return parsed, err == nil
	}
	held := reflect.ValueOf(value)
	base, ok := plainTypes[held.Kind()]
	if !ok {
		return nil, false
	}
	if base.Kind() == reflect.String {
		return strings.Clone(held.String()), true
	}
	return held.Convert(base).Interface(), true
}

// storableText reports whether analytics can store text.
func storableText(text string) bool {
	return text != "" && len(text) <= maxPropertyBytes && utf8.ValidString(text) &&
		!strings.ContainsFunc(text, func(r rune) bool { return r < ' ' || r == 0x7f })
}

// storedText returns the bool or the text analytics stores for value, and
// false when value is neither.
func storedText(value any) (any, bool) {
	plain, _ := plainValue(value)
	switch plain := plain.(type) {
	case bool:
		return plain, true
	case string:
		return plain, storableText(plain)
	}
	return nil, false
}

// storedEventValue returns what an event stores for value, and false when it
// cannot store it. Unlike a measurement, an event also stores numbers.
func storedEventValue(value any) (any, bool) {
	plain, ok := plainValue(value)
	if !ok {
		return nil, false
	}
	switch plain := plain.(type) {
	case float64:
		return plain, !math.IsNaN(plain) && !math.IsInf(plain, 0)
	case float32:
		return plain, !math.IsNaN(float64(plain)) && !math.IsInf(float64(plain), 0)
	case string:
		return plain, storableText(plain)
	}
	return plain, true
}
