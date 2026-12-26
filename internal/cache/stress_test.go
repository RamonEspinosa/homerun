//go:build linux

package cache

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// A VM must see the same base from its start to its end, whatever other jobs,
// evictions and resets do meanwhile. And a cache is always the work of whole
// jobs: every job here writes its mark to the same three blocks.
func TestBasesNeverChangeUnderAVM(t *testing.T) {
	root := t.TempDir()
	w := open(t, root, func(o *Options) { o.DiskMB, o.LimitMB = 1, 5 }) // so small that caches are evicted
	marks := []int64{0, 7, 200}
	read := func(path string) (string, []byte) {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Error(err)
			return "", nil
		}
		first := string(bytes.TrimRight(raw[:testChunk], "\x00"))
		for _, m := range marks {
			if got := string(bytes.TrimRight(raw[m*testChunk:(m+1)*testChunk], "\x00")); got != first {
				t.Errorf("%s mixes %q and %q", path, first, got)
			}
		}
		return first, raw
	}
	var all sync.WaitGroup
	var overlays, warm int
	var mu sync.Mutex
	for worker := range 8 {
		all.Go(func() {
			random := rand.New(rand.NewPCG(uint64(worker), 1))
			for i := range 40 {
				name := fmt.Sprintf("vm-%d-%d", worker, i)
				j := job("o/r", fmt.Sprint("job", random.IntN(3)))
				dir := filepath.Join(root, name)
				if err := errors.Join(os.Mkdir(dir, 0o700), w.Placeholders(dir)); err != nil {
					t.Error(err)
					return
				}
				d, err := w.Attach(context.Background(), name, "o/r", dir, j)
				if err != nil {
					t.Error(err)
					return
				}
				var before []byte
				if d.BaseSize > 0 {
					var mark string
					mark, before = read(filepath.Join(dir, BaseFile))
					mu.Lock()
					overlays++
					if mark != "" {
						warm++
					}
					mu.Unlock()
				}
				time.Sleep(time.Duration(random.IntN(30)) * time.Millisecond)
				disk := make([]byte, d.Size)
				changes := map[int64]string{}
				for _, m := range marks {
					changes[m] = name
					copy(disk[m*testChunk:], name)
				}
				if d.BaseSize > 0 {
					disk = snapshot(d.Size, changes)
				}
				if err := os.WriteFile(filepath.Join(dir, DiskFile), disk, 0o600); err != nil {
					t.Error(err)
				}
				switch random.IntN(40) {
				case 0:
					if err := w.Reset("o/r"); err != nil {
						t.Error(err)
					}
				case 1:
					w.evict()
				case 2, 3, 4, 5, 6:
					j.Result = "failed"
				}
				if before != nil {
					if _, after := read(filepath.Join(dir, BaseFile)); !bytes.Equal(before, after) {
						t.Error("a base changed under a VM")
					}
				}
				if random.IntN(2) == 0 {
					w.JobEnded(name, j)
				}
				if err := w.Collect(name, dir, random.IntN(5) > 0); err != nil {
					t.Error(err)
				}
				w.JobEnded(name, j)
				_ = os.RemoveAll(dir)
			}
		})
	}
	all.Wait()
	w.idle()
	for _, key := range w.keys("*") {
		read(w.file(key, ".img"))
	}
	if left, _ := filepath.Glob(w.dir("ended", "*")); len(left) > 0 || len(w.leases) > 0 {
		t.Error("left behind", left, w.leases)
	}
	if overlays < 50 || warm < 50 {
		t.Errorf("only %d jobs had a base, %d of them warm: this proves little", overlays, warm)
	}
	t.Logf("%d of 320 jobs had a base", overlays)
}

// Deleting a cache that a VM reads must not pull the disk away from it.
func TestClearingLeavesRunningVMsAlone(t *testing.T) {
	w := open(t, t.TempDir(), nil)
	j, other := job("o/r", "check"), job("o/s", "check")
	w.run("a", j, 1, "poison")
	w.run("s", other, 1, "good")
	dir, d := w.attach("b", j)
	base := filepath.Join(dir, BaseFile)
	before, err := os.ReadFile(base)
	must(t, err)
	if info, _ := os.Stat(base); info.Mode().Perm() != 0o644 {
		t.Error("the VM's user could write to the base")
	}
	if !Found(w.o.Dir, "O/r") || !Found(w.o.Dir, "") || Found(w.o.Dir, "o/ap") {
		t.Error("cannot tell which repos have a cache")
	}
	if done, err := Clear(w.o.Dir, "O/r"); err != nil || !done {
		t.Fatal(done, err)
	}
	if !Found(w.o.Dir, "o/r") {
		t.Error("forgot the job that still runs")
	}
	if after, err := os.ReadFile(base); err != nil || !bytes.Equal(before, after) {
		t.Error("the VM lost its base", err)
	}
	w.has(j, 1, "")
	w.has(other, 1, "good")
	w.write(dir, d, 2, "poison")
	w.end("b", dir, j)
	w.has(j, 1, "") // the job that started from it brings nothing back
	if Found(w.o.Dir, "o/r") {
		t.Error("something is left")
	}
	if done, err := Clear(w.o.Dir, ""); err != nil || !done {
		t.Fatal(done, err)
	}
	w.has(other, 1, "")
	// Without a service, the wish waits for the next one.
	w.run("c", j, 1, "poison")
	w.Close()
	if done, err := Clear(w.o.Dir, ""); err != nil || done {
		t.Error("claims to be done", done, err)
	}
	w = open(t, w.root, nil)
	w.has(j, 1, "")
}

// Whenever the wish to clear comes while a job's first cache is being kept, that
// cache is gone afterwards.
func TestClearingBeatsSaving(t *testing.T) {
	w := open(t, t.TempDir(), nil)
	j := job("o/r", "check")
	for i := range 300 {
		name := fmt.Sprint("vm", i)
		dir, d := w.attach(name, j)
		w.write(dir, d, 1, "poison")
		must(t, w.Collect(name, dir, true))
		w.JobEnded(name, j)
		time.Sleep(time.Duration(i) * time.Microsecond)
		must(t, w.Reset("o/r"))
		w.idle()
		if w.has(j, 1, ""); t.Failed() {
			t.Fatal("round", i)
		}
	}
}

// The size of a disk is fixed when it is handed out. A process that broke out of
// its VM could still make the file longer.
func TestAGrownDiskIsRefused(t *testing.T) {
	both(t, func(t *testing.T, w *world) {
		j := job("o/r", "check")
		for i, size := range []int64{1, -4096} {
			for round := range 2 {
				name := fmt.Sprint(i, round)
				dir, d := w.attach(name, j)
				w.write(dir, d, 1, "bad")
				must(t, os.Truncate(filepath.Join(dir, DiskFile), d.Size+size))
				if err := w.Collect(name, dir, true); err == nil {
					t.Error("accepted")
				}
				w.JobEnded(name, j)
				w.idle()
				if round == 0 && i == 0 {
					w.has(j, 1, "")
					w.run("good", j, 1, "good")
				}
				w.has(j, 1, "good")
			}
		}
	})
}

// Whatever a VM writes into its changes, the base stays within its size.
func TestRandomChangesNeverEscape(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	const base = 64 * testChunk
	for range 20000 {
		raw := snapshot(base, map[int64]string{3: "x", 4: "y"})
		for range 1 + random.IntN(6) {
			at := random.IntN(testChunk + 64)
			if random.IntN(2) == 0 {
				at = random.IntN(16)
			}
			raw[at] = byte(random.Uint32())
		}
		var total int64
		_ = walk(bytes.NewReader(raw), int64(len(raw)), base, func(to, from, n int64) error {
			if total += n; to < 0 || from < 0 || n <= 0 || to+n > base || from+n > int64(len(raw)) || total > base {
				t.Fatal("outside", to, from, n, binary.LittleEndian.Uint32(raw[12:]))
			}
			return nil
		})
	}
}
