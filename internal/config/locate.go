package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
)

// locate re-reads data along the shape of Config and returns the path and
// cause of the first value that does not decode: an unknown key, a value of
// the wrong JSON type, or a Duration that fails UnmarshalJSON.
//
// It runs only after the strict Decode in parse has failed, because
// encoding/json reports unknown keys without their parent path and errors from
// UnmarshalJSON without any field. Leaf values are still decoded by
// encoding/json, so the rules are the same; locate only adds the path. If it
// finds nothing, the caller falls back to the original error.
func locate(data []byte) (path string, err error) {
	return locateValue(data, reflect.TypeFor[Config](), "")
}

var unmarshalerType = reflect.TypeFor[json.Unmarshaler]()

func locateValue(raw []byte, t reflect.Type, path string) (string, error) {
	isComposite := t.Kind() == reflect.Struct || t.Kind() == reflect.Slice
	if !isComposite || reflect.PointerTo(t).Implements(unmarshalerType) {
		if err := json.Unmarshal(raw, reflect.New(t).Interface()); err != nil {
			return path, leafError(err)
		}
		return "", nil
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return path, err
	}
	if tok == nil { // null leaves the value as it was, as encoding/json does
		return "", nil
	}
	want, what := json.Delim('['), "an array"
	if t.Kind() == reflect.Struct {
		want, what = json.Delim('{'), "an object"
	}
	if tok != want {
		return path, fmt.Errorf("must be %s", what)
	}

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
			name, ft, ok := fieldByJSONName(t, key)
			if !ok {
				return joinPath(path, key), errors.New("unknown field")
			}
			elemType, elemPath = ft, joinPath(path, name)
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return elemPath, err
		}
		if p, err := locateValue(v, elemType, elemPath); err != nil {
			return p, err
		}
	}
	return "", nil
}

// fieldByJSONName finds the struct field for a JSON key. Like encoding/json,
// it prefers an exact match and otherwise matches case-insensitively.
func fieldByJSONName(t reflect.Type, key string) (name string, ft reflect.Type, ok bool) {
	for _, exact := range []bool{true, false} {
		for f := range t.Fields() {
			tag, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if tag == key || !exact && strings.EqualFold(tag, key) {
				return tag, f.Type, true
			}
		}
	}
	return "", nil, false
}

func joinPath(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

// leafError rewrites encoding/json's type errors, which name Go types, into
// JSON terms; other errors pass through unchanged.
func leafError(err error) error {
	var te *json.UnmarshalTypeError
	if !errors.As(err, &te) {
		return err
	}
	want := "a number"
	switch te.Type.Kind() {
	case reflect.String:
		want = "a string"
	case reflect.Bool:
		want = "true or false"
	}
	return fmt.Errorf("must be %s, got a JSON %s", want, te.Value)
}
