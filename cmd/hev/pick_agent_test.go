package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"

	"github.com/hev/kit/internal/layerenv"

	"strings"
	"testing"
)

func TestReceptionPromptGuidance(t *testing.T) {
	for _, guidance := range []string{
		"high-trust workspace", "dispatch bounded orders directly",
		"without asking for confirmation or a final context check",
		"unless the user explicitly requests context review",
		"hev ask", "hev code search", "--scope workspace", "across worktrees",
		"--mode hybrid", "semantic+lexical ranking", "XP-style pairing across models",
		"peers send", "hev review run", "fresh-context hev dispatch on another model",
	} {
		if !strings.Contains(receptionPrompt, guidance) {
			t.Errorf("reception prompt missing %q", guidance)
		}
	}
}

func TestPickerReceptionPromptSelection(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	config := filepath.Join(home, "config.toml")
	t.Setenv("HEV_CONFIG", config)
	for _, name := range append(layerenv.Names(), "HEV_API_KEY", "HEV_FOH_BASE_URL", "HEV_KIT_SERVICE") {
		t.Setenv(name, "")
	}
	var calls atomic.Int32
	const prompt = "Gateway picker reception"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		hash := sha256.Sum256([]byte(prompt))
		_ = json.NewEncoder(w).Encode(map[string]string{"id": "reception", "sha256": fmt.Sprintf("%x", hash), "prompt": prompt})
	}))
	defer srv.Close()
	writeConfig := func(key string) {
		t.Helper()
		if err := os.WriteFile(config, []byte(fmt.Sprintf("[kit]\napi=%q\nkey=%q\n", srv.URL, key)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeConfig("")
	if got := pickerReceptionPrompt(context.Background()); got != receptionPrompt || calls.Load() != 0 {
		t.Fatal("signed-out picker must use OSS prompt without network calls")
	}
	writeConfig("hev_0123456789abcdef0123456789abcdef")
	if got := pickerReceptionPrompt(context.Background()); got != prompt || calls.Load() != 1 {
		t.Fatal("signed-in picker must use gateway prompt")
	}
	if got := pickerReceptionPrompt(context.Background()); got != prompt || calls.Load() != 1 {
		t.Fatal("picker must reuse fresh gateway prompt without network calls")
	}
}
