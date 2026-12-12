package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"time"
)

type Store struct{ Dir string }
type Manifest struct {
	Version int                   `json:"version"`
	Files   map[string]FileDigest `json:"files,omitempty"`
	Profile string                `json:"profile"`
	Repo    string                `json:"repo,omitempty"`
	Base    string                `json:"base,omitempty"`
	Size    string                `json:"size"`
	Created time.Time             `json:"created"`
}
type Snapshot struct {
	Manifest
	AgeSeconds int64 `json:"age_seconds"`
	Bytes      int64 `json:"bytes"`
}
type Active struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Repo       string `json:"repo"`
	Size       string `json:"size"`
	State      string `json:"state"`
	AgeSeconds int64  `json:"age_seconds"`
}
type Inventory struct {
	Active    []Active   `json:"active"`
	Snapshots []Snapshot `json:"snapshots"`
}

func DefaultStore() Store {
	d := os.Getenv("HEV_SANDBOX_DIR")
	if d == "" {
		h, _ := os.UserHomeDir()
		d = filepath.Join(h, ".hev", "sandboxes")
	}
	return Store{d}
}
func ID() string {
	b := make([]byte, 8)
	if _, e := rand.Read(b); e != nil {
		panic("sandbox entropy unavailable")
	}
	return "sbx-" + hex.EncodeToString(b)
}
func (s Store) slot(repo, base, profile string) (string, error) {
	if e := Component(profile); e != nil {
		return "", e
	}
	if repo == "" {
		return filepath.Join(s.Dir, "base", profile), nil
	}
	k, e := RepoKey(repo)
	if e != nil {
		return "", e
	}
	if e = Component(base); e != nil {
		return "", e
	}
	return filepath.Join(s.Dir, "repos", k, base), nil
}

// Publish only exposes an immutable generation after capture and manifest sync.
// A failed callback cannot change current. Restorers resolve current exactly once.
func (s Store) Publish(m Manifest, capture func(string) error) (string, error) {
	return s.publish(m, "current", capture)
}
func (s Store) publish(m Manifest, pointerName string, capture func(string) error) (string, error) {
	if mRecipe(m).Validate() != nil {
		return "", errors.New("sandbox: invalid snapshot size")
	}
	slot, e := s.slot(m.Repo, m.Base, m.Profile)
	if e != nil {
		return "", e
	}
	if e = os.MkdirAll(slot, 0700); e != nil {
		return "", errors.New("sandbox: cannot create snapshot store")
	}
	gen := ID()
	stage := filepath.Join(slot, ".pending-"+gen)
	dest := filepath.Join(slot, gen)
	if e = os.Mkdir(stage, 0700); e != nil {
		return "", errors.New("sandbox: cannot stage snapshot")
	}
	defer os.RemoveAll(stage)
	if e = capture(stage); e != nil {
		return "", errors.New("sandbox: capture failed: " + Redact(e.Error()))
	}
	m.Version = 1
	m.Created = time.Now().UTC()
	b, _ := json.Marshal(m)
	f, e := os.OpenFile(filepath.Join(stage, "manifest.json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if e != nil {
		return "", errors.New("sandbox: cannot write manifest")
	}
	_, e = f.Write(b)
	if e == nil {
		e = f.Sync()
	}
	ce := f.Close()
	if e != nil || ce != nil {
		return "", errors.New("sandbox: cannot sync manifest")
	}
	if e = os.Rename(stage, dest); e != nil {
		return "", errors.New("sandbox: cannot commit snapshot")
	}
	pointer := filepath.Join(slot, ".current-"+gen)
	defer os.Remove(pointer)
	if e = os.Symlink(gen, pointer); e != nil {
		return "", errors.New("sandbox: cannot stage snapshot pointer")
	}
	if e = os.Rename(pointer, filepath.Join(slot, pointerName)); e != nil {
		return "", errors.New("sandbox: cannot publish snapshot")
	}
	return dest, nil
}
func (s Store) current(repo, base, profile string) (string, error) {
	slot, e := s.slot(repo, base, profile)
	if e != nil {
		return "", e
	}
	target, e := os.Readlink(filepath.Join(slot, "current"))
	if e != nil {
		return "", e
	}
	if Component(target) != nil || len(target) < 4 || target[:4] != "sbx-" {
		return "", errors.New("sandbox: unsafe snapshot pointer")
	}
	p := filepath.Join(slot, target)
	var m Manifest
	b, e := os.ReadFile(filepath.Join(p, "manifest.json"))
	if e != nil {
		return "", e
	}
	if json.Unmarshal(b, &m) != nil || m.Version != 1 || m.Repo != repo || m.Base != base || m.Profile != profile {
		return "", errors.New("sandbox: invalid snapshot manifest")
	}
	return p, nil
}
func (s Store) Resolve(repo, base, profile string) (string, error) {
	if repo != "" {
		if _, e := s.slot(repo, base, profile); e != nil {
			return "", e
		}
		p, e := s.current(repo, base, profile)
		if e == nil {
			return p, nil
		}
		if !os.IsNotExist(e) {
			return "", errors.New("sandbox: warm snapshot invalid")
		}
	}
	p, e := s.current("", "", profile)
	if e != nil {
		return "", errors.New("sandbox: base snapshot unavailable; run hev sandbox build")
	}
	return p, nil
}
func (s Store) List() (Inventory, error) {
	inv := Inventory{Active: []Active{}, Snapshots: []Snapshot{}}
	inv.Active = activeList(s)
	e := filepath.WalkDir(s.Dir, func(p string, d os.DirEntry, e error) error {
		if e != nil {
			if os.IsNotExist(e) {
				return nil
			}
			return errors.New("sandbox: cannot read store")
		}
		if d.IsDir() && len(d.Name()) > 0 && d.Name()[0] == '.' {
			return filepath.SkipDir
		}
		if d.Name() != "manifest.json" {
			return nil
		}
		b, e := os.ReadFile(p)
		if e != nil {
			return nil
		}
		var m Manifest
		if json.Unmarshal(b, &m) != nil || mRecipe(m).Validate() != nil || Component(m.Profile) != nil || (m.Repo != "" && func() bool { _, e := RepoKey(m.Repo); return e != nil }()) || (m.Base != "" && Component(m.Base) != nil) {
			return nil
		}
		snap := Snapshot{Manifest: m, AgeSeconds: int64(time.Since(m.Created).Seconds())}
		for _, f := range []string{"memory", "state", "rootfs.ext4", "vmlinux", "firecracker"} {
			if st, e := os.Stat(filepath.Join(filepath.Dir(p), f)); e == nil {
				snap.Bytes += st.Size()
			}
		}
		inv.Snapshots = append(inv.Snapshots, snap)
		return nil
	})
	sort.Slice(inv.Snapshots, func(i, j int) bool { return inv.Snapshots[i].Created.Before(inv.Snapshots[j].Created) })
	return inv, e
}

// Prune retains current generations and a grace period for restores which have
// resolved an older pointer. Live restores hold a lease for their generation.
func (s Store) Prune() (int, error) {
	unlock, err := s.lock(context.Background(), ".prune.lock")
	if err != nil {
		return 0, err
	}
	defer unlock()
	s.cleanStale()
	n := 0
	e := filepath.WalkDir(s.Dir, func(p string, d os.DirEntry, e error) error {
		if e != nil {
			if os.IsNotExist(e) {
				return nil
			}
			return errors.New("sandbox: cannot prune store")
		}
		if !d.IsDir() || len(d.Name()) < 4 || d.Name()[:4] != "sbx-" {
			return nil
		}
		// Prune only generations whose manifest names this exact managed slot.
		// A misplaced store root must never turn a similarly named host folder into
		// a deletion candidate.
		raw, readErr := os.ReadFile(filepath.Join(p, "manifest.json"))
		var manifest Manifest
		if readErr != nil || json.Unmarshal(raw, &manifest) != nil || manifest.Version != 1 || mRecipe(manifest).Validate() != nil {
			return filepath.SkipDir
		}
		slot, slotErr := s.slot(manifest.Repo, manifest.Base, manifest.Profile)
		if slotErr != nil || filepath.Clean(slot) != filepath.Clean(filepath.Dir(p)) {
			return filepath.SkipDir
		}
		st, e := d.Info()
		if e != nil {
			return errors.New("sandbox: cannot inspect snapshot")
		}
		referenced := false
		for _, pointer := range []string{"current", "current-small", "current-large"} {
			target, _ := os.Readlink(filepath.Join(filepath.Dir(p), pointer))
			referenced = referenced || target == d.Name()
		}
		if referenced || time.Since(st.ModTime()) < time.Hour || leased(p) {
			return filepath.SkipDir
		}
		if e = os.RemoveAll(p); e != nil {
			return errors.New("sandbox: cannot prune snapshot")
		}
		n++
		return filepath.SkipDir
	})
	return n, e
}
