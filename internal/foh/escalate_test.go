package foh

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

func TestEscalatePinsAndReplacesOnlyRejectedExchange(t *testing.T) {
	requests := make(chan ChatRequest, 4)
	labels := make(chan turnLabel, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/inference/models":
			fmt.Fprint(w, `{"data":[{"id":"claude-opus-5.5"}]}`)
		case "/v1/labels":
			var label turnLabel
			if err := json.NewDecoder(r.Body).Decode(&label); err != nil {
				t.Error("invalid label request")
			}
			labels <- label
			w.WriteHeader(http.StatusNoContent)
		case "/v1/inference/chat/completions":
			var req ChatRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error("invalid inference request")
			}
			if req.Model == defaultEscalationModel && len(labels) != 1 {
				t.Error("retry started before the combined label arrived")
			}
			text := []string{"earlier answer", "rejected answer", "chosen answer", "follow-up answer"}[len(requests)]
			requests <- req
			sse(w, fmt.Sprintf(`{"choices":[{"delta":{"content":%q}}]}`, text), "[DONE]")
		default:
			t.Error("unexpected gateway route")
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	m, a := newTestTUI(t, NewClient(srv.URL, testKey))
	log, err := OpenSession(t.TempDir())
	if err != nil {
		t.Fatal("could not open fixture trace")
	}
	defer log.Close()
	a.Session = log
	drain(t, m, submit(m, "earlier prompt"))
	drain(t, m, submit(m, "prompt to retry"))
	submit(m, "/model claude-sonnet-5.5")
	drain(t, m, submit(m, "/escalate missed  context"))
	if len(labels) != 1 || len(requests) != 3 {
		t.Fatal("expected one atomic label and one retry")
	}
	label := <-labels
	want := EscalationMetadata{FromTurn: 2, FromModel: DefaultModel, ToModel: defaultEscalationModel, Reason: "missed  context"}
	if label.EscalationMetadata == nil || *label.EscalationMetadata != want || label.SessionID != log.ID || label.Turn != 2 ||
		label.Verdict != "bad" || !label.PinnedEval || label.IdealNote != want.Reason || label.EvalRule != want.Reason {
		t.Fatal("label must include the bad verdict, pin, and rejected turn metadata")
	}
	<-requests
	<-requests
	retry := <-requests
	if retry.Model != defaultEscalationModel || len(retry.Messages) != 4 ||
		retry.Messages[1].Content != "earlier prompt" || retry.Messages[2].Content != "earlier answer" ||
		retry.Messages[3].Role != "user" || !strings.HasSuffix(retry.Messages[3].Content, "prompt to retry") {
		t.Fatal("retry must preserve earlier history and send the original prompt without the rejected answer")
	}
	if a.Model() != "claude-sonnet-5.5" {
		t.Fatal("retry did not restore the selected model")
	}
	records := readSession(t, log.Path)
	var linked, rejected bool
	for _, rec := range records {
		linked = linked || (rec.Type == "user" && rec.Turn == 3 && rec.EscalationMetadata != nil && *rec.EscalationMetadata == want)
		rejected = rejected || (rec.Type == "assistant" && rec.Turn == 2 && rec.Content == "rejected answer")
	}
	if !linked || !rejected {
		t.Fatal("trace must retain the rejected answer and link the chosen turn")
	}
	resumed, err := loadFOHMessages(log.Path)
	if err != nil || len(resumed) != 4 || resumed[3].Content != "chosen answer" {
		t.Fatal("resume must retain the chosen exchange once")
	}
	drain(t, m, submit(m, "follow-up"))
	followup := <-requests
	if followup.Model != "claude-sonnet-5.5" || len(followup.Messages) != 6 || followup.Messages[4].Content != "chosen answer" {
		t.Fatal("follow-up must use the restored model and chosen history")
	}
}

func TestEscalateRefusesWithoutCompletedAnswerAndPrompt(t *testing.T) {
	for _, name := range []string{"empty", "assistant only", "interrupted history", "prompt pruned"} {
		t.Run(name, func(t *testing.T) {
			p := &scripted{}
			m, a := newTestTUI(t, p)
			switch name {
			case "assistant only":
				a.LoadHistory([]Message{{Role: "assistant", Content: "imported"}})
			case "interrupted history":
				a.LoadHistory([]Message{{Role: "user", Content: "unanswered"}})
			case "prompt pruned":
				a.turn = 1
				a.completed = completedTurn{id: 1, model: DefaultModel}
				a.append(Message{Role: "assistant", Content: "answer", turn: 1})
			}
			before := a.History()
			if cmd := submit(m, "/escalate"); cmd != nil || !strings.Contains(m.entries[len(m.entries)-1].text, "complete") ||
				!reflect.DeepEqual(a.History(), before) || len(p.requests) != 0 || m.labelSession != "" {
				t.Fatal("missing exchange must refuse without inference, label, or history mutation")
			}
		})
	}
}

func TestEscalateRefusesUnadvertisedTargetBeforeWritingLabel(t *testing.T) {
	for _, tc := range []struct{ catalog, command string }{
		{`{"data":[{"id":"hev-core"}]}`, "/escalate"},
		{`{"data":[]}`, "/escalate --model some-model"},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/inference/models":
				fmt.Fprint(w, tc.catalog)
			case "/v1/inference/chat/completions":
				var req ChatRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Model != DefaultModel {
					t.Error("unexpected retry request")
				}
				sse(w, `{"choices":[{"delta":{"content":"answer"}}]}`, "[DONE]")
			default:
				t.Error("unexpected label or gateway request")
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		m, a := newTestTUI(t, NewClient(srv.URL, testKey))
		drain(t, m, submit(m, "prompt"))
		before := a.History()
		drain(t, m, submit(m, tc.command))
		srv.Close()
		if a.turn != 1 || a.Model() != DefaultModel || !reflect.DeepEqual(a.History(), before) ||
			!strings.Contains(m.entries[len(m.entries)-1].text, "run /model") {
			t.Fatal("catalog refusal must preserve history and explain how to choose an alias")
		}
	}
}

func TestEscalateRestoresModelAndHistoryOnFailureOrEscape(t *testing.T) {
	for _, mode := range []string{"failure", "escape"} {
		t.Run(mode, func(t *testing.T) {
			keyFixture := "hev_" + strings.Repeat("Z", 32)
			pathFixture := `/fixture/private data/notes`
			labels := make(chan turnLabel, 1)
			started := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/inference/models":
					w.WriteHeader(http.StatusServiceUnavailable)
				case "/v1/labels":
					var label turnLabel
					if err := json.NewDecoder(r.Body).Decode(&label); err != nil {
						t.Error("invalid label request")
					}
					labels <- label
					http.Error(w, keyFixture+" "+pathFixture, http.StatusServiceUnavailable)
				case "/v1/inference/chat/completions":
					var req ChatRequest
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Error("invalid inference request")
					}
					if req.Model == DefaultModel {
						sse(w, `{"choices":[{"delta":{"content":"answer"}}]}`, "[DONE]")
						return
					}
					if req.Model != "custom-model" {
						t.Error("retry did not use explicit alias")
					}
					close(started)
					if mode == "escape" {
						<-r.Context().Done()
						return
					}
					http.Error(w, keyFixture+" "+pathFixture, http.StatusBadGateway)
				default:
					t.Error("unexpected gateway request")
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()
			m, a := newTestTUI(t, NewClient(srv.URL, keyFixture))
			drain(t, m, submit(m, "prompt"))
			before := a.History()
			cmd := submit(m, "/escalate --model custom-model api_key="+keyFixture+` "`+pathFixture+`" keep this`)
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("retry did not start after label write failed")
			}
			if mode == "escape" {
				if a.Model() != "custom-model" {
					t.Fatal("retry model must be active until the running request is cancelled")
				}
				m.Update(key(tea.KeyEsc))
			}
			drain(t, m, cmd)
			if a.Model() != DefaultModel || !reflect.DeepEqual(a.History(), before) {
				t.Fatal("failed retry must restore model and history")
			}
			f, err := os.Open(filepath.Join(homeDir(), ".hev", "labels", "labels.jsonl"))
			if err != nil {
				t.Fatal("gateway failure did not save a local fallback")
			}
			defer f.Close()
			local, err := io.ReadAll(f)
			if err != nil || strings.Count(string(local), "\n") != 1 {
				t.Fatal("fallback must contain one atomic record")
			}
			if len(labels) != 1 {
				t.Fatal("expected a single gateway label attempt")
			}
			payload, _ := json.Marshal(<-labels)
			var output strings.Builder
			for _, entry := range m.entries {
				output.WriteString(entry.text)
			}
			for _, value := range []string{string(local), string(payload), output.String()} {
				if strings.Contains(value, keyFixture) || strings.Contains(value, pathFixture) || strings.Contains(value, "/fixture/") {
					t.Fatal("escalation surfaced private fixture data")
				}
			}
			if !strings.Contains(output.String(), "warning: gateway label write failed") ||
				!strings.Contains(string(local), `"pinned_eval":true`) ||
				!strings.Contains(string(local), `"reason":"api_key=[REDACTED] [REDACTED] keep this"`) {
				t.Fatal("fallback must warn and preserve the redacted reason and pin")
			}
			wantNotice := "escalation retry failed"
			if mode == "escape" {
				wantNotice = "turn interrupted"
			}
			if !strings.Contains(output.String(), wantNotice) {
				t.Fatal("failure or cancellation was not visible")
			}
		})
	}
}

func TestEscalateOfflineSavesDefaultReasonAndStillRetriesWithoutWritableStore(t *testing.T) {
	for _, writable := range []bool{true, false} {
		t.Run(fmt.Sprint(writable), func(t *testing.T) {
			p := &scripted{replies: []ChatResult{{Content: "answer"}, {Content: "retry"}}}
			m, _ := newTestTUI(t, p)
			if !writable {
				if err := os.WriteFile(filepath.Join(homeDir(), ".hev"), nil, 0600); err != nil {
					t.Fatal("could not make fixture label destination unwritable")
				}
			}
			drain(t, m, submit(m, "prompt"))
			drain(t, m, submit(m, "/escalate"))
			if len(p.requests) != 2 || p.requests[1].Model != defaultEscalationModel {
				t.Fatal("offline label persistence must not prevent the retry")
			}
			if !writable {
				if !strings.Contains(plain(m), "warning: could not save the bad label") {
					t.Fatal("missing warning for unavailable label store")
				}
				return
			}
			b, err := os.ReadFile(filepath.Join(homeDir(), ".hev", "labels", "labels.jsonl"))
			var label turnLabel
			if err != nil || json.Unmarshal(b, &label) != nil || !label.PinnedEval ||
				label.Verdict != "bad" || label.EscalationMetadata == nil || label.Reason != "escalated" {
				t.Fatal("offline label must atomically persist the default reason, verdict, and pin")
			}
		})
	}
}
