package serve

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	tracearchive "github.com/hev/kit/internal/archive"

	"html"
	"net/http"
	"net/url"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hev/kit/internal/blob"
	"github.com/hev/kit/internal/cost"
	"github.com/hev/kit/internal/layer"
	"github.com/hev/kit/internal/trace"
)

//go:embed template.html
var pageTemplate string

// Reader is the archive's read side the dashboard needs at minimum; it
// discovers search, phrase search and evaluations on it (archive.Searcher,
// archive.Evals) and uses them when present.
type Reader = tracearchive.Reader

type Link struct{ Label, Href string }

type Server struct {
	workspace     *Workspace
	links         []Link
	reviewEnabled bool
	reader        Reader
	// images is this host's blob store for transcript images; nil shows
	// every image as a marker naming the host that captured it.
	images        *blob.Store
	imageReader   func(context.Context, string) ([]byte, error)
	imageURLs     bool
	factoryConfig *FactoryConfig
	// board feeds the Board tab; nil hides it (hosted wrappers).
	board *Board
	// tabs are a wrapper's own navigation entries after Traces and Board.
	tabs []Tab
	// Shared across requests; timing and eval snapshots must not reset it.
	baselines *baselineCache
	// Shared across requests: the newest row per session for value pickers.
	archive *archiveCache
	// Snapshots below belong to one HTTP request, never the shared server.
	allRows    []trace.SessionRow
	evalRows   []layer.EvalRow
	evalLoaded bool
}

func New(reader Reader) *Server {
	s := &Server{reader: reader, baselines: &baselineCache{}, archive: &archiveCache{ttl: DefaultCacheTTL}}
	s.archive.src = s
	if src, ok := reader.(evalSource); ok {
		s.baselines.reader = src
	}
	return s
}

// WithCacheTTL sets how long the archive answers value pickers before it is
// revalidated against Layer. Zero or less sends every picker to the store.
func (s *Server) WithCacheTTL(ttl time.Duration) *Server {
	s.archive.ttl = ttl
	return s
}

// WithImages serves transcript images from this host's blob store and shows
// them inline in the session view.
func (s *Server) WithImages(store *blob.Store) *Server { s.images = store; return s }

// WithImageReader enables scoped previews without fetching bytes while
// building the session. A wrapper may serve the same path itself.
func (s *Server) WithImageReader(read func(context.Context, string) ([]byte, error), urls bool) *Server {
	s.imageReader, s.imageURLs = read, urls || read != nil
	return s
}

func (s *Server) image(w http.ResponseWriter, r *http.Request) {
	hash := r.PathValue("sha256")
	w.Header().Set("Cache-Control", "private, no-store")
	if !blob.ValidHash(hash) {
		http.NotFound(w, r)
		return
	}
	var b []byte
	var m blob.Meta
	var err error
	switch {
	case s.imageReader != nil:
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		b, err = s.imageReader(ctx, hash)
		if err == nil {
			m, err = blob.New("", 0).Check(b)
		}
	case s.images != nil:
		b, m, err = s.images.Get(hash)
	}
	if err != nil || m.SHA256 != hash {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Content-Type", m.Type)
	h.Set("X-Content-Type-Options", "nosniff")

	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	h.Set("ETag", `"`+m.SHA256+`"`)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(b))
}

// imageLocal reports whether this host holds an image's bytes.
func (s *Server) imageLocal(h string) bool {
	if s.imageURLs {
		return blob.ValidHash(h)
	}
	if s.images == nil || !blob.ValidHash(h) {
		return false
	}
	fi, err := os.Stat(s.images.Path(h))
	return err == nil && fi.Mode().IsRegular()
}

// imageViews describes a block's images for the page: inline when the bytes
// are on this host, otherwise a marker naming the host that captured them.
func imageViews(row trace.BlockRow, host string, local func(string) bool) []map[string]any {
	return imageViewsAt(row, host, local, 0)
}

// JS string positions count UTF-16 code units. Calculate them per original
// block, before prompt text from several blocks is joined for display.
func utf16Len(text string) int {
	n := 0
	for _, r := range text {
		n++
		if r > 0xffff {
			n++
		}
	}
	return n
}

func imageViewsAt(row trace.BlockRow, host string, local func(string) bool, offset int) []map[string]any {
	out := make([]map[string]any, 0, len(row.Images))
	from := 0
	for _, im := range row.Images {
		v := map[string]any{"seq": row.Seq, "block_id": row.ID, "turn_uuid": row.TurnUUID, "role": row.Role, "block_type": row.BlockType, "tool_name": row.ToolName, "index": im.Index, "sha256": im.SHA256, "type": im.Type, "width": im.Width, "height": im.Height,
			"size": im.Size, "skipped": im.Skipped, "marker": im.Marker(), "host": host, "local": false}
		at := im.MarkerIndex(row.Text, from)
		v["marker_offset"] = -1
		if at >= 0 {
			offset += utf16Len(row.Text[from:at])
			v["marker_offset"] = offset
			marker := im.Marker()
			offset += utf16Len(marker)
			from = at + len(marker)
		}
		if im.Stored() && local != nil && local(im.SHA256) {
			v["local"] = true
			v["url"] = "/api/image/" + im.SHA256
		}
		out = append(out, v)
	}
	return out
}

// WithReviewEnabled exposes the navigation link for configured hosted wrappers.
func (s *Server) WithLinks(links []Link) *Server { s.links = append([]Link(nil), links...); return s }

func (s *Server) WithReviewEnabled(enabled bool) *Server { s.reviewEnabled = enabled; return s }

// Warm fills the picker archive in the background, so the first filter a
// visitor opens counts from memory.
func (s *Server) Warm() *Server {
	s.archive.warm()
	return s
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	for pattern, handler := range map[string]func(*Server, http.ResponseWriter, *http.Request){
		"GET /{$}": (*Server).page, "GET /api/sessions": (*Server).sessions,
		"GET /api/session/{id}": (*Server).session, "GET /api/stats": (*Server).stats,
		"GET /api/search": (*Server).search, "GET /api/factory": (*Server).factory,
		"GET /api/values": (*Server).values, "GET /api/image/{sha256}": (*Server).image,
		"GET /api/board/{path...}": (*Server).boardAPI,
	} {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			request := &Server{links: s.links, reviewEnabled: s.reviewEnabled, reader: s.reader, images: s.images, imageReader: s.imageReader, imageURLs: s.imageURLs, baselines: s.baselines, archive: s.archive, factoryConfig: s.factoryConfig, board: s.board, tabs: s.tabs, workspace: s.workspace}
			timing := &layer.Timing{}
			if c, ok := s.reader.(*layer.Client); ok {
				request.reader = c.WithContext(r.Context()).WithTiming(timing)
			}
			handler(request, &timedWriter{ResponseWriter: w, timing: timing}, r)
		})
	}
	mux.Handle("GET /ui/", uiHandler())
	s.workspaceRoutes(mux)
	return compressResponses(s.protectWorkspace(mux))
}

type timedWriter struct {
	http.ResponseWriter
	timing *layer.Timing
}

func addTiming(w http.ResponseWriter, value any) {
	if tw, ok := w.(*timedWriter); ok {
		w.Header().Set("Server-Timing", fmt.Sprintf("layer;dur=%.3f", tw.timing.LayerMS))
		if m, ok := value.(map[string]any); ok {
			m["timing"] = tw.timing
		}
	}
}

func (s *Server) listRows(filter any) ([]trace.SessionRow, error) {
	if reader, ok := s.reader.(interface {
		ListSlimSessionRows(int, any) ([]trace.SessionRow, error)
	}); ok {
		return reader.ListSlimSessionRows(-1, filter)
	}
	return s.reader.ListSessionRows(-1, filter)
}

func windowFilter(raw string, now time.Time) (any, string, error) {
	if raw == "" {
		raw = "30d"
	}
	if raw == "all" {
		return nil, raw, nil
	}
	days, err := strconv.Atoi(strings.TrimSuffix(raw, "d"))
	if err != nil || !strings.HasSuffix(raw, "d") || (days != 7 && days != 30 && days != 90) {
		return nil, "", fmt.Errorf("window must be 7d, 30d, 90d, or all")
	}
	return []any{"end", "Gte", now.AddDate(0, 0, -days).UnixMilli()}, strconv.Itoa(days) + "d", nil
}

func (s *Server) rows(r *http.Request) ([]trace.SessionRow, string, error) {
	q := r.URL.Query()
	if !notPoorOnly(q) {
		return s.matchingRows(r)
	}
	// "Not poor" means no poor grade, which includes traces never graded. Joining
	// on eval rows would keep only graded traces, so exclude the poor ones instead.
	q.Del("poor")
	scoped := r.Clone(r.Context())
	scoped.URL.RawQuery = q.Encode()
	rows, window, err := s.matchingRows(scoped)
	if err != nil {
		return nil, "", err
	}
	poor, err := s.evals(url.Values{"poor": {"true"}})
	if err != nil {
		return nil, "", err
	}
	drop := map[string]bool{}
	for _, e := range poor {
		drop[e.SessionID] = true
	}
	kept := make([]trace.SessionRow, 0, len(rows))
	for _, row := range rows {
		if !drop[row.ID] {
			kept = append(kept, row)
		}
	}
	return kept, window, nil
}

// notPoorOnly reports a poor=false filter with no other grade predicate. Role,
// instance and mark ceilings describe a grade, so with any of them present the
// trace must have one and the ordinary eval join is right.
func notPoorOnly(q url.Values) bool {
	if v, err := strconv.ParseBool(q.Get("poor")); err != nil || v {
		return false
	}
	for key := range q {
		if key == "role" || key == "instance" || (strings.HasPrefix(key, "mark_") && strings.HasSuffix(key, "_max")) {
			return false
		}
	}
	return true
}

func (s *Server) matchingRows(r *http.Request) ([]trace.SessionRow, string, error) {
	if _, err := localRows(nil, r.URL.Query()); err != nil {
		return nil, "", err
	}
	// Resolve legacy row identity before applying mutable predicates. Otherwise
	// an old low-cost row could match while the latest state is over the ceiling.
	// Skill predicates run locally too, including stores that encode lists as
	// JSON strings and archives whose schema predates skills.
	backendQuery := r.URL.Query()
	backendQuery.Del("skill")
	prefilter, _, err := sessionFilter(backendQuery, nil)
	if err != nil {
		return nil, "", err
	}
	preeval, err := evalFilter(r.URL.Query())
	if err != nil {
		return nil, "", err
	}
	list := s.listRows
	if prefilter != nil || preeval != nil {
		if reader, ok := s.reader.(interface {
			ListSessionIndexRows(int, any) ([]trace.SessionRow, error)
		}); ok {
			list = func(filter any) ([]trace.SessionRow, error) { return reader.ListSessionIndexRows(-1, filter) }
		}
	}
	// The archive grade snapshot is independent of session identity. Fetch it
	// alongside the index, then join before any grade filtering or response.
	var evalDone chan struct{}
	var evalRows []layer.EvalRow
	var evalErr error
	if reader, ok := s.reader.(*layer.Client); ok && !s.oss() && (r.URL.Path == "/api/sessions" || r.URL.Path == "/api/search") {
		evalDone = make(chan struct{})
		go func() {
			defer close(evalDone)
			evalRows, evalErr = reader.ListEvalMarks(nil)
		}()
	}
	// Predicates that do not need project-name or grade resolution can run in
	// Layer while the identity scan is in flight. Intersect by newest row ID
	// afterwards: a matching legacy row must never resurrect a stale session.
	var rowsDone chan struct{}
	var candidates []trace.SessionRow
	var candidatesErr error
	if _, ok := s.reader.(*layer.Client); ok && prefilter != nil && preeval == nil && len(r.URL.Query()["project"]) == 0 && len(r.URL.Query()["exclude_project"]) == 0 {
		rowsDone = make(chan struct{})
		go func() {
			defer close(rowsDone)
			candidates, candidatesErr = s.listRows(prefilter)
		}()
	}
	all, err := list(nil)
	if rowsDone != nil {
		<-rowsDone
		if err == nil {
			err = candidatesErr
		}
	}
	if evalDone != nil {
		<-evalDone
		if evalErr != nil {
			return nil, "", evalErr
		}
		s.evalRows, s.evalLoaded = evalRows, true
	}
	if err != nil {
		return nil, "", err
	}
	if err := validateSessionIdentities(all); err != nil {
		return nil, "", err
	}
	latest := latestSessions(all)
	s.allRows = latest
	filter, window, err := sessionFilter(backendQuery, latest)
	if err != nil {
		return nil, "", err
	}
	ef, err := evalFilter(r.URL.Query())
	if err != nil {
		return nil, "", err
	}
	if ef != nil {
		evals, err := s.evals(r.URL.Query())
		if err != nil {
			return nil, "", err
		}
		ids := []string{}
		for _, e := range evals {
			ids = append(ids, e.SessionID)
		}
		if len(ids) == 0 {
			return []trace.SessionRow{}, window, nil
		}
		filter = layer.And(filter, []any{"session_id", "In", ids})
	}
	if filter == nil {
		filtered, err := localRows(latest, r.URL.Query())
		return filtered, window, err
	}
	if rowsDone != nil {
		ids := make(map[string]bool, len(latest))
		for _, row := range latest {
			ids[row.ID] = true
		}
		rows := make([]trace.SessionRow, 0, len(candidates))
		for _, row := range candidates {
			if ids[row.ID] {
				rows = append(rows, row)
			}
		}
		filtered, err := localRows(latestSessions(rows), r.URL.Query())
		return filtered, window, err
	}
	rows := []trace.SessionRow{}
	for start := 0; start < len(latest); start += 10000 {
		ids := []string{}
		for _, row := range latest[start:min(start+10000, len(latest))] {
			ids = append(ids, row.ID)
		}
		batch, err := s.listRows(layer.And(filter, []any{"id", "In", ids}))
		if err != nil {
			return nil, "", err
		}
		rows = append(rows, batch...)
	}
	filtered, err := localRows(latestSessions(rows), r.URL.Query())
	return filtered, window, err
}

func (s *Server) sessions(w http.ResponseWriter, r *http.Request) {
	rows, window, err := s.dashboardRows(r, false)
	if err == nil {
		rows, err = s.filterEvalRows(rows, r.URL.Query())
	}
	if err != nil {
		writeError(w, err, http.StatusBadRequest)
		return
	}
	out, err := s.joinedCorpus(rows)
	if err != nil {
		writeError(w, err, 502)
		return
	}
	fc, err := s.archiveFacets()
	if err != nil {
		writeError(w, err, 502)
		return
	}
	response := map[string]any{"window": window, "sessions": out, "facets": fc}
	if r.URL.Query().Get("include_stats") == "true" {
		loc, err := promptLocation(r.URL.Query())
		if err != nil {
			writeError(w, err, 400)
			return
		}
		response["stats"] = compactStats(rows, window, loc, time.Now())
	}
	writeJSON(w, response)
}

func (s *Server) stats(w http.ResponseWriter, r *http.Request) {
	rows, window, err := s.dashboardRows(r, true)
	if err == nil {
		rows, err = s.filterEvalRows(rows, r.URL.Query())
	}
	if err != nil {
		writeError(w, err, http.StatusBadRequest)
		return
	}
	loc, err := promptLocation(r.URL.Query())
	if err != nil {
		writeError(w, err, 400)
		return
	}
	fc, err := s.archiveFacets()
	if err != nil {
		writeError(w, err, 502)
		return
	}
	response := compactStats(rows, window, loc, time.Now())
	response["facets"] = fc
	writeJSON(w, response)
}

func (s *Server) session(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	row, blocks, err := s.loadSession(id)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, errNotFound) {
			status = http.StatusNotFound
		}
		writeError(w, err, status)
		return
	}
	data, err := s.sessionData(row, blocks)
	if err != nil {
		writeError(w, err, 502)
		return
	}
	writeJSON(w, data)
}

var errNotFound = errors.New("session not found")

func (s *Server) loadSession(id string) (trace.SessionRow, []trace.BlockRow, error) {
	rows, err := s.reader.ListSessionRows(-1, []any{"session_id", "Eq", id})
	if err != nil {
		return trace.SessionRow{}, nil, err
	}
	if len(rows) == 0 {
		return trace.SessionRow{}, nil, errNotFound
	}
	blocks, err := s.reader.ListBlockRows(id)
	return latestSessions(rows)[0], blocks, err
}

func (s *Server) page(w http.ResponseWriter, r *http.Request) {
	now := time.Now().UTC()
	payload, _ := json.Marshal(map[string]any{"facets": map[string]any{}, "session": emptySession(), "corpus": []any{}, "rates": displayRates(now), "generated": now.Format(time.RFC3339), "days": 30, "storage": s.storage(), "board": s.boardPage(), "tier": s.workspaceTier()})
	body := strings.Replace(pageTemplate, "/*__DATA__*/null", string(payload), 1)
	if s.workspace != nil {
		body = strings.Replace(body, "<!--__WORKSPACE__-->", s.sidebar(r.URL.Path), 1)
		const start, end = "<!--__LEGACY_NAV_START__-->", "<!--__LEGACY_NAV_END__-->"
		if first, last := strings.Index(body, start), strings.Index(body, end); first >= 0 && last > first {
			body = body[:first] + body[last+len(end):]
		}
	}
	link := ""
	if s.reviewEnabled {
		link = `<a href="/review">label review</a>`
	}
	for _, extra := range s.links {
		if strings.HasPrefix(extra.Href, "/") && !strings.HasPrefix(extra.Href, "//") && !strings.Contains(extra.Href, "\\") {
			link += `<a href="` + html.EscapeString(extra.Href) + `">` + html.EscapeString(extra.Label) + `</a>`
		}
	}
	body = strings.Replace(body, "<!--__REVIEW_LINK__-->", link, 1)
	body = strings.Replace(body, "<!--__TABS__-->", s.tabsHTML(), 1)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	addTiming(w, nil)
	_, _ = w.Write([]byte(body))
}

// storage tells the page where the archive is and what its search can do.
// With no Layer key it is the file archive: search is grep, matching words,
// not meaning.
func (s *Server) storage() map[string]any {
	c, ok := s.reader.(interface{ SearchCaps() layer.SearchCaps })
	if ok && c.SearchCaps().Lexical {
		return map[string]any{"mode": "filesystem", "search": "lexical", "engine": c.SearchCaps().Engine, "evals": c.SearchCaps().Evals,
			"note": "Traces are kept in files on this host (Starter Kit, no hev layer key). Search is grep: a session matches when it contains every word you type, so use the exact words you expect. Search by meaning needs a hev layer key."}
	}
	return map[string]any{"mode": "layer", "search": "hybrid", "evals": true}
}

func corpus(rows []trace.SessionRow) []map[string]any {
	out := make([]map[string]any, 0, len(rows))
	for _, r := range latestSessions(rows) {
		project := projectName(r.RepoURL)
		usage := map[string]int64{"input": r.InputTokens, "output": r.OutputTokens, "cache_read": r.CacheReadTokens, "cache_write": r.CacheCreationTokens}
		session := map[string]any{"id": r.SessionID, "summary": strings.TrimSpace(r.Summary), "first_prompt_short": r.FirstPromptShort,
			"skills": nonNil(r.Skills), "tool_counts": r.ToolCounts, "summary_backfilled": r.SummaryBackfilled && strings.TrimSpace(r.Summary) != "", "summary_reason": r.MissingSummaryReason(), "harness": r.Harness, "model": r.Model, "repo_url": r.RepoURL, "project": project,
			"branch": r.Branch, "host": r.Host, "author_id": r.AuthorID, "author_name": r.AuthorName, "start": r.Start, "end": r.End, "wall_ms": r.WallMS, "api_ms": r.APIMS,
			"prompts": r.PromptCount, "total_tokens": r.TotalTokens, "tools": r.ToolCount, "requests": r.RequestCount,
			"usage_by_model": map[string]any{r.Model: usage}, "cost": r.Cost, "has_subagents": r.HasSubagents}
		if r.Order != "" {
			session["order"] = r.Order
		}
		if r.Evaluation != nil && r.Evaluation.Valid() {
			session["evaluation"] = r.Evaluation
		}
		out = append(out, session)
	}
	return out
}

func projectName(repo string) string {
	repo = strings.TrimSuffix(repo, ".git")
	name := path.Base(repo)
	if name == "." || name == "/" {
		return ""
	}
	return name
}

func writeJSON(w http.ResponseWriter, value any) {
	addTiming(w, value)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}
func writeError(w http.ResponseWriter, err error, status int) {
	value := map[string]any{"error": err.Error()}
	addTiming(w, value)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

// displayRates returns the active list rates from embedded prices.toml as of
// now (input, output, cache write, cache read per million tokens).
func displayRates(now time.Time) map[string][4]float64 {
	all, err := cost.DefaultRates()
	if err != nil {
		return map[string][4]float64{}
	}
	today := now.UTC().Format("2006-01-02")
	seen := map[string]bool{}
	out := map[string][4]float64{}
	for _, r := range all {
		if seen[r.Model] {
			continue
		}
		seen[r.Model] = true
		if active, _ := cost.LookupRate(all, r.Model, today); active != nil {
			out[r.Model] = [4]float64{active.Input, active.Output, active.Creation, active.Cached}
		}
	}
	return out
}

func emptySession() map[string]any { return buildSession(trace.SessionRow{}, nil) }

func buildSession(s trace.SessionRow, rows []trace.BlockRow) map[string]any {
	return buildSessionImages(s, rows, nil)
}

// buildSessionImages is buildSession that also says which images are on this
// host. A session without images gets exactly the payload it always did.
func buildSessionImages(s trace.SessionRow, rows []trace.BlockRow, local func(string) bool) map[string]any {
	var skillLoads trace.SkillLoads
	for _, row := range rows {
		skillLoads = append(skillLoads, row.SkillLoads...)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Seq < rows[j].Seq })
	usage := func(r trace.BlockRow) map[string]int64 {
		return map[string]int64{"input": r.InputTokens, "output": r.OutputTokens, "cache_read": r.CacheReadTokens, "cache_write": r.CacheCreationTokens, "thinking": 0}
	}
	type turnBuild struct {
		uuid            string
		ts              int64
		prompt          string
		promptLen       int
		items           []any
		requests        map[string]map[string]any
		cost            float64
		u               map[string]int64
		modelMS, toolMS int64
		images          []map[string]any
	}
	turns := []*turnBuild{}
	turnMap := map[string]string{}
	var current *turnBuild
	tools := map[string]map[string]any{}
	agentsByID := map[string][]trace.BlockRow{}
	requestsOut := []map[string]any{}
	for _, b := range rows {
		if b.AgentID != "" {
			agentsByID[b.AgentID] = append(agentsByID[b.AgentID], b)
			continue
		}
		if b.Role == "user" && b.BlockType == "text" {
			if current == nil || current.uuid != b.TurnUUID {
				current = &turnBuild{uuid: b.TurnUUID, ts: b.Start, requests: map[string]map[string]any{}, u: map[string]int64{}}
				turns = append(turns, current)
			}
			turnMap[b.TurnUUID] = current.uuid
			if len(b.Images) > 0 {
				current.images = append(current.images, imageViewsAt(b, s.Host, local, current.promptLen)...)
			}
			current.prompt += b.Text
			current.promptLen += utf16Len(b.Text)
			continue
		}
		if current == nil {
			current = &turnBuild{uuid: "pre", ts: b.Start, requests: map[string]map[string]any{}, u: map[string]int64{}}
			turns = append(turns, current)
		}
		turnMap[b.TurnUUID] = current.uuid
		t := current
		if b.BlockType == "tool_use" {
			var input any = map[string]any{}
			if json.Unmarshal([]byte(b.Text), &input) != nil {
				input = map[string]any{"value": b.Text}
			}
			tool := map[string]any{"kind": "tool", "id": b.ToolUseID, "name": b.ToolName, "start": b.Start, "end": b.End, "ms": b.MS, "summary": toolSummary(b.ToolName, input), "input": input, "result": "", "error": !b.OK, "req": b.RequestID, "uuid": b.TurnUUID}
			tools[b.ToolUseID] = tool
			t.items = append(t.items, tool)
			t.toolMS += b.MS
		}
		if b.BlockType == "tool_result" {
			if tool := tools[b.ToolUseID]; tool != nil {
				tool["result"] = b.Text
				tool["error"] = !b.OK
				tool["end"] = b.End
				if len(b.Images) > 0 {
					tool["images"] = imageViews(b, s.Host, local)
				}
			} else if len(b.Images) > 0 {
				t.items = append(t.items, map[string]any{"kind": "prompt", "uuid": b.TurnUUID, "text": b.Text, "images": imageViews(b, s.Host, local)})
			}
		}
		if b.Role == "assistant" && (b.BlockType == "text" || b.BlockType == "thinking" || b.BlockType == "tool_use") {
			rid := b.RequestID
			if rid == "" {
				rid = b.TurnUUID
			}
			req := t.requests[rid]
			if req == nil {
				req = map[string]any{"kind": "request", "id": rid, "start": b.Start, "first": b.End, "end": b.End, "ms": b.MS, "ttft": max64(0, b.End-b.Start), "model": b.Model, "effort": b.Effort, "usage": usage(b), "blocks": []map[string]any{}, "tools": []string{}, "cost": b.Cost, "context": b.InputTokens + b.CacheReadTokens + b.CacheCreationTokens, "stop": "", "uuid": b.TurnUUID}
				t.requests[rid] = req
				t.items = append(t.items, req)
				requestsOut = append(requestsOut, req)
				t.cost += b.Cost
				addUsage(t.u, usage(b))
				t.modelMS += b.MS
			} else if end, ok := req["end"].(int64); !ok || b.End > end {
				req["end"] = b.End
				req["ms"] = b.End - req["start"].(int64)
			}
			blocks := req["blocks"].([]map[string]any)
			if b.BlockType == "tool_use" {
				blocks = append(blocks, map[string]any{"type": "tool_use", "ts": b.Start, "tool": b.ToolUseID})
				req["tools"] = append(req["tools"].([]string), b.ToolUseID)
			} else {
				block := map[string]any{"type": b.BlockType, "ts": b.End, "text": b.Text, "uuid": b.TurnUUID}
				if len(b.Images) > 0 {
					block["images"] = imageViews(b, s.Host, local)
				}
				blocks = append(blocks, block)
			}
			req["blocks"] = blocks
		}
	}
	turnOut := []map[string]any{}
	var priorEnd int64
	for _, t := range turns {
		end := t.ts
		for _, it := range t.items {
			if m, ok := it.(map[string]any); ok {
				if e, ok := m["end"].(int64); ok && e > end {
					end = e
				}
			}
		}
		idle := int64(0)
		if priorEnd > 0 && t.ts > priorEnd {
			idle = t.ts - priorEnd
		}
		priorEnd = end
		turn := map[string]any{"uuid": t.uuid, "ts": t.ts, "end": end, "ms": end - t.ts, "prompt": t.prompt, "items": nonNil(t.items), "usage": t.u, "cost": t.cost, "idle_ms": idle, "model_ms": t.modelMS, "tool_ms": t.toolMS}
		if len(t.images) > 0 {
			turn["images"] = t.images
		}
		turnOut = append(turnOut, turn)
	}
	agents := buildAgents(agentsByID, s.Host, local)
	// Step 1 preserves agent identity but Claude's subagent file does not carry
	// the spawning tool-use id. Match the same way the reviewed mock falls back:
	// each child goes on the nearest preceding, otherwise next, Agent call.
	agentCalls := []map[string]any{}
	for _, tool := range tools {
		if tool["name"] == "Agent" {
			agentCalls = append(agentCalls, tool)
		}
	}
	sort.Slice(agentCalls, func(i, j int) bool { return agentCalls[i]["start"].(int64) < agentCalls[j]["start"].(int64) })
	sort.Slice(agents, func(i, j int) bool { return agents[i]["start"].(int64) < agents[j]["start"].(int64) })
	for i, agent := range agents {
		if i < len(agentCalls) {
			agentCalls[i]["agent"] = agent["id"]
			agent["call"] = agentCalls[i]["id"]
		}
	}
	allUsage := map[string]int64{"input": s.InputTokens, "output": s.OutputTokens, "cache_read": s.CacheReadTokens, "cache_write": s.CacheCreationTokens}
	session := map[string]any{"id": s.SessionID, "title": strings.TrimSpace(s.Summary), "summary": strings.TrimSpace(s.Summary), "summary_reason": s.MissingSummaryReason(), "first_prompt": s.FirstPrompt, "prompt_ts": nonNil(s.PromptTS), "skill_loads": nonNil(skillLoads), "skills": nonNil(s.Skills), "tool_names": nonNil(s.ToolNames), "project": projectName(s.RepoURL), "repo_url": s.RepoURL, "branch": s.Branch, "harness": s.Harness, "model": s.Model, "host": s.Host, "author_id": s.AuthorID, "author_name": s.AuthorName, "size": 0, "start": s.Start, "end": s.End, "wall_ms": s.WallMS, "model_ms": s.APIMS, "tool_ms": sumToolMS(rows), "idle_ms": s.IdleMS, "agent_ms": int64(0), "usage": allUsage, "agent_usage": map[string]int64{}, "cost": s.Cost, "rates_known": s.RatesKnown(), "n_requests": s.RequestCount, "n_tools": s.ToolCount, "n_prompts": s.PromptCount, "n_edits": countEdits(rows), "turn_map": turnMap, "turns": nonNil(turnOut), "requests": nonNil(requestsOut), "agents": nonNil(agents), "commits": []any{}, "serial_reads": []any{}, "tool_table": nonNil(toolTable(rows)), "model_table": nonNil(modelTable(s))}
	// The CLI needs each original reference exactly once, including nested
	// agents and orphan results, independent of presentation grouping.
	var refs []map[string]any
	for _, row := range rows {
		if len(row.Images) > 0 {
			refs = append(refs, imageViews(row, s.Host, nil)...)
		}
	}
	if len(refs) > 0 {
		session["image_refs"] = refs
	}
	if s.Evaluation != nil && s.Evaluation.Valid() {
		session["evaluation"] = s.Evaluation
	}
	return session
}

func buildAgents(groups map[string][]trace.BlockRow, host string, local func(string) bool) []map[string]any {
	out := []map[string]any{}
	for id, rows := range groups {
		sort.Slice(rows, func(i, j int) bool { return rows[i].Seq < rows[j].Seq })
		start, end := int64(0), int64(0)
		var cost float64
		var tools int
		u := map[string]int64{}
		model := ""
		parentID := ""
		items := []any{}
		toolRows := []map[string]any{}
		toolByID := map[string]map[string]any{}
		requests := []map[string]any{}
		byRequest := map[string]map[string]any{}
		for _, r := range rows {
			if parentID == "" {
				parentID = r.ParentAgentID
			}
			if start == 0 || r.Start < start {
				start = r.Start
			}
			if r.End > end {
				end = r.End
			}
			if r.BlockType == "tool_use" {
				tools++
				var input any = map[string]any{}
				if json.Unmarshal([]byte(r.Text), &input) != nil {
					input = map[string]any{"value": r.Text}
				}
				tool := map[string]any{"kind": "tool", "id": r.ToolUseID, "name": r.ToolName, "start": r.Start, "end": r.End, "ms": r.MS, "summary": toolSummary(r.ToolName, input), "input": input, "result": "", "error": !r.OK, "req": r.RequestID, "uuid": r.TurnUUID}
				toolRows = append(toolRows, tool)
				toolByID[r.ToolUseID] = tool
				items = append(items, tool)
			}
			if r.BlockType == "tool_result" {
				if tool := toolByID[r.ToolUseID]; tool != nil {
					tool["result"] = r.Text
					tool["error"] = !r.OK
					tool["end"] = r.End
					if len(r.Images) > 0 {
						tool["images"] = imageViews(r, host, local)
					}
				} else if len(r.Images) > 0 {
					items = append(items, map[string]any{"kind": "prompt", "uuid": r.TurnUUID, "text": r.Text, "images": imageViews(r, host, local)})
				}
			}
			if r.Role == "user" && r.BlockType == "text" {
				prompt := map[string]any{"kind": "prompt", "ts": r.Start, "uuid": r.TurnUUID, "text": r.Text}
				if len(r.Images) > 0 {
					prompt["images"] = imageViews(r, host, local)
				}
				items = append(items, prompt)
			}
			if r.Role == "assistant" && (r.BlockType == "text" || r.BlockType == "thinking" || r.BlockType == "tool_use") {
				block := map[string]any{"type": r.BlockType, "ts": r.End, "text": r.Text, "uuid": r.TurnUUID}
				if len(r.Images) > 0 {
					block["images"] = imageViews(r, host, local)
				}
				if r.BlockType == "tool_use" {
					block = map[string]any{"type": "tool_use", "ts": r.Start, "tool": r.ToolUseID}
				}
				// Blocks() stamps the request's whole cost and usage on every
				// block, so one request is counted once, as in the main timeline.
				rid := r.RequestID
				if rid == "" {
					rid = r.TurnUUID
				}
				req := byRequest[rid]
				if req == nil {
					rowUsage := map[string]int64{"input": r.InputTokens, "output": r.OutputTokens, "cache_read": r.CacheReadTokens, "cache_write": r.CacheCreationTokens}
					req = map[string]any{"kind": "request", "id": rid, "start": r.Start, "first": r.End, "end": r.End, "ms": r.MS, "ttft": max64(0, r.End-r.Start), "model": r.Model, "effort": r.Effort, "usage": rowUsage, "blocks": []map[string]any{}, "tools": []string{}, "cost": r.Cost, "context": r.InputTokens + r.CacheReadTokens + r.CacheCreationTokens, "uuid": r.TurnUUID}
					byRequest[rid] = req
					requests = append(requests, req)
					items = append(items, req)
					model = r.Model
					cost += r.Cost
					addUsage(u, rowUsage)
				} else if e, ok := req["end"].(int64); !ok || r.End > e {
					req["end"] = r.End
					req["ms"] = r.End - req["start"].(int64)
				}
				req["blocks"] = append(req["blocks"].([]map[string]any), block)
				if r.BlockType == "tool_use" {
					req["tools"] = append(req["tools"].([]string), r.ToolUseID)
				}
			}
		}
		out = append(out, map[string]any{"id": id, "parent_agent_id": parentID, "name": id, "type": "agent", "desc": "", "model": model, "start": start, "end": end, "ms": end - start, "call": "", "usage": u, "cost": cost, "n_tools": tools, "tools": nonNil(toolRows), "items": nonNil(items), "requests": nonNil(requests)})
	}
	return out
}
func addUsage(a, b map[string]int64) {
	for k, v := range b {
		a[k] += v
	}
}
func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
func sumToolMS(rows []trace.BlockRow) int64 {
	var n int64
	for _, r := range rows {
		if r.BlockType == "tool_use" && r.ToolName != "Agent" {
			n += r.MS
		}
	}
	return n
}
func countEdits(rows []trace.BlockRow) int {
	n := 0
	for _, r := range rows {
		if r.BlockType == "tool_use" && (r.ToolName == "Edit" || r.ToolName == "Write" || r.ToolName == "NotebookEdit") {
			n++
		}
	}
	return n
}
func toolSummary(name string, input any) string {
	m, ok := input.(map[string]any)
	if !ok {
		return ""
	}
	for _, k := range []string{"description", "command", "file_path", "pattern", "query", "prompt", "path"} {
		if v, ok := m[k]; ok {
			return strings.Split(fmt.Sprint(v), "\n")[0]
		}
	}
	return ""
}
func toolTable(rows []trace.BlockRow) []map[string]any {
	type agg struct {
		n, fail int
		ms      int64
		ds      []int64
	}
	by := map[string]*agg{}
	for _, r := range rows {
		if r.BlockType != "tool_use" {
			continue
		}
		a := by[r.ToolName]
		if a == nil {
			a = &agg{}
			by[r.ToolName] = a
		}
		a.n++
		a.ms += r.MS
		a.ds = append(a.ds, r.MS)
		if !r.OK {
			a.fail++
		}
	}
	out := []map[string]any{}
	for name, a := range by {
		sort.Slice(a.ds, func(i, j int) bool { return a.ds[i] < a.ds[j] })
		out = append(out, map[string]any{"name": name, "n": a.n, "ms": a.ms, "fail": a.fail, "p50": a.ds[len(a.ds)/2]})
	}
	sort.Slice(out, func(i, j int) bool { return out[i]["ms"].(int64) > out[j]["ms"].(int64) })
	return out
}
func modelTable(s trace.SessionRow) []map[string]any {
	return []map[string]any{{"model": s.Model, "n": s.RequestCount, "usage": map[string]int64{"input": s.InputTokens, "output": s.OutputTokens, "cache_read": s.CacheReadTokens, "cache_write": s.CacheCreationTokens}, "cost": s.Cost, "ms": s.APIMS}}
}

// nonNil keeps an empty list an empty list on the wire. A nil slice marshals
// to JSON null, and the page iterates every one of these.
func nonNil[T any](v []T) []T {
	if v == nil {
		return []T{}
	}
	return v
}

// A physical row ID cannot recover a missing logical identity: legacy revisions
// may have distinct physical IDs for the same session. Fail before any folding.
func validateSessionIdentities(rows []trace.SessionRow) error {
	for _, row := range rows {
		if strings.TrimSpace(row.SessionID) == "" {
			return fmt.Errorf("session row has unusable session_id")
		}
	}
	return nil
}

// Latest state wins even while content-addressed legacy rows remain in Layer.
func latestSessions(rows []trace.SessionRow) []trace.SessionRow {
	byID := map[string]trace.SessionRow{}
	for _, r := range rows {
		old, ok := byID[r.SessionID]
		if !ok || r.End > old.End || (r.End == old.End && (r.ID == r.SessionID || (old.ID != old.SessionID && r.ID > old.ID))) {
			byID[r.SessionID] = r
		}
	}
	out := make([]trace.SessionRow, 0, len(byID))
	for _, r := range byID {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].End == out[j].End {
			return out[i].SessionID < out[j].SessionID
		}
		return out[i].End > out[j].End
	})
	return out
}
