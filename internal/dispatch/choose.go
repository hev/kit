package dispatch

import (
	"context"
	"fmt"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/hev/kit/internal/choose"
)

type ChoiceProvenance struct {
	ChosenBy             string `json:"chosen_by"`
	ChooseChoice         string `json:"choose_choice"`
	ChooseLatencyMS      int64  `json:"choose_latency_ms"`
	ChooseFallback       bool   `json:"choose_fallback"`
	ChooseModel          string `json:"choose_model"`
	ChooseFallbackReason string `json:"choose_fallback_reason,omitempty"`
}

func automaticChoice(harness, model string) bool {
	return harness == "auto" || model == "auto"
}

// resolveChoice keeps any explicit dimension pinned. A bare harness candidate
// leaves the model to the harness's existing default.
func resolveChoice(ctx context.Context, target FallbackTarget, defaultHarness, prompt string) (FallbackTarget, *ChoiceProvenance) {
	if !automaticChoice(target.Harness, target.Model) {
		return target, nil
	}
	defaultChoice := target.Harness
	if defaultChoice == "auto" {
		defaultChoice = defaultHarness
		if checkEffort(defaultChoice, target.Effort) != nil {
			defaultChoice = defaultDispatchHarness
		}
	}
	result := choose.RouteResult{Choice: defaultChoice, Fallback: true, FallbackReason: "invalid choose configuration"}
	client, err := choose.Load()
	if err == nil {
		cfg := &client.Config
		matches := func(value string) bool {
			h, m, effort, ok := choose.Candidate(value)
			return ok && checkEffort(h, target.Effort) == nil &&
				(target.Effort == "" || effort == "" || effort == target.Effort) &&
				(target.Harness == "auto" || h == target.Harness) &&
				(target.Model == "" || target.Model == "auto" || m == "" || m == target.Model)
		}
		if !matches(cfg.Fallback) {
			cfg.Fallback = defaultChoice
		}
		candidates := make([]string, 0, len(cfg.Candidates))
		for _, value := range cfg.Candidates {
			if matches(value) {
				candidates = append(candidates, value)
			}
		}
		if cfg.Enabled && len(candidates) == 0 {
			result.Choice, result.FallbackReason = cfg.Fallback, "no compatible choose candidates"
		} else {
			result, _ = client.Route(ctx, choose.RouteRequest{Prompt: prompt, Candidates: candidates})
		}
	}
	if result.Fallback {
		fmt.Fprintf(os.Stderr, "warning: %s; using the choose fallback\n", result.FallbackReason)
	}
	harness, model, effort, _ := choose.Candidate(result.Choice)
	target.Harness = harness
	if target.Effort == "" {
		target.Effort = effort
	}
	if target.Model == "auto" || target.Model == "" {
		target.Model = model
	}
	return target, &ChoiceProvenance{
		ChosenBy: "hev-choose", ChooseChoice: result.Choice, ChooseLatencyMS: result.LatencyMS,
		ChooseFallback: result.Fallback, ChooseModel: result.Model, ChooseFallbackReason: result.FallbackReason,
	}
}

func resolveOrderChoice(m *Meta, text string) {
	if !automaticChoice(m.Harness, m.Model) {
		return
	}
	target, provenance := resolveChoice(context.Background(), FallbackTarget{m.Harness, m.Model, m.Effort}, defaultDispatchHarness, routingPrompt(text))
	m.Harness, m.Model, m.Effort = target.Harness, target.Model, target.Effort
	m.ChoiceProvenance = provenance
}

// Only the title, Goal and Scope are sent. Frontmatter, acceptance,
// instructions, and subsequent rework messages remain in the run.
func routingPrompt(text string) string {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	var prompt strings.Builder
	frontmatter := len(lines) > 0 && lines[0] == "---"
	if frontmatter {
		lines = lines[1:]
	}
	title, include, fenced := false, false, false
	for _, line := range lines {
		if frontmatter {
			frontmatter = line != "---"
			continue
		}
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			fenced = !fenced
			continue
		}
		if fenced {
			continue
		}
		if strings.HasPrefix(line, "# ") {
			if title {
				include = false
				continue
			}
			title = true
		} else if heading, ok := strings.CutPrefix(line, "## "); ok {
			heading = strings.ToLower(heading)
			include = heading == "goal" || heading == "scope" || heading == "scope & requirements"
			if !include {
				continue
			}
		} else if !include {
			continue
		}
		prompt.WriteString(line)
		prompt.WriteByte('\n')
	}
	return boundRoutingPrompt(prompt.String())
}

func boundRoutingPrompt(text string) string {
	text = strings.TrimSpace(choose.Scrub(text, ""))
	const limit = 4000
	if len(text) <= limit {
		return text
	}
	end := limit
	for !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end]
}

// launchConfirmation uses only the resolved target and routing flags. Diagnostic
// provenance can contain private context and must never enter the receipt text.
func launchConfirmation(name string, m Meta) string {
	message := "started " + name
	target := choose.Scrub(m.Harness, "")
	if m.Model != "" {
		if target != "" {
			target += "/"
		}
		// Explicit models need not have passed choose's candidate validation.
		// Refuse non-identifiers rather than echoing arbitrary configuration.
		if _, _, effort, ok := choose.Candidate(m.Harness + "/" + m.Model); !ok || effort != "" {
			target += "[REDACTED]"
		} else {
			target += choose.Scrub(m.Model, "")
		}
	}
	if m.ChoiceProvenance != nil {
		if target != "" {
			target += ", "
		}
		target += "auto"
		if m.ChooseFallback {
			target += " fallback"
		}
	}
	if target != "" {
		message += " (" + target + ")"
	}
	return message
}
