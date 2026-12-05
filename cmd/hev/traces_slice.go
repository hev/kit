package main

import (
	"fmt"
	"strconv"
	"strings"

	tracepkg "github.com/hev/kit/internal/trace"
)

// turnSlice is traces show --turns or --tail: a 1-indexed inclusive range
// (end 0 means through the last turn), or the last tail turns.
type turnSlice struct {
	start, end int
	tail       int
}

func (s turnSlice) set() bool { return s.start > 0 || s.tail > 0 }

// parseTurnSlice validates --turns (10..25, ..20, 50.. or 12) and --tail.
func parseTurnSlice(turns string, turnsSet bool, tail int, tailSet bool) (turnSlice, error) {
	if turnsSet && tailSet {
		return turnSlice{}, fmt.Errorf("--turns and --tail are mutually exclusive")
	}
	if tailSet {
		if tail <= 0 {
			return turnSlice{}, fmt.Errorf("--tail must be a positive number of turns, got %d", tail)
		}
		return turnSlice{tail: tail}, nil
	}
	if !turnsSet {
		return turnSlice{}, nil
	}
	bad := func(why string) (turnSlice, error) {
		return turnSlice{}, fmt.Errorf("--turns %q: %s; use START..END, ..END, START.. or N (turns are numbered from 1)", turns, why)
	}
	bound := func(s string) (int, error) {
		n, err := strconv.Atoi(s)
		if err != nil {
			return 0, fmt.Errorf("%q is not a turn number", s)
		}
		if n < 1 {
			return 0, fmt.Errorf("turn %d is below 1", n)
		}
		return n, nil
	}
	spec := strings.TrimSpace(turns)
	from, to, isRange := strings.Cut(spec, "..")
	if !isRange {
		n, err := bound(spec)
		if err != nil {
			return bad(err.Error())
		}
		return turnSlice{start: n, end: n}, nil
	}
	if from == "" && to == "" {
		return bad("the range has no bounds")
	}
	s := turnSlice{start: 1}
	var err error
	if from != "" {
		if s.start, err = bound(from); err != nil {
			return bad(err.Error())
		}
	}
	if to != "" {
		if s.end, err = bound(to); err != nil {
			return bad(err.Error())
		}
		if s.start > s.end {
			return bad(fmt.Sprintf("start %d is after end %d", s.start, s.end))
		}
	}
	return s, nil
}

// apply cuts turns to the slice and returns a note naming what was kept,
// such as "turns 10..25 of 80". A start past the last turn is an error.
func (s turnSlice) apply(turns []tracepkg.Turn) ([]tracepkg.Turn, string, error) {
	n := len(turns)
	if !s.set() {
		return turns, "", nil
	}
	if s.tail > 0 {
		from := max(n-s.tail, 0)
		return turns[from:], fmt.Sprintf("last %d of %d turns", n-from, n), nil
	}
	if s.start > n {
		return nil, "", fmt.Errorf("--turns starts at turn %d, but the trace has %d turns", s.start, n)
	}
	end := s.end
	if end == 0 || end > n {
		end = n
	}
	return turns[s.start-1 : end], fmt.Sprintf("turns %d..%d of %d", s.start, end, n), nil
}
