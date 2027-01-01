package refusal

import (
	"strings"
	"testing"
)

func TestError(t *testing.T) {
	for want, fields := range map[string][]string{
		"answered 422": {"", " \n"},
		"answered 422: VALIDATION_ERROR: Recipient '(address)' is not verified.": {"VALIDATION_ERROR", "", "Recipient 'ada+x@example.com' is\r\nnot verified."},
		"answered 422: to <(address)>, (address)":                                {"to <Ada@Example.com>, bob@example.com"},
	} {
		if got := Error(422, fields...).Error(); got != want {
			t.Errorf("%q: %q, want %q", fields, got, want)
		}
	}
	if got := Error(500, strings.Repeat("é", 2000)).Error(); len([]rune(got)) != len("answered 500: ")+maxReason+1 {
		t.Errorf("a long reason isn't cut: %d", len([]rune(got)))
	}
}
