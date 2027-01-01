// Package refusal says why an email provider refused a request, in words safe to log.
package refusal

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// maxReason bounds a reason, so a provider can't fill the log.
const maxReason = 500

var address = regexp.MustCompile(`[^\s"'<>()\[\],;:]+@[^\s"'<>()\[\],;:]+`)

// Error is a provider's answer with status and its reason: the fields of its error that
// explain it, never its whole body, which could quote the request. Email addresses in
// them, such as the recipient's, are masked, and empty ones are left out.
func Error(status int, fields ...string) error {
	var parts []string
	for _, f := range fields {
		f = strings.Join(strings.FieldsFunc(f, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
		if f != "" {
			parts = append(parts, address.ReplaceAllString(f, "(address)"))
		}
	}
	reason := []rune(strings.Join(parts, ": "))
	if len(reason) == 0 {
		return fmt.Errorf("answered %d", status)
	}
	if len(reason) > maxReason {
		reason = append(reason[:maxReason], '…')
	}
	return fmt.Errorf("answered %d: %s", status, string(reason))
}
