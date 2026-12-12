package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hev/kit/internal/choose"
)

func TestChooseCLIUsesRouteAndToolGuardContracts(t *testing.T) {
	const token = "private-bearer"
	t.Setenv("CHOOSE_TEST_TOKEN", token)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Mode       string
			Prompt     string
			Candidates []string
			Context    string
			Tool       string
			Args       string
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		switch request.Mode {
		case "route":
			switch request.Prompt {
			case "update landing page hero copy":
				if !slices.Equal(request.Candidates, []string{"codex", "claude/opus"}) || request.Context != "Prefer Claude for copy." {
					t.Error("route did not use configured candidates and rules")
				}
				fmt.Fprint(w, `{"choice":"claude/opus","model":"hev-choose","confidence":0.82}`)
			case "stdin task":
				if !slices.Equal(request.Candidates, []string{"codex"}) || request.Context != "New rules\n\nExtra context" {
					t.Error("route did not apply CLI overrides")
				}
				fmt.Fprint(w, `{"choice":"codex"}`)
			default:
				t.Error("unexpected routing prompt")
			}
		case "tool_guard":
			if request.Tool != "workspace-search" {
				t.Error("tool omitted from guard request")
			}
			json.NewEncoder(w).Encode(choose.ToolGuardResult{Decision: request.Args, Reason: "Reviewed " + token + " at /home/private/token.txt."})
		default:
			t.Error("invalid request mode")
		}
	}))
	defer s.Close()
	path := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("HEV_CONFIG", path)
	if err := os.WriteFile(path, fmt.Appendf(nil, "[choose]\nenabled=true\nendpoint=%q\ncandidates=['codex','claude/opus']\nrules='Prefer Claude for copy.'\ntoken_env='CHOOSE_TEST_TOKEN'\n", s.URL+"/v1/choose"), 0600); err != nil {
		t.Fatal(err)
	}
	execute := func(input string, args ...string) (string, error) {
		cmd := newChooseCmd()
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		var out bytes.Buffer
		cmd.SetIn(strings.NewReader(input))
		cmd.SetOut(&out)
		cmd.SetArgs(args)
		err := cmd.ExecuteContext(t.Context())
		return out.String(), err
	}
	out, err := execute("", "update landing page hero copy", "--json")
	var result choose.RouteResult
	if err != nil || json.Unmarshal([]byte(out), &result) != nil || result.Choice != "claude/opus" ||
		result.Model != "hev-choose" || result.Confidence != 0.82 || result.Fallback {
		t.Fatalf("invalid route result: %s, %v", out, err)
	}
	out, err = execute("stdin task\n", "--candidates", "codex", "--rules", "New rules", "--context", "Extra context")
	if err != nil || out != "codex\n" {
		t.Fatalf("invalid stdin result: %q, %v", out, err)
	}
	if _, err := execute(strings.Repeat("x", (64<<10)+1)); err == nil {
		t.Fatal("accepted oversized stdin")
	}
	for _, decision := range []string{"allow", "confirm", "block", "bypass"} {
		out, err := execute("", "--mode", "tool_guard", "--tool", "workspace-search", "--args", decision, "--json")
		if decision == "bypass" {
			if err == nil || out != "" {
				t.Fatal("accepted unsupported guard decision")
			}
			continue
		}
		var result choose.ToolGuardResult
		if err != nil || json.Unmarshal([]byte(out), &result) != nil || result.Decision != decision ||
			!strings.Contains(result.Reason, "Reviewed") || strings.Contains(out, token) || strings.Contains(out, "/home/private") {
			t.Fatalf("invalid guard result: %s, %v", out, err)
		}
	}
}
