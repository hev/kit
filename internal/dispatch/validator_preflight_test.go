package dispatch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/internal/workspace"
)

// preflightFixture makes a finished implementation run "impl-run" on the local
// host "mini" (codex/gpt-impl, repo app) with synthetic data only, and an
// orchestrator scoped as given.
func preflightFixture(t *testing.T, scope, repos string) {
	t.Helper()
	orchHome(t)
	spec := "---\nkind: orchestrator\nname: round\ngoal: test\nmode: once\nauthority: [validate]\nmanages:\n" + repos + "  runs: {names: [" + scope + "]}\n---\ntest\n"
	if _, err := ApplyOrchestrator(spec, false); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HEV_ORCHESTRATOR", "round")
	dir := filepath.Join(Root(), "impl-run")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := WriteJSON(filepath.Join(dir, "meta.json"), Meta{Order: Order{Name: "impl-run", Host: "mini", Repo: "app", Harness: "codex", Model: "gpt-impl"}}); err != nil {
		t.Fatal(err)
	}
	if err := WriteJSON(filepath.Join(dir, "result.json"), Result{End: time.Now(), Head: "abc123"}); err != nil {
		t.Fatal(err)
	}
}

func preflightCfg(model string) Config {
	return Config{
		Hosts:      map[string]Host{"mini": {Local: true}, "oven": {SSH: "private-user@10.9.8.7", ConfigPath: "/private/cfg.toml"}},
		Validation: ValidationConfig{Host: "oven", Harness: "codex", Model: model},
	}
}

// Rule: an unusable validator is refused before any reservation or launch, with
// a code and a next step; a usable one is accepted; nothing private leaks.
func TestValidatorPreflightRules(t *testing.T) {
	for _, tc := range []struct {
		name, scope, repos, model, target string
		allow                             bool
		code                              string // empty: accepted
	}{
		{"model collision refused", "mini/impl-run, oven/impl-run", "", "gpt-impl", "", false, PreflightModel},
		{"distinct validator inside scope kept", "mini/impl-run, oven/impl-run", "", "gpt-review", "", false, ""},
		{"host outside orchestrator scope refused", "mini/impl-run", "", "gpt-review", "", false, PreflightOrchScope},
		{"repo outside orchestrator admission refused", "mini/impl-run, oven/impl-run", "  repos: [other]\n", "gpt-review", "", false, PreflightOrchScope},
		{"repo admitted kept", "mini/impl-run, oven/impl-run", "  repos: [app]\n", "gpt-review", "", false, ""},
		{"explicit same-model override kept", "mini/impl-run, oven/impl-run", "", "gpt-impl", "", true, ""},
		{"unknown --validator-host refused", "mini/impl-run, oven/impl-run", "", "gpt-review", "nowhere", false, PreflightUnknownHost},
		{"same host refused", "mini/impl-run", "", "gpt-review", "mini", false, PreflightSameHost},
	} {
		t.Run(tc.name, func(t *testing.T) {
			preflightFixture(t, tc.scope, tc.repos)
			cfg := preflightCfg(tc.model)
			_, err := CheckValidation(context.Background(), cfg, "mini/impl-run", tc.target, tc.allow)
			if tc.code == "" {
				if err != nil {
					t.Fatalf("expected accepted, got %v", err)
				}
				return
			}
			var issue *PreflightIssue
			if !errors.As(err, &issue) || issue.Code != tc.code {
				t.Fatalf("want %s, got %v", tc.code, err)
			}
			if issue.Remedy == "" {
				t.Fatal("no next step")
			}
			for _, secret := range []string{"private-user", "10.9.8.7", "/private/cfg.toml"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("diagnostic leaks %q: %v", secret, err)
				}
			}
			if _, statErr := os.Stat(filepath.Join(Root(), "impl-run", "validation.json")); statErr == nil {
				t.Fatal("a refused validator left a validation record")
			}
		})
	}
}

// Rule: lacking validate authority is refused, not widened.
func TestValidatorPreflightAuthority(t *testing.T) {
	orchHome(t)
	if _, err := ApplyOrchestrator("---\nkind: orchestrator\nname: round\ngoal: test\nmode: once\nauthority: [say]\nmanages:\n  runs: {names: [mini/impl-run, oven/impl-run]}\n---\ntest\n", false); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HEV_ORCHESTRATOR", "round")
	issue := preflightRun(preflightCfg("gpt-review"), Order{Name: "impl-run", Repo: "app", Harness: "codex", Model: "gpt-impl"}, "oven", false)
	if issue == nil || issue.Code != PreflightOrchAuth {
		t.Fatalf("%v", issue)
	}
}

// Rule: outside an orchestrator the host checks are config-only and a workspace
// that excludes the validator host refuses it.
func TestValidatorPreflightHosts(t *testing.T) {
	cfg := preflightCfg("gpt-review")
	if issue := preflightHosts(cfg, "mini", "oven"); issue != nil {
		t.Fatal(issue)
	}
	if issue := preflightHosts(cfg, "mini", ""); issue == nil || issue.Code != PreflightNoHost {
		t.Fatalf("%v", issue)
	}
	// Workspace scope: a validator (or source) host outside the selected workspace is refused.
	scoped := preflightCfg("gpt-review")
	scoped.SelectedWorkspace = workspace.Selection{Name: "w"}
	scoped.SelectedWorkspace.Hosts = []string{"mini"}
	if issue := preflightHosts(scoped, "mini", "oven"); issue == nil || issue.Code != PreflightHostScope {
		t.Fatalf("validator outside workspace: %v", issue)
	}
	scoped.SelectedWorkspace.Hosts = []string{"oven"}
	if issue := preflightHosts(scoped, "mini", "oven"); issue == nil || issue.Code != PreflightHostScope {
		t.Fatalf("source outside workspace: %v", issue)
	}
	scoped.SelectedWorkspace.Hosts = []string{"mini", "oven"}
	if issue := preflightHosts(scoped, "mini", "oven"); issue != nil {
		t.Fatalf("both inside workspace refused: %v", issue)
	}
	cfg.Hosts["oven"] = Host{OS: "windows", SSH: "x"}
	if issue := preflightHosts(cfg, "mini", "oven"); issue == nil || issue.Code != PreflightWindowsHost {
		t.Fatalf("%v", issue)
	}
}
