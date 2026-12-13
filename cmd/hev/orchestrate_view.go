package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hev/kit/internal/dispatch"
)

// orchestrateShowView is how orchestrate show prints: brief is the one
// screen summary, last keeps only the last N rounds (0 keeps all).
type orchestrateShowView struct {
	brief bool
	last  int
}

func parseOrchestrateShowView(brief bool, last int, lastSet bool) (orchestrateShowView, error) {
	if lastSet && last <= 0 {
		return orchestrateShowView{}, fmt.Errorf("--last must be a positive number of rounds, got %d", last)
	}
	return orchestrateShowView{brief: brief, last: last}, nil
}

// lastRounds keeps the last n round names; n <= 0 keeps every one.
func lastRounds(names []string, n int) []string {
	if n > 0 && len(names) > n {
		return names[len(names)-n:]
	}
	return names
}

// roundsLine is show's round history line, limited by --last.
func roundsLine(names []string, last int) string {
	kept := lastRounds(names, last)
	if len(kept) < len(names) {
		return fmt.Sprintf("Rounds (last %d of %d): %s", len(kept), len(names), strings.Join(kept, " "))
	}
	if len(names) == 0 {
		return "Rounds:"
	}
	return "Rounds: " + strings.Join(names, " ")
}

// firstNonBlank is s's first non-blank line, clipped for one-screen output.
func firstNonBlank(s string, n int) string {
	for _, line := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			return clip(t, n)
		}
	}
	return ""
}

// orchestratorBrief is what orchestrate show --brief reads, the same for a
// local orchestrator and a remote one.
type orchestratorBrief struct {
	name, host string
	files      map[string]string
	rounds     []string
	// state overrides state.json's state (a stop or pause file), when set.
	state string
	// latestReply is the latest round's reply.md, when it is on this host.
	latestReply string
}

func printOrchestratorBrief(w io.Writer, b orchestratorBrief) {
	var st dispatch.OrchestratorState
	_ = json.Unmarshal([]byte(b.files["state.json"]), &st)
	if b.files["last-notice.json"] != "" {
		_ = json.Unmarshal([]byte(b.files["last-notice.json"]), &st.LastNotice)
	}
	spec, specErr := dispatch.ParseOrchestrator(b.files["spec.md"])
	state := st.State
	if b.state != "" {
		state = b.state
	}
	dash := func(s string) string {
		if strings.TrimSpace(s) == "" {
			return "-"
		}
		return s
	}
	var o strings.Builder
	fmt.Fprintf(&o, "Orchestrator: %s\n", b.name)
	fmt.Fprintf(&o, "Host:         %s\n", dash(b.host))
	fmt.Fprintf(&o, "State:        %s\n", dash(state))
	if specErr == nil && spec.Goal != "" {
		fmt.Fprintf(&o, "Goal:         %s\n", firstNonBlank(spec.Goal, 120))
	}
	rounds := st.Rounds
	if n := len(b.rounds); n > rounds {
		rounds = n
	}
	fmt.Fprintf(&o, "Rounds:       %d\n", rounds)
	latest := "-"
	if n := len(b.rounds); n > 0 {
		latest = b.rounds[n-1]
	}
	status := state
	if st.Error != "" {
		status += ": " + firstNonBlank(st.Error, 160)
	}
	fmt.Fprintf(&o, "Latest round: %s (%s)\n", latest, dash(status))
	summary := firstNonBlank(b.latestReply, 160)
	if summary == "" && st.LastNotice != nil {
		summary = firstNonBlank(st.LastNotice.Message, 160)
	}
	fmt.Fprintf(&o, "Summary:      %s\n", dash(summary))
	if !st.Next.IsZero() {
		fmt.Fprintf(&o, "Next wake:    %s\n", st.Next.UTC().Format(time.RFC3339))
	}
	managed := fmt.Sprintf("%d managed, %d today", st.ManagedRuns, st.RunsToday)
	if specErr == nil {
		scope := spec.Manages.Runs.Selector
		if len(spec.Manages.Runs.Names) > 0 {
			scope = strings.Join(spec.Manages.Runs.Names, ", ")
		}
		if scope != "" {
			managed += " (runs: " + clip(scope, 80) + ")"
		}
	}
	fmt.Fprintf(&o, "Runs:         %s\n", managed)
	if specErr == nil {
		caps := []string{}
		if c := spec.Budget.ConcurrentRuns; c > 0 {
			caps = append(caps, fmt.Sprintf("%d concurrent", c))
		}
		if c := spec.Budget.RunsPerDay; c > 0 {
			caps = append(caps, fmt.Sprintf("%d/day", c))
		}
		if c := spec.Budget.USDPerDay; c > 0 {
			caps = append(caps, fmt.Sprintf("$%.2f/day", c))
		}
		if len(caps) == 0 {
			caps = append(caps, "none")
		}
		fmt.Fprintf(&o, "Caps:         %s\n", strings.Join(caps, ", "))
	}
	if recSummary := recoverySummaryFromJSON(b.files["recovery.json"]); recSummary != "" {
		fmt.Fprintf(&o, "Recovery:     %s\n", recSummary)
	}
	fmt.Fprint(w, scrubShown(o.String()))
}

// localOrchestratorBrief gathers a local orchestrator's brief.
func localOrchestratorBrief(name, host, dir string) (orchestratorBrief, error) {
	b := orchestratorBrief{name: name, host: host, files: map[string]string{}}
	for _, f := range dispatch.OrchestratorShowFiles {
		raw, e := os.ReadFile(filepath.Join(dir, f))
		if e != nil && !os.IsNotExist(e) {
			return b, e
		}
		b.files[f] = string(raw)
	}
	if raw, e := os.ReadFile(filepath.Join(dir, "recovery.json")); e == nil {
		b.files["recovery.json"] = string(raw)
	}
	entries, e := os.ReadDir(filepath.Join(dir, "rounds"))
	if e != nil && !os.IsNotExist(e) {
		return b, e
	}
	for _, f := range entries {
		b.rounds = append(b.rounds, f.Name())
	}
	if n := len(b.rounds); n > 0 {
		raw, _ := os.ReadFile(filepath.Join(dir, "rounds", b.rounds[n-1], "reply.md"))
		b.latestReply = string(raw)
	}
	if pathExists(filepath.Join(dir, "stop")) {
		b.state = "stopped"
	} else if pathExists(filepath.Join(dir, "pause")) {
		b.state = "paused"
	}
	return b, nil
}

func pathExists(p string) bool { _, e := os.Stat(p); return e == nil }
