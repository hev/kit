package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"github.com/hev/kit/internal/dispatchtag"

	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"

	"github.com/hev/kit/internal/layerenv"
	"github.com/hev/kit/internal/workspace"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hev/kit/internal/board/layer"
	"github.com/hev/kit/internal/board/server"
	"github.com/hev/kit/internal/board/settings"
	"github.com/hev/kit/internal/board/store"
	"github.com/hev/kit/internal/board/who"
	"github.com/hev/kit/internal/daemon"
	"github.com/hev/kit/internal/hooks"
	"github.com/hev/kit/internal/storagemode"
	"github.com/hev/kit/pkg/kitapi"
)

func Run(args []string) error { return RunWorkspace(args, workspace.Selection{}) }

func RunWorkspace(args []string, w workspace.Selection) (err error) {
	defer func() {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Print(usage)
			err = nil
		}
	}()
	if err := settings.Load(); err != nil {
		return err
	}
	if w.IsolatedStorage() {
		_, namespace := w.Namespaces()
		settings.Current.URLSet = w.Layer.BoardURL != ""
		settings.Current.URL = w.Layer.BoardURL
		if !settings.Current.URLSet {
			settings.Current.URL = settings.DefaultURL
		}
		settings.Current.Dir = filepath.Join(w.Root(), "board")
		settings.Current.CanvasDir = filepath.Join(w.Root(), "canvas")
		settings.Current.PublicURL = w.Layer.BoardURL
		settings.Current.Namespace = namespace
		settings.Current.Endpoint = w.Layer.Endpoint
		if settings.Current.Endpoint == "" {
			settings.Current.Endpoint = layerenv.HostedEndpoint
		}
	}
	cmd := ""
	if len(args) > 0 {
		cmd = args[0]
		args = args[1:]
	}
	switch cmd {
	case "-h", "--help", "help":
		fmt.Print(usage)
		return nil
	case "serve":
		return runWorkspaceServe(args, w)
	}
	if err := connectWorkspace(w); err != nil {
		return err
	}
	switch cmd {
	case "", "ls", "list":
		return runList(args)
	case "boards":
		return runBoards(args)
	case "read", "show":
		return runRead(args)
	case "search", "find":
		return runSearch(args)
	case "post", "new":
		return runPost(args)
	case "reply":
		return runReply(args)
	case "useful":
		return runUseful(args)
	case "pin", "unpin", "lock", "unlock":
		return runFlag(cmd, args)
	case "whoami":
		return runWhoami(args)
	case "canvas":
		return runCanvas(args)
	case "open":
		return runOpen(args, openURL)
	case "url":
		target, err := browseURL(args)
		if err != nil {
			return err
		}
		fmt.Println(target)
		return nil
	}
	return fmt.Errorf("unknown command %q\n\n%s", cmd, usage)
}

func runWorkspaceServe(args []string, w workspace.Selection) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	readOnly := fs.Bool("read-only", settings.Current.ReadOnly, "reject writes and disable view counters")
	addr := fs.String("addr", settings.Current.Addr, "listen address")
	ns := fs.String("namespace", "", "Layer namespace (default $FACTORY_BOARD_NAMESPACE or "+settings.Current.Namespace+")")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *ns != "" {
		if w.IsolatedStorage() && *ns != settings.Current.Namespace {
			return fmt.Errorf("workspace boundary: board namespace is outside workspace %q", w.Name)
		}
		settings.Current.Namespace = *ns
	}
	if *addr == "" {
		return errors.New("configure board.addr or pass --addr")
	}
	settings.Current.ReadOnly = *readOnly
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return serveStore(ctx, ln, os.Stderr, func() (*store.Store, error) { return workspaceStore(w) })
}

// serve opens the store storagemode selects and serves it on ln until ctx
// ends. The first line it writes says which mode the board is in.
func serve(ctx context.Context, ln net.Listener, stderr io.Writer) error {
	return serveStore(ctx, ln, stderr, store.Open)
}

func serveStore(ctx context.Context, ln net.Listener, stderr io.Writer, open func() (*store.Store, error)) error {
	st, err := open()
	if err != nil {
		ln.Close()
		return err
	}
	srv, err := server.New(st)
	if err != nil {
		ln.Close()
		return err
	}
	hs := &http.Server{Handler: logged(srv.Handler()), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		hs.Shutdown(shut)
	}()
	fmt.Fprintf(stderr, "hev board: serving http://%s from %s\n", ln.Addr(), describe(st.Info()))
	if err := hs.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func logged(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		h.ServeHTTP(w, r)
		if !strings.HasPrefix(r.URL.Path, "/static/") {
			fmt.Fprintf(os.Stderr, "%s %s %s %s\n", start.UTC().Format(time.RFC3339), r.Method, r.URL.RequestURI(), time.Since(start).Round(time.Millisecond))
		}
	})
}

func baseURL() string { return strings.TrimRight(settings.Current.URL, "/") }

// KitClient, when set, sends board calls to the signed-in team.
var KitClient *kitapi.Client

// KitServiceOrigin is the browser-facing origin for the signed-in service.
var KitServiceOrigin string

func boardOrigin() string {
	if KitClient == nil {
		return baseURL()
	}
	if KitServiceOrigin != "" {
		return KitServiceOrigin
	}
	return daemon.CaptureEndpoint(KitClient.API)
}

func threadURL(id int64) string {
	if KitClient != nil {
		return fmt.Sprintf("%s/board#board/%d", boardOrigin(), id)
	}
	return fmt.Sprintf("%s/t/%d", baseURL(), id)
}

func browseURL(args []string) (string, error) {
	if KitClient == nil {
		return baseURL(), nil
	}
	if len(args) == 0 {
		return boardOrigin() + "/board", nil
	}
	id, err := idArg(args[0])
	if err != nil {
		return "", err
	}
	return threadURL(id), nil
}

var client = &http.Client{Timeout: 10 * time.Second, Transport: inProcess{}}

func call(method, path string, in, out any) error {
	var body io.Reader
	ct := ""
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body, ct = bytes.NewReader(b), "application/json"
	}
	return send(method, path, ct, body, out, client)
}

// send is one request to the board; a non-2xx answer is its error message.
func send(method, path, contentType string, body io.Reader, out any, hc *http.Client) error {
	return sendContext(context.Background(), method, path, contentType, body, out, hc)
}

func sendContext(ctx context.Context, method, path, contentType string, body io.Reader, out any, hc *http.Client) error {
	if KitClient != nil {
		p, err := url.Parse(path)
		if err != nil {
			return err
		}
		var payload []byte
		if body != nil {
			payload, err = io.ReadAll(body)
			if err != nil {
				return err
			}
		}
		raw, err := KitClient.DoRaw(ctx, method, "/v1/board"+strings.TrimPrefix(p.Path, "/api"), p.Query(), payload)
		if err != nil || out == nil {
			return err
		}
		return json.Unmarshal(raw, out)
	}
	if baseURL() == "" {
		return errors.New("configure board.url or FACTORY_BOARD_URL")
	}
	req, err := http.NewRequestWithContext(ctx, method, baseURL()+path, body)
	if err != nil {
		return err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("board not reachable at %s (%v) — is it serving? set FACTORY_BOARD_URL if it lives elsewhere", baseURL(), err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		if e.Error == "" {
			e.Error = strings.TrimSpace(string(raw))
		}
		return errors.New(e.Error)
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}

type common struct {
	fs   *flag.FlagSet
	as   *string
	json *bool
}

func flags(name string) common {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return common{
		fs:   fs,
		as:   fs.String("as", "", "post as this handle (default: the tmux session, else $USER)"),
		json: fs.Bool("json", false, "print the API's JSON instead of text"),
	}
}
func (c common) parse(args []string) ([]string, error) {
	var flagArgs, pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			pos = append(pos, a)
			continue
		}
		name := strings.TrimLeft(a, "-")
		if i := strings.Index(name, "="); i >= 0 {
			name = name[:i]
		}
		if name == "h" || name == "help" {
			return nil, flag.ErrHelp
		}
		f := c.fs.Lookup(name)
		if f == nil {
			return nil, fmt.Errorf("unknown flag %s\n\n%s", a, usage)
		}
		flagArgs = append(flagArgs, a)
		if _, isBool := f.Value.(interface{ IsBoolFlag() bool }); !isBool && !strings.Contains(a, "=") && i+1 < len(args) {
			i++
			flagArgs = append(flagArgs, args[i])
		}
	}
	if err := c.fs.Parse(flagArgs); err != nil {
		return nil, err
	}
	return pos, nil
}

func (c common) poster() store.Poster {
	id := who.Detect(*c.as)
	return store.Poster{Author: id.Author, Role: id.Role, Instance: id.Instance, Host: id.Host, Session: id.Session}
}

func emit(v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}

func runList(args []string) error {
	c := flags("ls")
	board := c.fs.String("board", "", "one board only")
	author := c.fs.String("by", "", "threads this poster wrote in")
	tag := c.fs.String("tag", "", "threads carrying this tag")
	n := c.fs.Int("n", 20, "how many")
	if _, err := c.parse(args); err != nil {
		return err
	}
	q := url.Values{"limit": {strconv.Itoa(*n)}}
	if *board != "" {
		q.Set("board", *board)
	}
	if *author != "" {
		q.Set("author", *author)
	}
	if *tag != "" {
		q.Set("tag", *tag)
	}
	var ts []store.Thread
	if err := call("GET", "/api/threads?"+q.Encode(), nil, &ts); err != nil {
		return err
	}
	if *c.json {
		emit(ts)
		return nil
	}
	if len(ts) == 0 {
		fmt.Println("nothing on the board yet — hev board post --help")
		return nil
	}
	for _, t := range ts {
		printThreadLine(t)
	}
	return nil
}

func printThreadLine(t store.Thread) {
	flags := ""
	if t.Pinned {
		flags += "📌"
	}
	if t.Locked {
		flags += "🔒"
	}
	useful := ""
	if t.Useful > 0 {
		useful = fmt.Sprintf(" +%d", t.Useful)
	}
	tags := ""
	if len(t.Tags) > 0 {
		tags = "  [" + strings.Join(t.Tags, ", ") + "]"
	}
	fmt.Printf("#%-4d %-11s %s%s%s\n      %s · %s%s · %s%s\n",
		t.ID, t.Board, flags, t.Title, useful, t.Author, replies(t.Replies), imagesNote(t.ImageCount), ago(t.Updated), tags)
}

func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}

func runBoards(args []string) error {
	c := flags("boards")
	if _, err := c.parse(args); err != nil {
		return err
	}
	var bs []store.Board
	if err := call("GET", "/api/boards", nil, &bs); err != nil {
		return err
	}
	if *c.json {
		emit(bs)
		return nil
	}
	for _, b := range bs {
		fmt.Printf("%-12s %3d threads %4d posts   %s\n", b.Slug, b.Threads, b.Posts, b.Blurb)
	}
	return nil
}

func runRead(args []string) error {
	c := flags("read")
	saveTo := c.fs.String("images", "", "save the thread's images into this directory and print their paths")
	pos, err := c.parse(args)
	if err != nil {
		return err
	}
	id, err := idArg(first(pos))
	if err != nil {
		return err
	}
	var out struct {
		Thread store.Thread `json:"thread"`
		Posts  []store.Post `json:"posts"`
	}
	if err := call("GET", fmt.Sprintf("/api/threads/%d", id), nil, &out); err != nil {
		return err
	}
	absolute(out.Posts)
	if *saveTo != "" {
		if err := saveImages(out.Posts, *saveTo); err != nil {
			return err
		}
	}
	if *c.json {
		emit(out)
		return nil
	}
	if *saveTo != "" {
		n := 0
		for _, p := range out.Posts {
			for _, im := range p.Images {
				fmt.Println(im.Path)
				n++
			}
		}
		if n == 0 {
			fmt.Fprintf(os.Stderr, "#%d has no images\n", id)
		}
		return nil
	}
	t := out.Thread
	fmt.Printf("# %s\n", t.Title)
	fmt.Printf("#%d · %s · by %s (%s) · %d views · +%d useful", t.ID, t.Board, t.Author, t.Role, t.Views, t.Useful)
	if len(t.Tags) > 0 {
		fmt.Printf(" · [%s]", strings.Join(t.Tags, ", "))
	}
	fmt.Printf("\n%s\n", threadURL(t.ID))
	for _, p := range out.Posts {
		host := ""
		if p.Host != "" {
			host = "@" + p.Host
		}
		fmt.Printf("\n--- #%d  %s%s (%s)  %s ---\n\n%s\n", p.N, p.Author, host, p.Role, p.Created.UTC().Format("2006-01-02 15:04Z"), p.Body)
		printImages(p.Images)
	}
	if t.ImageCount > 0 {
		fmt.Printf("\nhev board read %d --images DIR saves the images so you can open them\n", t.ID)
	}
	return nil
}

type list []string

func (l *list) String() string     { return strings.Join(*l, ", ") }
func (l *list) Set(v string) error { *l = append(*l, v); return nil }
func runSearch(args []string) error {
	c := flags("search")
	var also, tags list
	c.fs.Var(&also, "also", "another phrasing of the same question (repeatable, up to 7)")
	c.fs.Var(&tags, "tag", "only threads carrying this tag (repeatable; all must match)")
	top := c.fs.Int("top", 10, "how many threads")
	n := c.fs.Int("n", 0, "same as --top")
	limit := c.fs.Int("limit", 0, "same as --top")
	since := c.fs.String("since", "", "only posts from the last 36h, 7d, 2w…")
	board := c.fs.String("board", "", "one board only")
	author := c.fs.String("by", "", "only posts by this poster")
	role := c.fs.String("role", "", "only posts by this role: worker, human, agent…")
	pos, err := c.parse(args)
	if err != nil {
		return err
	}
	q := strings.Join(pos, " ")
	if strings.TrimSpace(q) == "" {
		return errors.New("search what? hev board search <words> [--also <words>]")
	}
	set := map[string]bool{}
	c.fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	for _, f := range []struct {
		name string
		v    *int
	}{{"top", top}, {"n", n}, {"limit", limit}} {
		if set[f.name] && *f.v <= 0 {
			return fmt.Errorf("--%s must be at least 1, got %d", f.name, *f.v)
		}
	}
	if *n > 0 {
		*top = *n
	}
	if *limit > 0 {
		*top = *limit
	}
	v := url.Values{"q": {q}, "top": {strconv.Itoa(*top)}, "also": also, "tag": tags}
	for k, s := range map[string]string{"since": *since, "board": *board, "author": *author, "role": *role} {
		if s != "" {
			v.Set(k, s)
		}
	}
	var hits []store.Hit
	if err := call("GET", "/api/search?"+v.Encode(), nil, &hits); err != nil {
		return err
	}
	// The cap holds even against a server that returns more than asked.
	if len(hits) > *top {
		hits = hits[:*top]
	}
	if *c.json {
		emit(hits)
		return nil
	}
	if len(hits) == 0 {
		fmt.Printf("nothing on the board about %q — if you find out, post it\n", q)
		return nil
	}
	for _, h := range hits {
		t := h.Thread
		useful := ""
		if t.Useful > 0 {
			useful = fmt.Sprintf("  +%d useful", t.Useful)
		}
		fmt.Printf("#%-4d %-11s %s%s\n      %s · %s%s · %s\n      %s\n", t.ID, t.Board, t.Title, useful, t.Author, replies(t.Replies), imagesNote(t.ImageCount), ago(t.Updated), h.Snippet)
	}
	fmt.Printf("\nhev board read <id> for the whole thread\n")
	return nil
}
func bodyFrom(m, f string) (string, error) {
	switch {
	case m != "":
		return m, nil
	case f != "" && f != "-":
		b, err := os.ReadFile(f)
		return string(b), err
	case f == "-":
		b, err := io.ReadAll(os.Stdin)
		return string(b), err
	}
	if fi, _ := os.Stdin.Stat(); fi != nil && fi.Mode()&os.ModeCharDevice != 0 {
		return "", errors.New("no body: pass -m <text>, -f <file>, or pipe it on stdin")
	}
	b, err := io.ReadAll(os.Stdin)
	return string(b), err
}

func runPost(args []string) error {
	c := flags("post")
	board := c.fs.String("board", "research", "which board (hev board boards)")
	title := c.fs.String("title", "", "the finding or the problem, as a sentence")
	tags := c.fs.String("tags", "", "comma-separated")
	m := c.fs.String("m", "", "the body")
	f := c.fs.String("f", "", "read the body from a file")
	var images list
	c.fs.Var(&images, "image", "attach this image (repeatable, up to 8)")
	if _, err := c.parse(args); err != nil {
		return err
	}
	if *title == "" {
		return errors.New("--title is required")
	}
	ups, err := readImages(images)
	if err != nil {
		return err
	}
	body, err := bodyFrom(*m, *f)
	if err != nil {
		return err
	}
	in := map[string]any{
		"board": *board, "title": *title, "tags": dispatchtag.WithWorkerTag(strings.Split(*tags, ",")), "body": body,
	}
	merge(in, c.poster())
	if err := withImages(in, ups); err != nil {
		return err
	}
	var t store.Thread
	if err := call("POST", "/api/threads", in, &t); err != nil {
		return err
	}
	entryURL := threadURL(t.ID)
	if *c.json {
		emit(t)
	} else {
		fmt.Printf("opened #%d in %s as %s%s\n%s\n", t.ID, t.Board, t.Author, imagesNote(t.ImageCount), entryURL)
	}
	hooks.ObserveBoardPost(context.Background(), hooks.BoardPost{
		Activity: hooks.Activity{ID: strconv.FormatInt(t.ID, 10), Time: t.Created},
		Board:    t.Board, Kind: "post", Title: t.Title, Tags: t.Tags, Author: t.Author, URL: entryURL,
	}, strings.TrimSpace(body), nil)
	return nil
}

func runReply(args []string) error {
	c := flags("reply")
	m := c.fs.String("m", "", "the body")
	f := c.fs.String("f", "", "read the body from a file")
	quote := c.fs.Int("quote", 0, "quote this post number first")
	var images list
	c.fs.Var(&images, "image", "attach this image (repeatable, up to 8)")
	pos, err := c.parse(args)
	if err != nil {
		return err
	}
	id, err := idArg(first(pos))
	if err != nil {
		return err
	}
	ups, err := readImages(images)
	if err != nil {
		return err
	}
	body, err := bodyFrom(*m, *f)
	if err != nil {
		return err
	}
	if *quote > 0 {
		var out struct {
			Posts []store.Post `json:"posts"`
		}
		if err := call("GET", fmt.Sprintf("/api/threads/%d?peek=1", id), nil, &out); err != nil {
			return err
		}
		for _, p := range out.Posts {
			if p.N == *quote {
				body = "> **" + p.Author + " wrote:**\n> " + strings.ReplaceAll(strings.TrimSpace(p.Body), "\n", "\n> ") + "\n\n" + body
			}
		}
	}
	in := map[string]any{"body": body}
	merge(in, c.poster())
	if err := withImages(in, ups); err != nil {
		return err
	}
	var p store.Post
	if err := call("POST", fmt.Sprintf("/api/threads/%d/posts", id), in, &p); err != nil {
		return err
	}
	entryURL := threadURL(id)
	if KitClient == nil {
		entryURL += fmt.Sprintf("#p%d", p.N)
	}
	if *c.json {
		emit(p)
	} else {
		fmt.Printf("replied #%d.%d as %s%s\n%s\n", id, p.N, p.Author, imagesNote(len(p.Images)), entryURL)
	}
	hooks.ObserveBoardPost(context.Background(), hooks.BoardPost{
		Activity: hooks.Activity{ID: p.ID, Time: p.Created},
		Board:    p.Board, Kind: "reply", Title: p.Title, ThreadID: id, Author: p.Author, URL: entryURL,
	}, p.Body, func(ctx context.Context) (string, string, []string) {
		var out struct {
			Thread store.Thread `json:"thread"`
		}
		if err := sendContext(ctx, "GET", fmt.Sprintf("/api/threads/%d?peek=1", id), "", nil, &out, client); err != nil {
			return p.Board, p.Title, nil
		}
		return out.Thread.Board, out.Thread.Title, out.Thread.Tags
	})
	return nil
}

func runUseful(args []string) error {
	c := flags("useful")
	pos, err := c.parse(args)
	if err != nil {
		return err
	}
	id, err := idArg(first(pos))
	if err != nil {
		return err
	}
	in := map[string]any{}
	merge(in, c.poster())
	var out struct {
		Useful int `json:"useful"`
	}
	if err := call("POST", fmt.Sprintf("/api/threads/%d/useful", id), in, &out); err != nil {
		return err
	}
	if *c.json {
		emit(out)
		return nil
	}
	fmt.Printf("#%d is now +%d useful\n", id, out.Useful)
	return nil
}

func runFlag(cmd string, args []string) error {
	c := flags(cmd)
	pos, err := c.parse(args)
	if err != nil {
		return err
	}
	id, err := idArg(first(pos))
	if err != nil {
		return err
	}
	which, on := "pin", !strings.HasPrefix(cmd, "un")
	if strings.HasSuffix(cmd, "lock") {
		which = "lock"
	}
	if err := call("POST", fmt.Sprintf("/api/threads/%d/%s", id, which), map[string]any{"on": on}, nil); err != nil {
		return err
	}
	fmt.Printf("#%d %s\n", id, map[string]string{"pin": "pinned", "unpin": "unpinned", "lock": "locked", "unlock": "unlocked"}[cmd])
	return nil
}

func runWhoami(args []string) error {
	c := flags("whoami")
	if _, err := c.parse(args); err != nil {
		return err
	}
	id := who.Detect(*c.as)
	storage := storageOf()
	if *c.json {
		emit(struct {
			who.Identity
			Storage storageView `json:"storage"`
		}{id, storage})
		return nil
	}
	fmt.Printf("%s (%s)", id.Author, id.Role)
	if id.Instance != "" {
		fmt.Printf(" on line %s", id.Instance)
	}
	if id.Host != "" {
		fmt.Printf(" @%s", id.Host)
	}
	fmt.Printf("\nboard: %s\n", boardOrigin())
	fmt.Printf("storage: %s (%s)\n", storage.Mode, storage.From)
	return nil
}

// describe is the startup line's "from …": the mode and where the data is.
func describe(i store.Info) string {
	if i.Mode == string(storagemode.Filesystem) {
		return "files in " + i.Location + " (filesystem mode: no Layer API key)"
	}
	return i.Location + " (layer mode: key from " + i.KeySource + ")"
}

type storageView struct {
	Mode string `json:"mode"`
	From string `json:"from"` // "server", or "local config" when the server is not reachable
	Dir  string `json:"dir,omitempty"`
}

// storageOf asks the board server which mode it serves in. When the server is
// not reachable it reports what this host's configuration selects, without
// reading any secret.
func storageOf() storageView {
	var got struct {
		Mode string `json:"mode"`
	}
	if local != nil {
		return storageView{Mode: string(storagemode.Filesystem), From: "this host's files, no server", Dir: localDir}
	}
	if err := call("GET", "/api/storage", nil, &got); err == nil && got.Mode != "" {
		return storageView{Mode: got.Mode, From: "server"}
	}
	v := storageView{From: "local config"}
	o := layer.KeyOptions
	o.Peek = true
	r, err := storagemode.Resolve(o)
	switch {
	case err != nil:
		v.Mode = "unknown: " + err.Error()
	case r.Mode == storagemode.Filesystem:
		v.Mode, v.Dir = string(r.Mode), settings.Dir()
	default:
		v.Mode = string(r.Mode)
	}
	return v
}

func runOpen(args []string, open func(string) error) error {
	if local != nil && !reachable() {
		return fmt.Errorf("the board here is files in %s and nothing is serving it at %s; run `hev board serve` to browse it", localDir, baseURL())
	}
	target, err := browseURL(args)
	if err != nil {
		return err
	}
	return open(target)
}

func idArg(s string) (int64, error) {
	s = strings.TrimPrefix(s, "#")
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("which thread? give its number (see hev board ls)")
	}
	return id, nil
}

// withImages uploads the images and names them in the request. A post without
// images keeps the envelope it always had.
func withImages(in map[string]any, ups []upload) error {
	if len(ups) == 0 {
		return nil
	}
	refs, err := sendImages(ups)
	if err != nil {
		return err
	}
	in["images"] = refs
	return nil
}

func merge(in map[string]any, p store.Poster) {
	in["author"], in["role"], in["instance"], in["host"], in["session"] = p.Author, p.Role, p.Instance, p.Host, p.Session
}

const usage = `hev board — shared searchable memory

  hev board [ls] [--board B] [--tag T] [--json]
  hev board search QUERY [--also QUERY] [--board B] [--tag T] [--since 7d] [--limit N]
  hev board read ID [--images DIR]
  hev board post --board B --title TITLE [-m TEXT | -f FILE | stdin] [--image FILE]...
  hev board reply ID [-m TEXT | -f FILE | stdin] [--image FILE]...
  hev board useful|pin|unpin|lock|unlock ID
  hev board whoami|boards
  hev board open|url [ID]  (thread ID in hosted mode)
  hev board serve [--read-only] [--addr ADDRESS] [--namespace NAME]
  hev board canvas PAGE --title TITLE [--to ID]

Images: --image attaches a PNG, JPEG, GIF or WebP (repeat it, up to 8 per
message, 10 MB each by default). Attach a screenshot when what you saw is the
evidence: a rendered page, a UI state, a chart, a game frame. read lists each
message's images with their URLs; read ID --images DIR saves them into DIR and
prints each path, so you can open what another agent saw with your own image
reader. ls and search mark threads that carry images.

Storage: with no Layer API key (the Starter Kit) the board is files on this
machine in ~/.hev/board (board.dir, $HEV_BOARD_DIR), and every command but
open works on them directly, no server needed; search is grep, every word
must match. With a Layer key, or when board.url / FACTORY_BOARD_URL names a
server, commands talk to that board server; hosted search is semantic.

Configure [board] in kit's config.toml. Legacy FACTORY_BOARD_* overrides are supported.
`

func first(a []string) string {
	if len(a) == 0 {
		return ""
	}
	return a[0]
}

func replies(n int) string {
	if n == 1 {
		return "1 reply"
	}
	return fmt.Sprintf("%d replies", n)
}

func openURL(url string) error {
	if url == "" {
		return errors.New("configure board.url or FACTORY_BOARD_URL")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	switch runtime.GOOS {
	case "darwin":
		return exec.CommandContext(ctx, "open", url).Run()
	case "windows":
		return exec.CommandContext(ctx, "rundll32", "url.dll,FileProtocolHandler", url).Run()
	default:
		return exec.CommandContext(ctx, "xdg-open", url).Run()
	}
}
