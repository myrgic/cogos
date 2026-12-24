package slackrelay

import (
	"fmt"
	"sort"
	"strings"
)

// EnvelopeHeader is the first line of every relay envelope. The version is
// part of the header so a reader can refuse a shape it does not know.
const EnvelopeHeader = "cog-relay: 1"

// Envelope is the structured header carried at the top of a relay message.
// Every field is a claim made by whoever posted it: Seat in particular is
// only trustworthy when the post came from the kernel's own bot user, which
// the observation records separately as "verified".
type Envelope struct {
	ID      string `json:"id,omitempty"`
	Seat    string `json:"seat,omitempty"`
	Via     string `json:"via,omitempty"`
	Topic   string `json:"topic,omitempty"`
	Re      string `json:"re,omitempty"`
	Seen    string `json:"seen,omitempty"`
	Kind    string `json:"kind,omitempty"`
	For     string `json:"for,omitempty"`
	Expires string `json:"expires,omitempty"`
	Refs    string `json:"refs,omitempty"`
	// Extra keeps keys this version does not name, so a newer writer's
	// fields survive into the record instead of being dropped.
	Extra map[string]string `json:"extra,omitempty"`
}

// envelopeKeys is the write order for Format, and the set of named keys.
var envelopeKeys = []string{"id", "seat", "via", "topic", "re", "seen", "kind", "for", "expires", "refs"}

func (e *Envelope) field(key string) *string {
	switch key {
	case "id":
		return &e.ID
	case "seat":
		return &e.Seat
	case "via":
		return &e.Via
	case "topic":
		return &e.Topic
	case "re":
		return &e.Re
	case "seen":
		return &e.Seen
	case "kind":
		return &e.Kind
	case "for":
		return &e.For
	case "expires":
		return &e.Expires
	case "refs":
		return &e.Refs
	}
	return nil
}

// ParseEnvelope splits a message into its envelope and body. ok is false
// when the text does not start with EnvelopeHeader; the whole text is then
// the body. The header block ends at the first blank line or the first line
// that is not "key: value".
func ParseEnvelope(text string) (env *Envelope, body string, ok bool) {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != EnvelopeHeader {
		return nil, text, false
	}
	env = &Envelope{}
	i := 1
	for ; i < len(lines); i++ {
		line := lines[i]
		if strings.TrimSpace(line) == "" {
			i++
			break
		}
		key, val, found := strings.Cut(line, ":")
		key = strings.ToLower(strings.TrimSpace(key))
		if !found || key == "" || strings.ContainsAny(key, " \t") {
			break
		}
		val = strings.TrimSpace(val)
		if f := env.field(key); f != nil {
			*f = val
			continue
		}
		if env.Extra == nil {
			env.Extra = map[string]string{}
		}
		env.Extra[key] = val
	}
	return env, strings.Join(lines[i:], "\n"), true
}

// Format renders the envelope header, a blank line, then body. Empty fields
// are left out. Values are flattened to one line so a value can never start
// a new header key.
func (e *Envelope) Format(body string) string {
	var b strings.Builder
	b.WriteString(EnvelopeHeader)
	b.WriteByte('\n')
	write := func(k, v string) {
		v = strings.Join(strings.Fields(v), " ")
		if v == "" {
			return
		}
		fmt.Fprintf(&b, "%s: %s\n", k, v)
	}
	for _, k := range envelopeKeys {
		write(k, *e.field(k))
	}
	extra := make([]string, 0, len(e.Extra))
	for k := range e.Extra {
		extra = append(extra, k)
	}
	sort.Strings(extra)
	for _, k := range extra {
		if e.field(k) != nil || strings.ContainsAny(k, ": \t\n") {
			continue
		}
		write(k, e.Extra[k])
	}
	b.WriteByte('\n')
	b.WriteString(body)
	return b.String()
}
