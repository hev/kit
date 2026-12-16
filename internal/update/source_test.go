package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func testManifestPayload(t *testing.T, version, channel string) ([]byte, []byte) {
	t.Helper()
	archive := []byte("fake-archive-" + version)
	sum := sha256.Sum256(archive)
	digest := hex.EncodeToString(sum[:])
	name := AssetName(version, "linux", "amd64")
	m := Manifest{
		Schema:  1,
		Version: version,
		Channel: channel,
		Assets: []Asset{{
			Name:   name,
			OS:     "linux",
			Arch:   "amd64",
			SHA256: digest,
			Size:   int64(len(archive)),
		}},
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	sums := []byte(fmt.Sprintf("%s  %s\n", digest, name))
	return raw, sums
}

func TestSourceLatestEdgeFallsBackToAtomOnRateLimit(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			const (
				older   = "0.9.0-edge.1111111"
				newest  = "0.9.0-edge.2222222"
				missing = "0.9.0-edge.3333333"
			)
			mOlder, sOlder := testManifestPayload(t, older, ChannelEdge)
			mNewest, sNewest := testManifestPayload(t, newest, ChannelEdge)

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/releases":
					w.WriteHeader(code)
				case "/web/releases.atom":
					fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <entry>
    <id>tag:github.com,2008:Repository/1/v0.9.0</id>
    <updated>2026-12-15T15:00:00Z</updated>
    <link rel="alternate" href="https://github.com/hev/kit/releases/tag/v0.9.0"/>
  </entry>
  <entry>
    <id>tag:github.com,2008:Repository/1/edge-%s</id>
    <updated>2026-12-15T14:50:00Z</updated>
    <link rel="alternate" href="https://github.com/hev/kit/releases/tag/edge-%s"/>
  </entry>
  <entry>
    <id>tag:github.com,2008:Repository/1/edge-%s</id>
    <updated>2026-12-15T14:40:00Z</updated>
    <link rel="alternate" href="https://github.com/hev/kit/releases/tag/edge-%s"/>
  </entry>
  <entry>
    <id>tag:github.com,2008:Repository/1/edge-%s</id>
    <updated>2026-12-15T12:00:00Z</updated>
    <link rel="alternate" href="https://github.com/hev/kit/releases/tag/edge-%s"/>
  </entry>
</feed>`, missing, missing, newest, newest, older, older)
				case "/dl/edge-" + newest + "/manifest.json":
					w.Write(mNewest)
				case "/dl/edge-" + newest + "/checksums.txt":
					w.Write(sNewest)
				case "/dl/edge-" + older + "/manifest.json":
					w.Write(mOlder)
				case "/dl/edge-" + older + "/checksums.txt":
					w.Write(sOlder)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			src := Source{
				API:      srv.URL + "/api",
				Web:      srv.URL + "/web",
				Download: srv.URL + "/dl",
				Token:    func() string { return "" },
				Client:   srv.Client(),
			}
			b, err := src.Latest(context.Background(), ChannelEdge)
			if err != nil {
				t.Fatalf("Latest(edge) with API %d: %v", code, err)
			}
			if b.Version != newest {
				t.Fatalf("got version %q, want %q (skipping missing manifest and non-edge tag)", b.Version, newest)
			}
		})
	}
}

func TestSourceLatestEdgeDoesNotFallbackOnServerError(t *testing.T) {
	atomHits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/releases":
			w.WriteHeader(http.StatusInternalServerError)
		case "/web/releases.atom":
			atomHits++
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	src := Source{
		API:      srv.URL + "/api",
		Web:      srv.URL + "/web",
		Download: srv.URL + "/dl",
		Token:    func() string { return "" },
		Client:   srv.Client(),
	}
	if _, err := src.Latest(context.Background(), ChannelEdge); err == nil {
		t.Fatal("expected error on HTTP 500 from API")
	}
	if atomHits != 0 {
		t.Fatalf("expected 0 atom fallback hits on HTTP 500, got %d", atomHits)
	}
}

func TestSourceLatestReleaseFallsBackToWebRedirectAndRefusesInvalidTag(t *testing.T) {
	mRel, sRel := testManifestPayload(t, "0.9.1", ChannelRelease)
	redirectTo := "/hev/kit/releases/tag/v0.9.1"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/releases/latest":
			w.WriteHeader(http.StatusForbidden)
		case "/web/releases/latest":
			w.Header().Set("Location", redirectTo)
			w.WriteHeader(http.StatusFound)
		case "/dl/v0.9.1/manifest.json":
			w.Write(mRel)
		case "/dl/v0.9.1/checksums.txt":
			w.Write(sRel)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	src := Source{
		API:      srv.URL + "/api",
		Web:      srv.URL + "/web",
		Download: srv.URL + "/dl",
		Token:    func() string { return "" },
		Client:   srv.Client(),
	}
	b, err := src.Latest(context.Background(), ChannelRelease)
	if err != nil {
		t.Fatalf("Latest(release) fallback failed: %v", err)
	}
	if b.Version != "0.9.1" {
		t.Fatalf("got version %q, want 0.9.1", b.Version)
	}

	// Non-release tag must be refused.
	redirectTo = "/hev/kit/releases/tag/edge-0.9.0-edge.aaaaaaa"
	if _, err := src.Latest(context.Background(), ChannelRelease); err == nil {
		t.Fatal("expected non-vX.Y.Z redirect tag to be refused")
	}
}

func TestSourceTokenSentOnlyToAPIAndNeverLeakedInErrors(t *testing.T) {
	const secret = "ghp_supersecret_token_value_12345"
	mEdge, sEdge := testManifestPayload(t, "0.9.0-edge.aaaaaaa", ChannelEdge)

	var mu sync.Mutex
	seenAuth := map[string]string{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenAuth[r.URL.Path] = r.Header.Get("Authorization")
		mu.Unlock()
		switch r.URL.Path {
		case "/api/releases":
			w.WriteHeader(http.StatusForbidden)
		case "/web/releases.atom":
			fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <entry>
    <id>tag:github.com,2008:Repository/1/edge-0.9.0-edge.aaaaaaa</id>
    <updated>2026-12-15T14:40:00Z</updated>
    <link rel="alternate" href="https://github.com/hev/kit/releases/tag/edge-0.9.0-edge.aaaaaaa"/>
  </entry>
</feed>`)
		case "/dl/edge-0.9.0-edge.aaaaaaa/manifest.json":
			w.Write(mEdge)
		case "/dl/edge-0.9.0-edge.aaaaaaa/checksums.txt":
			w.Write(sEdge)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	src := Source{
		API:      srv.URL + "/api",
		Web:      srv.URL + "/web",
		Download: srv.URL + "/dl",
		Token:    func() string { return secret },
		Client:   srv.Client(),
	}
	if _, err := src.Latest(context.Background(), ChannelEdge); err != nil {
		t.Fatalf("Latest failed: %v", err)
	}

	mu.Lock()
	apiAuth := seenAuth["/api/releases"]
	webAuth := seenAuth["/web/releases.atom"]
	dlAuth := seenAuth["/dl/edge-0.9.0-edge.aaaaaaa/manifest.json"]
	mu.Unlock()
	if apiAuth != "Bearer "+secret {
		t.Fatalf("API auth header = %q, want Bearer token", apiAuth)
	}
	if webAuth != "" {
		t.Fatalf("Web fallback must not receive Authorization header, got %q", webAuth)
	}
	if dlAuth != "" {
		t.Fatalf("Download must not receive Authorization header, got %q", dlAuth)
	}

	// Verify errors never include the token.
	srcNoWeb := Source{
		API:      srv.URL + "/api",
		Download: srv.URL + "/dl",
		Token:    func() string { return secret },
		Client:   srv.Client(),
	}
	_, err := srcNoWeb.Latest(context.Background(), ChannelEdge)
	if err == nil {
		t.Fatal("expected error without web fallback")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaked secret token: %v", err)
	}
}
