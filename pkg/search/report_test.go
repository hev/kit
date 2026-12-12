package search

import (
	"github.com/hev/kit/internal/trace"
	"strings"
	"testing"
)

func TestReportChunksKeepBoundariesAndAllText(t *testing.T) {
	for _, text := range []string{"brief\nupdate", strings.Repeat("界", 900) + "\n" + strings.Repeat("testing ", 700)} {
		parts := ReportChunks(text)
		if len([]rune(text)) <= trace.MaxRunes && len(parts) != 1 || len(parts) > 1 && !strings.HasSuffix(parts[0], "\n") {
			t.Fatal("unexpected split")
		}
		joined := parts[0]
		for _, p := range parts[1:] {
			if len([]rune(p)) > trace.MaxRunes {
				t.Fatal("oversize chunk")
			}
			joined += string([]rune(p)[trace.Overlap:])
		}
		if joined != text {
			t.Fatal("lost text")
		}
	}
}
