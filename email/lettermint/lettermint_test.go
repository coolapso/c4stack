package lettermint

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/coolapso/c4stack/email"
)

func TestNew(t *testing.T) {
	for _, cfg := range []Config{
		{From: "news@acme.example"},
		{Token: "lm_x", From: "not an address"},
		{Token: "lm_x", From: "Acme <news@acme.example>"},
		{Token: "lm_x", From: "news@acme.example", ReplyTo: "nope"},
		{Token: "lm_x", From: "news@acme.example", FromName: "Acme\r\nBcc: x@y.example"},
	} {
		if _, err := New(cfg); err == nil {
			t.Errorf("New(%+v) succeeded", cfg)
		}
	}
}

func TestSend(t *testing.T) {
	var got map[string]any
	var path, token, key string
	status, refusal := http.StatusAccepted, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, token, key = r.URL.Path, r.Header.Get("x-lettermint-token"), r.Header.Get("Idempotency-Key")
		got = nil
		json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(status)
		if status != http.StatusAccepted {
			io.WriteString(w, refusal)
			return
		}
		io.WriteString(w, `{"message_id":"f47ac10b","status":"pending"}`)
	}))
	defer srv.Close()
	l, err := New(Config{Token: "lm_secret", Route: "news", From: "news@acme.example", FromName: "Acme", ReplyTo: "help@acme.example", APIURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	m := email.Message{To: "ada@example.com", Subject: "Hello", Text: "Body"}
	id, err := l.Send(context.Background(), m)
	if err != nil || id != "f47ac10b" {
		t.Fatalf("send: %q %v", id, err)
	}
	if path != "/v1/send" || token != "lm_secret" || key != "" {
		t.Errorf("path %q token %q key %q", path, token, key)
	}
	if got["from"] != `"Acme" <news@acme.example>` || got["subject"] != "Hello" || got["text"] != "Body" ||
		got["to"].([]any)[0] != "ada@example.com" || got["reply_to"].([]any)[0] != "help@acme.example" ||
		got["route"] != "news" {
		t.Errorf("request %v", got)
	}
	if s := got["settings"].(map[string]any); s["track_opens"] != false || s["track_clicks"] != false {
		t.Errorf("tracking not off: %v", s)
	}
	for _, field := range []string{"html", "headers", "attachments"} {
		if _, ok := got[field]; ok {
			t.Errorf("%s without it in the message: %v", field, got)
		}
	}

	news := m
	news.HTML = `<p>Body</p><img src="cid:logo@acme.example" alt="">`
	news.Unsubscribe = "https://acme.example/unsubscribe?t=abc"
	news.Inline = []email.Inline{{ContentID: "logo@acme.example", Name: "logo.png", ContentType: "image/png", Data: []byte("png")}}
	news.Key = "email-7-account-9"
	if _, err := l.Send(context.Background(), news); err != nil {
		t.Fatal(err)
	}
	headers := got["headers"].(map[string]any)
	if headers["List-Unsubscribe"] != "<https://acme.example/unsubscribe?t=abc>" || headers["List-Unsubscribe-Post"] != "List-Unsubscribe=One-Click" {
		t.Errorf("headers %v", headers)
	}
	att := got["attachments"].([]any)[0].(map[string]any)
	if att["content_id"] != "logo@acme.example" || att["filename"] != "logo.png" || att["content_type"] != "image/png" ||
		att["content"] != base64.StdEncoding.EncodeToString([]byte("png")) {
		t.Errorf("attachment %v", att)
	}
	if got["html"] != news.HTML || key != "email-7-account-9" {
		t.Errorf("html %v key %q", got["html"], key)
	}

	status = http.StatusUnprocessableEntity
	for body, want := range map[string]string{
		`{"error":{"code":"VALIDATION_ERROR","message":"Recipient 'ada@example.com' is not a verified team member."}}`:  "lettermint: send: answered 422: VALIDATION_ERROR: Recipient '(address)' is not a verified team member.",
		`{"message":"The given data was invalid.","errors":{"to":["Not ada@example.com."],"route":["No such route."]}}`: "lettermint: send: answered 422: The given data was invalid.: route: No such route.: to: Not (address)",
		`<html>ada@example.com</html>`: "lettermint: send: answered 422",
	} {
		refusal = body
		if _, err := l.Send(context.Background(), m); err == nil || err.Error() != want {
			t.Errorf("refused with %s: %v, want %s", body, err, want)
		}
	}
	status = http.StatusAccepted
	for _, bad := range []email.Message{
		{To: "Ada <ada@example.com>", Subject: "s", Text: "t"},
		{To: "ada@example.com", Subject: "s"},
		{To: "ada@example.com", Subject: "s", Text: "t", Unsubscribe: "http://acme.example/u"},
		{To: "ada@example.com", Subject: "s", Text: "t", Inline: news.Inline},
		{To: "ada@example.com", Subject: "s", Text: "t", Key: "a\nb"},
	} {
		if _, err := l.Send(context.Background(), bad); err == nil {
			t.Errorf("sent %+v", bad)
		}
	}
}
