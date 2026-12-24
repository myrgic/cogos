package runner

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
)

// strictKeys walks the first JSON value in raw against the Go type t and
// refuses any object key that is not spelled exactly as one of the type's
// json tags, any duplicate key, and any object or array where t expects a
// scalar. encoding/json alone matches keys without regard to case and keeps
// the last of two duplicates, so {"verdict":"request_changes","Verdict":
// "approve"} would decode as an approval. PROTOTYPE; the same rule as
// reviewshadow's checkKeys for local records.
//
// Pointers are looked through; a struct is an object with exactly its
// tagged fields; a map with string keys is an object with any keys; a slice
// is an array; an interface (any) takes only a scalar.
func strictKeys(raw []byte, t reflect.Type) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return walkStrict(dec, t, "$")
}

func walkStrict(dec *json.Decoder, t reflect.Type, path string) error {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	switch tok {
	case json.Delim('{'):
		var fields map[string]reflect.Type
		var anyKey reflect.Type
		switch {
		case t != nil && t.Kind() == reflect.Struct:
			fields = tagFields(t)
		case t != nil && t.Kind() == reflect.Map && t.Key().Kind() == reflect.String:
			anyKey = t.Elem()
		default:
			return fmt.Errorf("%s: unexpected object", path)
		}
		seen := map[string]bool{}
		for dec.More() {
			kt, err := dec.Token()
			if err != nil {
				return err
			}
			k, _ := kt.(string)
			if seen[k] {
				return fmt.Errorf("%s: duplicate key %q", path, k)
			}
			seen[k] = true
			ft := anyKey
			if fields != nil {
				var ok bool
				if ft, ok = fields[k]; !ok {
					return fmt.Errorf("%s: key %q is not a field (keys are spelled exactly)", path, k)
				}
			}
			if err := walkStrict(dec, ft, path+"."+k); err != nil {
				return err
			}
		}
		_, err := dec.Token()
		return err
	case json.Delim('['):
		if t == nil || (t.Kind() != reflect.Slice && t.Kind() != reflect.Array) {
			return fmt.Errorf("%s: unexpected array", path)
		}
		for i := 0; dec.More(); i++ {
			if err := walkStrict(dec, t.Elem(), fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
		_, err := dec.Token()
		return err
	}
	return nil
}

// tagFields maps a struct's json tag names to their field types.
func tagFields(t reflect.Type) map[string]reflect.Type {
	out := map[string]reflect.Type{}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "" || name == "-" {
			continue
		}
		out[name] = f.Type
	}
	return out
}
