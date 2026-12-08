package schema

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Issue is the one defect a parse reports.
type Issue struct {
	// Code is the zod issue code: invalid_type, too_small, too_big,
	// invalid_format, invalid_value, invalid_union, unrecognized_keys, or custom.
	Code string
	// Path locates the value: string keys and int indexes.
	Path    Path
	Message string
}

// Path locates a value inside a document.
type Path []any

// At returns the path of a field or an element under this one.
func (path Path) At(segment any) Path {
	next := make(Path, len(path), len(path)+1)
	copy(next, path)

	return append(next, segment)
}

// Parse walks one document and keeps the first issue it meets. Every reader
// returns a zero value once an issue is recorded, so a caller reads fields in
// schema order without checking after each one, and asks Issue at the end.
type Parse struct {
	issue *Issue
}

// Failed reports whether an issue has been recorded.
func (parse *Parse) Failed() bool { return parse.issue != nil }

// Issue returns the first issue, or nil for a document that parsed.
func (parse *Parse) Issue() *Issue { return parse.issue }

// Fail records an issue unless an earlier one stands.
func (parse *Parse) Fail(code string, path Path, message string) {
	if parse.issue == nil {
		parse.issue = &Issue{Code: code, Path: path, Message: message}
	}
}

// Custom records the issue a transform or refinement raises with its own message.
func (parse *Parse) Custom(path Path, message string) {
	parse.Fail("custom", path, message)
}

// or returns the schema's own message when it has one, and zod's otherwise.
func or(custom string, fallback string) string {
	if custom != "" {
		return custom
	}

	return fallback
}

func (parse *Parse) invalidType(value Value, path Path, expected string, custom string) {
	parse.Fail("invalid_type", path, or(custom, "Invalid input: expected "+expected+", received "+value.typeName()))
}

// String reads a string. custom replaces zod's message when it is not empty.
func (parse *Parse) String(value Value, path Path, custom string) string {
	if parse.Failed() {
		return ""
	}
	if value.Kind != String {
		parse.invalidType(value, path, "string", custom)

		return ""
	}

	return value.Text
}

// OptionalString reads a string field that may be absent.
func (parse *Parse) OptionalString(value Value, path Path, custom string) (string, bool) {
	if parse.Failed() || value.Kind == Undefined {
		return "", false
	}

	return parse.String(value, path, custom), !parse.Failed()
}

// Bool reads a boolean.
func (parse *Parse) Bool(value Value, path Path, custom string) bool {
	if parse.Failed() {
		return false
	}
	if value.Kind != Bool {
		parse.invalidType(value, path, "boolean", custom)

		return false
	}

	return value.Bool
}

// MaxSafeInteger is the largest integer a JSON number carries exactly.
const MaxSafeInteger = 1<<53 - 1

// Int reads a safe integer, the values `z.int()` accepts: `1.0` and `1e2` are
// integers, `1.5` is not.
func (parse *Parse) Int(value Value, path Path, custom string) int64 {
	if parse.Failed() {
		return 0
	}
	if value.Kind != Number {
		parse.invalidType(value, path, "number", custom)

		return 0
	}
	if math.IsInf(value.Number, 0) {
		// zod refuses an infinite number as not a number at all.
		parse.invalidType(value, path, "number", custom)

		return 0
	}
	if value.Number != math.Trunc(value.Number) {
		parse.invalidType(value, path, "int", custom)

		return 0
	}
	if value.Number > MaxSafeInteger {
		parse.Fail("too_big", path, or(custom, "Too big: expected int to be <=9007199254740991"))

		return 0
	}
	if value.Number < -MaxSafeInteger {
		parse.Fail("too_small", path, or(custom, "Too small: expected int to be >=-9007199254740991"))

		return 0
	}

	return int64(value.Number)
}

// AtLeast checks a number's inclusive lower bound.
func (parse *Parse) AtLeast(number int64, path Path, minimum int64, custom string) {
	if !parse.Failed() && number < minimum {
		parse.Fail("too_small", path, or(custom, "Too small: expected number to be >="+strconv.FormatInt(minimum, 10)))
	}
}

// Above checks a number's exclusive lower bound.
func (parse *Parse) Above(number int64, path Path, minimum int64, custom string) {
	if !parse.Failed() && number <= minimum {
		parse.Fail("too_small", path, or(custom, "Too small: expected number to be >"+strconv.FormatInt(minimum, 10)))
	}
}

// AtMost checks a number's inclusive upper bound.
func (parse *Parse) AtMost(number int64, path Path, maximum int64, custom string) {
	if !parse.Failed() && number > maximum {
		parse.Fail("too_big", path, or(custom, "Too big: expected number to be <="+strconv.FormatInt(maximum, 10)))
	}
}

// MinLength checks a string's minimum length. zod measures a string in Unicode
// code points, so an astral character counts once.
func (parse *Parse) MinLength(text string, path Path, minimum int, custom string) {
	if !parse.Failed() && utf8.RuneCountInString(text) < minimum {
		parse.Fail("too_small", path, or(custom, fmt.Sprintf("Too small: expected string to have >=%d characters", minimum)))
	}
}

// MaxLength checks a string's maximum length, in Unicode code points.
func (parse *Parse) MaxLength(text string, path Path, maximum int, custom string) {
	if !parse.Failed() && utf8.RuneCountInString(text) > maximum {
		parse.Fail("too_big", path, or(custom, fmt.Sprintf("Too big: expected string to have <=%d characters", maximum)))
	}
}

// Pattern is a regular expression with the source text a zod message quotes.
type Pattern struct {
	Expression *regexp.Regexp
	// Source is the JavaScript literal, such as `/^[a-z]+$/u`.
	Source string
}

// Matches checks a string against a pattern.
func (parse *Parse) Matches(text string, path Path, pattern Pattern, custom string) {
	if !parse.Failed() && !pattern.Expression.MatchString(text) {
		parse.Fail("invalid_format", path, or(custom, "Invalid string: must match pattern "+pattern.Source))
	}
}

// Literal reads a string that must equal one value.
func (parse *Parse) Literal(value Value, path Path, expected string, custom string) {
	if parse.Failed() {
		return
	}
	if value.Kind != String || value.Text != expected {
		parse.Fail("invalid_value", path, or(custom, "Invalid input: expected "+strconv.Quote(expected)))
	}
}

// Enum reads a string that must be one of the options.
func (parse *Parse) Enum(value Value, path Path, options []string, custom string) string {
	if parse.Failed() {
		return ""
	}
	if value.Kind == String {
		for _, option := range options {
			if value.Text == option {
				return option
			}
		}
	}

	quoted := make([]string, len(options))
	for index, option := range options {
		quoted[index] = strconv.Quote(option)
	}
	parse.Fail("invalid_value", path, or(custom, "Invalid option: expected one of "+strings.Join(quoted, "|")))

	return ""
}

// Array reads an array's items.
func (parse *Parse) Array(value Value, path Path, custom string) []Value {
	if parse.Failed() {
		return nil
	}
	if value.Kind != Array {
		parse.invalidType(value, path, "array", custom)

		return nil
	}

	return value.Items
}

// MinItems checks an array's minimum length.
func (parse *Parse) MinItems(count int, path Path, minimum int, custom string) {
	if !parse.Failed() && count < minimum {
		parse.Fail("too_small", path, or(custom, fmt.Sprintf("Too small: expected array to have >=%d items", minimum)))
	}
}

// Fields is an object being read. A strict object reports its unknown keys only
// after every declared field has been read, which is where zod reports them.
type Fields struct {
	parse  *Parse
	value  Value
	path   Path
	custom string
	known  map[string]struct{}
}

// Object starts reading an object. custom is the object's own message: it
// replaces zod's for a value that is not an object and for unknown keys.
func (parse *Parse) Object(value Value, path Path, custom string) *Fields {
	fields := &Fields{parse: parse, path: path, custom: custom, known: map[string]struct{}{}}
	if parse.Failed() {
		return fields
	}
	if value.Kind != Object {
		parse.invalidType(value, path, "object", custom)

		return fields
	}
	fields.value = value

	return fields
}

// Get returns a declared field, Undefined when it is absent.
func (fields *Fields) Get(key string) Value {
	fields.known[key] = struct{}{}

	return fields.value.Field(key)
}

// At is the path of a field of this object.
func (fields *Fields) At(key string) Path { return fields.path.At(key) }

// Keys lists the object's keys in document order.
func (fields *Fields) Keys() []string { return fields.value.Keys }

// Strict reports the keys no Get asked for. Call it after the last field.
func (fields *Fields) Strict() {
	if fields.parse.Failed() || fields.value.Kind != Object {
		return
	}

	unknown := []string{}
	for _, key := range fields.value.Keys {
		if _, declared := fields.known[key]; !declared {
			// zod wraps a key in quotes without escaping it.
			unknown = append(unknown, `"`+key+`"`)
		}
	}
	if len(unknown) == 0 {
		return
	}

	label := "Unrecognized key: "
	if len(unknown) > 1 {
		label = "Unrecognized keys: "
	}
	fields.parse.Fail("unrecognized_keys", fields.path, or(fields.custom, label+strings.Join(unknown, ", ")))
}

// Discriminator reads the tag of a discriminated union: the object and the
// option its tag names. custom is the union's own message; without one zod
// lists the options.
func (parse *Parse) Discriminator(value Value, path Path, key string, options []string, custom string) string {
	if parse.Failed() {
		return ""
	}
	if value.Kind != Object {
		parse.invalidType(value, path, "object", custom)

		return ""
	}

	tag := value.Field(key)
	if tag.Kind == String {
		for _, option := range options {
			if tag.Text == option {
				return option
			}
		}
	}

	quoted := make([]string, len(options))
	for index, option := range options {
		quoted[index] = "'" + option + "'"
	}
	parse.Fail("invalid_union", path.At(key), or(custom, "Invalid discriminator value. Expected "+strings.Join(quoted, " | ")))

	return ""
}

// Record reads an object whose keys are data: every key in document order.
func (parse *Parse) Record(value Value, path Path, custom string) []string {
	if parse.Failed() {
		return nil
	}
	if value.Kind != Object {
		parse.invalidType(value, path, "record", custom)

		return nil
	}

	return value.Keys
}
