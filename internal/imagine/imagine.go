// Package imagine runs a configured image generator for `hev imagine` and
// the kit /imagine command. A generator is any command that takes
//
//	"<prompt>" [--n N] [--aspect R] [--model M] [--in PATH]... [--out PATH]
//
// and prints the path of each image it wrote, one per line, on stdout.
// It resolves from HEV_IMAGINE_CMD, then [imagine] cmd in kit's
// config.toml, then the nano-banana skill script run with node.
package imagine

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
)

// EnvCmd names the generator command override.
const EnvCmd = "HEV_IMAGINE_CMD"

const (
	// DefaultTimeout bounds one generator run.
	DefaultTimeout = 120 * time.Second
	// MaxN is the most images one request asks for.
	MaxN = 4
	// MaxPromptRunes bounds a prompt.
	MaxPromptRunes = 4000
	// MaxInputs bounds --in references.
	MaxInputs = 8
	maxStdout = 64 << 10
	maxStderr = 16 << 10
)

// ErrNotConfigured means no generator could be found.
var ErrNotConfigured = errors.New("no image generator configured. Set HEV_IMAGINE_CMD, or cmd under [imagine] in ~/.hev/config.toml, " +
	`to a command that takes "PROMPT" [--n N] [--aspect R] [--model M] [--in PATH]... [--out PATH] and prints each image path it writes; ` +
	"or install the nano-banana skill (nano-banana.mjs in ~/.agents/skills, ~/.claude/skills or ~/skills) with node on PATH")

// Generator is a resolved generator command.
type Generator struct {
	// Argv is the command and its fixed leading arguments.
	Argv []string
	// Source says where Argv came from: env, config or nano-banana.
	Source string
}

// Name is a display name with no local path.
func (g Generator) Name() string {
	if len(g.Argv) == 0 {
		return g.Source
	}
	base := filepath.Base(g.Argv[len(g.Argv)-1])
	if g.Source == "nano-banana" {
		base = "nano-banana"
	}
	return base + " (" + g.Source + ")"
}

// Lookup is what Resolve reads from the host; zero fields use the real host.
type Lookup struct {
	Getenv     func(string) string
	Home       string
	ConfigPath string
	LookPath   func(string) (string, error)
}

func (l Lookup) getenv(k string) string {
	if l.Getenv == nil {
		return os.Getenv(k)
	}
	return l.Getenv(k)
}

// Resolve finds the generator: HEV_IMAGINE_CMD, [imagine] cmd, then the
// nano-banana skill script.
func Resolve(l Lookup) (Generator, error) {
	if l.LookPath == nil {
		l.LookPath = exec.LookPath
	}
	if v := strings.TrimSpace(l.getenv(EnvCmd)); v != "" {
		argv, err := SplitCommand(v)
		if err != nil || len(argv) == 0 {
			return Generator{}, fmt.Errorf("%s: %v", EnvCmd, errOr(err, "empty command"))
		}
		return Generator{Argv: argv, Source: "env"}, nil
	}
	cfgPath := l.ConfigPath
	if cfgPath == "" {
		if p := l.getenv("HEV_CONFIG"); p != "" {
			cfgPath = p
		} else if home := l.home(); home != "" {
			cfgPath = filepath.Join(home, ".hev", "config.toml")
		}
	}
	if cfgPath != "" {
		argv, err := configCmd(cfgPath)
		if err != nil {
			return Generator{}, err
		}
		if len(argv) > 0 {
			return Generator{Argv: argv, Source: "config"}, nil
		}
	}
	if home := l.home(); home != "" {
		for _, dir := range []string{".agents/skills", ".claude/skills", "skills"} {
			script := filepath.Join(home, filepath.FromSlash(dir), "nano-banana", "nano-banana.mjs")
			if info, err := os.Stat(script); err == nil && info.Mode().IsRegular() {
				node, err := l.LookPath("node")
				if err != nil {
					return Generator{}, errors.New("found the nano-banana skill but node is not on PATH; install Node.js or set HEV_IMAGINE_CMD")
				}
				return Generator{Argv: []string{node, script}, Source: "nano-banana"}, nil
			}
		}
	}
	return Generator{}, ErrNotConfigured
}

func (l Lookup) home() string {
	if l.Home != "" {
		return l.Home
	}
	h, _ := os.UserHomeDir()
	return h
}

func errOr(err error, s string) any {
	if err != nil {
		return err
	}
	return s
}

// configCmd reads [imagine] cmd as a string or an array of strings.
func configCmd(path string) ([]string, error) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, nil
	}
	var f struct {
		Imagine struct {
			Cmd any `toml:"cmd"`
		} `toml:"imagine"`
	}
	if _, err := toml.DecodeFile(path, &f); err != nil {
		return nil, errors.New("config.toml: could not parse the file for [imagine]")
	}
	switch v := f.Imagine.Cmd.(type) {
	case nil:
		return nil, nil
	case string:
		argv, err := SplitCommand(v)
		if err != nil {
			return nil, fmt.Errorf("config.toml [imagine] cmd: %v", err)
		}
		return argv, nil
	case []any:
		var argv []string
		for _, a := range v {
			s, ok := a.(string)
			if !ok {
				return nil, errors.New("config.toml [imagine] cmd: array items must be strings")
			}
			argv = append(argv, s)
		}
		return argv, nil
	default:
		return nil, errors.New("config.toml [imagine] cmd must be a string or an array of strings")
	}
}

// SplitCommand splits a command line on spaces, honoring single and double
// quotes and backslash escapes. Nothing is expanded and no shell runs.
func SplitCommand(s string) ([]string, error) {
	var args []string
	var word strings.Builder
	var quote rune
	started, escape := false, false
	for _, r := range s {
		switch {
		case escape:
			word.WriteRune(r)
			started, escape = true, false
		case r == '\\' && quote != '\'':
			escape = true
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				word.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote, started = r, true
		case unicode.IsSpace(r):
			if started {
				args = append(args, word.String())
				word.Reset()
				started = false
			}
		default:
			word.WriteRune(r)
			started = true
		}
	}
	if quote != 0 || escape {
		return nil, errors.New("unfinished quote or escape")
	}
	if started {
		args = append(args, word.String())
	}
	return args, nil
}

// Request is one generation.
type Request struct {
	Prompt string
	N      int
	Aspect string
	Model  string
	Inputs []string
	Out    string
	// Dir is where the generator runs and relative paths resolve.
	Dir string
	// Timeout bounds the run; DefaultTimeout when zero.
	Timeout time.Duration
}

var (
	aspectRE = regexp.MustCompile(`^[0-9]{1,2}(\.[0-9]{1,2})?:[0-9]{1,2}$`)
	modelRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,63}$`)
)

// Validate refuses requests a generator should never see.
func (r *Request) Validate() error {
	r.Prompt = strings.TrimSpace(r.Prompt)
	switch {
	case r.Prompt == "":
		return errors.New("empty prompt")
	case strings.HasPrefix(r.Prompt, "-"):
		return errors.New("a prompt can't start with '-'; flags go after the prompt or quote it differently")
	case utf8.RuneCountInString(r.Prompt) > MaxPromptRunes:
		return fmt.Errorf("prompt over %d characters", MaxPromptRunes)
	case strings.ContainsRune(r.Prompt, 0):
		return errors.New("prompt contains a NUL byte")
	}
	if r.N == 0 {
		r.N = 1
	}
	if r.N < 1 || r.N > MaxN {
		return fmt.Errorf("--n must be 1 to %d", MaxN)
	}
	if r.Aspect != "" && !aspectRE.MatchString(r.Aspect) {
		return errors.New("--aspect must look like 16:9")
	}
	if r.Model != "" && !modelRE.MatchString(r.Model) {
		return errors.New("--model must be a short name like flux, flash or pro")
	}
	if len(r.Inputs) > MaxInputs {
		return fmt.Errorf("at most %d --in images", MaxInputs)
	}
	for _, in := range r.Inputs {
		if strings.HasPrefix(in, "-") || strings.TrimSpace(in) == "" {
			return errors.New("--in needs an image path")
		}
	}
	if strings.HasPrefix(r.Out, "-") {
		return errors.New("--out needs a path")
	}
	return nil
}

// Args returns the generator arguments for r.
func (r Request) Args() []string {
	args := []string{r.Prompt}
	if r.N > 1 {
		args = append(args, "--n", fmt.Sprint(r.N))
	}
	if r.Aspect != "" {
		args = append(args, "--aspect", r.Aspect)
	}
	if r.Model != "" {
		args = append(args, "--model", r.Model)
	}
	for _, in := range r.Inputs {
		args = append(args, "--in", in)
	}
	if r.Out != "" {
		args = append(args, "--out", r.Out)
	}
	return args
}

// Result is what a run produced.
type Result struct {
	// Paths are absolute paths of the images written.
	Paths []string
}

// imageExts are the files a generator may report.
var imageExts = map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true}

// Run validates req and runs the generator with a bounded timeout. Errors
// carry no secret values, environment or home paths.
func (g Generator) Run(ctx context.Context, req Request) (Result, error) {
	if err := req.Validate(); err != nil {
		return Result{}, err
	}
	if len(g.Argv) == 0 {
		return Result{}, ErrNotConfigured
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, g.Argv[0], append(append([]string(nil), g.Argv[1:]...), req.Args()...)...)
	cmd.Dir = req.Dir
	cmd.Stdin = nil
	setProcessGroup(cmd)
	cmd.WaitDelay = 2 * time.Second
	stdout := &capped{max: maxStdout}
	stderr := &tail{max: maxStderr}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		return Result{}, fmt.Errorf("image generator timed out after %s", timeout.Round(time.Second))
	}
	if ctx.Err() != nil {
		return Result{}, errors.New("image generation cancelled")
	}
	if err != nil {
		msg := "image generator failed"
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			msg = fmt.Sprintf("image generator exited with status %d", ee.ExitCode())
		} else if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			msg = "image generator command not found"
		}
		if last := errorLine(stderr.String()); last != "" {
			msg += ": " + last
		}
		return Result{}, errors.New(Redact(msg))
	}
	paths := parsePaths(stdout.String(), req.Dir)
	if len(paths) == 0 {
		return Result{}, errors.New("image generator printed no image path on stdout")
	}
	return Result{Paths: paths}, nil
}

// parsePaths keeps stdout lines naming existing image files, resolved
// against dir, deduplicated, at most 2*MaxN.
func parsePaths(out, dir string) []string {
	var paths []string
	seen := map[string]bool{}
	sc := bufio.NewScanner(strings.NewReader(out))
	sc.Buffer(make([]byte, 0, 4096), maxStdout)
	for sc.Scan() && len(paths) < 2*MaxN {
		p := strings.TrimSpace(sc.Text())
		if p == "" || !imageExts[strings.ToLower(filepath.Ext(p))] {
			continue
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(dir, p)
		}
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		if seen[p] {
			continue
		}
		if info, err := os.Stat(p); err != nil || !info.Mode().IsRegular() {
			continue
		}
		seen[p] = true
		paths = append(paths, p)
	}
	return paths
}

var (
	errorLineRE = regexp.MustCompile(`(?i)(error|fail|denied|refused|quota|invalid|not found|unauthori[sz]ed|forbidden|timeout)`)
	noiseLineRE = regexp.MustCompile(`^(at |File "|Node\.js v[0-9]|\^+$|[}\]],?$|Traceback )`)
)

// errorLine picks the stderr line that best explains a failure: the last
// line naming an error that is not a stack frame, else the last line that
// is not runtime noise.
func errorLine(s string) string {
	lines := strings.Split(strings.TrimSpace(strings.ReplaceAll(s, "\r", "")), "\n")
	pick := ""
	for i := len(lines) - 1; i >= 0 && pick == ""; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" && !noiseLineRE.MatchString(l) && errorLineRE.MatchString(l) {
			pick = l
		}
	}
	for i := len(lines) - 1; i >= 0 && pick == ""; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" && !noiseLineRE.MatchString(l) {
			pick = l
		}
	}
	if utf8.RuneCountInString(pick) > 200 {
		pick = string([]rune(pick)[:200]) + "…"
	}
	return pick
}

var secretName = regexp.MustCompile(`(?i)(key|token|secret|passw|credential|auth|cookie|session)`)

var secretShapes = []*regexp.Regexp{
	regexp.MustCompile(`AIza[0-9A-Za-z_-]{20,}`),                                         // Google API keys
	regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}`),                                        // OpenAI/OpenRouter/Anthropic
	regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/=-]{8,}`),                          // bearer tokens
	regexp.MustCompile(`\bey[J][A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`), // JWTs
	regexp.MustCompile(`(?i)\b((?:api[_-]?key|token|secret)"?\s*[=:]\s*"?)[^\s"',&]{6,}`),
}

// Redact removes the values of secret-looking environment variables,
// secret-shaped tokens and the home directory from s.
func Redact(s string) string {
	for _, kv := range os.Environ() {
		name, v, _ := strings.Cut(kv, "=")
		if !secretName.MatchString(name) {
			continue
		}
		if len(v) >= 6 {
			s = strings.ReplaceAll(s, v, "[REDACTED]")
		}
	}
	for i, re := range secretShapes {
		if i == len(secretShapes)-1 {
			s = re.ReplaceAllString(s, "${1}[REDACTED]")
		} else {
			s = re.ReplaceAllString(s, "[REDACTED]")
		}
	}
	if home, err := os.UserHomeDir(); err == nil && len(home) > 1 {
		s = strings.ReplaceAll(s, home, "~")
	}
	return s
}

// capped keeps the first max bytes written.
type capped struct {
	bytes.Buffer
	max int
}

func (c *capped) Write(p []byte) (int, error) {
	if room := c.max - c.Len(); room > 0 {
		c.Buffer.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

// tail keeps the last max bytes written.
type tail struct {
	buf []byte
	max int
}

func (t *tail) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-t.max:]...)
	}
	return len(p), nil
}

func (t *tail) String() string { return string(t.buf) }

var _ io.Writer = (*capped)(nil)

// SlashOptions are the kit-only /imagine flags.
type SlashOptions struct {
	// Edit feeds the attached images (or the last result) as --in.
	Edit bool
}

// SlashUsage is the /imagine help line.
const SlashUsage = "usage: /imagine PROMPT [--n 1-4] [--aspect 16:9] [--model flux|flash|pro] [--edit] [--out PATH]"

// ParseSlash parses /imagine arguments. Flags may come anywhere; every
// other word is the prompt, so apostrophes and quotes in a prompt need no
// escaping.
func ParseSlash(arg string) (Request, SlashOptions, error) {
	var req Request
	var opt SlashOptions
	var words []string
	fields := strings.Fields(arg)
	for i := 0; i < len(fields); i++ {
		f := fields[i]
		name, val, hasVal := strings.Cut(f, "=")
		next := func() (string, error) {
			if hasVal {
				return val, nil
			}
			if i+1 >= len(fields) {
				return "", fmt.Errorf("%s needs a value", name)
			}
			i++
			return fields[i], nil
		}
		var err error
		switch name {
		case "--n", "-n":
			var v string
			if v, err = next(); err == nil {
				if _, scanErr := fmt.Sscanf(v, "%d", &req.N); scanErr != nil || fmt.Sprint(req.N) != v {
					err = fmt.Errorf("--n must be 1 to %d", MaxN)
				}
			}
		case "--aspect":
			req.Aspect, err = next()
		case "--model":
			req.Model, err = next()
		case "--out":
			req.Out, err = next()
		case "--in":
			var v string
			if v, err = next(); err == nil {
				req.Inputs = append(req.Inputs, v)
			}
		case "--edit":
			opt.Edit = true
		default:
			words = append(words, f)
		}
		if err != nil {
			return req, opt, err
		}
	}
	req.Prompt = strings.Join(words, " ")
	if n := len(req.Prompt); n >= 2 && (req.Prompt[0] == '"' || req.Prompt[0] == '\'') && req.Prompt[n-1] == req.Prompt[0] {
		req.Prompt = req.Prompt[1 : n-1]
	}
	if strings.TrimSpace(req.Prompt) == "" {
		return req, opt, errors.New("empty prompt")
	}
	return req, opt, nil
}
