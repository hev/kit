package foh

import (
	"strings"
	"unicode/utf8"
)

type streamToken struct {
	prefix string
	min    int
	body   func(byte) bool
}

var streamTokens = []streamToken{
	{"hev_", 24, asciiAlnum},
	{"hvl_", 24, asciiAlnum},
	{"hk_", 16, keyByte},
	{"sk-", 16, keyByte},
	{"AKIA", 16, awsKeyByte},
	{"ASIA", 16, awsKeyByte},
	// A JWT's header can be arbitrarily long. Once a likely header is
	// recognized, suppress the entire candidate including its dot segments.
	{"eyJ", 8, func(c byte) bool { return keyByte(c) || c == '.' }},
}

var streamLabels = []string{
	"authorization", "bearer",
	"apikey", "api_key", "api-key",
	"accesstoken", "access_token", "access-token",
	"refreshtoken", "refresh_token", "refresh-token",
	"idtoken", "id_token", "id-token", "secret",
	"accountid", "account_id", "account-id",
	"chatgpt_account_id", "chatgpt_account-id", "chatgpt-account_id", "chatgpt-account-id",
}

func asciiAlnum(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

func keyByte(c byte) bool { return asciiAlnum(c) || c == '_' || c == '-' }
func awsKeyByte(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}
func streamSpace(c byte) bool {
	return c == ' ' || c >= '\t' && c <= '\r'
}
func fieldValueByte(c byte) bool {
	return !streamSpace(c) && !strings.ContainsRune("\"',&", rune(c))
}
func authorizationByte(c byte) bool {
	return !streamSpace(c) && !strings.ContainsRune("\"',", rune(c))
}
func bearerByte(c byte) bool {
	return keyByte(c) || strings.ContainsRune(".~+/=", rune(c))
}

type streamField uint8

const (
	noField streamField = iota
	fieldSeparator
	fieldValue
	authSeparator
	authValue
	bearerSpace
	bearerValue
	authBearerValue
)

// streamRedactor withholds only an undecided credential prefix and its minimum
// payload. Once recognized, a credential's continuation consumes no buffer.
type streamRedactor struct {
	key     string
	pending string
	discard func(byte) bool
	field   streamField
	min     int
	prev    byte
}

func (r *streamRedactor) write(chunk string, final bool) string {
	input := r.pending + chunk
	r.pending = ""
	var out strings.Builder
	for len(input) > 0 {
		c := input[0]
		if r.discard != nil {
			if r.discard(c) {
				r.prev = c
				input = input[1:]
				continue
			}
			r.discard = nil
		}

		n, body, wait := r.token(input, final)
		if wait {
			// Copy the small tail to avoid retaining the entire SSE frame.
			r.pending = strings.Clone(input)
			break
		}
		if body != nil {
			out.WriteString(redacted)
			r.discard = body
		} else {
			if n == 0 {
				_, n = utf8.DecodeRuneInString(input)
			}
			out.WriteString(input[:n])
		}
		r.prev = input[n-1]
		input = input[n:]
	}
	return out.String()
}

func (r *streamRedactor) token(s string, final bool) (n int, body func(byte) bool, wait bool) {
	// The authenticated key must be hidden even when embedded in another word.
	if len(r.key) >= 4 && s[0] == r.key[0] {
		if strings.HasPrefix(s, r.key) {
			r.field = noField
			// Match through any continuation of the same credential.
			return len(r.key), asciiAlnum, false
		}
		if !final && strings.HasPrefix(r.key, s) {
			return 0, nil, true
		}
	}

	c := s[0]
	switch r.field {
	case fieldSeparator, authSeparator:
		switch {
		case streamSpace(c), c == '"':
			return 1, nil, false
		case c == ':' || c == '=':
			r.field++
			return 1, nil, false
		}
	case bearerSpace:
		if streamSpace(c) {
			r.field = bearerValue
			return 1, nil, false
		}
	case fieldValue, authValue, bearerValue, authBearerValue:
		if streamSpace(c) || r.field == fieldValue && c == '"' {
			return 1, nil, false
		}
		valueByte := fieldValueByte
		if r.field == authValue {
			// Authorization values may start with the Bearer scheme.
			const scheme = "bearer"
			prefix := strings.ToLower(s[:min(len(s), len(scheme)+1)])
			if len(prefix) <= len(scheme) && strings.HasPrefix(scheme, prefix) && !final {
				return 0, nil, true
			}
			if strings.HasPrefix(prefix, scheme) && len(prefix) > len(scheme) && streamSpace(prefix[len(scheme)]) {
				r.field = authBearerValue
				r.min = 1
				return len(scheme), nil, false
			}
			valueByte = authorizationByte
		} else if r.field == authBearerValue {
			valueByte = authorizationByte
		} else if r.field == bearerValue {
			valueByte = bearerByte
		}
		count := tokenLength(s, r.min, valueByte)
		if count == r.min {
			r.field = noField
			return count, valueByte, false
		}
		if count == len(s) && !final {
			return 0, nil, true
		}
	}
	r.field = noField

	for _, token := range streamTokens {
		if s[0] != token.prefix[0] {
			continue
		}
		if strings.HasPrefix(s, token.prefix) {
			count := tokenLength(s[len(token.prefix):], token.min, token.body)
			n := len(token.prefix) + count
			if count == token.min {
				if token.prefix == "hev_" || token.prefix == "hvl_" {
					// Preserve short snake_case identifiers with long components.
					n += tokenLength(s[n:], 32-token.min, token.body)
					switch {
					case n == len(token.prefix)+32:
					case n == len(s) && !final:
						return 0, nil, true
					case n < len(s) && s[n] == '_':
						continue
					}
				}
				return n, token.body, false
			}
			if n == len(s) && !final {
				return 0, nil, true
			}
		} else if !final && strings.HasPrefix(token.prefix, s) {
			return 0, nil, true
		}
	}

	if asciiAlnum(r.prev) || r.prev == '_' || !asciiAlnum(c) {
		return 0, nil, false
	}
	// Only a label-sized prefix needs case folding, regardless of frame size.
	prefix := strings.ToLower(s[:min(len(s), len("chatgpt_account_id"))])
	for _, label := range streamLabels {
		if strings.HasPrefix(prefix, label) {
			r.field, r.min = fieldSeparator, 8
			switch label {
			case "authorization":
				r.field, r.min = authSeparator, 1
			case "bearer":
				r.field = bearerSpace
			case "accountid", "account_id", "account-id", "chatgpt_account_id", "chatgpt_account-id", "chatgpt-account_id", "chatgpt-account-id":
				r.min = 4
			}
			return len(label), nil, false
		}
		if !final && strings.HasPrefix(label, prefix) {
			return 0, nil, true
		}
	}
	return 0, nil, false
}

func tokenLength(s string, limit int, allowed func(byte) bool) int {
	i := 0
	for i < len(s) && i < limit && allowed(s[i]) {
		i++
	}
	return i
}
