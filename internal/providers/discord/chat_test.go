package discord

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	chatGuild   = "100000000000000001"
	chatChan    = "200000000000000001"
	chatElse    = "200000000000000002" // another server's
	chatMsg     = "300000000000000001"
	chatToken   = "bot-token-value"
	chatChanRow = `{"id":"` + chatChan + `","guild_id":"` + chatGuild + `","name":"isles-releases","type":0}`
)

type chatFixture struct {
	*Chat
	t     *testing.T
	posts []*http.Request
	forms []map[string]any
	files map[string]string
	query string
	// post answers a message; nil is a plain success.
	post http.HandlerFunc
	src  *httptest.Server
	runs string
}

func newChatFixture(t *testing.T) *chatFixture {
	t.Helper()
	f := &chatFixture{t: t, files: map[string]string{}, runs: filepath.Join(t.TempDir(), "runs")}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /guilds/"+chatGuild+"/channels", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `[
			{"id":"11","name":"games","type":4,"position":2},
			{"id":"10","name":"start","type":4,"position":1},
			{"id":"13","name":"isles-dev","type":0,"position":0,"parent_id":"11","topic":"builds"},
			{"id":"12","name":"rules","type":0,"position":5,"parent_id":"10"},
			{"id":"14","name":"loose","type":2,"position":9}]`)
	})
	mux.HandleFunc("GET /guilds/"+chatGuild+"/threads/active", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"threads":[{"id":"15","name":"a thread","type":11,"parent_id":"13"}]}`)
	})
	mux.HandleFunc("GET /channels/"+chatChan, func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, chatChanRow) })
	mux.HandleFunc("GET /channels/"+chatElse, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"id":"`+chatElse+`","guild_id":"100000000000000009","name":"x","type":0}`)
	})
	mux.HandleFunc("GET /channels/{id}/messages", func(w http.ResponseWriter, r *http.Request) {
		f.query = r.URL.RawQuery
		fmt.Fprint(w, `[{"id":"2","content":"second","timestamp":"T2","edited_timestamp":null,"author":{"id":"8","username":"cog","bot":true},
				"message_reference":{"message_id":"1"},"attachments":[{"filename":"a.png","url":"https://x/a.png","size":3}]},
			{"id":"1","content":"first","timestamp":"T1","edited_timestamp":null,"author":{"id":"7","username":"chaz_","global_name":"Chaz"}}]`)
	})
	mux.HandleFunc("POST /channels/{id}/messages", func(w http.ResponseWriter, r *http.Request) {
		f.posts = append(f.posts, r)
		body := []byte(nil)
		if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Error(err)
			}
			body = []byte(r.FormValue("payload_json"))
			for field, hs := range r.MultipartForm.File {
				part, _ := hs[0].Open()
				b, _ := io.ReadAll(part)
				f.files[field+" "+hs[0].Filename] = string(b)
			}
		} else {
			body, _ = io.ReadAll(r.Body)
		}
		var form map[string]any
		if err := json.Unmarshal(body, &form); err != nil {
			t.Error(err)
		}
		f.forms = append(f.forms, form)
		if f.post != nil {
			f.post(w, r)
			return
		}
		fmt.Fprint(w, `{"id":"`+chatMsg+`"}`)
	})
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bot "+chatToken {
			t.Errorf("Authorization = %q", got)
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(api.Close)
	f.src = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/news/film.mp4":
			fmt.Fprint(w, "film")
		case "/news/big.mp4":
			_, _ = w.Write(make([]byte, ChatMaxFile+1))
		case "/news/moved.mp4":
			http.Redirect(w, r, "/secret", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.src.Close)
	chat, err := NewChat(ChatConfig{Guild: chatGuild, FileSources: []string{f.src.URL + "/news/"},
		TokenCommand: []string{"sh", "-c", `echo x >> "$1"; echo ` + chatToken, "sh", f.runs}})
	if err != nil {
		t.Fatal(err)
	}
	chat.base = api.URL
	chat.web.Transport = f.src.Client().Transport
	f.Chat = chat
	return f
}

func (f *chatFixture) refused(err error, want string) {
	f.t.Helper()
	var ce *ChatError
	if !errors.As(err, &ce) || !strings.Contains(err.Error(), want) {
		f.t.Errorf("err = %v, want a refusal with %q", err, want)
	}
	if err != nil && strings.Contains(err.Error(), chatToken) {
		f.t.Error("the error holds the token")
	}
}

func TestNewChat_Config(t *testing.T) {
	ok := ChatConfig{Guild: chatGuild, TokenCommand: []string{"true"}, FileSources: []string{"https://example.com/a/"}}
	if _, err := NewChat(ok); err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(*ChatConfig){
		"guild":       func(c *ChatConfig) { c.Guild = "myrgic" },
		"command":     func(c *ChatConfig) { c.TokenCommand = nil },
		"http":        func(c *ChatConfig) { c.FileSources = []string{"http://example.com/a/"} },
		"no slash":    func(c *ChatConfig) { c.FileSources = []string{"https://example.com"} },
		"credentials": func(c *ChatConfig) { c.FileSources = []string{"https://u:p@example.com/"} },
	} {
		c := ok
		edit(&c)
		if _, err := NewChat(c); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestChat_Channels(t *testing.T) {
	f := newChatFixture(t)
	got, err := f.Channels(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, c := range got {
		lines = append(lines, c.Name+"/"+c.Kind+"/"+c.In)
	}
	want := "loose/voice/ rules/text/start isles-dev/text/games a thread/thread/isles-dev"
	if s := strings.Join(lines, " "); s != want {
		t.Errorf("channels = %s\nwant       %s", s, want)
	}
}

func TestChat_Read(t *testing.T) {
	f := newChatFixture(t)
	got, err := f.Read(t.Context(), chatChan, chatMsg, "", 2)
	if err != nil {
		t.Fatal(err)
	}
	if f.query != "before="+chatMsg+"&limit=2" {
		t.Errorf("query = %s", f.query)
	}
	if len(got) != 2 || got[0].Text != "first" || got[0].Author != "Chaz" || got[1].Author != "cog" || !got[1].Bot ||
		got[1].ReplyTo != "1" || len(got[1].Files) != 1 {
		t.Errorf("messages = %+v", got)
	}
	_, err = f.Read(t.Context(), chatElse, "", "", 2)
	f.refused(err, "no such channel")
	_, err = f.Read(t.Context(), "../users/@me", "", "", 2)
	f.refused(err, "channel's id")
	_, err = f.Read(t.Context(), chatChan, chatMsg, chatMsg, 2)
	f.refused(err, "not both")
	_, err = f.Read(t.Context(), chatChan, "1&x=2", "", 2)
	f.refused(err, "message's id")
	_, err = f.Read(t.Context(), chatChan, "", "", 101)
	f.refused(err, "limit")
	if b, _ := os.ReadFile(f.runs); string(b) != "x\n" {
		t.Errorf("the token command ran %d times, want once", strings.Count(string(b), "x"))
	}
}

func TestChat_Send(t *testing.T) {
	f := newChatFixture(t)
	id, err := f.Send(t.Context(), chatChan, "hello @everyone", f.src.URL+"/news/film.mp4", "n-1")
	if err != nil || id != chatMsg {
		t.Fatalf("Send = %q, %v", id, err)
	}
	form, _ := json.Marshal(f.forms[0])
	want := `{"allowed_mentions":{"parse":[]},"attachments":[{"filename":"film.mp4","id":0}],"content":"hello @everyone","enforce_nonce":true,"nonce":"n-1"}`
	if string(form) != want {
		t.Errorf("payload = %s\nwant      %s", form, want)
	}
	if f.files["files[0] film.mp4"] != "film" {
		t.Errorf("files = %v", f.files)
	}
	if _, err := f.Send(t.Context(), chatChan, strings.Repeat("é", ChatMaxText), "", "n-2"); err != nil {
		t.Errorf("a full message: %v", err)
	}
	if ct := f.posts[1].Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("without a file, Content-Type = %q", ct)
	}
}

func TestChat_SendRefusals(t *testing.T) {
	f := newChatFixture(t)
	for _, tc := range []struct{ channel, text, file, want string }{
		{chatChan, " ", "", "nothing to send"},
		{chatChan, strings.Repeat("a", ChatMaxText+1), "", "2001 characters"},
		{chatChan, strings.Repeat("🐧", ChatMaxText/2+1), "", "2002 characters"},
		{chatElse, "hi", "", "no such channel"},
		{chatChan, "hi", "https://example.com/film.mp4", "places files may be sent from"},
		{chatChan, "hi", f.src.URL + "/news/../secret", "places files may be sent from"},
		{chatChan, "hi", f.src.URL + "/news/%2e%2e/secret", "places files may be sent from"},
		{chatChan, "hi", f.src.URL + "/news/film.mp4?x=1", "places files may be sent from"},
		{chatChan, "hi", f.src.URL + "/news/moved.mp4", "status 302"},
		{chatChan, "hi", f.src.URL + "/news/none.mp4", "status 404"},
		{chatChan, "hi", f.src.URL + "/news/big.mp4", "over 10 MB"},
	} {
		_, err := f.Send(t.Context(), tc.channel, tc.text, tc.file, "n")
		f.refused(err, tc.want)
	}
	if len(f.posts) != 0 {
		t.Errorf("%d messages left", len(f.posts))
	}
}

func TestChat_SendAnswers(t *testing.T) {
	for _, tc := range []struct {
		code    int
		body    string
		want    string
		unknown bool
	}{
		{403, `{}`, "does not let the bot", false},
		{400, `{"message":"Cannot send an empty message","code":50006}`, "Cannot send an empty message (code 50006)", false},
		{429, `{}`, "slow down", false},
		{502, `bad gateway`, "", true},
		{200, `cut o`, "", true},
		{200, `{}`, "", true},
	} {
		f := newChatFixture(t)
		f.post = func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.code)
			fmt.Fprint(w, tc.body)
		}
		_, err := f.Send(t.Context(), chatChan, "hi", "", "n")
		if errors.Is(err, ErrChatUnknown) != tc.unknown || err == nil {
			t.Errorf("%d %s: err = %v, want unknown %v", tc.code, tc.body, err, tc.unknown)
		}
		if !tc.unknown {
			f.refused(err, tc.want)
		}
	}
	// A failure before the message leaves is never called unknown.
	f := newChatFixture(t)
	f.base = "http://127.0.0.1:1"
	_, err := f.Send(t.Context(), chatChan, "hi", "", "n")
	f.refused(err, "nothing was sent")
}

func TestChat_RefusedTokenIsReadAgain(t *testing.T) {
	f := newChatFixture(t)
	f.post = func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }
	_, err := f.Send(t.Context(), chatChan, "hi", "", "n")
	f.refused(err, "token")
	f.post = nil
	if _, err := f.Send(t.Context(), chatChan, "hi", "", "n"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(f.runs); string(b) != "x\nx\n" {
		t.Errorf("the token command ran %d times, want 2", strings.Count(string(b), "x"))
	}
}
