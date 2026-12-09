package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type ClimbMeasurement struct {
	Score  float64 `json:"score"`
	Errors int     `json:"errors"`
	RAMMB  float64 `json:"ram_headroom_mb"`
	DiskMB float64 `json:"disk_headroom_mb"`
}
type ClimbOps interface {
	ResolveBase(context.Context, ClimbSpec) (string, error)
	List(context.Context) (map[string]Row, error)
	Start(context.Context, string, string) error
	Stop(context.Context, string) error
	Evaluate(context.Context, ClimbSpec, ClimbCandidate) (ClimbMeasurement, bool, error)
}
type localClimbOps struct{ localSwarmOps }

func (o localClimbOps) ResolveBase(ctx context.Context, s ClimbSpec) (string, error) {
	cfg, e := Load(ConfigPath(""))
	if e != nil {
		return "", fmt.Errorf("dispatch configuration unavailable")
	}
	root := o.host.Workspace
	if root == "" {
		root = cfg.Workspace
	}
	repo := resolveRepo(s.Repo, root)
	if _, e = climbCommand(ctx, repo, "git", "fetch", "--no-write-fetch-head", "origin"); e != nil {
		return "", e
	}
	head, e := climbCommand(ctx, repo, "git", "rev-parse", "--verify", "--end-of-options", "refs/remotes/origin/"+s.Base+"^{commit}")
	head = strings.TrimSpace(head)
	if e != nil || !climbSHA.MatchString(head) {
		return "", fmt.Errorf("cannot pin climb base")
	}
	return head, nil
}
func climbActive(s string) bool { return s == "attempting" || s == "live" || s == "queued" }

var climbSHA = regexp.MustCompile(`^[0-9a-f]{40,64}$`)

// Discard command output on failure: stderr can contain secrets and host paths.
func climbCommand(ctx context.Context, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.WaitDelay = 2 * time.Second
	cmd.Dir = dir
	var b climbBuffer
	cmd.Stdout = &b
	cmd.Stderr = io.Discard
	if cmd.Run() != nil {
		return "", fmt.Errorf("candidate git operation failed")
	}
	return b.String(), nil
}

type climbBuffer struct{ bytes.Buffer }

func (b *climbBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > 1<<20 {
		return 0, fmt.Errorf("output limit")
	}
	return b.Buffer.Write(p)
}
func (o localClimbOps) Evaluate(ctx context.Context, s ClimbSpec, c ClimbCandidate) (ClimbMeasurement, bool, error) {
	ctx, cancelAll := context.WithTimeout(ctx, time.Duration(s.Metric.TimeoutMin+5)*time.Minute)
	defer cancelAll()
	var m ClimbMeasurement
	if !climbSHA.MatchString(c.Head) {
		return m, false, fmt.Errorf("candidate requires a commit SHA")
	}
	repo := filepath.Join(Root(), c.Run, "wt")
	// Check ancestry and the original pinned base; protected edits cannot be
	// laundered through successive generations.
	if !climbSHA.MatchString(c.ProtectedBase) || !climbSHA.MatchString(c.ParentHead) {
		return m, false, fmt.Errorf("candidate lacks pinned ancestry")
	}
	if _, e := climbCommand(ctx, repo, "git", "merge-base", "--is-ancestor", c.ProtectedBase, c.Head); e != nil {
		return m, true, nil
	}
	if _, e := climbCommand(ctx, repo, "git", "merge-base", "--is-ancestor", c.ParentHead, c.Head); e != nil {
		return m, true, nil
	}
	pushed, e := climbCommand(ctx, repo, "git", "ls-remote", "origin", "refs/heads/d/"+c.Run)
	if e != nil || !strings.HasPrefix(pushed, c.Head+"\t") {
		return m, false, fmt.Errorf("candidate is not pushed")
	}
	files, e := climbCommand(ctx, repo, "git", "diff", "--name-only", "--no-renames", "-z", c.ProtectedBase, c.Head, "--")
	if e != nil {
		return m, false, e
	}
	for _, p := range strings.Split(files, "\x00") {
		for _, g := range s.Protect {
			if climbGlob(g, p) {
				return m, true, nil
			}
		}
	}
	tmp, e := os.MkdirTemp("", "hev-climb-score-")
	if e != nil {
		return m, false, fmt.Errorf("cannot create scoring checkout")
	}
	defer os.RemoveAll(tmp)
	checkout := filepath.Join(tmp, "tree")
	if _, e = climbCommand(ctx, repo, "git", "worktree", "add", "--detach", checkout, c.Head); e != nil {
		return m, false, e
	}
	defer func() {
		_, _ = climbCommand(context.Background(), repo, "git", "worktree", "remove", "--force", checkout)
	}()
	ctx, cancel := context.WithTimeout(ctx, time.Duration(s.Metric.TimeoutMin)*time.Minute)
	defer cancel()
	r := s.rungs()[c.Rung]
	args := append(append([]string{}, s.Metric.Command...), r.Args...)
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.WaitDelay = 2 * time.Second
	cmd.Dir = checkout
	// A scorer gets scale inputs and a scratch home, never host credentials.
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + tmp, "USERPROFILE=" + tmp, "LANG=C"}
	for _, k := range []string{"SYSTEMROOT", "COMSPEC", "PATHEXT", "TEMP", "TMP"} {
		if v := os.Getenv(k); v != "" {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	for k, v := range r.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var out climbBuffer
	cmd.Stdout = &out
	cmd.Stderr = io.Discard
	if cmd.Run() != nil {
		return m, false, fmt.Errorf("metric command failed or timed out")
	}
	if s.Metric.Parser == "float" {
		m.Score, e = strconv.ParseFloat(strings.TrimSpace(out.String()), 64)
	} else {
		var raw struct {
			Score  *float64 `json:"score"`
			Errors *int     `json:"errors"`
			RAM    *float64 `json:"ram_headroom_mb"`
			Disk   *float64 `json:"disk_headroom_mb"`
		}
		e = json.Unmarshal(out.Bytes(), &raw)
		if e == nil && (raw.Score == nil || raw.Errors == nil || (r.Gate.MinRAMMB > 0 && raw.RAM == nil) || (r.Gate.MinDiskMB > 0 && raw.Disk == nil)) {
			e = fmt.Errorf("missing measurement")
		}
		if e == nil {
			m.Score = *raw.Score
			m.Errors = *raw.Errors
			if raw.RAM != nil {
				m.RAMMB = *raw.RAM
			}
			if raw.Disk != nil {
				m.DiskMB = *raw.Disk
			}
		}
	}
	if e != nil || !climbFinite(m.Score) || m.Errors < 0 || !climbFinite(m.RAMMB) || !climbFinite(m.DiskMB) {
		return m, false, fmt.Errorf("invalid metric result")
	}
	return m, false, nil
}
func climbSupervisorTick(ctx context.Context, name string) error {
	if IsClimb(name) {
		return ClimbTick(ctx, name, localClimbOps{newLocalSwarmOps(name)}, time.Now().UTC())
	}
	return swarmSupervisorTick(ctx, name)
}
func climbGate(s ClimbSpec, r ClimbRung, m ClimbMeasurement) bool {
	// Zero errors is always required, even when a metric threshold is omitted.
	limit := 0
	if r.Gate.MaxErrors != nil {
		limit = *r.Gate.MaxErrors
	}
	return m.Errors <= limit && (r.Gate.Metric == nil || s.reaches(m.Score, *r.Gate.Metric)) && m.RAMMB >= r.Gate.MinRAMMB && m.DiskMB >= r.Gate.MinDiskMB
}
func climbFits(s ClimbSpec, st ClimbState, r int, now time.Time) string {
	hours := float64(s.workerTimeout(r)) / 60
	if s.Budget.Attempts > 0 && st.Attempts >= s.Budget.Attempts {
		return "budget attempts exhausted"
	}
	if s.Budget.AgentHours > 0 && st.HoursUsed+hours > s.Budget.AgentHours+1e-9 {
		return "budget projection exceeds agent_hours"
	}
	if cap := s.rungs()[r].BudgetCap; cap > 0 && st.Scoreboard[r].Hours+hours > cap+1e-9 {
		return "rung budget cap"
	}
	if now.Add(time.Duration(s.workerTimeout(r)+s.Metric.TimeoutMin) * time.Minute).After(st.Started.Add(time.Duration(s.StopRules.TimeoutMin) * time.Minute)) {
		return "timeout projection exceeds deadline"
	}
	return ""
}
func ClimbTick(ctx context.Context, name string, ops ClimbOps, now time.Time) error {
	tickStarted := time.Now()
	clockNow := func() time.Time { return now.Add(time.Since(tickStarted)) }
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	u, e := lockClimb(name)
	if e != nil {
		return e
	}
	defer u()
	s, st, e := loadClimb(name)
	if e != nil {
		return e
	}
	dir := OrchestratorDir(name)
	if st.Down || st.Stopped || exists(filepath.Join(dir, "pause")) || exists(filepath.Join(dir, "stop")) {
		return nil
	}
	halt := func(reason string) {
		st.Stopped = true
		st.Reason = fmt.Sprintf("rung %d (%s): %s", st.Rung, s.rungs()[st.Rung].Name, reason)
	}
	hold := func(reason string) { st.Holds = []string{reason}; halt("refusal hold: " + reason) }
	rows, e := ops.List(ctx)
	if e != nil {
		return fmt.Errorf("climb inventory unavailable")
	}
	if st.BaseHead == "" {
		st.BaseHead, e = ops.ResolveBase(ctx, s)
		if e != nil || !climbSHA.MatchString(st.BaseHead) {
			hold("cannot pin base commit")
			return saveClimb(&st)
		}
		if e = saveClimb(&st); e != nil {
			return e
		}
	}
	for i := range st.Candidates {
		c := &st.Candidates[i]
		if !climbActive(c.State) {
			continue
		}
		row, ok := rows[c.Run]
		if !ok {
			if c.State == "attempting" {
				if e = ops.Start(ctx, c.Run, climbOrder(s, *c)); e != nil && !errors.Is(e, errRunExists) {
					hold("candidate launch unconfirmed")
				}
				continue
			}
			hold("candidate missing from inventory")
			continue
		}
		switch row.State {
		case "running", "launch-unconfirmed", "queued":
			c.State = "live"
		case "done":
			if !climbSHA.MatchString(row.Head) {
				c.State = "disqualified"
				c.Reason = "missing candidate commit"
				continue
			}
			c.Head = row.Head
			c.Branch = "d/" + c.Run
			m, dq, err := ops.Evaluate(ctx, s, *c)
			if dq {
				c.State = "disqualified"
				c.Reason = "protected path modified"
				continue
			}
			if err != nil {
				c.State = "held"
				c.Reason = "scorer refused candidate"
				hold(c.Reason)
				continue
			}
			if !climbFinite(m.Score) {
				c.State = "held"
				hold("invalid metric")
				continue
			}
			c.State = "scored"
			score := m.Score
			c.Score = &score
			sb := &st.Scoreboard[c.Rung]
			gate := climbGate(s, s.rungs()[c.Rung], m)
			c.GatePassed = gate
			c.Errors = m.Errors
			if sb.BestScore == nil || (gate && !sb.GatePassed) || (gate == sb.GatePassed && s.better(score, *sb.BestScore)) {
				sb.GatePassed = gate
				sb.BestScore = &score
				sb.Candidate = c.Run
				sb.Head = c.Head
				sb.Branch = c.Branch
				st.GenerationImproved = true
				if c.Rung > 0 && st.Scoreboard[c.Rung-1].BestScore != nil {
					delta := score - *st.Scoreboard[c.Rung-1].BestScore
					sb.Delta = &delta
				}
			}
		case "failed", "timeout", "died":
			c.State = "failed"
			c.Reason = "candidate failed"
		case "blocked", "needs-review", "closed", "stopped":
			c.State = "held"
			c.Reason = "candidate refusal"
			hold(c.Reason)
		default:
			hold("unrecognized candidate state")
		}
	}
	if st.Stopped {
		return saveClimb(&st)
	}
	for _, c := range st.Candidates {
		if climbActive(c.State) {
			return saveClimb(&st)
		}
	}
	if !clockNow().Before(st.Started.Add(time.Duration(s.StopRules.TimeoutMin) * time.Minute)) {
		halt("deadline reached")
		return saveClimb(&st)
	}
	sb := &st.Scoreboard[st.Rung]
	if sb.Attempts > 0 {
		if st.GenerationImproved {
			st.Plateau = 0
		} else {
			st.Plateau++
		}
		if len(s.Rungs) > 0 {
			if !sb.GatePassed {
				halt("gate failed; rung ceiling")
				return saveClimb(&st)
			}
			if st.Rung == len(s.rungs())-1 {
				halt("final rung ceiling reached")
				return saveClimb(&st)
			}
			if why := climbFits(s, st, st.Rung+1, clockNow()); why != "" {
				halt("next rung refused: " + why)
				return saveClimb(&st)
			}
			st.Rung++
			st.Plateau = 0
		} else if s.Target != nil && sb.BestScore != nil && sb.GatePassed && s.reaches(*sb.BestScore, *s.Target) {
			halt("target met")
			return saveClimb(&st)
		}
		if st.Generation >= s.MaxGenerations {
			halt("max generations reached")
			return saveClimb(&st)
		}
		if s.StopRules.Plateau > 0 && st.Plateau >= s.StopRules.Plateau {
			halt("plateau reached")
			return saveClimb(&st)
		}
		st.Generation++
		st.GenerationImproved = false
	}
	parent := s.Base
	parentHead := st.BaseHead
	for j := st.Rung; j >= 0; j-- {
		if st.Scoreboard[j].Head != "" && st.Scoreboard[j].GatePassed {
			parent = st.Scoreboard[j].Branch
			parentHead = st.Scoreboard[j].Head
			break
		}
	}
	for slot := 0; slot < s.Width; slot++ {
		if why := climbFits(s, st, st.Rung, clockNow()); why != "" {
			if slot == 0 {
				halt(why)
			}
			break
		}
		c := ClimbCandidate{Run: fmt.Sprintf("%s-g%d-c%d", name, st.Generation, slot+1), Parent: parent, ParentHead: parentHead, ProtectedBase: st.BaseHead, Generation: st.Generation, Rung: st.Rung, State: "attempting", ReservedHours: float64(s.workerTimeout(st.Rung)) / 60}
		// Persist the reservation and deterministic name before any dispatch RPC.
		st.Candidates = append(st.Candidates, c)
		st.Attempts++
		st.HoursUsed += c.ReservedHours
		st.Scoreboard[st.Rung].Attempts++
		st.Scoreboard[st.Rung].Hours += c.ReservedHours
		if e = saveClimb(&st); e != nil {
			return e
		}
		if e = ops.Start(ctx, c.Run, climbOrder(s, c)); e != nil && !errors.Is(e, errRunExists) {
			hold("candidate launch unconfirmed")
			break
		}
	}
	return saveClimb(&st)
}
