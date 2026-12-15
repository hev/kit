// Package dispatchtag carries non-authoritative grouping metadata across CLI boundaries.
package dispatchtag

import (
	"fmt"
	"github.com/hev/kit/internal/redact"
	"os"
	"regexp"
	"strings"
)

var runPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// Use the common subset of board and evidence tags. Both fold case.
var tagPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

func ValidTag(s string) bool {
	return tagPattern.MatchString(s) && redact.HideKitKeys(redact.PublicTokens(s), "") == s
}

func CheckTag(s string) error {
	if !ValidTag(s) {
		return fmt.Errorf("invalid tag: use 1-64 lowercase letters, digits, dots, underscores or hyphens, starting with a letter or digit")
	}
	return nil
}

// WorkerTag is grouping metadata only. A stray variable outside a worker
// must not label work submitted by a daemon or a standalone CLI.
func WorkerTag() string {
	if t := os.Getenv("HEV_DISPATCH_TAG"); runPattern.MatchString(os.Getenv("HEV_RUN")) && ValidTag(t) {
		return t
	}
	return ""
}

func WithWorkerTag(tags []string) []string {
	t := WorkerTag()
	if t == "" {
		return tags
	}
	for _, v := range tags {
		if strings.EqualFold(strings.TrimSpace(v), t) {
			return tags
		}
	}
	return append(tags, t)
}

// Header carries optional provenance without extending strict peer RPC bodies.
const Header = "X-Hev-Dispatch-Tag"

func Headers(tag string) map[string]string {
	h := map[string]string{}
	if ValidTag(tag) {
		h[Header] = tag
	}
	return h
}
