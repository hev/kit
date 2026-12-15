package trace

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/hev/kit/internal/cost"
	"github.com/hev/kit/internal/preval"
)

// BlockRow is one whole transcript block in <namespace>-blocks. Text is never
// split here: this namespace is the lossless, ordered read side, while Chunk
// remains the retrieval shape.
type BlockRow struct {
	SkillLoads      SkillLoads `json:"skill_loads,omitempty"`
	ID              string     `json:"id"`
	Text            string     `json:"text"`
	RequestText     string     `json:"request_text,omitempty"`
	RequestSelected bool       `json:"request_selected,omitempty"`
	// Images is metadata only: hash, type, size, dimensions and position.
	// The bytes stay in the capturing host's blob store.
	Images Images `json:"images,omitempty"`

	SessionID     string `json:"session_id"`
	TurnUUID      string `json:"turn_uuid"`
	Seq           int64  `json:"seq"`
	Part          int64  `json:"part,omitempty"`
	Role          string `json:"role"`
	BlockType     string `json:"block_type"`
	ToolUseID     string `json:"tool_use_id,omitempty"`
	AgentID       string `json:"agent_id"`
	ParentAgentID string `json:"parent_agent_id"`

	Start    int64  `json:"start"`
	End      int64  `json:"end"`
	MS       int64  `json:"ms"`
	ToolName string `json:"tool_name,omitempty"`
	OK       bool   `json:"ok"`
	// Tool outcome, on a tool_result row and copied to the tool_use row it
	// answers: Resulted says a result was seen (OK is then !is_error),
	// ExitCode is the reported exit status (absent when none was reported)
	// and ResultBytes the result's size as captured.
	Resulted    bool   `json:"resulted,omitempty"`
	ExitCode    *int64 `json:"exit_code,omitempty"`
	ResultBytes int64  `json:"result_bytes,omitempty"`

	Model               string  `json:"model,omitempty"`
	Effort              string  `json:"effort,omitempty"`
	RequestID           string  `json:"request_id,omitempty"`
	InputTokens         int64   `json:"input_tokens"`
	OutputTokens        int64   `json:"output_tokens"`
	CacheReadTokens     int64   `json:"cache_read_tokens"`
	CacheCreationTokens int64   `json:"cache_creation_tokens"`
	Cost                float64 `json:"cost"`
}

// ToolCounts accepts Layer's JSON string attribute and exposes an object to API clients.
type ToolCounts map[string]int

func (c *ToolCounts) UnmarshalJSON(raw []byte) error {
	if len(raw) > 0 && raw[0] == '"' {
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			return err
		}
		raw = []byte(text)
	}
	type counts ToolCounts
	return json.Unmarshal(raw, (*counts)(c))
}

// UintList and StringList are array attributes that also read back from a
// JSON string, the form they take on a store without array attribute types
// (layer.Capabilities.ArrayAttributes), the way ToolCounts does everywhere.
type UintList []uint64

type StringList []string

func (l *UintList) UnmarshalJSON(raw []byte) error {
	raw, err := unquoted(raw)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, (*[]uint64)(l))
}

func (l *StringList) UnmarshalJSON(raw []byte) error {
	raw, err := unquoted(raw)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, (*[]string)(l))
}

func unquoted(raw []byte) ([]byte, error) {
	if len(raw) == 0 || raw[0] != '"' {
		return raw, nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return nil, err
	}
	if text == "" {
		return []byte("null"), nil
	}
	return []byte(text), nil
}

// SessionRow is the compact trace-list and statistics shape in
// <namespace>-sessions. Summary prefers a harness title and is filled by the
// summaries pass otherwise; FirstPrompt supplies that pass when the local
// transcript has already aged out.
type SessionRow struct {
	Sender      string `json:"sender,omitempty"`
	AuthorID    string `json:"author_id"`
	AuthorName  string `json:"author_name"`
	DispatchTag string `json:"dispatch_tag,omitempty"`
	Order       string `json:"order,omitempty"`
	Issue       string `json:"issue,omitempty"`
	// ContextDigest is the dispatch context bundle the worker session was
	// given at launch (see dispatch.ContextAttribution); empty otherwise.
	ContextDigest string `json:"context_digest,omitempty"`
	// TraceID is the ask-rooted trace a dispatch worker session belongs to;
	// ParentSpanID is the run attempt (or validation run) span that launched
	// it. Both are empty for sessions with no recorded trace context.
	TraceID      string `json:"trace_id,omitempty"`
	ParentSpanID string `json:"parent_span_id,omitempty"`
	// MissingAttributes retains absence/null for dashboard predicates. A missing
	// numeric attribute must not become a matching zero after JSON decoding.
	// Programmatically constructed rows retain their ordinary zero values.
	MissingAttributes map[string]bool `json:"-"`
	SessionOutcomes
	Workdir           string     `json:"workdir"`
	Commits           StringList `json:"commits"`
	PR                string     `json:"pr"`
	ToolCounts        ToolCounts `json:"tool_counts"`
	ID                string     `json:"id"`
	SessionID         string     `json:"session_id"`
	Summary           string     `json:"summary"`
	SummaryBackfilled bool       `json:"summary_backfilled,omitempty"`
	SummaryReason     string     `json:"summary_reason,omitempty"`
	FirstPrompt       string     `json:"first_prompt"`
	FirstPromptShort  string     `json:"first_prompt_short"`
	Harness           string     `json:"harness"`
	Model             string     `json:"model"`
	RepoURL           string     `json:"repo_url"`
	Branch            string     `json:"branch"`
	Host              string     `json:"host"`
	Start             int64      `json:"start"`
	End               int64      `json:"end"`
	WallMS            int64      `json:"wall_ms"`
	APIMS             int64      `json:"api_ms"`
	IdleMS            int64      `json:"idle_ms"`
	PromptTS          UintList   `json:"prompt_ts"`
	Skills            StringList `json:"skills"`
	ToolNames         StringList `json:"tool_names"`
	TotalTokens       int64      `json:"total_tokens"`
	PromptCount       int64      `json:"prompt_count"`
	ToolCount         int64      `json:"tool_count"`
	RequestCount      int64      `json:"request_count"`

	InputTokens         int64   `json:"input_tokens"`
	OutputTokens        int64   `json:"output_tokens"`
	CacheReadTokens     int64   `json:"cache_read_tokens"`
	CacheCreationTokens int64   `json:"cache_creation_tokens"`
	Cost                float64 `json:"cost"`
	HasSubagents        bool    `json:"has_subagents"`
	// RatesUnknown marks a session whose Cost leaves out or approximates a
	// request with no dated list rate. It is negative so stored rows that
	// predate it decode as known, which is what they claimed.
	RatesUnknown bool `json:"rates_unknown,omitempty"`

	// Capture facts for hev traces stats; present when CaptureVersion >= 1.
	CaptureVersion int64 `json:"capture_version,omitempty"`
	// StartContext is what the session was given at start (sizes and
	// hashes only) and StartContextBytes its instruction plus skill bytes.
	StartContext      *StartContext `json:"start_context,omitempty"`
	StartContextBytes int64         `json:"start_context_bytes,omitempty"`
	// ToolResults counts tool calls that got a result, ToolErrors those
	// whose result was an error.
	ToolResults int64 `json:"tool_results,omitempty"`
	ToolErrors  int64 `json:"tool_errors,omitempty"`
	// ToolsBeforeEdit is how many tool calls came before the first edit or
	// commit; -1 when the session made none.
	ToolsBeforeEdit int64 `json:"tools_before_edit,omitempty"`
	// CommandCounts counts kit commands run through shell tools, by
	// CommandKeys key, and under UnknownCommandKey the code-mode
	// exec_command calls whose command was not a literal at the call site
	// (counted in no other key).
	CommandCounts ToolCounts `json:"command_counts,omitempty"`
	// SkillLoads is each skill's first load in the session, with how it was
	// loaded; the block rows keep every load.
	SkillLoads SkillLoads `json:"skill_loads,omitempty"`

	Evaluation *preval.Evaluation `json:"evaluation,omitempty"`
}

// Blocks converts turns to stable, globally ordered whole-block rows. A tool
// result closes the matching tool-use span without being folded into it: both
// rows remain present, so sorting by Seq reconstructs the transcript exactly.
func Blocks(turns []Turn) []BlockRow {
	var rows []BlockRow
	openTools := map[string]int{}
	var previousTS int64
	for _, turn := range turns {
		ts := timestampMS(turn.TS)
		start := ts
		if turn.Role == "assistant" && previousTS != 0 {
			start = previousTS
		}
		for blockIndex, block := range turn.Blocks {
			row := BlockRow{
				SkillLoads: block.SkillLoads, Images: block.Images, Text: block.Text, RequestText: block.RequestText, RequestSelected: block.RequestSelected, SessionID: turn.SessionID, TurnUUID: turn.TurnUUID,
				Seq: int64(len(rows)), Role: turn.Role, BlockType: block.Type,
				ToolUseID: block.ToolUseID, AgentID: turn.AgentID,
				ParentAgentID: turn.ParentAgentID, Start: start, End: ts,
				ToolName: block.ToolName, OK: !block.IsError,
				Model: turn.Model, Effort: turn.Effort, RequestID: turn.RequestID,
				InputTokens: turn.Usage.Input, OutputTokens: turn.Usage.Output,
				CacheReadTokens:     turn.Usage.CacheRead,
				CacheCreationTokens: turn.Usage.CacheCreation,
				Cost:                blockCost(turn),
			}
			if block.Type == "tool_use" || block.Type == "tool_result" {
				row.Start = ts
				row.End = ts
			}
			if block.Type == "tool_result" {
				row.Resulted = true
				row.ResultBytes = block.ResultBytes
				if block.ExitCode != nil {
					code := int64(*block.ExitCode)
					row.ExitCode = &code
				}
			}
			if row.End >= row.Start {
				row.MS = row.End - row.Start
			}
			row.ID = readID(turn.SessionID, turn.TurnUUID, block.Type, blockIndex, block.Text)
			rows = append(rows, row)
			if block.Type == "tool_use" && block.ToolUseID != "" {
				openTools[block.ToolUseID] = len(rows) - 1
			}
			if block.Type == "tool_result" && block.ToolUseID != "" {
				if i, ok := openTools[block.ToolUseID]; ok {
					rows[i].End = ts
					if ts >= rows[i].Start {
						rows[i].MS = ts - rows[i].Start
					}
					rows[i].OK = !block.IsError
					rows[i].Resulted = true
					rows[i].ResultBytes = row.ResultBytes
					rows[i].ExitCode = row.ExitCode
					delete(openTools, block.ToolUseID)
				}
			}
		}
		if ts != 0 {
			previousTS = ts
		}
	}
	return rows
}

// Sessions aggregates turns by session id. repoURL is kept outside the parser
// because resolving a git remote is index-time environment work, not parsing.
func Sessions(turns []Turn, repoURL func(workdir string) string, host string) []SessionRow {
	groups := map[string][]Turn{}
	for _, turn := range turns {
		if turn.SessionID != "" {
			groups[turn.SessionID] = append(groups[turn.SessionID], turn)
		}
	}
	ids := make([]string, 0, len(groups))
	for id := range groups {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	out := make([]SessionRow, 0, len(ids))
	for _, id := range ids {
		rows := groups[id]
		s := SessionRow{Skills: skillNames(rows), ID: id, SessionID: id, Host: host, PromptTS: []uint64{}, ToolNames: []string{}}
		sessionToolFacts(rows, &s)
		toolNames := map[string]bool{}
		counts := ToolCounts{}
		requests := map[string]Turn{}
		modelTokens := map[string]int64{}
		var previous int64
		for _, turn := range rows {
			if s.Summary == "" && strings.TrimSpace(turn.Summary) != "" {
				s.Summary = strings.TrimSpace(turn.Summary)
			}
			ts := timestampMS(turn.TS)
			if ts != 0 && (s.Start == 0 || ts < s.Start) {
				s.Start = ts
			}
			if ts > s.End {
				s.End = ts
			}
			if s.Harness == "" {
				s.Harness = turn.Harness
			}
			if turn.Workdir != "" {
				s.Workdir = turn.Workdir
			}
			if turn.Branch != "" {
				s.Branch = turn.Branch
			}
			if s.RepoURL == "" {
				s.RepoURL = turn.RepoURL
			}
			if s.RepoURL == "" && repoURL != nil {
				s.RepoURL = repoURL(turn.Workdir)
			}
			if turn.AgentID != "" || turn.IsSidechain {
				s.HasSubagents = true
			}

			hasPrompt := false
			for _, block := range turn.Blocks {
				switch block.Type {
				case "tool_use":
					s.ToolCount++
					if block.ToolName != "" {
						toolNames[block.ToolName] = true
						counts[block.ToolName]++
					}
				case "text":
					if turn.Role == "user" && strings.TrimSpace(block.Text) != "" {
						hasPrompt = true
						if s.FirstPrompt == "" && !block.imageOnly() {
							s.FirstPrompt = RequestText(block.Text)
							if block.RequestSelected {
								s.FirstPrompt = block.RequestText
							}
							s.FirstPromptShort = ShortPrompt(s.FirstPrompt)
						}
					}
				}
			}
			if hasPrompt {
				s.PromptCount++
				if ts > 0 {
					s.PromptTS = append(s.PromptTS, uint64(ts))
				}
				if previous != 0 && ts >= previous {
					s.IdleMS += ts - previous
				}
			}
			if turn.Role == "assistant" || (turn.Harness == "pi" && turn.RequestID != "") {
				rid := turn.RequestID
				if rid == "" {
					rid = turn.TurnUUID
				}
				old, found := requests[rid]
				if !found || turn.Usage.Output >= old.Usage.Output {
					requests[rid] = turn
				}
			}
			if ts != 0 {
				previous = ts
			}
		}
		for _, turn := range requests {
			s.RequestCount++
			s.InputTokens += turn.Usage.Input
			s.OutputTokens += turn.Usage.Output
			s.CacheReadTokens += turn.Usage.CacheRead
			s.CacheCreationTokens += turn.Usage.CacheCreation
			usd, known := turnCost(turn)
			s.Cost += usd
			if !known {
				s.RatesUnknown = true
			}
			modelTokens[turn.Model] += turn.Usage.Input + turn.Usage.Output + turn.Usage.CacheRead + turn.Usage.CacheCreation
		}
		for model, tokens := range modelTokens {
			if s.Model == "" || tokens > modelTokens[s.Model] {
				s.Model = model
			}
		}
		if s.FirstPrompt == "" {
			s.FirstPrompt = SummarySource("", Blocks(rows))
			s.FirstPromptShort = ShortPrompt(s.FirstPrompt)
		}
		blocks := Blocks(rows)
		for _, block := range blocks {
			if block.Role == "assistant" && block.MS > 0 {
				// Only one block per request contributes time.
				rid := block.RequestID
				if rid == "" {
					rid = block.TurnUUID
				}
				if _, ok := requests[rid]; ok {
					s.APIMS += block.MS
					delete(requests, rid)
				}
			}
		}
		if s.End >= s.Start {
			s.WallMS = s.End - s.Start
		}
		s.TotalTokens = s.InputTokens + s.OutputTokens + s.CacheReadTokens + s.CacheCreationTokens
		for name := range toolNames {
			s.ToolNames = append(s.ToolNames, name)
		}
		sort.Strings(s.ToolNames)
		names := append([]string{}, s.ToolNames...)
		sort.Slice(names, func(i, j int) bool {
			if counts[names[i]] == counts[names[j]] {
				return names[i] < names[j]
			}
			return counts[names[i]] > counts[names[j]]
		})
		s.ToolCounts = ToolCounts{}
		for _, name := range names[:min(6, len(names))] {
			s.ToolCounts[name] = counts[name]
		}
		sort.Slice(s.PromptTS, func(i, j int) bool { return s.PromptTS[i] < s.PromptTS[j] })
		out = append(out, s)
	}
	return out
}

func timestampMS(s string) int64 {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return 0
	}
	return t.UnixMilli()
}

func readID(parts ...any) string {
	h := sha256.New()
	for _, p := range parts {
		switch v := p.(type) {
		case string:
			h.Write([]byte(v))
		case int:
			h.Write([]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
		}
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// requestCost prices one request at the embedded prices.toml list rate in
// effect on its date. known is false when no row prices the model (the request
// counts as $0, never as a stand-in model) or when the rate is approximate: an
// undated request, one before the model's first dated row, or a category the
// row does not price.
func requestCost(model, ts string, u Usage) (usd float64, known bool) {
	if u == (Usage{}) {
		return 0, true
	}
	rates, err := cost.DefaultRates()
	if err != nil {
		return 0, false
	}
	date := ""
	if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
		date = t.UTC().Format("2006-01-02")
	}
	rate, dated := cost.LookupRate(rates, model, date)
	if rate == nil {
		return 0, false
	}
	usd, ok := rate.USD(cost.Usage{Input: u.Input, Cached: u.CacheRead, Creation: u.CacheCreation, Output: u.Output}, true)
	return usd, ok && dated
}

// ShortPrompt bounds previews by Unicode characters, never splitting UTF-8.
func ShortPrompt(s string) string {
	chars := 0
	for i := range s {
		if chars == 600 {
			return s[:i]
		}
		chars++
	}
	return s
}

// turnCost prices a request. PI always supplies native cost, including
// explicitly free synthetic calls. OpenCode prices from its own catalog; its
// explicit cost: 0 (a free model) stays free, and only a missing cost falls
// back to list rates.
func turnCost(t Turn) (usd float64, known bool) {
	if t.Harness == "pi" {
		return t.Cost, true
	}
	if t.Harness == "opencode" && (t.NativeCost || t.Cost > 0) {
		return t.Cost, true
	}
	return requestCost(t.Model, t.TS, t.Usage)
}

func blockCost(t Turn) float64 {
	usd, _ := turnCost(t)
	return usd
}

// RatesKnown reports whether every priced request had a dated list rate or a
// harness-native cost.
func (r SessionRow) RatesKnown() bool { return !r.RatesUnknown }

// MissingSummaryReason distinguishes absent evidence from pending generation.
func (r SessionRow) MissingSummaryReason() string {
	if strings.TrimSpace(r.Summary) != "" {
		return ""
	}
	if r.SummaryReason != "" {
		return r.SummaryReason
	}
	return "Summary has not been generated; summary repair is pending"
}
