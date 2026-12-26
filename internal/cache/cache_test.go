//go:build linux

package cache

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/githubapi"
	"github.com/RamonEspinosa/homerun/internal/runner"
)

const testChunk = 4096

// snapshot writes a changes file the way the kernel lays it out.
func snapshot(size int64, changes map[int64]string) []byte {
	le := binary.LittleEndian
	out := make([]byte, size)
	for i, v := range []uint32{changesMagic, 1, changesVersion, testChunk / sector} {
		le.PutUint32(out[4*i:], v)
	}
	table, i, next := int64(1), int64(0), int64(2)
	for old, text := range changes {
		if i == testChunk/16 { // this table is full; the next follows its data
			table, i = next, 0
			next++
		}
		le.PutUint64(out[table*testChunk+16*i:], uint64(old))
		le.PutUint64(out[table*testChunk+16*i+8:], uint64(next))
		copy(out[next*testChunk:], text)
		i++
		next++
	}
	return out
}

func TestWalkCopiesWhatTheKernelRecorded(t *testing.T) {
	dir := t.TempDir()
	want := bytes.Repeat([]byte("base"), 700*testChunk/4)
	base := filepath.Join(dir, "base")
	must(t, os.WriteFile(base, want, 0o600))
	changes := map[int64]string{}
	for i := range int64(600) { // more than two tables
		changes[i] = "changed " + time.Duration(i).String()
	}
	size := int64(700 * testChunk)
	raw := snapshot(size, changes)
	file := filepath.Join(dir, "changes")
	must(t, os.WriteFile(file, raw, 0o600))
	for old, text := range changes {
		block := make([]byte, testChunk)
		copy(block, text)
		copy(want[old*testChunk:], block)
	}
	in, _ := os.Open(file)
	out, _ := os.OpenFile(base, os.O_RDWR, 0)
	defer in.Close()
	defer out.Close()
	total, err := measure(in, size)
	if err != nil || total != 600*testChunk {
		t.Fatal(total, err)
	}
	for range 2 { // repeating it changes nothing
		must(t, apply(in, out))
		if got, _ := os.ReadFile(base); !bytes.Equal(got, want) {
			t.Fatal("the disk is wrong")
		}
	}
}

func TestWalkRefusesHostileFiles(t *testing.T) {
	const base = 64 * testChunk
	le := binary.LittleEndian
	for name, spoil := range map[string]func(b []byte) []byte{
		"no header":             func(b []byte) []byte { b[0] = 0; return b },
		"other version":         func(b []byte) []byte { b[8] = 2; return b },
		"given up":              func(b []byte) []byte { b[4] = 0; return b },
		"zero block size":       func(b []byte) []byte { b[12] = 0; return b },
		"odd block size":        func(b []byte) []byte { b[12] = 9; return b },
		"huge block size":       func(b []byte) []byte { le.PutUint32(b[12:], 1<<31); return b },
		"target after the disk": func(b []byte) []byte { le.PutUint64(b[testChunk:], 64); return b },
		"target overflows":      func(b []byte) []byte { le.PutUint64(b[testChunk:], 1<<63); return b },
		"source after the file": func(b []byte) []byte { le.PutUint64(b[testChunk+8:], 64); return b },
		"source overflows":      func(b []byte) []byte { le.PutUint64(b[testChunk+8:], 1<<62); return b },
		"cut off":               func(b []byte) []byte { return b[:testChunk+100] },
		"empty":                 func([]byte) []byte { return nil },
		"no end": func(b []byte) []byte {
			for i := testChunk; i < len(b); i += 8 {
				le.PutUint64(b[i:], 1)
			}
			return b
		},
	} {
		raw := spoil(snapshot(base, map[int64]string{3: "x"}))
		if err := walk(bytes.NewReader(raw), int64(len(raw)), base, func(_, _, _ int64) error { return nil }); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// GitHub's answers for a good job. Each case below spoils one thing.
type github struct {
	branch string
	run    githubapi.Run
	err    error
}

func (g *github) DefaultBranch(context.Context, string) (string, error) { return g.branch, g.err }
func (g *github) Run(context.Context, string, int64) (githubapi.Run, error) {
	return g.run, g.err
}

func job(repo, name string) runner.Job {
	return runner.Job{Result: "succeeded", Repo: repo, Workflow: repo + "/.github/workflows/ci.yml@refs/heads/main", Name: name, Event: "push", Run: 7}
}

func TestOnlyTheDefaultBranchIsTrusted(t *testing.T) {
	check := func(change func(*runner.Job, *github)) error {
		j, g := job("o/r", "check"), &github{branch: "main"}
		g.run = githubapi.Run{ID: 7, Event: "push", Path: ".github/workflows/ci.yml", HeadBranch: "main"}
		g.run.HeadRepository.FullName = "o/r"
		change(&j, g)
		return Trusted(context.Background(), g, j)
	}
	must(t, check(func(*runner.Job, *github) {}))
	must(t, check(func(_ *runner.Job, g *github) { g.run.Path += "@main" }))
	for name, change := range map[string]func(*runner.Job, *github){
		"failed":           func(j *runner.Job, _ *github) { j.Result = "failed" },
		"no result":        func(j *runner.Job, _ *github) { j.Result = "" },
		"pull request":     func(j *runner.Job, g *github) { j.Event, g.run.Event = "pull_request", "pull_request" },
		"with secrets":     func(j *runner.Job, g *github) { j.Event, g.run.Event = "pull_request_target", "pull_request_target" },
		"other event":      func(_ *runner.Job, g *github) { g.run.Event = "pull_request" },
		"other branch":     func(j *runner.Job, _ *github) { j.Workflow = strings.Replace(j.Workflow, "main", "x", 1) },
		"tag named main":   func(j *runner.Job, _ *github) { j.Workflow = strings.Replace(j.Workflow, "heads", "tags", 1) },
		"called from else": func(_ *runner.Job, g *github) { g.run.HeadBranch = "x" },
		"reusable":         func(j *runner.Job, _ *github) { j.Workflow = strings.Replace(j.Workflow, "ci.yml", "shared.yml", 1) },
		"other repo's":     func(j *runner.Job, _ *github) { j.Workflow = "p/q/.github/workflows/ci.yml@refs/heads/main" },
		"fork":             func(_ *runner.Job, g *github) { g.run.HeadRepository.FullName = "p/r" },
		"no branch known":  func(_ *runner.Job, g *github) { g.branch = "" },
		"tag calls itself": func(_ *runner.Job, g *github) {
			must(t, json.Unmarshal([]byte(`{"referenced_workflows":[{"path":"o/r/.github/workflows/ci.yml@main"}]}`), &g.run))
		},
		"other run": func(_ *runner.Job, g *github) { g.run.ID = 8 },
	} {
		if err := check(change); !errors.Is(err, errUntrusted) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := check(func(_ *runner.Job, g *github) { g.err = io.EOF }); err == nil || errors.Is(err, errUntrusted) {
		t.Errorf("no answer from GitHub: %v", err)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type world struct {
	*Store
	t    *testing.T
	root string
	free int
}

func options(root string) Options {
	return Options{Dir: filepath.Join(root, "cache"), LimitMB: 100, DiskMB: 4, KeepDiskMB: 3000, Log: slog.New(slog.DiscardHandler),
		Trusted: func(_ context.Context, j runner.Job) error {
			if j.Result != "succeeded" || mayUpdate(j) != nil {
				return errUntrusted
			}
			return nil
		}}
}

func open(t *testing.T, root string, change func(*Options)) *world {
	t.Helper()
	o := options(root)
	if change != nil {
		change(&o)
	}
	w := &world{Store: create(o), t: t, root: root, free: 10000}
	w.clone = func(string, string) error { return errors.ErrUnsupported } // as on ext4
	w.freeMB = func(string) (int, error) { return w.free, nil }
	w.retry = time.Millisecond
	must(t, w.Store.open())
	t.Cleanup(w.Close)
	return w
}

func (w *world) vm(name string) string {
	dir := filepath.Join(w.root, name)
	must(w.t, os.Mkdir(dir, 0o700))
	must(w.t, w.Placeholders(dir))
	return dir
}

func (w *world) attach(name string, j runner.Job) (string, Disk) {
	w.t.Helper()
	dir := w.vm(name)
	d, err := w.Attach(context.Background(), name, j.Repo, dir, j)
	must(w.t, err)
	if f, err := look(filepath.Join(dir, DiskFile)); err != nil || f.size != d.Size {
		w.t.Fatal("the disk's size is not what the VM is told", f, err)
	}
	return dir, d
}

// write does what a VM does with its disks: put text at a block of the disk.
func (w *world) write(dir string, d Disk, block int64, text string) {
	w.t.Helper()
	if d.BaseSize > 0 {
		must(w.t, os.WriteFile(filepath.Join(dir, DiskFile), snapshot(d.Size, map[int64]string{block: text}), 0o600))
		return
	}
	f, err := os.OpenFile(filepath.Join(dir, DiskFile), os.O_WRONLY, 0)
	must(w.t, err)
	_, err = f.WriteAt([]byte(text), block*testChunk)
	must(w.t, errors.Join(err, f.Close()))
}

func (w *world) end(name, dir string, j runner.Job) {
	w.t.Helper()
	must(w.t, w.Collect(name, dir, true))
	must(w.t, os.RemoveAll(dir))
	w.JobEnded(name, j)
	w.idle()
}

// idle waits until every ended job was dealt with.
func (w *world) idle() {
	w.t.Helper()
	for range 500 {
		w.mu.Lock()
		n := len(w.busy)
		for _, l := range w.leases {
			if l.collected && l.result != nil {
				n++
			}
		}
		w.mu.Unlock()
		if n == 0 && w.pending.Load() == 0 && w.saving.TryLock() {
			w.saving.Unlock()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	w.t.Fatal("still busy")
}

// run is one whole job that writes text to a block.
func (w *world) run(name string, j runner.Job, block int64, text string) Disk {
	w.t.Helper()
	dir, d := w.attach(name, j)
	w.write(dir, d, block, text)
	w.end(name, dir, j)
	return d
}

func (w *world) has(j runner.Job, block int64, want string) {
	w.t.Helper()
	raw, err := os.ReadFile(w.file(keyOf(j), ".img"))
	if want == "" && errors.Is(err, os.ErrNotExist) {
		return
	}
	must(w.t, err)
	got := string(bytes.TrimRight(raw[block*testChunk:(block+1)*testChunk], "\x00"))
	if got != want {
		w.t.Errorf("block %d has %q, not %q", block, got, want)
	}
}

func both(t *testing.T, f func(t *testing.T, w *world)) {
	t.Run("overlay", func(t *testing.T) { f(t, open(t, t.TempDir(), nil)) })
	t.Run("reflink", func(t *testing.T) {
		w := open(t, t.TempDir(), nil)
		w.clone = func(from, to string) error { // a real copy behaves the same, if it has the same holes
			raw, err := os.ReadFile(from)
			if err != nil {
				return err
			}
			f, err := os.Create(to)
			if err != nil {
				return err
			}
			err = f.Truncate(int64(len(raw)))
			for at := 0; at < len(raw); at += testChunk {
				if part := raw[at:min(at+testChunk, len(raw))]; bytes.Count(part, []byte{0}) < len(part) {
					_, e := f.WriteAt(part, int64(at))
					err = errors.Join(err, e)
				}
			}
			return errors.Join(err, f.Close())
		}
		f(t, w)
	})
}

func TestSecondRunStartsWithTheFirstOnesDisk(t *testing.T) {
	both(t, func(t *testing.T, w *world) {
		j := job("o/r", "check")
		if d := w.run("a", j, 1, "one"); d.BaseSize != 0 || d.Size != 4<<20 {
			t.Errorf("the first disk: %+v", d)
		}
		w.has(j, 1, "one")
		w.run("b", j, 2, "two")
		w.has(j, 1, "one")
		w.has(j, 2, "two")
		if left, _ := filepath.Glob(w.dir("ended", "*")); len(left) > 0 {
			t.Error("left behind", left)
		}
		if left, _ := filepath.Glob(w.dir("jobs", "*")); len(left) > 0 {
			t.Error("left behind", left)
		}
	})
}

func TestOthersReadButNeverChange(t *testing.T) {
	both(t, func(t *testing.T, w *world) {
		main := job("o/r", "check")
		w.run("a", main, 1, "one")
		pr := main
		pr.Event, pr.Workflow = "pull_request", "o/r/.github/workflows/ci.yml@refs/pull/1/merge"
		failed := main
		failed.Result = "failed"
		for name, j := range map[string]runner.Job{"pr": pr, "failed": failed} {
			w.run(name, j, 1, "evil")
			w.has(main, 1, "one")
		}
		// A job without a cache of its own may read the repo's latest.
		lint := pr
		lint.Name = "lint"
		dir, d := w.attach("lint", lint)
		if w.leases["lint"].Base != keyOf(main) {
			t.Error("it did not get the repo's latest disk")
		}
		w.write(dir, d, 1, "evil")
		// Even GitHub calling it trusted later must not save a borrowed disk.
		lint.Event, lint.Workflow = main.Event, main.Workflow
		w.end("lint", dir, lint)
		w.has(main, 1, "one")
		w.has(lint, 1, "")
	})
}

func TestReposAndJobsAreSeparate(t *testing.T) {
	both(t, func(t *testing.T, w *world) {
		check := job("o/r", "check")
		w.run("a", check, 1, "one")
		for i, c := range []struct {
			repo, name, event string
			base              string // of the disk it starts with
		}{
			{"o/s", "check", "pull_request", ""}, // never another repo's
			{"o/s", "check", "push", ""},
			{"o/r", "image", "pull_request", keyOf(check)},
			{"o/r", "image", "push", ""}, // it will fill one of its own
			{"o/s", "lint", "pull_request", keyOf(job("o/s", "check"))},
		} {
			j, name := job(c.repo, c.name), fmt.Sprint("vm", i)
			j.Event = c.event
			dir, d := w.attach(name, j)
			if got := w.leases[name].Base; got != c.base {
				t.Errorf("%v started with %q", c, got)
			}
			w.write(dir, d, 1, "other")
			w.end(name, dir, j)
			w.has(check, 1, "one")
		}
		if keyOf(job("O/R", "check"))[:33] != keyOf(job("o/r", "check"))[:33] {
			t.Error("GitHub ignores case in names")
		}
	})
}

// Such a job can never save a cache, so without the repo's latest one it would
// start with nothing every time.
func TestAJobInAReusableWorkflowOnlyReads(t *testing.T) {
	both(t, func(t *testing.T, w *world) {
		g := &github{branch: "main", run: githubapi.Run{ID: 7, Event: "push", Path: ".github/workflows/ci.yml", HeadBranch: "main"}}
		w.o.Trusted = func(ctx context.Context, j runner.Job) error {
			g.run.HeadRepository.FullName = j.Repo
			return Trusted(ctx, g, j)
		}
		shared := func(repo, name string) runner.Job {
			j := job(repo, name)
			j.Workflow = strings.Replace(j.Workflow, "ci.yml", "shared.yml", 1)
			return j
		}
		start := func(name string, j runner.Job, base string) {
			t.Helper()
			dir, d := w.attach(name, j)
			if got := w.leases[name].Base; got != base {
				t.Errorf("%s started with %q, not %q", name, got, base)
			}
			w.write(dir, d, 1, "other")
			w.end(name, dir, j)
		}
		check, build := job("o/r", "check"), shared("o/r", "build")
		start("first", build, "") // there is nothing to read yet
		w.has(build, 1, "")
		w.run("check", check, 1, "one")
		start("second", build, keyOf(check))
		w.has(build, 1, "") // and it still saves nothing
		w.has(check, 1, "one")
		start("elsewhere", shared("o/s", "build"), "") // never another repo's

		// Without an answer, the job starts empty: it may fill a cache of its own.
		g.err = io.EOF
		start("unknown", shared("o/r", "test"), "")
		g.err = nil
		// So does one that is trusted.
		lint := job("o/r", "lint")
		start("trusted", lint, "")
		w.has(lint, 1, "other")
		w.has(check, 1, "one")
	})
}

func TestARunnerServesOnlyItsTarget(t *testing.T) {
	w := open(t, t.TempDir(), nil)
	for target, ok := range map[string]bool{"o/r": true, "O": true, "o/s": false, "p": false, "": false} {
		_, err := w.Attach(context.Background(), "x"+target, target, w.vm("x"+strings.ReplaceAll(target, "/", "-")), job("o/r", "check"))
		if (err == nil) != ok {
			t.Errorf("%q: %v", target, err)
		}
	}
}

func TestAnUncleanOrUnknownEndKeepsNothing(t *testing.T) {
	both(t, func(t *testing.T, w *world) {
		w.resultIn = 20 * time.Millisecond
		j := job("o/r", "check")
		w.run("a", j, 1, "one")

		dir, d := w.attach("unclean", j)
		w.write(dir, d, 1, "bad")
		must(t, w.Collect("unclean", dir, false))
		w.JobEnded("unclean", j)
		must(t, os.RemoveAll(dir))

		dir, d = w.attach("silent", j)
		w.write(dir, d, 1, "bad")
		must(t, w.Collect("silent", dir, true))
		must(t, os.RemoveAll(dir))
		time.Sleep(100 * time.Millisecond)
		w.JobEnded("silent", j) // too late

		dir, d = w.attach("other", j)
		w.write(dir, d, 1, "bad")
		w.end("other", dir, job("o/r", "image")) // not the job the disk was chosen for
		w.idle()
		w.has(j, 1, "one")
		if len(w.leases) != 0 {
			t.Error("not forgotten", w.leases)
		}
	})
}

func TestTheResultMayComeFirst(t *testing.T) {
	w := open(t, t.TempDir(), nil)
	j := job("o/r", "check")
	dir, d := w.attach("a", j)
	w.write(dir, d, 1, "one")
	w.JobEnded("a", j)
	must(t, w.Collect("a", dir, true))
	w.idle()
	w.has(j, 1, "one")
}

// On ext4 all jobs read the same file. It must not change under a running one.
func TestTwoJobsAtOnce(t *testing.T) {
	w := open(t, t.TempDir(), nil)
	j := job("o/r", "check")
	w.run("first", j, 1, "one")
	dirA, a := w.attach("a", j)
	dirB, b := w.attach("b", j)
	dirC, _ := w.attach("c", j)
	w.write(dirA, a, 1, "from a")
	w.write(dirB, b, 2, "from b")
	w.end("a", dirA, j)
	w.has(j, 1, "one") // b and c still read it
	w.end("b", dirB, j)
	w.has(j, 1, "one")
	must(t, w.Collect("c", dirC, false))
	w.idle()
	time.Sleep(50 * time.Millisecond)
	w.idle()
	// The last one wins as a whole; a mixture of both would be damage.
	w.has(j, 1, "one")
	w.has(j, 2, "from b")
	if exists(w.file(keyOf(j), ".next")) || exists(w.file(keyOf(j), ".redo")) {
		t.Error("changes left behind")
	}
}

// The changes of the second job belong to the disk as it was before the first
// one's were written to it. Together they would be a damaged file system.
func TestChangesToAnOlderDiskAreRefused(t *testing.T) {
	w := open(t, t.TempDir(), nil)
	j := job("o/r", "check")
	w.run("first", j, 1, "one")
	dirA, a := w.attach("a", j)
	dirB, b := w.attach("b", j)
	w.write(dirA, a, 1, "from a")
	w.write(dirB, b, 2, "from b")
	w.end("a", dirA, j)
	w.has(j, 1, "one") // b still reads it
	must(t, w.Collect("b", dirB, true))
	for range 500 { // nobody reads it now, so it gets a's changes
		if !exists(w.file(keyOf(j), ".next")) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	w.idle()
	w.has(j, 1, "from a")
	w.JobEnded("b", j)
	w.idle()
	w.has(j, 1, "from a")
	w.has(j, 2, "")
	w.run("c", j, 2, "from c") // the next one is kept again
	w.has(j, 1, "from a")
	w.has(j, 2, "from c")
}

func TestTwoFirstRunsAtOnce(t *testing.T) {
	w := open(t, t.TempDir(), nil)
	j := job("o/r", "check")
	dirA, a := w.attach("a", j)
	dirB, b := w.attach("b", j)
	w.write(dirA, a, 1, "from a")
	w.write(dirB, b, 2, "from b")
	w.end("a", dirA, j)
	w.end("b", dirB, j)
	w.has(j, 1, "")
	w.has(j, 2, "from b")
}

func TestAChangingDiskIsNotHandedOut(t *testing.T) {
	w := open(t, t.TempDir(), nil)
	j := job("o/r", "check")
	w.run("a", j, 1, "one")
	must(t, w.lock(context.Background(), keyOf(j)))
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := w.Attach(ctx, "b", "o/r", w.vm("b"), j); err == nil {
		t.Error("handed out")
	}
	if len(w.leases) != 0 {
		t.Error("a failed attempt was remembered")
	}
	// A job waits for it as long as it can.
	time.AfterFunc(300*time.Millisecond, func() { w.unlock(keyOf(j)) })
	if _, d := w.attach("c", j); d.BaseSize == 0 {
		t.Error("the cache was not handed out in the end")
	}
}

func TestACrashWhileWritingIsRepaired(t *testing.T) {
	root := t.TempDir()
	w := open(t, root, nil)
	j := job("o/r", "check")
	w.run("a", j, 1, "one")
	key := keyOf(j)
	w.Close()
	must(t, os.WriteFile(w.file(key, ".redo"), snapshot(changesSize(4<<20), map[int64]string{1: "new", 2: "new"}), 0o600))
	// What a crash leaves half-way.
	f, _ := os.OpenFile(w.file(key, ".img"), os.O_WRONLY, 0)
	_, _ = f.WriteAt([]byte("ne"), testChunk)
	must(t, f.Close())
	must(t, os.WriteFile(w.dir("ended", "x.img"), []byte("undecided"), 0o600))
	must(t, os.WriteFile(w.dir("jobs", "x.json"), []byte("{"), 0o600))
	must(t, os.WriteFile(w.dir("disks", "orphan.redo"), nil, 0o600))

	w = open(t, root, nil)
	w.has(j, 1, "new")
	w.has(j, 2, "new")
	for _, p := range []string{w.file(key, ".redo"), w.dir("ended", "x.img"), w.dir("jobs", "x.json")} {
		if exists(p) {
			t.Error("left behind:", p)
		}
	}
	// Damaged changes cost the cache, not the service.
	w.Close()
	must(t, os.WriteFile(w.file(key, ".redo"), []byte("rubbish"), 0o600))
	w = open(t, root, nil)
	if exists(w.file(key, ".img")) || exists(w.file(key, ".redo")) {
		t.Error("a half-changed disk was kept")
	}
}

func TestAJobSurvivesARestart(t *testing.T) {
	root := t.TempDir()
	w := open(t, root, nil)
	j := job("o/r", "check")
	w.run("a", j, 1, "one")
	dir, d := w.attach("b", j)
	w.attach("gone", j)
	w.Close()
	w = open(t, root, nil)
	must(t, os.RemoveAll(filepath.Join(root, "gone")))
	w.Recover([]string{"b"})
	if len(w.leases) != 1 {
		t.Error("leases", w.leases)
	}
	w.write(dir, d, 1, "two")
	w.end("b", dir, j)
	w.has(j, 1, "two")
}

func TestHostileChangesAreRefused(t *testing.T) {
	w := open(t, t.TempDir(), nil)
	j := job("o/r", "check")
	w.run("a", j, 1, "one")
	dir, d := w.attach("b", j)
	raw := snapshot(d.Size, map[int64]string{1: "x"})
	binary.LittleEndian.PutUint64(raw[testChunk:], 1<<40)
	must(t, os.WriteFile(filepath.Join(dir, DiskFile), raw, 0o600))
	w.end("b", dir, j)
	w.has(j, 1, "one")

	secret := filepath.Join(w.root, "secret")
	must(t, os.WriteFile(secret, []byte("secret"), 0o600))
	dir, _ = w.attach("c", j)
	must(t, os.Remove(filepath.Join(dir, DiskFile)))
	must(t, os.Symlink(secret, filepath.Join(dir, DiskFile)))
	if err := w.Collect("c", dir, true); err == nil {
		t.Error("a link was taken for a disk")
	}
	w.JobEnded("c", j)
	w.idle()
	w.has(j, 1, "one")
	if info, _ := os.Stat(secret); info == nil || info.Mode().Perm() != 0o600 {
		t.Error("the link's target was touched")
	}
}

func TestLimitsRemoveTheLeastRecentlyUsed(t *testing.T) {
	w := open(t, t.TempDir(), nil)
	big := strings.Repeat("x", 2<<20)
	a, b, c := job("o/a", "x"), job("o/b", "x"), job("o/c", "x")
	w.run("a", a, 0, big)
	w.run("b", b, 0, big)
	dir, d := w.attach("a2", a) // now b is the oldest
	must(t, w.Collect("a2", dir, false))
	w.o.LimitMB = 5
	w.run("c", c, 0, big)
	if !exists(w.file(keyOf(a), ".img")) || exists(w.file(keyOf(b), ".img")) || !exists(w.file(keyOf(c), ".img")) {
		t.Error("the wrong cache was removed")
	}
	// A disk that a job reads stays, because deleting it would free nothing.
	dir, d = w.attach("a3", a)
	w.free = 3000 // exactly the floor
	if err := w.Trim(1); err == nil {
		t.Error("claims to have room")
	}
	if !exists(w.file(keyOf(a), ".img")) || exists(w.file(keyOf(c), ".img")) {
		t.Error("the wrong cache was removed for the floor")
	}
	// Without room, changes are not written, and new jobs go without.
	w.write(dir, d, 1, "new")
	before, _ := os.ReadFile(w.file(keyOf(a), ".img"))
	w.end("a3", dir, a)
	if after, err := os.ReadFile(w.file(keyOf(a), ".img")); err == nil && !bytes.Equal(before, after) {
		t.Error("changes were written below the floor")
	}
	if _, err := w.Attach(context.Background(), "d", "o/a", w.vm("d"), a); err == nil {
		t.Error("a job got a cache without room for it")
	}
}

// Replacing the entry safely would make the job wait for a busy disk.
func TestAUseIsNotedWithoutWritingAFile(t *testing.T) {
	root := t.TempDir()
	w := open(t, root, nil)
	j := job("o/r", "check")
	w.run("a", j, 1, "one")
	key := keyOf(j)
	old := time.Now().Add(-time.Hour)
	must(t, os.Chtimes(w.file(key, ".json"), old, old))
	before, err := look(w.file(key, ".json"))
	must(t, err)
	_, d := w.attach("b", j)
	for _, step := range []string{"github=", "note=", "link=", "lease="} {
		if !strings.Contains(d.Took.String(), step) {
			t.Errorf("no time for %s in %q", step, d.Took)
		}
	}
	after, err := look(w.file(key, ".json"))
	must(t, err)
	if after.ino != before.ino {
		t.Error("the entry was written again")
	}
	if e, err := w.entry(key); err != nil || time.Since(e.Used) > time.Minute || e.Repo != "o/r" {
		t.Error("the use was not noted", e, err)
	}
	// A power cut may leave the job's lease empty: nothing of the job is kept then.
	w.Close()
	must(t, os.Truncate(w.jobFile("b"), 0))
	w = open(t, root, nil)
	if len(w.leases) != 0 || exists(w.jobFile("b")) {
		t.Error("a damaged lease was kept")
	}
	w.has(j, 1, "one")
}

func TestResetAlsoCoversRunningJobs(t *testing.T) {
	both(t, func(t *testing.T, w *world) {
		j, other := job("o/r", "check"), job("o/s", "check")
		w.run("a", j, 1, "poison")
		w.run("s", other, 1, "good")
		dir, d := w.attach("b", j)
		must(t, w.Reset("O/R"))
		w.write(dir, d, 2, "x")
		w.end("b", dir, j)
		w.has(j, 1, "")
		w.has(other, 1, "good")
	})
}

// A repo that is deleted and created again, or gets the name of a renamed one,
// is another repo.
func TestANameThatPassesToAnotherRepo(t *testing.T) {
	both(t, func(t *testing.T, w *world) {
		id, unknown := int64(1), error(nil)
		w.o.RepoID = func(context.Context, runner.Job) (int64, error) { return id, unknown }
		j, other := job("o/r", "check"), job("o/s", "check")
		w.run("a", j, 1, "old")
		w.run("s", other, 1, "good")
		w.run("b", j, 2, "old")
		w.has(j, 1, "old")
		dir, d := w.attach("late", j)
		id = 2
		pr := j
		pr.Event = "pull_request"
		if _, d := w.attach("c", pr); d.BaseSize > 0 || w.leases["c"].Base != "" {
			t.Error("the new repo got the old one's cache")
		}
		w.write(dir, d, 1, "old")
		w.end("late", dir, j) // it started before
		w.has(j, 1, "")
		w.run("d", j, 1, "new")
		w.has(j, 1, "new")
		w.has(other, 1, "good")
		unknown = io.EOF
		if _, err := w.Attach(context.Background(), "e", "o/r", w.vm("e"), j); err == nil {
			t.Error("a cache without knowing whose")
		}
	})
}

func TestGitHubIsAskedAgainOnlyWithoutAnAnswer(t *testing.T) {
	asked := 0
	w := open(t, t.TempDir(), func(o *Options) {
		o.Trusted = func(context.Context, runner.Job) error {
			if asked++; asked < 3 {
				return io.EOF
			}
			return nil
		}
	})
	j := job("o/r", "check")
	w.run("a", j, 1, "one")
	w.has(j, 1, "one")
	if asked != 3 {
		t.Error("asked", asked)
	}
}

// A base must be out of the VM's reach for writing from the moment it is in the
// VM's folder: nobody checks again when it replaces the placeholder.
func TestABaseIsNeverWritableForTheVM(t *testing.T) {
	w := open(t, t.TempDir(), nil)
	mode := func(path string) os.FileMode {
		info, err := os.Stat(path)
		must(t, err)
		return info.Mode().Perm()
	}
	if m := mode(filepath.Join(w.vm("waiting"), BaseFile)); m != 0o644 {
		t.Errorf("placeholder: %v", m)
	}
	j := job("o/r", "check")
	dir, d := w.attach("a", j)
	w.write(dir, d, 1, "one")
	must(t, os.Chmod(filepath.Join(dir, DiskFile), 0o666)) // as behind the real block
	w.end("a", dir, j)
	img := w.file(keyOf(j), ".img")
	if m := mode(img); m != 0o644 {
		t.Errorf("before it is linked: %v", m)
	}
	must(t, os.Chmod(img, 0o666)) // whatever changed it
	dir, _ = w.attach("b", j)
	if m := mode(filepath.Join(dir, BaseFile)); m != 0o644 {
		t.Errorf("in the VM's folder: %v", m)
	}
	// Something that is not a disk of ours is never shared.
	must(t, os.Remove(img))
	must(t, os.Symlink("/etc/hostname", img))
	dir, d = w.attach("c", j)
	if f, err := look(filepath.Join(dir, BaseFile)); err != nil || f.size != placeholder || d.BaseSize != 0 {
		t.Error("the VM got a link as its base", err)
	}
}

// An update waits for this, because closing the store drops what is undecided.
func TestSavingUntilTheDiskIsKeptOrNot(t *testing.T) {
	both(t, func(t *testing.T, w *world) {
		j := job("o/r", "check")
		dir, d := w.attach("a", j)
		w.write(dir, d, 1, "x")
		if w.Saving() {
			t.Error("a running job counts as saving")
		}
		must(t, w.Collect("a", dir, true))
		if !w.Saving() {
			t.Error("a disk that waits for GitHub's result does not count")
		}
		w.JobEnded("a", j)
		w.idle()
		if w.Saving() {
			t.Error("still saving")
		}
		w.has(j, 1, "x")
	})
}

func TestHasLooksOnlyAtTheTargetsOwnCaches(t *testing.T) {
	w := open(t, t.TempDir(), nil)
	w.run("a", job("Own/r", "check"), 1, "one")
	for target, want := range map[string]bool{"own/R": true, "OWN": true, "own/s": false, "other": false, "other/r": false} {
		if w.Has(target) != want {
			t.Errorf("%s: %v", target, !want)
		}
	}
}

// A VM asks again if the service was restarted while it handed out the disks.
func TestHandingOutCanBeRepeatedAfterACrash(t *testing.T) {
	w := open(t, t.TempDir(), nil)
	j := job("o/r", "check")
	w.run("a", j, 1, "one")
	img := w.file(keyOf(j), ".img")
	for name, left := range map[string][]string{
		"linked":  {".cache-new"},
		"renamed": {BaseFile},
	} {
		dir := w.vm(name)
		for _, f := range left {
			must(t, remove(filepath.Join(dir, f)))
			must(t, os.Link(img, filepath.Join(dir, f)))
		}
		d, err := w.Attach(context.Background(), name, "o/r", dir, j)
		if err != nil || d.BaseSize == 0 {
			t.Errorf("%s: %+v, %v", name, d, err)
		}
		base, _ := look(img)
		if own, err := look(filepath.Join(dir, DiskFile)); err != nil || own.ino == base.ino {
			t.Errorf("%s: the VM may write to the cache itself: %v", name, err)
		}
		if info, err := os.Stat(img); err != nil || info.Mode().Perm() != baseMode {
			t.Errorf("%s: the cache has mode %v, %v", name, info.Mode(), err)
		}
		must(t, w.Collect(name, dir, false))
		must(t, os.RemoveAll(dir))
	}
	w.idle()
	w.has(j, 1, "one")
}

type repos struct {
	public bool
	err    error
}

func (r repos) RepoID(context.Context, string) (int64, bool, error) {
	if r.err != nil {
		return 0, false, r.err
	}
	return 7, r.public, nil
}

// In a public repo, code of strangers must not read what a cache keeps. That code
// comes with a pull request, whatever event its workflow makes of it.
func TestWhoMayReadCaches(t *testing.T) {
	foreign := job("o/r", "check")
	foreign.Workflow = "x/y/.github/workflows/ci.yml@refs/heads/main"
	jobs := map[string]runner.Job{"foreign": foreign}
	for _, event := range []string{"push", "schedule", "workflow_dispatch", "pull_request", "pull_request_target", "workflow_run", "issue_comment", ""} {
		j := job("o/r", "check")
		j.Event = event
		jobs[event] = j
	}
	for name, j := range jobs {
		inside := name == "push" || name == "schedule" || name == "workflow_dispatch"
		for _, c := range []struct {
			of           repos
			allowed      int64
			reads, plain bool
		}{
			{repos{}, 0, true, false},
			{repos{}, 7, inside, false}, // it was public a moment ago
			{repos{public: true}, 0, false, true},
			{repos{public: true}, 7, inside, false},
			{repos{public: true}, 8, false, inside}, // another repo has the name now
			{repos{err: io.EOF}, 7, false, false},
		} {
			id, err := Readable(t.Context(), c.of, j, c.allowed)
			if (id == 7) != c.reads || (err == nil) != c.reads || errors.As(err, new(*githubapi.PublicError)) != c.plain {
				t.Errorf("%q, %+v: %d %v", name, c, id, err)
			}
		}
	}
}
