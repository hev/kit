// Package redact scrubs transcript strings before archive rows or model inputs
// are built. Rules and fingerprints are shared by ingestion and archive migration.
package redact

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/BurntSushi/toml"
	"github.com/hev/kit/internal/trace"
	"github.com/zricethezav/gitleaks/v8/config"
)

// Version identifies the scrubbing policy for upgrade migration bookkeeping.
const Version = "gitleaks-8.24.3-kit-5"

// Hosted and provider credential patterns shared by the full scrubber and
// HideKitKeys. Capture group 1 isolates the credential so surrounding
// delimiters and URL percent-escapes are preserved intact.
var (
	skTokenPattern       = regexp.MustCompile(`(?:^|[^A-Za-z0-9_]|%[0-9A-Fa-f]{2})(sk-[A-Za-z0-9_-]{16,})`)
	layerKeyPattern      = regexp.MustCompile(`(?:^|[^A-Za-z0-9_]|%[0-9A-Fa-f]{2})((?:hev|hvl)_[A-Za-z0-9]{24,})(?:$|[^A-Za-z0-9_]|%[0-9A-Fa-f]{2})`)
	layerKeyExactPattern = regexp.MustCompile(`(?:^|[^A-Za-z0-9]|%[0-9A-Fa-f]{2})((?:hev|hvl)_[A-Za-z0-9]{32})(?:$|[^A-Za-z0-9])`)
	kitKeyPattern        = regexp.MustCompile(`(?:^|[^A-Za-z0-9_]|%[0-9A-Fa-f]{2})(hk_[A-Za-z0-9_-]{16,})`)
)

// replaceGroup replaces capture group g of each match with repl while advancing
// only to the end of group g so trailing delimiters (such as _ or %26) remain
// available as leading boundaries for back-to-back tokens.
func replaceGroup(s string, re *regexp.Regexp, group int, repl string) string {
	var out strings.Builder
	pos := 0
	for pos < len(s) {
		m := re.FindStringSubmatchIndex(s[pos:])
		if m == nil {
			break
		}
		gStart, gEnd := m[group*2], m[group*2+1]
		if gStart < 0 || gEnd <= gStart {
			if m[1] <= 0 {
				break
			}
			out.WriteString(s[pos : pos+m[1]])
			pos += m[1]
			continue
		}
		out.WriteString(s[pos : pos+gStart])
		out.WriteString(repl)
		pos += gEnd
	}
	if pos == 0 {
		return s
	}
	out.WriteString(s[pos:])
	return out.String()
}

// HideKitKeys removes hosted and provider credentials (hev_, hvl_, hk_, sk-)
// from diagnostics without corrupting surrounding delimiters, percent-escapes,
// or short snake_case identifiers. A known key is removed even if an older
// service issued one with a shorter suffix.
func HideKitKeys(text, known string) string {
	if known != "" {
		text = strings.ReplaceAll(text, known, "[redacted]")
	}
	for _, re := range []*regexp.Regexp{layerKeyPattern, layerKeyExactPattern, kitKeyPattern, skTokenPattern} {
		text = replaceGroup(text, re, 1, "[redacted]")
	}
	return text
}

type Counts map[string]int

func (c Counts) Add(other Counts) {
	for rule, n := range other {
		c[rule] += n
	}
}

type rule struct {
	id           string
	re           *regexp.Regexp
	group        int
	advanceGroup bool
	entropy      float64
	keywords     []string
}
type Scrubber struct {
	salt  []byte
	rules []rule
}

var rulesOnce sync.Once
var knownRules []rule
var rulesErr error

// New creates an immutable scrubber, safe to share across read-side workers.
func New(salt []byte) (*Scrubber, error) {
	if len(salt) < 32 {
		return nil, fmt.Errorf("redaction salt must contain at least 32 bytes")
	}
	rulesOnce.Do(func() {
		var raw struct {
			Rules []struct {
				ID, Regex   string
				SecretGroup int
				Entropy     float64
				Keywords    []string
			}
		}
		if _, rulesErr = toml.Decode(config.DefaultConfig, &raw); rulesErr != nil {
			return
		}
		// Transcript content has no trusted allowlist: examples and comments can
		// contain real pasted credentials too. Path-only rules have no text to scrub.
		for _, r := range raw.Rules {
			if r.Regex == "" {
				continue
			}
			re, err := regexp.Compile(r.Regex)
			if err != nil {
				rulesErr = err
				return
			}
			group := r.SecretGroup
			if group == 0 && re.NumSubexp() > 0 {
				group = -1
			}
			knownRules = append(knownRules, rule{id: r.ID, re: re, group: group, entropy: r.Entropy, keywords: r.Keywords})
		}
	})
	if rulesErr != nil {
		return nil, rulesErr
	}
	extra := []rule{
		{id: "paseto-v4-public", re: publicToken},
		{id: "pem", re: regexp.MustCompile(`(?s)-----BEGIN (?:[A-Z0-9 ]*PRIVATE KEY|CERTIFICATE)-----.*?-----END (?:[A-Z0-9 ]*PRIVATE KEY|CERTIFICATE)-----`)},
		{id: "authorization", re: regexp.MustCompile(`(?i)\bauthorization["']?\s*:\s*["']?(?:[A-Za-z][A-Za-z0-9_-]*[ \t]+)?([^\r\n"'\x60]+)`), group: 1},
		{id: "malformed-op-reference", re: opURIPattern},
		{id: "op-service-account-assignment", re: regexp.MustCompile(`(?i)\bOP_SERVICE_ACCOUNT_TOKEN\s*=\s*["']?([^\s"'\x60;]+)`), group: 1},
		{id: "op-service-account-token", re: regexp.MustCompile(`\bops_[A-Za-z0-9_+/-]{16,}={0,3}`)},
		{id: "stripe-webhook-secret", re: regexp.MustCompile(`\bwhsec_[A-Za-z0-9_-]{16,}`)},
		{id: "url-credentials", re: regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://([^\s/@]+:[^\s/@]+)@`), group: 1},
		{id: "slack-token", re: regexp.MustCompile(`\bxox[a-z]-[A-Za-z0-9-]{10,}`)},
		{id: "sk-token", re: skTokenPattern, group: 1},
		{id: "layer-key", re: layerKeyPattern, group: 1, advanceGroup: true},
		{id: "layer-key", re: layerKeyExactPattern, group: 1, advanceGroup: true},
		{id: "kit-key", re: kitKeyPattern, group: 1},
		{id: "turbopuffer", re: regexp.MustCompile(`\btpuf_[A-Za-z0-9_-]{16,}`)},
		{id: "jwt", re: regexp.MustCompile(`\beyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+`)},
		{id: "high-entropy-assignment", re: regexp.MustCompile(`\b[A-Za-z_][A-Za-z0-9_]*\s*=\s*["']?([A-Za-z0-9_+/=.-]{20,})`), group: 1, entropy: 3.5},
	}
	// Specific outer envelopes win ties; gitleaks provider rules precede the
	// generic entropy rule. Sorted interval selection below handles overlap.
	rules := append(extra[:len(extra)-1:len(extra)-1], knownRules...)
	rules = append(rules, extra[len(extra)-1])
	return &Scrubber{append([]byte(nil), salt...), rules}, nil
}

type hit struct {
	start, end, priority int
	rule                 string
}

// Scan the whole URI before checking its shape, so a valid-looking path
// followed by userinfo, a query or a fragment cannot pass as a reference.
var (
	opURIPattern       = regexp.MustCompile(`(?i)\bop://[^\s"'\x60<>]*`)
	opReferencePattern = regexp.MustCompile(`(?i)^op://(?:(?:[a-z0-9_~-]|%20)(?:[a-z0-9_.~-]|%20)*/){2}(?:[a-z0-9_~-]|%20)(?:[a-z0-9_.~-]|%20)*$`)
)

func safeOPReference(uri string) bool {
	// Common prose punctuation can follow a reference.
	return opReferencePattern.MatchString(strings.TrimRight(uri, ".,;)]}"))
}

var marker = regexp.MustCompile(`\[REDACTED:[a-zA-Z0-9_-]+#[0-9a-f]{16}\]`)

func findRuleMatches(r rule, text string) [][]int {
	if !r.advanceGroup || r.group <= 0 {
		return r.re.FindAllStringSubmatchIndex(text, -1)
	}
	var out [][]int
	pos := 0
	for pos < len(text) {
		m := r.re.FindStringSubmatchIndex(text[pos:])
		if m == nil {
			break
		}
		abs := make([]int, len(m))
		for i, v := range m {
			if v >= 0 {
				abs[i] = v + pos
			} else {
				abs[i] = -1
			}
		}
		out = append(out, abs)
		g := r.group * 2
		if g+1 < len(m) && m[g+1] > 0 {
			pos += m[g+1]
		} else if m[1] > 0 {
			pos += m[1]
		} else {
			pos++
		}
	}
	return out
}

// Text returns scrubbed text and counts of replacements (not overlapping detections).
// Fingerprints are HMAC-SHA256 truncated to 64 bits, independent of rule name.
func (s *Scrubber) Text(text string) (string, Counts) {
	return s.TextWithEdits(text, nil)
}

// TextWithEdits reports each replacement in source byte coordinates, in order.
func (s *Scrubber) TextWithEdits(text string, edit func(start, end, replacementLen int)) (string, Counts) {
	counts := Counts{}
	if s == nil || text == "" {
		return text, counts
	}
	protected := marker.FindAllStringIndex(text, -1)
	var hits []hit
	var opReferences [][]int
	for _, span := range opURIPattern.FindAllStringIndex(text, -1) {
		if safeOPReference(text[span[0]:span[1]]) {
			opReferences = append(opReferences, span)
		}
	}
	lower := strings.ToLower(text)
	for priority, r := range s.rules {
		if len(r.keywords) > 0 {
			found := false
			for _, k := range r.keywords {
				if strings.Contains(lower, strings.ToLower(k)) {
					found = true
					break
				}
			}
			if !found {
				continue
			}
		}
		for _, m := range findRuleMatches(r, text) {
			group := r.group * 2
			if r.group == -1 {
				group = 0
				for g := 2; g+1 < len(m); g += 2 {
					if m[g] >= 0 && m[g+1] > m[g] {
						group = g
						break
					}
				}
			}
			if group+1 >= len(m) || m[group] < 0 {
				continue
			}
			start, end := m[group], m[group+1]
			if start == end || r.re == opURIPattern && safeOPReference(text[start:end]) {
				continue
			}
			if r.entropy > 0 && entropy(text[start:end]) < r.entropy {
				continue
			}
			// Preserve only the marker itself. A marker embedded beside a new
			// credential must not exempt the entire Authorization/PEM match.
			pieces := [][2]int{{start, end}}
			exempt := protected
			var adjacentRefs [][]int
			if r.id == "authorization" {
				for _, ref := range opReferences {
					// Match the header's first value even if it resembles a URI.
					// An adjacent reference in free-form text can survive this
					// line-wide rule. Every other rule still checks the URI.
					if ref[0] > start && ref[1] <= end && strings.ContainsRune(" \t", rune(text[ref[0]-1])) &&
						strings.TrimSpace(text[start:ref[0]]) != "" {
						adjacentRefs = append(adjacentRefs, ref)
					}
				}
			}
			if len(adjacentRefs) > 0 {
				exempt = slices.Concat(protected, adjacentRefs)
			}
			for _, p := range exempt {
				var remaining [][2]int
				for _, part := range pieces {
					if part[0] >= p[1] || part[1] <= p[0] {
						remaining = append(remaining, part)
						continue
					}
					if part[0] < p[0] {
						remaining = append(remaining, [2]int{part[0], p[0]})
					}
					if part[1] > p[1] {
						remaining = append(remaining, [2]int{p[1], part[1]})
					}
				}
				pieces = remaining
			}
			for _, part := range pieces {
				// Header whitespace is not part of the credential identity.
				value := text[part[0]:part[1]]
				left := len(value) - len(strings.TrimLeft(value, " \t\r\n"))
				right := len(strings.TrimRight(value, " \t\r\n"))
				if left >= right {
					continue
				}
				start, end := part[0]+left, part[0]+right
				// Replace a secret-bearing reference as a unit. A marker inside
				// its path would leave an invalid URI for a second pass.
				i := sort.Search(len(opReferences), func(i int) bool { return opReferences[i][1] > start })
				for _, ref := range opReferences[i:] {
					if ref[0] >= end {
						break
					}
					start, end = min(start, ref[0]), max(end, ref[1])
				}
				hits = append(hits, hit{start, end, priority, r.id})
			}
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].start != hits[j].start {
			return hits[i].start < hits[j].start
		}
		if hits[i].end != hits[j].end {
			return hits[i].end > hits[j].end
		}
		return hits[i].priority < hits[j].priority
	})
	// Union partially overlapping hits as well as contained ones: no suffix of
	// a credential can survive because another rule matched its prefix first.
	var out strings.Builder
	cursor := 0
	for i := 0; i < len(hits); {
		h := hits[i]
		i++
		for i < len(hits) && hits[i].start < h.end {
			if hits[i].end > h.end {
				h.end = hits[i].end
			}
			i++
		}
		out.WriteString(text[cursor:h.start])
		mac := hmac.New(sha256.New, s.salt)
		mac.Write([]byte(text[h.start:h.end]))
		replacement := "[REDACTED:" + h.rule + "#" + hex.EncodeToString(mac.Sum(nil)[:8]) + "]"
		out.WriteString(replacement)
		if edit != nil {
			edit(h.start, h.end, len(replacement))
		}
		counts[h.rule]++
		cursor = h.end
	}
	if cursor == 0 {
		return text, counts
	}
	out.WriteString(text[cursor:])
	return out.String(), counts
}
func entropy(v string) float64 {
	counts := map[rune]int{}
	for _, r := range v {
		counts[r]++
	}
	n := float64(len([]rune(v)))
	e := 0.0
	for _, c := range counts {
		p := float64(c) / n
		e -= p * math.Log2(p)
	}
	return e
}

// Turns mutates every string field, including harness titles and metadata, before
// any derived rows are made. Reflection covers new string fields by default.
func (s *Scrubber) Turns(turns []trace.Turn) Counts {
	counts := Counts{}
	var scrub func(reflect.Value)
	scrub = func(v reflect.Value) {
		switch v.Kind() {
		case reflect.String:
			text, c := s.Text(v.String())
			v.SetString(text)
			counts.Add(c)
		case reflect.Struct:
			for i := 0; i < v.NumField(); i++ {
				// Derived request text duplicates a subset of the raw block.
				// Scrub it without counting each secret a second time.
				if v.Type().Field(i).Name == "RequestText" {
					clean, _ := s.Text(v.Field(i).String())
					v.Field(i).SetString(clean)
					continue
				}
				scrub(v.Field(i))
			}
		case reflect.Slice:
			for i := 0; i < v.Len(); i++ {
				scrub(v.Index(i))
			}
		}
	}
	scrub(reflect.ValueOf(turns))
	return counts
}

// Identity identifies the fingerprint salt without exposing it. Migration
// completion is invalidated when an operator rotates the salt.
func (s *Scrubber) Identity() string {
	sum := sha256.Sum256(s.salt)
	return hex.EncodeToString(sum[:])
}

// Eval scrubs an evaluation's prose (summary, evidence values, findings)
// before it is stored. Identifiers and mark names are left as they are. The
// input is not modified.
func (s *Scrubber) Eval(e trace.Eval) (trace.Eval, Counts) {
	counts := Counts{}
	if s == nil {
		return e, counts
	}
	scrub := func(v string) string {
		clean, c := s.Text(v)
		counts.Add(c)
		return clean
	}
	e.Summary = scrub(e.Summary)
	if e.Evidence != nil {
		evidence := make(map[string]string, len(e.Evidence))
		for k, v := range e.Evidence {
			evidence[k] = scrub(v)
		}
		e.Evidence = evidence
	}
	if e.Findings != nil {
		findings := make([]string, len(e.Findings))
		for i, v := range e.Findings {
			findings[i] = scrub(v)
		}
		e.Findings = findings
	}
	return e, counts
}
