package search

import (
	"github.com/hev/kit/internal/trace"
)

// ReportChunks keeps short reports intact. Prefer paragraph and line
// boundaries near the ceiling, retaining trace overlap for context.
func ReportChunks(text string) []string {
	rest := []rune(text)
	var parts []string
	for len(rest) > trace.MaxRunes {
		cut := trace.MaxRunes
		for i := cut - 1; i >= trace.MaxRunes/2; i-- {
			if rest[i] == '\n' {
				cut = i + 1
				break
			}
			if rest[i] == ' ' && cut == trace.MaxRunes {
				cut = i + 1
			}
		}
		parts = append(parts, string(rest[:cut]))
		rest = rest[cut-trace.Overlap:]
	}
	if len(rest) > 0 {
		parts = append(parts, string(rest))
	}
	return parts
}
