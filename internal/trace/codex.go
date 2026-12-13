package trace

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/hev/kit/internal/harness"
)

// CodexSource reads Codex CLI rollout transcripts.
type CodexSource struct {
	Root string // ~/.codex/sessions
}

// DefaultCodexRoot is where Codex keeps its date-partitioned rollout JSONL.
func DefaultCodexRoot() string {
	return defaultRoot(harness.Codex)
}

func (s *CodexSource) Describe() string { return "codex rollouts in " + s.Root }

func (s *CodexSource) Units() ([]Unit, error) {
	var units []Unit
	err := filepath.WalkDir(s.Root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".jsonl") {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		units = append(units, Unit{
			Key:       p,
			Signature: fmt.Sprintf("%d-%d", info.Size(), info.ModTime().UnixNano()),
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(units, func(i, j int) bool { return units[i].Key < units[j].Key })
	return units, nil
}

type codexLine struct {
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

type codexTokens struct {
	Input         int64 `json:"input_tokens"`
	Output        int64 `json:"output_tokens"`
	CacheRead     int64 `json:"cached_input_tokens"`
	CacheCreation int64 `json:"cache_write_input_tokens"`
}

type codexPayload struct {
	Type        string          `json:"type"`
	ID          string          `json:"id"`
	CallID      string          `json:"call_id"`
	TurnID      string          `json:"turn_id"`
	Role        string          `json:"role"`
	Message     string          `json:"message"`
	Images      json.RawMessage `json:"images"`
	LocalImages json.RawMessage `json:"local_images"`
	Text        string          `json:"text"`
	Name        string          `json:"name"`
	Arguments   json.RawMessage `json:"arguments"`
	Input       json.RawMessage `json:"input"`
	Output      json.RawMessage `json:"output"`
	Content     json.RawMessage `json:"content"`
	Summary     json.RawMessage `json:"summary"`

	Git *struct {
		Branch        string `json:"branch"`
		RepositoryURL string `json:"repository_url"`
	} `json:"git"`
	SessionID  string `json:"session_id"`
	CWD        string `json:"cwd"`
	CLIVersion string `json:"cli_version"`
	Model      string `json:"model"`
	Effort     string `json:"effort"`
	Info       *struct {
		LastTokenUsage  *codexTokens `json:"last_token_usage"`
		TotalTokenUsage *codexTokens `json:"total_token_usage"`
	} `json:"info"`
}

func (s *CodexSource) Read(u Unit) ([]Turn, error) {
	sourcePath := u.Key
	f, err := os.Open(u.Key)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 64<<20)
	// A live writer can be halfway through its final record. Consume only
	// complete records; the size/mtime signature brings us back after append.
	sc.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		if atEOF && len(data) > 0 && !bytes.ContainsRune(data, '\n') {
			var value json.RawMessage
			if err := json.Unmarshal(data, &value); err != nil && strings.Contains(err.Error(), "unexpected end of JSON input") {
				return len(data), nil, nil
			}
		}
		return bufio.ScanLines(data, atEOF)
	})

	var (
		turns      []Turn
		sessionID  string
		workdir    string
		branch     string
		repoURL    string
		previous   string
		model      string
		effort     string
		requestID  string
		lineNo     int
		pending    int
		cumulative codexTokens
		start      StartContext
	)
	structuredUserIndex := -1
	var structuredTurnID string
	for sc.Scan() {
		lineNo++
		line := sc.Bytes()
		if len(strings.TrimSpace(string(line))) == 0 {
			continue
		}
		var rec codexLine
		if err := json.Unmarshal(line, &rec); err != nil {
			return nil, fmt.Errorf("line %d: %w", lineNo, err)
		}
		var p codexPayload
		if len(rec.Payload) > 0 {
			if err := json.Unmarshal(rec.Payload, &p); err != nil {
				return nil, fmt.Errorf("line %d payload: %w", lineNo, err)
			}
		}
		if rec.Type == "session_meta" {
			sessionID = p.SessionID
			if sessionID == "" {
				sessionID = p.ID
			}
			workdir = p.CWD
			if p.Git != nil {
				branch = p.Git.Branch
				repoURL = p.Git.RepositoryURL
			}
			model = p.Model
			continue
		}
		if rec.Type == "turn_context" {
			if p.CWD != "" {
				workdir = p.CWD
			}
			if p.Model != "" {
				model = p.Model
			}
			effort = p.Effort
			requestID = p.TurnID
			continue
		}
		if rec.Type == "event_msg" && p.Type == "token_count" {
			if p.Info != nil {
				u := p.Info.LastTokenUsage
				if total := p.Info.TotalTokenUsage; total != nil {
					delta := codexTokens{Input: total.Input - cumulative.Input, Output: total.Output - cumulative.Output, CacheRead: total.CacheRead - cumulative.CacheRead, CacheCreation: total.CacheCreation - cumulative.CacheCreation}
					if delta.Input < 0 || delta.Output < 0 || delta.CacheRead < 0 || delta.CacheCreation < 0 {
						// A counter reset, not corruption: a resumed Codex
						// session restarts its running total from zero, so the
						// new total is all usage since the reset. Treat it the
						// way Prometheus treats a counter reset. Rejecting it
						// dropped the whole session from the index.
						delta = *total
					}
					cumulative = *total
					if delta == (codexTokens{}) {
						continue
					}
					u = &delta
				}
				if u != nil {
					if u.Input < u.CacheRead {
						return nil, fmt.Errorf("line %d: cached input exceeds input", lineNo)
					}
					normalized := Usage{Input: u.Input - u.CacheRead, Output: u.Output, CacheRead: u.CacheRead, CacheCreation: u.CacheCreation}
					rid := fmt.Sprintf("%s:usage:%d", sessionID, lineNo)
					if p.Info.TotalTokenUsage == nil && requestID != "" {
						rid = requestID
					}
					found := false
					for i := pending; i < len(turns); i++ {
						if turns[i].Role == "assistant" {
							turns[i].Usage = normalized
							turns[i].RequestID = rid
							found = true
						}
					}
					if !found {
						turns = append(turns, Turn{SessionID: sessionID, TurnUUID: rid, Seq: int64(len(turns)), TS: rec.Timestamp, Role: "assistant", Harness: "codex", Workdir: workdir, SourcePath: sourcePath, Model: model, RequestID: rid, Usage: normalized})
					}
					pending = len(turns)
				}
			}
			continue
		}

		if rec.Type == "response_item" && p.Type == "message" && (p.Role == "developer" || p.Role == "user") {
			codexStartMessage(p.Role, codexText(p.Content), &start)
		}
		role, uuid, blocks := codexBlocks(rec.Type, p)
		if len(blocks) == 0 {
			continue
		}
		// Prefer structured ordering only when the event echoes that
		// message. Adjacent turns can share a timestamp and empty text.
		if rec.Type == "event_msg" && p.Type == "user_message" && structuredUserIndex >= 0 && structuredUserIndex == len(turns)-1 {
			prev := turns[structuredUserIndex]
			idsAgree := structuredTurnID == "" || p.TurnID == "" || structuredTurnID == p.TurnID
			if idsAgree && prev.TS != "" && prev.TS == rec.Timestamp && codexUserText(prev.Blocks) == p.Message &&
				codexSameImages(prev.Blocks, blocks) {
				continue
			}
		}
		if rec.Type == "response_item" && p.Type == "message" && role == "user" {
			structuredUserIndex, structuredTurnID = len(turns), p.TurnID
		}
		if uuid == "" {
			uuid = p.TurnID
		}
		if uuid == "" {
			uuid = fmt.Sprintf("%s:%d", u.Key, lineNo)
		}
		turns = append(turns, Turn{
			SessionID:  sessionID,
			TurnUUID:   uuid,
			ParentUUID: previous,
			Seq:        int64(len(turns)),
			TS:         rec.Timestamp,
			Role:       role,
			Blocks:     blocks,
			Workdir:    workdir,
			Branch:     branch,
			RepoURL:    repoURL,
			Harness:    "codex",
			SourcePath: u.Key,
			Model:      model,
			Effort:     effort,
			RequestID:  requestID,
		})
		previous = uuid
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if start.Source != "" && len(turns) > 0 {
		turns[0].StartContext = &start
	}
	return CaptureSkills(selectParsedRequests(turns)), nil
}

func codexSameImages(a, b []Block) bool {
	digests := func(blocks []Block) []string {
		var out []string
		for _, block := range blocks {
			for _, im := range block.Images {
				if im.SHA256 == "" {
					return nil // an unresolved reference cannot prove an echo
				}
				out = append(out, im.SHA256)
			}
		}
		return out
	}
	first := digests(a)
	return len(first) > 0 && slices.Equal(first, digests(b))
}

func codexUserText(blocks []Block) string {
	var texts []string
	for _, b := range blocks {
		if !b.imageOnly() {
			texts = append(texts, b.Text)
		}
	}
	return strings.Join(texts, "\n")
}

func codexBlocks(recordType string, p codexPayload) (string, string, []Block) {
	switch recordType {
	case "event_msg":
		switch p.Type {
		case "user_message":
			blocks := textBlock(p.Message)
			// An active rollout may end here, without a response_item. Never
			// open local_images paths or fetch an external image reference.
			for _, raw := range []json.RawMessage{p.Images, p.LocalImages} {
				var refs []json.RawMessage
				if json.Unmarshal(raw, &refs) != nil {
					continue
				}
				for _, ref := range refs {
					var src string
					_ = json.Unmarshal(ref, &src)
					blocks = append(blocks, imageBlock(dataURLImage(0, src)))
				}
			}
			return "user", p.TurnID, blocks
		case "agent_message":
			return "assistant", p.TurnID, textBlock(p.Message)
		case "agent_reasoning":
			return "assistant", p.TurnID, typedTextBlock("thinking", p.Text)
		}
	case "response_item":
		switch p.Type {
		case "message":
			if p.Role != "user" && p.Role != "assistant" {
				return "", "", nil
			}
			return p.Role, p.ID, codexMessageBlocks(p.Content)
		case "reasoning":
			return "assistant", p.ID, codexReasoningBlocks(p.Summary)
		case "function_call", "custom_tool_call":
			input := p.Arguments
			if len(input) == 0 {
				input = p.Input
			}
			text := p.Name
			if len(input) > 0 {
				text += " " + codexToolInput(input)
			}
			return "assistant", p.ID, []Block{{Type: "tool_use", Text: text, ToolName: p.Name, ToolUseID: p.CallID}}
		case "function_call_output", "custom_tool_call_output":
			text, images := codexOutput(p.Output)
			blocks := typedToolResult(text, p.CallID)
			if len(blocks) == 1 {
				blocks[0].Images = images
			}
			return "tool", p.ID, blocks
		}
	}
	return "", "", nil
}

func textBlock(s string) []Block { return typedTextBlock("text", s) }

func typedTextBlock(typ, s string) []Block {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return []Block{{Type: typ, Text: s}}
}

func typedToolResult(s, id string) []Block {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return []Block{{Type: "tool_result", Text: s, ToolUseID: id}}
}

func codexMessageBlocks(raw json.RawMessage) []Block {
	var items []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		ImageURL string `json:"image_url"`
	}
	if json.Unmarshal(raw, &items) != nil {
		return textBlock(codexText(raw))
	}
	var blocks []Block
	for _, item := range items {
		if item.Type == "input_image" {
			blocks = append(blocks, imageBlock(dataURLImage(0, item.ImageURL)))
			continue
		}
		if item.Type == "user_instructions" {
			blocks = append(blocks, Block{Type: "text", Text: item.Text, RequestSelected: true})
			continue
		}
		if item.Type == "input_text" || item.Type == "output_text" || item.Type == "text" {
			blocks = append(blocks, textBlock(item.Text)...)
		}
	}
	return blocks
}

func codexReasoningBlocks(raw json.RawMessage) []Block {
	var items []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &items) != nil {
		return typedTextBlock("thinking", codexText(raw))
	}
	var blocks []Block
	for _, item := range items {
		blocks = append(blocks, typedTextBlock("thinking", item.Text)...)
	}
	return blocks
}

func codexText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var items []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &items) == nil {
		var parts []string
		for _, item := range items {
			if item.Text != "" {
				parts = append(parts, item.Text)
			}
		}
		return strings.Join(parts, "\n")
	}
	return compactJSON(raw)
}

// codexOutput is codexText for a tool call's output, which newer Codex writes
// as an array of input_text and input_image items (view_image, browser and
// computer-use screenshots). An output with no image reads exactly as
// codexText does; with images, each marker stands where its image was.
func codexOutput(raw json.RawMessage) (string, []Image) {
	var items []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		ImageURL string `json:"image_url"`
	}
	if json.Unmarshal(raw, &items) != nil {
		return codexText(raw), nil
	}
	var (
		parts         []string
		images        []Image
		firstTextPart int
	)
	for i, item := range items {
		switch {
		case item.Type == "input_image":
			im := dataURLImage(i, item.ImageURL)
			parts, images = appendImagePart(parts, images, im, &firstTextPart)
		case item.Text != "":
			parts = append(parts, item.Text)
		}
	}
	if len(images) == 0 {
		return codexText(raw), nil
	}
	return strings.Join(parts, "\n"), images
}

func compactJSON(raw json.RawMessage) string {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return string(raw)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return string(raw)
	}
	return string(b)
}

// codexToolInput decodes the argument string and preserves string values as
// text. Keeping JSON escapes here hides assignment delimiters from the secret
// detector (and turns a PEM newline into a literal backslash-n).
func codexToolInput(raw json.RawMessage) string {
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return string(raw)
	}
	if encoded, ok := value.(string); ok {
		if json.Unmarshal([]byte(encoded), &value) != nil {
			return encoded
		}
	}
	var render func(any) string
	render = func(v any) string {
		switch v := v.(type) {
		case string:
			return v
		case map[string]any:
			keys := make([]string, 0, len(v))
			for key := range v {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			parts := make([]string, 0, len(keys))
			for _, key := range keys {
				parts = append(parts, key+": "+render(v[key]))
			}
			return strings.Join(parts, "\n")
		case []any:
			parts := make([]string, 0, len(v))
			for _, item := range v {
				parts = append(parts, render(item))
			}
			return strings.Join(parts, "\n")
		default:
			b, _ := json.Marshal(v)
			return string(b)
		}
	}
	return render(value)
}
