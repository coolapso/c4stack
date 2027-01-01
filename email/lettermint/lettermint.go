// Package lettermint sends email through Lettermint's API (lettermint.co), a European
// provider with routes of two kinds: transactional, and broadcast for mail people
// subscribe to, such as news. Its broadcast routes are what news needs where a
// transactional service, such as Scaleway's, forbids it.
//
// It asks Lettermint never to track opens or clicks, whatever the route's settings say:
// tracking would add a hidden image to each message and send each link through
// Lettermint.
package lettermint

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/mail"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/coolapso/c4stack/email"
	"github.com/coolapso/c4stack/internal/refusal"
)

// Config configures the adapter.
type Config struct {
	// Token is the Lettermint project's API token.
	Token string
	// Route is the slug of the route messages go through, such as "broadcast", a
	// project's broadcast route unless it was named otherwise, for news. It isn't the
	// route's ID, which Lettermint refuses. Zero means the project's default route.
	Route string
	// From is the sender's address on the project's verified domain, and FromName its
	// name.
	From     string
	FromName string
	// ReplyTo is where replies go. Zero means From.
	ReplyTo string
	// APIURL overrides Lettermint's API base URL.
	APIURL string
}

// Lettermint implements email.Sender. It reports no delivery.
type Lettermint struct {
	cfg      Config
	from     string
	endpoint string
	client   *http.Client
}

var _ email.Sender = (*Lettermint)(nil)

// New validates cfg and returns the adapter. It does not contact Lettermint.
func New(cfg Config) (*Lettermint, error) {
	if cfg.Token == "" {
		return nil, errors.New("lettermint: the token is required")
	}
	if !plainAddress(cfg.From) {
		return nil, errors.New("lettermint: From must be a plain email address")
	}
	if cfg.ReplyTo != "" && !plainAddress(cfg.ReplyTo) {
		return nil, errors.New("lettermint: ReplyTo must be a plain email address")
	}
	if strings.ContainsAny(cfg.FromName+cfg.Route, "\r\n") {
		return nil, errors.New("lettermint: FromName and Route must be one line")
	}
	api := cfg.APIURL
	if api == "" {
		api = "https://api.lettermint.co"
	}
	return &Lettermint{
		cfg:      cfg,
		from:     (&mail.Address{Name: cfg.FromName, Address: cfg.From}).String(),
		endpoint: strings.TrimSuffix(api, "/") + "/v1/send",
		client: &http.Client{
			Timeout: 30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

func plainAddress(a string) bool {
	parsed, err := mail.ParseAddress(a)
	return err == nil && parsed.Name == "" && parsed.Address == a && !strings.ContainsAny(a, "\r\n<>")
}

type attachment struct {
	Filename    string `json:"filename"`
	Content     string `json:"content"`
	ContentType string `json:"content_type"`
	ContentID   string `json:"content_id"`
}

type settings struct {
	TrackOpens  bool `json:"track_opens"`
	TrackClicks bool `json:"track_clicks"`
}

type request struct {
	From        string            `json:"from"`
	To          []string          `json:"to"`
	ReplyTo     []string          `json:"reply_to,omitempty"`
	Subject     string            `json:"subject"`
	Text        string            `json:"text"`
	HTML        string            `json:"html,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	Attachments []attachment      `json:"attachments,omitempty"`
	Route       string            `json:"route,omitempty"`
	Settings    settings          `json:"settings"`
}

// Send hands m to Lettermint and returns its message ID there. m.Key goes as the
// request's Idempotency-Key, which Lettermint honours for 24 hours. Errors carry the
// HTTP status and the reason Lettermint gives, with any address in it masked.
func (l *Lettermint) Send(ctx context.Context, m email.Message) (string, error) {
	if !plainAddress(m.To) {
		return "", errors.New("lettermint: invalid recipient address")
	}
	if m.Subject == "" || m.Text == "" {
		return "", errors.New("lettermint: a message needs a subject and text")
	}
	if len(m.Key) > 255 || strings.ContainsAny(m.Key, "\r\n") {
		return "", errors.New("lettermint: the key must be one line of at most 255 characters")
	}
	req := request{
		From:    l.from,
		To:      []string{m.To},
		Subject: strings.Join(strings.Fields(m.Subject), " "),
		Text:    m.Text,
		HTML:    m.HTML,
		Route:   l.cfg.Route,
		// Always sent, so the route's own settings can't turn tracking on.
		Settings: settings{TrackOpens: false, TrackClicks: false},
	}
	if l.cfg.ReplyTo != "" {
		req.ReplyTo = []string{l.cfg.ReplyTo}
	}
	if m.Unsubscribe != "" {
		if err := email.CheckUnsubscribe(m.Unsubscribe); err != nil {
			return "", fmt.Errorf("lettermint: %w", err)
		}
		req.Headers = map[string]string{
			"List-Unsubscribe":      "<" + m.Unsubscribe + ">",
			"List-Unsubscribe-Post": "List-Unsubscribe=One-Click",
		}
	}
	if err := email.CheckInline(m.Inline, m.HTML); err != nil {
		return "", fmt.Errorf("lettermint: %w", err)
	}
	for _, img := range m.Inline {
		req.Attachments = append(req.Attachments, attachment{
			Filename:    img.Name,
			Content:     base64.StdEncoding.EncodeToString(img.Data),
			ContentType: img.ContentType,
			ContentID:   img.ContentID,
		})
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return "", errors.New("lettermint: send: the message can't be encoded")
	}
	var result struct {
		MessageID string `json:"message_id"`
	}
	if err := l.call(ctx, payload, m.Key, &result); err != nil {
		return "", fmt.Errorf("lettermint: send: %w", err)
	}
	if result.MessageID == "" {
		return "", errors.New("lettermint: send: unreadable response")
	}
	return result.MessageID, nil
}

// call sends one request and decodes its JSON response into out.
func (l *Lettermint) call(ctx context.Context, payload []byte, key string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, l.endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("x-lettermint-token", l.cfg.Token)
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := l.client.Do(req)
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return refused(resp.StatusCode, data)
	}
	if json.Unmarshal(data, out) != nil {
		return errors.New("unreadable response")
	}
	return nil
}

// refused is Lettermint's refusal with its reason, in whichever of its shapes: an error
// with a code and a message, or a message with what's wrong with each field.
func refused(status int, data []byte) error {
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Message string              `json:"message"`
		Errors  map[string][]string `json:"errors"`
	}
	// Each shape leaves the others' fields out; what can't be read gives no reason.
	_ = json.Unmarshal(data, &body)
	if body.Message == body.Error.Message {
		body.Message = ""
	}
	fields := []string{body.Error.Code, body.Error.Message, body.Message}
	for _, name := range slices.Sorted(maps.Keys(body.Errors)) {
		fields = append(fields, name+": "+strings.Join(body.Errors[name], " "))
	}
	return refusal.Error(status, fields...)
}
