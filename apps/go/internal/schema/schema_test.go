package schema

import (
	"errors"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

func mustDecode(t *testing.T, document string) Value {
	t.Helper()

	value, err := Decode([]byte(document))
	if err != nil {
		t.Fatalf("Decode(%s): %v", document, err)
	}

	return value
}

func TestDecodeKeepsJavaScriptPropertyOrder(t *testing.T) {
	value := mustDecode(t, `{"b":1,"10":2,"a":3,"2":4,"01":5,"b":6,"4294967295":7,"4294967294":8}`)

	want := []string{"2", "10", "4294967294", "b", "a", "01", "4294967295"}
	if !reflect.DeepEqual(value.Keys, want) {
		t.Fatalf("keys = %q, want %q", value.Keys, want)
	}
	if got := value.Field("b").Number; got != 6 {
		t.Fatalf("a repeated key kept %v, want its last value 6", got)
	}
	if value.Has("missing") || value.Field("missing").Kind != Undefined {
		t.Fatal("an absent field must read as Undefined")
	}
}

func TestDecodeReadsEveryKind(t *testing.T) {
	value := mustDecode(t, ` {"n":null,"t":true,"s":"😀","f":1.5e2,"l":[1,[],{}],"big":1e999} `)

	if value.Field("n").Kind != Null || !value.Field("t").Bool {
		t.Fatal("null or true decoded wrongly")
	}
	if got := value.Field("s").Text; got != "😀" {
		t.Fatalf("string = %q", got)
	}
	if got := value.Field("f").Number; got != 150 {
		t.Fatalf("number = %v", got)
	}

	list := value.Field("l")
	if list.Kind != Array || len(list.Items) != 3 || list.Items[1].Kind != Array || list.Items[2].Kind != Object {
		t.Fatalf("list = %+v", list)
	}
	if list.Items[1].Items == nil || list.Items[2].Keys == nil {
		t.Fatal("an empty array or object must not be nil")
	}

	parse := &Parse{}
	parse.Int(value.Field("big"), Path{"big"}, "")
	if parse.Issue() == nil || parse.Issue().Code != "invalid_type" {
		t.Fatalf("an out-of-range number must not read as an integer: %+v", parse.Issue())
	}
}

func TestDecodeRefusesWhatJSONParseRefuses(t *testing.T) {
	documents := []string{
		"", " ", "{", "[1,]", `{"a":1,}`, `{"a"}`, `{a:1}`, "1 2", "{} []", "'a'", "01", "+1", ".5", "1.",
		"NaN", "Infinity", "undefined", `"a`, "\"\t\"", `"\x"`, "tru", "[1 2]", `{"a":1 "b":2}`, "]", "}",
	}
	for _, document := range documents {
		if _, err := Decode([]byte(document)); !errors.Is(err, ErrSyntax) {
			t.Errorf("Decode(%q) = %v, want ErrSyntax", document, err)
		}
	}
}

func TestPropertyOrder(t *testing.T) {
	keys := []string{"b", "3", "a", "1", "-1", "1.0", ""}

	got := PropertyOrder(keys)
	if want := []string{"1", "3", "b", "a", "-1", "1.0", ""}; !reflect.DeepEqual(got, want) {
		t.Fatalf("PropertyOrder = %q, want %q", got, want)
	}
	if keys[0] != "b" || keys[1] != "3" {
		t.Fatalf("PropertyOrder changed its argument: %q", keys)
	}
	if got := PropertyOrder(nil); len(got) != 0 {
		t.Fatalf("PropertyOrder(nil) = %q", got)
	}
}

func TestObjectOfKeepsFirstPositionAndLastValue(t *testing.T) {
	value := ObjectOf(Pair{"a", NumberOf(1)}, Pair{"b", BoolOf(true)}, Pair{"a", StringOf("x")})

	if !reflect.DeepEqual(value.Keys, []string{"a", "b"}) || value.Field("a").Text != "x" {
		t.Fatalf("object = %+v", value)
	}
	if empty := ArrayOf(); empty.Kind != Array || empty.Items == nil {
		t.Fatalf("ArrayOf() = %+v", empty)
	}
}

func TestLengthUnits(t *testing.T) {
	if got := Length("a😀é"); got != 4 {
		t.Fatalf("Length counts UTF-16 units: got %d, want 4", got)
	}

	parse := &Parse{}
	parse.MaxLength("😀😀", Path{}, 2, "")
	parse.MinLength("😀", Path{}, 1, "")
	if parse.Failed() {
		t.Fatalf("an astral character counts once: %+v", parse.Issue())
	}

	parse.MaxLength("😀😀😀", Path{"name"}, 2, "")
	expectIssue(t, parse, "too_big", Path{"name"}, "Too big: expected string to have <=2 characters")

	parse = &Parse{}
	parse.MinLength("", Path{"name"}, 1, "")
	expectIssue(t, parse, "too_small", Path{"name"}, "Too small: expected string to have >=1 characters")
}

func expectIssue(t *testing.T, parse *Parse, code string, path Path, message string) {
	t.Helper()

	issue := parse.Issue()
	if issue == nil {
		t.Fatalf("no issue, want %s %q", code, message)
	}
	if issue.Code != code || issue.Message != message {
		t.Fatalf("issue = %s %q, want %s %q", issue.Code, issue.Message, code, message)
	}
	if len(issue.Path) != len(path) || len(path) > 0 && !reflect.DeepEqual(issue.Path, path) {
		t.Fatalf("path = %v, want %v", issue.Path, path)
	}
}

func TestIntAcceptsWhatZodIntAccepts(t *testing.T) {
	accepted := map[string]int64{
		"1": 1, "1.0": 1, "1e2": 100, "-0": 0, "9007199254740991": MaxSafeInteger, "-9007199254740991": -MaxSafeInteger,
	}
	for document, want := range accepted {
		parse := &Parse{}
		if got := parse.Int(mustDecode(t, document), Path{}, ""); parse.Failed() || got != want {
			t.Errorf("Int(%s) = %d, %+v; want %d", document, got, parse.Issue(), want)
		}
	}

	refused := []struct {
		document string
		code     string
		message  string
	}{
		{"1.5", "invalid_type", "Invalid input: expected int, received number"},
		{`"1"`, "invalid_type", "Invalid input: expected number, received string"},
		{"null", "invalid_type", "Invalid input: expected number, received null"},
		{"[]", "invalid_type", "Invalid input: expected number, received array"},
		{"{}", "invalid_type", "Invalid input: expected number, received object"},
		{"true", "invalid_type", "Invalid input: expected number, received boolean"},
		{"9007199254740992", "too_big", "Too big: expected int to be <=9007199254740991"},
		{"-9007199254740992", "too_small", "Too small: expected int to be >=-9007199254740991"},
	}
	for _, vector := range refused {
		parse := &Parse{}
		parse.Int(mustDecode(t, vector.document), Path{"n"}, "")
		expectIssue(t, parse, vector.code, Path{"n"}, vector.message)
	}

	parse := &Parse{}
	parse.Int(Value{}, Path{"n"}, "")
	expectIssue(t, parse, "invalid_type", Path{"n"}, "Invalid input: expected number, received undefined")
}

func TestBounds(t *testing.T) {
	parse := &Parse{}
	parse.AtLeast(1, Path{}, 1, "")
	parse.Above(2, Path{}, 1, "")
	parse.AtMost(3, Path{}, 3, "")
	parse.MinItems(1, Path{}, 1, "")
	if parse.Failed() {
		t.Fatalf("bounds are inclusive where stated: %+v", parse.Issue())
	}

	parse.Above(1, Path{"n"}, 1, "")
	expectIssue(t, parse, "too_small", Path{"n"}, "Too small: expected number to be >1")

	parse = &Parse{}
	parse.AtLeast(0, Path{"n"}, 1, "")
	expectIssue(t, parse, "too_small", Path{"n"}, "Too small: expected number to be >=1")

	parse = &Parse{}
	parse.AtMost(4, Path{"n"}, 3, "")
	expectIssue(t, parse, "too_big", Path{"n"}, "Too big: expected number to be <=3")

	parse = &Parse{}
	parse.MinItems(0, Path{"list"}, 1, "")
	expectIssue(t, parse, "too_small", Path{"list"}, "Too small: expected array to have >=1 items")
}

func TestScalarReaders(t *testing.T) {
	parse := &Parse{}
	if got := parse.String(StringOf("a"), Path{}, ""); got != "a" {
		t.Fatalf("String = %q", got)
	}
	if _, present := parse.OptionalString(Value{}, Path{}, ""); present {
		t.Fatal("an absent optional string must read as absent")
	}
	if got, present := parse.OptionalString(StringOf(""), Path{}, ""); !present || got != "" {
		t.Fatal("an empty optional string is present")
	}
	if !parse.Bool(BoolOf(true), Path{}, "") {
		t.Fatal("Bool = false")
	}
	if got := parse.Enum(StringOf("b"), Path{}, []string{"a", "b"}, ""); got != "b" {
		t.Fatalf("Enum = %q", got)
	}
	parse.Literal(StringOf("v1"), Path{}, "v1", "")
	parse.Matches("abc", Path{}, Pattern{regexp.MustCompile(`^[a-z]+$`), "/^[a-z]+$/u"}, "")
	if items := parse.Array(ArrayOf(NumberOf(1)), Path{}, ""); len(items) != 1 {
		t.Fatalf("Array = %v", items)
	}
	if parse.Failed() {
		t.Fatalf("valid values failed: %+v", parse.Issue())
	}

	refused := []struct {
		read    func(parse *Parse)
		code    string
		message string
	}{
		{func(parse *Parse) { parse.String(NumberOf(1), Path{"v"}, "") }, "invalid_type", "Invalid input: expected string, received number"},
		{func(parse *Parse) { parse.String(Value{}, Path{"v"}, "") }, "invalid_type", "Invalid input: expected string, received undefined"},
		{func(parse *Parse) { parse.OptionalString(Value{Kind: Null}, Path{"v"}, "") }, "invalid_type", "Invalid input: expected string, received null"},
		{func(parse *Parse) { parse.Bool(StringOf("true"), Path{"v"}, "") }, "invalid_type", "Invalid input: expected boolean, received string"},
		{func(parse *Parse) { parse.Array(ObjectOf(), Path{"v"}, "") }, "invalid_type", "Invalid input: expected array, received object"},
		{func(parse *Parse) { parse.Literal(StringOf("v2"), Path{"v"}, "v1", "") }, "invalid_value", `Invalid input: expected "v1"`},
		{func(parse *Parse) { parse.Literal(Value{}, Path{"v"}, "v1", "") }, "invalid_value", `Invalid input: expected "v1"`},
		{func(parse *Parse) { parse.Enum(StringOf("c"), Path{"v"}, []string{"a", "b"}, "") }, "invalid_value", `Invalid option: expected one of "a"|"b"`},
		{func(parse *Parse) { parse.Enum(NumberOf(1), Path{"v"}, []string{"a", "b"}, "") }, "invalid_value", `Invalid option: expected one of "a"|"b"`},
		{
			func(parse *Parse) {
				parse.Matches("A", Path{"v"}, Pattern{regexp.MustCompile(`^[a-z]+$`), "/^[a-z]+$/u"}, "")
			},
			"invalid_format", "Invalid string: must match pattern /^[a-z]+$/u",
		},
		{func(parse *Parse) { parse.String(NumberOf(1), Path{"v"}, "must be text") }, "invalid_type", "must be text"},
		{func(parse *Parse) { parse.Custom(Path{"v"}, "is not allowed") }, "custom", "is not allowed"},
	}
	for _, vector := range refused {
		parse := &Parse{}
		vector.read(parse)
		expectIssue(t, parse, vector.code, Path{"v"}, vector.message)
	}
}

func TestStrictReportsUnknownKeysAfterDeclaredFields(t *testing.T) {
	value := mustDecode(t, `{"zeta":1,"name":2,"alpha":3,"7":4}`)

	parse := &Parse{}
	fields := parse.Object(value, Path{"outer", 0}, "")
	fields.Get("name")
	fields.Get("absent")
	fields.Strict()
	expectIssue(t, parse, "unrecognized_keys", Path{"outer", 0}, `Unrecognized keys: "7", "zeta", "alpha"`)

	parse = &Parse{}
	fields = parse.Object(mustDecode(t, `{"q\"\\":1}`), Path{}, "")
	fields.Strict()
	expectIssue(t, parse, "unrecognized_keys", Path{}, `Unrecognized key: "q"\"`)

	parse = &Parse{}
	fields = parse.Object(value, Path{}, "has an unknown field")
	fields.Strict()
	expectIssue(t, parse, "unrecognized_keys", Path{}, "has an unknown field")

	parse = &Parse{}
	fields = parse.Object(value, Path{}, "")
	parse.String(fields.Get("name"), fields.At("name"), "")
	fields.Strict()
	expectIssue(t, parse, "invalid_type", Path{"name"}, "Invalid input: expected string, received number")

	parse = &Parse{}
	fields = parse.Object(ArrayOf(), Path{"body"}, "")
	if fields.Get("name").Kind != Undefined || len(fields.Keys()) != 0 {
		t.Fatal("a value that is not an object has no fields")
	}
	fields.Strict()
	expectIssue(t, parse, "invalid_type", Path{"body"}, "Invalid input: expected object, received array")
}

func TestDiscriminator(t *testing.T) {
	options := []string{"template", "s3"}

	parse := &Parse{}
	if got := parse.Discriminator(mustDecode(t, `{"type":"s3"}`), Path{}, "type", options, ""); got != "s3" || parse.Failed() {
		t.Fatalf("Discriminator = %q, %+v", got, parse.Issue())
	}

	for _, document := range []string{`{"type":"ftp"}`, `{}`, `{"type":1}`} {
		parse := &Parse{}
		parse.Discriminator(mustDecode(t, document), Path{"resolver"}, "type", options, "")
		expectIssue(t, parse, "invalid_union", Path{"resolver", "type"}, "Invalid discriminator value. Expected 'template' | 's3'")
	}

	parse = &Parse{}
	parse.Discriminator(StringOf("s3"), Path{"resolver"}, "type", options, "")
	expectIssue(t, parse, "invalid_type", Path{"resolver"}, "Invalid input: expected object, received string")
}

func TestRecord(t *testing.T) {
	parse := &Parse{}
	keys := parse.Record(mustDecode(t, `{"b":1,"1":2,"a":3}`), Path{}, "")
	if !reflect.DeepEqual(keys, []string{"1", "b", "a"}) {
		t.Fatalf("Record = %q", keys)
	}

	parse.Record(ArrayOf(), Path{"keys"}, "")
	expectIssue(t, parse, "invalid_type", Path{"keys"}, "Invalid input: expected record, received array")
}

func TestOnlyTheFirstIssueStands(t *testing.T) {
	parse := &Parse{}
	parse.String(NumberOf(1), Path{"first"}, "")
	parse.Int(StringOf("x"), Path{"second"}, "")
	parse.Custom(Path{"third"}, "later")
	parse.MaxLength(strings.Repeat("a", 9), Path{"fourth"}, 1, "")

	expectIssue(t, parse, "invalid_type", Path{"first"}, "Invalid input: expected string, received number")

	if parse.String(StringOf("kept"), Path{}, "") != "" || parse.Int(NumberOf(4), Path{}, "") != 0 {
		t.Fatal("a reader must return a zero value once an issue stands")
	}
}

func TestPathAtDoesNotShareStorage(t *testing.T) {
	base := Path{"a"}
	left := base.At("b")
	right := base.At(1)

	if !reflect.DeepEqual(left, Path{"a", "b"}) || !reflect.DeepEqual(right, Path{"a", 1}) {
		t.Fatalf("paths = %v, %v", left, right)
	}
}
