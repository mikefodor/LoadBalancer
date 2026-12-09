package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
)

// checkStrict reads data along the shape of Config and returns the first
// problem that encoding/json would let through or report without a path:
//
//   - a key that matches a field only case-insensitively ("LISTEN");
//   - the same key twice in one object (encoding/json keeps the last);
//   - null, which encoding/json ignores for most fields (§4: a key that is
//     present is taken as written, so null is not a way to ask for a default);
//   - an unknown key, or a value of the wrong type, named by its JSON path;
//   - a syntax error (with line and column), an empty file, or data after the
//     config object.
//
// It runs before the real Decode, which still uses DisallowUnknownFields.
// Leaf values are decoded here by encoding/json itself, so the two passes apply
// the same rules; this pass only adds strictness and the path.
func checkStrict(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		return syntaxError(data, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("unexpected data after the config object")
	}
	path, err := checkValue(raw, reflect.TypeFor[Config](), "")
	if err == nil {
		return nil
	}
	if path == "" {
		return fmt.Errorf("the config %w", err)
	}
	return &FieldError{Field: path, Err: err}
}

func syntaxError(data []byte, err error) error {
	var syntax *json.SyntaxError
	switch {
	case errors.Is(err, io.EOF):
		return errors.New("file is empty")
	case errors.Is(err, io.ErrUnexpectedEOF):
		return errors.New("unexpected end of file: the JSON is incomplete")
	case errors.As(err, &syntax):
		line, col := position(data, syntax.Offset)
		return fmt.Errorf("line %d, column %d: %w", line, col, err)
	}
	return err
}

// position converts a byte offset into a 1-based line and column.
func position(data []byte, offset int64) (line, col int) {
	if offset > int64(len(data)) {
		offset = int64(len(data))
	}
	before := data[:offset]
	line = bytes.Count(before, []byte("\n")) + 1
	col = int(offset) - (bytes.LastIndexByte(before, '\n') + 1)
	return line, col
}

var unmarshalerType = reflect.TypeFor[json.Unmarshaler]()

// checkValue checks one JSON value against Go type t and returns the path and
// cause of the first problem.
func checkValue(raw []byte, t reflect.Type, path string) (string, error) {
	if string(bytes.TrimSpace(raw)) == "null" {
		return path, errors.New("must not be null (leave the key out to use the default)")
	}

	isComposite := t.Kind() == reflect.Struct || t.Kind() == reflect.Slice
	if !isComposite || reflect.PointerTo(t).Implements(unmarshalerType) {
		if err := json.Unmarshal(raw, reflect.New(t).Interface()); err != nil {
			return path, leafError(err, t, raw)
		}
		return "", nil
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return path, err
	}
	want, what := json.Delim('['), "an array"
	if t.Kind() == reflect.Struct {
		want, what = json.Delim('{'), "an object"
	}
	if tok != want {
		return path, fmt.Errorf("must be %s, got %s", what, describe(raw))
	}

	seen := make(map[string]bool) // keys of this object
	for i := 0; dec.More(); i++ {
		var elemType reflect.Type
		var elemPath string
		if t.Kind() == reflect.Slice {
			elemType, elemPath = t.Elem(), fmt.Sprintf("%s[%d]", path, i)
		} else {
			keyTok, err := dec.Token()
			if err != nil {
				return path, err
			}
			key := keyTok.(string) // object keys are always strings
			elemPath = joinPath(path, key)
			ft, ok := fieldByTag(t, key)
			if !ok {
				if name, near := tagFoldMatch(t, key); near {
					return elemPath, fmt.Errorf("unknown field (keys are case-sensitive: did you mean %q?)", name)
				}
				return elemPath, errors.New("unknown field")
			}
			if seen[key] {
				return elemPath, errors.New("duplicate key: each key may appear only once")
			}
			seen[key] = true
			elemType = ft
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return elemPath, err
		}
		if p, err := checkValue(v, elemType, elemPath); err != nil {
			return p, err
		}
	}
	return "", nil
}

// fieldByTag finds the struct field whose json tag is exactly key.
func fieldByTag(t reflect.Type, key string) (reflect.Type, bool) {
	for f := range t.Fields() {
		if tagName(f) == key {
			return f.Type, true
		}
	}
	return nil, false
}

// tagFoldMatch finds a json tag equal to key apart from case: the match
// encoding/json would have accepted silently.
func tagFoldMatch(t reflect.Type, key string) (string, bool) {
	for f := range t.Fields() {
		if name := tagName(f); strings.EqualFold(name, key) {
			return name, true
		}
	}
	return "", false
}

func tagName(f reflect.StructField) string {
	name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
	return name
}

func joinPath(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

// leafError rewrites encoding/json's type errors, which name Go types, into
// JSON terms; other errors (such as Duration's) pass through unchanged.
func leafError(err error, t reflect.Type, raw []byte) error {
	var te *json.UnmarshalTypeError
	if !errors.As(err, &te) {
		return err
	}
	want := "a number"
	switch t.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		want = "a whole number"
	case reflect.String:
		want = "a string"
	case reflect.Bool:
		want = "true or false"
	}
	return fmt.Errorf("must be %s, got %s", want, describe(raw))
}

// describe names a raw JSON value for an error: its kind, or the value itself
// for numbers and booleans.
func describe(raw []byte) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return "nothing"
	}
	switch raw[0] {
	case '"':
		return "a string"
	case '{':
		return "an object"
	case '[':
		return "an array"
	}
	return string(raw)
}
