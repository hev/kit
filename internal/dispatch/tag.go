package dispatch

import (
	"crypto/sha256"
	"fmt"
	"github.com/hev/kit/internal/dispatchtag"
	"path/filepath"
	"strings"

	"github.com/hev/kit/internal/redact"
)

func derivedTag(kind, value string) string {
	if t := strings.ToLower(value); dispatchtag.ValidTag(t) && redact.HideKitKeys(redact.PublicTokens(value), "") == value {
		return t
	}
	// Issues can be URLs or arbitrary scalars. Keep them stable without
	// publishing their contents or truncating distinct identifiers together.
	sum := sha256.Sum256([]byte(value))
	return fmt.Sprintf("%s-%x", kind, sum[:16])
}

func ResolveTag(o Order, inherited, owner string) string {
	if dispatchtag.ValidTag(o.Tag) {
		return o.Tag
	}
	if dispatchtag.ValidTag(inherited) {
		return inherited
	}
	if ValidName(owner) && !IsFollowName(owner) {
		return derivedTag("owner", owner)
	}
	if o.Issue != "" {
		return derivedTag("issue", o.Issue)
	}
	return derivedTag("order", o.Name)
}

// Carry the resolved value in the order itself. This survives grant
// reconstruction and makes older strict parsers reject unsupported starts.
func taggedOrder(text, tag string) (string, error) {
	text, _, err := takeSenderKey(text, "tag", dispatchtag.CheckTag)
	if err != nil {
		return "", err
	}
	_, rest, ok := strings.Cut(text, "\n")
	if !ok {
		return "", fmt.Errorf("missing order frontmatter")
	}
	return "---\ntag: " + tag + "\n" + rest, nil
}

func TagAttribution(cwd string) string {
	name := attributionName(cwd)
	var m Meta
	if name != "" && readJSON(filepath.Join(Root(), name, "meta.json"), &m) == nil && m.Name == name && dispatchtag.ValidTag(m.Tag) {
		return m.Tag
	}
	return ""
}
