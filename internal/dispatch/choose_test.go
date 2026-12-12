package dispatch

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/hev/kit/internal/choose"
)

func TestDispatchAutoRoutesBeforeLaunchAndRecordsProvenance(t *testing.T) {
	h := newContextHarness(t)
	var calls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var request choose.RouteRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		if !strings.Contains(request.Prompt, "Landing page\n## Goal\nUpdate hero copy") ||
			!strings.Contains(request.Prompt, "## Scope\nHero only.") ||
			strings.Contains(request.Prompt, "private") || strings.Contains(request.Prompt, "acceptance-only") ||
			request.Context != "Prefer Claude for copy." {
			t.Errorf("unexpected routing input: %+v", request)
		}
		if slices.Contains(request.Candidates, "claude/opus") {
			fmt.Fprint(w, `{"choice":"claude/opus","model":"hev-choose"}`)
		} else {
			fmt.Fprint(w, `{"choice":"claude/opus"}`) // Disallowed for model-only Codex routing.
		}
	}))
	defer s.Close()
	config := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("HEV_CONFIG", config)
	if err := os.WriteFile(config, fmt.Appendf(nil, "[choose]\nenabled=true\nendpoint=%q\ncandidates=['codex/gpt-5','claude/opus']\nrules='Prefer Claude for copy.'\nfallback='claude/opus'\n", s.URL+"/v1/choose"), 0600); err != nil {
		t.Fatal(err)
	}
	order := func(name, harness, model string) string {
		return fmt.Sprintf("---\nname: %s\nrepo: proj\nharness: %s\nmodel: %s\n---\n# Landing page\n## Goal\nUpdate hero copy\n## Scope\nHero only. /home/private/config.toml\n## Acceptance\n- acceptance-only\n", name, harness, model)
	}
	for _, tc := range []struct {
		name, harness, model, wantHarness, wantModel, choice string
		fallback                                             bool
	}{
		{"auto-harness", "auto", "auto", "claude", "opus", "claude/opus", false},
		{"auto-model", "codex", "auto", "codex", "", "codex", true},
		{"explicit", "claude", "opus", "claude", "opus", "", false},
	} {
		text := order(tc.name, tc.harness, tc.model)
		o, err := Parse(text)
		if err != nil {
			t.Fatal(err)
		}
		r, err := Handle(Request{Action: "start", Name: o.Name, Order: text, Meta: Meta{Order: o}, Workspace: h.workspace})
		if err != nil {
			t.Fatal(err)
		}
		m := runMeta(t, tc.name)
		want := "started " + tc.name + " (" + tc.wantHarness
		if tc.wantModel != "" {
			want += "/" + tc.wantModel
		}
		if tc.choice != "" {
			want += ", auto"
			if tc.fallback {
				want += " fallback"
			}
		}
		want += ")"
		if r.Message != want || r.Harness != m.Harness || r.Model != m.Model {
			t.Fatalf("launch receipt: %+v; want %q", r, want)
		}
		if m.Harness != tc.wantHarness || m.Model != tc.wantModel {
			t.Fatalf("unexpected concrete target: %s/%s", m.Harness, m.Model)
		}
		if tc.choice == "" {
			if m.ChoiceProvenance != nil {
				t.Fatal("explicit order recorded an automatic decision")
			}
			continue
		}
		if m.ChoiceProvenance == nil || m.ChosenBy != "hev-choose" || m.ChooseChoice != tc.choice ||
			m.ChooseFallback != tc.fallback || m.ChooseLatencyMS < 0 ||
			(!tc.fallback && m.ChooseModel != "hev-choose") {
			t.Fatalf("unexpected provenance: %+v", m.ChoiceProvenance)
		}
		raw, err := os.ReadFile(filepath.Join(Root(), tc.name, "meta.json"))
		if err != nil || !strings.Contains(string(raw), `"choose_latency_ms":`) {
			t.Fatal("missing latency field")
		}
	}
	if calls.Load() != 2 || !slices.Equal(h.launched, []string{"auto-harness", "auto-model", "explicit"}) {
		t.Fatalf("unexpected gateway calls or launch records: %d %v", calls.Load(), h.launched)
	}
}

func TestRoutingPromptKeepsOnlyBoundedTaskSections(t *testing.T) {
	prompt := routingPrompt("---\nrepo: secret-frontmatter\n---\n# Title\n## Goal\nTask\n## Scope\n```sh\nsecret-code\n```\nToken: Bearer secret-bearer\nPassword: secret-labeled\n" + strings.Repeat("é", 3000) + "\n## Acceptance\nsecret-check\n")
	if !strings.HasPrefix(prompt, "# Title\n## Goal\nTask\n## Scope") || len(prompt) > 4000 || !utf8.ValidString(prompt) || strings.Contains(prompt, "secret-") {
		t.Fatal("routing prompt contains excluded content or exceeds limit")
	}
}

func TestOrchestratorAutoKeepsPinnedHarnessAndRecordsRoundChoice(t *testing.T) {
	orchHome(t)
	s := applyOrch(t)
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request choose.RouteRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil ||
			!slices.Equal(request.Candidates, []string{"claude/opus/high"}) || !strings.Contains(request.Prompt, s.Goal) {
			t.Errorf("unexpected orchestrator route request: %+v", request)
		}
		fmt.Fprint(w, `{"choice":"claude/opus/high","model":"hev-choose"}`)
	}))
	defer endpoint.Close()
	path := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("HEV_CONFIG", path)
	if err := os.WriteFile(path, fmt.Appendf(nil, "[choose]\nenabled=true\nendpoint=%q\ncandidates=['codex/gpt-5','claude/opus/high']\n", endpoint.URL+"/v1/choose"), 0600); err != nil {
		t.Fatal(err)
	}
	s.Harness, s.Model = "claude", "auto"
	round := t.TempDir()
	st := &OrchestratorState{}
	d := OrchestratorDriver{Session: func(_ context.Context, spec OrchestratorSpec, dir string, p OrchestratorPacket) error {
		if spec.Harness != "claude" || spec.Model != "opus" || p.Spec.Model != "opus" || spec.Effort != "high" || p.Spec.Effort != "high" {
			t.Fatalf("orchestrator launched with unresolved target: %s/%s", spec.Harness, spec.Model)
		}
		return os.WriteFile(filepath.Join(dir, "checkpoint.md"), []byte("Review complete."), 0600)
	}}
	if err := runOrchestratorCandidates(t.Context(), s, round, OrchestratorPacket{}, st, d); err != nil {
		t.Fatal(err)
	}
	var result ChoiceProvenance
	if err := readJSON(filepath.Join(round, "routing.json"), &result); err != nil ||
		result.ChosenBy != "hev-choose" || result.ChooseChoice != "claude/opus/high" || result.ChooseFallback {
		t.Fatalf("unexpected round routing metadata: %+v, %v", result, err)
	}
}

func TestAutoEffortFiltersPinsAndInheritsOnlyWhenUnset(t *testing.T) {
	for _, tc := range []struct {
		pin, want  string
		candidates []string
	}{
		{"", "persistent", []string{"codex/astra/persistent", "claude", "codex/astra/high", "codex"}},
		{"persistent", "persistent", []string{"codex/astra/persistent", "codex"}},
		{"high", "high", []string{"claude", "codex/astra/high", "codex"}},
	} {
		t.Run("pin-"+tc.pin, func(t *testing.T) {
			endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req choose.RouteRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !slices.Equal(req.Candidates, tc.candidates) {
					t.Errorf("sent %v, want %v: %v", req.Candidates, tc.candidates, err)
				}
				fmt.Fprintf(w, `{"choice":%q}`, tc.candidates[0])
			}))
			defer endpoint.Close()
			path := filepath.Join(t.TempDir(), "config.toml")
			t.Setenv("HEV_CONFIG", path)
			if err := os.WriteFile(path, fmt.Appendf(nil, "[choose]\nenabled=true\nendpoint=%q\ncandidates=['codex/astra/persistent','claude','codex/astra/high','codex','codex/other']\n", endpoint.URL+"/v1/choose"), 0600); err != nil {
				t.Fatal(err)
			}
			m := Meta{Order: Order{Harness: "auto", Model: "astra", Effort: tc.pin}}
			resolveOrderChoice(&m, "# Task")
			if m.ChoiceProvenance == nil || m.ChooseFallback || m.ChooseChoice != tc.candidates[0] || m.Effort != tc.want || m.Model != "astra" {
				t.Fatalf("unexpected resolution: %s/%s/%s %+v", m.Harness, m.Model, m.Effort, m.ChoiceProvenance)
			}
		})
	}
}

func TestPersistentAutoFallbackNeverUsesIncompatibleOrchestratorDefault(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("HEV_CONFIG", path)
	for _, cfg := range []string{"", "[choose]\nenabled=true\nendpoint='https://example.org/v1/choose'\ncandidates=['agy']\nfallback='claude'\n"} {
		if err := os.WriteFile(path, []byte(cfg), 0600); err != nil {
			t.Fatal(err)
		}
		got, p := resolveChoice(t.Context(), FallbackTarget{"auto", "auto", "persistent"}, DefaultOrchestratorHarness, "task")
		if got != (FallbackTarget{"codex", "", "persistent"}) || !p.ChooseFallback {
			t.Fatalf("incompatible fallback: %+v %+v", got, p)
		}
	}
	if got := launchConfirmation("run", Meta{Order: Order{Harness: "codex", Model: "private/high"}}); strings.Contains(got, "private") {
		t.Fatal("explicit slash model leaked")
	}
}
