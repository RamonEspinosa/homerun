//go:build linux

package cache

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RamonEspinosa/homerun/internal/config"
)

// fill makes a job rewrite n blocks from a block on, and end.
func (w *world) fill(name string, result string, from, n int64) Disk {
	w.t.Helper()
	j := job("o/r", "check")
	dir, d := w.attach(name, j)
	file := filepath.Join(dir, DiskFile)
	if d.BaseSize > 0 {
		changes := map[int64]string{}
		for b := from; b < from+n; b++ {
			changes[b] = name
		}
		must(w.t, os.WriteFile(file, snapshot(d.Size, changes), 0o600))
	} else {
		f, err := os.OpenFile(file, os.O_WRONLY, 0)
		must(w.t, err)
		for b := from; b < from+n; b++ {
			_, e := f.WriteAt([]byte(name), b*testChunk)
			err = errors.Join(err, e)
		}
		must(w.t, errors.Join(err, f.Close()))
	}
	j.Result = result
	w.end(name, dir, j)
	return d
}

func small(o *Options) { o.DiskMB, o.MaxMB = 8, 2 } // 2 MB are 512 blocks

// However much is kept, a job must have as much room as without a cache.
func TestAJobHasNoLessRoomBecauseOfItsCache(t *testing.T) {
	const room = 16 << 10
	dir := t.TempDir()
	limit, most, size, err := Sizes(dir, room)
	must(t, err)
	// ext4 needs about 1/60 of a disk for itself.
	if left := size - size/60 - most; left < room-room/60 || most > limit {
		t.Fatalf("a job has %d MB beside a full cache of %d MB", left, most)
	}
	w := open(t, dir, func(o *Options) { o.LimitMB, o.MaxMB, o.DiskMB = limit, most, size })
	j := job("o/r", "check")
	block := int64(size-1) << 20 / testChunk // the disk's last MB, however large this machine's own disk is
	if d := w.run("a", j, block, "far"); d.Size != int64(size)<<20 {
		t.Errorf("the disk has %d bytes", d.Size)
	}
	_, d := w.attach("b", j)
	if d.BaseSize != int64(size)<<20 || d.Size <= d.BaseSize {
		t.Errorf("the second job got %+v", d)
	}
	f, err := os.Open(w.file(keyOf(j), ".img"))
	must(t, err)
	defer f.Close()
	got := make([]byte, 3)
	if _, err := f.ReadAt(got, block*testChunk); err != nil || string(got) != "far" {
		t.Errorf("kept %q, %v", got, err)
	}
	if have, _ := look(f.Name()); have.used > 1<<20 {
		t.Errorf("an empty disk takes %d bytes", have.used)
	}
}

func TestACacheThatOutgrowsItsLimitIsRenewed(t *testing.T) {
	both(t, func(t *testing.T, w *world) {
		w.o.DiskMB, w.o.MaxMB = 8, 2
		j := job("o/r", "check")
		w.fill("one", "succeeded", 0, 300)
		w.fill("again", "succeeded", 0, 300) // the same blocks: it does not grow
		w.has(j, 5, "again")
		if len(w.Refused()) != 0 {
			t.Error(w.Refused())
		}
		w.fill("large", "succeeded", 300, 300)
		w.has(j, 5, "again") // the last good one stays
		w.has(j, 400, "")
		if r := w.Refused(); len(r) != 1 || !strings.Contains(r[0], `o/r, job "check"`) || !strings.Contains(r[0], "last one that fitted") {
			t.Errorf("status: %q", r)
		}
		// A pull request goes on with it.
		pr := j
		pr.Event, pr.Workflow = "pull_request", "o/r/.github/workflows/ci.yml@refs/pull/1/merge"
		dir, d := w.attach("pr", pr)
		if raw, _ := os.ReadFile(filepath.Join(dir, DiskFile)); d.BaseSize == 0 && !strings.Contains(string(raw), "again") {
			t.Error("a pull request lost the cache")
		}
		must(t, w.Collect("pr", dir, false))
		w.idle()
		blank := func(name, result string, n int64, want bool) {
			t.Helper()
			before, _ := look(w.file(keyOf(j), ".img"))
			dir, d := w.attach(name, j)
			f, _ := look(filepath.Join(dir, DiskFile))
			if got := d.BaseSize == 0 && f.used == 0; got != want {
				t.Errorf("%s starts from nothing: %v", name, got)
			}
			must(t, w.Collect(name, dir, false))
			w.idle()
			if after, _ := look(w.file(keyOf(j), ".img")); after.ino != before.ino {
				t.Error("the old cache is gone")
			}
		}
		blank("fails", "failed", 0, true)
		blank("next", "failed", 0, false) // not every try is slow
		w.fill("large", "succeeded", 300, 300)
		w.fill("fresh", "succeeded", 0, 100)
		if w.has(j, 5, "fresh"); len(w.Refused()) != 0 {
			t.Error("still refused", w.Refused())
		}
		w.has(j, 200, "")
	})
}

func TestAJobThatNeverFitsKeepsItsLastCache(t *testing.T) {
	w := open(t, t.TempDir(), small)
	j := job("o/r", "check")
	if w.fill("huge", "succeeded", 0, 600); exists(w.file(keyOf(j), ".img")) {
		t.Fatal("kept more than allowed")
	}
	if r := w.Refused(); len(r) != 1 || !strings.Contains(r[0], "without one") {
		t.Errorf("status: %q", r)
	}
	// It is remembered across a restart, and forgotten once something fits.
	w.Close()
	if w = open(t, w.root, small); len(w.Refused()) != 1 {
		t.Error("a restart forgot it")
	}
	w.fill("good", "succeeded", 0, 100)
	if w.has(j, 5, "good"); len(w.Refused()) != 0 {
		t.Error(w.Refused())
	}
	w.fill("large", "succeeded", 100, 600)
	if d := w.fill("huge", "succeeded", 0, 600); d.BaseSize != 0 {
		t.Error("the cache was not renewed")
	}
	for range 3 {
		if d := w.fill("huge", "succeeded", 0, 600); d.BaseSize == 0 {
			t.Error("starting from nothing did not help, but is tried again")
		}
	}
	w.has(j, 5, "good")
	r, err := w.refusal(keyOf(j)) // a week later
	must(t, err)
	r.Tried = r.Tried.Add(-renewEvery)
	must(t, config.WriteJSON(w.file(keyOf(j), ".full"), r))
	if d := w.fill("huge", "succeeded", 0, 600); d.BaseSize != 0 {
		t.Error("never tried again")
	}
	must(t, w.Reset("o/r"))
	if len(w.Refused()) != 0 {
		t.Error("clearing left", w.Refused())
	}
}

// Caches of earlier versions had small disks, on which jobs ran out of space.
func TestAnOldSmallDiskIsNotUsed(t *testing.T) {
	w := open(t, t.TempDir(), func(o *Options) { o.DiskMB = 2 })
	j := job("o/r", "check")
	w.run("a", j, 1, "old")
	dir, d := w.attach("running", j)
	w.Close()
	w = open(t, w.root, small)
	if exists(w.file(keyOf(j), ".img")) {
		t.Error("it still takes space")
	}
	if d := w.run("b", j, 2, "new"); d.BaseSize != 0 || d.Size != 8<<20 {
		t.Errorf("the job got %+v", d)
	}
	w.write(dir, d, 3, "late") // the job that ran during the update
	w.end("running", dir, j)
	w.has(j, 1, "")
	w.has(j, 2, "new")
	w.has(j, 3, "")
}

func TestOnlyCachesThatNoVMReadsCanMakeRoom(t *testing.T) {
	w := open(t, t.TempDir(), nil)
	j := job("o/r", "check")
	w.fill("a", "succeeded", 0, 600)
	if n := w.Evictable(); n != 2 {
		t.Errorf("%d MB", n)
	}
	w.attach("b", j)
	if n := w.Evictable(); n != 0 {
		t.Errorf("%d MB while a VM reads it", n)
	}
}

// What an ended job left can be as large as its whole disk. It must not take the
// room of the next job, nor cost other jobs their caches.
func TestWhatAJobLeftMakesRoomToo(t *testing.T) {
	w := open(t, t.TempDir(), small)
	j, other := job("o/r", "check"), job("o/r", "other")
	w.run("other", other, 1, "good")
	w.fill("a", "succeeded", 0, 300)
	leave := func(name string, n int64) { // the VM ended, and GitHub has not said how the job did
		dir, d := w.attach(name, j)
		changes := map[int64]string{}
		for b := range n {
			changes[b] = name
		}
		must(t, os.WriteFile(filepath.Join(dir, DiskFile), snapshot(d.Size, changes), 0o600))
		must(t, w.Collect(name, dir, true))
		must(t, os.RemoveAll(dir))
	}
	left := func() int { found, _ := filepath.Glob(w.dir("ended", "*")); return len(found) }
	short := func(until func() bool) { // the machine's disk is full until then
		w.freeMB = func(string) (int, error) {
			if until() {
				return 10000, nil
			}
			return 0, nil
		}
	}
	before := w.Evictable()
	leave("huge", 900)
	if n := w.Evictable(); n < before+3 {
		t.Errorf("%d MB, and %d MB before", n, before)
	}
	short(func() bool { return left() == 0 })
	must(t, w.Trim(1))
	w.has(other, 1, "good")
	w.has(j, 5, "a")
	w.JobEnded("huge", j) // too late
	w.idle()
	w.has(j, 5, "a")
	if !exists(w.file(keyOf(j), ".img")) {
		t.Error("the last good cache is gone")
	}

	// Changes that fit go only after everything else, but before a job does.
	w.freeMB = func(string) (int, error) { return 10000, nil }
	w.attach("reads", j) // so that they have to wait
	leave("next", 10)
	w.JobEnded("next", j)
	w.idle()
	next := w.file(keyOf(j), ".next")
	if !exists(next) {
		t.Fatal("the test proves nothing")
	}
	short(func() bool { return !exists(next) })
	must(t, w.Trim(1))
	w.has(j, 5, "a")
	if exists(w.file(keyOf(other), ".img")) {
		t.Error("they went before an unused cache")
	}
}
