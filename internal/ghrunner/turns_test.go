package ghrunner

import (
	"fmt"
	"testing"
	"time"
)

// TestAWorkingVersionIsAlwaysReached tries every start and every sequence of outcomes.
// One version is dead: none of its runners ever brings a job that passed, for whatever
// reason. With the other one, each job may pass or not: it can be bad itself, go wrong on
// purpose, be canceled, or pass without a word from GitHub.
func TestAWorkingVersionIsAlwaysReached(t *testing.T) {
	const length, rest = 14, 7 * 24 * time.Hour
	const step = time.Hour // far less than a rest in the whole sequence
	begin := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var starts []Turns
	for misses := range Tries {
		for _, old := range []bool{false, true} {
			for _, rests := range []time.Time{{}, begin.Add(rest), begin.Add(-time.Hour), begin.Add(1000 * rest)} {
				starts = append(starts, Turns{Rests: rests, Misses: misses, Old: old})
			}
		}
	}
	worst := 0
	for _, start := range starts {
		for _, newIsDead := range []bool{false, true} {
			for outcomes := range 1 << length {
				turns, now := start, begin
				inRow, won, since := 0, false, Tries // since: jobs since one passed
				for n := range length {
					now = now.Add(step)
					isNew := won || turns.New(now, rest)
					if isNew == newIsDead {
						inRow++
						worst = max(worst, inRow)
						if inRow == 1 && since < Tries {
							t.Fatalf("%+v, new is dead: %v, %b: job %d got the dead version %d jobs after one had passed with the other", start, newIsDead, outcomes, n, since)
						}
						if inRow > Tries {
							t.Fatalf("%+v, new is dead: %v, %b: %d jobs in a row got the dead version", start, newIsDead, outcomes, inRow)
						}
						turns.Gone(isNew, false, now, rest)
						continue
					}
					inRow = 0
					ok := outcomes>>n&1 == 1
					if won {
						continue
					}
					if won = turns.Gone(isNew, ok, now, rest); won && newIsDead {
						t.Fatal("the dead version won")
					}
					if since++; ok {
						since = 0
					}
				}
			}
		}
	}
	if worst != Tries {
		t.Errorf("the bound is %d, not %d", worst, Tries)
	}
}

func TestTurns(t *testing.T) {
	const rest = 7 * 24 * time.Hour
	begin := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for name, c := range map[string]struct{ events, want string }{
		// Each letter is a runner that is gone: + passed, - did not, w: a week goes by.
		"both dead":                    {"---------", "nnnooonnn"},
		"the new one is dead":          {"---+++++", "nnnooooo"},
		"and is tried again":           {"---++w---+", "nnnoo nnno"},
		"single failures with the old": {"---+--+--+-", "nnnoooooooo"},
		"the old one dies later":       {"---++---+", "nnnooooon"},
		"the new one works":            {"--+", "nnn"},
		"a repo that fails with both":  {"---" + "---" + "--+", "nnnooonnn"},
		"misses do not outlast a week": {"---+--w--", "nnnooo nn"},
	} {
		var turns Turns
		now, got := begin, ""
		for _, e := range c.events {
			if now = now.Add(time.Minute); e == 'w' {
				now = now.Add(rest)
				got += " "
				continue
			}
			isNew := turns.New(now, rest)
			got += map[bool]string{true: "n", false: "o"}[isNew]
			turns.Gone(isNew, e == '+', now, rest)
		}
		if got != c.want {
			t.Errorf("%s: %s gave %q, not %q", name, c.events, got, c.want)
		}
	}
	// What the other version's runners do meanwhile says nothing.
	var turns Turns
	for range 10 {
		turns.Gone(false, false, begin, rest)
		turns.Gone(false, true, begin, rest)
	}
	if fmt.Sprint(turns) != fmt.Sprint(Turns{}) {
		t.Errorf("%+v", turns)
	}
	turns.Rests = begin.Add(rest)
	if !turns.Gone(true, true, begin, rest) {
		t.Error("a late success of the new one does not count")
	}
}
