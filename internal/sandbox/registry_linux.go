//go:build linux

package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type runtimeRecord struct {
	PID      int
	Start    string
	Dir      string
	Snapshot string
	Active   Active
	Created  time.Time
}

func processStart(pid int) string {
	b, e := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if e != nil {
		return ""
	}
	i := strings.LastIndex(string(b), ")")
	if i < 0 {
		return ""
	}
	f := strings.Fields(string(b)[i+1:])
	if len(f) < 20 {
		return ""
	}
	return f[19]
}
func validRecord(r runtimeRecord) bool {
	return r.PID > 0 && r.Start != "" && processStart(r.PID) == r.Start && strings.HasPrefix(filepath.Base(r.Dir), "hev-"+r.Active.ID+"-")
}
func activeList(s Store) []Active {
	a := []Active{}
	entries, _ := os.ReadDir(filepath.Join(s.Dir, "active"))
	for _, d := range entries {
		if len(a) >= 128 {
			break
		}
		if d.IsDir() {
			continue
		}
		b, e := os.ReadFile(filepath.Join(s.Dir, "active", d.Name()))
		if e != nil {
			continue
		}
		var r runtimeRecord
		if json.Unmarshal(b, &r) != nil || !validRecord(r) {
			continue
		}
		x := r.Active
		if !strings.HasPrefix(x.ID, "sbx-") || Component(x.ID) != nil || Component(x.Name) != nil || (x.Repo != "" && func() bool { _, e := RepoKey(x.Repo); return e != nil }()) {
			continue
		}
		x.AgeSeconds = int64(time.Since(r.Created).Seconds())
		a = append(a, x)
	}
	return a
}
func (s Store) Remove(id string) error {
	if Component(id) != nil || !strings.HasPrefix(id, "sbx-") {
		return errors.New("sandbox: invalid sandbox ID")
	}
	path := filepath.Join(s.Dir, "active", id+".json")
	b, e := os.ReadFile(path)
	if e != nil {
		return errors.New("sandbox: sandbox not found")
	}
	var r runtimeRecord
	if json.Unmarshal(b, &r) != nil || !validRecord(r) || r.Active.ID != id {
		return errors.New("sandbox: stale sandbox registration")
	}
	// Process birth time prevents PID reuse from targeting an unrelated worker.
	if e = syscall.Kill(r.PID, syscall.SIGKILL); e != nil {
		return errors.New("sandbox: stop failed")
	}
	end := time.Now().Add(5 * time.Second)
	for validRecord(r) && time.Now().Before(end) {
		time.Sleep(10 * time.Millisecond)
	}
	if validRecord(r) {
		return errors.New("sandbox: stop deadline")
	}
	os.RemoveAll(r.Dir)
	os.Remove(path)
	return nil
}
func leased(p string) bool {
	f, e := os.OpenFile(filepath.Join(p, ".lease"), os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return true
	}
	defer f.Close()
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return true
	}
	syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}

// Lock acquisition is bounded; a stalled operation cannot hang other callers.
func (s Store) lock(ctx context.Context, name string) (func(), error) {
	if os.MkdirAll(s.Dir, 0700) != nil {
		return nil, errors.New("sandbox: cannot open control store")
	}
	f, e := os.OpenFile(filepath.Join(s.Dir, name), os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return nil, errors.New("sandbox: cannot open control lock")
	}
	end := time.Now().Add(10 * time.Second)
	for {
		if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
			return func() { syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
		}
		if time.Now().After(end) {
			f.Close()
			return nil, errors.New("sandbox: control lock deadline")
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, errors.New("sandbox: control lock canceled")
		case <-time.After(10 * time.Millisecond):
		}
	}
}
func (s Store) cleanStale() {
	entries, _ := os.ReadDir(filepath.Join(s.Dir, "active"))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		path := filepath.Join(s.Dir, "active", entry.Name())
		b, _ := os.ReadFile(path)
		var r runtimeRecord
		if json.Unmarshal(b, &r) != nil || validRecord(r) {
			continue
		}
		if Component(r.Active.ID) != nil || !strings.HasPrefix(r.Active.ID, "sbx-") || filepath.Dir(r.Dir) != os.TempDir() || !strings.HasPrefix(filepath.Base(r.Dir), "hev-"+r.Active.ID+"-") {
			continue
		}
		os.RemoveAll(r.Dir)
		os.Remove(path)
	}
}
