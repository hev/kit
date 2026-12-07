package peers

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hev/kit/internal/dispatch"
	"github.com/hev/kit/internal/hevdnet"
	"github.com/hev/kit/internal/platformops"
)

// The idempotency store makes every hevd dispatch mutation happen at most
// once per key:
//
//   - the key and the request fingerprint are written durably (fsync'd file,
//     fsync'd directory) before the mutation starts;
//   - an exact replay of a finished key returns the recorded result;
//   - a replay of a key still running, or left pending by a hevd that died
//     mid-mutation, answers "outcome unknown" and never runs it again;
//   - the same key with a different request is refused;
//   - records expire after idemTTL and at most idemMax are kept; a full store
//     refuses new mutations before recording anything.
var (
	idemTTL      = 24 * time.Hour
	idemMax      = 1024
	idemReplay   = 256 << 10 // largest result kept for replay
	idemInflight = 16        // mutations running at once
)

type idemRecord struct {
	Key         string          `json:"key"`
	Fingerprint string          `json:"fingerprint"`
	Grant       string          `json:"grant"`
	Action      string          `json:"action"`
	Name        string          `json:"name,omitempty"`
	State       string          `json:"state"` // "pending" or "done"
	Created     time.Time       `json:"created"`
	Finished    time.Time       `json:"finished,omitzero"`
	Response    json.RawMessage `json:"response,omitempty"`
}

type idemStore struct {
	mu      sync.Mutex
	dir     string
	running map[string]chan struct{}
}

var errIdemConflict = errors.New("idempotency key reused with a different request")
var errIdemFull = errors.New("too many recent hevd mutations recorded; try again later")
var errIdemBusy = errors.New("too many hevd mutations running; try again later")

var idemStores sync.Map // dir -> *idemStore

func idempotency() *idemStore {
	dir := filepath.Join(filepath.Dir(hevdnet.ConfigPath()), "hevd", "idempotency")
	s, _ := idemStores.LoadOrStore(dir, &idemStore{dir: dir, running: map[string]chan struct{}{}})
	return s.(*idemStore)
}

// fingerprint binds a key to the principal (a grant ID, or "owner:" and
// the owner key's hash) and the exact request, so the same key with another
// credential or another body is a conflict.
func fingerprint(principal string, body any) string {
	b, _ := json.Marshal(body)
	h := sha256.New()
	h.Write([]byte(principal))
	h.Write([]byte{0})
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil))
}

// idemOutcome is what a mutation request gets back.
type idemOutcome struct {
	Response dispatch.Response
	Done     bool // false: still running or interrupted; outcome unknown
	Replay   bool
}

// do runs mutate at most once for key. It waits up to wait for the result;
// a mutation still running then is reported as not done. mutate runs on its
// own context, detached from the HTTP request, so a client that times out
// or disconnects cannot cut a launch in half.
func (s *idemStore) do(key string, rec idemRecord, wait time.Duration, mutate func() dispatch.Response) (idemOutcome, error) {
	s.mu.Lock()
	p := filepath.Join(s.dir, key+".json")
	var old idemRecord
	if b, err := os.ReadFile(p); err == nil {
		if json.Unmarshal(b, &old) != nil {
			s.mu.Unlock()
			// Unreadable is not "absent": never run it again.
			return idemOutcome{}, nil
		}
		s.mu.Unlock()
		if old.Fingerprint != rec.Fingerprint {
			return idemOutcome{}, errIdemConflict
		}
		if old.State != "done" {
			return s.await(key, wait, p)
		}
		var r dispatch.Response
		_ = json.Unmarshal(old.Response, &r)
		return idemOutcome{Response: r, Done: true, Replay: true}, nil
	} else if !os.IsNotExist(err) {
		s.mu.Unlock()
		return idemOutcome{}, errors.New("idempotency store unreadable")
	}
	if len(s.running) >= idemInflight {
		s.mu.Unlock()
		return idemOutcome{}, errIdemBusy
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		s.mu.Unlock()
		return idemOutcome{}, errors.New("idempotency store unwritable")
	}
	if n := s.prune(time.Now()); n >= idemMax {
		s.mu.Unlock()
		return idemOutcome{}, errIdemFull
	}
	rec.Key, rec.State, rec.Created = key, "pending", time.Now().UTC()
	if err := writeRecord(p, rec); err != nil {
		s.mu.Unlock()
		return idemOutcome{}, errors.New("idempotency store unwritable")
	}
	done := make(chan struct{})
	s.running[key] = done
	s.mu.Unlock()
	go func() {
		r := mutate()
		rec.State, rec.Finished = "done", time.Now().UTC()
		rec.Response, _ = json.Marshal(r)
		if len(rec.Response) > idemReplay {
			rec.Response, _ = json.Marshal(dispatch.Response{Error: "the original result is too large to replay; inspect the run"})
		}
		s.mu.Lock()
		_ = writeRecord(p, rec)
		delete(s.running, key)
		s.mu.Unlock()
		close(done)
	}()
	return s.await(key, wait, p)
}

// await waits for a running key, then reads its record.
func (s *idemStore) await(key string, wait time.Duration, p string) (idemOutcome, error) {
	s.mu.Lock()
	ch := s.running[key]
	s.mu.Unlock()
	if ch != nil {
		select {
		case <-ch:
		case <-time.After(wait):
			return idemOutcome{}, nil
		}
	}
	var rec idemRecord
	if b, err := os.ReadFile(p); err != nil || json.Unmarshal(b, &rec) != nil || rec.State != "done" {
		// Pending with nothing running: a hevd stopped mid-mutation.
		return idemOutcome{}, nil
	}
	var r dispatch.Response
	_ = json.Unmarshal(rec.Response, &r)
	return idemOutcome{Response: r, Done: true}, nil
}

// prune drops expired records, then the oldest finished ones above the cap,
// and returns how many remain. Running keys are never dropped. Caller holds mu.
func (s *idemStore) prune(now time.Time) int {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return 0
	}
	type kept struct {
		path    string
		created time.Time
		done    bool
	}
	var live []kept
	for _, f := range entries {
		key, ok := strings.CutSuffix(f.Name(), ".json")
		if !ok {
			continue
		}
		p := filepath.Join(s.dir, f.Name())
		if !hevdnet.ValidIdempotencyKey(key) {
			_ = os.Remove(p)
			continue
		}
		var rec idemRecord
		b, err := os.ReadFile(p)
		if err != nil || json.Unmarshal(b, &rec) != nil {
			if info, e := f.Info(); e == nil && now.Sub(info.ModTime()) > idemTTL {
				_ = os.Remove(p)
				continue
			}
			live = append(live, kept{p, now, false})
			continue
		}
		if s.running[key] == nil && now.Sub(rec.Created) > idemTTL {
			_ = os.Remove(p)
			continue
		}
		live = append(live, kept{p, rec.Created, rec.State == "done" && s.running[key] == nil})
	}
	sort.Slice(live, func(i, j int) bool { return live[i].created.Before(live[j].created) })
	n := len(live)
	for _, k := range live {
		if n < idemMax {
			break
		}
		if k.done {
			_ = os.Remove(k.path)
			n--
		}
	}
	return n
}

func writeRecord(p string, rec idemRecord) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return platformops.WriteFileAtomic(p, b, 0o600)
}
