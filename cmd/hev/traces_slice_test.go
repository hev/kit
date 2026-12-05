package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	tracepkg "github.com/hev/kit/internal/trace"
)

func sliceTurnsFixture(n int) []tracepkg.Turn {
	turns := make([]tracepkg.Turn, n)
	for i := range turns {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		turns[i] = tracepkg.Turn{SessionID: "0c0c0c0c-0000-4000-8000-000000000001", TurnUUID: fmt.Sprintf("t%02d", i+1), Seq: int64(i), Role: role, Harness: "claude_code", Blocks: []tracepkg.Block{{Type: "text", Text: fmt.Sprintf("message number %02d", i+1)}}}
	}
	return turns
}

func turnIDs(turns []tracepkg.Turn) string {
	var ids []string
	for _, t := range turns {
		ids = append(ids, t.TurnUUID)
	}
	return strings.Join(ids, ",")
}

// Rule: --turns keeps exactly the 1-indexed inclusive range and --tail the
// last N turns; nothing outside the slice is kept.
func TestTurnSliceKeeps(t *testing.T) {
	turns := sliceTurnsFixture(6)
	for _, tc := range []struct {
		turns string
		tail  int
		want  string
		note  string
	}{
		{"2..4", 0, "t02,t03,t04", "turns 2..4 of 6"},
		{"..2", 0, "t01,t02", "turns 1..2 of 6"},
		{"5..", 0, "t05,t06", "turns 5..6 of 6"},
		{"3", 0, "t03", "turns 3..3 of 6"},
		{"4..99", 0, "t04,t05,t06", "turns 4..6 of 6"},
		{"", 2, "t05,t06", "last 2 of 6 turns"},
		{"", 50, "t01,t02,t03,t04,t05,t06", "last 6 of 6 turns"},
	} {
		s, err := parseTurnSlice(tc.turns, tc.turns != "", tc.tail, tc.tail != 0)
		if err != nil {
			t.Fatalf("%q/%d: %v", tc.turns, tc.tail, err)
		}
		got, note, err := s.apply(turns)
		if err != nil || turnIDs(got) != tc.want || note != tc.note {
			t.Fatalf("%q/%d: %s %q %v", tc.turns, tc.tail, turnIDs(got), note, err)
		}
	}
	none, _ := parseTurnSlice("", false, 0, false)
	if got, note, _ := none.apply(turns); len(got) != 6 || note != "" {
		t.Fatal("no slice changed the turns")
	}
	if _, _, err := (turnSlice{start: 7}).apply(turns); err == nil || !strings.Contains(err.Error(), "has 6 turns") {
		t.Fatalf("start past the end: %v", err)
	}
}

// Rule: malformed ranges, bounds below 1, start after end, --tail 0 or
// below, and --turns with --tail are refused before any archive is read.
func TestTurnSliceRefuses(t *testing.T) {
	for _, tc := range []struct {
		turns   string
		tail    int
		tailSet bool
		want    string
	}{
		{"0", 0, false, "below 1"},
		{"0..3", 0, false, "below 1"},
		{"..0", 0, false, "below 1"},
		{"-2", 0, false, "below 1"},
		{"5..2", 0, false, "start 5 is after end 2"},
		{"..", 0, false, "no bounds"},
		{"a..b", 0, false, "not a turn number"},
		{"1...3", 0, false, "not a turn number"},
		{"1-3", 0, false, "not a turn number"},
		{"", 0, false, "not a turn number"},
		{"", 0, true, "--tail must be a positive"},
		{"", -1, true, "--tail must be a positive"},
		{"2..3", 2, true, "mutually exclusive"},
	} {
		_, err := parseTurnSlice(tc.turns, tc.turns != "" || !tc.tailSet, tc.tail, tc.tailSet)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%q/%d: %v", tc.turns, tc.tail, err)
		}
	}
	// Through the command: refused with no archive configured at all.
	storageHome(t, "")
	t.Cleanup(func() {
		traceTurns, traceTail = "", 0
		traceCmd.Flags().Lookup("turns").Changed = false
		traceCmd.Flags().Lookup("tail").Changed = false
	})
	_ = traceCmd.Flags().Set("turns", "9..3")
	if err := runTrace(traceCmd, []string{"0c0c"}); err == nil || !strings.Contains(err.Error(), "after end") {
		t.Fatal(err)
	}
	_ = traceCmd.Flags().Set("tail", "4")
	if err := runTrace(traceCmd, []string{"0c0c"}); err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatal(err)
	}
}

// Both outputs carry exactly the slice: the text view names it in the
// header, JSON is the sliced turns.
func TestTurnSliceOutputs(t *testing.T) {
	s, _ := parseTurnSlice("2..3", true, 0, false)
	turns, note, _ := s.apply(sliceTurnsFixture(6))
	var out bytes.Buffer
	if err := showTurnsNote(turns, note, &out); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	if !strings.Contains(text, "turns 2..3 of 6") || !strings.Contains(text, "message number 02") || !strings.Contains(text, "message number 03") {
		t.Fatalf("text:\n%s", text)
	}
	for _, not := range []string{"message number 01", "message number 04"} {
		if strings.Contains(text, not) {
			t.Fatalf("text printed %q", not)
		}
	}
	traceJSON = true
	defer func() { traceJSON = false }()
	out.Reset()
	tail, _ := parseTurnSlice("", false, 1, true)
	turns, note, _ = tail.apply(sliceTurnsFixture(6))
	if err := showTurnsNote(turns, note, &out); err != nil {
		t.Fatal(err)
	}
	var got []tracepkg.Turn
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || turnIDs(got) != "t06" {
		t.Fatalf("json: %v %s", err, out.String())
	}
}
