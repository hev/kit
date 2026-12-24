// Package publictrace builds immutable, explicitly allowlisted public snapshots.
package publictrace

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hev/kit/internal/redact"
	"github.com/hev/kit/internal/trace"
	"mvdan.cc/sh/v3/syntax"
)

type Author struct {
	Handle string `json:"handle"`
	Name   string `json:"name"`
}
type Redaction struct {
	Version              string        `json:"version"`
	Counts               redact.Counts `json:"counts"`
	StartContextIncluded bool          `json:"start_context_included"`
	ImagesIncluded       bool          `json:"images_included"`
}
type Snapshot struct {
	Order         string    `json:"order,omitempty"`
	Report        string    `json:"report,omitempty"`
	SchemaVersion int       `json:"schema_version"`
	Kind          string    `json:"kind"`
	Title         string    `json:"title"`
	Note          string    `json:"note"`
	Author        Author    `json:"author"`
	PublishedAt   string    `json:"published_at"`
	Redaction     Redaction `json:"redaction"`
	Sessions      []Session `json:"sessions"`
}
type Session struct {
	Order   string      `json:"order,omitempty"`
	Report  string      `json:"report,omitempty"`
	ID      string      `json:"public_session_id"`
	Parent  string      `json:"parent_public_session_id"`
	Harness string      `json:"harness"`
	Model   string      `json:"model"`
	Repo    string      `json:"repo"`
	Branch  string      `json:"branch"`
	PR      string      `json:"pr_url"`
	Summary string      `json:"summary,omitempty"`
	Started int64       `json:"started_at"`
	Ended   int64       `json:"ended_at"`
	Usage   trace.Usage `json:"usage"`
	Turns   []Turn      `json:"turns"`
	Context any         `json:"start_context,omitempty"`
}
type Turn struct {
	Seq       int64   `json:"seq"`
	TS        string  `json:"ts"`
	Role      string  `json:"role"`
	Model     string  `json:"model"`
	Effort    string  `json:"effort"`
	Sidechain bool    `json:"is_sidechain"`
	Blocks    []Block `json:"blocks"`
}
type Block struct {
	Type        string       `json:"type"`
	Text        string       `json:"text"`
	ToolName    string       `json:"tool_name"`
	ToolUseID   string       `json:"tool_use_id"`
	IsError     bool         `json:"is_error"`
	ExitCode    *int64       `json:"exit_code"`
	ResultBytes int64        `json:"result_bytes"`
	Images      trace.Images `json:"images"`
}

// Input separates private archive coordinates from the public shape. ParentID
// is resolved by the caller from the archive's span/session relationships.
type Input struct {
	Row      trace.SessionRow
	Turns    []trace.Turn
	ParentID string
}
type Options struct {
	Kind, Title, Note             string
	Order, Report                 string
	Author                        Author
	IncludeContext, IncludeImages bool
}

// Absolute paths may follow delimiters or file://, but never a repo path
// segment (such as the a/ and b/ prefixes in diffs).
const pathStart = `(?m)((?:^[-+]?|[^A-Za-z0-9_.\\/-])-[A-Za-z][A-Za-z-]*|^[-+]?|(?i:file://[^/\s"'<>]*)/?|[^A-Za-z0-9_.\\/-])`

var home = regexp.MustCompile(pathStart + `((?i:/(?:Users|home)/|[A-Z]:[\\/]+Users[\\/]+))([^/\\\s"'<>:,;()\[\]{}|\x60&?#]+)`)
var escapedHome = regexp.MustCompile(pathStart + `(?i:/(?:Users|home)/)[^/\\\s"'<>:,;()\[\]{}|\x60&?#]+(?:\\ [^/\\\s"'<>:,;()\[\]{}|\x60&?#]+)+`)
var displayHome = regexp.MustCompile(pathStart + `(?i:/(?:Users|home)/)[A-Z][^/\\\s"'<>:,;()\[\]{}|\x60&?#]* [A-Z][^/\\\s"'<>:,;()\[\]{}|\x60&?#]*/`)
var windowsHome = regexp.MustCompile(pathStart + `(?i:[A-Z]:\\+Users\\+)[^/\\\s"'<>:,;()\[\]{}|\x60&?#]+(?: [^/\\\s"'<>:,;()\[\]{}|\x60&?#]+)+\\`)
var workdirHome = regexp.MustCompile(`^(?i:/(?:Users|home)/|[A-Z]:[\\/]+Users[\\/]+)[^/\\]+`)

// Scan complete quoted strings so assignments and path-list delimiters inside
// a quote get the same home treatment as a path at the opening quote.
var quotedStrings = regexp.MustCompile(`"[^"\r\n]*"|'[^'\r\n]*'`)
var quotedHomes = func() []*regexp.Regexp {
	var patterns []*regexp.Regexp
	for _, root := range []struct{ prefix, end string }{
		{`(?i:/(?:Users|home)/)`, `/`},
		{`(?i:[A-Z]:[\\/]+Users[\\/]+)`, `/\\`},
	} {
		patterns = append(patterns, regexp.MustCompile(pathStart+root.prefix+`([^/\\"'\r\n:,;()\[\]{}|\x60&?#]+)([`+root.end+`:;,()\[\]{}|\x60&?#]|$)`))
	}
	return patterns
}()

var quotedDrive = regexp.MustCompile(`(?i)\s+[A-Z]:$`)

func rewriteQuotedHomes(v string, knownHomes ...string) string {
	return quotedStrings.ReplaceAllStringFunc(v, func(quoted string) string {
		content := quoted[1 : len(quoted)-1]
		for _, pattern := range quotedHomes {
			var out strings.Builder
			remaining := content
			for {
				match := pattern.FindStringSubmatchIndex(remaining)
				if match == nil {
					out.WriteString(remaining)
					break
				}
				// Known homes are exact private input, so they may contain
				// more words than the heuristic quoted-name limit.
				rootAndName := remaining[match[3]:match[5]]
				knownEnd := -1
				for _, prefix := range knownHomes {
					tail := remaining[match[3]:]
					if !strings.HasPrefix(tail, prefix) {
						continue
					}
					after := tail[len(prefix):]
					boundary := len(after) == 0 || !isPathIdentifier(after[0])
					// A shorter single-token home must not split a spaced name.
					if boundary && (rootAndName == prefix || len(strings.Fields(prefix)) > 1) {
						knownEnd = match[3] + len(prefix)
						break
					}
				}
				if knownEnd >= 0 {
					out.WriteString(remaining[:match[3]])
					out.WriteString("~")
					remaining = remaining[knownEnd:]
					continue
				}
				name := remaining[match[4]:match[5]]
				end := remaining[match[6]:match[7]]
				// Rejected prose must not consume the next path's root.
				if strings.TrimSpace(name) != name || quotedDrive.MatchString(name) ||
					(end != "" && len(strings.Fields(name)) > 2) {
					// Scrub the first single-token home now so a later
					// Windows spaced-name pass cannot swallow the prose.
					fallback := home.FindStringSubmatchIndex(remaining[match[0]:])
					if fallback == nil || fallback[0] != 0 {
						out.WriteString(remaining[:match[4]])
						remaining = remaining[match[4]:]
						continue
					}
					out.WriteString(remaining[:match[2]])
					out.WriteString(remaining[match[2]:match[3]])
					out.WriteString("~")
					remaining = remaining[match[0]+fallback[1]:]
					continue
				}
				out.WriteString(remaining[:match[2]])
				out.WriteString(remaining[match[2]:match[3]])
				out.WriteString("~")
				// Keep the terminator available as the next path's boundary.
				remaining = remaining[match[6]:]
			}
			content = out.String()
		}
		return quoted[:1] + content + quoted[len(quoted)-1:]
	})
}

func rewriteHomes(v string) string {
	v = escapedHome.ReplaceAllString(v, "${1}~")
	v = rewriteQuotedHomes(v)
	v = windowsHome.ReplaceAllString(v, "${1}~\\")
	v = displayHome.ReplaceAllString(v, "${1}~/")
	return home.ReplaceAllString(v, "${1}~")
}

// Preserve both surrounding delimiters. Prefixes are replaced longest-first
// so nested workdirs resolve to the most specific repo-relative path.
func pathReplacer(prefix, end string, relative bool) func(string) string {
	pattern := regexp.MustCompile(pathStart + regexp.QuoteMeta(prefix) + end)
	return func(v string) string {
		var out strings.Builder
		for {
			match := pattern.FindStringSubmatchIndex(v)
			if match == nil {
				out.WriteString(v)
				return out.String()
			}
			out.WriteString(v[:match[2]])
			boundary := v[match[2]:match[3]]
			out.WriteString(boundary)
			// Workdir stripping must not glue a file URL authority to the
			// relative path, or the hostname will no longer be recognizable.
			if relative && strings.HasPrefix(strings.ToLower(boundary), "file://") &&
				len(boundary) > len("file://") && !strings.HasSuffix(boundary, "/") {
				out.WriteString("/")
			}
			end := match[1]
			if !relative {
				out.WriteString("~")
				// Leave the trailing delimiter available to the next match.
				end = match[4]
			}
			v = v[end:]
		}
	}
}

// A host-like directory in a relative path is repository content. Other
// word-bounded occurrences, including DNS names and host:port, are private.
type fileURLPath struct {
	url      string
	relative bool
}

func rewriteHost(v, host string, filePaths ...fileURLPath) string {
	var repoRanges [][2]int
	// Count occurrences, including absolute URLs, so a normalized relative
	// URL cannot grant an identical absolute URL an exemption.
	matches := fileURLs.FindAllStringIndex(v, -1)
	token := 0
	for i, path := range filePaths {
		var span []int
		if len(matches) == len(filePaths) {
			span = matches[i]
		}
		for span == nil && token < len(matches) {
			candidate := matches[token]
			token++
			if v[candidate[0]:candidate[1]] == path.url {
				span = candidate
				break
			}
		}
		if span != nil && path.relative {
			pathStart := strings.IndexByte(path.url[len("file://"):], '/') + len("file://") + 1
			repoRanges = append(repoRanges, [2]int{span[0] + pathStart, span[1]})
		}
	}
	pattern := regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(host) + `\b`)
	var out strings.Builder
	last := 0
	for _, match := range pattern.FindAllStringIndex(v, -1) {
		start, end := match[0], match[1]
		repoPath := false
		for _, span := range repoRanges {
			if start >= span[0] && end <= span[1] {
				repoPath = true
				break
			}
		}
		if repoPath {
			continue
		}
		if end+1 < len(v) && (v[end] == '/' || v[end] == '\\') &&
			!strings.ContainsRune(" /\\\t\r\n\"'", rune(v[end+1])) {
			// Inspect the entire token prefix, including URL/user delimiters.
			tokenStart := start
			for tokenStart > 0 && !strings.ContainsRune(" \t\r\n\"'([,=`{|;<&", rune(v[tokenStart-1])) {
				tokenStart--
			}
			prefix := strings.TrimLeft(v[tokenStart:start], "+-")
			if prefix == "" || ((prefix[0] != '/' && prefix[0] != '\\') &&
				!strings.ContainsAny(prefix, ":@") && (strings.HasSuffix(prefix, "/") || strings.HasSuffix(prefix, `\`))) {
				continue
			}
		}
		out.WriteString(v[last:start])
		out.WriteString("[private host]")
		last = end
	}
	out.WriteString(v[last:])
	return out.String()
}

// URL path spans exclude list delimiters and query/fragment components.
var fileURLs = regexp.MustCompile(`(?i)file://[^/\s"'<> ,;()\[\]{}|\x60?#]+/(?:[A-Za-z]:/)?[^\s"'<> ,;()\[\]{}|\x60?#:&]*`)

func isPathIdentifier(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("_.-", rune(c))
}

var privateNet = regexp.MustCompile(`(?i)\b(?:100\.(?:6[4-9]|[7-9][0-9]|1[01][0-9]|12[0-7])\.[0-9]{1,3}\.[0-9]{1,3}|[a-z0-9_.-]+\.ts\.net)\b`)
var imageMarker = regexp.MustCompile(`(?i)\[image(?:[[:space:]:#,/=][^\]\r\n]*)?\]`)
var fingerprint = regexp.MustCompile(`\[REDACTED:[a-zA-Z0-9_-]+#[0-9a-f]{16}\]`)

func Build(inputs []Input, o Options) (*Snapshot, error) {
	if len(inputs) == 0 {
		return nil, fmt.Errorf("no sessions selected")
	}
	salt := make([]byte, 32)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	scrub, err := redact.New(salt)
	if err != nil {
		return nil, err
	}
	s := &Snapshot{SchemaVersion: 1, Kind: o.Kind, Title: o.Title, Note: o.Note, Author: o.Author, PublishedAt: time.Now().UTC().Format(time.RFC3339), Redaction: Redaction{redact.Version + "+public-1", redact.Counts{}, o.IncludeContext, o.IncludeImages}, Sessions: []Session{}}
	if s.Kind == "" {
		s.Kind = "session"
		if len(inputs) > 1 {
			s.Kind = "bundle"
		}
	}
	if s.Kind != "session" && s.Kind != "tree" && s.Kind != "bundle" {
		return nil, fmt.Errorf("invalid snapshot kind")
	}
	ids := map[string]string{}
	byID := map[string]Input{}
	for _, in := range inputs {
		if _, ok := byID[in.Row.SessionID]; ok {
			return nil, fmt.Errorf("duplicate session")
		}
		byID[in.Row.SessionID] = in
	}
	var ordered []Input
	state := map[string]int{}
	var visit func(string) error
	visit = func(id string) error {
		if state[id] == 2 {
			return nil
		}
		if state[id] == 1 {
			return fmt.Errorf("cyclic session parents")
		}
		state[id] = 1
		in := byID[id]
		if _, ok := byID[in.ParentID]; ok {
			if err := visit(in.ParentID); err != nil {
				return err
			}
		}
		state[id] = 2
		ordered = append(ordered, in)
		return nil
	}
	for _, in := range inputs {
		if err := visit(in.Row.SessionID); err != nil {
			return nil, err
		}
	}
	for i, in := range ordered {
		ids[in.Row.SessionID] = fmt.Sprintf("s%d", i+1)
	}
	for _, in := range ordered {
		r := in.Row
		out := Session{ID: ids[r.SessionID], Parent: ids[in.ParentID], Harness: r.Harness, Model: r.Model, Repo: r.RepoURL, Branch: r.Branch, PR: r.PR, Summary: r.Summary, Started: r.Start, Ended: r.End, Usage: trace.Usage{Input: r.InputTokens, Output: r.OutputTokens, CacheRead: r.CacheReadTokens, CacheCreation: r.CacheCreationTokens}, Turns: []Turn{}}
		if o.IncludeContext && r.StartContext != nil {
			out.Context = r.StartContext
		}
		turns := append([]trace.Turn(nil), in.Turns...)
		sort.SliceStable(turns, func(i, j int) bool { return turns[i].Seq < turns[j].Seq })
		out.Order, out.Report = extractDocuments(turns)
		if o.Order != "" {
			out.Order = stripFrontmatter(o.Order)
		}
		if o.Report != "" {
			out.Report = stripFrontmatter(o.Report)
		}
		for _, t := range turns {
			pt := Turn{Seq: t.Seq, TS: t.TS, Role: t.Role, Model: t.Model, Effort: t.Effort, Sidechain: t.IsSidechain, Blocks: []Block{}}
			if o.IncludeContext && out.Context == nil && t.StartContext != nil {
				out.Context = t.StartContext
			}
			for _, b := range t.Blocks {
				pb := Block{Type: b.Type, Text: b.Text, ToolName: b.ToolName, ToolUseID: b.ToolUseID, IsError: b.IsError, ResultBytes: b.ResultBytes, Images: trace.Images{}}
				if b.ExitCode != nil {
					v := int64(*b.ExitCode)
					pb.ExitCode = &v
				}
				if o.IncludeImages {
					pb.Images = append(pb.Images, b.Images...)
				}
				pt.Blocks = append(pt.Blocks, pb)
			}
			out.Turns = append(out.Turns, pt)
		}
		s.Sessions = append(s.Sessions, out)
	}
	// The first topologically ordered session is the snapshot's primary
	// session; bundles retain each additional session's own documents.
	s.Order, s.Report = s.Sessions[0].Order, s.Sessions[0].Report
	// Scrub a detached JSON-shaped value, including optional context, without
	// mutating the archive's pointers. All retained string fields pass this path.
	return scrubSnapshot(s, inputs, scrub)
}

func scrubSnapshot(s *Snapshot, inputs []Input, scrub *redact.Scrubber) (*Snapshot, error) {
	// JSON round-trip also detaches interface/pointer context values.
	data, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	var detached Snapshot
	if err = json.Unmarshal(data, &detached); err != nil {
		return nil, err
	}
	var workdirs, homes []string
	for _, in := range inputs {
		workdirs = append(workdirs, in.Row.Workdir)
		for _, turn := range in.Turns {
			workdirs = append(workdirs, turn.Workdir)
		}
	}
	for _, dir := range workdirs {
		if prefix := workdirHome.FindString(dir); prefix != "" {
			homes = append(homes, prefix)
		}
	}
	var paths, homePaths []func(string) string
	for groupIndex, group := range [][]string{workdirs, homes} {
		sort.SliceStable(group, func(i, j int) bool { return len(group[i]) > len(group[j]) })
		for _, dir := range group {
			prefix := strings.TrimRight(dir, "/\\")
			if prefix == "" {
				continue
			}
			if groupIndex == 0 {
				paths = append(paths, pathReplacer(prefix, `[/\\]`, true))
			}
			// A bare home must wait for spaced-name matching; otherwise
			// /Users/carol would split /Users/carol smith at the space.
			if groupIndex == 0 && prefix != workdirHome.FindString(prefix) {
				paths = append(paths, pathReplacer(prefix, `([^A-Za-z0-9_.-]|$)`, false))
			} else {
				homePaths = append(homePaths, pathReplacer(prefix, `([^A-Za-z0-9_.-]|$)`, false))
			}
		}
	}
	clean := func(v string) string {
		if !s.Redaction.ImagesIncluded {
			v = imageMarker.ReplaceAllString(v, "[image omitted]")
		}
		// Record which file URL paths become repository-relative. Only
		// those paths may retain directory names that equal a private host.
		var filePaths []fileURLPath
		for _, url := range fileURLs.FindAllString(v, -1) {
			slash := strings.IndexByte(url[len("file://"):], '/') + len("file://")
			path := fileURLPath{url: url}
			for _, dir := range workdirs {
				prefix := strings.TrimRight(dir, "/\\")
				if prefix != "" && strings.HasPrefix(url[slash:], prefix+"/") {
					path = fileURLPath{url: url[:slash] + "/" + url[slash+len(prefix)+1:], relative: true}
					break
				}
			}
			filePaths = append(filePaths, path)
		}
		for _, replace := range paths {
			v = replace(v)
		}
		// Match complete spaced names before shorter known-home fallbacks.
		v = escapedHome.ReplaceAllString(v, "${1}~")
		v = rewriteQuotedHomes(v, homes...)
		v = windowsHome.ReplaceAllString(v, "${1}~\\")
		v = displayHome.ReplaceAllString(v, "${1}~/")
		for _, replace := range homePaths {
			v = replace(v)
		}
		v = rewriteHomes(v)
		for _, p := range []string{"~/.hev", "~/.claude", "~/.codex"} {
			v = strings.ReplaceAll(v, p, "~")
		}
		v = privateNet.ReplaceAllString(v, "[private network]")
		for _, in := range inputs {
			for _, id := range []string{in.Row.SessionID} {
				if len(id) >= 8 {
					v = strings.ReplaceAll(v, id, "[private]")
				}
			}
			if in.Row.Host != "" {
				v = rewriteHost(v, in.Row.Host, filePaths...)
			}
		}
		// Archived markers carry the private archive fingerprint. Re-salt the
		// marker as ordinary secret text rather than preserving its private hash.
		v = fingerprint.ReplaceAllStringFunc(v, func(m string) string {
			clean, c := scrub.Text("hk_" + hex.EncodeToString([]byte(m)))
			detached.Redaction.Counts.Add(c)
			return clean
		})
		v, c := scrub.Text(v)
		detached.Redaction.Counts.Add(c)
		return v
	}
	var walk func(reflect.Value)
	walk = func(v reflect.Value) {
		switch v.Kind() {
		case reflect.String:
			if v.CanSet() {
				v.SetString(clean(v.String()))
			}
		case reflect.Struct:
			for i := 0; i < v.NumField(); i++ {
				name := v.Type().Field(i).Name
				// Schema enums, timestamps and synthetic IDs cannot contain private
				// input and must remain valid when a hostname equals their value.
				switch v.Type() {
				case reflect.TypeOf(Snapshot{}):
					if name == "Kind" || name == "PublishedAt" || name == "Redaction" {
						continue
					}
				case reflect.TypeOf(Session{}):
					if name == "ID" || name == "Parent" {
						continue
					}
				case reflect.TypeOf(Turn{}):
					if name == "Role" || name == "TS" {
						continue
					}
				case reflect.TypeOf(Block{}):
					if name == "Type" {
						continue
					}
				}
				walk(v.Field(i))
			}
		case reflect.Slice:
			for i := 0; i < v.Len(); i++ {
				walk(v.Index(i))
			}
		case reflect.Interface:
			if !v.IsNil() {
				x := scrubAny(v.Interface(), clean)
				v.Set(reflect.ValueOf(x))
			}
		}
	}
	walk(reflect.ValueOf(&detached).Elem())
	detached.Order, detached.Report = capDocument(detached.Order), capDocument(detached.Report)
	for i := range detached.Sessions {
		detached.Sessions[i].Order = capDocument(detached.Sessions[i].Order)
		detached.Sessions[i].Report = capDocument(detached.Sessions[i].Report)
	}
	return &detached, nil
}
func scrubAny(v any, clean func(string) string) any {
	switch x := v.(type) {
	case string:
		return clean(x)
	case map[string]any:
		m := map[string]any{}
		for k, v := range x {
			switch k {
			case "host", "source_path", "workdir", "instance", "session_id":
				continue
			}
			m[clean(k)] = scrubAny(v, clean)
		}
		return m
	case []any:
		for i := range x {
			x[i] = scrubAny(x[i], clean)
		}
		return x
	}
	return v
}

// Documents are capped after scrubbing so expanding redaction markers cannot
// exceed the wire limit or split a UTF-8 character.
const documentLimit = 131072

func capDocument(s string) string {
	if len(s) <= documentLimit {
		return s
	}
	s = s[:documentLimit]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}
func stripFrontmatter(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
	if strings.HasPrefix(s, "---\n") {
		if end := strings.Index(s[4:], "\n---"); end >= 0 {
			tail := s[4+end+4:]
			if tail == "" || strings.HasPrefix(tail, "\n") {
				return strings.TrimSpace(tail)
			}
		}
	}
	return s
}

var dispatchListing = regexp.MustCompile(`^(?:(?:inbox|order|report|meta|status)\.(?:md|json)|wt)(?:[\t ]|\r?$)`)
var documentNoise = regexp.MustCompile(`(?m)^(?:cat: \.\./inbox\.md|## [^\n]*\.\.\.[^\n]*|On branch |nothing to commit|Changes not staged|Untracked files:|(?:git status(?: -sb)?|ls \.\.)$|# (?:Inbox|Dispatcher inbox)\b)`)

// Only reads with a known destination are eligible. Result IDs are essential:
// tools may run concurrently and their outputs need not arrive in call order.
func readDocument(b trace.Block) string {
	text := documentCommand(b)
	if file, err := syntax.NewParser().Parse(strings.NewReader(text), ""); err == nil {
		kind := ""
		syntax.Walk(file, func(node syntax.Node) bool {
			call, ok := node.(*syntax.CallExpr)
			if !ok || len(call.Args) < 2 || call.Args[0].Lit() != "cat" {
				return true
			}
			// The document must be the first file operand; otherwise the result's
			// beginning belongs to another file and has no trustworthy boundary.
			i := 1
			if call.Args[i].Lit() == "--" {
				i++
			}
			if i >= len(call.Args) {
				return true
			}
			for _, candidate := range []string{"order", "report"} {
				if literalDocumentWord(call.Args[i]) == "../"+candidate+".md" && kind == "" {
					kind = candidate
				}
			}
			return true
		})
		if kind != "" {
			return kind
		}
	}
	name := strings.ToLower(b.ToolName)
	if name == "read_file" || name == "read" || name == "functions.read_file" {
		for _, kind := range []string{"order", "report"} {
			path := "../" + kind + ".md"
			for _, field := range strings.FieldsFunc(b.Text, func(r rune) bool { return strings.ContainsRune(" \t\r\n\"'{}:,", r) }) {
				if field == path {
					return kind
				}
			}
		}
	}
	return ""
}

func resultDocument(s string, listing bool) string {
	// Codex wrappers contain process metadata before Output:, and some exec
	// tools return a JSON object whose output member holds the actual text.
	var envelope struct {
		Output string `json:"output"`
	}
	if json.Unmarshal([]byte(s), &envelope) == nil && envelope.Output != "" {
		s = envelope.Output
	}
	if i := strings.Index(s, "\nOutput:\n"); i >= 0 {
		s = s[i+9:]
	}
	s = stripFrontmatter(s)
	// Noise-like lines inside fenced examples are still document content.
	fence := ""
	offset := 0
	for _, line := range strings.SplitAfter(s, "\n") {
		trimmed := strings.TrimSpace(line)
		marker := ""
		if strings.HasPrefix(trimmed, "```") {
			marker = "```"
		}
		if strings.HasPrefix(trimmed, "~~~") {
			marker = "~~~"
		}
		if marker != "" {
			if fence == "" {
				fence = marker
			} else if fence == marker {
				fence = ""
			}
		} else if fence == "" && (documentNoise.MatchString(line) || (listing && dispatchListing.MatchString(strings.TrimRight(line, "\r\n")))) {
			s = s[:offset]
			break
		}
		offset += len(line)
	}
	return strings.TrimSpace(s)
}

func extractDocuments(turns []trace.Turn) (order, report string) {
	pending := map[string]string{}
	writes := map[string]string{}
	listings := map[string]bool{}
	for _, t := range turns {
		for _, b := range t.Blocks {
			switch b.Type {
			case "tool_use":
				if kind := readDocument(b); kind != "" && b.ToolUseID != "" {
					pending[b.ToolUseID] = kind
					listings[b.ToolUseID] = strings.Contains(documentCommand(b), "ls ..")
				}
				// Capture literal file writes, never reconstruct shell substitutions.
				if value, ok := writtenReport(b); ok && b.ToolUseID != "" {
					writes[b.ToolUseID] = stripFrontmatter(value)
				}
			case "tool_result":
				if value, ok := writes[b.ToolUseID]; ok {
					if !b.IsError && (b.ExitCode == nil || *b.ExitCode == 0) {
						report = value
					}
					delete(writes, b.ToolUseID)
				}
				kind := pending[b.ToolUseID]
				delete(pending, b.ToolUseID)
				// A chained inbox read can fail after cat has emitted the full order.
				if kind == "" || (b.IsError && kind != "order") {
					continue
				}
				value := resultDocument(b.Text, listings[b.ToolUseID])
				delete(listings, b.ToolUseID)
				if kind == "order" && order == "" && (strings.HasPrefix(value, "# ") || strings.Contains(value, "\n## Goal") || strings.HasPrefix(value, "## Goal") || strings.Contains(value, "## Acceptance") || strings.Contains(value, "## Scope")) {
					order = value
				}
				if kind == "report" {
					report = value
				}
			}
		}
	}
	return
}

func writtenReport(b trace.Block) (string, bool) {
	// write_file tools retain JSON input in some normalizers.
	if strings.Contains(strings.ToLower(b.ToolName), "write") {
		start := strings.IndexByte(b.Text, '{')
		if start >= 0 {
			var v struct {
				Path     string `json:"path"`
				FilePath string `json:"file_path"`
				Content  string `json:"content"`
			}
			if json.Unmarshal([]byte(b.Text[start:]), &v) == nil && (v.Path == "../report.md" || v.FilePath == "../report.md") {
				return v.Content, true
			}
		}
	}
	// A literal cat heredoc with an explicit output destination is a full
	// report write. Parse shell syntax so quoted examples cannot become writes.
	if file, err := syntax.NewParser().Parse(strings.NewReader(documentCommand(b)), ""); err == nil {
		content, found := "", false
		syntax.Walk(file, func(node syntax.Node) bool {
			stmt, ok := node.(*syntax.Stmt)
			if !ok {
				return true
			}
			call, ok := stmt.Cmd.(*syntax.CallExpr)
			if !ok || len(call.Args) != 1 || call.Args[0].Lit() != "cat" {
				return true
			}
			destination := false
			var heredoc *syntax.Word
			for _, redir := range stmt.Redirs {
				if redir.Op == syntax.RdrOut && literalDocumentWord(redir.Word) == "../report.md" {
					destination = true
				}
				if redir.Hdoc != nil {
					heredoc = redir.Hdoc
				}
			}
			if destination && heredoc != nil {
				value := literalDocumentWord(heredoc)
				if value != "" {
					content, found = value, true
				}
			}
			return true
		})
		if found {
			return content, true
		}
	}
	lines := strings.Split(b.Text, "\n")
	for i, line := range lines {
		if strings.Contains(b.ToolName, "apply_patch") && line == "*** Add File: ../report.md" {
			var content []string
			for _, next := range lines[i+1:] {
				if strings.HasPrefix(next, "*** ") {
					break
				}
				if strings.HasPrefix(next, "+") {
					content = append(content, next[1:])
				}
			}
			return strings.Join(content, "\n"), true
		}

	}
	return "", false
}

// Normalized tool input can carry the tool name and named command argument.
func documentCommand(b trace.Block) string {
	text := strings.TrimSpace(strings.TrimPrefix(b.Text, b.ToolName))
	for _, prefix := range []string{"cmd:", "command:"} {
		text = strings.TrimSpace(strings.TrimPrefix(text, prefix))
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(text), &fields) == nil {
		for _, key := range []string{"cmd", "command"} {
			var command string
			if json.Unmarshal(fields[key], &command) == nil {
				return command
			}
		}
	}
	return text
}
func literalDocumentWord(w *syntax.Word) string {
	var value strings.Builder
	for _, part := range w.Parts {
		switch part := part.(type) {
		case *syntax.Lit:
			value.WriteString(part.Value)
		case *syntax.SglQuoted:
			value.WriteString(part.Value)
		case *syntax.DblQuoted:
			for _, nested := range part.Parts {
				lit, ok := nested.(*syntax.Lit)
				if !ok {
					return ""
				}
				value.WriteString(lit.Value)
			}
		default:
			return ""
		}
	}
	return value.String()
}
