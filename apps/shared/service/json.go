package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"
)

// object reads one JSON object as serde reads a struct: exact (case-
// sensitive) keys, a repeated key is an error, nothing after the value, and
// the input must be UTF-8. Go's decoder alone matches keys without case and
// keeps the last of repeated keys, which would accept files Rust rejects.
func object(b []byte) (map[string]json.RawMessage, error) {
	if !utf8.Valid(b) {
		return nil, errors.New("invalid UTF-8")
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, errors.New("expected a JSON object")
	}
	out := map[string]json.RawMessage{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, _ := tok.(string)
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("duplicate field `%s`", key)
		}
		out[key] = v
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err == nil {
		return nil, errors.New("trailing characters")
	}
	return out, nil
}

// field decodes key of o into v. A required field must be present and not
// null (a serde non-Option field); an optional one may be either, and v is
// then left as it is.
func field(o map[string]json.RawMessage, key string, v any, required bool) error {
	raw, ok := o[key]
	if required && (!ok || isNull(raw)) {
		return fmt.Errorf("missing field `%s`", key)
	}
	if !ok {
		return nil
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("field `%s`: %w", key, err)
	}
	return nil
}

// isNull reports whether raw is the JSON null.
func isNull(raw json.RawMessage) bool { return string(bytes.TrimSpace(raw)) == "null" }
