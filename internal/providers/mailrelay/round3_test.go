package mailrelay

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestSendRouteRefusesWithoutCallerResolver(t *testing.T) {
	p, sink, fs := newTestProvider(t, testConfig)
	rec := httptest.NewRecorder()
	p.SendHandler()(rec, httptest.NewRequest(http.MethodPost, "/v1/relay/mail/send", strings.NewReader(`{"to":["dot"],"subject":"s","body":"b"}`)))
	if rec.Code != http.StatusServiceUnavailable || len(fs.sent) != 0 || len(sink.types()) != 0 {
		t.Fatalf("status %d sent %d ledger %v", rec.Code, len(fs.sent), sink.types())
	}
}

func TestInProcessSendIsAttributed(t *testing.T) {
	p, sink, _ := newTestProvider(t, testConfig)
	if _, err := p.Send(context.Background(), SendRequest{To: []string{"dot"}, Subject: "s", Body: "b"}); err != nil {
		t.Fatal(err)
	}
	c, _ := sink.ledger[0].data["caller"].(map[string]string)
	if c["kind"] != "in-process" {
		t.Fatalf("caller %v", sink.ledger[0].data["caller"])
	}
}

func TestScrubCoversOtherEncodings(t *testing.T) {
	const user, pw = "cog@example.com", "fake/app+pw?x"
	plain := []byte("\x00" + user + "\x00" + pw)
	for _, leak := range []string{
		base64.URLEncoding.EncodeToString(plain),
		base64.RawURLEncoding.EncodeToString([]byte(pw)),
		hex.EncodeToString(plain),
		strings.ToUpper(hex.EncodeToString([]byte(pw))),
		url.QueryEscape(pw),
	} {
		got := scrubSecret(errors.New("535 rejected "+leak), user, pw).Error()
		if strings.Contains(got, leak) {
			t.Fatalf("leaked %q in %q", leak, got)
		}
	}
}

func TestMailRateReleaseGivesBackOwnSlot(t *testing.T) {
	r := rateWindow{window: time.Hour}
	now := time.Unix(100, 0)
	a, _ := r.allow(now, 2)
	b, _ := r.allow(now.Add(time.Second), 2)
	r.release(a)
	if len(r.slots) != 1 || r.slots[0].id != b {
		t.Fatalf("slots %+v", r.slots)
	}
}

func TestMailVaultCancelledCallerSetsNoBackoff(t *testing.T) {
	p, _, _ := newTestProvider(t, testConfig+"password_item: cog-gmail-app-password\n")
	p.sec.password = ""
	p.vault = func(ctx context.Context, _ string) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return "fake-from-vault", nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p.fillFromVault(ctx, p.config)
	if p.sec.get() != "fake-from-vault" || !p.sec.nextTry.IsZero() {
		t.Fatalf("password %q nextTry %v", p.sec.get(), p.sec.nextTry)
	}
}

func TestSendRouteRefusesWithoutVerifiedGrant(t *testing.T) {
	p, sink, fs := newTestProvider(t, testConfig)
	p.SetCallerResolver(func(*http.Request) map[string]string { return nil })
	rec := httptest.NewRecorder()
	p.SendHandler()(rec, httptest.NewRequest(http.MethodPost, "/v1/relay/mail/send", strings.NewReader(`{"to":["dot"],"subject":"s","body":"b"}`)))
	if rec.Code != http.StatusForbidden || len(fs.sent) != 0 || len(sink.types()) != 0 {
		t.Fatalf("status %d sent %d ledger %v", rec.Code, len(fs.sent), sink.types())
	}
}

// A record that could not be written is a server fault, not a bad request.
func TestSendRouteRecordFailureIs503(t *testing.T) {
	p, sink, fs := newTestProvider(t, testConfig)
	sink.fail = true
	p.SetCallerResolver(func(*http.Request) map[string]string { return map[string]string{"grant_id": "g1"} })
	rec := httptest.NewRecorder()
	p.SendHandler()(rec, httptest.NewRequest(http.MethodPost, "/v1/relay/mail/send", strings.NewReader(`{"to":["dot"],"subject":"s","body":"b"}`)))
	if rec.Code != http.StatusServiceUnavailable || len(fs.sent) != 0 {
		t.Fatalf("status %d sent %d body %s", rec.Code, len(fs.sent), rec.Body.String())
	}
	if got := rec.Body.String(); !strings.Contains(got, ErrNotRecorded.Error()) || strings.Contains(got, "ledger down") {
		t.Fatalf("body carries more than the fixed message: %s", got)
	}
}
