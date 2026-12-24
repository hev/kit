package publictrace

import (
	"encoding/json"
	"fmt"
	"github.com/hev/kit/internal/trace"
	"strings"
	"testing"
	"time"
)

func TestPublicSnapshotTwoSided(t *testing.T) {
	secret := "sk-abcdefghijklmnopqrstuvwxyz123456"
	text := strings.Join([]string{secret, "hk_abcdefghijklmnopqrstuvwxyz123456", "tpuf_abcdefghijklmnopqrstuvwxyz123456", "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.signature", "-----BEGIN PRIVATE KEY-----\nprivate material\n-----END PRIVATE KEY-----", "Authorization: Bearer secret-header\n", `TOKEN=Q8pR4tY6uI2oP9aS7dF3gH5jK1lZ0xC`, "/Users/alice/workspace/foo/bar.go", "/home/bob/private", `C:\Users\carol\private`, "oven", "100.88.1.2", "oven.tail123.ts.net", "[image image/png host=private-image bytes=abc]", "internal/foo/bar.go\n```diff\n-old\n+new\n```"}, "\n")
	code := 7
	in := []Input{{Row: trace.SessionRow{SessionID: "private-uuid", Host: "oven", Workdir: "/Users/alice/workspace/foo", InputTokens: 12, OutputTokens: 4, Summary: secret}, Turns: []trace.Turn{{Seq: 1, Role: "assistant", Workdir: "/Users/alice/workspace/foo", Blocks: []trace.Block{{Type: "tool_result", Text: text, ToolName: "exec_command", ExitCode: &code, Images: trace.Images{{SHA256: "image-hash"}}}}}}}}
	a, e := Build(in, Options{Title: secret, Note: secret, Author: Author{"hev", "Adam"}})
	if e != nil {
		t.Fatal(e)
	}
	b, e := Build(in, Options{})
	if e != nil {
		t.Fatal(e)
	}
	raw, _ := json.Marshal(a)
	output := string(raw)
	for _, bad := range []string{secret, "hk_abcdefghijklmnopqrstuvwxyz", "tpuf_abcdefghijklmnopqrstuvwxyz", "eyJhbGci", "private material", "secret-header", "Q8pR4tY", "/Users/alice", "/home/bob", `carol`, "100.88.1.2", "oven.tail123.ts.net", "private-image", "image-hash", "private-uuid", "private-host", "oven", `"host":`, `"source_path":`, `"workdir":`, `"instance":`, `"start_context":`} {
		if strings.Contains(output, bad) {
			t.Errorf("leaked %q: %s", bad, output)
		}
	}
	for _, kept := range []string{"internal/foo/bar.go", "-old", "+new", "exec_command", `"exit_code":7`, `"input_tokens":12`, `"handle":"hev"`, "bar.go", "[image omitted]"} {
		if !strings.Contains(output, kept) {
			t.Errorf("lost %q", kept)
		}
	}
	if a.Sessions[0].Turns[0].Blocks[0].Text == b.Sessions[0].Turns[0].Blocks[0].Text {
		t.Fatal("correlated snapshots")
	}
	if in[0].Turns[0].Blocks[0].Text != text {
		t.Fatal("mutated archive")
	}
}
func TestPublicAssembly(t *testing.T) {
	inputs := []Input{{Row: trace.SessionRow{SessionID: "child"}, ParentID: "parent"}, {Row: trace.SessionRow{SessionID: "parent"}}}
	s, e := Build(inputs, Options{Kind: "tree", Author: Author{Handle: "hevbot"}})
	if e != nil {
		t.Fatal(e)
	}
	if s.Sessions[0].ID != "s1" || s.Sessions[1].Parent != "s1" || s.Author.Handle != "hevbot" {
		t.Fatalf("bad tree: %+v", s)
	}
	inputs[1].ParentID = "child"
	if _, e = Build(inputs, Options{}); e == nil {
		t.Fatal("accepted cycle")
	}
}
func TestPublicPrivateFingerprints(t *testing.T) {
	in := []Input{{Row: trace.SessionRow{SessionID: "a", Summary: "[REDACTED:sk-token#0123456789abcdef]"}}}
	a, _ := Build(in, Options{})
	b, _ := Build(in, Options{})
	if strings.Contains(a.Sessions[0].Summary, "0123456789abcdef") || a.Sessions[0].Summary == b.Sessions[0].Summary {
		t.Fatal("private fingerprint retained")
	}
}
func TestPublicOptIns(t *testing.T) {
	in := []Input{{Row: trace.SessionRow{SessionID: "a", StartContext: &trace.StartContext{Source: "/home/bob/sk-abcdefghijklmnopqrstuvwxyz123456"}}, Turns: []trace.Turn{{Blocks: []trace.Block{{Text: "[image metadata]", Images: trace.Images{{Type: "image/png"}}}}}}}}
	defaultSnapshot, err := Build(in, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defaultJSON, _ := json.Marshal(defaultSnapshot)
	if strings.Contains(string(defaultJSON), `"start_context"`) {
		t.Fatal("default context retained")
	}
	s, e := Build(in, Options{IncludeImages: true, IncludeContext: true})
	if e != nil {
		t.Fatal(e)
	}
	raw, _ := json.Marshal(s)
	if strings.Contains(string(raw), "/home/bob") || strings.Contains(string(raw), "sk-abcdefghijklmnopqrstuvwxyz") {
		t.Fatal("context leaked")
	}
	if !strings.Contains(string(raw), `"start_context"`) {
		t.Fatal("context missing")
	}
	if len(s.Sessions[0].Turns[0].Blocks[0].Images) != 1 || !s.Redaction.StartContextIncluded {
		t.Fatal("opt-in lost")
	}
}
func TestAuthorHandle(t *testing.T) {
	for in, want := range map[string]string{"Adam": "hev", "hev": "hev", "hevbot agent": "hevbot", "Some Person": "some-person"} {
		if got := AuthorHandle(in); got != want {
			t.Errorf("%s: %s", in, got)
		}
	}
}

func TestPublicNetworkAndPathBoundaries(t *testing.T) {
	input := Input{Row: trace.SessionRow{SessionID: "fixture-session", Workdir: "/custom/workspace/project"}, Turns: []trace.Turn{{Blocks: []trace.Block{{Type: "text", Text: `internal/foo/bar.go 100.63.1.2 100.128.1.2 example.com /custom/workspace/project/internal/foo/bar.go /custom/workspace/project 100.64.0.1 100.127.255.254 a.b.ts.net ~/.hev/config ~/.claude/projects ~/.codex/sessions C:\\Users\\carol\\file`}}}}}
	s, e := Build([]Input{input}, Options{})
	if e != nil {
		t.Fatal(e)
	}
	text := s.Sessions[0].Turns[0].Blocks[0].Text
	for _, bad := range []string{"100.64.0.1", "100.127.255.254", "a.b.ts.net", "/custom/workspace/project", "carol", "~/.hev", "~/.claude", "~/.codex"} {
		if strings.Contains(text, bad) {
			t.Errorf("leaked %s: %s", bad, text)
		}
	}
	for _, keep := range []string{"internal/foo/bar.go", "100.63.1.2", "100.128.1.2", "example.com"} {
		if !strings.Contains(text, keep) {
			t.Errorf("lost %s: %s", keep, text)
		}
	}
}

func TestPublicScrubbingRegressions(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{`C:\Users\Carol Smith\project`, `~\project`},
		{`/Users/Carol Smith/project`, `~/project`},
		{`/home/Carol Smith/project`, `~/project`},
		{`C:\Users\Carol trailing words`, `~ trailing words`},
		{`/home/carol trailing words`, `~ trailing words`},
		{"```diff\n-cache[imageID]\n+cache[imageIndex]\n```", "```diff\n-cache[imageID]\n+cache[imageIndex]\n```"},
		{`ssh OVEN.local`, `ssh [private host].local`},
		{`[image] [image metadata] [image:abc] [image#abc] [image,abc] [image/abc] [image=abc]`, strings.TrimSpace(strings.Repeat("[image omitted] ", 7))},
	} {
		t.Run(tc.input, func(t *testing.T) {
			s, err := Build([]Input{{Row: trace.SessionRow{SessionID: "a", Host: "oven", Summary: tc.input}}}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if got := s.Sessions[0].Summary; got != tc.want {
				t.Fatalf("got %q; want %q", got, tc.want)
			}
		})
	}
	for _, root := range []string{"/", `\`} {
		s, err := Build([]Input{{Row: trace.SessionRow{SessionID: "a", Workdir: root}, Turns: []trace.Turn{{Workdir: root, Blocks: []trace.Block{{Text: "internal/foo/bar.go"}}}}}}, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if got := s.Sessions[0].Turns[0].Blocks[0].Text; got != "internal/foo/bar.go" {
			t.Fatalf("root %q: %q", root, got)
		}
	}
}

func TestPublicImageMarkersInAllStrings(t *testing.T) {
	marker := "[image host=private-image bytes=abc]"
	in := []Input{{Row: trace.SessionRow{SessionID: "a", Summary: marker, StartContext: &trace.StartContext{Source: marker}}}}
	for _, include := range []bool{false, true} {
		s, err := Build(in, Options{Title: marker, Note: marker, IncludeContext: true, IncludeImages: include})
		if err != nil {
			t.Fatal(err)
		}
		want := "[image omitted]"
		if include {
			want = marker
		}
		if s.Title != want || s.Note != want || s.Sessions[0].Summary != want {
			t.Fatalf("image strings: %+v", s)
		}
		raw, err := json.Marshal(s.Sessions[0].Context)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), want) {
			t.Fatalf("context: %s", raw)
		}
	}
}

func TestPublicAdjacentHomesAndRelativePath(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"AdjacentHomesUnix", `/home/alice and /Users/bob/private`, `~ and ~/private`},
		{"AdjacentHomesWindows", `C:\Users\alice and C:\Users\bob\private`, `~ and ~\private`},
		{"RelativePath", `/home/alice then internal/foo/bar.go`, `~ then internal/foo/bar.go`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := Build([]Input{{Row: trace.SessionRow{SessionID: "private", Summary: tc.input}}}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if got := s.Sessions[0].Summary; got != tc.want {
				t.Fatalf("got %q; want %q", got, tc.want)
			}
		})
	}
}
func TestPublicID(t *testing.T) {
	s, err := Build([]Input{{Row: trace.SessionRow{SessionID: "parent-private", Host: "s1", Summary: "ssh s1"}}, {Row: trace.SessionRow{SessionID: "child-private"}, ParentID: "parent-private"}}, Options{Kind: "tree"})
	if err != nil {
		t.Fatal(err)
	}
	if s.Sessions[0].ID != "s1" || s.Sessions[1].ID != "s2" || s.Sessions[1].Parent != "s1" {
		t.Fatalf("IDs corrupted: %+v", s.Sessions)
	}
	if strings.Contains(s.Sessions[0].Summary, "s1") {
		t.Fatal("private hostname retained")
	}
}

func TestPublicHomeBoundaries(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{`/Users/carol smith/project`, `~/project`},
		{`/home/carol smith/project`, `~/project`},
		{`C:\Users\carol smith\project`, `~\project`},
		{`/home/alice and /Users/bob/private`, `~ and ~/private`},
		{`/home/alice then internal/foo/bar.go`, `~ then internal/foo/bar.go`},
		{`C:\Users\alice and C:\Users\bob\private`, `~ and ~\private`},
		{"diff --git a/home/app.go b/home/app.go\n--- a/users/model.go\n+++ b/internal/users/store.go\nsrc/home/index.ts", "diff --git a/home/app.go b/home/app.go\n--- a/users/model.go\n+++ b/internal/users/store.go\nsrc/home/index.ts"},
		{`/home/alice/repo /Users/bob/repo`, `~/repo ~/repo`},
		{"('/home/alice/repo') [\"/Users/bob/repo\"] =/home/carol/repo", "('~/repo') [\"~/repo\"] =~/repo"},
	} {
		t.Run(tc.input, func(t *testing.T) {
			s, err := Build([]Input{{Row: trace.SessionRow{SessionID: "a", Summary: tc.input, Workdir: "/Users/carol smith/work"}, Turns: []trace.Turn{{Workdir: "/home/carol smith/work"}}}}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if got := s.Sessions[0].Summary; got != tc.want {
				t.Fatalf("got %q; want %q", got, tc.want)
			}
		})
	}
}

func TestPublicExactWorkdirHome(t *testing.T) {
	for _, home := range []string{`/Users/carol smith`, `/home/carol smith`, `C:\Users\carol smith`, `/home/carol and smith`} {
		for _, turnWorkdir := range []bool{false, true} {
			t.Run(home+fmt.Sprint(turnWorkdir), func(t *testing.T) {
				sep := "/"
				if strings.HasPrefix(home, "C:") {
					sep = `\`
				}
				workdir := home + sep + "workspace" + sep + "repo"
				in := Input{Row: trace.SessionRow{SessionID: "a", Summary: home + sep + "other " + workdir + sep + "internal/file.go"}, Turns: []trace.Turn{{}}}
				if turnWorkdir {
					in.Turns[0].Workdir = workdir
				} else {
					in.Row.Workdir = workdir
				}
				s, err := Build([]Input{in}, Options{})
				if err != nil {
					t.Fatal(err)
				}
				if got, want := s.Sessions[0].Summary, "~"+sep+"other internal/file.go"; got != want {
					t.Fatalf("got %q; want %q", got, want)
				}
			})
		}
	}
}

func TestPublicSchemaFieldsPreserved(t *testing.T) {
	for _, host := range []string{"tree", "session", "bundle", "user", "assistant", "text", "thinking", "tool_use", "tool_result", "2026", "s1"} {
		t.Run(host, func(t *testing.T) {
			for _, kind := range []string{"tree", "session", "bundle"} {
				for _, role := range []string{"user", "assistant"} {
					for _, blockType := range []string{"text", "thinking", "tool_use", "tool_result"} {
						const ts = "2026-12-20T01:02:03Z"
						in := Input{Row: trace.SessionRow{SessionID: "private-session", Host: host}, Turns: []trace.Turn{{TS: ts, Role: role, Blocks: []trace.Block{{Type: blockType, Text: "ssh " + host}}}}}
						s, err := Build([]Input{in}, Options{Kind: kind})
						if err != nil {
							t.Fatal(err)
						}
						turn := s.Sessions[0].Turns[0]
						if s.Kind != kind || turn.Role != role || turn.TS != ts || turn.Blocks[0].Type != blockType || s.Sessions[0].ID != "s1" {
							t.Fatalf("schema corrupted: %+v %+v", s, turn)
						}
						if _, err := time.Parse(time.RFC3339, s.PublishedAt); err != nil {
							t.Fatalf("publication timestamp: %v", err)
						}
						if turn.Blocks[0].Text != "ssh [private host]" {
							t.Fatalf("hostname retained: %q", turn.Blocks[0].Text)
						}
					}
				}
			}
		})
	}
}

func TestPublicV4PathScrubbing(t *testing.T) {
	for _, tc := range []struct{ name, workdir, input, want string }{
		{"FileUsers", "", "file:///Users/alice/repo/main.go", "file://~/repo/main.go"},
		{"FileHome", "", "FILE:///home/bob/work/a.go", "FILE://~/work/a.go"},
		{"FileWindows", "", "file:///C:/Users/carol/app.go", "file:///~/app.go"},
		{"QuotedUsers", "", `"/Users/carol smith"`, `"~"`},
		{"QuotedHome", "", `'/home/alice smith'`, `'~'`},
		{"QuotedWindows", "", `"C:\Users\carol smith"`, `"~"`},
		{"QuotedPath", "", `"/Users/carol smith/project"`, `"~/project"`},
		{"Edited", "", `/home/alice edited internal/foo/bar.go`, `~ edited internal/foo/bar.go`},
		{"Opened", "", `/Users/alice opened cmd/hev/main.go`, `~ opened cmd/hev/main.go`},
		{"Touched", "", `/home/alice touched pkg/x/y.go`, `~ touched pkg/x/y.go`},
		{"Adjacent", "", `/home/alice and /Users/bob/private`, `~ and ~/private`},
		{"ExactHome", "/Users/carol smith/work", `/Users/carol smith/project`, `~/project`},
		{"ExactQuoted", "/Users/carol smith/work", `"/Users/carol smith"`, `"~"`},
		{"ExactFileHome", "/Users/carol smith/work", `file:///Users/carol smith/project`, `file://~/project`},
		{"ExactFileWorkdir", "/Users/carol smith/work", `file:///Users/carol smith/work/internal/foo.go`, `file://internal/foo.go`},
		{"WorkdirSibling", "/repo", `/repository/main.go /repo/main.go /repo`, `/repository/main.go main.go ~`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := Build([]Input{{Row: trace.SessionRow{SessionID: "a", Workdir: tc.workdir, Summary: tc.input}}}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if got := s.Sessions[0].Summary; got != tc.want {
				t.Fatalf("got %q; want %q", got, tc.want)
			}
		})
	}
	for _, workdir := range []string{"/repo", "/home/alice/repo"} {
		diff := "diff --git a" + workdir + "/internal/foo.go b" + workdir + "/internal/foo.go\n--- a" + workdir + "/internal/foo.go\n+++ b" + workdir + "/internal/foo.go\n--- a/users/model.go\n+++ b/internal/users/store.go\nsrc/home/index.ts\ndiff --git a/home/app.go b/home/app.go"
		s, err := Build([]Input{{Row: trace.SessionRow{SessionID: "a", Workdir: workdir, Summary: diff + "\n" + workdir + "/internal/foo.go"}}}, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if got, want := s.Sessions[0].Summary, diff+"\ninternal/foo.go"; got != want {
			t.Fatalf("workdir %q: got %q; want %q", workdir, got, want)
		}
	}
}

func TestPublicV5PathScrubbing(t *testing.T) {
	for _, tc := range []struct{ name, workdir, host, input, want string }{
		{"DiffRemoval", "", "", "-/Users/alice/work/file.go", "-~/work/file.go"},
		{"DiffAddition", "/Users/alice/work", "", "+/Users/alice/work/file.go", "+file.go"},
		{"KnownHome", "/Users/carol/work", "", `"/Users/carol smith/project"`, `"~/project"`},
		{"KnownHomeBare", "/Users/carol/work", "", `"/Users/carol smith"`, `"~"`},
		{"KnownWorkdir", "/Users/carol/work", "", `"/Users/carol/work/file.go"`, `"file.go"`},
		{"RepeatedWorkdir", "/opt/private", "", "/opt/private /opt/private", "~ ~"},
		{"RepeatedWorkdirComma", "/opt/private", "", "/opt/private,/opt/private", "~,~"},
		{"QuotedAdjacent", "", "", `"/home/alice and /Users/bob/private"`, `"~ and ~/private"`},
		{"HostHome", "", "oven", "/home/oven/private oven", "~/private [private host]"},
		{"DiffPreserved", "/opt/private", "", "--- a/file.go\n+++ b/file.go\n-a/internal/foo.go\n+b/internal/foo.go", "--- a/file.go\n+++ b/file.go\n-a/internal/foo.go\n+b/internal/foo.go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := Build([]Input{{Row: trace.SessionRow{SessionID: "a", Workdir: tc.workdir, Host: tc.host, Summary: tc.input}}}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if got := s.Sessions[0].Summary; got != tc.want {
				t.Fatalf("got %q; want %q", got, tc.want)
			}
		})
	}
}

func TestPublicV6PathScrubbing(t *testing.T) {
	for _, tc := range []struct{ name, workdir, input, want string }{
		{"Comma", "", `/home/alice,/Users/bob/private`, `~,~/private`},
		{"Semicolon", "", `/home/alice;/Users/bob/private`, `~;~/private`},
		{"Colon", "", `/home/alice:/Users/bob/private`, `~:~/private`},
		{"Parentheses", "", `(/home/alice)`, `(~)`},
		{"KnownDisplay", "/Users/Carol/work", `/Users/Carol Smith/project`, `~/project`},
		{"KnownWindows", `C:\Users\carol\work`, `C:\Users\carol smith\project`, `~\project`},
		{"HomeAsWorkdir", "/Users/carol", `"/Users/carol smith/project"`, `"~/project"`},
		{"HomeAsWorkdirBare", "/Users/carol", `"/Users/carol smith"`, `"~"`},
		{"HomeAsWorkdirRelative", "/Users/carol", `"/Users/carol/internal/foo.go"`, `"internal/foo.go"`},
		{"NonHomeWorkdirExact", "/Users/carol/work", `"/Users/carol/work"`, `"~"`},
		{"QuotedProse", "", `"/home/alice edited internal/foo/bar.go"`, `"~ edited internal/foo/bar.go"`},
		{"QuotedProseThen", "", `"/home/alice then internal/foo/bar.go"`, `"~ then internal/foo/bar.go"`},
		{"QuotedSpacedPath", "", `"/Users/carol smith/project"`, `"~/project"`},
		{"QuotedSpacedBare", "", `"/Users/carol smith"`, `"~"`},
		{"QuotedWindowsBare", "", `"C:\Users\carol smith"`, `"~"`},
		{"QuotedAdjacent", "", `"/home/alice and /Users/bob/private"`, `"~ and ~/private"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The exact expected output proves both removal of private names
			// and preservation of punctuation, prose, and relative paths.
			const kept = "\ndiff --git a/home/app.go b/home/app.go\n--- a/users/model.go\n+++ b/internal/users/store.go\ninternal/foo/bar.go"
			s, err := Build([]Input{{Row: trace.SessionRow{SessionID: "a", Workdir: tc.workdir, Summary: tc.input + kept}}}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if got := s.Sessions[0].Summary; got != tc.want+kept {
				t.Fatalf("got %q; want %q", got, tc.want+kept)
			}
		})
	}
	for _, delimiter := range []string{",", ";", "(", ")", "[", "]", "{", "}", "|", "`"} {
		t.Run("Delimiter"+delimiter, func(t *testing.T) {
			for _, root := range []string{`/home/alice`, `/Users/Carol`, `C:\Users\carol`} {
				input := root + delimiter + `/Users/bob/private`
				if got, want := rewriteHomes(input), "~"+delimiter+"~/private"; got != want {
					t.Fatalf("%q: got %q; want %q", input, got, want)
				}
			}
		})
	}
}

func TestPublicV7PathScrubbing(t *testing.T) {
	for _, tc := range []struct{ name, workdir, host, input, want string }{
		{"CompilerPath", "", "", `gcc -I/Users/alice/include -L/home/bob/lib -F/Users/carol/Frameworks -isystem/home/dan/include`, `gcc -I~/include -L~/lib -F~/Frameworks -isystem~/include`},
		{"CompilerWorkdir", "/opt/private", "", `gcc -I/opt/private/include -L/opt/private/lib`, `gcc -Iinclude -Llib`},
		{"CompilerHomeWorkdir", "/Users/alice/work", "", `gcc -I/Users/alice/work/include`, `gcc -Iinclude`},
		{"EscapedSpace", "", "", `/Users/carol\ smith/project /home/alice\ bob/file.go`, `~/project ~/file.go`},
		{"EscapedKnownHome", "/Users/carol/work", "", `/Users/carol\ smith/project`, `~/project`},
		{"EscapedWindowsPreserved", "", "", `C:\Users\carol smith\project`, `~\project`},
		{"HostDiff", "", "oven", `diff --git a/oven/main.go b/oven/main.go internal/oven/main.go`, `diff --git a/oven/main.go b/oven/main.go internal/oven/main.go`},
		{"HostNetworkContexts", "", "oven", `ssh oven OVEN oven.local host=oven oven:8080`, `ssh [private host] [private host] [private host].local host=[private host] [private host]:8080`},
		{"QuotedColon", "", "", `"/home/alice:/Users/bob/private"`, `"~:~/private"`},
		{"QuotedWindowsColon", "", "", `"C:\Users\carol smith\project"`, `"~\project"`},
		{"HostURL", "", "oven", `https://oven/path ssh://OVEN/repo`, `https://[private host]/path ssh://[private host]/repo`},
		{"NetworkHost", "", "oven", `oven.tail123.ts.net`, `[private network]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const kept = "\ndiff --git a/home/main.go b/home/main.go\n--- a/Users/foo.go\n+++ b/home/foo.go\ninternal/home/foo.go\ninternal/foo/bar.go"
			s, err := Build([]Input{{Row: trace.SessionRow{SessionID: "a", Workdir: tc.workdir, Host: tc.host, Summary: tc.input + kept}}}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if got := s.Sessions[0].Summary; got != tc.want+kept {
				t.Fatalf("got %q; want %q", got, tc.want+kept)
			}
		})
	}
}

func TestPublicV8PathScrubbing(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"QuotedFlag", `gcc "-I/Users/alice/include"`, `gcc "-I~/include"`},
		{"SingleQuotedFlag", `gcc '-I/Users/alice/include'`, `gcc '-I~/include'`},
		{"AssignedFlag", `CFLAGS="-I/Users/alice/include"`, `CFLAGS="-I~/include"`},
		{"QuotedSpacedFlag", `"-I/Users/carol smith/project"`, `"-I~/project"`},
		{"QuotedEscapedFlag", `"-I/Users/carol\ smith/project"`, `"-I~/project"`},
		{"QuotedEscape", `"/Users/carol\ smith/project"`, `"~/project"`},
		{"SingleQuotedEscape", `'/home/alice\ bob/file.go'`, `'~/file.go'`},
		{"RootRelative", `oven/main.go`, `oven/main.go`},
		{"WorkdirRelative", `/opt/private/oven/main.go`, `oven/main.go`},
		{"QuotedRelative", `"oven/main.go"`, `"oven/main.go"`},
		{"DiffRelative", "+oven/main.go\n-oven/main.go", "+oven/main.go\n-oven/main.go"},
		{"RelativePrefixes", `a/oven/main.go internal/oven/main.go ./oven/main.go`, `a/oven/main.go internal/oven/main.go ./oven/main.go`},
		{"HostURL", `https://oven/foo`, `https://[private host]/foo`},
		{"HostAuthority", `//oven/foo`, `//[private host]/foo`},
		{"HostAbsolute", `/oven/foo`, `/[private host]/foo`},
		{"HostUser", `user@oven/foo`, `user@[private host]/foo`},
		{"HostPort", `oven:8080/foo`, `[private host]:8080/foo`},
		{"HostDNS", `oven.local`, `[private host].local`},
		{"Network", `oven.tail123.ts.net`, `[private network]`},
		{"Standalone", `ssh oven OVEN`, `ssh [private host] [private host]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const kept = "\ndiff --git a/home/main.go b/home/main.go\ninternal/foo.go"
			s, err := Build([]Input{{Row: trace.SessionRow{SessionID: "a", Workdir: "/opt/private", Host: "oven", Summary: tc.input + kept}}}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if got := s.Sessions[0].Summary; got != tc.want+kept {
				t.Fatalf("got %q; want %q", got, tc.want+kept)
			}
		})
	}
}

func TestPublicV9PathScrubbing(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"RemovedFlag", `--I/Users/alice/include`, `--I~/include`},
		{"RemovedWorkdirFlag", `--I/opt/private/include`, `--Iinclude`},
		{"AddedFlag", `+-I/Users/alice/include`, `+-I~/include`},
		{"AddedWorkdirFlag", `+-I/opt/private/include`, `+-Iinclude`},
		{"FileURL", `file://localhost/Users/alice/project`, `file://localhost~/project`},
		{"FileURLHome", `file://localhost/home/alice/project`, `file://localhost~/project`},
		{"FileURLWindows", `file://localhost/C:/Users/alice/project`, `file://localhost/~/project`},
		{"FileURLEmpty", `file:///Users/alice/project`, `file://~/project`},
		{"FileURLHost", `file://oven/Users/alice/project`, `file://[private host]~/project`},
		{"FileURLWorkdir", `file://localhost/opt/private/include`, `file://localhost/include`},
		{"QuotedFileURL", `"file://localhost/Users/carol smith/project"`, `"file://localhost~/project"`},
		{"QuotedAssignment", `"CFLAGS=-I/Users/carol smith/project"`, `"CFLAGS=-I~/project"`},
		{"SingleQuotedAssignment", `'CFLAGS=-I/Users/carol smith/project'`, `'CFLAGS=-I~/project'`},
		{"HomeAssignment", `"HOME=/Users/carol smith"`, `"HOME=~"`},
		{"HomeList", `"/home/alice:/Users/carol smith/project"`, `"~:~/project"`},
		{"WindowsList", `"PATH=C:\Users\alice;C:\Users\carol smith\project"`, `"PATH=~;~\project"`},
		{"QuotedWhitespace", `"use /Users/carol smith/project"`, `"use ~/project"`},
		{"QuotedComma", `"/home/alice,/Users/carol smith/project"`, `"~,~/project"`},
		{"QuotedProse", `"/home/alice edited internal/foo/bar.go"`, `"~ edited internal/foo/bar.go"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Exact output verifies privacy and preservation together.
			const kept = "\ndiff --git a/Users/foo.go b/home/foo.go\nfoo-bar/Users/alice\ninternal/foo.go\noven/main.go"
			s, err := Build([]Input{{Row: trace.SessionRow{SessionID: "a", Workdir: "/opt/private", Host: "oven", Summary: tc.input + kept}}}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if got := s.Sessions[0].Summary; got != tc.want+kept {
				t.Fatalf("got %q; want %q", got, tc.want+kept)
			}
		})
	}
}

func TestPublicV10PathScrubbing(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"MalformedQuotedHome", `"/home/ alice/file.go"`, `"/home/ alice/file.go"`},
		{"AuthorityWorkdir", `file://oven/opt/private/main.go`, `file://[private host]/main.go`},
		{"LocalAuthorityWorkdir", `file://localhost/opt/private/main.go`, `file://localhost/main.go`},
		{"EmptyAuthorityWorkdir", `file:///opt/private/main.go`, `file://main.go`},
		{"QuotedListFirst", `"PATH=/Users/carol smith:/home/bob/bin"`, `"PATH=~:~/bin"`},
		{"SingleQuotedList", `'PATH=/Users/carol smith:/Users/dana jones/bin'`, `'PATH=~:~/bin'`},
		{"QuotedListWindows", `"PATH=C:\Users\carol smith;C:\Users\bob\bin"`, `"PATH=~;~\bin"`},
		{"QuotedListWindowsBare", `"PATH=C:\Users\carol smith;C:\Users\dana jones"`, `"PATH=~;~"`},
		{"QuotedAdjacent", `"/home/alice and /Users/carol smith/project"`, `"~ and ~/project"`},
		{"QuotedAdjacentWindows", `"C:\Users\alice and C:\Users\carol smith\project"`, `"~ and ~\project"`},
		{"QuotedProse", `"/home/alice then internal/foo/bar.go"`, `"~ then internal/foo/bar.go"`},
		{"QuotedAssignment", `"CFLAGS=-I/Users/carol smith/project"`, `"CFLAGS=-I~/project"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const kept = "\ndiff --git a/home/main.go b/home/main.go\n--- a/Users/foo.go\n+++ b/oven/main.go\ninternal/foo/bar.go\noven/main.go"
			s, err := Build([]Input{{Row: trace.SessionRow{SessionID: "a", Workdir: "/opt/private", Host: "oven", Summary: tc.input + kept}}}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if got := s.Sessions[0].Summary; got != tc.want+kept {
				t.Fatalf("got %q; want %q", got, tc.want+kept)
			}
		})
	}
}

func TestPublicV11PathScrubbing(t *testing.T) {
	for _, tc := range []struct{ name, workdir, input, want string }{
		{"KnownMulti", "/Users/mary ann smith/work", `"/Users/mary ann smith/project"`, `"~/project"`},
		{"KnownMultiWindows", `C:\Users\mary ann smith\work`, `"C:\Users\mary ann smith\project"`, `"~\project"`},
		{"ShortKnown", "/Users/carol/work", `"/Users/carol smith/project"`, `"~/project"`},
		{"CommaList", "/opt/private", `"/Users/carol smith,/home/bob/bin"`, `"~,~/bin"`},
		{"CommaListWindows", "/opt/private", `"C:\Users\carol smith,C:\Users\bob\bin"`, `"~,~\bin"`},
		{"FileRepoHost", "/opt/private", `file://oven/opt/private/oven/main.go`, `file://[private host]/oven/main.go`},
		{"FileWorkdir", "/opt/private", `file://oven/opt/private/main.go`, `file://[private host]/main.go`},
		{"FileLocalRepoHost", "/opt/private", `file://localhost/opt/private/oven/main.go`, `file://localhost/oven/main.go`},
		{"FileAbsoluteHost", "/opt/private", `file://oven/etc/oven/config`, `file://[private host]/etc/[private host]/config`},
		{"QuotedProse", "/opt/private", `"/home/alice then internal/foo/bar.go"`, `"~ then internal/foo/bar.go"`},
		{"QuotedList", "/opt/private", `"PATH=/Users/carol smith:/home/bob/bin"`, `"PATH=~:~/bin"`},
		{"QuotedAdjacent", "/opt/private", `"/home/alice and /Users/carol smith/project"`, `"~ and ~/project"`},
		{"QuotedMixedPaths", "/opt/private", `"file://oven/opt/private/oven/main.go /Users/carol smith/project"`, `"file://[private host]/oven/main.go ~/project"`},
		{"IdenticalURLs", "/opt/private", `file://oven/opt/private/oven/main.go file://oven/oven/main.go`, `file://[private host]/oven/main.go file://[private host]/[private host]/main.go`},
		{"IdenticalURLsReverse", "/opt/private", `file://oven/oven/main.go file://oven/opt/private/oven/main.go`, `file://[private host]/[private host]/main.go file://[private host]/oven/main.go`},
		{"MixedURLs", "/opt/private", `file://oven/opt/private/oven/main.go file://oven/etc/oven/config`, `file://[private host]/oven/main.go file://[private host]/etc/[private host]/config`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const kept = "\ndiff --git a/home/main.go b/home/main.go\n--- a/Users/foo.go\n+++ b/oven/main.go\ninternal/foo/bar.go\noven/main.go"
			s, err := Build([]Input{{Row: trace.SessionRow{SessionID: "a", Workdir: tc.workdir, Host: "oven", Summary: tc.input + kept}}}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if got := s.Sessions[0].Summary; got != tc.want+kept {
				t.Fatalf("got %q; want %q", got, tc.want+kept)
			}
		})
	}
}

func TestPublicV12PathScrubbing(t *testing.T) {
	for _, tc := range []struct{ name, workdir, input, want string }{
		{"KnownAdjacent", "/Users/mary ann smith/work", `"/Users/mary ann smith and /home/bob/bin"`, `"~ and ~/bin"`},
		{"KnownAdjacentWindows", `C:\Users\mary ann smith\work`, `"C:\Users\mary ann smith and C:\Users\bob\bin"`, `"~ and ~\bin"`},
		{"CommaURLs", "/opt/private", `file://oven/opt/private/main.go,file://oven/etc/oven/config`, `file://[private host]/main.go,file://[private host]/etc/[private host]/config`},
		{"SemicolonURLs", "/opt/private", `file://oven/opt/private/oven/main.go;file://oven/etc/oven/config`, `file://[private host]/oven/main.go;file://[private host]/etc/[private host]/config`},
		{"BracketURLs", "/opt/private", `(file://oven/opt/private/oven/main.go)[file://oven/etc/oven/config]{file://oven/etc/oven/config}`, `(file://[private host]/oven/main.go)[file://[private host]/etc/[private host]/config]{file://[private host]/etc/[private host]/config}`},
		{"QueryHost", "/opt/private", `file://oven/opt/private/main.go?host=oven`, `file://[private host]/main.go?host=[private host]`},
		{"QueryFragment", "/opt/private", `file://oven/opt/private/oven/main.go?host=oven#oven`, `file://[private host]/oven/main.go?host=[private host]#[private host]`},
		{"FragmentHost", "/opt/private", `file://oven/opt/private/oven/main.go#oven`, `file://[private host]/oven/main.go#[private host]`},
		{"PrefixCollision", "/opt/private", `file://oven/oven/main.go.bak file://oven/opt/private/oven/main.go`, `file://[private host]/[private host]/main.go.bak file://[private host]/oven/main.go`},
		{"PrefixCollisionReverse", "/opt/private", `file://oven/opt/private/oven/main.go file://oven/oven/main.go.bak`, `file://[private host]/oven/main.go file://[private host]/[private host]/main.go.bak`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const kept = "\ndiff --git a/home/main.go b/home/main.go\n--- a/Users/foo.go\n+++ b/oven/main.go\ninternal/foo/bar.go\noven/main.go"
			s, err := Build([]Input{{Row: trace.SessionRow{SessionID: "a", Workdir: tc.workdir, Host: "oven", Summary: tc.input + kept}}}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if got := s.Sessions[0].Summary; got != tc.want+kept {
				t.Fatalf("got %q; want %q", got, tc.want+kept)
			}
		})
	}
}

func TestPublicV13PathScrubbing(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"PipeURLs", `file://oven/opt/private/main.go|file://oven/etc/oven/config`, `file://[private host]/main.go|file://[private host]/etc/[private host]/config`},
		{"PipeRepoURLs", `file://oven/opt/private/oven/main.go|file://oven/etc/oven/config`, `file://[private host]/oven/main.go|file://[private host]/etc/[private host]/config`},
		{"BacktickURLs", "file://oven/opt/private/oven/main.go`file://oven/etc/oven/config", "file://[private host]/oven/main.go`file://[private host]/etc/[private host]/config"},
		{"OpenParenURLs", `file://oven/opt/private/oven/main.go(file://oven/etc/oven/config)`, `file://[private host]/oven/main.go(file://[private host]/etc/[private host]/config)`},
		{"OpenBracketURLs", `file://oven/opt/private/oven/main.go[file://oven/etc/oven/config]`, `file://[private host]/oven/main.go[file://[private host]/etc/[private host]/config]`},
		{"OpenBraceURLs", `file://oven/opt/private/oven/main.go{file://oven/etc/oven/config}`, `file://[private host]/oven/main.go{file://[private host]/etc/[private host]/config}`},
		{"QuotedParen", `"(/Users/carol smith)"`, `"(~)"`},
		{"QuotedBracketsWindows", `"[C:\Users\carol smith]"`, `"[~]"`},
		{"QuotedBraces", `"{/Users/carol smith}"`, `"{~}"`},
		{"QuotedPipe", `"/Users/carol smith|/Users/bob jones"`, `"~|~"`},
		{"QuotedPipeWindows", `"C:\Users\carol smith|C:\Users\bob jones"`, `"~|~"`},
		{"QuotedBacktick", "\"`/Users/carol smith`\"", "\"`~`\""},
		{"QuotedBacktickWindows", "\"`C:\\Users\\carol smith`\"", "\"`~`\""},
		{"QuotedParenWindows", `"(C:\Users\carol smith)"`, `"(~)"`},
		{"QuotedBrackets", `"[/Users/carol smith]"`, `"[~]"`},
		{"QuotedProse", `"(/home/alice edited internal/foo/bar.go)"`, `"(~ edited internal/foo/bar.go)"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const kept = "\ndiff --git a/home/main.go b/home/main.go\n--- a/Users/foo.go\n+++ b/oven/main.go\ninternal/foo/bar.go\noven/main.go"
			s, err := Build([]Input{{Row: trace.SessionRow{SessionID: "a", Workdir: "/opt/private", Host: "oven", Summary: tc.input + kept}}}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if got := s.Sessions[0].Summary; got != tc.want+kept {
				t.Fatalf("got %q; want %q", got, tc.want+kept)
			}
		})
	}
}

func TestPublicV14PathScrubbing(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"ColonURLs", `file://oven/opt/private/main.go:file://oven/etc/oven/config`, `file://[private host]/main.go:file://[private host]/etc/[private host]/config`},
		{"ColonRepoURLs", `file://oven/opt/private/oven/main.go:file://oven/etc/oven/config`, `file://[private host]/oven/main.go:file://[private host]/etc/[private host]/config`},
		{"AmpersandURLs", `file://oven/opt/private/oven/main.go&file://oven/etc/oven/config`, `file://[private host]/oven/main.go&file://[private host]/etc/[private host]/config`},
		{"WindowsDriveURL", `file://oven/C:/etc/oven/config`, `file://[private host]/C:/etc/[private host]/config`},
		{"ShellHomes", `cd /home/alice&&/Users/bob/bin/run`, `cd ~&&~/bin/run`},
		{"SingleAmpersand", `/home/alice&/Users/bob/bin`, `~&~/bin`},
		{"ShellOr", `/home/alice||/Users/bob/bin`, `~||~/bin`},
		{"QuotedShell", `"/Users/carol smith&&/Users/bob jones/bin"`, `"~&&~/bin"`},
		{"QuotedWindowsShell", `"C:\Users\carol smith&C:\Users\bob jones\bin"`, `"~&~\bin"`},
		{"QuotedHomeQuery", `"file:///Users/carol smith?mode=read"`, `"file://~?mode=read"`},
		{"QuotedHomeFragment", `"file:///Users/carol smith#section"`, `"file://~#section"`},
		{"UnquotedQuery", `/home/alice?mode=read`, `~?mode=read`},
		{"UnquotedFragment", `C:\Users\alice#section`, `~#section`},
		{"EscapedQuery", `/Users/carol\ smith?mode=read`, `~?mode=read`},
		{"DisplayQuery", `/Users/Carol Smith/project?mode=read`, `~/project?mode=read`},
		{"WindowsQuery", `C:\Users\carol smith\project?mode=read`, `~\project?mode=read`},
		{"MarkdownHost", "`oven/main.go`", "`oven/main.go`"},
		{"DelimitedRelativeHosts", `{oven/main.go|oven/main.go;oven/main.go<oven/main.go&oven/main.go`, `{oven/main.go|oven/main.go;oven/main.go<oven/main.go&oven/main.go`},
		{"MarkdownFileHost", "`file://oven/etc/oven/config`", "`file://[private host]/etc/[private host]/config`"},
		{"MarkdownAbsoluteHost", "`/oven/main.go`", "`/[private host]/main.go`"},
		{"MarkdownUserHost", "`user@oven/main.go`", "`user@[private host]/main.go`"},
		{"MarkdownHTTPSHost", "`https://oven/main.go`", "`https://[private host]/main.go`"},
		{"MarkdownSCPHost", "`oven:/main.go`", "`[private host]:/main.go`"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const kept = "\ndiff --git a/home/main.go b/home/main.go\n--- a/Users/foo.go\n+++ b/oven/main.go\ninternal/foo/bar.go\noven/main.go"
			s, err := Build([]Input{{Row: trace.SessionRow{SessionID: "a", Workdir: "/opt/private", Host: "oven", Summary: tc.input + kept}}}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if got := s.Sessions[0].Summary; got != tc.want+kept {
				t.Fatalf("got %q; want %q", got, tc.want+kept)
			}
		})
	}
}

func TestPublicDocuments(t *testing.T) {
	private := strings.Join([]string{"sk-abcdefghijklmnopqrstuvwxyz123456", "hk_abcdefghijklmnopqrstuvwxyz123456", "tpuf_abcdefghijklmnopqrstuvwxyz123456", "-----BEGIN PRIVATE KEY-----\nmaterial\n-----END PRIVATE KEY-----", "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.signature", "/Users/alice/work/a.go", "/home/bob/private", `C:\Users\carol\private`, "oven 100.88.1.2 oven.tail.ts.net"}, "\n")
	markdown := "# Engineering order\n\n## Goal\nKeep scope.\n## Scope\ninternal/foo.go\n## Acceptance\n```go\nvar ok = true\n```\n" + private
	document := "---\nhost: oven\nreply: private-routing\n---\n" + markdown
	inputs := []Input{{Row: trace.SessionRow{SessionID: "session", Host: "oven"}, Turns: []trace.Turn{
		{Seq: 1, Blocks: []trace.Block{{Type: "tool_use", ToolUseID: "order", ToolName: "exec_command", Text: "cat ../order.md ../inbox.md; git status -sb"}}},
		{Seq: 2, Blocks: []trace.Block{{Type: "tool_result", ToolUseID: "other", Text: "# wrong order.md"}, {Type: "tool_result", ToolUseID: "order", IsError: true, Text: document + "\ncat: ../inbox.md: No such file\n## branch...origin/main"}}},
		{Seq: 3, Blocks: []trace.Block{{Type: "tool_use", ToolName: "exec_command", Text: "cat > ../report.md <<'EOF'\nold report\nEOF"}}},
		{Seq: 4, Blocks: []trace.Block{{Type: "tool_use", ToolUseID: "report", ToolName: "read_file", Text: "path: ../report.md"}}},
		{Seq: 5, Blocks: []trace.Block{{Type: "tool_result", ToolUseID: "report", Text: document}}},
	}}}
	a, err := Build(inputs, Options{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := Build(inputs, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{a.Order, a.Report, a.Sessions[0].Order, a.Sessions[0].Report} {
		for _, bad := range []string{"host:", "reply:", "private-routing", "sk-abcdefghijklmnopqrstuvwxyz", "hk_abcdefghijklmnopqrstuvwxyz", "tpuf_abcdefghijklmnopqrstuvwxyz", "material", "eyJhbGci", "alice", "bob", "carol", "oven", "100.88.1.2", "cat:", "origin/main", "wrong", "old report"} {
			if strings.Contains(text, bad) {
				t.Errorf("leaked %q: %s", bad, text)
			}
		}
		for _, good := range []string{"# Engineering order", "## Goal", "## Scope", "## Acceptance", "internal/foo.go", "```go\nvar ok = true\n```"} {
			if !strings.Contains(text, good) {
				t.Errorf("lost %q: %s", good, text)
			}
		}
	}
	if a.Order == b.Order || a.Report == b.Report {
		t.Fatal("document secrets were not re-salted")
	}
	override, err := Build(inputs, Options{Order: "---\nhost: private\n---\n# Override", Report: "# Final"})
	if err != nil {
		t.Fatal(err)
	}
	if override.Order != "# Override" || override.Report != "# Final" || override.Sessions[0].Order != override.Order {
		t.Fatalf("overrides: %+v", override)
	}
}

func TestPublicDocumentRejectionAndLimits(t *testing.T) {
	for _, call := range []trace.Block{{Type: "tool_use", ToolUseID: "x", Text: "rg order.md"}, {Type: "tool_use", ToolUseID: "x", Text: "echo cat ../order.md"}, {Type: "tool_result", ToolUseID: "x", Text: "cat ../order.md"}} {
		order, _ := extractDocuments([]trace.Turn{{Blocks: []trace.Block{call, {Type: "tool_result", ToolUseID: "x", Text: "# Apparently real order\n## Goal\nBut unrelated"}}}})
		if order != "" {
			t.Fatalf("promoted unrelated output: %q", order)
		}
	}
	s, err := Build([]Input{{Row: trace.SessionRow{SessionID: "a"}}}, Options{Order: strings.Repeat("界", documentLimit), Report: strings.Repeat("hk_abcdefghijklmnopqrstuvwxyz123456 ", 6000)})
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{s.Order, s.Report, s.Sessions[0].Order, s.Sessions[0].Report} {
		if len(text) > documentLimit || !json.Valid([]byte(fmt.Sprintf("%q", text))) {
			t.Fatal("invalid cap")
		}
	}
	absent, _ := Build([]Input{{Row: trace.SessionRow{SessionID: "a"}}}, Options{})
	raw, _ := json.Marshal(absent)
	if strings.Contains(string(raw), `"order":`) || strings.Contains(string(raw), `"report":`) {
		t.Fatal("optional fields serialized empty")
	}
}

func TestPublicDocumentToolForms(t *testing.T) {
	for _, call := range []trace.Block{
		{ToolName: "exec_command", Text: "exec_command cmd: cat '../order.md'\nmax_output_tokens: 1000"},
		{ToolName: "Bash", Text: "Bash cat ../order.md; git status -sb"},
		{ToolName: "Read", Text: "Read ../order.md"},
		{ToolName: "exec_command", Text: `{"cmd":"cat ../order.md"}`},
	} {
		call.Type, call.ToolUseID = "tool_use", "x"
		order, _ := extractDocuments([]trace.Turn{{Blocks: []trace.Block{call, {Type: "tool_result", ToolUseID: "x", Text: "Process exited with code 0\nOutput:\n---\nhost: private\n---\n# Order\n```sh\ngit status\n```\n# Inbox\nprivate inbox\n## branch...origin/main"}}}})
		if order != "# Order\n```sh\ngit status\n```" {
			t.Errorf("%+v: %q", call, order)
		}
	}
	for _, call := range []string{`echo 'cat ../order.md'`, `echo 'example; cat ../order.md'`, "rg order.md", "cat other.md ../order.md"} {
		order, _ := extractDocuments([]trace.Turn{{Blocks: []trace.Block{{Type: "tool_use", ToolUseID: "x", Text: call}, {Type: "tool_result", ToolUseID: "x", Text: "# Unrelated"}}}})
		if order != "" {
			t.Errorf("promoted %q", call)
		}
	}
	for _, write := range []trace.Block{
		{ToolName: "exec_command", Text: "cat > ../report.md <<'EOF'\n# Final\ninternal/foo.go\nEOF"},
		{ToolName: "exec_command", Text: "cat <<'EOF' > ../report.md\n# Final\ninternal/foo.go\nEOF"},
		{ToolName: "apply_patch", Text: "*** Begin Patch\n*** Add File: ../report.md\n+# Final\n+internal/foo.go\n*** End Patch"},
		{ToolName: "write_file", Text: `{"path":"../report.md","content":"# Final\ninternal/foo.go"}`},
	} {
		write.Type, write.ToolUseID = "tool_use", "w"
		for _, failed := range []bool{false, true} {
			_, report := extractDocuments([]trace.Turn{{Blocks: []trace.Block{write, {Type: "tool_result", ToolUseID: "w", IsError: failed}}}})
			want := "# Final\ninternal/foo.go"
			if failed {
				want = ""
			}
			if report != want {
				t.Errorf("write %+v failed=%v: %q", write, failed, report)
			}
		}
	}
}

func TestPublicOrderListingBoundary(t *testing.T) {
	for _, tc := range []struct{ command, output, want string }{
		{"cat ../order.md; ls ..", "# Order\n## Acceptance\nKeep internal/foo.go\norder.md\nreport.md\nwt\n", "# Order\n## Acceptance\nKeep internal/foo.go"},
		{"cat ../order.md", "# Order\norder.md\ninternal/foo.go", "# Order\norder.md\ninternal/foo.go"},
	} {
		order, _ := extractDocuments([]trace.Turn{{Blocks: []trace.Block{{Type: "tool_use", ToolUseID: "x", Text: tc.command}, {Type: "tool_result", ToolUseID: "x", Text: tc.output}}}})
		if order != tc.want {
			t.Errorf("%s: got %q want %q", tc.command, order, tc.want)
		}
	}
}
