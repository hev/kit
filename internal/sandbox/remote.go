package sandbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const remoteTimeout = 20 * time.Minute
const objectTimeout = 10 * time.Minute
const maxSnapshotFile int64 = 32 << 30
const maxSnapshotBytes int64 = 64 << 30
const maxManifestBytes = 64 << 10

var errRemoteIntegrity = errors.New("sandbox: remote artifact integrity mismatch")

var snapshotFiles = []string{"memory", "state", "rootfs.ext4", "vmlinux", "firecracker"}

type FileDigest struct {
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

// SnapshotRef selects a golden snapshot, never a runtime or arbitrary path.
type SnapshotRef struct{ Repo, Base, Profile, Size string }

func (r SnapshotRef) validate() error {
	if Component(r.Profile) != nil || mRecipe(Manifest{Size: r.Size}).Validate() != nil {
		return errors.New("sandbox: invalid snapshot selection")
	}
	if r.Repo == "" {
		if r.Base != "" {
			return errors.New("sandbox: base requires repo")
		}
	} else {
		if _, e := RepoKey(r.Repo); e != nil {
			return e
		}
		if Component(r.Base) != nil {
			return errors.New("sandbox: invalid snapshot base")
		}
	}
	return nil
}
func (r SnapshotRef) pointer() string {
	if r.Size == "standard" {
		return "current"
	}
	return "current-" + r.Size
}
func (r SnapshotRef) key() string {
	if r.Repo == "" {
		return "base/" + r.Profile + "/" + r.Size + "/"
	}
	k, _ := RepoKey(r.Repo)
	// Sizes and profiles have independent Firecracker state.
	return "repos/" + k + "/" + r.Base + "/" + r.Profile + "/" + r.Size + "/"
}
func (r SnapshotRef) matches(m Manifest) bool {
	return m.Version == 1 && m.Repo == r.Repo && m.Base == r.Base && m.Profile == r.Profile && m.Size == r.Size
}
func (s Store) exact(r SnapshotRef) (string, error) {
	if e := r.validate(); e != nil {
		return "", e
	}
	slot, e := s.slot(r.Repo, r.Base, r.Profile)
	if e != nil {
		return "", e
	}
	target, e := os.Readlink(filepath.Join(slot, r.pointer()))
	legacy := false
	if os.IsNotExist(e) && r.Repo != "" && r.Size != "standard" {
		target, e = os.Readlink(filepath.Join(slot, "current"))
		legacy = true
	}
	if e != nil {
		return "", e
	}
	if Component(target) != nil || !strings.HasPrefix(target, "sbx-") {
		return "", errors.New("sandbox: unsafe snapshot pointer")
	}
	p := filepath.Join(slot, target)
	st, e := os.Lstat(p)
	if e != nil {
		return "", e
	}
	if !st.IsDir() {
		return "", errors.New("sandbox: unsafe snapshot generation")
	}
	b, e := readLocalManifest(p)
	if e != nil {
		return "", e
	}
	var m Manifest
	if json.Unmarshal(b, &m) == nil && m.Version == 1 && m.Repo == r.Repo && m.Base == r.Base && (m.Profile != r.Profile || m.Size != r.Size) {
		if legacy || r.Repo != "" {
			return "", os.ErrNotExist
		}
	}
	if json.Unmarshal(b, &m) != nil || !r.matches(m) {
		return "", errors.New("sandbox: snapshot selection mismatch")
	}
	return p, nil
}
func readLocalManifest(p string) ([]byte, error) {
	f, e := openArtifact(p, "manifest.json")
	if e != nil {
		return nil, e
	}
	defer f.Close()
	b, e := io.ReadAll(io.LimitReader(f, maxManifestBytes+1))
	if e != nil || len(b) > maxManifestBytes {
		return nil, errors.New("sandbox: invalid snapshot manifest")
	}
	return b, nil
}
func openArtifact(p, name string) (*os.File, error) {
	path := filepath.Join(p, name)
	st, e := os.Lstat(path)
	if e != nil || !st.Mode().IsRegular() {
		return nil, errors.New("sandbox: snapshot artifact unavailable or unsafe")
	}
	f, e := os.Open(path)
	if e != nil {
		return nil, errors.New("sandbox: cannot read snapshot artifact")
	}
	actual, e := f.Stat()
	if e != nil || !os.SameFile(st, actual) {
		f.Close()
		return nil, errors.New("sandbox: snapshot artifact changed")
	}
	return f, nil
}
func checkedCopy(ctx context.Context, w io.Writer, r io.Reader, limit int64) (int64, error) {
	buf := make([]byte, 1<<20)
	var total int64
	for {
		if ctx.Err() != nil {
			return total, errors.New("sandbox: snapshot transfer deadline")
		}
		n, e := r.Read(buf)
		if n > 0 {
			total += int64(n)
			if total > limit {
				return total, errors.New("sandbox: snapshot exceeds limit")
			}
			if _, we := w.Write(buf[:n]); we != nil {
				return total, errors.New("sandbox: snapshot write failed")
			}
		}
		if e == io.EOF {
			return total, nil
		}
		if e != nil {
			return total, errors.New("sandbox: snapshot stream failed")
		}
		if n == 0 {
			return total, errors.New("sandbox: snapshot stream stalled")
		}
	}
}
func hashStream(ctx context.Context, r io.Reader, limit int64) (FileDigest, error) {
	h := sha256.New()
	n, e := checkedCopy(ctx, h, r, limit)
	return FileDigest{hex.EncodeToString(h.Sum(nil)), n}, e
}
func validFiles(m Manifest) bool {
	if len(m.Files) != len(snapshotFiles) {
		return false
	}
	var total int64
	for _, name := range snapshotFiles {
		d, ok := m.Files[name]
		if !ok || d.Bytes <= 0 || d.Bytes > maxSnapshotFile || len(d.SHA256) != 64 {
			return false
		}
		b, e := hex.DecodeString(d.SHA256)
		if e != nil || hex.EncodeToString(b) != d.SHA256 {
			return false
		}
		total += d.Bytes
	}
	return total <= maxSnapshotBytes
}

// Sync is explicit and injectable, so network-free stores remain network-free.
// It publishes manifests last and addresses payloads by digest. An interrupted
// push cannot replace bytes referenced by the previous remote manifest.
type Sync struct {
	Store  Store
	Config RemoteConfig
	Remote RemoteStore
}

func (s Store) RemoteSync() (Sync, error) {
	c, e := LoadRemoteConfig()
	if e != nil {
		return Sync{}, e
	}
	if c.Bucket == "" {
		return Sync{Store: s, Config: c}, nil
	}
	remote, e := NewS3Remote(c)
	return Sync{s, c, remote}, e
}
func (x Sync) ready(r SnapshotRef) (Sync, error) {
	if e := r.validate(); e != nil {
		return x, e
	}
	c, e := x.Config.normalized()
	if e != nil {
		return x, e
	}
	x.Config = c
	if c.Bucket == "" || x.Remote == nil {
		return x, errors.New("sandbox: S3 remote disabled")
	}
	return x, nil
}
func (x Sync) objectKey(r SnapshotRef, d FileDigest) string {
	return x.Config.Prefix + r.key() + "objects/" + d.SHA256
}
func (x Sync) manifest(ctx context.Context, r SnapshotRef) (Manifest, error) {
	var m Manifest
	ctx, cancel := context.WithTimeout(ctx, objectTimeout)
	defer cancel()
	f, e := x.Remote.Get(ctx, x.Config.Prefix+r.key()+"manifest.json")
	if e != nil {
		if errors.Is(e, ErrRemoteNotFound) {
			return m, ErrRemoteNotFound
		}
		return m, errors.New("sandbox: remote manifest unavailable")
	}
	defer f.Close()
	var b bytes.Buffer
	if _, e = checkedCopy(ctx, &b, f, maxManifestBytes); e != nil {
		return m, e
	}
	if json.Unmarshal(b.Bytes(), &m) != nil || !r.matches(m) || !validFiles(m) {
		return m, errors.New("sandbox: invalid remote manifest")
	}
	return m, nil
}
func (x Sync) remoteDigest(ctx context.Context, key string, want FileDigest) error {
	ctx, cancel := context.WithTimeout(ctx, objectTimeout)
	defer cancel()
	f, e := x.Remote.Get(ctx, key)
	if e != nil {
		if errors.Is(e, ErrRemoteNotFound) {
			return ErrRemoteNotFound
		}
		return errors.New("sandbox: remote artifact unavailable")
	}
	defer f.Close()
	got, e := hashStream(ctx, f, want.Bytes)
	if e != nil || got != want {
		return errRemoteIntegrity
	}
	return nil
}
func (x Sync) Push(ctx context.Context, r SnapshotRef) error {
	x, e := x.ready(r)
	if e != nil {
		return e
	}
	ctx, cancel := context.WithTimeout(ctx, remoteTimeout)
	defer cancel()
	p, e := x.Store.exact(r)
	if e != nil {
		return errors.New("sandbox: local snapshot unavailable")
	}
	b, e := readLocalManifest(p)
	if e != nil {
		return e
	}
	var m Manifest
	json.Unmarshal(b, &m)
	files := map[string]FileDigest{}
	for _, name := range snapshotFiles {
		f, e := openArtifact(p, name)
		if e != nil {
			return e
		}
		d, e := hashStream(ctx, f, maxSnapshotFile)
		f.Close()
		if e != nil {
			return e
		}
		files[name] = d
	}
	if len(m.Files) > 0 {
		if !validFiles(m) {
			return errors.New("sandbox: invalid local integrity manifest")
		}
		for name, d := range files {
			if m.Files[name] != d {
				return errors.New("sandbox: local artifact integrity mismatch")
			}
		}
	}
	m.Files = files
	if !validFiles(m) {
		return errors.New("sandbox: invalid snapshot artifact sizes")
	}
	for _, name := range snapshotFiles {
		d := files[name]
		key := x.objectKey(r, d)
		if e = x.remoteDigest(ctx, key, d); e == nil {
			continue
		} else if !errors.Is(e, ErrRemoteNotFound) && !errors.Is(e, errRemoteIntegrity) {
			return e
		}
		f, e := openArtifact(p, name)
		if e != nil {
			return e
		}
		op, stop := context.WithTimeout(ctx, objectTimeout)
		h := sha256.New()
		e = x.Remote.Put(op, key, io.TeeReader(f, h), d.Bytes)
		stop()
		f.Close()
		if e != nil {
			return errors.New("sandbox: remote artifact upload failed")
		}
		if hex.EncodeToString(h.Sum(nil)) != d.SHA256 {
			return errors.New("sandbox: local artifact changed during upload")
		}
		if e = x.remoteDigest(ctx, key, d); e != nil {
			return e
		}
	}
	b, e = json.Marshal(m)
	if e != nil {
		return errors.New("sandbox: cannot encode snapshot manifest")
	}
	sum := sha256.Sum256(b)
	manifestKey := x.Config.Prefix + r.key() + "manifest.json"
	digest := FileDigest{hex.EncodeToString(sum[:]), int64(len(b))}
	if e = x.remoteDigest(ctx, manifestKey, digest); e == nil {
		return nil
	} else if !errors.Is(e, ErrRemoteNotFound) && !errors.Is(e, errRemoteIntegrity) {
		return e
	}
	op, stop := context.WithTimeout(ctx, objectTimeout)
	defer stop()
	if e = x.Remote.Put(op, x.Config.Prefix+r.key()+"manifest.json", bytes.NewReader(b), int64(len(b))); e != nil {
		return errors.New("sandbox: remote manifest upload failed")
	}
	// Verify the exact manifest bytes too, rather than trusting upload success.
	return x.remoteDigest(ctx, manifestKey, digest)
}
func (x Sync) Pull(ctx context.Context, r SnapshotRef) error { return x.pull(ctx, r, false) }
func (x Sync) pull(ctx context.Context, r SnapshotRef, onlyMissing bool) error {
	x, e := x.ready(r)
	if e != nil {
		return e
	}
	ctx, cancel := context.WithTimeout(ctx, remoteTimeout)
	defer cancel()
	unlock, e := x.Store.remoteLock(ctx, r)
	if e != nil {
		return e
	}
	defer unlock()
	if onlyMissing {
		if _, e = x.Store.exact(r); e == nil {
			return nil
		} else if !os.IsNotExist(e) {
			return errors.New("sandbox: local snapshot invalid")
		}
	}
	m, e := x.manifest(ctx, r)
	if e != nil {
		return e
	}
	_, e = x.Store.publish(m, r.pointer(), func(stage string) error {
		for _, name := range snapshotFiles {
			d := m.Files[name]
			op, stop := context.WithTimeout(ctx, objectTimeout)
			remote, e := x.Remote.Get(op, x.objectKey(r, d))
			if e != nil {
				stop()
				return errors.New("sandbox: remote artifact unavailable")
			}
			mode := os.FileMode(0600)
			if name == "firecracker" {
				mode = 0700
			}
			local, e := os.OpenFile(filepath.Join(stage, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
			if e != nil {
				remote.Close()
				stop()
				return errors.New("sandbox: cannot stage remote artifact")
			}
			h := sha256.New()
			n, e := checkedCopy(op, io.MultiWriter(local, h), remote, d.Bytes)
			syncErr := local.Sync()
			closeErr := local.Close()
			remote.Close()
			stop()
			if e != nil || syncErr != nil || closeErr != nil || n != d.Bytes || hex.EncodeToString(h.Sum(nil)) != d.SHA256 {
				return errors.New("sandbox: downloaded artifact integrity mismatch")
			}
		}
		return nil
	})
	return e
}

// ResolveSnapshot is the restore preparation boundary; it is also testable on
// hosts without KVM. Invalid local/remote snapshots never trigger a fallback.
func (x Sync) ResolveSnapshot(ctx context.Context, r SnapshotRef) (string, error) {
	if e := r.validate(); e != nil {
		return "", e
	}
	candidates := []SnapshotRef{r}
	if r.Repo != "" {
		candidates = append(candidates, SnapshotRef{Profile: r.Profile, Size: r.Size})
	}
	for _, candidate := range candidates {
		p, e := x.Store.exact(candidate)
		if e == nil {
			return p, nil
		}
		if !os.IsNotExist(e) {
			return "", errors.New("sandbox: local snapshot invalid")
		}
		if x.Config.Bucket != "" {
			if e = x.pull(ctx, candidate, true); e == nil {
				p, e = x.Store.exact(candidate)
				if e != nil {
					return "", errors.New("sandbox: pulled snapshot unavailable")
				}
				return p, nil
			} else if !errors.Is(e, ErrRemoteNotFound) {
				return "", e
			}
		}
	}
	return "", errors.New("sandbox: snapshot unavailable; build or pull the golden snapshot")
}
