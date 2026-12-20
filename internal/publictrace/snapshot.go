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

	"github.com/hev/kit/internal/redact"
	"github.com/hev/kit/internal/trace"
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
	Author                        Author
	IncludeContext, IncludeImages bool
}

// A spaced display name must have capitalized continuation words and an
// immediate separator. This avoids swallowing prose or a subsequent path.
var home = regexp.MustCompile(`(?i:/(?:Users|home)/|[A-Z]:[\\/]+Users[\\/]+)(?:[^/\\\s"'<>]+(?: [A-Z][^/\\\s"'<>]*)+[/\\]|[^/\\\s"'<>]+)`)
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
	clean := func(v string) string {
		if !s.Redaction.ImagesIncluded {
			v = imageMarker.ReplaceAllString(v, "[image omitted]")
		}
		for _, in := range inputs {
			workdirs := []string{in.Row.Workdir}
			for _, t := range in.Turns {
				workdirs = append(workdirs, t.Workdir)
			}
			for _, workdir := range workdirs {
				if w := strings.TrimRight(workdir, "/\\"); w != "" {
					v = strings.ReplaceAll(v, w+"/", "")
					v = strings.ReplaceAll(v, w+`\`, "")
					v = strings.ReplaceAll(v, w, "~")
				}
			}
			for _, id := range []string{in.Row.SessionID} {
				if len(id) >= 8 {
					v = strings.ReplaceAll(v, id, "[private]")
				}
			}
			if in.Row.Host != "" {
				v = regexp.MustCompile(`(?i)\b`+regexp.QuoteMeta(in.Row.Host)+`\b`).ReplaceAllString(v, "[private host]")
			}
		}
		v = home.ReplaceAllStringFunc(v, func(path string) string {
			if strings.HasSuffix(path, "/") {
				return "~/"
			}
			if strings.HasSuffix(path, `\`) {
				return `~\`
			}
			return "~"
		})
		for _, p := range []string{"~/.hev", "~/.claude", "~/.codex"} {
			v = strings.ReplaceAll(v, p, "~")
		}
		v = privateNet.ReplaceAllString(v, "[private network]")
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
				// Public IDs are generated by Build, never copied from the archive.
				if v.Type() == reflect.TypeOf(Session{}) && (name == "ID" || name == "Parent") {
					continue
				}
				if name != "Redaction" {
					walk(v.Field(i))
				}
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
