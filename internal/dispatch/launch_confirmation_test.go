package dispatch

import (
	"encoding/json"
	"strings"
	"testing"
)

// Rule: preserve the started prefix and resolved target; only provenance may
// label a run automatic, and diagnostic provenance must never reach the text.
func TestLaunchConfirmationRules(t *testing.T) {
	for _, tc := range []struct {
		name, harness, model string
		provenance           *ChoiceProvenance
		want                 string
	}{
		{"explicit", "codex", "gpt-6.1-sol", nil, "started run (codex/gpt-6.1-sol)"},
		{"default model", "codex", "", nil, "started run (codex)"},
		{"no target", "", "", nil, "started run"},
		{"auto", "codex", "gpt-6.1-sol", &ChoiceProvenance{}, "started run (codex/gpt-6.1-sol, auto)"},
		{"auto default model", "codex", "", &ChoiceProvenance{}, "started run (codex, auto)"},
		{"fallback", "codex", "gpt-6.1-sol", &ChoiceProvenance{ChooseFallback: true, ChooseFallbackReason: "token=secret /Users/private/config", ChooseModel: "private", ChooseChoice: "private"}, "started run (codex/gpt-6.1-sol, auto fallback)"},
		{"private model", "codex", "/Users/private/model", nil, "started run (codex/[REDACTED])"},
		{"credential model", "codex", "token=secret", nil, "started run (codex/[REDACTED])"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := Meta{Order: Order{Harness: tc.harness, Model: tc.model}, ChoiceProvenance: tc.provenance}
			got := launchConfirmation("run", m)
			if got != tc.want || !strings.HasPrefix(got, "started run") {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
}

func TestLaunchResponsePreservesStructuredTarget(t *testing.T) {
	p := &ChoiceProvenance{ChosenBy: "hev-choose", ChooseChoice: "codex/gpt-6.1-sol"}
	r := Response{Message: "started run (codex/gpt-6.1-sol, auto)", Harness: "codex", Model: "gpt-6.1-sol", ChoiceProvenance: p}
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var got Response
	if err = json.Unmarshal(raw, &got); err != nil || got.Harness != r.Harness || got.Model != r.Model || got.ChoiceProvenance == nil || *got.ChoiceProvenance != *p || got.Message != r.Message {
		t.Fatalf("response lost fields: %s (%v)", raw, err)
	}
}
