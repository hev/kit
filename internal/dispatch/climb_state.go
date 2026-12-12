package dispatch

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

type ClimbCandidate struct {
	Run           string   `json:"candidate"`
	Parent        string   `json:"parent"`
	ParentHead    string   `json:"parent_head"`
	ProtectedBase string   `json:"protected_base"`
	Generation    int      `json:"generation"`
	Rung          int      `json:"rung"`
	State         string   `json:"state"`
	Head          string   `json:"head,omitempty"`
	Branch        string   `json:"branch,omitempty"`
	GatePassed    bool     `json:"gate_passed"`
	Errors        int      `json:"errors"`
	Score         *float64 `json:"score,omitempty"`
	Reason        string   `json:"reason,omitempty"`
	ReservedHours float64  `json:"reserved_hours"`
}
type ClimbRungScore struct {
	Name       string   `json:"name"`
	BestScore  *float64 `json:"best_score,omitempty"`
	Candidate  string   `json:"candidate,omitempty"`
	Head       string   `json:"head,omitempty"`
	Branch     string   `json:"branch,omitempty"`
	Delta      *float64 `json:"delta,omitempty"`
	Attempts   int      `json:"attempts"`
	Hours      float64  `json:"agent_hours"`
	GatePassed bool     `json:"gate_passed"`
}
type ClimbState struct {
	Name               string           `json:"name"`
	BaseHead           string           `json:"base_head"`
	GenerationImproved bool             `json:"generation_improved"`
	Started            time.Time        `json:"started"`
	Rung               int              `json:"rung"`
	Generation         int              `json:"generation"`
	Candidates         []ClimbCandidate `json:"candidates"`
	Scoreboard         []ClimbRungScore `json:"scoreboard"`
	Attempts           int              `json:"attempts"`
	Budget             ClimbBudget      `json:"budget"`
	HoursUsed          float64          `json:"agent_hours_used"`
	HoursRemaining     float64          `json:"agent_hours_remaining"`
	AttemptsRemaining  int              `json:"attempts_remaining"`
	ActiveRuns         []string         `json:"active_runs"`
	Holds              []string         `json:"holds"`
	Stopped            bool             `json:"stopped"`
	Reason             string           `json:"reason,omitempty"`
	Down               bool             `json:"down"`
	Paused             bool             `json:"paused"`
	Promoted           string           `json:"promoted,omitempty"`
	Plateau            int              `json:"plateau"`
}

var climbLaunch = LaunchOrchestrator

func IsClimb(name string) bool {
	return ValidName(name) && exists(filepath.Join(OrchestratorDir(name), "climb.json"))
}
func lockClimb(name string) (func(), error) {
	if !ValidName(name) {
		return nil, fmt.Errorf("invalid climb name")
	}
	p := filepath.Join(OrchestratorDir(name), "climb-lock")
	if e := os.MkdirAll(p, 0700); e != nil {
		return nil, fmt.Errorf("cannot lock climb state")
	}
	unlock, err := lockDirectory(p)
	if err != nil {
		return nil, fmt.Errorf("cannot lock climb state")
	}
	return unlock, nil
}
func loadClimb(name string) (ClimbSpec, ClimbState, error) {
	var st ClimbState
	if !IsClimb(name) {
		return ClimbSpec{}, st, fmt.Errorf("climb not found")
	}
	b, e := os.ReadFile(filepath.Join(OrchestratorDir(name), "climb.md"))
	if e != nil {
		return ClimbSpec{}, st, fmt.Errorf("cannot read climb spec")
	}
	s, e := ParseClimb(string(b))
	if e != nil {
		return s, st, e
	}
	if readJSON(filepath.Join(OrchestratorDir(name), "climb.json"), &st) != nil {
		return s, st, fmt.Errorf("cannot read climb state")
	}
	return s, st, nil
}
func saveClimb(st *ClimbState) error {
	st.AttemptsRemaining = max(0, st.Budget.Attempts-st.Attempts)
	st.HoursRemaining = max(0, st.Budget.AgentHours-st.HoursUsed)
	st.ActiveRuns = []string{}
	for _, c := range st.Candidates {
		if climbActive(c.State) {
			st.ActiveRuns = append(st.ActiveRuns, c.Run)
		}
	}
	if WriteJSON(filepath.Join(OrchestratorDir(st.Name), "climb.json"), st) != nil {
		return fmt.Errorf("cannot save climb state")
	}
	return nil
}
func ClimbStatus(name string) (ClimbState, error) {
	if !IsClimb(name) {
		return ClimbState{}, fmt.Errorf("climb not found")
	}
	u, e := lockClimb(name)
	if e != nil {
		return ClimbState{}, e
	}
	defer u()
	_, st, e := loadClimb(name)
	st.Paused = exists(filepath.Join(OrchestratorDir(name), "pause"))
	return st, e
}
func ClimbUp(text string, dry bool) (string, error) {
	s, e := ParseClimb(text)
	if e != nil {
		return "", e
	}
	if _, e = swarmLocalHostName(SwarmSpec{Host: s.Host}); e != nil {
		return "", fmt.Errorf("climb requires a local dispatch host")
	}
	orch, e := CompileClimbSpec(s)
	if e != nil {
		return "", fmt.Errorf("cannot compile climb")
	}
	if _, e = ParseOrchestrator(orch); e != nil {
		return "", fmt.Errorf("invalid compiled climb orchestrator")
	}
	if dry {
		return orch, nil
	}
	if _, e = LoadOrchestrator(s.Name); e == nil && !IsClimb(s.Name) {
		return "", fmt.Errorf("name already belongs to another orchestrator")
	}
	u, e := lockClimb(s.Name)
	if e != nil {
		return "", e
	}
	defer u()
	dir := OrchestratorDir(s.Name)
	if IsClimb(s.Name) {
		old, e := os.ReadFile(filepath.Join(dir, "climb.md"))
		if e != nil || string(old) != text {
			return "", fmt.Errorf("climb is immutable; use a new name for changed policy")
		}
		_, st, e := loadClimb(s.Name)
		if e != nil {
			return "", e
		}
		if !st.Down && !st.Stopped && !processRecordLive(filepath.Join(dir, "supervisor.json")) {
			if climbLaunch(s.Name) != nil {
				return "", fmt.Errorf("climb supervisor launch failed")
			}
		}
		return orch, nil
	}
	if _, e = ApplyOrchestrator(orch, false); e != nil {
		return "", fmt.Errorf("cannot apply climb orchestrator")
	}
	st := ClimbState{Name: s.Name, Started: time.Now().UTC(), Generation: 1, Budget: s.Budget, Candidates: []ClimbCandidate{}, Scoreboard: []ClimbRungScore{}, Holds: []string{}}
	for _, r := range s.rungs() {
		st.Scoreboard = append(st.Scoreboard, ClimbRungScore{Name: r.Name})
	}
	if os.WriteFile(filepath.Join(dir, "climb.md"), []byte(text), 0600) != nil {
		return "", fmt.Errorf("cannot write climb spec")
	}
	if e = saveClimb(&st); e != nil {
		return "", e
	}
	if e = climbLaunch(s.Name); e != nil {
		return "", fmt.Errorf("climb saved but supervisor launch failed")
	}
	return orch, nil
}
func ClimbPromote(name, candidate string) (ClimbCandidate, error) {
	u, e := lockClimb(name)
	if e != nil {
		return ClimbCandidate{}, e
	}
	defer u()
	_, st, e := loadClimb(name)
	if e != nil {
		return ClimbCandidate{}, e
	}
	if candidate == "" {
		candidate = st.Scoreboard[st.Rung].Candidate
	}
	for _, c := range st.Candidates {
		if c.Run == candidate && c.State == "scored" && c.Score != nil && c.GatePassed {
			st.Promoted = c.Run
			return c, saveClimb(&st)
		}
	}
	return ClimbCandidate{}, fmt.Errorf("promotion requires a scored, qualified candidate")
}
func ClimbControl(ctx context.Context, name, action string, ops ClimbOps) error {
	if !IsClimb(name) {
		return fmt.Errorf("climb not found")
	}
	u, e := lockClimb(name)
	if e != nil {
		return e
	}
	defer u()
	_, st, e := loadClimb(name)
	if e != nil {
		return e
	}
	switch action {
	case "pause", "resume":
		if st.Down && action == "resume" {
			return fmt.Errorf("climb is down; use a new climb")
		}
		if e = OrchestratorControl(name, action, ""); e != nil {
			return fmt.Errorf("cannot change climb lifecycle")
		}
	case "down":
		if e = OrchestratorControl(name, "stop", ""); e != nil {
			return fmt.Errorf("cannot stop climb orchestrator")
		}
		if ops == nil {
			ops = localClimbOps{newLocalSwarmOps("")}
		}
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		st.Down = true
		for i := range st.Candidates {
			c := &st.Candidates[i]
			if climbActive(c.State) {
				if ops.Stop(ctx, c.Run) != nil {
					st.Holds = []string{"down: worker stop unconfirmed"}
					_ = saveClimb(&st)
					return fmt.Errorf("worker stop unconfirmed; retry down")
				}
				rows, err := ops.List(ctx)
				row, ok := rows[c.Run]
				if err != nil || !ok || row.State == "running" || row.State == "queued" || row.State == "launch-unconfirmed" {
					st.Holds = []string{"down: worker stop unconfirmed"}
					_ = saveClimb(&st)
					return fmt.Errorf("worker stop unconfirmed; retry down")
				}
				c.State = "stopped"
			}
		}
	default:
		return fmt.Errorf("unknown climb lifecycle action")
	}
	return saveClimb(&st)
}
