package sandbox

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeRunnerBackend struct {
	calls   atomic.Int32
	release chan struct{}
	started chan string
	failure bool
}

func (*fakeRunnerBackend) Init(context.Context) error { return nil }
func (b *fakeRunnerBackend) Run(ctx context.Context, org string, _ RunnerOrder) error {
	b.calls.Add(1)
	if b.started != nil {
		b.started <- org
	}
	if b.failure {
		return errors.New("SECRET /home/private/credentials")
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-b.release:
		return nil
	}
}
func requestRunner(s *Runner, path, token, body string) *httptest.ResponseRecorder {
	method := "POST"
	if path == "/healthz" || path == "/drain" {
		method = "GET"
	}
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", token)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

const runnerPayload = `{"org_id":"org-a","id":"job","order":{"run":{"argv":["true"]}}}`

func readyRunner(b *fakeRunnerBackend) *Runner {
	s := newRunner("SECRET", 100*time.Millisecond, b)
	s.initialize(context.Background())
	return s
}
func TestRunnerAuthAndValidationRules(t *testing.T) {
	b := &fakeRunnerBackend{release: make(chan struct{})}
	s := readyRunner(b)
	defer s.Drain()
	for _, path := range []string{"/health", "/dispatch", "/cancel"} {
		for _, token := range []string{"", "Bearer wrong", "SECRET", "bearer SECRET"} {
			if w := requestRunner(s, path, token, runnerPayload); w.Code != 401 {
				t.Fatalf("%s unauthorized: %d", path, w.Code)
			}
		}
		unconfigured := newRunner("", time.Millisecond, b)
		unconfigured.initialize(context.Background())
		if w := requestRunner(unconfigured, "/healthz", "", ""); w.Code != 503 {
			t.Fatal("unconfigured runner became ready")
		}
		if w := requestRunner(unconfigured, path, "Bearer SECRET", runnerPayload); w.Code != 503 {
			t.Fatal(w.Code)
		}
	}
	for _, body := range []string{`null`, `[]`, `{`, runnerPayload + `{}`, strings.Replace(runnerPayload, "org-a", "../private", 1), strings.Replace(runnerPayload, `"job"`, `"/home/private"`, 1), strings.Replace(runnerPayload, `"job"`, `""`, 1), strings.Replace(runnerPayload, `"job"`, `"`+strings.Repeat("x", 129)+`"`, 1), `{"org_id":"org-a","id":"job","order":{}}`, strings.Replace(runnerPayload, `["true"]`, `["`+strings.Repeat("x", 1<<20)+`"]`, 1)} {
		w := requestRunner(s, "/dispatch", "Bearer SECRET", body)
		if w.Code != 400 {
			t.Fatalf("invalid JSON admitted (%d)", w.Code)
		}
		if strings.Contains(w.Body.String(), "SECRET") || strings.Contains(w.Body.String(), "/home") {
			t.Fatal("input leaked")
		}
	}
	if w := requestRunner(s, "/health", "Bearer SECRET", `{"org_id":"org-a"}`); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if w := requestRunner(s, "/dispatch", "Bearer SECRET", runnerPayload); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if w := requestRunner(s, "/cancel", "Bearer SECRET", `{"org_id":"org-b","id":"job"}`); w.Code != 404 {
		t.Fatal(w.Code)
	}
	if w := requestRunner(s, "/cancel", "Bearer SECRET", `{"org_id":"org-a","id":"job"}`); w.Code != 200 {
		t.Fatal(w.Code)
	}
}
func TestRunnerReadinessIdempotencyAndIsolationRules(t *testing.T) {
	b := &fakeRunnerBackend{release: make(chan struct{}), started: make(chan string, 4)}
	s := newRunner("SECRET", 100*time.Millisecond, b)
	defer s.Drain()
	for _, path := range []string{"/healthz", "/health", "/dispatch"} {
		body := runnerPayload
		if path == "/health" {
			body = `{"org_id":"org-a"}`
		}
		if w := requestRunner(s, path, "Bearer SECRET", body); w.Code != 503 {
			t.Fatal(path, w.Code)
		}
	}
	s.initialize(context.Background())
	if w := requestRunner(s, "/healthz", "", ""); w.Code != 200 {
		t.Fatal(w.Code)
	}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if w := requestRunner(s, "/dispatch", "Bearer SECRET", runnerPayload); w.Code != 200 {
				t.Errorf("duplicate: %d", w.Code)
			}
		}()
	}
	wg.Wait()
	if org := <-b.started; org != "org-a" {
		t.Fatal(org)
	}
	if b.calls.Load() != 1 {
		t.Fatal("duplicate VM")
	}
	canonical := `{"id":"job","org_id":"org-a","order":{"run": {"argv": ["true"]}}}`
	if w := requestRunner(s, "/dispatch", "Bearer SECRET", canonical); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if w := requestRunner(s, "/dispatch", "Bearer SECRET", strings.Replace(runnerPayload, "true", "false", 1)); w.Code != 409 {
		t.Fatal(w.Code)
	}
	// Same id in B creates independent work, never reveals A's status/order.
	if w := requestRunner(s, "/dispatch", "Bearer SECRET", strings.Replace(runnerPayload, "org-a", "org-b", 1)); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if org := <-b.started; org != "org-b" {
		t.Fatal(org)
	}
	close(b.release)
	s.mu.Lock()
	a := s.jobs["org-a/job"]
	s.mu.Unlock()
	<-a.done
	if w := requestRunner(s, "/dispatch", "Bearer SECRET", runnerPayload); !strings.Contains(w.Body.String(), `"completed"`) {
		t.Fatal(w.Body.String())
	}
}
func TestRunnerDrainRules(t *testing.T) {
	for _, finish := range []bool{true, false} {
		t.Run(fmt.Sprint(finish), func(t *testing.T) {
			b := &fakeRunnerBackend{release: make(chan struct{}), started: make(chan string, 1)}
			s := readyRunner(b)
			requestRunner(s, "/dispatch", "Bearer SECRET", runnerPayload)
			<-b.started
			drained := make(chan struct{})
			go func() { requestRunner(s, "/drain", "", ""); close(drained) }()
			deadline := time.Now().Add(time.Second)
			for s.healthy() && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if w := requestRunner(s, "/healthz", "", ""); w.Code != 503 {
				t.Fatal(w.Code)
			}
			if w := requestRunner(s, "/health", "Bearer SECRET", `{"org_id":"org-a"}`); w.Code != 503 || !strings.Contains(w.Body.String(), "false") {
				t.Fatal(w.Body.String())
			}
			if w := requestRunner(s, "/dispatch", "Bearer SECRET", runnerPayload); w.Code != 503 {
				t.Fatal(w.Code)
			}
			if finish {
				close(b.release)
			}
			// Signal shutdown and repeated preStop share the same operation.
			second := make(chan struct{})
			go func() { s.Drain(); close(second) }()
			select {
			case <-drained:
			case <-time.After(time.Second):
				t.Fatal("unbounded drain")
			}
			<-second
			s.mu.Lock()
			j := s.jobs["org-a/job"]
			status := j.status
			s.mu.Unlock()
			<-j.done
			if finish && status != "completed" {
				t.Fatal(status)
			}
			if !finish && status != "cancelled" {
				t.Fatal(status)
			}
		})
	}
}
func TestRunnerFailureNeverLeaksBackendErrors(t *testing.T) {
	s := readyRunner(&fakeRunnerBackend{failure: true})
	defer s.Drain()
	requestRunner(s, "/dispatch", "Bearer SECRET", runnerPayload)
	s.mu.Lock()
	j := s.jobs["org-a/job"]
	s.mu.Unlock()
	<-j.done
	w := requestRunner(s, "/dispatch", "Bearer SECRET", runnerPayload)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"failed"`) || strings.Contains(w.Body.String(), "SECRET") || strings.Contains(w.Body.String(), "/home") {
		t.Fatal(w.Body.String())
	}
}
func TestRunnerCapacityKeepsExistingIdempotency(t *testing.T) {
	b := &fakeRunnerBackend{release: make(chan struct{})}
	s := readyRunner(b)
	defer s.Drain()
	s.mu.Lock()
	for i := 0; i < 1024; i++ {
		done := make(chan struct{})
		close(done)
		s.jobs[fmt.Sprint(i)] = &runnerJob{status: "completed", cancel: func() {}, done: done}
	}
	s.mu.Unlock()
	if w := requestRunner(s, "/dispatch", "Bearer SECRET", runnerPayload); w.Code != 503 {
		t.Fatal(w.Code)
	}
	if b.calls.Load() != 0 {
		t.Fatal("capacity exceeded")
	}
}

func TestRunnerActiveCeilingAndExistingRetryRules(t *testing.T) {
	b := &fakeRunnerBackend{release: make(chan struct{})}
	s := readyRunner(b)
	defer s.Drain()
	for i := 0; i < 16; i++ {
		body := strings.Replace(runnerPayload, `"job"`, fmt.Sprintf(`"job-%d"`, i), 1)
		if w := requestRunner(s, "/dispatch", "Bearer SECRET", body); w.Code != 200 {
			t.Fatal(w.Code)
		}
	}
	s.mu.Lock()
	s.jobs["org-a/job-0"].status = "cancelled"
	s.mu.Unlock()
	if w := requestRunner(s, "/dispatch", "Bearer SECRET", runnerPayload); w.Code != 503 {
		t.Fatal(w.Code)
	}
	if w := requestRunner(s, "/dispatch", "Bearer SECRET", strings.Replace(runnerPayload, `"job"`, `"job-0"`, 1)); w.Code != 200 {
		t.Fatal(w.Code)
	}
	close(b.release)
}

func TestRunnerConfigSelectionAndRedactedErrors(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("HEV_CONFIG", "")
	if c, err := LoadRunnerConfig(""); err != nil || c.Driver != "" {
		t.Fatal(c, err)
	}
	path := filepath.Join(home, ".hev", "config.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("driver=\"sandbox\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if c, err := LoadRunnerConfig(""); err != nil || c.Driver != "sandbox" {
		t.Fatal(c, err)
	}
	if err := os.WriteFile(path, []byte("SECRET invalid /home/private"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadRunnerConfig(path); err == nil || strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), home) {
		t.Fatal(err)
	}
}
