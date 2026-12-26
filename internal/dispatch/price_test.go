package dispatch

import (
	"fmt"
	"os"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/RamonEspinosa/homerun/internal/runner"
)

// price is a day of one busy repo beside others that are idle, of which the last one
// sends a job about every 40 minutes. It returns how many jobs the busy one got done,
// and how long the other one waited at most and mostly.
func price(t *testing.T, places, repos int, long, slow time.Duration) (busy int, most, mid time.Duration, back int) {
	synctest.Test(t, func(t *testing.T) {
		h := &day{slow: slow, waits: map[string][]time.Duration{"o/a": jobs(20000, long)}, comes: map[string][]time.Duration{}}
		for i := range repos - 1 {
			h.waits[fmt.Sprintf("o/idle%d", i)] = nil
		}
		last := fmt.Sprintf("o/idle%d", repos-2)
		h.waits[last] = jobs(36, time.Minute)
		for i := range 35 {
			h.comes[last] = append(h.comes[last], 10*time.Minute+time.Duration(i)*40*time.Minute+time.Duration(i*i*37%600)*time.Second)
		}
		began := h.live(t, runner.Size{CPUs: 2 * places, MemoryMB: 3072 * places}, map[string]runner.Size{"": usualSize}, 24*time.Hour)
		var waits []time.Duration
		for i, comes := range h.comes[last] {
			at := 24 * time.Hour
			if i < len(began[last]) {
				at = began[last][i]
			}
			waits = append(waits, at-comes)
		}
		slices.Sort(waits)
		busy, most, mid, back = len(began["o/a"]), waits[len(waits)-1], waits[len(waits)/2], h.back
	})
	return
}

// A place stands empty while it is offered to a repo that has no job. Idle repos must
// cost a busy one little, and still get their next job done soon.
func TestIdleReposCostLittle(t *testing.T) {
	for _, c := range []struct {
		places, repos, least int
		most                 time.Duration
	}{{1, 2, 1050, 5 * time.Minute}, {1, 8, 940, 10 * time.Minute}, {7, 8, 7800, 10 * time.Minute}} {
		busy, most, _, _ := price(t, c.places, c.repos, time.Minute, 0)
		if busy < c.least || most > c.most {
			t.Errorf("%d places, %d repos: %d jobs of the busy one, want %d; the other waited %v", c.places, c.repos, busy, c.least, most)
		}
	}
}

func TestPriceTable(t *testing.T) {
	if os.Getenv("PRICE") == "" {
		t.Skip("prints a table; set PRICE=1")
	}
	for _, slow := range []time.Duration{0, 5 * time.Second} {
		for _, places := range []int{1, 2, 7} {
			for _, repos := range []int{2, 3, 8} {
				for _, long := range []time.Duration{1, 5, 30} {
					busy, most, mid, back := price(t, places, repos, long*time.Minute, slow)
					fmt.Printf("ROW %d %d %d %d %d %.1f %.1f %d\n", slow/time.Second, places, repos, long, busy, most.Minutes(), mid.Minutes(), back)
				}
			}
		}
	}
}
