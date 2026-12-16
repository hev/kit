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
		"native harnesses", "hev_dispatch", "write a bounded",
		"concrete ## Acceptance", "narrow context\n  automatically",
		"dispatch immediately without confirmation", "or a final context check",
		"explicit request to review context first", "genuine requirement ambiguity",
		"irreversible\n  destructive action", "external communication",
		"run name, host, branch, and context digest",
		"web_search", "read_file, glob, grep, edit_file and bash", "never print secret values",
	} {
		if !strings.Contains(BasePrompt, guidance) {
			t.Errorf("base prompt missing %q", guidance)
		}
	}
}

func TestBasePromptHasNoDispatchReviewGate(t *testing.T) {
	for _, gate := range []string{"Dispatch works like plan mode", "collaborate\n  with the user before sending"} {
		if strings.Contains(BasePrompt, gate) {
			t.Errorf("base prompt retains dispatch gate %q", gate)
		}
	}
}
