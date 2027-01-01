// Package email defines the email sender interface.
package email

import (
	"context"
	"errors"
	"mime"
	"net"
	"net/url"
	"strings"
	"time"
)

// Message is an email to one recipient: plain text, and the same in HTML if it has any.
type Message struct {
	To      string
	Subject string
	// Text is the message in plain text. It is required: it is what mail apps that
	// show no HTML, and people who prefer text, read.
	Text string
	// HTML is the same message as a whole HTML document, for the mail apps that show
	// it. Zero sends the text alone.
	HTML string
	// Unsubscribe is an address that unsubscribes the recipient, for mail they can
	// subscribe to, such as news. It goes out as List-Unsubscribe with
	// List-Unsubscribe-Post (RFC 8058), so mail apps offer their own unsubscribe
	// button: a POST of "List-Unsubscribe=One-Click" to it must unsubscribe without
	// asking anything more, and a visit must show a page. https, or http on a loopback
	// host for development (CheckUnsubscribe). Adapters that can't send the headers
	// refuse the message. Zero sends neither.
	Unsubscribe string
	// Inline are images the HTML shows by their content IDs, carried in the message,
	// so mail apps show them without fetching anything. They need HTML. Adapters that
	// can't carry them refuse the message rather than send it without them.
	Inline []Inline
	// Key makes a retry safe with providers that drop a repeat: a message sent again
	// with the same key, within the provider's window, goes out once. Zero sends
	// without one. Adapters whose provider has no such thing ignore it.
	Key string
}

// Inline is an image carried in a message, shown where its HTML has
// <img src="cid:ContentID">.
type Inline struct {
	// ContentID names the image in the HTML: letters, digits and . _ - @, without
	// angle brackets, such as logo@acme.example.
	ContentID string
	// Name is its file name, such as logo.png.
	Name string
	// ContentType is its media type, such as image/png.
	ContentType string
	Data        []byte
}

// maxUnsubscribe keeps List-Unsubscribe on one line within SMTP's 998 characters.
const maxUnsubscribe = 900

// CheckUnsubscribe reports whether raw can be a message's Unsubscribe: an absolute
// https address, or http on a loopback host, with nothing a header could break on.
// Adapters call it before they send.
func CheckUnsubscribe(raw string) error {
	if len(raw) > maxUnsubscribe || strings.ContainsAny(raw, " \t\r\n<>,\"") {
		return errors.New("email: the unsubscribe address is too long or has spaces, commas, quotes or angle brackets")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" {
		return errors.New("email: the unsubscribe address must be an absolute URL without a user or fragment")
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if host := u.Hostname(); strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback() {
			return nil
		}
	}
	return errors.New("email: the unsubscribe address must be https, or http on a loopback host")
}

// CheckInline reports whether images can be carried in a message with html: each with
// a content ID made of letters, digits and . _ - @, unique in the message, a file name
// on one line, an image media type and some data. Adapters call it before they send.
func CheckInline(images []Inline, html string) error {
	if len(images) == 0 {
		return nil
	}
	if html == "" {
		return errors.New("email: inline images need HTML")
	}
	seen := make(map[string]bool, len(images))
	for _, img := range images {
		if !contentID(img.ContentID) || seen[img.ContentID] {
			return errors.New("email: each inline image needs a unique content ID of letters, digits and . _ - @")
		}
		seen[img.ContentID] = true
		if img.Name == "" || len(img.Name) > 255 || strings.ContainsAny(img.Name, "\r\n\"\\/") {
			return errors.New("email: an inline image's name must be a file name on one line")
		}
		media, _, err := mime.ParseMediaType(img.ContentType)
		if err != nil || !strings.HasPrefix(media, "image/") || strings.ContainsAny(img.ContentType, "\r\n") {
			return errors.New("email: an inline image's content type must be an image's, such as image/png")
		}
		if len(img.Data) == 0 {
			return errors.New("email: an inline image has no data")
		}
	}
	return nil
}

// contentID reports whether id is a content ID every adapter can carry.
func contentID(id string) bool {
	if id == "" || len(id) > 255 {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-', r == '@':
		default:
			return false
		}
	}
	return true
}

// Sender sends email, such as through Scaleway Transactional Email.
type Sender interface {
	// Send hands m to the provider and returns the provider's ID for it. A nil error
	// means the provider accepted the message, not that it arrived. Callers log the
	// error, so it says why the provider refused, but must not carry the recipient or the
	// message's text.
	Send(ctx context.Context, m Message) (id string, err error)
}

// Delivery is what became of a message the provider accepted.
type Delivery int

const (
	// Pending means the provider is still trying.
	Pending Delivery = iota
	// Delivered means the recipient's mail system took the message.
	Delivered
	// Failed means the recipient's mail system refused the message, or the provider
	// gave up or cancelled it.
	Failed
)

// Tracker reports what became of messages, for providers that can tell.
type Tracker interface {
	// Delivery returns the state of the message with the given ID and, once it was
	// delivered, when.
	Delivery(ctx context.Context, id string) (Delivery, time.Time, error)
}

// TrackingSender sends messages and reports their delivery. Anything that must know a
// message arrived, such as a warning before credit expires, needs one.
type TrackingSender interface {
	Sender
	Tracker
}
