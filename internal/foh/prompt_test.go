package foh

import (
	"strings"
	"testing"
)

func TestBasePromptDiscoveryGuidance(t *testing.T) {
	for _, guidance := range []string{
		"hev_docs action=guide", "hev ask", "hev_docs index", "read PAGE",
		"hev_board", "hev_traces", "shared workspace context",
		"hev code search", "--scope workspace across\nworktrees",
		"--mode hybrid", "semantic+lexical ranking",
		"native harnesses", "hev_dispatch", "collaborate\n  with the user before sending",
		"web_search", "read_file, glob, grep, edit_file and bash", "never print secret values",
	} {
		if !strings.Contains(BasePrompt, guidance) {
			t.Errorf("base prompt missing %q", guidance)
		}
	}
}
