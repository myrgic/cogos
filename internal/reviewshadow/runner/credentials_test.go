package runner

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

// Fake values only. Nothing here reads a real credential.
const (
	fakeOAuth = "fake-oauth-value-for-test"
	fakeGrant = "fake-grant-value-for-test"
	grantVar  = "COG_REVIEW_SHADOW_GRANT"
)

// toolsOff is the argv a command given the login token must carry.
const toolsOff = `"-p", "--tools", "", "--strict-mcp-config", "--setting-sources", "", "--restricted"`

const cliOnly = `{"reviewers": {"blind_a": {"kind": "cli", "class": "sonnet", "model": "m-a", "command": ["claude", ` + toolsOff + `]%s}}}`

func TestGrantEnvNames(t *testing.T) {
	for _, ok := range []string{grantVar, "cog_review_grant", "KERNEL_GRANT"} {
		if err := checkGrantEnv(ok); err != nil {
			t.Errorf("%s refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"ANTHROPIC_API_KEY", "OPENROUTER_API_KEY", "HF_TOKEN", "AWS_SESSION_GRANT", "PATH", "LANG", "GH_GRANT",
		"GITHUB_GRANT", "COG_GRANT_TOKEN", "GRANT_SECRET", "XDG_GRANT", ClaudeOAuthEnv, "COG_REVIEW", "A=B", "x y", ""} {
		if err := checkGrantEnv(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// The buffer caps even when filled through io.Copy from a pipe, as os/exec
// fills it, and the guard sees a value the cap cuts or a write splits.
func TestLimitedBufferCapsAndWatchesTheWholeStream(t *testing.T) {
	g := secretGuard{vars: []string{"V"}, names: []string{"V"}, values: []string{fakeGrant}}
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	lb := &limitedBuffer{max: 16, g: g}
	done := make(chan error, 1)
	go func() { _, err := io.Copy(lb, pr); done <- err }()
	// The value starts inside the cap, ends past it, and is split across
	// two writes.
	half := len(fakeGrant) / 2
	for _, chunk := range []string{strings.Repeat("x", 10), fakeGrant[:half], fakeGrant[half:], strings.Repeat("z", 100)} {
		if _, err := pw.Write([]byte(chunk)); err != nil {
			t.Fatal(err)
		}
	}
	pw.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if lb.buf.Len() != 16 || !lb.over {
		t.Fatalf("kept %d bytes (over=%v), want the cap of 16", lb.buf.Len(), lb.over)
	}
	if strings.Contains(lb.String(), fakeGrant) {
		t.Fatal("the kept bytes hold the whole value; the test does not straddle the cap")
	}
	if lb.hit != "V" {
		t.Fatalf("the guard missed a value cut by the cap and split across writes (hit %q)", lb.hit)
	}
	// Without a guard nothing is flagged.
	plain := &limitedBuffer{max: 4}
	io.Copy(plain, io.MultiReader(strings.NewReader(fakeGrant)))
	if plain.hit != "" || plain.buf.Len() != 4 {
		t.Fatalf("unguarded buffer: hit %q, %d bytes", plain.hit, plain.buf.Len())
	}
}

func TestGrantTransportDialsLoopbackOnly(t *testing.T) {
	for addr, ok := range map[string]bool{"127.0.0.1:80": true, "[::1]:80": true, "127.0.0.2:80": true,
		"10.0.0.1:80": false, "192.0.2.1:80": false, "[2001:db8::1]:80": false, "0.0.0.0:80": false, "nonsense": false} {
		if err := loopbackOnly("tcp", addr, nil); (err == nil) != ok {
			t.Errorf("%s: %v", addr, err)
		}
	}
	// Through the transport itself: refused before any packet is sent.
	tr := grantTransport()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if c, err := tr.DialContext(ctx, "tcp", "192.0.2.1:9"); err == nil || !strings.Contains(err.Error(), "non-loopback") {
		if c != nil {
			c.Close()
		}
		t.Fatalf("dialled a non-loopback address: %v", err)
	}
	if tr.Proxy != nil {
		t.Fatal("the grant transport has a proxy")
	}
}

// env_allow refuses any name containing GRANT, whatever its case.
func TestEnvAllowRefusesGrantNames(t *testing.T) {
	for _, name := range []string{"MY_GRANT", "grant", "Kernel_Grant_V2", "XGRANTY", "GRANTS"} {
		if err := CheckEnvAllow([]string{name}); err == nil || !strings.Contains(err.Error(), "grant") {
			t.Errorf("%q: %v", name, err)
		}
		if _, err := ParseConfig([]byte(fmt.Sprintf(cliOnly, `, "env_allow": ["`+name+`"]`))); err == nil {
			t.Errorf("config: env_allow %q accepted", name)
		}
	}
	if err := CheckEnvAllow([]string{"GRAN_T", "EXTRA_OK"}); err != nil {
		t.Errorf("plain names refused: %v", err)
	}
	// A grant_env name still passes its own check.
	if err := checkGrantEnv("MY_GRANT"); err != nil {
		t.Errorf("grant_env MY_GRANT: %v", err)
	}
}

// A value is guarded also with its ASCII characters as JSON \u00XX
// escapes, outside or inside the percent-encoding.
func TestGuardCatchesJSONUnicodeEscapes(t *testing.T) {
	value := "FAKE-GRANT-a/b"
	t.Setenv(grantVar, value)
	g, _, err := newGuard(grantVar, nil)
	if err != nil {
		t.Fatal(err)
	}
	esc := func(s, format string) string {
		var b strings.Builder
		for i := 0; i < len(s); i++ {
			fmt.Fprintf(&b, format, s[i])
		}
		return b.String()
	}
	for name, shown := range map[string]string{
		"every byte":        `{"echo":"` + esc(value, `\u%04x`) + `"}`,
		"upper hex":         `{"echo":"` + esc(value, `\u%04X`) + `"}`,
		"one byte":          `{"echo":"FAKE\u002dGRANT-a/b"}`,
		"escape of percent": `{"echo":"` + esc(url.QueryEscape(value), `\u%04x`) + `"}`,
		"percent of escape": "g=" + url.QueryEscape(esc(value, `\u%04x`)),
	} {
		if g.hit([]byte(shown)) != grantVar {
			t.Errorf("%s: missed %s", name, shown)
		}
	}
	// Not a hit: an escape of a non-ASCII character, a short or bad escape.
	if n := g.hit([]byte(`\u00e9 \u00 \u00zz \u0` + "FAKE-GRANT-a")); n != "" {
		t.Errorf("false hit on %q", n)
	}
	// Streamed: an escaped value split across writes, past the cap.
	lb := &limitedBuffer{max: 4, g: g}
	enc := esc(value, `\u%04x`)
	half := len(enc) / 2
	for _, chunk := range []string{"xx", enc[:half], enc[half:], "zz"} {
		lb.Write([]byte(chunk))
	}
	if lb.hit != grantVar {
		t.Error("the stream guard missed an escaped value split across writes")
	}
}
