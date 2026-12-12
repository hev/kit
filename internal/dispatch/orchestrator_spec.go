package dispatch

import (
	"bytes"
	"fmt"
	"github.com/hev/kit/internal/harness"
	"github.com/hev/kit/internal/hostlabel"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// OrchestratorSpec is the opt-in declaration. The body is the standing brief.
type OrchestratorSpec struct {
	WorkspaceName string        `yaml:"workspace,omitempty" json:"workspace,omitempty"`
	Fallbacks     FallbackChain `yaml:"fallbacks,omitempty" json:"fallbacks"`
	Kind          string        `yaml:"kind" json:"kind"`
	Name          string        `yaml:"name" json:"name"`
	Goal          string        `yaml:"goal" json:"goal"`
	Host          string        `yaml:"host,omitempty" json:"host,omitempty"`
	Mode          string        `yaml:"mode,omitempty" json:"mode"`
	Every         string        `yaml:"every,omitempty" json:"every,omitempty"`
	Until         string        `yaml:"until,omitempty" json:"until,omitempty"`
	RoundTimeout  string        `yaml:"round_timeout,omitempty" json:"round_timeout,omitempty"`
	MaxLifetime   string        `yaml:"max_lifetime,omitempty" json:"max_lifetime,omitempty"`
	Harness       string        `yaml:"harness,omitempty" json:"harness"`
	Model         string        `yaml:"model,omitempty" json:"model,omitempty"`
	Effort        string        `yaml:"effort,omitempty" json:"effort,omitempty"`
	Reply         string        `yaml:"reply,omitempty" json:"reply,omitempty"`
	// NotifyRoute pull keeps owner notices queued for notices pull.
	NotifyRoute string `yaml:"notify_route,omitempty" json:"notify_route,omitempty"`
	Manages     struct {
		Runs  RunScope `yaml:"runs" json:"runs"`
		Repos []string `yaml:"repos,omitempty" json:"repos,omitempty"`
		Hosts []string `yaml:"hosts,omitempty" json:"hosts,omitempty"`
	} `yaml:"manages" json:"manages"`
	Authority []string `yaml:"authority,omitempty" json:"authority"`
	Budget    struct {
		ConcurrentRuns int     `yaml:"concurrent_runs,omitempty" json:"concurrent_runs"`
		RunsPerDay     int     `yaml:"runs_per_day,omitempty" json:"runs_per_day"`
		USDPerDay      float64 `yaml:"usd_per_day,omitempty" json:"usd_per_day,omitempty"`
	} `yaml:"budget,omitempty" json:"budget"`
	Handoff struct {
		RotateAfter int `yaml:"rotate_after,omitempty" json:"rotate_after"`
	} `yaml:"handoff,omitempty" json:"handoff"`
	Idle        string             `yaml:"idle,omitempty" json:"idle"`
	Source      OrchestratorSource `yaml:"source,omitempty" json:"source"`
	Agent       string             `yaml:"agent,omitempty" json:"agent"`
	PauseFile   string             `yaml:"pause_file,omitempty" json:"pause_file,omitempty"`
	NamePattern string             `yaml:"name_pattern,omitempty" json:"name_pattern,omitempty"`
	AllowNested bool               `yaml:"allow_nested,omitempty" json:"allow_nested"`
	Brief       string             `yaml:"-" json:"brief"`
}

type RunScope struct {
	Selector string   `yaml:"selector,omitempty" json:"selector,omitempty"`
	Names    []string `yaml:"names,omitempty" json:"names,omitempty"`
}

func (r *RunScope) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		if n.Value != "mine" {
			return fmt.Errorf("runs scalar must be mine")
		}
		r.Selector = "mine"
		return nil
	}
	// Decode explicitly so unknown nested fields cannot silently expand scope.
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("runs must be a mapping or mine")
	}
	seen := map[string]bool{}
	for i := 0; i < len(n.Content); i += 2 {
		if seen[n.Content[i].Value] {
			return fmt.Errorf("duplicate runs field %s", n.Content[i].Value)
		}
		seen[n.Content[i].Value] = true
		switch n.Content[i].Value {
		case "selector":
			if err := n.Content[i+1].Decode(&r.Selector); err != nil {
				return err
			}
		case "names":
			if err := n.Content[i+1].Decode(&r.Names); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unknown runs field %s", n.Content[i].Value)
		}
	}
	return nil
}

func OrchestratorDuration(v string) (time.Duration, error) {
	if strings.HasSuffix(v, "d") {
		n, e := strconv.ParseFloat(strings.TrimSuffix(v, "d"), 64)
		if e != nil || n <= 0 || n > 3650 {
			return 0, fmt.Errorf("invalid duration %q", v)
		}
		d := time.Duration(n * float64(24*time.Hour))
		if d <= 0 {
			return 0, fmt.Errorf("invalid duration %q", v)
		}
		return d, nil
	}
	d, e := time.ParseDuration(v)
	if e != nil || d <= 0 {
		return 0, fmt.Errorf("invalid duration %q", v)
	}
	return d, nil
}
func ParseOrchestrator(text string) (OrchestratorSpec, error) {
	s := OrchestratorSpec{RoundTimeout: "30m", Mode: "once", Harness: DefaultOrchestratorHarness, Idle: "skip", Agent: "on", Authority: []string{"say", "notify"}}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	if !strings.HasPrefix(text, "---\n") {
		return s, fmt.Errorf("spec must start with ---")
	}
	front, body, ok := strings.Cut(text[4:], "\n---")
	if !ok || (body != "" && !strings.HasPrefix(body, "\n")) {
		return s, fmt.Errorf("unclosed frontmatter")
	}
	d := yaml.NewDecoder(bytes.NewBufferString(front))
	d.KnownFields(true)
	if e := d.Decode(&s); e != nil {
		return s, e
	}
	var extra any
	if e := d.Decode(&extra); e != io.EOF {
		return s, fmt.Errorf("one frontmatter document required")
	}
	s.Brief = strings.TrimSpace(body)
	return s, s.Validate()
}

// ManagedRemoteHosts collects explicit routing labels, folding host aliases.
func (s OrchestratorSpec) ManagedRemoteHosts(owner string) []string {
	seen := map[string]bool{hostlabel.Canonical(owner): true}
	var hosts []string
	add := func(host string) {
		if key := hostlabel.Canonical(host); key != "" && !seen[key] {
			seen[key] = true
			hosts = append(hosts, host)
		}
	}
	for _, host := range s.Manages.Hosts {
		add(host)
	}
	for _, run := range s.Manages.Runs.Names {
		if host, _, qualified := strings.Cut(run, "/"); qualified {
			add(host)
		}
	}
	return hosts
}

func OrchestratorSpecForHost(text, host string) (string, error) {
	if _, err := ParseOrchestrator(text); err != nil {
		return "", err
	}
	front, body, _ := strings.Cut(strings.ReplaceAll(text, "\r\n", "\n")[4:], "\n---")
	// Keep scalar spellings and explicit empty fields (such as authority:
	// []) intact. Changing host must not change the admitted scope.
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(front), &doc); err != nil {
		return "", err
	}
	mapping := doc.Content[0]
	value := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: host}
	replaced := false
	for i := 0; i < len(mapping.Content); i += 2 {
		var key string
		if err := mapping.Content[i].Decode(&key); err != nil {
			return "", err
		}
		if key == "host" {
			previous := mapping.Content[i+1]
			if previous.Anchor != "" {
				expandHostAliases(mapping, previous)
			}
			mapping.Content[i+1] = value
			replaced = true
			break
		}
	}
	if !replaced {
		mapping.Content = append(mapping.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "host"}, value)
	}
	data, err := yaml.Marshal(&doc)
	if err != nil {
		return "", err
	}
	return "---\n" + string(data) + "---" + body, nil
}

// An alias elsewhere in the document keeps the original host scalar.
func expandHostAliases(node, previous *yaml.Node) {
	if node.Kind == yaml.AliasNode && node.Alias == previous {
		*node = *previous
		node.Anchor = ""
	}
	for _, child := range node.Content {
		expandHostAliases(child, previous)
	}
}

func (s OrchestratorSpec) Validate() error {
	if err := s.Fallbacks.validate(); err != nil {
		return err
	}
	if s.RoundTimeout != "" {
		if _, e := OrchestratorDuration(s.RoundTimeout); e != nil {
			return fmt.Errorf("round_timeout: %w", e)
		}
	}
	if s.Kind != "orchestrator" || !ValidName(s.Name) || strings.TrimSpace(s.Goal) == "" {
		return fmt.Errorf("kind orchestrator, valid name and goal required")
	}
	if s.Mode != "once" && s.Mode != "loop" {
		return fmt.Errorf("mode must be once or loop")
	}
	if _, ok := harness.DispatchFor(s.Harness); !ok && s.Harness != "auto" {
		return fmt.Errorf("invalid harness")
	}
	if e := checkEffort(s.Harness, s.Effort); e != nil {
		return e
	}
	if s.Idle != "skip" && s.Idle != "run" {
		return fmt.Errorf("idle must be skip or run")
	}
	if e := s.Source.Validate(); e != nil {
		return e
	}
	if s.NamePattern != "" {
		if _, e := regexp.Compile(s.NamePattern); e != nil {
			return fmt.Errorf("name_pattern: %w", e)
		}
	}
	for _, r := range s.Source.Rules {
		if r.Name == "event" && s.NamePattern == "" {
			return fmt.Errorf("source rule name: event requires name_pattern")
		}
		if r.Mode == "live" && !slices.Contains(s.Authority, "dispatch") {
			return fmt.Errorf("live source rule %s requires dispatch authority", r.Status)
		}
	}
	if s.NotifyRoute != "" && s.NotifyRoute != "push" && s.NotifyRoute != "pull" {
		return fmt.Errorf("notify_route must be push or pull")
	}
	if s.Agent != "on" && s.Agent != "off" {
		return fmt.Errorf("agent must be on or off")
	}
	if s.Agent == "off" && s.Source.Plugin == "" {
		return fmt.Errorf("agent off requires a source")
	}
	if s.Mode == "loop" && s.Every == "" {
		return fmt.Errorf("loop requires every")
	}
	if s.Every != "" {
		if _, e := OrchestratorDuration(s.Every); e != nil {
			return e
		}
	}
	if s.MaxLifetime != "" {
		if _, e := OrchestratorDuration(s.MaxLifetime); e != nil {
			return e
		}
	}
	if s.Mode == "loop" && s.MaxLifetime == "" {
		return fmt.Errorf("loop requires max_lifetime")
	}
	if s.Until != "" && s.Until != "goal" && s.Until != "never" {
		if _, e := time.Parse("2006-01-02", s.Until); e != nil {
			return fmt.Errorf("until must be goal, never or a date")
		}
	}
	if s.Until == "never" && s.MaxLifetime == "" {
		return fmt.Errorf("until never requires max_lifetime")
	}
	r := s.Manages.Runs
	if (r.Selector == "") == (len(r.Names) == 0) {
		return fmt.Errorf("choose one runs selector or names")
	}
	if r.Selector != "" && r.Selector != "mine" {
		k, v, ok := strings.Cut(r.Selector, "=")
		switch {
		case ok && k == "swarm":
			// A swarm selector names the swarm's own orchestrator: admission
			// writes swarm: NAME only from that identity (RFC 0013).
			if v != s.Name {
				return fmt.Errorf("selector swarm=NAME must name this orchestrator")
			}
		case !ok || k != "issue" || v == "":
			return fmt.Errorf("selector must be mine, issue=GLOB or swarm=NAME")
		default:
			if _, e := filepath.Match(v, ""); e != nil {
				return e
			}
		}
	}
	if r.Selector == "mine" && s.Reply == "" {
		return fmt.Errorf("mine requires reply")
	}
	seen := map[string]bool{}
	for _, n := range r.Names {
		host, name := splitScopedRun(n)
		if !ValidName(name) || (strings.Contains(n, "/") && !ValidLabel(host)) || seen[n] {
			return fmt.Errorf("invalid or duplicate run name")
		}
		seen[n] = true
	}
	for _, host := range s.Manages.Hosts {
		if !ValidLabel(host) {
			return fmt.Errorf("invalid manages host %q", host)
		}
	}
	for _, v := range s.Authority {
		switch v {
		case "say", "notify", "rework", "retry", "validate", "dispatch", "stop", "merge":
		default:
			return fmt.Errorf("unsupported authority %q", v)
		}
	}
	if s.Budget.ConcurrentRuns < 0 || s.Budget.RunsPerDay < 0 || s.Budget.USDPerDay < 0 || s.Handoff.RotateAfter < 0 {
		return fmt.Errorf("budget and rotate_after must be nonnegative")
	}
	for _, r := range s.Manages.Repos {
		if strings.TrimSpace(r) == "" {
			return fmt.Errorf("empty repo scope")
		}
	}
	return nil
}

// swarmIdentity is the swarm a start by orchestrator name belongs to, or "".
// Only a swarm's own orchestrator can place a run in that swarm.
func swarmIdentity(name string) string {
	if name == "" {
		return ""
	}
	s, e := LoadOrchestrator(name)
	if e != nil || s.Manages.Runs.Selector != "swarm="+s.Name {
		return ""
	}
	return s.Name
}
func OrchestratorConfigDir() string      { return Expand("~/.config/hev/orchestrators") }
func OrchestratorDir(name string) string { return filepath.Join(Root(), "orch-"+name) }
func LoadOrchestrator(name string) (OrchestratorSpec, error) {
	if !ValidName(name) {
		return OrchestratorSpec{}, fmt.Errorf("invalid orchestrator name")
	}
	b, e := os.ReadFile(filepath.Join(OrchestratorConfigDir(), name+".md"))
	if e != nil {
		return OrchestratorSpec{}, e
	}
	return ParseOrchestrator(string(b))
}
func (s OrchestratorSpec) Includes(o Order) bool {
	if len(s.Manages.Repos) > 0 {
		found := false
		for _, r := range s.Manages.Repos {
			if r == o.Repo {
				found = true
			}
		}
		if !found {
			return false
		}
	}
	if s.Manages.Runs.Selector == "mine" {
		return hostlabel.SameAddress(o.Reply, s.Reply)
	}
	if v, ok := strings.CutPrefix(s.Manages.Runs.Selector, "swarm="); ok {
		return o.Swarm != "" && o.Swarm == v
	}
	if p, ok := strings.CutPrefix(s.Manages.Runs.Selector, "issue="); ok {
		match, _ := filepath.Match(p, o.Issue)
		return match
	}
	for _, n := range s.Manages.Runs.Names {
		host, name := splitScopedRun(n)
		if name == o.Name && (host == "" || hostlabel.Same(host, o.Host)) {
			return true
		}
	}
	return false
}

func (s OrchestratorSpec) includesOnHost(o Order, host string) bool {
	o.Host = host
	return s.Includes(o)
}

func splitScopedRun(ref string) (host, name string) {
	if host, name, ok := strings.Cut(ref, "/"); ok {
		return host, name
	}
	return "", ref
}

// ValidateOrchestratorNesting checks the whole proposed graph, including parents
// already applied. Two orchestrators in a chain is the maximum depth.
func ValidateOrchestratorNesting(specs map[string]OrchestratorSpec) error {
	var visit func(string, map[string]bool, int) error
	visit = func(n string, path map[string]bool, depth int) error {
		if path[n] {
			return fmt.Errorf("orchestrator cycle at %s", n)
		}
		if depth > 2 {
			return fmt.Errorf("orchestrator nesting depth exceeds 2")
		}
		path[n] = true
		defer delete(path, n)
		s := specs[n]
		for _, r := range s.Manages.Runs.Names {
			child := strings.TrimPrefix(r, "orch-")
			if _, ok := specs[child]; !ok {
				if strings.HasPrefix(r, "orch-") {
					return fmt.Errorf("nested orchestrator %s is not applied", child)
				}
				continue
			}
			if !s.AllowNested {
				return fmt.Errorf("%s requires allow_nested", n)
			}
			if e := visit(child, path, depth+1); e != nil {
				return e
			}
		}
		return nil
	}
	for n := range specs {
		if e := visit(n, map[string]bool{}, 1); e != nil {
			return e
		}
	}
	return nil
}
