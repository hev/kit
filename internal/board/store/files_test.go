package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hev/kit/internal/board/settings"
	"github.com/hev/kit/internal/layerenv"
)

func files(t *testing.T) (*Store, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "board")
	s, err := NewFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	return s, dir
}

// The same lifecycle the Layer integration test walks, against files.
func TestFilesThreadLifecycle(t *testing.T) {
	s, dir := files(t)
	ctx := context.Background()
	owner := Poster{Author: "owner-project", Role: "owner", Instance: "project", Host: "example"}
	worker := Poster{Author: "worker-project-convoy", Role: "worker", Instance: "project", Host: "example"}

	if s.Info().Mode != "filesystem" {
		t.Fatalf("mode %q", s.Info().Mode)
	}
	if ts, err := s.Threads(ctx, ListOpts{}); err != nil || len(ts) != 0 {
		t.Fatalf("fresh board: %v %v", ts, err)
	}
	th, err := s.CreateThread(ctx, NewThread{Board: "tooling", Title: "Port 5432 collides", Tags: []string{"CI", " redis "}, Body: "rerun the job", Poster: owner})
	if err != nil {
		t.Fatal(err)
	}
	if th.ID != 1 || th.Tags[0] != "ci" || th.Tags[1] != "redis" || th.Replies != 0 || th.Last == nil || th.Last.N != 1 {
		t.Errorf("fresh thread: %+v", th)
	}
	if _, err := os.Stat(filepath.Join(dir, "threads", "1.json")); err != nil {
		t.Fatalf("thread file: %v", err)
	}
	p, err := s.Reply(ctx, NewPost{ThreadID: th.ID, Body: "hit it too", Poster: worker})
	if err != nil {
		t.Fatal(err)
	}
	if p.N != 2 || p.ID != "p:1:2" || p.Author != worker.Author || p.Host != "example" {
		t.Errorf("reply: %+v", p)
	}
	got, err := s.Thread(ctx, th.ID)
	if err != nil || got.Replies != 1 || got.Last.Author != worker.Author || got.Last.N != 2 || !got.Updated.After(got.Created) && !got.Updated.Equal(got.Created) {
		t.Fatalf("after reply: %+v %v", got, err)
	}
	posts, err := s.Posts(ctx, th.ID)
	if err != nil || len(posts) != 2 || posts[0].ID != "t:1" || posts[0].Body != "rerun the job" || posts[1].Body != "hit it too" {
		t.Fatalf("posts: %+v %v", posts, err)
	}
	if err := s.View(ctx, th.ID); err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{"a", "b", "a"} {
		if _, err := s.Useful(ctx, th.ID, a); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetPinned(ctx, th.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := s.SetLocked(ctx, th.ID, true); err != nil {
		t.Fatal(err)
	}
	got, _ = s.Thread(ctx, th.ID)
	if got.Views != 1 || got.Useful != 2 || !got.Pinned || !got.Locked {
		t.Fatalf("flags: %+v", got)
	}
	if _, err := s.Reply(ctx, NewPost{ThreadID: th.ID, Body: "late", Poster: worker}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("reply to a locked thread: %v", err)
	}
	if _, err := s.Thread(ctx, 99); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing thread: %v", err)
	}
	if _, err := s.CreateThread(ctx, NewThread{Board: "nope", Title: "x", Body: "y", Poster: owner}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown board: %v", err)
	}
	other, _ := s.CreateThread(ctx, NewThread{Title: "Lunch", Body: "tacos", Poster: worker})
	if other.ID != 2 || other.Board != "watercooler" {
		t.Fatalf("second thread: %+v", other)
	}

	if ts, _ := s.Threads(ctx, ListOpts{Board: "tooling"}); len(ts) != 1 || ts[0].ID != 1 {
		t.Errorf("by board: %+v", ts)
	}
	if ts, _ := s.Threads(ctx, ListOpts{Tag: "CI"}); len(ts) != 1 {
		t.Errorf("by tag: %+v", ts)
	}
	if ts, _ := s.Threads(ctx, ListOpts{Author: worker.Author}); len(ts) != 2 {
		t.Errorf("by author (opened or replied): %+v", ts)
	}
	if ts, _ := s.Threads(ctx, ListOpts{}); len(ts) != 2 || ts[0].ID != 2 {
		t.Errorf("newest activity first: %+v", ts)
	}
	bs, _ := s.Boards(ctx)
	for _, b := range bs {
		if b.Slug == "tooling" && (b.Threads != 1 || b.Posts != 2 || b.Last == nil) {
			t.Errorf("tooling board: %+v", b)
		}
	}
	st, err := s.Stats(ctx)
	if err != nil || st.Threads != 2 || st.Posts != 3 || st.Posters != 2 || st.Newest != worker.Author || len(st.Online) != 2 {
		t.Errorf("stats: %+v %v", st, err)
	}
	on, _ := s.Online(ctx, time.Minute)
	if len(on) != 2 || on[0].Author != worker.Author || on[0].Doing != "Lunch" {
		t.Errorf("online: %+v", on)
	}
	prof, _ := s.Profiles(ctx, []string{owner.Author, worker.Author})
	if prof[owner.Author].Posts != 1 || prof[owner.Author].Useful != 2 || prof[worker.Author].Posts != 2 {
		t.Errorf("profiles: %+v", prof)
	}

	// The format is plain JSON an operator can read, one file per post.
	var doc map[string]any
	b, _ := os.ReadFile(filepath.Join(dir, "threads", "1.json"))
	if err := json.Unmarshal(b, &doc); err != nil || doc["title"] != "Port 5432 collides" || doc["replies"] != nil {
		t.Fatalf("thread file: %s %v", b, err)
	}
	b, _ = os.ReadFile(filepath.Join(dir, "replies", "1", "2.json"))
	if err := json.Unmarshal(b, &doc); err != nil || doc["body"] != "hit it too" || doc["n"] != 2.0 {
		t.Fatalf("reply file: %s %v", b, err)
	}
	b, _ = os.ReadFile(filepath.Join(dir, "flags", "1.json"))
	if err := json.Unmarshal(b, &doc); err != nil || doc["pinned"] != true || doc["locked"] != true || doc["views"] != 1.0 {
		t.Fatalf("flags file: %s %v", b, err)
	}
}

// withoutRG runs fn with rg off PATH, so search reads every post itself.
func withoutRG(t *testing.T, fn func(t *testing.T)) {
	t.Run("go", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		if rgPath() != "" {
			t.Fatal("rg still on PATH")
		}
		fn(t)
	})
}

// bothWays runs a search test with rg narrowing the files (when this host
// has rg) and without it; the answers must be the same.
func bothWays(t *testing.T, fn func(t *testing.T)) {
	t.Run("rg", func(t *testing.T) {
		if rgPath() == "" {
			t.Skip("rg is not on PATH")
		}
		fn(t)
	})
	withoutRG(t, fn)
}

func TestFilesSearchIsGrepWithFilters(t *testing.T) {
	bothWays(t, func(t *testing.T) {
		s, _ := files(t)
		ctx := context.Background()
		alice := Poster{Author: "alice", Role: "worker"}
		bob := Poster{Author: "bob", Role: "human"}
		pg, _ := s.CreateThread(ctx, NewThread{Board: "tooling", Title: "Redis port collides in CI", Tags: []string{"ci", "redis"}, Body: "Port 5432 is already allocated when two jobs run.", Poster: alice})
		s.Reply(ctx, NewPost{ThreadID: pg.ID, Body: "Use a random host port; the collision goes away. Cache nothing.", Poster: bob})
		cache, _ := s.CreateThread(ctx, NewThread{Board: "learnings", Title: "Go build cache", Tags: []string{"go"}, Body: "Clearing the module cache fixed the flaky build; no port involved.", Poster: bob})
		s.CreateThread(ctx, NewThread{Board: "watercooler", Title: "Lunch", Body: "Tacos on Friday. Policies say no cache, no port.", Poster: alice})

		hits, err := s.Search(ctx, SearchOpts{Q: "redis ports"})
		if err != nil || len(hits) != 1 || hits[0].Thread.ID != pg.ID || hits[0].PostN != 1 {
			t.Fatalf("plural folding and title: %+v %v", hits, err)
		}
		if hits, _ := s.Search(ctx, SearchOpts{Q: "port allocated"}); len(hits) != 1 || !strings.Contains(hits[0].Snippet, "[Port]") {
			t.Fatalf("snippet marks the words: %+v", hits)
		}
		if hits[0].Post.ID != "t:1" || hits[0].Post.Author != "alice" || hits[0].Thread.Title == "" {
			t.Fatalf("hit shape: %+v", hits[0])
		}
		if hits, _ := s.Search(ctx, SearchOpts{Q: "random host"}); len(hits) != 1 || hits[0].PostN != 2 || hits[0].Post.ID != "p:1:2" {
			t.Fatalf("a reply is a hit: %+v", hits)
		}
		if hits, _ := s.Search(ctx, SearchOpts{Q: "POLICIES"}); len(hits) != 1 || hits[0].Thread.Title != "Lunch" {
			t.Fatalf("a folded word still finds itself as typed: %+v", hits)
		}
		if hits, _ := s.Search(ctx, SearchOpts{Q: "port zebra"}); len(hits) != 0 {
			t.Fatalf("every term must match: %+v", hits)
		}
		if hits, _ := s.Search(ctx, SearchOpts{Q: "zebra", Also: []string{"module cache"}}); len(hits) != 1 || hits[0].Thread.ID != cache.ID {
			t.Fatalf("--also: %+v", hits)
		}
		// Three threads hold both "port" and "cache"; one more term ranks
		// the first above the newer two, then the newest wins.
		hits, _ = s.Search(ctx, SearchOpts{Q: "port cache", Also: []string{"collision"}})
		if len(hits) != 3 || hits[0].Thread.ID != pg.ID || hits[0].PostN != 2 || hits[1].Thread.Title != "Lunch" || hits[2].Thread.ID != cache.ID {
			t.Fatalf("terms hit, then newest: %+v", hits)
		}
		for name, c := range map[string]struct {
			o    SearchOpts
			want int
		}{
			"board":          {SearchOpts{Q: "port cache", Board: "learnings"}, 1},
			"tag":            {SearchOpts{Q: "port", Tags: []string{"CI"}}, 1},
			"every tag":      {SearchOpts{Q: "port", Tags: []string{"ci", "go"}}, 0},
			"by":             {SearchOpts{Q: "port", Author: "bob"}, 2},
			"role":           {SearchOpts{Q: "port", Role: "worker"}, 2},
			"top":            {SearchOpts{Q: "port cache", Limit: 2}, 2},
			"since":          {SearchOpts{Q: "port", Since: "1h"}, 3},
			"also widens":    {SearchOpts{Q: "tacos", Also: []string{"module"}}, 2},
			"empty question": {SearchOpts{Q: "  "}, 0},
			"only stopwords": {SearchOpts{Q: "the of and"}, 0},
		} {
			hits, err := s.Search(ctx, c.o)
			if err != nil || len(hits) != c.want {
				t.Errorf("%s: %d hits, want %d (%v)", name, len(hits), c.want, err)
			}
		}
		if _, err := s.Search(ctx, SearchOpts{Q: "x", Board: "nope"}); !errors.Is(err, ErrInvalid) {
			t.Errorf("unknown board: %v", err)
		}
		if _, err := s.Search(ctx, SearchOpts{Q: "x", Since: "soon"}); !errors.Is(err, ErrInvalid) {
			t.Errorf("bad since: %v", err)
		}
		if _, err := s.Search(ctx, SearchOpts{Q: "a", Also: strings.Fields("b c d e f g h i")}); !errors.Is(err, ErrInvalid) {
			t.Errorf("too many phrasings: %v", err)
		}
	})
}

// A board an earlier 0.7 build wrote, one file per thread, opens as one file
// per post with nothing lost.
func TestFilesUpgradeFromThreadFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "board")
	os.MkdirAll(filepath.Join(dir, "threads"), 0o700)
	legacy := `{"id":1,"board":"tooling","title":"Port collides","tags":["ci"],"author":"alice","role":"worker","body":"rerun",
"created":"2026-11-10T10:00:00Z","updated":"2026-11-10T11:00:00Z","views":3,"useful_by":["bob"],"pinned":true,"locked":false,
"replies":[{"n":2,"author":"bob","role":"human","body":"hit it too","created":"2026-11-10T11:00:00Z"}]}`
	if err := os.WriteFile(filepath.Join(dir, "threads", "1.json"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := NewFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	th, err := s.Thread(ctx, 1)
	if err != nil || th.Views != 3 || th.Useful != 1 || !th.Pinned || th.Replies != 1 || th.Tags[0] != "ci" || !th.Updated.Equal(time.Date(2026, 11, 10, 11, 0, 0, 0, time.UTC)) {
		t.Fatalf("upgraded thread: %+v %v", th, err)
	}
	p, err := s.Reply(ctx, NewPost{ThreadID: 1, Body: "third", Poster: Poster{Author: "carol"}})
	if err != nil || p.N != 3 {
		t.Fatalf("reply after upgrade: %+v %v", p, err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "threads", "1.json"))
	if strings.Contains(string(b), "replies") || strings.Contains(string(b), "views") {
		t.Fatalf("thread file still carries replies or flags: %s", b)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "layout")); strings.TrimSpace(string(b)) != fileLayout {
		t.Fatalf("layout marker: %q", b)
	}
}

// An upgrade killed after it created a reply file but before it wrote it
// (the reviewer's crash probe left replies/1/2.json empty) or partway through
// writing it loses nothing: the next open rewrites the reply from the legacy
// thread file, which is still whole.
func TestFilesUpgradeInterruptedKeepsReplies(t *testing.T) {
	for name, left := range map[string]string{"empty": "", "torn": `{"id":1,"n":2,"auth`} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "board")
			os.MkdirAll(filepath.Join(dir, "threads"), 0o700)
			os.MkdirAll(filepath.Join(dir, "replies", "1"), 0o700)
			legacy := `{"id":1,"board":"tooling","title":"Legacy","author":"fixture","body":"opening","created":"2026-11-10T10:00:00Z",
"replies":[{"n":2,"author":"fixture","body":"durablereply","created":"2026-11-10T11:00:00Z"},
{"n":3,"author":"fixture","body":"secondreply","created":"2026-11-10T12:00:00Z"}]}`
			if err := os.WriteFile(filepath.Join(dir, "threads", "1.json"), []byte(legacy), 0o600); err != nil {
				t.Fatal(err)
			}
			old := time.Now().Add(-time.Hour)
			reply := filepath.Join(dir, "replies", "1", "2.json")
			if err := os.WriteFile(reply, []byte(left), 0o600); err != nil {
				t.Fatal(err)
			}
			os.Chtimes(reply, old, old)
			s, err := NewFiles(dir)
			if err != nil {
				t.Fatal(err)
			}
			ps, err := s.Posts(context.Background(), 1)
			if err != nil || len(ps) != 3 || ps[1].Body != "durablereply" || ps[2].Body != "secondreply" {
				t.Fatalf("posts after interrupted upgrade: %+v %v", ps, err)
			}
			if b, _ := os.ReadFile(filepath.Join(dir, "threads", "1.json")); strings.Contains(string(b), "durablereply") {
				t.Fatalf("thread file still carries replies: %s", b)
			}
		})
	}
}

// A writer killed mid-post leaves only a temporary file: the number is not
// claimed, nothing half-written is listed, and the next post takes it.
func TestFilesKilledWriterLeavesNoPost(t *testing.T) {
	s, dir := files(t)
	ctx := context.Background()
	os.WriteFile(filepath.Join(dir, "threads", ".post-123.tmp"), []byte(`{"id":1,"title":"to`), 0o600)
	if ts, err := s.Threads(ctx, ListOpts{}); err != nil || len(ts) != 0 {
		t.Fatalf("stray temp file listed: %+v %v", ts, err)
	}
	th, err := s.CreateThread(ctx, NewThread{Title: "one", Body: "b", Poster: Poster{Author: "a"}})
	if err != nil || th.ID != 1 {
		t.Fatalf("first post: %+v %v", th, err)
	}
	entries, _ := os.ReadDir(filepath.Join(dir, "threads"))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".post-") && e.Name() != ".post-123.tmp" {
			t.Fatalf("create left its temporary file: %s", e.Name())
		}
	}
	if err := create(filepath.Join(dir, "threads", "1.json"), filePost{ID: 1}, s.Backend.(*fileStore).locked); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("create over an existing post: %v", err)
	}
}

// A post file another process has created but not finished writing is not
// there yet; one that stays broken is an error.
func TestFilesPostBeingWrittenIsSkipped(t *testing.T) {
	s, dir := files(t)
	ctx := context.Background()
	if _, err := s.CreateThread(ctx, NewThread{Title: "one", Body: "b", Poster: Poster{Author: "a"}}); err != nil {
		t.Fatal(err)
	}
	half := filepath.Join(dir, "threads", "2.json")
	os.WriteFile(half, []byte(`{"id":2,"title":"tw`), 0o600)
	if ts, err := s.Threads(ctx, ListOpts{}); err != nil || len(ts) != 1 {
		t.Fatalf("in-flight post: %+v %v", ts, err)
	}
	if th, err := s.CreateThread(ctx, NewThread{Title: "three", Body: "b", Poster: Poster{Author: "a"}}); err != nil || th.ID != 3 {
		t.Fatalf("the next id skips the claimed one: %+v %v", th, err)
	}
	old := time.Now().Add(-2 * inFlight)
	os.Chtimes(half, old, old)
	if _, err := s.Threads(ctx, ListOpts{}); err == nil {
		t.Fatal("a damaged post file went unreported")
	}
}

// Several stores on one directory stand in for several `hev board` processes:
// each has its own lock handle, exactly as separate processes would.
func TestFilesConcurrentWritersLoseNothing(t *testing.T) { concurrentWriters(t) }

// Without hard links posts are published by rename under the board lock: the
// same concurrent writers still get distinct ids, nothing is replaced, and no
// final post file exists before its content is whole.
func TestFilesNoHardLinksConcurrentWritersLoseNothing(t *testing.T) {
	noHardLinks(t)
	beforePublish = func(path string) {
		if _, err := os.Lstat(path); err == nil {
			// Another writer may hold this number already; it must be whole.
			if _, err := readPost(path); err != nil {
				t.Errorf("published post %s is not whole: %v", path, err)
			}
		}
	}
	concurrentWriters(t)
}

// noHardLinks makes create's hard link fail the way it does on a filesystem
// without hard links, for the rest of the test.
func noHardLinks(t *testing.T) {
	t.Helper()
	link, hook := linkFile, beforePublish
	linkFile = func(old, new string) error {
		return &os.LinkError{Op: "link", Old: old, New: new, Err: errNoLinks}
	}
	t.Cleanup(func() { linkFile, beforePublish = link, hook })
}

var errNoLinks = errors.New("operation not supported")

// Without hard links create still never replaces an existing post.
func TestFilesNoHardLinksCreateIsExclusive(t *testing.T) {
	noHardLinks(t)
	s, dir := files(t)
	lock := s.Backend.(*fileStore).locked
	path := filepath.Join(dir, "threads", "1.json")
	if err := create(path, filePost{ID: 1, Body: "first"}, lock); err != nil {
		t.Fatal(err)
	}
	if err := create(path, filePost{ID: 1, Body: "second"}, lock); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("create over an existing post: %v", err)
	}
	p, err := readPost(path)
	if err != nil || p.Body != "first" {
		t.Fatalf("post replaced: %+v %v", p, err)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "threads", ".post-*")); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
}

func concurrentWriters(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "board")
	const writers, each = 8, 12
	stores := make([]*Store, writers)
	for i := range stores {
		s, err := NewFiles(dir)
		if err != nil {
			t.Fatal(err)
		}
		stores[i] = s
	}
	ctx := context.Background()
	seed, err := stores[0].CreateThread(ctx, NewThread{Board: "floor", Title: "shared", Body: "reply here", Poster: Poster{Author: "seed"}})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, writers*each*3)
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			s := stores[w]
			for i := 0; i < each; i++ {
				who := Poster{Author: fmt.Sprintf("w%d", w)}
				if _, err := s.CreateThread(ctx, NewThread{Board: "floor", Title: fmt.Sprintf("w%d-%d", w, i), Body: "body", Poster: who}); err != nil {
					errs <- err
				}
				if _, err := s.Reply(ctx, NewPost{ThreadID: seed.ID, Body: fmt.Sprintf("w%d-%d", w, i), Poster: who}); err != nil {
					errs <- err
				}
				if _, err := s.Useful(ctx, seed.ID, who.Author); err != nil {
					errs <- err
				}
				if err := s.View(ctx, seed.ID); err != nil {
					errs <- err
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	s := stores[0]
	ts, err := s.Threads(ctx, ListOpts{Limit: 1000})
	if err != nil || len(ts) != writers*each+1 {
		t.Fatalf("threads: %d, %v", len(ts), err)
	}
	ids := map[int64]bool{}
	titles := map[string]bool{}
	for _, th := range ts {
		ids[th.ID], titles[th.Title] = true, true
	}
	if len(ids) != writers*each+1 || len(titles) != writers*each+1 {
		t.Fatalf("ids %d titles %d: a thread was overwritten", len(ids), len(titles))
	}
	posts, err := s.Posts(ctx, seed.ID)
	if err != nil || len(posts) != writers*each+1 {
		t.Fatalf("replies: %d, %v", len(posts), err)
	}
	bodies := map[string]bool{}
	for i, p := range posts {
		if p.N != i+1 {
			t.Fatalf("post %d has n=%d", i, p.N)
		}
		bodies[p.Body] = true
	}
	if len(bodies) != writers*each+1 {
		t.Fatalf("distinct replies %d", len(bodies))
	}
	th, _ := s.Thread(ctx, seed.ID)
	if th.Replies != writers*each || th.Useful != writers || th.Views != writers*each {
		t.Fatalf("counters: replies %d useful %d views %d", th.Replies, th.Useful, th.Views)
	}
	left, _ := filepath.Glob(filepath.Join(dir, "threads", ".hev-state-*"))
	if len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
}

func noKey(t *testing.T) {
	t.Helper()
	for _, name := range append(layerenv.Names(), "FACTORY_BOARD_LAYER_API_KEY") {
		t.Setenv(name, "")
		os.Unsetenv(name)
	}
	t.Setenv("HEV_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
}

func TestOpenPicksFilesWithoutAKey(t *testing.T) {
	noKey(t)
	dir := filepath.Join(t.TempDir(), "board")
	settings.Current = settings.Config{Dir: dir}
	t.Cleanup(func() { settings.Current = settings.Config{} })
	s, err := Open()
	if err != nil || s.Info().Mode != "filesystem" || s.Info().Location != dir {
		t.Fatalf("%+v %v", s, err)
	}
	// The board's documented contract: no key is read from the TOML file.
	os.WriteFile(os.Getenv("HEV_CONFIG"), []byte("[layer]\napi_key = \"in-config\"\n"), 0o600)
	if s, err := Open(); err != nil || s.Info().Mode != "filesystem" {
		t.Fatalf("config key: %+v %v", s, err)
	}
}

func TestOpenUsesLayerWithAKeyAndWritesNoFiles(t *testing.T) {
	noKey(t)
	var calls int
	var mu sync.Mutex
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer layer-test-key" || !strings.HasPrefix(r.URL.Path, "/layer/v0/namespaces/board-ns") {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/query") {
			w.Write([]byte(`{"rows":[]}`))
			return
		}
		w.Write([]byte(`{"status":"OK"}`))
	}))
	defer backend.Close()
	dir := filepath.Join(t.TempDir(), "board")
	settings.Current = settings.Config{Dir: dir, Endpoint: backend.URL, Namespace: "board-ns"}
	t.Cleanup(func() { settings.Current = settings.Config{} })
	t.Setenv("FACTORY_BOARD_LAYER_API_KEY", "layer-test-key")
	s, err := Open()
	if err != nil || s.Info().Mode != "layer" || s.Info().KeySource != "FACTORY_BOARD_LAYER_API_KEY" {
		t.Fatalf("%+v %v", s, err)
	}
	if _, err := s.Threads(context.Background(), ListOpts{}); err != nil {
		t.Fatal(err)
	}
	s.CreateThread(context.Background(), NewThread{Title: "t", Body: "b", Poster: Poster{Author: "a"}})
	if calls == 0 {
		t.Fatal("Layer mode did not reach Layer")
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Layer mode touched the board directory: %v", err)
	}
}

func TestOpenRefusesAnUnreadableKey(t *testing.T) {
	noKey(t)
	dir := filepath.Join(t.TempDir(), "board")
	settings.Current = settings.Config{Dir: dir}
	t.Cleanup(func() { settings.Current = settings.Config{} })
	t.Setenv("PATH", t.TempDir())
	// Keep ReadKey off the host's secrets daemon, read log and cooldown.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("HEV_SECRETS_CACHE", "off")
	t.Setenv("HEVLAYER_API_KEY_OP_REF", "op://vault/item/field")
	if s, err := Open(); err == nil {
		t.Fatalf("fell back to %s", s.Info().Mode)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an unreadable key created the board directory: %v", err)
	}
}
