package ircrelay

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

type store struct {
	mu                  sync.Mutex
	items               map[[4]string]Entry
	claimErr, updateErr error
}

func key(e Entry) [4]string { return [4]string{e.Channel, e.Principal, e.Seat, e.RequestID} }
func (s *store) Claim(_ context.Context, e Entry) (Entry, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.claimErr != nil {
		return Entry{}, false, s.claimErr
	}
	k := key(e)
	if prior, ok := s.items[k]; ok {
		return prior, false, nil
	}
	s.items[k] = e
	return e, true, nil
}
func (s *store) Observe(_ context.Context, e Entry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.updateErr != nil {
		return s.updateErr
	}
	s.items[key(e)] = e
	return nil
}

type wire func(context.Context, Entry) (string, error)

func (f wire) SendAndObserve(c context.Context, e Entry) (string, error) { return f(c, e) }

var actor = Identity{Principal: "chaz", Seat: "cogdot"}

const req = "example-request-01"

func fixture(f wire) (Relay, *store) {
	s := &store{items: map[[4]string]Entry{}}
	return Relay{Channel: "#myrgic", MaySend: func(_ context.Context, a Identity, _ string) bool { return a == actor }, Journal: s, Transport: f}, s
}
func TestUnauthorizedAndInvalidNeverSend(t *testing.T) {
	r, _ := fixture(func(context.Context, Entry) (string, error) { t.Fatal("must not send"); return "", nil })
	for _, c := range []struct {
		a           Identity
		ch, id, msg string
		want        error
	}{
		{Identity{"someone", "cogdot"}, "#myrgic", req, "hi", ErrDenied},
		{actor, "#other", req, "hi", ErrDenied},
		{actor, "#myrgic", req, "hi\r\nJOIN #other", ErrInvalid},
		{actor, "#myrgic", req, "\x01ACTION hi\x01", ErrInvalid},
		{actor, "#myrgic", "short", "hi", ErrInvalid},
	} {
		if _, err := r.Send(context.Background(), c.a, c.ch, c.id, c.msg); !errors.Is(err, c.want) {
			t.Fatalf("got %v want %v", err, c.want)
		}
	}
}
func TestOneSendUnderConcurrentReplay(t *testing.T) {
	var sends atomic.Int32
	r, s := fixture(func(_ context.Context, e Entry) (string, error) {
		sends.Add(1)
		return "irc-42", nil
	})
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := r.Send(context.Background(), actor, r.Channel, req, "hello"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	e, err := r.Send(context.Background(), actor, r.Channel, req, "hello")
	if sends.Load() != 1 || err != nil || e.State != Observed || e.IRCMessageID != "irc-42" || len(s.items) != 1 {
		t.Fatalf("sends=%d entry=%+v err=%v", sends.Load(), e, err)
	}
	if _, err = r.Send(context.Background(), actor, r.Channel, req, "different"); !errors.Is(err, ErrConflict) {
		t.Fatalf("want conflict, got %v", err)
	}
}
func TestLostEchoAndLostReceiptDoNotRetry(t *testing.T) {
	for _, failUpdate := range []bool{false, true} {
		var sends int
		r, s := fixture(func(context.Context, Entry) (string, error) {
			sends++
			if failUpdate {
				return "irc-42", nil
			}
			return "", errors.New("echo lost")
		})
		if failUpdate {
			s.updateErr = errors.New("receipt unavailable")
		}
		e, _ := r.Send(context.Background(), actor, r.Channel, req, "hello")
		if e.State != Uncertain || e.IRCMessageID != "" {
			t.Fatalf("unexpected receipt %+v", e)
		}
		// A fresh relay instance reads the same journal. Simulated storage;
		// this test is not an on-disk restart or an actual IRC exchange.
		fresh := r
		e, _ = fresh.Send(context.Background(), actor, r.Channel, req, "hello")
		if sends != 1 || e.State == Observed {
			t.Fatalf("replayed or claimed verified: %d %+v", sends, e)
		}
	}
}
func TestNoWireSendWhenClaimFails(t *testing.T) {
	r, s := fixture(func(context.Context, Entry) (string, error) { t.Fatal("must not send"); return "", nil })
	s.claimErr = errors.New("journal unavailable")
	if _, err := r.Send(context.Background(), actor, r.Channel, req, "hello"); !errors.Is(err, s.claimErr) {
		t.Fatalf("got %v", err)
	}
}

// IRC names are case-insensitive, so one request ID to #lab, #LAB and #Lab
// (or to a nick in any case) is one attempt: it is sent once, and the
// replays answer the first attempt's receipt.
func TestOneSendAcrossTargetCase(t *testing.T) {
	for _, targets := range [][]string{{"#lab", "#LAB", "#Lab"}, {"Rook", "rook", "ROOK"}} {
		dir := filepath.Join(t.TempDir(), "journal")
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		j := LocalJournal{Dir: dir}
		var sends atomic.Int32
		var sentTo []string
		for _, target := range targets {
			r := Relay{Channel: target, Journal: j,
				MaySend: func(_ context.Context, a Identity, _ string) bool { return a == actor },
				Transport: wire(func(_ context.Context, e Entry) (string, error) {
					sends.Add(1)
					sentTo = append(sentTo, e.Channel)
					return "irc-42", nil
				})}
			got, err := r.Send(context.Background(), actor, target, req, "hello")
			if err != nil || got.State != Observed || got.IRCMessageID != "irc-42" {
				t.Fatalf("%s: %+v %v", target, got, err)
			}
		}
		if n := sends.Load(); n != 1 {
			t.Fatalf("%v: %d sends (to %v), want 1", targets, n, sentTo)
		}
	}
}

// An attempt journaled before targets were folded (under the target as given)
// is still found by a retry to that same target: its receipt comes back and
// nothing is sent again.
func TestRetryFindsAttemptJournaledBeforeFolding(t *testing.T) {
	for _, target := range []string{"#LAB", "Rook"} {
		dir := filepath.Join(t.TempDir(), "journal")
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		j := LocalJournal{Dir: dir}
		claim := Entry{Channel: target, Principal: actor.Principal, Seat: actor.Seat, RequestID: req, Text: "hello", State: Pending}
		receipt := claim
		receipt.State, receipt.IRCMessageID = Observed, "irc-old"
		if err := j.create(j.legacyPath(claim, "claim"), claim); err != nil {
			t.Fatal(err)
		}
		if err := j.create(j.legacyPath(claim, "receipt"), receipt); err != nil {
			t.Fatal(err)
		}
		var sends atomic.Int32
		r := Relay{Channel: target, Journal: j,
			MaySend: func(_ context.Context, a Identity, _ string) bool { return a == actor },
			Transport: wire(func(_ context.Context, e Entry) (string, error) {
				sends.Add(1)
				return "irc-new", nil
			})}
		got, err := r.Send(context.Background(), actor, target, req, "hello")
		if err != nil || got.State != Observed || got.IRCMessageID != "irc-old" {
			t.Fatalf("%s: %+v %v, want the old receipt", target, got, err)
		}
		if n := sends.Load(); n != 0 {
			t.Fatalf("%s: %d sends, want 0", target, n)
		}
	}
}
