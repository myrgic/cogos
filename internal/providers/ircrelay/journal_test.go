package ircrelay

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestLocalJournalAcrossFreshRelay(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "journal")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	sends := 0
	r, _ := fixture(func(context.Context, Entry) (string, error) { sends++; return "echo-123", nil })
	r.Journal = LocalJournal{Dir: dir}
	ctx := context.Background()
	e, err := r.Send(ctx, actor, r.Channel, req, "hi")
	if err != nil || e.State != Observed {
		t.Fatalf("first send: %+v %v", e, err)
	}
	r.Journal = LocalJournal{Dir: dir}
	e, err = r.Send(ctx, actor, r.Channel, req, "hi")
	if err != nil || e.IRCMessageID != "echo-123" || sends != 1 {
		t.Fatalf("replay: %+v %v sends=%d", e, err, sends)
	}
}

func TestPartialClaimNeverReopens(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "journal")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	j := LocalJournal{Dir: dir}
	entry := Entry{Channel: "#myrgic", Principal: actor.Principal, Seat: actor.Seat, RequestID: req, Text: "hi", State: Pending}
	if err := os.WriteFile(j.path(entry, "claim"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	r, _ := fixture(func(context.Context, Entry) (string, error) { t.Fatal("must never send"); return "", nil })
	r.Journal = j
	if _, err := r.Send(context.Background(), actor, r.Channel, req, "hi"); err == nil {
		t.Fatal("expected partial claim error")
	}
}
