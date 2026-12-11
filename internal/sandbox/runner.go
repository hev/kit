package sandbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"github.com/BurntSushi/toml"
)

// RunnerConfig is deliberately separate from Capture's configuration. A runner
// never starts host harnesses or imports the host's credentials into a guest.
type RunnerConfig struct {
	Driver       string `toml:"driver"`
	Listen       string `toml:"listen"`
	Scratch      string `toml:"scratch"`
	TokenFile    string `toml:"token_file"`
	DrainTimeout string `toml:"drain_timeout"`
}

func LoadRunnerConfig(path string) (RunnerConfig, error) {
	var c RunnerConfig
	explicit := path != ""
	if path == "" {
		path = os.Getenv("HEV_CONFIG")
	}
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return c, errors.New("runner: cannot locate configuration")
		}
		path = filepath.Join(home, ".hev", "config.toml")
	}
	b, err := boundedConfig(path)
	if os.IsNotExist(err) && !explicit {
		return c, nil
	}
	if err != nil {
		return c, errors.New("runner: cannot read configuration")
	}
	if _, err = toml.Decode(string(b), &c); err != nil {
		return c, errors.New("runner: invalid configuration")
	}
	return c, nil
}

// RunnerOrder describes work executed exclusively inside a disposable VM.
// Snapshot selection is relative to the authenticated organization's namespace.
type RunnerOrder struct {
	Repo    string     `json:"repo"`
	Base    string     `json:"base"`
	Profile string     `json:"profile"`
	Size    string     `json:"size"`
	Run     RunRequest `json:"run"`
}

func (o RunnerOrder) valid() bool {
	if o.Repo != "" {
		if _, err := RepoKey(o.Repo); err != nil {
			return false
		}
	} else if o.Base != "" {
		return false
	}
	if (o.Base != "" && Component(o.Base) != nil) || (o.Profile != "" && Component(o.Profile) != nil) {
		return false
	}
	if o.Size != "" && o.Size != "small" && o.Size != "standard" && o.Size != "large" {
		return false
	}
	return len(o.Run.Argv) > 0 && len(o.Run.Argv) <= 128 && o.Run.Argv[0] != "" && o.Run.Timeout >= 0 && o.Run.Timeout <= 1800 && len(o.Run.Env) == 0
}

type runnerBackend interface {
	Init(context.Context) error
	Run(context.Context, string, RunnerOrder) error
}
type runnerJob struct {
	digest [32]byte
	status string
	cancel context.CancelFunc
	done   chan struct{}
}
type Runner struct {
	mu              sync.Mutex
	ready, draining bool
	jobs            map[string]*runnerJob
	backend         runnerBackend
	token           [32]byte
	configured      bool
	drain           time.Duration
	once            sync.Once
	drained         chan struct{}
}

func newRunner(token string, deadline time.Duration, backend runnerBackend) *Runner {
	return &Runner{jobs: make(map[string]*runnerJob), backend: backend, token: sha256.Sum256([]byte("Bearer " + token)), configured: token != "", drain: deadline, drained: make(chan struct{})}
}
func (s *Runner) initialize(ctx context.Context) {
	if s.backend.Init(ctx) == nil {
		s.mu.Lock()
		s.ready = true
		s.mu.Unlock()
	}
}
func (s *Runner) healthy() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.configured && s.ready && !s.draining
}
func runnerJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
func runnerError(w http.ResponseWriter, code int) {
	runnerJSON(w, code, map[string]string{"error": http.StatusText(code)})
}

var runnerSlug = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func (s *Runner) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == "GET" && r.URL.Path == "/healthz" {
		code := 503
		if s.healthy() {
			code = 200
		}
		runnerJSON(w, code, map[string]bool{"healthy": code == 200})
		return
	}
	if r.Method == "GET" && r.URL.Path == "/drain" {
		s.Drain()
		runnerJSON(w, 200, map[string]bool{"drained": true})
		return
	}
	if r.Method != "POST" || (r.URL.Path != "/health" && r.URL.Path != "/dispatch" && r.URL.Path != "/cancel") {
		runnerError(w, 404)
		return
	}
	if !s.configured {
		runnerError(w, 503)
		return
	}
	sum := sha256.Sum256([]byte(r.Header.Get("Authorization")))
	if subtle.ConstantTimeCompare(sum[:], s.token[:]) != 1 {
		runnerError(w, 401)
		return
	}
	var q struct {
		Org   string          `json:"org_id"`
		ID    string          `json:"id"`
		Key   string          `json:"idempotency_key"`
		Order json.RawMessage `json:"order"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if d.Decode(&q) != nil || d.Decode(new(any)) != io.EOF || !runnerSlug.MatchString(q.Org) {
		runnerError(w, 400)
		return
	}
	if r.URL.Path == "/health" {
		code := 503
		if s.healthy() {
			code = 200
		}
		runnerJSON(w, code, map[string]bool{"healthy": code == 200})
		return
	}
	if !runnerSlug.MatchString(q.ID) {
		runnerError(w, 400)
		return
	}
	key := q.Org + "/" + q.ID
	if r.URL.Path == "/cancel" {
		s.mu.Lock()
		j := s.jobs[key]
		if j != nil {
			j.status = "cancelled"
			j.cancel()
		}
		s.mu.Unlock()
		if j == nil {
			runnerError(w, 404)
			return
		}
		select {
		case <-j.done:
		case <-r.Context().Done():
			return
		case <-time.After(10 * time.Second):
			runnerError(w, 503)
			return
		}
		runnerJSON(w, 200, map[string]string{"id": q.ID, "status": "cancelled"})
		return
	}
	var order RunnerOrder
	od := json.NewDecoder(bytes.NewReader(q.Order))
	od.DisallowUnknownFields()
	if od.Decode(&order) != nil || !order.valid() || len(q.Key) > 128 {
		runnerError(w, 400)
		return
	}
	// Decode into a generic value to canonicalize object key order while keeping
	// all guest inputs in the conflict digest; no payload is retained in the map.
	var value any
	jd := json.NewDecoder(bytes.NewReader(q.Order))
	jd.UseNumber()
	_ = jd.Decode(&value)
	canonical, _ := json.Marshal(value)
	digest := sha256.Sum256(canonical)
	s.mu.Lock()
	if !s.ready || s.draining {
		s.mu.Unlock()
		runnerError(w, 503)
		return
	}
	if j := s.jobs[key]; j != nil {
		status := j.status
		match := j.digest == digest
		s.mu.Unlock()
		if !match {
			runnerError(w, 409)
			return
		}
		runnerJSON(w, 200, map[string]string{"id": q.ID, "status": status})
		return
	}
	// Refuse new identities at the ceiling instead of evicting idempotency keys.
	active := 0
	for _, j := range s.jobs {
		// Cancellation marks status before teardown finishes. Keep its slot
		// reserved until the backend has actually reaped the VM.
		select {
		case <-j.done:
		default:
			active++
		}
	}
	if len(s.jobs) >= 1024 || active >= 16 {
		s.mu.Unlock()
		runnerError(w, 503)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	j := &runnerJob{digest: digest, status: "running", cancel: cancel, done: make(chan struct{})}
	s.jobs[key] = j
	s.mu.Unlock()
	go func() {
		defer close(j.done)
		defer cancel()
		err := s.backend.Run(ctx, q.Org, order)
		s.mu.Lock()
		defer s.mu.Unlock()
		if j.status == "running" {
			if err != nil {
				j.status = "failed"
			} else {
				j.status = "completed"
			}
		}
	}()
	runnerJSON(w, 200, map[string]string{"id": q.ID, "status": "running"})
}

// Drain is shared by preStop and SIGTERM. Admission closes before waiting.
// Give guests time to finish, then cancel and reap within the same budget.
func (s *Runner) Drain() {
	s.once.Do(func() {
		s.mu.Lock()
		s.draining = true
		jobs := make([]*runnerJob, 0, len(s.jobs))
		for _, j := range s.jobs {
			jobs = append(jobs, j)
		}
		s.mu.Unlock()
		go func() {
			defer close(s.drained)
			end := time.NewTimer(s.drain)
			defer end.Stop()
			grace := time.NewTimer(s.drain * 9 / 10)
			defer grace.Stop()
			all := make(chan struct{})
			go func() {
				for _, j := range jobs {
					<-j.done
				}
				close(all)
			}()
			select {
			case <-all:
				return
			case <-grace.C:
			}
			s.mu.Lock()
			for _, j := range jobs {
				if j.status == "running" {
					j.status = "cancelled"
					j.cancel()
				}
			}
			s.mu.Unlock()
			select {
			case <-all:
			case <-end.C:
			}
		}()
	})
	<-s.drained
}

// ServeRunner binds before initialization so kubelet can observe not-ready.
func ServeRunner(ctx context.Context, c RunnerConfig) error {
	if c.Listen == "" {
		c.Listen = "0.0.0.0:8080"
	}
	if c.Scratch == "" {
		c.Scratch = "/scratch"
	}
	deadline := 100 * time.Second
	if c.DrainTimeout != "" {
		var err error
		deadline, err = time.ParseDuration(c.DrainTimeout)
		if err != nil || deadline <= 0 || deadline > 100*time.Second {
			return errors.New("runner: invalid drain timeout")
		}
	}
	token := os.Getenv("SANDBOX_RUNNER_TOKEN")
	if c.TokenFile == "" {
		c.TokenFile = os.Getenv("SANDBOX_RUNNER_TOKEN_FILE")
	}
	if token == "" && c.TokenFile != "" {
		b, err := boundedConfig(c.TokenFile)
		if err != nil {
			return errors.New("runner: cannot read token")
		}
		token = string(bytes.TrimSpace(b))
	}
	if len(token) > 4096 {
		return errors.New("runner: invalid token")
	}
	s := newRunner(token, deadline, &vmRunner{scratch: c.Scratch})
	ln, err := net.Listen("tcp", c.Listen)
	if err != nil {
		return errors.New("runner: cannot listen")
	}
	server := &http.Server{Handler: s, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 105 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16384}
	initCtx, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	go s.initialize(initCtx)
	result := make(chan error, 1)
	go func() { result <- server.Serve(ln) }()
	select {
	case <-ctx.Done():
		s.Drain()
		shutdown, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
		_ = server.Close()
		return nil
	case <-result:
		s.Drain()
		return errors.New("runner: HTTP server stopped")
	}
}
