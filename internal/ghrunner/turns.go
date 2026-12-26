package ghrunner

import "time"

// Tries is how many runners of a version may go in a row without a job that passed,
// before the other version has its turn.
const Tries = 3

// Rest is how long the new version rests.
const Rest = 7 * 24 * time.Hour

// Turns says whether the new runner or the one before gets the next jobs, until a job
// has passed with the new one. It is one rule for everything that can be wrong with a
// version: a runner that is gone without a job that passed is a miss, whatever the
// reason. The version whose turn it is loses it after Tries misses in a row. The new one
// then rests, unless the one before misses as often.
type Turns struct {
	// Rests is until when the one before has the turn. Zero means that the new one has it.
	Rests time.Time `json:"rests,omitzero"`
	// Misses are those of the version whose turn it is; Old says which one that was.
	Misses int  `json:"misses,omitempty"`
	Old    bool `json:"old,omitempty"`
}

// New reports whether the new version has the turn. rest is the longest that it can
// rest: a clock that was set back must not prolong that.
func (t Turns) New(now time.Time, rest time.Duration) bool {
	return !now.Before(t.Rests) || t.Rests.Sub(now) > rest
}

// Gone is told of every runner that is gone, and returns true if the new version is to
// be used by all from now on.
func (t *Turns) Gone(isNew, passed bool, now time.Time, rest time.Duration) (won bool) {
	if isNew && passed {
		return true
	}
	if isNew != t.New(now, rest) {
		return false // the other one's turn, so this says nothing about it
	}
	if passed || t.Old == isNew {
		t.Misses = 0
	}
	if t.Old = !isNew; passed {
		return false
	}
	if t.Misses++; t.Misses >= Tries {
		if t.Misses, t.Rests = 0, (time.Time{}); isNew {
			t.Rests = now.Add(rest)
		}
	}
	return false
}
