package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

type memoryRemote struct {
	mu         sync.Mutex
	data       map[string][]byte
	gets, puts map[string]int
	fail       error
	truncate   string
	deadlines  bool
}

func newMemoryRemote() *memoryRemote {
	return &memoryRemote{data: map[string][]byte{}, gets: map[string]int{}, puts: map[string]int{}, deadlines: true}
}
func (m *memoryRemote) Get(ctx context.Context, k string) (io.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := ctx.Deadline()
	m.deadlines = m.deadlines && ok
	m.gets[k]++
	if m.fail != nil {
		return nil, m.fail
	}
	b, ok := m.data[k]
	if !ok {
		return nil, ErrRemoteNotFound
	}
	b = bytes.Clone(b)
	if k == m.truncate {
		b = b[:len(b)/2]
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}
func (m *memoryRemote) Put(ctx context.Context, k string, r io.Reader, n int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := ctx.Deadline()
	m.deadlines = m.deadlines && ok
	m.puts[k]++
	if m.fail != nil {
		return m.fail
	}
	b, e := io.ReadAll(r)
	if e != nil {
		return e
	}
	if int64(len(b)) != n {
		return io.ErrUnexpectedEOF
	}
	m.data[k] = b
	return nil
}
func fixture(t *testing.T, r SnapshotRef) (Store, string) {
	t.Helper()
	s := Store{t.TempDir()}
	m := Manifest{Profile: r.Profile, Repo: r.Repo, Base: r.Base, Size: r.Size}
	p, e := s.publish(m, r.pointer(), func(p string) error {
		for _, name := range snapshotFiles {
			if e := os.WriteFile(filepath.Join(p, name), []byte("fixture-"+name), 0600); e != nil {
				return e
			}
		}
		return nil
	})
	if e != nil {
		t.Fatal(e)
	}
	return s, p
}
func syncFixture(t *testing.T) (Sync, SnapshotRef, *memoryRemote) {
	t.Helper()
	r := SnapshotRef{Profile: "default", Size: "standard"}
	s, _ := fixture(t, r)
	m := newMemoryRemote()
	return Sync{s, RemoteConfig{Bucket: "test-bucket"}, m}, r, m
}
func TestRemoteRulePushPullIntegrityAndSkip(t *testing.T) {
	x, r, m := syncFixture(t)
	ctx := context.Background()
	if e := x.Push(ctx, r); e != nil {
		t.Fatal(e)
	}
	first := map[string]int{}
	for k, v := range m.puts {
		first[k] = v
	}
	if e := x.Push(ctx, r); e != nil {
		t.Fatal(e)
	}
	for k, v := range m.puts {
		if v != first[k] {
			t.Fatalf("matching payload uploaded again: %s", k)
		}
	}
	x.Store = Store{t.TempDir()}
	if e := x.Pull(ctx, r); e != nil {
		t.Fatal(e)
	}
	p, e := x.Store.exact(r)
	if e != nil {
		t.Fatal(e)
	}
	for _, name := range snapshotFiles {
		b, e := os.ReadFile(filepath.Join(p, name))
		if e != nil || string(b) != "fixture-"+name {
			t.Fatal(name, e)
		}
	}
	st, _ := os.Stat(filepath.Join(p, "firecracker"))
	if st.Mode()&0100 == 0 {
		t.Fatal("VMM not executable")
	}
	if !m.deadlines {
		t.Fatal("operation without deadline")
	}
	for k := range m.data {
		if !strings.Contains(k, "base/default/standard/") {
			t.Fatalf("unexpected remote scope: %s", k)
		}
	}
}
func TestRemoteRuleInvalidPullPreservesCurrentAndCleansStage(t *testing.T) {
	for _, failure := range []string{"digest", "truncated", "missing-payload", "missing-manifest", "bad-manifest", "extra-file", "traversal", "oversize"} {
		t.Run(failure, func(t *testing.T) {
			x, r, m := syncFixture(t)
			ctx := context.Background()
			if e := x.Push(ctx, r); e != nil {
				t.Fatal(e)
			}
			manifestKey := "sandboxes/" + r.key() + "manifest.json"
			var manifest Manifest
			json.Unmarshal(m.data[manifestKey], &manifest)
			object := "sandboxes/" + r.key() + "objects/" + manifest.Files["memory"].SHA256
			switch failure {
			case "digest":
				m.data[object] = bytes.Repeat([]byte("x"), len(m.data[object]))
			case "truncated":
				m.truncate = object
			case "missing-payload":
				delete(m.data, object)
			case "missing-manifest":
				delete(m.data, manifestKey)
			case "bad-manifest":
				m.data[manifestKey] = []byte(`{"version":1}`)
			case "extra-file":
				manifest.Files["credentials"] = manifest.Files["memory"]
			case "traversal":
				delete(manifest.Files, "memory")
				manifest.Files["../memory"] = FileDigest{SHA256: strings.Repeat("0", 64), Bytes: 10}
			case "oversize":
				d := manifest.Files["memory"]
				d.Bytes = maxSnapshotFile + 1
				manifest.Files["memory"] = d
			}
			if failure == "extra-file" || failure == "traversal" || failure == "oversize" {
				m.data[manifestKey], _ = json.Marshal(manifest)
			}
			prior, e := x.Store.exact(r)
			if e != nil {
				t.Fatal(e)
			}
			if e = x.Pull(ctx, r); e == nil {
				t.Fatal("invalid pull accepted")
			}
			after, e := x.Store.exact(r)
			if e != nil || prior != after {
				t.Fatal("failed pull replaced current", e)
			}
			slot, _ := x.Store.slot(r.Repo, r.Base, r.Profile)
			entries, _ := os.ReadDir(slot)
			for _, entry := range entries {
				if strings.HasPrefix(entry.Name(), ".pending-") {
					t.Fatal("stage leaked")
				}
			}
		})
	}
}
func TestRemoteRuleSuccessfulPullSwapsCurrent(t *testing.T) {
	x, r, _ := syncFixture(t)
	if e := x.Push(context.Background(), r); e != nil {
		t.Fatal(e)
	}
	prior, _ := x.Store.exact(r)
	if e := x.Pull(context.Background(), r); e != nil {
		t.Fatal(e)
	}
	current, e := x.Store.exact(r)
	if e != nil || current == prior {
		t.Fatal("successful pull did not swap current", e)
	}
	if _, e = os.Stat(prior); e != nil {
		t.Fatal("old generation removed", e)
	}
}
func TestRemoteRulePullOnMissSingleFlight(t *testing.T) {
	x, r, m := syncFixture(t)
	if e := x.Push(context.Background(), r); e != nil {
		t.Fatal(e)
	}
	m.gets = map[string]int{}
	x.Store = Store{t.TempDir()}
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, e := x.ResolveSnapshot(context.Background(), r); e != nil {
				t.Error(e)
			}
		}()
	}
	wg.Wait()
	for k, n := range m.gets {
		if n != 1 {
			t.Fatalf("%s downloaded %d times", k, n)
		}
	}
	if len(m.gets) != 6 {
		t.Fatalf("expected manifest and five artifacts, got %d", len(m.gets))
	}
}
func TestRemoteRuleRepoFallbackAndDisabled(t *testing.T) {
	x, r, m := syncFixture(t)
	if e := x.Push(context.Background(), r); e != nil {
		t.Fatal(e)
	}
	x.Store = Store{t.TempDir()}
	r.Repo = "owner/repo"
	r.Base = "main"
	p, e := x.ResolveSnapshot(context.Background(), r)
	if e != nil || !strings.Contains(p, "base") {
		t.Fatal("repo missing must fall back", e)
	}
	x.Store = Store{t.TempDir()}
	x.Config.Bucket = ""
	m.gets = map[string]int{}
	if _, e = x.ResolveSnapshot(context.Background(), r); e == nil {
		t.Fatal("missing local snapshot accepted")
	}
	if len(m.gets) != 0 {
		t.Fatal("disabled remote made requests")
	}
	baseRef := SnapshotRef{Profile: r.Profile, Size: r.Size}
	x.Store, _ = fixture(t, baseRef)
	if _, e = x.ResolveSnapshot(context.Background(), r); e != nil {
		t.Fatal("disabled remote must keep local fallback", e)
	}
	if len(m.gets) != 0 {
		t.Fatal("local fallback made requests")
	}
}
func TestRemoteRuleRepoIntegrityFailureDoesNotFallback(t *testing.T) {
	x, r, m := syncFixture(t)
	if e := x.Push(context.Background(), r); e != nil {
		t.Fatal(e)
	}
	r.Repo = "owner/repo"
	r.Base = "main"
	m.data["sandboxes/"+r.key()+"manifest.json"] = []byte("corrupt")
	x.Store = Store{t.TempDir()}
	m.gets = map[string]int{}
	if _, e := x.ResolveSnapshot(context.Background(), r); e == nil {
		t.Fatal("corrupt repo accepted")
	}
	if len(m.gets) != 1 {
		t.Fatal("integrity error fell back to base")
	}
}
func TestRemoteRulePushRefusesUnsafeArtifacts(t *testing.T) {
	for _, failure := range []string{"symlink", "directory", "missing", "digest"} {
		t.Run(failure, func(t *testing.T) {
			x, r, m := syncFixture(t)
			p, _ := x.Store.exact(r)
			file := filepath.Join(p, "memory")
			switch failure {
			case "symlink":
				os.Remove(file)
				os.Symlink(filepath.Join(t.TempDir(), "credentials"), file)
			case "directory":
				os.Remove(file)
				os.Mkdir(file, 0700)
			case "missing":
				os.Remove(file)
			case "digest":
				b, _ := readLocalManifest(p)
				var manifest Manifest
				json.Unmarshal(b, &manifest)
				manifest.Files = map[string]FileDigest{}
				for _, name := range snapshotFiles {
					f, e := openArtifact(p, name)
					if e != nil {
						t.Fatal(e)
					}
					d, e := hashStream(context.Background(), f, maxSnapshotFile)
					f.Close()
					if e != nil {
						t.Fatal(e)
					}
					manifest.Files[name] = d
				}
				d := manifest.Files["memory"]
				d.SHA256 = strings.Repeat("0", 64)
				manifest.Files["memory"] = d
				b, _ = json.Marshal(manifest)
				os.WriteFile(filepath.Join(p, "manifest.json"), b, 0600)
			}
			if e := x.Push(context.Background(), r); e == nil {
				t.Fatal("unsafe push accepted")
			}
			if len(m.puts) != 0 {
				t.Fatal("unsafe push wrote remote data")
			}
		})
	}
}
func TestRemoteRuleErrorsAreRedactedAndBounded(t *testing.T) {
	x, r, m := syncFixture(t)
	secret := "AWS_SECRET_ACCESS_KEY=secret AWS_SESSION_TOKEN=token https://s3.invalid/x?X-Amz-Signature=secret /home/host/private"
	m.fail = errors.New(secret)
	for _, fn := range []func(context.Context, SnapshotRef) error{x.Push, x.Pull} {
		e := fn(context.Background(), r)
		if e == nil || strings.Contains(e.Error(), "secret") || strings.Contains(e.Error(), "token") || strings.Contains(e.Error(), "https:") || strings.Contains(e.Error(), "/home/") {
			t.Fatal("unsafe error", e)
		}
	}
	if !m.deadlines {
		t.Fatal("unbounded network operation")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if e := x.Pull(ctx, r); e == nil {
		t.Fatal("canceled pull accepted")
	}
}
func TestRemoteRuleConfiguration(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, key := range []string{"HEV_SANDBOX_S3_BUCKET", "HEV_SANDBOX_S3_PREFIX", "HEV_SANDBOX_S3_REGION", "AWS_REGION", "AWS_DEFAULT_REGION"} {
		t.Setenv(key, "")
	}
	c, e := LoadRemoteConfig()
	if e != nil || c.Bucket != "" || c.Prefix != "sandboxes/" {
		t.Fatal(c, e)
	}
	// LookupEnv intentionally permits an empty bucket to disable a file setting.
	os.MkdirAll(filepath.Join(os.Getenv("HOME"), ".hev"), 0700)
	os.WriteFile(filepath.Join(os.Getenv("HOME"), ".hev", "config.toml"), []byte("[sandbox]\ns3_bucket='file-bucket'\ns3_prefix='team//golden/'\ns3_region='us-west-2'\n"), 0600)
	os.Unsetenv("HEV_SANDBOX_S3_BUCKET")
	os.Unsetenv("HEV_SANDBOX_S3_PREFIX")
	os.Unsetenv("HEV_SANDBOX_S3_REGION")
	c, e = LoadRemoteConfig()
	if e != nil || c.Bucket != "file-bucket" || c.Prefix != "team/golden/" || c.Region != "us-west-2" {
		t.Fatal(c, e)
	}
	t.Setenv("HEV_SANDBOX_S3_BUCKET", "")
	c, e = LoadRemoteConfig()
	if e != nil || c.Bucket != "" {
		t.Fatal("empty override must disable", c, e)
	}
	for _, bucket := range []string{"ab", "UPPERCASE", "192.168.1.1", "bad..bucket", "bad.-bucket", "xn--bucket", "bucket--x-s3", "/home/private"} {
		if _, e = (RemoteConfig{Bucket: bucket}).normalized(); e == nil {
			t.Fatal("invalid bucket accepted", bucket)
		}
	}
	for _, prefix := range []string{"../outside", "safe/../outside", "/absolute", "safe\\outside", "./safe"} {
		if _, e = (RemoteConfig{Prefix: prefix}).normalized(); e == nil {
			t.Fatal("invalid prefix accepted", prefix)
		}
	}
	for _, bucket := range []string{"abc", "golden-snapshots.123"} {
		if _, e = (RemoteConfig{Bucket: bucket}).normalized(); e != nil {
			t.Fatal("valid bucket refused", e)
		}
	}
}
func TestS3RuleMissingAndRedactionHTTP(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "missing") {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(404)
			io.WriteString(w, `<Error><Code>NoSuchKey</Code><Message>secret /home/private</Message></Error>`)
			return
		}
		w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
		w.Header().Set("ETag", `"abc"`)
		w.Header().Set("Content-Length", "7")
		io.WriteString(w, "payload")
	}))
	defer server.Close()
	client, e := minio.New(strings.TrimPrefix(server.URL, "http://"), &minio.Options{Creds: credentials.NewStaticV4("test", "test", ""), Secure: false, Region: "us-east-1"})
	if e != nil {
		t.Fatal(e)
	}
	remote := &s3Remote{client, "test-bucket"}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, e = remote.Get(ctx, "missing"); !errors.Is(e, ErrRemoteNotFound) {
		t.Fatal(e)
	}
	f, e := remote.Get(ctx, "kept")
	if e != nil {
		t.Fatal(e)
	}
	b, e := io.ReadAll(f)
	f.Close()
	if e != nil || string(b) != "payload" {
		t.Fatal(string(b), e)
	}
}

func TestRemoteRuleAWSRegionPrecedence(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, key := range []string{"HEV_SANDBOX_S3_REGION", "AWS_REGION", "AWS_DEFAULT_REGION"} {
		t.Setenv(key, "")
	}
	t.Setenv("HEV_SANDBOX_S3_BUCKET", "test-bucket")
	t.Setenv("HEV_SANDBOX_S3_PREFIX", "")
	t.Setenv("AWS_PROFILE", "golden")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(home, "aws-config"))
	if e := os.WriteFile(os.Getenv("AWS_CONFIG_FILE"), []byte("[profile golden]\nregion=eu-west-1\n"), 0600); e != nil {
		t.Fatal(e)
	}
	check := func(want string) {
		t.Helper()
		c, e := LoadRemoteConfig()
		if e != nil || c.Region != want {
			t.Fatal("region precedence", c, e)
		}
	}
	check("eu-west-1")
	t.Setenv("AWS_DEFAULT_REGION", "us-east-1")
	check("us-east-1")
	t.Setenv("AWS_REGION", "eu-west-2")
	check("eu-west-2")
	t.Setenv("HEV_SANDBOX_S3_REGION", "us-west-2")
	check("us-west-2")
}

func TestRemoteRuleSizesAndLegacyWarmSelection(t *testing.T) {
	for _, size := range []string{"small", "standard", "large"} {
		t.Run(size, func(t *testing.T) {
			x, r, _ := syncFixture(t)
			r.Size = size
			r.Repo = "owner/repo"
			r.Base = "main"
			// Warm historically writes current for its selected size.
			x.Store = Store{t.TempDir()}
			_, e := x.Store.Publish(Manifest{Repo: r.Repo, Base: r.Base, Profile: r.Profile, Size: r.Size}, func(p string) error {
				for _, name := range snapshotFiles {
					if e := os.WriteFile(filepath.Join(p, name), []byte(name), 0600); e != nil {
						return e
					}
				}
				return nil
			})
			if e != nil {
				t.Fatal(e)
			}
			if e = x.Push(context.Background(), r); e != nil {
				t.Fatal(e)
			}
			x.Store = Store{t.TempDir()}
			p, e := x.ResolveSnapshot(context.Background(), r)
			if e != nil || !strings.Contains(p, "repos") {
				t.Fatal("warm snapshot did not restore", e)
			}
		})
	}
}

type blockedRemote struct {
	RemoteStore
	entered, release chan struct{}
	once             sync.Once
}

func (b *blockedRemote) Get(ctx context.Context, k string) (io.ReadCloser, error) {
	if strings.Contains(k, "objects/") {
		b.once.Do(func() {
			close(b.entered)
			select {
			case <-b.release:
			case <-ctx.Done():
			}
		})
	}
	return b.RemoteStore.Get(ctx, k)
}
func TestRemoteRuleCurrentStaysVisibleUntilVerified(t *testing.T) {
	x, r, _ := syncFixture(t)
	if e := x.Push(context.Background(), r); e != nil {
		t.Fatal(e)
	}
	prior, _ := x.Store.exact(r)
	block := &blockedRemote{x.Remote, make(chan struct{}), make(chan struct{}), sync.Once{}}
	x.Remote = block
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- x.Pull(ctx, r) }()
	select {
	case <-block.entered:
	case <-ctx.Done():
		t.Fatal("download did not start")
	}
	current, e := x.Store.exact(r)
	if e != nil || current != prior {
		t.Fatal("partially downloaded snapshot exposed", e)
	}
	close(block.release)
	if e = <-done; e != nil {
		t.Fatal(e)
	}
	current, e = x.Store.exact(r)
	if e != nil || current == prior {
		t.Fatal("verified generation not promoted", e)
	}
}

func TestRemoteRulePushRepairsWrongDigestAndExcludesExtras(t *testing.T) {
	x, r, m := syncFixture(t)
	p, _ := x.Store.exact(r)
	for _, name := range []string{"credentials", "config.toml", "runtime.sock"} {
		if e := os.WriteFile(filepath.Join(p, name), []byte("private-host-data"), 0600); e != nil {
			t.Fatal(e)
		}
	}
	if e := x.Push(context.Background(), r); e != nil {
		t.Fatal(e)
	}
	manifestKey := "sandboxes/" + r.key() + "manifest.json"
	var manifest Manifest
	json.Unmarshal(m.data[manifestKey], &manifest)
	key := "sandboxes/" + r.key() + "objects/" + manifest.Files["memory"].SHA256
	m.data[key] = []byte("corrupt")
	if e := x.Push(context.Background(), r); e != nil {
		t.Fatal(e)
	}
	if m.puts[key] != 2 {
		t.Fatal("corrupt remote digest was skipped")
	}
	for _, b := range m.data {
		if bytes.Contains(b, []byte("private-host-data")) {
			t.Fatal("host data uploaded")
		}
	}
}

type corruptUploadRemote struct{ RemoteStore }

func (b corruptUploadRemote) Put(ctx context.Context, k string, r io.Reader, n int64) error {
	if strings.Contains(k, "objects/") {
		if _, e := io.Copy(io.Discard, r); e != nil {
			return e
		}
		bad := []byte("wrong-content")
		return b.RemoteStore.Put(ctx, k, bytes.NewReader(bad), int64(len(bad)))
	}
	return b.RemoteStore.Put(ctx, k, r, n)
}
func TestRemoteRuleFailedUploadKeepsPublishedManifest(t *testing.T) {
	x, r, m := syncFixture(t)
	if e := x.Push(context.Background(), r); e != nil {
		t.Fatal(e)
	}
	key := "sandboxes/" + r.key() + "manifest.json"
	prior := bytes.Clone(m.data[key])
	p, _ := x.Store.exact(r)
	if e := os.WriteFile(filepath.Join(p, "memory"), []byte("new-golden-memory"), 0600); e != nil {
		t.Fatal(e)
	}
	x.Remote = corruptUploadRemote{x.Remote}
	if e := x.Push(context.Background(), r); e == nil {
		t.Fatal("unverified upload accepted")
	}
	if !bytes.Equal(prior, m.data[key]) {
		t.Fatal("failed push replaced published manifest")
	}
}
func TestS3RuleCancellationInterruptsHTTP(t *testing.T) {
	entered := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { close(entered); <-r.Context().Done() }))
	defer server.Close()
	client, e := minio.New(strings.TrimPrefix(server.URL, "http://"), &minio.Options{Creds: credentials.NewStaticV4("test", "test", ""), Secure: false, Region: "us-east-1"})
	if e != nil {
		t.Fatal(e)
	}
	remote := &s3Remote{client, "test-bucket"}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		f, e := remote.Get(ctx, "wait")
		if f != nil {
			f.Close()
		}
		result <- e
	}()
	select {
	case <-entered:
		cancel()
	case <-ctx.Done():
		t.Fatal("HTTP operation never started")
	}
	select {
	case e = <-result:
		if e == nil || strings.Contains(e.Error(), server.URL) {
			t.Fatal("cancellation/error redaction failed", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("HTTP operation ignored cancellation")
	}
}
