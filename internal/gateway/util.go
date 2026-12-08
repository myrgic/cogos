package gateway

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"strings"
)

// normJSON re-encodes a JSON value with sorted keys and no insignificant whitespace,
// so equal content hashes equally whatever the client's formatting.
func normJSON(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return raw
	}
	b, err := json.Marshal(v)
	if err != nil {
		return raw
	}
	return b
}

// hashJSON is the sha256 of a value's canonical JSON.
func hashJSON(v any) (string, []byte) {
	b, _ := json.Marshal(v)
	b = normJSON(b)
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:]), b
}

func sha(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func newID(prefix string) string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return prefix + "_" + hex.EncodeToString(b)
}

// parseArgs turns tool-call argument text into a JSON value. Invalid JSON keeps its
// exact text in raw and becomes an empty object, so a bad call round-trips unchanged.
func parseArgs(text string) (json.RawMessage, string) {
	t := strings.TrimSpace(text)
	if t == "" {
		return json.RawMessage(`{}`), ""
	}
	if !json.Valid([]byte(t)) {
		return json.RawMessage(`{}`), text
	}
	return normJSON(json.RawMessage(t)), ""
}

// argsText is the argument string for formats that carry arguments as text.
func argsText(p Part) string {
	if p.Raw != "" {
		return p.Raw
	}
	if len(p.Input) == 0 {
		return "{}"
	}
	return string(p.Input)
}

// objectInput is the arguments as a JSON object, for formats that need one.
func objectInput(p Part) json.RawMessage {
	if len(p.Input) > 0 && p.Input[0] == '{' {
		return p.Input
	}
	return json.RawMessage(`{}`)
}

// joinText joins the text parts.
func joinText(parts []Part) string {
	var b strings.Builder
	for _, p := range parts {
		if p.Type == PartText {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

// SSE is one server-sent event.
type SSE struct {
	Event string
	Data  string
}

// readSSE reads server-sent events until EOF.
func readSSE(r io.Reader, fn func(SSE) error) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 64*1024*1024)
	ev := SSE{}
	var data []string
	flush := func() error {
		if len(data) == 0 {
			ev = SSE{}
			return nil
		}
		ev.Data = strings.Join(data, "\n")
		err := fn(ev)
		ev, data = SSE{}, nil
		return err
	}
	for sc.Scan() {
		line := strings.TrimSuffix(sc.Text(), "\r")
		switch {
		case line == "":
			if err := flush(); err != nil {
				return err
			}
		case strings.HasPrefix(line, "event:"):
			ev.Event = strings.TrimSpace(line[6:])
		case strings.HasPrefix(line, "data:"):
			data = append(data, strings.TrimPrefix(line[5:], " "))
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return flush()
}

// sseFrame encodes one SSE frame. A string payload is sent as is.
func sseFrame(event string, v any) []byte {
	var buf bytes.Buffer
	if event != "" {
		buf.WriteString("event: ")
		buf.WriteString(event)
		buf.WriteByte('\n')
	}
	buf.WriteString("data: ")
	if s, ok := v.(string); ok {
		buf.WriteString(s)
	} else {
		b, _ := json.Marshal(v)
		buf.Write(b)
	}
	buf.WriteString("\n\n")
	return buf.Bytes()
}

// obj is a JSON object built by adapters.
type obj = map[string]any

func raw(v any) json.RawMessage { b, _ := json.Marshal(v); return b }

func str(m map[string]any, k string) string {
	if s, ok := m[k].(string); ok {
		return s
	}
	return ""
}

func num(m map[string]any, k string) int {
	switch v := m[k].(type) {
	case float64:
		return int(v)
	case json.Number:
		i, _ := v.Int64()
		return int(i)
	}
	return 0
}

func mapOf(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func listOf(v any) []any {
	l, _ := v.([]any)
	return l
}

// decode parses JSON into a generic value.
func decode(b []byte) (map[string]any, error) {
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	return m, nil
}
