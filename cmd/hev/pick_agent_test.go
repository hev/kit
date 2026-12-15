package main

import (
	"strings"
	"testing"
)

func TestReceptionPromptGuidance(t *testing.T) {
	for _, guidance := range []string{
		"hev ask", "hev code search", "--scope workspace", "across worktrees",
		"--mode hybrid", "semantic+lexical ranking", "XP-style pairing across models",
		"peers send", "hev review run", "fresh-context hev dispatch on another model",
	} {
		if !strings.Contains(receptionPrompt, guidance) {
			t.Errorf("reception prompt missing %q", guidance)
		}
	}
}
