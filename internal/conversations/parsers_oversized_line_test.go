// parsers_oversized_line_test.go — the Claude Code transcript parser and the
// quarantine key loader skip a line over maxScannerTokenSize instead of
// failing (ParseSession) or silently stopping (loadQuarantineKeys).
package conversations

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func ccUserLine(uuid, text string) string {
	msg, _ := json.Marshal(map[string]any{"role": "user", "content": text})
	b, _ := json.Marshal(map[string]any{
		"type": "user", "uuid": uuid, "sessionId": "s", "timestamp": "2026-05-01T10:00:00Z",
		"message": json.RawMessage(msg), "userType": "external",
	})
	return string(b)
}

func TestParseSession_OversizedLineSkipped(t *testing.T) {
	huge := ccUserLine("u-big", strings.Repeat("b", maxScannerTokenSize+1024))
	jsonl := ccUserLine("u1", "before") + "\n" + huge + "\n" + ccUserLine("u2", "after") + "\n"

	var meta SessionMeta
	var texts []string
	off, err := ParseSession(strings.NewReader(jsonl), "s", 8192, &meta, func(tr Turn) bool {
		texts = append(texts, tr.Text)
		return true
	})
	if err != nil {
		t.Fatalf("ParseSession: %v", err)
	}
	if strings.Join(texts, "|") != "before|after" {
		t.Fatalf("turns = %q, want before|after", texts)
	}
	if off != int64(len(jsonl)) {
		t.Fatalf("offset = %d, want %d (past the complete skipped line)", off, len(jsonl))
	}
}

func TestParseSession_TornOversizedTailHoldsWatermark(t *testing.T) {
	first := ccUserLine("u1", "before") + "\n"
	torn := `{"type":"user","message":"` + strings.Repeat("t", maxScannerTokenSize+1024) // no newline: still being written

	var meta SessionMeta
	off, err := ParseSession(strings.NewReader(first+torn), "s", 8192, &meta, func(Turn) bool { return true })
	if err != nil {
		t.Fatalf("ParseSession: %v", err)
	}
	if off != int64(len(first)) {
		t.Fatalf("offset = %d, want %d (must not pass an unterminated line)", off, len(first))
	}
}

func TestLoadQuarantineKeys_OversizedLineDoesNotHideLaterKeys(t *testing.T) {
	rec := func(id, pad string) string {
		b, _ := json.Marshal(quarantineRecord{
			Original: json.RawMessage(`{"refs":{"stable_id":"` + id + `"},"text":"` + pad + `"}`),
		})
		return string(b)
	}
	path := filepath.Join(t.TempDir(), "quarantine.jsonl")
	body := rec("a", "") + "\n" + rec("big", strings.Repeat("q", maxScannerTokenSize+1024)) + "\n" + rec("c", "") + "\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	keys := loadQuarantineKeys(path)
	for _, id := range []string{"a", "c"} {
		k := quarantineDedupKey(json.RawMessage(`{"refs":{"stable_id":"` + id + `"}}`))
		if _, ok := keys[k]; !ok {
			t.Fatalf("key for %q missing; keys = %v", id, keys)
		}
	}
	if len(keys) != 2 {
		t.Fatalf("keys = %d, want 2", len(keys))
	}
}
