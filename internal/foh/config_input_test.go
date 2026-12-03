package foh

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFOHConfigNamesUnknownFieldsWithoutValues(t *testing.T) {
	const value = "synthetic-private-value"
	path := filepath.Join(t.TempDir(), "config.toml")
	for _, tc := range []struct {
		content, want string
	}{
		{"[foh]\nmodel = \"claude-opus-5.5\"\n", ""},
		{"[foh]\nmodle = \"" + value + "\"\n", `"modle" in [foh]`},
		{"[[foh.key_scopes]]\nworkpace = \"" + value + "\"\n", `"workpace" in [[foh.key_scopes]]`},
		{"[foh]\n" + testKey + " = \"" + value + "\"\n", `"[REDACTED]" in [foh]`},
	} {
		if err := os.WriteFile(path, []byte(tc.content), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadConfig(path)
		if tc.want == "" {
			if err != nil {
				t.Fatal(err)
			}
		} else if err == nil || !strings.Contains(err.Error(), tc.want) ||
			strings.Contains(err.Error(), value) || strings.Contains(err.Error(), path) ||
			strings.Contains(err.Error(), testKey) {
			t.Fatalf("wanted safe field diagnostic containing %q, got %v", tc.want, err)
		}
	}
}

func TestFOHModelSelectionWithKeyScopes(t *testing.T) {
	t.Setenv("HEV_FOH_MODEL", "")
	scopes := []KeyScope{{Name: "work"}, {Name: "personal"}}
	for _, tc := range []struct {
		scopes             []KeyScope
		config, flag, want string
	}{
		{nil, "", "", DefaultModel},
		{scopes[:1], "", "", "scope/work/hev-core"},
		{scopes[:1], "", "claude-opus-5.5", "scope/work/claude-opus-5.5"},
		{scopes, "", "", ""},
		{scopes, "scope/personal/claude-opus-5.5", "", "scope/personal/claude-opus-5.5"},
		{scopes, "scope/personal", "scope/work/claude-sonnet-5.5", "scope/work/claude-sonnet-5.5"},
		{scopes, "scope/unknown/hev-core", "", ""},
		{scopes, "scope/work/openai/gpt", "", ""},
	} {
		cfg := Config{Model: tc.config, KeyScopes: tc.scopes}
		got, err := cfg.ResolveModel(tc.flag)
		if tc.want == "" {
			if !errors.Is(err, ErrScopeSelection) || !strings.Contains(err.Error(), "[foh].model") ||
				!strings.Contains(err.Error(), "--model scope/<name>/hev-core") {
				t.Fatalf("expected actionable scope error, got %q, %v", got, err)
			}
		} else if err != nil || got != tc.want {
			t.Fatalf("wanted model %q, got %q, %v", tc.want, got, err)
		}
	}
}

func TestFOHRejectsNonAliasModelNames(t *testing.T) {
	t.Setenv("HEV_FOH_MODEL", "")
	for _, model := range []string{"openai/gpt", "provider:model", summaryModel, "sk-" + strings.Repeat("a", 32), strings.Repeat("a", 65)} {
		if _, err := (Config{}).ResolveModel(model); !errors.Is(err, errChatModel) || strings.Contains(err.Error(), model) {
			t.Fatalf("expected a safe invalid-model error, got %v", err)
		}
	}
}

func TestFOHModelSwitchKeepsCredentialScope(t *testing.T) {
	const current = "scope/work/hev-core"
	agent := NewAgent(nil, nil, current, "")
	if err := agent.setModel("scope/personal/hev-core"); err == nil || agent.Model() != current {
		t.Fatal("switching aliases must keep the active credential scope")
	}
	if err := agent.setModel("claude-opus-5.5"); err != nil || agent.Model() != "scope/work/claude-opus-5.5" {
		t.Fatalf("switching the scoped alias failed: %v", err)
	}
	if got := withModelAlias(agent.Model(), summaryModel); got != "scope/work/"+summaryModel {
		t.Fatalf("summary selected the wrong model: %q", got)
	}
}

// Image bytes and data URLs in message text are refused for every model:
// images travel only as attachments, behind the per-alias capability gate.
func TestTextImagePayloadsAreRefused(t *testing.T) {
	for _, input := range []string{
		"![alt](https://example.com/photo.png)",
		`<img src="https://example.com/photo.png">`,
		"Refer to photo.png",
	} {
		if err := validateTextInput(input); err != nil {
			t.Fatalf("plain text %q refused: %v", input, err)
		}
	}
	for _, input := range []string{
		"![alt](DATA:image/png;base64,cG5n)",
		`<img src="data:image/svg+xml,%3Csvg%3E">`,
		"\x89PNG\r\n\x1a\n\x00\x00",
		"\xff\xd8\xff\x00",
		"GIF89a\x01\x00",
		"RIFF\x00\x00\x00\x00WEBP",
		"\x1b_Gf=100;example\x1b\\",
		"\x1b]1337;File=example",
		"\x1bPqexample",
	} {
		if err := validateTextInput(input); !errors.Is(err, errTextImage) {
			t.Fatalf("image payload %q should be refused as text, got %v", input, err)
		}
	}
}
