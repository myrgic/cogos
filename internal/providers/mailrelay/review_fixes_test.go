package mailrelay

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestPasswordReadAndUnsetAtConstruction(t *testing.T) {
	t.Setenv(PasswordEnv, " fake-app-password ")
	p := NewProvider()
	if _, ok := os.LookupEnv(PasswordEnv); ok {
		t.Fatal("password still in the environment after NewProvider")
	}
	if p.sec.password != "fake-app-password" {
		t.Fatal("password not kept by the provider")
	}
}

func TestRateSlotReleasedWhenRecordFails(t *testing.T) {
	p, sink, fs := newTestProvider(t, testConfig)
	sink.fail = true
	for i := 0; i < 3; i++ {
		if _, err := p.Send(context.Background(), SendRequest{To: []string{"dot"}, Subject: "s", Body: "b"}); errors.Is(err, ErrRateLimited) {
			t.Fatal("failed records used up the rate limit")
		}
	}
	if len(fs.sent) != 0 {
		t.Fatal("sent without a record")
	}
	sink.fail = false
	if _, err := p.Send(context.Background(), SendRequest{To: []string{"dot"}, Subject: "s", Body: "b"}); err != nil {
		t.Fatalf("send after failures: %v", err)
	}
}

func TestSMTPFailureStillCountsAgainstRate(t *testing.T) {
	p, _, fs := newTestProvider(t, testConfig)
	fs.err = errors.New("535 bad credentials")
	for i := 0; i < 2; i++ {
		_, _ = p.Send(context.Background(), SendRequest{To: []string{"dot"}, Subject: "s", Body: "b"})
	}
	if _, err := p.Send(context.Background(), SendRequest{To: []string{"dot"}, Subject: "s", Body: "b"}); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("an attempt that reached SMTP should count, got %v", err)
	}
}

func TestSMTPErrorIsScrubbed(t *testing.T) {
	p, sink, fs := newTestProvider(t, testConfig)
	payload := base64.StdEncoding.EncodeToString([]byte("\x00cog@example.com\x00app-password"))
	fs.err = errors.New("smtp auth: 535 rejected " + payload + " (app-password)")
	_, err := p.Send(context.Background(), SendRequest{To: []string{"dot"}, Subject: "s", Body: "b"})
	if err == nil || strings.Contains(err.Error(), "app-password") || strings.Contains(err.Error(), payload) {
		t.Fatalf("returned error not scrubbed: %v", err)
	}
	for _, r := range sink.ledger {
		if r.eventType == EventMessageFailed {
			msg := r.data["error"].(string)
			if strings.Contains(msg, "app-password") || strings.Contains(msg, payload) || !strings.Contains(msg, "<redacted>") {
				t.Fatalf("recorded error not scrubbed: %q", msg)
			}
			return
		}
	}
	t.Fatal("no failed record")
}

func TestSendRecordsVerifiedCaller(t *testing.T) {
	p, sink, _ := newTestProvider(t, testConfig)
	p.SetCallerResolver(func(*http.Request) map[string]string { return map[string]string{"grant_id": "g-7"} })
	rec := httptest.NewRecorder()
	p.SendHandler()(rec, httptest.NewRequest(http.MethodPost, "/v1/relay/mail/send", strings.NewReader(`{"to":["dot"],"subject":"s","body":"b"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	caller, _ := sink.ledger[0].data["caller"].(map[string]string)
	if caller["grant_id"] != "g-7" {
		t.Fatalf("sending record lacks caller: %+v", sink.ledger[0].data)
	}
	rec = httptest.NewRecorder()
	p.SendHandler()(rec, httptest.NewRequest(http.MethodPost, "/v1/relay/mail/send", strings.NewReader(`{"to":["dot"],"subject":"s","body":"b","caller":{"grant_id":"forged"}}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("forged caller field status %d", rec.Code)
	}
}
