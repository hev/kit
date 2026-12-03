package foh

import (
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	maxPendingPastes      = 32
	collapsePasteMinLines = 4
)

func normalizePasteText(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

// shouldCollapsePaste reports whether a pasted block is long enough to show
// as a placeholder in the input instead of filling it.
func shouldCollapsePaste(text string) bool {
	return strings.Count(normalizePasteText(text), "\n")+1 >= collapsePasteMinLines
}

// makePastePlaceholder builds a unique `[N chars, M lines pasted]` token.
func makePastePlaceholder(text string, existing map[string]string) string {
	chars, lines := utf8.RuneCountInString(text), strings.Count(text, "\n")+1
	token := fmt.Sprintf("[%d chars, %d lines pasted]", chars, lines)
	for i := 2; existing[token] != ""; i++ {
		token = fmt.Sprintf("[%d chars, %d lines pasted #%d]", chars, lines, i)
	}
	return token
}

// expandPastedTokens replaces each placeholder still present in text with the
// paste it stands for, in one pass so a paste is never expanded twice.
func expandPastedTokens(text string, pastes map[string]string) string {
	if len(pastes) == 0 {
		return text
	}
	tokens := make([]string, 0, len(pastes))
	for token := range pastes {
		tokens = append(tokens, token)
	}
	sort.Slice(tokens, func(i, j int) bool { return len(tokens[i]) > len(tokens[j]) })
	pairs := make([]string, 0, 2*len(tokens))
	for _, token := range tokens {
		pairs = append(pairs, token, pastes[token])
	}
	return strings.NewReplacer(pairs...).Replace(text)
}
