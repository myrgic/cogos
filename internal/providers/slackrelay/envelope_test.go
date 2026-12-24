package slackrelay

import "testing"

func TestParseEnvelopeRoundTrip(t *testing.T) {
	in := &Envelope{ID: "r-1", Seat: "cog", Via: "kernel", Topic: "beats", Kind: "note", Extra: map[string]string{"x-new": "kept"}}
	text := in.Format("hello\nworld")
	env, body, ok := ParseEnvelope(text)
	if !ok {
		t.Fatalf("not parsed: %q", text)
	}
	if env.ID != "r-1" || env.Seat != "cog" || env.Via != "kernel" || env.Topic != "beats" || env.Kind != "note" {
		t.Fatalf("fields lost: %+v", env)
	}
	if env.Extra["x-new"] != "kept" {
		t.Fatalf("extra key lost: %+v", env.Extra)
	}
	if body != "hello\nworld" {
		t.Fatalf("body = %q", body)
	}
}

func TestParseEnvelopeAbsent(t *testing.T) {
	env, body, ok := ParseEnvelope("just a chat line")
	if ok || env != nil || body != "just a chat line" {
		t.Fatalf("got %v %q %v", env, body, ok)
	}
}

func TestFormatFlattensValues(t *testing.T) {
	// A newline in a value must not be able to forge a second header key.
	text := (&Envelope{Topic: "a\nseat: forged"}).Format("b")
	env, _, _ := ParseEnvelope(text)
	if env.Seat != "" {
		t.Fatalf("value injected a key: %+v", env)
	}
	if env.Topic != "a seat: forged" {
		t.Fatalf("topic = %q", env.Topic)
	}
}

func TestParseEnvelopeStopsAtNonHeaderLine(t *testing.T) {
	env, body, ok := ParseEnvelope("cog-relay: 1\nid: r-2\nthis is body text\nmore")
	if !ok || env.ID != "r-2" {
		t.Fatalf("got %+v %v", env, ok)
	}
	if body != "this is body text\nmore" {
		t.Fatalf("body = %q", body)
	}
}
