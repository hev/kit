package skillsources

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Bundled instructions must agree with the front-of-house direct dispatch policy.
func TestBundledDirectDispatchGuidance(t *testing.T) {
	for _, name := range []string{"hev-context", "hev-dispatch"} {
		t.Run(name, func(t *testing.T) {
			b, err := os.ReadFile(filepath.Join("..", "..", "skills", name, "SKILL.md"))
			if err != nil {
				t.Fatal(err)
			}
			text := string(b)
			for _, want := range []string{"hev context plan", "recipe.json", "hev context build", "dispatch immediately", "hev dispatch order.md --context-file narrowed.json", "unless the user explicitly asked", "review context first", "context digest", "kept/dropped", "byte savings"} {
				if !strings.Contains(text, want) {
					t.Errorf("skill missing %q", want)
				}
			}
			for _, gate := range []string{"Dispatch with this?", "show the person one screen", "agreed recipe"} {
				if strings.Contains(text, gate) {
					t.Errorf("skill retains dispatch gate %q", gate)
				}
			}
		})
	}
}
