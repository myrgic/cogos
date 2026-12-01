// ingest_oversized_line_test.go — a record longer than maxScannerTokenSize is
// skipped, not fatal: before, one such line failed the whole file with
// "bufio.Scanner: token too long", so the source never ingested and the
// provider stayed Degraded (the hermes-cog failures of 2026-11).
package conversations

import (
	"strings"
	"testing"
)

func TestIngestLineReader_SkipsOversizedKeepsNeighbours(t *testing.T) {
	big := strings.Repeat("x", 50)
	in := "a\r\n" + big + "\n\nb\n" + big + "\nc" // last line has no newline
	lr := newIngestLineReader(strings.NewReader(in), 10)
	var got []string
	for lr.Scan() {
		got = append(got, string(lr.Bytes()))
	}
	if err := lr.Err(); err != nil {
		t.Fatalf("Err = %v", err)
	}
	want := []string{"a", "", "b", "c"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("lines = %q, want %q", got, want)
	}
	if lr.Skipped() != 2 {
		t.Fatalf("skipped = %d, want 2", lr.Skipped())
	}
}

func TestIngestLineReader_LineAtLimitIsKept(t *testing.T) {
	exact := strings.Repeat("y", 10)
	lr := newIngestLineReader(strings.NewReader(exact+"\n"+exact), 10)
	n := 0
	for lr.Scan() {
		if string(lr.Bytes()) != exact {
			t.Fatalf("line = %q", lr.Bytes())
		}
		n++
	}
	if n != 2 || lr.Skipped() != 0 {
		t.Fatalf("lines=%d skipped=%d, want 2 and 0", n, lr.Skipped())
	}
}

func TestConsumeFile_OversizedRecordDoesNotFailFile(t *testing.T) {
	huge := strings.Repeat("z", maxScannerTokenSize+1024)
	lines := []string{
		makeIngestRecord("hermes-x", "s1", "user", "before", "2026-10-01T10:00:00Z", nil),
		makeIngestRecord("hermes-x", "s1", "assistant", huge, "2026-10-01T10:00:01Z", nil),
		makeIngestRecord("hermes-x", "s1", "user", "after", "2026-10-01T10:00:02Z", nil),
	}
	acc := newIngestAccumulator(0)
	if err := acc.ConsumeFile(strings.NewReader(strings.Join(lines, "\n") + "\n")); err != nil {
		t.Fatalf("ConsumeFile: %v", err)
	}
	if acc.Oversized != 1 {
		t.Fatalf("Oversized = %d, want 1", acc.Oversized)
	}
	sessions := acc.Sessions()
	if len(sessions) != 1 || len(sessions[0].Turns) != 2 {
		t.Fatalf("sessions = %d, turns = %v, want 1 session with 2 turns", len(sessions), sessions)
	}
	if sessions[0].Turns[0].Text != "before" || sessions[0].Turns[1].Text != "after" {
		t.Fatalf("turn texts = %q, %q", sessions[0].Turns[0].Text, sessions[0].Turns[1].Text)
	}
}

func TestReconcile_SourceWithOversizedRecordIngests(t *testing.T) {
	root := t.TempDir()
	ingest := root + "/.cog/observatory/ingest"
	huge := strings.Repeat("z", maxScannerTokenSize+1024)
	writeIngestDir(t, ingest, "hermes-x", "20261001", []string{
		makeIngestRecord("hermes-x", "s1", "user", "before", "2026-10-01T10:00:00Z", nil),
		makeIngestRecord("hermes-x", "s1", "assistant", huge, "2026-10-01T10:00:01Z", nil),
		makeIngestRecord("hermes-x", "s1", "user", "after", "2026-10-01T10:00:02Z", nil),
	})
	writeObservatoryConfigFull(t, root, nil, []string{ingest})

	p := NewProvider()
	reconcileOnce(t, p, root) // fails the test on any failed apply action

	if got := p.index.SessionTurns("hermes-x/s1"); len(got) != 2 {
		t.Fatalf("indexed turns = %d, want 2", len(got))
	}
}
