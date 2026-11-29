package dispatch

import (
	"fmt"
	"strings"
	"time"
)

// ReplayOptions shape the fresh order hev dispatch replay sends. Empty
// fields keep what the archived order had.
type ReplayOptions struct {
	Name, Host, Harness, Model string
	// Base overrides the recorded workspace_base. A base other than the
	// recorded commit can change the context, so it needs AllowDrift.
	Base string
	// AllowDrift launches even if the rebuilt bundle's digest differs from
	// the archived one; without it the target refuses the launch.
	AllowDrift bool
	Now        time.Time
}

// Replay is a reconstructed order and what it pins.
type Replay struct {
	Order         string `json:"order"`
	Name          string `json:"name"`
	Host          string `json:"host,omitempty"`
	Repo          string `json:"repo"`
	Base          string `json:"base"`
	WorkspaceBase string `json:"workspace_base"`
	Digest        string `json:"digest"`
	RecipeSHA256  string `json:"recipe_sha256"`
	Harness       string `json:"harness"`
	Model         string `json:"model,omitempty"`
	// ExpectDigest is the digest the target must rebuild; empty when drift
	// is allowed.
	ExpectDigest string `json:"expect_digest,omitempty"`
	AllowDrift   bool   `json:"allow_drift,omitempty"`
}

// replayKeep are the archived frontmatter keys a replay carries; the rest
// either name the original run (name, host, reply, issue, trace,
// supersedes), would change what runs (fallbacks, schedules) or are set by
// the replay itself (base, harness, model, the context keys).
var replayKeep = map[string]bool{"repo": true, "effort": true, "validation": true, "timeout": true, "class": true, "skills": true}

// instructionNoteHead starts the note dispatch appends to a recipe's task.
const instructionNoteHead = "\n\n## Instruction files in this worktree (from dispatch)\n\n"

// replayBody is the order body the archived bundle was built from: its
// task without the instruction note dispatch appended. That is exactly
// orderIntent of the order the attempt ran, reworks included.
func replayBody(task string) string {
	if i := strings.LastIndex(task, instructionNoteHead); i >= 0 && strings.HasSuffix(task, "then work on it and commit it as usual.") {
		return task[:i]
	}
	return task
}

// BuildReplay reconstructs a fresh order from an archived context: the
// archived order's body and frontmatter (minus what names the original run),
// based on the recorded workspace_base commit, carrying the pinned recipe
// and, unless drift is allowed, the digest the rebuilt bundle must have.
func BuildReplay(a *ArchivedContext, o ReplayOptions) (Replay, error) {
	rec := a.Record
	if a.Recipe == nil {
		return Replay{}, fmt.Errorf("context %s has no pinned recipe to replay", shortHex(rec.Digest))
	}
	base := rec.WorkspaceBase
	if o.Base != "" && o.Base != rec.WorkspaceBase {
		if !o.AllowDrift {
			return Replay{}, fmt.Errorf("--base %s is not the recorded workspace_base %s, so the context can drift; pass --allow-drift to replay on it", o.Base, shortHex(rec.WorkspaceBase))
		}
		base = o.Base
	}
	if base == "" {
		return Replay{}, fmt.Errorf("context %s records no workspace_base; pass --base REF --allow-drift", shortHex(rec.Digest))
	}
	if !IsCommitSHA(base) && base != o.Base {
		return Replay{}, fmt.Errorf("context %s: recorded workspace_base is not a commit", shortHex(rec.Digest))
	}
	now := o.Now
	if now.IsZero() {
		now = time.Now()
	}
	name := o.Name
	if name == "" {
		stamp := now.UTC().Format("20060102-150405")
		name = "replay-" + rec.Digest[:12] + "-" + stamp
		if rec.Run != "" && ValidName(rec.Run) {
			name = trimName(rec.Run, 64-len("-replay-"+stamp)) + "-replay-" + stamp
		}
	}
	if !ValidName(name) {
		return Replay{}, fmt.Errorf("invalid replay name %q", name)
	}
	harnessName, model := rec.Harness, rec.Model
	if o.Harness != "" {
		harnessName = o.Harness
		if o.Model == "" {
			// The original model belongs to the original harness.
			model = ""
		}
	}
	if o.Model != "" {
		model = o.Model
	}
	front := []string{"name: " + name}
	if o.Host != "" {
		front = append(front, "host: "+o.Host)
	}
	front = append(front, "base: "+base, "harness: "+harnessName)
	if model != "" {
		front = append(front, "model: "+model)
	}
	sawRepo := false
	for _, line := range frontmatterLines(rec.OrderText) {
		k, _, _ := strings.Cut(strings.TrimSpace(line), ":")
		if replayKeep[k] {
			sawRepo = sawRepo || k == "repo"
			front = append(front, strings.TrimSpace(line))
		}
	}
	if !sawRepo {
		if rec.Repo == "" {
			return Replay{}, fmt.Errorf("context %s records no repo", shortHex(rec.Digest))
		}
		front = append(front, "repo: "+rec.Repo)
	}
	text := "---\n" + strings.Join(front, "\n") + "\n---\n\n" + replayBody(a.Bundle.Task) + "\n"
	text, err := WithContextRecipe(text, a.Recipe)
	if err != nil {
		return Replay{}, err
	}
	expect := ""
	if !o.AllowDrift {
		// Parse accepts expect_context only beside a recipe, so it goes in
		// after the recipe does.
		expect = rec.Digest
		text = "---\nexpect_context: " + expect + "\n" + strings.TrimPrefix(text, "---\n")
	}
	parsed, err := Parse(text)
	if err != nil {
		return Replay{}, fmt.Errorf("reconstructed order: %w", err)
	}
	return Replay{Order: text, Name: name, Host: o.Host, Repo: parsed.Repo, Base: base, WorkspaceBase: rec.WorkspaceBase, Digest: rec.Digest,
		RecipeSHA256: rec.RecipeSHA256, Harness: parsed.Harness, Model: parsed.Model, ExpectDigest: expect, AllowDrift: o.AllowDrift}, nil
}

// frontmatterLines are the lines between an order's --- fences.
func frontmatterLines(text string) []string {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	if len(lines) == 0 || lines[0] != "---" {
		return nil
	}
	for i, line := range lines[1:] {
		if line == "---" {
			return lines[1 : i+1]
		}
	}
	return nil
}

// trimName shortens a run name to n characters without a trailing hyphen.
func trimName(name string, n int) string {
	if len(name) > n {
		name = name[:n]
	}
	return strings.TrimRight(name, "-")
}
