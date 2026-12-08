// Package schema validates decoded JSON the way the TypeScript services do:
// strict objects, safe integers, and one reported issue, the first a depth-first
// walk meets. The TypeScript schemas are zod; this package reproduces the issue
// a zod parse reports first, with the same code, path, and message, so a request
// Control rejects is rejected for the same stated reason in either language.
package schema

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"sort"
	"strconv"
	"unicode/utf16"
)

// Kind is the JSON type of a Value.
type Kind int

const (
	// Undefined is an absent object field. No document decodes to it.
	Undefined Kind = iota
	Null
	Bool
	Number
	String
	Array
	Object
)

// Value is a decoded JSON document. An object keeps its keys in the order
// JavaScript would list them, which decides which issue a strict parse reports first.
type Value struct {
	Kind   Kind
	Bool   bool
	Number float64
	Text   string
	Items  []Value
	// Keys holds an object's keys in the order each first appeared, with array
	// indexes first, as JSON.parse orders them.
	Keys   []string
	fields map[string]Value
}

// ErrSyntax reports a document that is not one JSON value.
var ErrSyntax = errors.New("the document is not valid JSON")

// Decode reads one JSON document. Like JSON.parse, a repeated key keeps its
// first position and its last value.
func Decode(data []byte) (Value, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()

	value, err := decodeValue(decoder)
	if err != nil {
		return Value{}, ErrSyntax
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return Value{}, ErrSyntax
	}

	return value, nil
}

func decodeValue(decoder *json.Decoder) (Value, error) {
	token, err := decoder.Token()
	if err != nil {
		return Value{}, err
	}

	switch typed := token.(type) {
	case nil:
		return Value{Kind: Null}, nil
	case bool:
		return Value{Kind: Bool, Bool: typed}, nil
	case string:
		return Value{Kind: String, Text: typed}, nil
	case json.Number:
		number, err := strconv.ParseFloat(typed.String(), 64)
		if err != nil && !errors.Is(err, strconv.ErrRange) {
			return Value{}, err
		}

		return Value{Kind: Number, Number: number}, nil
	case json.Delim:
		if typed == '[' {
			return decodeArray(decoder)
		}
		if typed == '{' {
			return decodeObject(decoder)
		}
	}

	return Value{}, ErrSyntax
}

func decodeArray(decoder *json.Decoder) (Value, error) {
	items := []Value{}
	for decoder.More() {
		item, err := decodeValue(decoder)
		if err != nil {
			return Value{}, err
		}
		items = append(items, item)
	}
	if _, err := decoder.Token(); err != nil {
		return Value{}, err
	}

	return Value{Kind: Array, Items: items}, nil
}

func decodeObject(decoder *json.Decoder) (Value, error) {
	object := Value{Kind: Object, Keys: []string{}, fields: map[string]Value{}}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return Value{}, err
		}

		key, isString := token.(string)
		if !isString {
			return Value{}, ErrSyntax
		}

		field, err := decodeValue(decoder)
		if err != nil {
			return Value{}, err
		}
		if _, repeated := object.fields[key]; !repeated {
			object.Keys = append(object.Keys, key)
		}
		object.fields[key] = field
	}
	if _, err := decoder.Token(); err != nil {
		return Value{}, err
	}
	object.Keys = propertyOrder(object.Keys)

	return object, nil
}

// arrayIndex reports a key JavaScript treats as an array index: a canonical
// decimal integer below 2^32-1.
func arrayIndex(key string) (uint64, bool) {
	if key == "" || len(key) > 10 || len(key) > 1 && key[0] == '0' {
		return 0, false
	}
	for i := 0; i < len(key); i++ {
		if key[i] < '0' || key[i] > '9' {
			return 0, false
		}
	}

	index, err := strconv.ParseUint(key, 10, 64)
	if err != nil || index > math.MaxUint32-1 {
		return 0, false
	}

	return index, true
}

// propertyOrder puts keys in the order a JavaScript object lists them: array
// indexes ascending, then every other key in insertion order.
func propertyOrder(keys []string) []string {
	type indexed struct {
		key   string
		index uint64
	}

	indexes := []indexed{}
	named := make([]string, 0, len(keys))
	for _, key := range keys {
		if index, isIndex := arrayIndex(key); isIndex {
			indexes = append(indexes, indexed{key, index})
		} else {
			named = append(named, key)
		}
	}
	if len(indexes) == 0 {
		return keys
	}

	sort.Slice(indexes, func(left, right int) bool { return indexes[left].index < indexes[right].index })
	ordered := make([]string, 0, len(keys))
	for _, entry := range indexes {
		ordered = append(ordered, entry.key)
	}

	return append(ordered, named...)
}

// Field returns an object's field, or an Undefined value when it is absent.
func (value Value) Field(key string) Value {
	return value.fields[key]
}

// Has reports whether an object carries the key.
func (value Value) Has(key string) bool {
	_, present := value.fields[key]

	return present
}

// ObjectOf builds an object Value from keys and values in order, for callers
// that assemble a document in memory rather than decode one.
func ObjectOf(pairs ...Pair) Value {
	object := Value{Kind: Object, Keys: []string{}, fields: map[string]Value{}}
	for _, pair := range pairs {
		if _, repeated := object.fields[pair.Key]; !repeated {
			object.Keys = append(object.Keys, pair.Key)
		}
		object.fields[pair.Key] = pair.Value
	}

	return object
}

// Pair is one field of an object built with ObjectOf.
type Pair struct {
	Key   string
	Value Value
}

// StringOf wraps a string as a Value.
func StringOf(text string) Value { return Value{Kind: String, Text: text} }

// NumberOf wraps a number as a Value.
func NumberOf(number float64) Value { return Value{Kind: Number, Number: number} }

// BoolOf wraps a boolean as a Value.
func BoolOf(value bool) Value { return Value{Kind: Bool, Bool: value} }

// ArrayOf wraps values as an array Value.
func ArrayOf(items ...Value) Value {
	if items == nil {
		items = []Value{}
	}

	return Value{Kind: Array, Items: items}
}

// typeName is the name zod gives a value's type in an invalid_type message.
func (value Value) typeName() string {
	switch value.Kind {
	case Undefined:
		return "undefined"
	case Null:
		return "null"
	case Bool:
		return "boolean"
	case Number:
		switch {
		case math.IsNaN(value.Number):
			return "NaN"
		case math.IsInf(value.Number, 1):
			// A JSON number too large for a float64, such as 1e400.
			return "Infinity"
		case math.IsInf(value.Number, -1):
			return "-Infinity"
		}

		return "number"
	case String:
		return "string"
	case Array:
		return "array"
	default:
		return "object"
	}
}

// Length is a string's length as JavaScript's `length` counts it, in UTF-16
// code units. A limit the TypeScript services write as `value.length` is in
// this unit; a zod `.min()` or `.max()` is in code points instead.
func Length(text string) int {
	return len(utf16.Encode([]rune(text)))
}

// PropertyOrder returns keys in the order a JavaScript object built by
// assigning them in the given order lists them, which is the order
// JSON.stringify writes its members in.
func PropertyOrder(keys []string) []string {
	return propertyOrder(append([]string(nil), keys...))
}
