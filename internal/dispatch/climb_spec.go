package dispatch

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"path"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// ClimbSpec compiles to an ordinary orchestrator. Budgets reserve the full
// worker timeout before launch, so a crash cannot restore spent capacity.
type ClimbSpec struct {
	Kind           string         `yaml:"kind"`
	Name           string         `yaml:"name"`
	Host           string         `yaml:"host"`
	Repo           string         `yaml:"repo"`
	Base           string         `yaml:"base"`
	Harness        string         `yaml:"harness"`
	Model          string         `yaml:"model"`
	Reply          string         `yaml:"reply"`
	Goal           string         `yaml:"goal"`
	Metric         ClimbMetric    `yaml:"metric"`
	Direction      string         `yaml:"direction"`
	Target         *float64       `yaml:"target"`
	Protect        []string       `yaml:"protect"`
	Budget         ClimbBudget    `yaml:"budget"`
	MaxGenerations int            `yaml:"max_generations"`
	Width          int            `yaml:"width"`
	TimeoutMin     int            `yaml:"timeout_min"`
	StopRules      ClimbStopRules `yaml:"stop_rules"`
	Rungs          []ClimbRung    `yaml:"rungs"`
	Brief          string         `yaml:"-"`
}
type ClimbBudget struct {
	Attempts   int     `yaml:"attempts" json:"attempts"`
	AgentHours float64 `yaml:"agent_hours" json:"agent_hours"`
}
type ClimbStopRules struct {
	Plateau    int `yaml:"plateau"`
	TimeoutMin int `yaml:"timeout_min"`
}
type ClimbMetric struct {
	Command    []string `yaml:"command"`
	Parser     string   `yaml:"parser"`
	TimeoutMin int      `yaml:"timeout_min"`
}
type ClimbGate struct {
	MaxErrors *int     `yaml:"max_errors"`
	Metric    *float64 `yaml:"metric"`
	MinRAMMB  float64  `yaml:"min_ram_mb"`
	MinDiskMB float64  `yaml:"min_disk_mb"`
}
type ClimbRung struct {
	Name       string            `yaml:"name"`
	Env        map[string]string `yaml:"env"`
	Args       []string          `yaml:"args"`
	Gate       ClimbGate         `yaml:"gate"`
	BudgetCap  float64           `yaml:"budget_cap"`
	TimeoutMin int               `yaml:"timeout_min"`
}

func climbFinite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }
func ParseClimb(text string) (ClimbSpec, error) {
	var s ClimbSpec
	if len(text) > 1<<20 {
		return s, fmt.Errorf("climb spec too large")
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	if !strings.HasPrefix(text, "---\n") {
		return s, fmt.Errorf("climb file must start with frontmatter")
	}
	front, body, ok := strings.Cut(text[4:], "\n---")
	if !ok || (body != "" && !strings.HasPrefix(body, "\n")) {
		return s, fmt.Errorf("unclosed climb frontmatter")
	}
	d := yaml.NewDecoder(bytes.NewBufferString(front))
	d.KnownFields(true)
	if d.Decode(&s) != nil {
		return s, fmt.Errorf("invalid climb frontmatter (check field names and types)")
	}
	var extra any
	if d.Decode(&extra) != io.EOF {
		return s, fmt.Errorf("one frontmatter document required")
	}
	s.Brief = strings.TrimSpace(body)
	if s.Width == 0 {
		s.Width = 1
	}
	if s.TimeoutMin == 0 {
		s.TimeoutMin = 30
	}
	if s.Metric.TimeoutMin == 0 {
		s.Metric.TimeoutMin = 5
	}
	if s.Metric.Parser == "" {
		s.Metric.Parser = "json"
	}
	if s.StopRules.TimeoutMin == 0 {
		s.StopRules.TimeoutMin = 1440
	}
	return s, s.Validate()
}
func (s ClimbSpec) Validate() error {
	if s.Kind != "climb" || !ValidName(s.Name) || len(s.Name) > 60 {
		return fmt.Errorf("kind must be climb with a valid name of at most 60 characters")
	}
	if s.Host == "" || s.Repo == "" || s.Base == "" || s.Harness == "" || s.Model == "" || s.Reply == "" || strings.TrimSpace(s.Goal) == "" {
		return fmt.Errorf("host, repo, base, harness, model, reply and goal required")
	}
	if len(s.Base) > 200 || !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_./-]*$`).MatchString(s.Base) || strings.Contains(s.Base, "..") {
		return fmt.Errorf("base must be a repository branch name")
	}
	if s.Direction != "min" && s.Direction != "max" {
		return fmt.Errorf("direction must be min or max")
	}
	if s.Target != nil && !climbFinite(*s.Target) {
		return fmt.Errorf("target must be finite")
	}
	if s.Budget.Attempts < 0 || s.Budget.AgentHours < 0 || !climbFinite(s.Budget.AgentHours) || (s.Budget.Attempts == 0 && s.Budget.AgentHours == 0) {
		return fmt.Errorf("budget requires positive finite attempts or agent_hours; zero is refused")
	}
	if s.MaxGenerations < 1 || s.MaxGenerations > 1000 || s.Width < 1 || s.Width > 8 || s.MaxGenerations*s.Width > 4096 {
		return fmt.Errorf("max_generations (1..1000) and width (1..8) must bound at most 4096 candidates")
	}
	if s.TimeoutMin < 1 || s.TimeoutMin > 1440 || s.Metric.TimeoutMin < 1 || s.Metric.TimeoutMin > 1440 || s.StopRules.TimeoutMin < 1 || s.StopRules.TimeoutMin > 43200 || s.StopRules.Plateau < 0 {
		return fmt.Errorf("timeouts and stop rules must be bounded and positive")
	}
	if len(s.Metric.Command) == 0 || s.Metric.Command[0] == "" || (s.Metric.Parser != "json" && s.Metric.Parser != "float") {
		return fmt.Errorf("metric requires command argv and parser json or float")
	}
	for _, g := range s.Protect {
		if e := validateClimbGlob(g); e != nil {
			return e
		}
	}
	if len(s.Rungs) > 32 {
		return fmt.Errorf("at most 32 rungs")
	}
	names := map[string]bool{}
	for _, r := range s.Rungs {
		if !ValidLabel(r.Name) || names[r.Name] {
			return fmt.Errorf("rung names must be valid, nonempty and unique")
		}
		names[r.Name] = true
		if r.BudgetCap < 0 || !climbFinite(r.BudgetCap) || r.TimeoutMin < 0 || r.TimeoutMin > 1440 || (r.Gate.MaxErrors != nil && *r.Gate.MaxErrors < 0) || r.Gate.MinRAMMB < 0 || r.Gate.MinDiskMB < 0 || !climbFinite(r.Gate.MinRAMMB) || !climbFinite(r.Gate.MinDiskMB) || (r.Gate.Metric != nil && !climbFinite(*r.Gate.Metric)) {
			return fmt.Errorf("rung limits must be finite and nonnegative")
		}
		for k := range r.Env {
			if !climbEnvName(k) {
				return fmt.Errorf("rung env permits only CLIMB_SCALE_ variables")
			}
		}
	}
	return nil
}
func climbEnvName(k string) bool {
	if !strings.HasPrefix(k, "CLIMB_SCALE_") {
		return false
	}
	for _, c := range k {
		if !(c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_') {
			return false
		}
	}
	return true
}
func validateClimbGlob(g string) error {
	if len(g) > 512 || len(strings.Split(g, "/")) > 64 || g == "" || strings.HasPrefix(g, "/") || strings.Contains(g, "\\") || strings.Contains(g, ":") {
		return fmt.Errorf("protect requires relative repository globs")
	}
	for _, p := range strings.Split(g, "/") {
		if p == ".." || p == "." || p == "" {
			return fmt.Errorf("protect requires normalized repository globs")
		}
		if strings.Contains(p, "**") && p != "**" {
			return fmt.Errorf("** must be an entire protect path component")
		}
	}
	if _, e := path.Match(g, ""); e != nil {
		return fmt.Errorf("invalid protect glob")
	}
	return nil
}
func climbGlob(g, p string) bool {
	a, b := strings.Split(g, "/"), strings.Split(p, "/")
	memo := map[[2]int]bool{}
	seen := map[[2]int]bool{}
	var match func(int, int) bool
	match = func(i, j int) (result bool) {
		key := [2]int{i, j}
		if seen[key] {
			return memo[key]
		}
		defer func() { seen[key] = true; memo[key] = result }()
		if i == len(a) {
			return j == len(b)
		}
		if a[i] == "**" {
			return match(i+1, j) || (j < len(b) && match(i, j+1))
		}
		if j == len(b) {
			return false
		}
		ok, _ := path.Match(a[i], b[j])
		return ok && match(i+1, j+1)
	}
	return match(0, 0)
}
func (s ClimbSpec) rungs() []ClimbRung {
	if len(s.Rungs) == 0 {
		return []ClimbRung{{Name: "single"}}
	}
	return s.Rungs
}
func (s ClimbSpec) workerTimeout(r int) int {
	if n := s.rungs()[r].TimeoutMin; n > 0 {
		return n
	}
	return s.TimeoutMin
}
func (s ClimbSpec) better(a, b float64) bool {
	if s.Direction == "min" {
		return a < b
	}
	return a > b
}
func (s ClimbSpec) reaches(a, b float64) bool { return a == b || s.better(a, b) }
func CompileClimbSpec(s ClimbSpec) (string, error) {
	sw := SwarmSpec{Name: s.Name, Goal: s.Goal, Host: s.Host, Reply: s.Reply, Harness: s.Harness, Model: s.Model, Every: "24h", MaxLifetime: fmt.Sprintf("%dm", s.StopRules.TimeoutMin)}
	sw.Budget.ConcurrentRuns = s.Width
	sw.Roles = []SwarmRole{{Order: SwarmOrder{Repo: s.Repo}}}
	text, e := CompileSwarmSpec(sw)
	if e != nil {
		return "", e
	}
	front, _, _ := strings.Cut(text[4:], "\n---")
	return "---\n" + front + "\n---\nCode owns climb launches, selection, scoring and stop rules. Never dispatch candidates or merge. A person uses hev orchestrate climb promote.\n", nil
}
func climbOrder(s ClimbSpec, c ClimbCandidate) string {
	o := map[string]any{"name": c.Run, "host": s.Host, "repo": s.Repo, "base": c.Parent, "harness": s.Harness, "model": s.Model, "reply": s.Reply, "timeout": s.workerTimeout(c.Rung), "validation": "none"}
	b, _ := yaml.Marshal(o)
	return "---\n" + string(b) + "---\n" + s.Goal + "\n\n" + s.Brief + fmt.Sprintf("\n\nCandidate %s, generation %d, rung %s. Improve the metric from the parent commit. Never modify protected paths: %s. Commit and push this candidate branch; do not merge or launch other workers. No PR is required.\n\n## Acceptance\n- Keep every protected path unchanged.\n- Commit and push the implementation on this candidate branch for host scoring.\n", c.Run, c.Generation, s.rungs()[c.Rung].Name, strings.Join(s.Protect, ", "))
}
