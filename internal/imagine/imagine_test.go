package imagine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The test binary doubles as a fake generator when HEV_IMAGINE_TEST_MODE is set.
func TestMain(m *testing.M) {
	if mode := os.Getenv("HEV_IMAGINE_TEST_MODE"); mode != "" {
		os.Exit(fakeGenerator(mode, os.Args[1:]))
	}
	os.Exit(m.Run())
}

func fakeGenerator(mode string, args []string) int {
	switch mode {
	case "ok":
		n := 1
		for i, a := range args {
			if a == "--n" && i+1 < len(args) {
				fmt.Sscanf(args[i+1], "%d", &n)
			}
		}
		fmt.Println("generating… (noise that is not a path)")
		for i := 0; i < n; i++ {
			name := fmt.Sprintf("img-%d.png", i)
			_ = os.WriteFile(name, []byte("\x89PNG fake"), 0o600)
			fmt.Println(name) // relative: resolves against Dir
		}
		fmt.Println(filepath.Join(os.TempDir(), "does-not-exist.png"))
		_ = os.WriteFile("args.txt", []byte(strings.Join(args, "\n")), 0o600)
		return 0
	case "fail":
		fmt.Fprintf(os.Stderr, "boom: request rejected for key %s at %s/x\n", os.Getenv("GEMINI_API_KEY"), os.Getenv("HOME"))
		return 3
	case "nopath":
		fmt.Println("all done")
		return 0
	case "sleep":
		time.Sleep(30 * time.Second)
		return 0
	}
	return 9
}

func helper(t *testing.T, mode string) Generator {
	t.Helper()
	t.Setenv("HEV_IMAGINE_TEST_MODE", mode)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return Generator{Argv: []string{exe}, Source: "env"}
}

func TestResolveOrder(t *testing.T) {
	home := t.TempDir()
	noNode := func(string) (string, error) { return "", errors.New("no") }
	withNode := func(string) (string, error) { return "/usr/bin/node", nil }
	env := map[string]string{}
	l := Lookup{Getenv: func(k string) string { return env[k] }, Home: home, LookPath: noNode}

	// Refused: nothing configured gives the actionable message without local paths.
	_, err := Resolve(l)
	if !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), home) || !strings.Contains(err.Error(), "[imagine]") || !strings.Contains(err.Error(), "HEV_IMAGINE_CMD") {
		t.Fatalf("message must explain config and carry no local path: %v", err)
	}

	// nano-banana needs node.
	script := filepath.Join(home, ".claude", "skills", "nano-banana", "nano-banana.mjs")
	_ = os.MkdirAll(filepath.Dir(script), 0o700)
	_ = os.WriteFile(script, []byte("//"), 0o600)
	if _, err := Resolve(l); err == nil || strings.Contains(err.Error(), home) {
		t.Fatalf("missing node must be explained without paths: %v", err)
	}
	l.LookPath = withNode
	g, err := Resolve(l)
	if err != nil || g.Source != "nano-banana" || g.Argv[1] != script || g.Name() != "nano-banana (nano-banana)" {
		t.Fatalf("g=%+v err=%v", g, err)
	}
	// ~/.agents/skills wins over ~/.claude/skills.
	agents := filepath.Join(home, ".agents", "skills", "nano-banana", "nano-banana.mjs")
	_ = os.MkdirAll(filepath.Dir(agents), 0o700)
	_ = os.WriteFile(agents, []byte("//"), 0o600)
	if g, _ := Resolve(l); g.Argv[1] != agents {
		t.Fatalf("agents skill dir first, got %v", g.Argv)
	}

	// Config wins over discovery, as a string or an array.
	cfg := filepath.Join(home, ".hev", "config.toml")
	_ = os.MkdirAll(filepath.Dir(cfg), 0o700)
	_ = os.WriteFile(cfg, []byte("[imagine]\ncmd = \"my-gen --style 'soft light'\"\n"), 0o600)
	g, err = Resolve(l)
	if err != nil || g.Source != "config" || strings.Join(g.Argv, "|") != "my-gen|--style|soft light" {
		t.Fatalf("config string: %+v %v", g, err)
	}
	_ = os.WriteFile(cfg, []byte("[imagine]\ncmd = [\"gen\", \"a b\"]\n"), 0o600)
	if g, _ := Resolve(l); strings.Join(g.Argv, "|") != "gen|a b" {
		t.Fatalf("config array: %v", g.Argv)
	}
	_ = os.WriteFile(cfg, []byte("[imagine]\ncmd = 7\n"), 0o600)
	if _, err := Resolve(l); err == nil || strings.Contains(err.Error(), home) {
		t.Fatalf("bad config type refused without paths: %v", err)
	}

	// The env var wins over everything.
	env[EnvCmd] = "envgen --fast"
	if g, _ := Resolve(l); g.Source != "env" || strings.Join(g.Argv, "|") != "envgen|--fast" {
		t.Fatalf("env: %+v", g)
	}
	env[EnvCmd] = "broken 'quote"
	if _, err := Resolve(l); err == nil {
		t.Fatal("unbalanced quote refused")
	}
}

func TestValidateRules(t *testing.T) {
	refused := []Request{
		{Prompt: ""}, {Prompt: "   "}, {Prompt: "--model x"}, {Prompt: strings.Repeat("a", MaxPromptRunes+1)},
		{Prompt: "a", N: 5}, {Prompt: "a", N: -1}, {Prompt: "a", Aspect: "wide"}, {Prompt: "a", Aspect: "16:9;rm"},
		{Prompt: "a", Model: "--evil"}, {Prompt: "a", Model: "a b"}, {Prompt: "a", Inputs: []string{"--out"}},
		{Prompt: "a", Out: "-x"}, {Prompt: "a\x00b"},
	}
	for _, r := range refused {
		if err := r.Validate(); err == nil {
			t.Fatalf("must refuse %+v", r)
		}
	}
	kept := []Request{
		{Prompt: "a cozy alpine cabin"}, {Prompt: "x", N: 4, Aspect: "16:9", Model: "flux"}, {Prompt: "x", Aspect: "1.91:1", Model: "gemini-3-pro-image"},
		{Prompt: "dog's house", Inputs: []string{"a.png", "b c.png"}, Out: "out.png"},
	}
	for _, r := range kept {
		if err := r.Validate(); err != nil {
			t.Fatalf("must keep %+v: %v", r, err)
		}
	}
	r := Request{Prompt: "p", N: 2, Aspect: "1:1", Model: "pro", Inputs: []string{"i.png"}, Out: "o.png"}
	if got := strings.Join(r.Args(), " "); got != "p --n 2 --aspect 1:1 --model pro --in i.png --out o.png" {
		t.Fatalf("args %q", got)
	}
}

func TestParseSlash(t *testing.T) {
	req, opt, err := ParseSlash(`a dog's "cabin" --n 2 --aspect=16:9 --model flux --edit at dusk`)
	if err != nil || req.Prompt != `a dog's "cabin" at dusk` || req.N != 2 || req.Aspect != "16:9" || req.Model != "flux" || !opt.Edit {
		t.Fatalf("%+v %+v %v", req, opt, err)
	}
	if req, _, _ := ParseSlash(`"quoted whole"`); req.Prompt != "quoted whole" {
		t.Fatalf("outer quotes strip: %q", req.Prompt)
	}
	for _, bad := range []string{"", "   ", "--n 2", "cat --n", "cat --n two", "cat --model"} {
		if _, _, err := ParseSlash(bad); err == nil {
			t.Fatalf("must refuse %q", bad)
		}
	}
}

func TestRunParsesPathsFromFakeGenerator(t *testing.T) {
	g := helper(t, "ok")
	dir := t.TempDir()
	res, err := g.Run(context.Background(), Request{Prompt: "a cabin", N: 3, Model: "flux", Dir: dir, Timeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Paths) != 3 {
		t.Fatalf("paths %v", res.Paths)
	}
	for i, p := range res.Paths {
		if !filepath.IsAbs(p) || filepath.Base(p) != fmt.Sprintf("img-%d.png", i) {
			t.Fatalf("path %q", p)
		}
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args.txt"))
	if string(args) != "a cabin\n--n\n3\n--model\nflux" {
		t.Fatalf("generator argv %q", args)
	}
}

func TestRunFailuresAreBoundedAndRedacted(t *testing.T) {
	secret := "AIzaSyD-THIS-IS-A-FAKE-KEY-0123456789abc"
	t.Setenv("GEMINI_API_KEY", secret)
	home, _ := os.UserHomeDir()

	_, err := helper(t, "fail").Run(context.Background(), Request{Prompt: "x", Dir: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "status 3") || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err %v", err)
	}
	if strings.Contains(err.Error(), secret) || (len(home) > 1 && strings.Contains(err.Error(), home)) {
		t.Fatalf("error leaks a secret or home path: %v", err)
	}

	if _, err := helper(t, "nopath").Run(context.Background(), Request{Prompt: "x", Dir: t.TempDir()}); err == nil || !strings.Contains(err.Error(), "no image path") {
		t.Fatalf("nopath err %v", err)
	}

	start := time.Now()
	_, err = helper(t, "sleep").Run(context.Background(), Request{Prompt: "x", Dir: t.TempDir(), Timeout: 300 * time.Millisecond})
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("timeout err %v", err)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("timeout must not hang")
	}

	if _, err := (Generator{Argv: []string{filepath.Join(t.TempDir(), "missing-gen")}}).Run(context.Background(), Request{Prompt: "x"}); err == nil || strings.Contains(err.Error(), t.TempDir()) {
		t.Fatalf("missing command err %v", err)
	}
	if _, err := (Generator{}).Run(context.Background(), Request{Prompt: "x"}); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("empty generator err %v", err)
	}
}

func TestRedact(t *testing.T) {
	t.Setenv("MY_SERVICE_TOKEN", "tok-value-123456")
	in := "key tok-value-123456 and sk-or-v1-abcdefghijklmnopqrstuv and AIzaSyA1234567890123456789012345 api_key=hunter22222 Bearer abcdefghijk"
	out := Redact(in)
	for _, leak := range []string{"tok-value-123456", "sk-or-v1-abcdef", "AIzaSyA123", "hunter22222", "abcdefghijk"} {
		if strings.Contains(out, leak) {
			t.Fatalf("leaked %q in %q", leak, out)
		}
	}
	if Redact("a plain message") != "a plain message" {
		t.Fatal("plain text is kept")
	}
}

func TestErrorLinePicksTheCause(t *testing.T) {
	nodeTrace := `  0%|          | 0/4 [00:00<?, ?it/s]
Traceback (most recent call last):
  File "/x/mflux", line 10, in <module>
    sys.exit(main())
             ^^^^^^
RuntimeError: [METAL] Command buffer execution failed: GPU Timeout
node:child_process:942
    throw err;
Error: Command failed: mflux-generate
    at checkExecSyncError (node:child_process:942:11)
  status: 1,
}

Node.js v26.8.1`
	if got := errorLine(nodeTrace); got != "Error: Command failed: mflux-generate" {
		t.Fatalf("got %q", got)
	}
	if got := errorLine("plain last words\n"); got != "plain last words" {
		t.Fatalf("fallback %q", got)
	}
	if got := errorLine("Node.js v26\n   at x\n"); got != "" {
		t.Fatalf("noise only %q", got)
	}
}
