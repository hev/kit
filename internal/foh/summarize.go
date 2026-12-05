package foh

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// hevToolEmoji maps each first-class hev tool or hev subcommand to a distinct icon for TUI cards.
func hevToolEmoji(tool string, color bool) string {
	if !color {
		return "◆"
	}
	switch tool {
	case "hev_dispatch", "hev dispatch":
		return "🚀"
	case "hev_steer", "hev steer":
		return "🕹"
	case "hev_peers", "hev peers":
		return "💬"
	case "hev_board", "hev board":
		return "📋"
	case "hev_traces", "hev traces":
		return "🔍"
	case "hev_status", "hev status", "hev s":
		return "📡"
	case "hev_docs", "hev docs":
		return "📖"
	case "hev_cluster", "hev cluster", "hev nodes":
		return "🌐"
	case "hev orchestrate":
		return "🎯"
	case "hev workspace":
		return "📁"
	case "hev secrets":
		return "🔐"
	case "hev cron":
		return "⏰"
	case "hev service":
		return "⚡"
	case "hev review":
		return "🔎"
	case "hev watch":
		return "👁"
	case "hev up", "hev d":
		return "▶"
	case "hev down", "hev stop":
		return "■"
	case "hev version":
		return "ℹ"
	default:
		if strings.HasPrefix(tool, "hev") {
			return "🔧"
		}
		return "◆"
	}
}

// detectBashHevCommand inspects a bash tool call's arguments and returns
// ("hev <subcmd>", "<rest>") when the command invokes `hev ...` directly.
func detectBashHevCommand(argsJSON string) (tool, action string, ok bool) {
	cmd := strings.TrimSpace(argField(argsJSON, "command"))
	if cmd == "" || strings.ContainsAny(cmd, "\n;|&") {
		return "", "", false
	}
	fields := strings.Fields(cmd)
	if len(fields) < 2 || fields[0] != "hev" {
		return "", "", false
	}
	tool = "hev " + fields[1]
	if len(fields) > 2 {
		action = truncateLine(strings.Join(fields[2:], " "), 40)
	}
	return tool, action, true
}

type cardSummaryMsg struct {
	callID  string
	summary string
}

// summarizeCardAsync asks a small/fast model in the background for a 1-line
// human summary of a completed hev tool call. Never blocks the agent loop or UI.
func (m *TUI) summarizeCardAsync(callID, tool, action, rawOutput string) tea.Cmd {
	if m.opts.Agent == nil || m.opts.Agent.Provider == nil {
		return nil
	}
	// Dispatch receipts have an exact run address in their summary.
	if tool == "hev_dispatch" && action == "send" {
		return nil
	}
	// Skip tiny or empty outputs where the deterministic summary is already ideal.
	trimmed := strings.TrimSpace(rawOutput)
	if len(trimmed) < 40 {
		return nil
	}
	p := m.opts.Agent.Provider
	model := withModelAlias(m.opts.Agent.Model(), summaryModel)
	snippet := truncateLine(trimmed, 3000)
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		req := ChatRequest{
			Model: model,
			// hev-core-summarize is served with the gateway-owned profile, which
			// refuses client system messages, so the task rides in the user turn.
			Messages: []Message{
				{Role: "user", Content: fmt.Sprintf("Summarize what this hev CLI command did or returned in ONE short, plain-English sentence (max 14 words). No markdown, no quotes, no JSON, no secrets.\n\ncommand: %s %s\noutput:\n%s", strings.ReplaceAll(tool, "_", " "), action, snippet)},
			},
		}
		res, err := p.Stream(ctx, req, func(Delta) {})
		if err != nil {
			return nil
		}
		line := firstLine(strings.TrimSpace(res.Content), 110)
		if line == "" {
			return nil
		}
		return cardSummaryMsg{callID: callID, summary: line}
	}
}
