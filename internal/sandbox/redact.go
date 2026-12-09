package sandbox

import (
	"io"
	"regexp"
	"strings"
	"sync"

	"github.com/hev/kit/internal/redact"
)

var sensitivePath = regexp.MustCompile(`(?:[A-Za-z]:[\\/]|/(?:home|Users|tmp|private|root|var)/)[^\s"'<>]*`)
var credential = regexp.MustCompile(`(?i)(?:[A-Z_]*(?:TOKEN|API_KEY|SECRET|PASSWORD)[A-Z_]*\s*[=:]\s*)[^\s"',}]+`)
var token = regexp.MustCompile(`(?:gh[pousr]_[A-Za-z0-9_]{12,}|github_pat_[A-Za-z0-9_]{12,}|sk-[A-Za-z0-9_-]{12,}|AKIA[A-Z0-9]{16})`)

func Redact(s string, values ...string) string {
	for _, v := range values {
		if v != "" {
			s = strings.ReplaceAll(s, v, "[redacted]")
		}
	}
	s = redact.HideKitKeys(s, "[redacted]")
	s = token.ReplaceAllString(s, "[redacted]")
	s = credential.ReplaceAllString(s, "[redacted]")
	return sensitivePath.ReplaceAllString(s, "[path]")
}

// Output buffers whole lines so a token split across vsock chunks cannot leak.
// Oversize lines are dropped, not partially emitted.
type Output struct {
	mu       sync.Mutex
	Writer   io.Writer
	Values   []string
	pending  string
	dropping bool
}

func (o *Output) Write(b []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := len(b)
	for len(b) > 0 {
		i := strings.IndexByte(string(b), '\n')
		if i < 0 {
			if !o.dropping {
				o.pending += string(b)
				if len(o.pending) > 65536 {
					o.pending = ""
					o.dropping = true
				}
			}
			break
		}
		if !o.dropping {
			o.pending += string(b[:i])
			if len(o.pending) <= 65536 {
				if _, e := io.WriteString(o.Writer, Redact(o.pending, o.Values...)+"\n"); e != nil {
					return 0, e
				}
			}
		}
		o.pending = ""
		o.dropping = false
		b = b[i+1:]
	}
	return n, nil
}
func (o *Output) Flush() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.dropping && o.pending != "" {
		io.WriteString(o.Writer, Redact(o.pending, o.Values...))
	}
	o.pending = ""
	o.dropping = false
}
