// mcp_stage_pyjson.go — Python json.dumps-compatible encoding for the
// native twins of the Python Stage connector tools.
//
// The Python tools return json.dumps(...) strings with default options:
// keys in insertion order, ", " and ": " separators, ensure_ascii=True,
// floats in repr form (0.0, not 0). A seat (or a replay test) that compares
// the text sees a difference if the kernel uses encoding/json, which sorts
// map keys and writes compact output. pyObj keeps order; pyJSON writes the
// Python form.
package engine

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf16"
)

// pyKV is one key/value pair of an ordered JSON object.
type pyKV struct {
	K string
	V any
}

// pyObj is a JSON object whose keys keep the order they were given in.
type pyObj []pyKV

// pyJSON encodes v as Python's json.dumps(v) would with default options.
// Supported values: nil, bool, int, int64, float64, string, pyObj, []any,
// []pyObj, []string. Anything else panics: the callers are fixed shapes.
func pyJSON(v any) string {
	var b strings.Builder
	pyEncode(&b, v)
	return b.String()
}

func pyEncode(b *strings.Builder, v any) {
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if x {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case int:
		b.WriteString(strconv.Itoa(x))
	case int64:
		b.WriteString(strconv.FormatInt(x, 10))
	case float64:
		b.WriteString(pyFloat(x))
	case string:
		pyString(b, x)
	case pyObj:
		b.WriteByte('{')
		for i, kv := range x {
			if i > 0 {
				b.WriteString(", ")
			}
			pyString(b, kv.K)
			b.WriteString(": ")
			pyEncode(b, kv.V)
		}
		b.WriteByte('}')
	case []any:
		pyList(b, len(x), func(i int) any { return x[i] })
	case []pyObj:
		pyList(b, len(x), func(i int) any { return x[i] })
	case []string:
		pyList(b, len(x), func(i int) any { return x[i] })
	default:
		panic(fmt.Sprintf("pyJSON: unsupported type %T", v))
	}
}

func pyList(b *strings.Builder, n int, at func(int) any) {
	b.WriteByte('[')
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(", ")
		}
		pyEncode(b, at(i))
	}
	b.WriteByte(']')
}

// pyFloat is Python's float.__repr__ as json.dumps writes it: the shortest
// round-trip digits, positional for 1e-4 <= |f| < 1e16, exponent otherwise,
// and always a ".0" on an integral positional value. NaN and infinities are
// written as Python's allow_nan default does.
func pyFloat(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	}
	a := math.Abs(f)
	if f == 0 || (a >= 1e-4 && a < 1e16) {
		s := strconv.FormatFloat(f, 'f', -1, 64)
		if !strings.Contains(s, ".") {
			s += ".0"
		}
		return s
	}
	// Go writes 1e-05 and 1.5e+16, as Python does.
	return strconv.FormatFloat(f, 'e', -1, 64)
}

// pyString writes s as json.dumps does with ensure_ascii=True.
func pyString(b *strings.Builder, s string) {
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			switch {
			case r < 0x20 || (r >= 0x7f && r < 0x10000):
				// Python escapes everything outside ' '..'~', DEL included.
				fmt.Fprintf(b, `\u%04x`, r)
			case r >= 0x10000:
				r1, r2 := utf16.EncodeRune(r)
				fmt.Fprintf(b, `\u%04x\u%04x`, r1, r2)
			default:
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
}
