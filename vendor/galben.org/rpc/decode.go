package rpc

import (
	"encoding/json"
	"errors"
	"io"
)

// errObject reports a JSON input that is not exactly one object with distinct
// names.
var errObject = errors.New("invalid JSON object")

// DecodeObject reads one JSON object and requires the input to end after it. It
// calls field with each name, and field must decode the value from d. Unlike
// encoding/json, it rejects repeated names.
func DecodeObject(d *json.Decoder, field func(name string) error) error {
	if start, err := d.Token(); err != nil || start != json.Delim('{') {
		return errObject
	}
	if err := DecodeFields(d, field); err != nil {
		return err
	}
	if d.Decode(new(any)) != io.EOF {
		return errObject
	}
	return nil
}

// DecodeFields reads the rest of an object after its opening brace, including
// the closing one. The function field works as in DecodeObject.
func DecodeFields(d *json.Decoder, field func(name string) error) error {
	seen := make(map[string]bool)
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		if err != nil || !ok || seen[name] {
			return errObject
		}
		seen[name] = true
		if err := field(name); err != nil {
			return err
		}
	}
	if end, err := d.Token(); err != nil || end != json.Delim('}') {
		return errObject
	}
	return nil
}
