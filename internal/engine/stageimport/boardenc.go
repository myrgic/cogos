package stageimport

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// D3: board items travel in board_sync.py's encoding, byte for byte, so the
// kernel board the Stage already reads (and serve_stage_board_json.go
// decodes) sees an imported item exactly as a mirrored one:
//
//	encode_value(name, v): None -> "" (dropped); a JSON_FIELDS name or any
//	non-string -> json.dumps(v, sort_keys=True, separators=(",", ":"));
//	otherwise the string as is. "author" travels as "stage_author"; the
//	Stage id goes as "stage_id".

// boardJSONFields is board_sync.py's JSON_FIELDS (and the kernel's
// stageBoardJSONFields, which adds the kernel's own "stamp": no Python item has
// one). Change all three together.
var boardJSONFields = map[string]bool{
	"ts": true, "created": true, "turn": true, "set_turn": true, "dispatched": true,
	"options": true, "by": true, "set_by": true, "sparse": true, "pending": true,
	"hold": true, "origin": true, "notes": true, "args": true,
	"unread": true, "collected": true, "acked_at": true, "parked": true,
	"truncated": true, "action_done": true, "answer": true, "answered_to": true,
	"relay": true, "action": true, "reported": true,
}

const (
	stageIDField     = "stage_id"
	stageAuthorField = "stage_author"
)

// EncodeBoardItem is board_sync.encode_item. Values must come from a decoder
// run with UseNumber, so every number keeps the literal Python wrote.
func EncodeBoardItem(item map[string]any) (map[string]any, error) {
	out := make(map[string]any, len(item)+1)
	for k, v := range item {
		if k == "id" {
			continue
		}
		e, err := encodeValue(k, v)
		if err != nil {
			return nil, fmt.Errorf("field %s: %w", k, err)
		}
		if e == "" {
			continue
		}
		name := k
		if k == "author" {
			name = stageAuthorField
		}
		out[name] = e
	}
	return out, nil
}

func encodeValue(name string, v any) (string, error) {
	if v == nil {
		return "", nil
	}
	if s, ok := v.(string); ok && !boardJSONFields[name] {
		return s, nil
	}
	var b strings.Builder
	if err := pyDump(&b, v, ",", ":"); err != nil {
		return "", err
	}
	return b.String(), nil
}

// pyDump writes v as Python's json.dumps(v, sort_keys=True, ensure_ascii=True)
// with the given item and key separators.
func pyDump(b *strings.Builder, v any, itemSep, keySep string) error {
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if x {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case json.Number:
		// The literal Python wrote is the literal Python would write again:
		// json.dumps(json.loads(s)) reproduces ints and float reprs exactly.
		b.WriteString(x.String())
	case string:
		pyString(b, x)
	case []any:
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteString(itemSep)
			}
			if err := pyDump(b, e, itemSep, keySep); err != nil {
				return err
			}
		}
		b.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		// Python sorts str keys by code point; UTF-8 byte order is the same.
		sort.Strings(keys)
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteString(itemSep)
			}
			pyString(b, k)
			b.WriteString(keySep)
			if err := pyDump(b, x[k], itemSep, keySep); err != nil {
				return err
			}
		}
		b.WriteByte('}')
	default:
		return fmt.Errorf("unsupported value %T", v)
	}
	return nil
}

// pyString is json.encoder.py_encode_basestring_ascii: everything outside
// ' '..'~' is escaped, with the short forms for \" \\ \n \r \t \b \f and
// \uXXXX (lowercase hex, UTF-16 pairs above the BMP) for the rest.
func pyString(b *strings.Builder, s string) {
	const hexd = "0123456789abcdef"
	u := func(r rune) {
		b.WriteString(`\u`)
		b.WriteByte(hexd[r>>12&0xf])
		b.WriteByte(hexd[r>>8&0xf])
		b.WriteByte(hexd[r>>4&0xf])
		b.WriteByte(hexd[r&0xf])
	}
	b.WriteByte('"')
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		i += n
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\b':
			b.WriteString(`\b`)
		case r == '\f':
			b.WriteString(`\f`)
		case r >= ' ' && r <= '~':
			b.WriteRune(r)
		case r > 0xFFFF:
			r1, r2 := utf16.EncodeRune(r)
			u(r1)
			u(r2)
		default:
			u(r)
		}
	}
	b.WriteByte('"')
}

// PyDumps is json.dumps(v, sort_keys=True) with Python's default separators;
// the rehearsal uses it to compare a whole-corpus digest with one computed by
// board_sync.py itself.
func PyDumps(v any) (string, error) {
	var b strings.Builder
	err := pyDump(&b, v, ", ", ": ")
	return b.String(), err
}
