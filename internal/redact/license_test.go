package redact

import (
	"strings"
	"testing"
)

func TestPublicTokenRedactionKeepsPasetoProse(t *testing.T) {
	s, err := New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	const token = "v4.public.payload-123.footer_456"
	const prose = "Kit verifies PASETO v4.public."
	got, counts := s.Text(prose + "\n" + token)
	if !strings.HasPrefix(got, prose) || strings.Contains(got, token) || counts["paseto-v4-public"] != 1 {
		t.Fatal("PASETO scrubbing must preserve prose and mask the token")
	}
}

// Rule: SlackCredentials removes Bearer headers and every Slack token form,
// whole or cut short (any "bearer" followed by a word counts as a header).
// Kept: text with neither is unchanged.
func TestSlackCredentialsBothSides(t *testing.T) {
	refused := []string{
		"Authorization: Bearer abc",
		"bearer some.opaque-value",
		strings.Join([]string{"xoxb", "1234567890123", "1234567890123", "AbCd"}, "-"),
		strings.Join([]string{"xoxe.xoxp", "1", "Mi0yLTEy"}, "-"),
		strings.Join([]string{"xoxe", "1", "My0x"}, "-"),
		strings.Join([]string{"xoxp", "1"}, "-"),
	}
	for _, in := range refused {
		got := SlackCredentials("x " + in + " y")
		if strings.Contains(strings.ToLower(got), "bearer") || strings.Contains(got, "xox") || got != "x [redacted] y" {
			t.Fatalf("%q -> %q", in, got)
		}
	}
	for _, in := range []string{"invalid_auth", "no credential here", "channel_not_found (/x: too long)"} {
		if got := SlackCredentials(in); got != in {
			t.Fatalf("%q -> %q", in, got)
		}
	}
}
