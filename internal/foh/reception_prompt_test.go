package foh

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hev/kit/internal/layerenv"
)

func receptionHome(t *testing.T) string {
	t.Helper()
	home := isolateHome(t)
	for _, name := range layerenv.Names() {
		t.Setenv(name, "")
	}
	return home
}

func receptionDoc(prompt string) receptionDocument {
	hash := sha256.Sum256([]byte(prompt))
	return receptionDocument{ID: "reception-v1", SHA256: hex.EncodeToString(hash[:]), Prompt: prompt}
}

func seedReceptionCache(t *testing.T, home, endpoint, prompt string, age time.Duration) string {
	t.Helper()
	path := receptionCachePath(home, endpoint)
	writeReceptionCache(path, receptionCache{receptionDoc(prompt), time.Now().Add(-age)})
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReceptionPromptNoKey(t *testing.T) {
	home := receptionHome(t)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	// A signed-out session must not use a formerly signed-in session's cache.
	seedReceptionCache(t, home, srv.URL, "cached paid prompt", 0)
	cfg := Config{Kit: KitConfig{API: srv.URL}}
	if got := cfg.ReceptionPrompt(context.Background(), "OSS"); got != "OSS" || calls.Load() != 0 {
		t.Fatalf("signed-out prompt = %q, calls = %d", got, calls.Load())
	}
}

func TestReceptionPromptFetchAndCache(t *testing.T) {
	home := receptionHome(t)
	var calls atomic.Int32
	doc := receptionDoc("Gateway reception instructions")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/v1/prompts/reception" || r.Header.Get("Authorization") != "Bearer "+testKey {
			t.Error("unexpected reception request or authorization")
		}
		_ = json.NewEncoder(w).Encode(doc)
	}))
	defer srv.Close()
	cfg := Config{Kit: KitConfig{API: srv.URL, Key: testKey}}
	if got := cfg.ReceptionPrompt(context.Background(), "OSS"); got != doc.Prompt {
		t.Fatalf("gateway prompt = %q", got)
	}
	path := receptionCachePath(home, srv.URL)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cached receptionCache
	if err := json.Unmarshal(data, &cached); err != nil || cached.Prompt != doc.Prompt || cached.FetchedAt.IsZero() {
		t.Fatal("missing or invalid reception cache")
	}
	if strings.Contains(string(data), testKey) || strings.Contains(filepath.Base(path), srv.URL) {
		t.Fatal("cache contains credentials or raw endpoint")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatalf("cache permissions = %o", info.Mode().Perm())
	}
	if got := cfg.ReceptionPrompt(context.Background(), "OSS"); got != doc.Prompt || calls.Load() != 1 {
		t.Fatalf("cache hit prompt = %q, calls = %d", got, calls.Load())
	}
}

func TestReceptionPromptAuthorizationEvictsCache(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			home := receptionHome(t)
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(status)
			}))
			defer srv.Close()
			path := seedReceptionCache(t, home, srv.URL, "stale prompt", 2*time.Hour)
			cfg := Config{Kit: KitConfig{API: srv.URL, Key: testKey}}
			if got := cfg.ReceptionPrompt(context.Background(), "OSS"); got != "OSS" || calls.Load() != 1 {
				t.Fatalf("authorization failure prompt = %q, calls = %d", got, calls.Load())
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("authorization failure did not evict cache")
			}
		})
	}
}

func TestReceptionPromptErrorFallback(t *testing.T) {
	for _, failure := range []string{"timeout", "5xx", "malformed", "bad digest", "key echo", "redirect"} {
		for _, cache := range []string{"absent", "stale", "expired"} {
			t.Run(failure+"/"+cache, func(t *testing.T) {
				home := receptionHome(t)
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch failure {
					case "timeout":
						<-r.Context().Done()
					case "5xx":
						w.WriteHeader(http.StatusServiceUnavailable)
					case "malformed":
						fmt.Fprint(w, "not JSON")
					case "bad digest":
						_ = json.NewEncoder(w).Encode(receptionDocument{"id", "bad", "unverified"})
					case "key echo":
						_ = json.NewEncoder(w).Encode(receptionDoc(testKey))
					case "redirect":
						w.Header().Set("Location", "/must-not-follow")
						w.WriteHeader(http.StatusFound)
					}
					if r.URL.Path != "/v1/prompts/reception" {
						t.Error("followed reception redirect")
					}
				}))
				defer srv.Close()
				want := "OSS"
				if cache == "stale" {
					seedReceptionCache(t, home, srv.URL, "stale prompt", 2*time.Hour)
					want = "stale prompt"
				} else if cache == "expired" {
					seedReceptionCache(t, home, srv.URL, "expired prompt", 25*time.Hour)
				}
				cfg := Config{Kit: KitConfig{API: srv.URL, Key: testKey}}
				started := time.Now()
				if got := cfg.ReceptionPrompt(context.Background(), "OSS"); got != want {
					t.Fatalf("fallback prompt = %q, want %q", got, want)
				}
				if time.Since(started) > 4*time.Second {
					t.Fatal("reception exceeded bounded startup deadline")
				}
				if cache == "absent" {
					if _, err := os.Stat(receptionCachePath(home, srv.URL)); !os.IsNotExist(err) {
						t.Fatal("cached an invalid or failed response")
					}
				}
			})
		}
	}
}

func TestReceptionPromptCredentialResolution(t *testing.T) {
	for _, source := range []string{"kit", "legacy kit", "env kit", "foh override", "layer config", "layer env", "layer alias", "foh reference", "layer reference"} {
		t.Run(source, func(t *testing.T) {
			home := receptionHome(t)
			key := testKey
			if source == "legacy kit" {
				key = "hk_" + strings.Repeat("a", 43)
			}
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Header.Get("Authorization") != "Bearer "+key {
					t.Error("credential resolution mismatch")
				}
				_ = json.NewEncoder(w).Encode(receptionDoc("resolved prompt"))
			}))
			defer srv.Close()
			cfg := Config{}
			switch source {
			case "kit", "legacy kit":
				cfg.Kit = KitConfig{API: srv.URL, Key: key}
			case "env kit":
				t.Setenv("HEV_API_KEY", key)
				t.Setenv("HEV_KIT_SERVICE", srv.URL)
				cfg.Kit = KitConfig{API: "https://must-not-call.invalid", Key: "wrong"}
			case "foh override":
				t.Setenv("HEV_API_KEY", key)
				t.Setenv("HEV_FOH_BASE_URL", srv.URL+"/v1/inference")
				cfg.BaseURL = "https://must-not-call.invalid"
			case "layer config":
				if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(fmt.Sprintf("[layer]\nendpoint=%q\napi_key=%q\n", srv.URL, key)), 0600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("HEV_CONFIG", filepath.Join(home, "config.toml"))
			case "layer env":
				t.Setenv("HEVLAYER_API_KEY", key)
				t.Setenv("HEVLAYER_ENDPOINT", srv.URL)
			case "layer alias":
				t.Setenv("LAYER_API_KEY", key)
				t.Setenv("LAYER_ENDPOINT", srv.URL)
			case "foh reference", "layer reference":
				old := ResolveSecretRef
				// The foh reference uses the existing resolver hook; Layer uses
				// resolveSecretRef directly and is tested with the real env above.
				if source == "layer reference" {
					t.Setenv("HEVLAYER_API_KEY_REF", "invalid-reference")
					t.Setenv("HEVLAYER_ENDPOINT", srv.URL)
					if got := cfg.ReceptionPrompt(context.Background(), "OSS"); got != "OSS" || calls.Load() != 0 {
						t.Fatal("unresolvable reference must fall back without gateway calls")
					}
					return
				}
				ResolveSecretRef = func(ctx context.Context, ref string) (string, error) {
					if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > receptionTimeout {
						t.Error("secret resolution lacks reception deadline")
					}
					return key, nil
				}
				t.Cleanup(func() { ResolveSecretRef = old })
				cfg.APIKeyRef = "secret://reception"
				cfg.BaseURL = srv.URL
			}
			if got := cfg.ReceptionPrompt(context.Background(), "OSS"); got != "resolved prompt" || calls.Load() != 1 {
				t.Fatalf("resolved prompt = %q, calls = %d", got, calls.Load())
			}
		})
	}
}
