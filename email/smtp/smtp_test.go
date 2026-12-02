package smtp

import (
	"bufio"
	"context"
	"encoding/base64"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"strings"
	"sync"
	"testing"

	"github.com/coolapso/c4stack/email"
)

// fakeServer is a minimal SMTP server on loopback that records one message per
// connection.
type fakeServer struct {
	addr     string
	starttls bool
	mu       sync.Mutex
	from     string
	to       []string
	data     string
}

func newFakeServer(t *testing.T, starttls bool) *fakeServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	s := &fakeServer{addr: ln.Addr().String(), starttls: starttls}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(conn)
		}
	}()
	return s
}

func (s *fakeServer) serve(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	reply := func(line string) { io.WriteString(conn, line+"\r\n") }
	reply("220 fake ESMTP")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.TrimSpace(line)
		upper := strings.ToUpper(cmd)
		switch {
		case strings.HasPrefix(upper, "EHLO"):
			if s.starttls {
				reply("250-fake")
				reply("250 STARTTLS")
			} else {
				reply("250 fake")
			}
		case strings.HasPrefix(upper, "MAIL FROM:"):
			s.mu.Lock()
			s.from = strings.Trim(cmd[len("MAIL FROM:"):], "<> ")
			s.mu.Unlock()
			reply("250 ok")
		case strings.HasPrefix(upper, "RCPT TO:"):
			s.mu.Lock()
			s.to = append(s.to, strings.Trim(cmd[len("RCPT TO:"):], "<> "))
			s.mu.Unlock()
			reply("250 ok")
		case upper == "DATA":
			reply("354 go on")
			var b strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				b.WriteString(l)
			}
			s.mu.Lock()
			s.data = b.String()
			s.mu.Unlock()
			reply("250 queued")
		case upper == "QUIT":
			reply("221 bye")
			return
		default:
			reply("502 not here")
		}
	}
}

func TestNew(t *testing.T) {
	for _, cfg := range []Config{
		{URL: "", From: "noreply@acme.example"},
		{URL: "http://localhost:1025", From: "noreply@acme.example"},
		{URL: "smtp://localhost:1025/path", From: "noreply@acme.example"},
		{URL: "smtp://localhost:1025", From: "Acme <noreply@acme.example>"},
		{URL: "smtp://localhost:1025", From: "noreply@acme.example", ReplyTo: "nope"},
		{URL: "smtp://localhost:1025", From: "noreply@acme.example", FromName: "Acme\r\nBcc: x@evil.example"},
	} {
		if _, err := New(cfg); err == nil {
			t.Errorf("New(%+v) succeeded", cfg)
		}
	}
	s, err := New(Config{URL: "smtp://user:pw@mail.acme.example", From: "noreply@acme.example"})
	if err != nil || s.addr != "mail.acme.example:587" || s.auth == nil || s.loopback {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestSend(t *testing.T) {
	srv := newFakeServer(t, false)
	s, err := New(Config{URL: "smtp://" + srv.addr, From: "noreply@acme.example", FromName: "Acme", ReplyTo: "support@acme.example"})
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.Send(context.Background(), email.Message{
		To:      "ann@example.com",
		Subject: "Your Acme sign-in code\r\nBcc: evil@example.com",
		Text:    "Hello,\n\nHere is your code: 4821 0937. Ça marche.\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.from != "noreply@acme.example" || len(srv.to) != 1 || srv.to[0] != "ann@example.com" {
		t.Fatalf("envelope: %q %v", srv.from, srv.to)
	}
	msg, err := mail.ReadMessage(strings.NewReader(srv.data))
	if err != nil {
		t.Fatal(err)
	}
	h := msg.Header
	if h.Get("Message-ID") != id || h.Get("Reply-To") != "support@acme.example" || h.Get("Bcc") != "" {
		t.Fatalf("headers: %v", h)
	}
	if subject, _ := new(mime.WordDecoder).DecodeHeader(h.Get("Subject")); subject != "Your Acme sign-in code Bcc: evil@example.com" {
		t.Fatalf("subject %q", subject)
	}
	if from, _ := mail.ParseAddress(h.Get("From")); from == nil || from.Address != "noreply@acme.example" || from.Name != "Acme" {
		t.Fatalf("from %q", h.Get("From"))
	}
	body, _ := io.ReadAll(quotedprintable.NewReader(msg.Body))
	if !strings.Contains(string(body), "4821 0937. Ça marche.") {
		t.Fatalf("body %q", body)
	}
}

func TestSendWithHTML(t *testing.T) {
	srv := newFakeServer(t, false)
	s, err := New(Config{URL: "smtp://" + srv.addr, From: "noreply@acme.example"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Send(context.Background(), email.Message{
		To:      "ann@example.com",
		Subject: "Your Acme sign-in code",
		Text:    "Here is your code: 4821 0937. Ça marche.\n",
		HTML:    "<!DOCTYPE html>\n<p class=\"code\">4821 0937</p>\n<p>Ça marche.</p>\n",
	}); err != nil {
		t.Fatal(err)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	msg, err := mail.ReadMessage(strings.NewReader(srv.data))
	if err != nil {
		t.Fatal(err)
	}
	mediaType, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/alternative" {
		t.Fatalf("content type %q: %v", msg.Header.Get("Content-Type"), err)
	}
	r := multipart.NewReader(msg.Body, params["boundary"])
	var parts []string
	for {
		p, err := r.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if p.Header.Get("Content-Transfer-Encoding") != "quoted-printable" {
			t.Fatalf("encoding %q", p.Header.Get("Content-Transfer-Encoding"))
		}
		body, _ := io.ReadAll(quotedprintable.NewReader(p))
		parts = append(parts, p.Header.Get("Content-Type")+"\n"+string(body))
	}
	want := []string{
		"text/plain; charset=utf-8\nHere is your code: 4821 0937. Ça marche.\r\n",
		"text/html; charset=utf-8\n<!DOCTYPE html>\r\n<p class=\"code\">4821 0937</p>\r\n<p>Ça marche.</p>\r\n",
	}
	if len(parts) != 2 || parts[0] != want[0] || parts[1] != want[1] {
		t.Fatalf("parts: %q", parts)
	}
}

func TestSendRefusesBadRecipients(t *testing.T) {
	srv := newFakeServer(t, false)
	s, _ := New(Config{URL: "smtp://" + srv.addr, From: "noreply@acme.example"})
	for _, to := range []string{"", "Ann <ann@example.com>", "ann@example.com\r\nBcc: x@example.com", "a@example.com, b@example.com"} {
		if _, err := s.Send(context.Background(), email.Message{To: to, Subject: "s", Text: "t"}); err == nil {
			t.Errorf("sent to %q", to)
		}
	}
}

func TestSendNeedsSTARTTLSOffLoopback(t *testing.T) {
	srv := newFakeServer(t, false)
	s, _ := New(Config{URL: "smtp://" + srv.addr, From: "noreply@acme.example"})
	s.loopback = false // as if the server were across a network
	_, err := s.Send(context.Background(), email.Message{To: "ann@example.com", Subject: "s", Text: "t"})
	if err == nil || !strings.Contains(err.Error(), "STARTTLS") {
		t.Fatalf("err %v", err)
	}
}

func TestSendNews(t *testing.T) {
	srv := newFakeServer(t, false)
	s, err := New(Config{URL: "smtp://" + srv.addr, From: "news@acme.example"})
	if err != nil {
		t.Fatal(err)
	}
	png := []byte("\x89PNG\r\n\x1a\n" + strings.Repeat("x", 100))
	if _, err := s.Send(context.Background(), email.Message{
		To:          "ann@example.com",
		Subject:     "What's new",
		Text:        "News.\n",
		HTML:        `<p>News.</p><img src="cid:chart@acme.example" alt="A chart">`,
		Unsubscribe: "https://acme.example/unsubscribe?t=abc",
		Inline:      []email.Inline{{ContentID: "chart@acme.example", Name: "chart.png", ContentType: "image/png", Data: png}},
	}); err != nil {
		t.Fatal(err)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	msg, err := mail.ReadMessage(strings.NewReader(srv.data))
	if err != nil {
		t.Fatal(err)
	}
	if msg.Header.Get("List-Unsubscribe") != "<https://acme.example/unsubscribe?t=abc>" ||
		msg.Header.Get("List-Unsubscribe-Post") != "List-Unsubscribe=One-Click" {
		t.Fatalf("headers: %v", msg.Header)
	}
	_, params, _ := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	alt := multipart.NewReader(msg.Body, params["boundary"])
	if _, err := alt.NextRawPart(); err != nil { // the text
		t.Fatal(err)
	}
	related, err := alt.NextRawPart()
	if err != nil {
		t.Fatal(err)
	}
	mediaType, rparams, err := mime.ParseMediaType(related.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/related" || rparams["type"] != "text/html" {
		t.Fatalf("second part %q: %v", related.Header.Get("Content-Type"), err)
	}
	inner := multipart.NewReader(related, rparams["boundary"])
	html, err := inner.NextRawPart()
	if err != nil || html.Header.Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("html part: %v", err)
	}
	img, err := inner.NextRawPart()
	if err != nil {
		t.Fatal(err)
	}
	if img.Header.Get("Content-ID") != "<chart@acme.example>" || img.Header.Get("Content-Type") != "image/png" ||
		img.Header.Get("Content-Disposition") != "inline; filename=chart.png" || img.Header.Get("Content-Transfer-Encoding") != "base64" {
		t.Fatalf("image headers: %v", img.Header)
	}
	raw, _ := io.ReadAll(img)
	for _, line := range strings.Split(strings.TrimRight(string(raw), "\r\n"), "\r\n") {
		if len(line) > 76 {
			t.Fatalf("a base64 line of %d characters", len(line))
		}
	}
	data, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(string(raw), "\r\n", ""))
	if err != nil || string(data) != string(png) {
		t.Fatalf("image data: %v", err)
	}
	if _, err := inner.NextRawPart(); err != io.EOF {
		t.Fatalf("more parts: %v", err)
	}
}

func TestSendRefusesBadExtras(t *testing.T) {
	srv := newFakeServer(t, false)
	s, _ := New(Config{URL: "smtp://" + srv.addr, From: "news@acme.example"})
	img := []email.Inline{{ContentID: "a@acme.example", Name: "a.png", ContentType: "image/png", Data: []byte("x")}}
	for _, m := range []email.Message{
		{Unsubscribe: "https://acme.example/u>\r\nBcc: x@example.com"},
		{Unsubscribe: "javascript:alert(1)"},
		{Inline: img}, // no HTML
		{HTML: "<p>x</p>", Inline: append(img, img...)},
	} {
		m.To, m.Subject, m.Text = "ann@example.com", "s", "t"
		if _, err := s.Send(context.Background(), m); err == nil {
			t.Errorf("sent %+v", m)
		}
	}
}
