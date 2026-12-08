package protocol

import (
	"bytes"
	"encoding/json"
)

// MarshalJS encodes a value as JavaScript's JSON.stringify would write it:
// `<`, `>`, `&`, U+2028, and U+2029 stay as they are, where encoding/json
// escapes them. Every response body and every sealed claim set is written with
// it, because the TypeScript services and their clients compare those bytes.
func MarshalJS(value any) ([]byte, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}

	return unescapeLineSeparators(bytes.TrimSuffix(out.Bytes(), []byte("\n"))), nil
}

// unescapeLineSeparators undoes the ` ` and ` ` escapes encoding/json
// always writes. A backslash only appears inside a JSON string, and an escaped
// backslash is skipped as a pair, so `\\u2028` is left alone.
func unescapeLineSeparators(encoded []byte) []byte {
	if !bytes.Contains(encoded, []byte(`\u202`)) {
		return encoded
	}

	out := make([]byte, 0, len(encoded))
	for index := 0; index < len(encoded); index++ {
		if encoded[index] != '\\' || index+1 >= len(encoded) {
			out = append(out, encoded[index])

			continue
		}

		if index+5 < len(encoded) && encoded[index+1] == 'u' {
			switch string(encoded[index+2 : index+6]) {
			case "2028":
				out = append(out, " "...)
				index += 5

				continue
			case "2029":
				out = append(out, " "...)
				index += 5

				continue
			}
		}

		out = append(out, encoded[index], encoded[index+1])
		index++
	}

	return out
}
