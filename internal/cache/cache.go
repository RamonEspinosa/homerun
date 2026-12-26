//go:build linux

// Package cache keeps one disk per repo and job, so that a job in a fresh VM
// finds the Docker layers and packages of its last run.
//
// The rules:
//
//   - Which disk a job gets, and whether its changes are kept, is decided from
//     what GitHub says about the job, never from what its VM says.
//   - Only successful jobs that ran the default branch may change a cache. All
//     others get the same disk, and their changes are thrown away.
//   - This program never mounts a cache disk or reads what is on it.
//   - A cache is never needed: whatever goes wrong, the job runs without one.
//
// A job never waits for a copy. Where the file system can share blocks between
// files (reflink: XFS, Btrfs), the VM gets a clone. Elsewhere, as on ext4, it
// gets the disk itself, read-only, and a second, empty disk for its changes,
// which are written back later if they may be kept.
//
// A job must never have less room because of its cache. So the disk it sees is
// far larger than what may be kept of it, and takes no space until it is written
// to. What outgrows MaxMB is not kept: later jobs go on with the last cache that
// fitted. One of them then starts from nothing, because most of what a cache
// gathers over time is used no more.
//
// The caller's order: Placeholders, then Attach, and after the VM's process
// ended Collect. JobEnded may come at any time after Attach.
package cache

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/disk"
	"github.com/RamonEspinosa/homerun/internal/runner"
)

// Names of the two disks in a VM's folder.
const (
	DiskFile = "cache.img"      // the VM may write to it
	BaseFile = "cache-base.img" // the VM must not
)

const (
	placeholder = 1 << 20
	// The VM's process is another user: it may read a base, not write it.
	baseMode = 0o644
	// A disk needs this much room beyond the floor to be of any use to a job.
	minRoomMB = 1024
)

// Options configure Open.
type Options struct {
	// Dir must be on the same file system as the VMs' folders.
	Dir string
	// LimitMB is the most that all caches of this machine take together.
	LimitMB int
	// MaxMB is the most that is kept of one job. 0 means LimitMB.
	MaxMB int
	// DiskMB is the size of one cache disk, as the job sees it. Older ones that
	// are smaller are not used any more.
	DiskMB int
	// KeepDiskMB of the machine's disk always stay free.
	KeepDiskMB int
	// Trusted returns nil if a job's changes may be kept. An error that is not
	// a clear no is tried again.
	Trusted func(ctx context.Context, j runner.Job) error
	// RepoID returns GitHub's number for a repo. A repo that got the name of a
	// renamed or deleted one must not get its caches. Without RepoID, the name
	// alone counts. After an error, the job gets no cache; see Readable.
	RepoID func(ctx context.Context, j runner.Job) (int64, error)
	Log    *slog.Logger
}

// Sizes suggests LimitMB, MaxMB and DiskMB for the disk that dir is on: a tenth of
// it for all caches, two thirds of that for one. However full a cache is, its job
// has roomMB left, also after what the VM's file system needs for itself.
func Sizes(dir string, roomMB int) (limitMB, maxMB, diskMB int, err error) {
	total, err := disk.TotalMB(dir)
	limitMB = max(4096, total/10)
	maxMB = min(20<<10, limitMB*2/3)
	return limitMB, maxMB, roomMB + maxMB + maxMB/16 + 64, err
}

// Disk is what Attach put into a VM's folder.
type Disk struct {
	// ID names the disk towards the VM.
	ID string
	// Size is that of DiskFile. BaseSize is that of BaseFile, or 0 if DiskFile
	// is a complete disk by itself.
	Size, BaseSize int64
	// Took says how long each step was, for the log.
	Took Steps
}

// Steps measures what a job waits for. On a slow disk that is busy, "note" and
// "link" can take half a minute: they change files that exist, and ext4 lets that
// wait while its journal is written.
type Steps struct {
	last time.Time
	text []string
}

func StartSteps() Steps { return Steps{last: time.Now()} }

// Done ends a step; the next begins.
func (s *Steps) Done(name string) {
	now := time.Now()
	s.text = append(s.text, fmt.Sprintf("%s=%.2f", name, now.Sub(s.last).Seconds()))
	s.last = now
}

func (s Steps) String() string { return strings.Join(s.text, " ") }

// entry describes a cache disk, for people and for finding a repo's latest one.
type entry struct {
	Repo     string `json:"repo"`
	RepoID   int64  `json:"repo_id,omitempty"`
	Workflow string `json:"workflow"`
	Job      string `json:"job"`
	// Used is the time of the entry's file. Noting a use must not write to the
	// file: replacing it safely means waiting for the disk, and a job waits.
	Used time.Time `json:"-"`
}

// lease is a job that has a cache disk. It is stored, because VMs and their jobs
// outlive this process.
type lease struct {
	Runner string     `json:"runner"`
	Job    runner.Job `json:"job"` // as GitHub described it at the start
	RepoID int64      `json:"repo_id,omitempty"`
	// Base is the disk the job started from, if any. Inode and Written tell
	// whether that is still the same one with the same content.
	Base    string `json:"base,omitempty"`
	Inode   uint64 `json:"inode,omitempty"`
	Written int64  `json:"written,omitempty"`
	// Overlay means that DiskFile holds only changes to Base.
	Overlay bool `json:"overlay,omitempty"`
	// Size is what DiskFile must still have at the end.
	Size int64 `json:"size"`
	// Discard means that nothing may be kept, whatever GitHub says.
	Discard bool `json:"discard,omitempty"`

	result    *runner.Job
	collected bool
	file      string // the disk after the VM's end, taken out of its folder
	decided   bool
	drop      *time.Timer
}

// Store holds the caches of one machine.
type Store struct {
	o       Options
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	saving  sync.Mutex   // one change at a time: they are heavy on the disk
	pending atomic.Int32 // what later has started and is not over; for tests

	mu     sync.Mutex
	leases map[string]*lease        // by runner
	busy   map[string]chan struct{} // disks being changed or handed out, by key

	// Replaced in tests.
	clone    func(from, to string) error
	freeMB   func(dir string) (int, error)
	resultIn time.Duration // for GitHub's result after the VM's end
	retry    time.Duration
}

func create(o Options) *Store {
	if o.MaxMB == 0 {
		o.MaxMB = o.LimitMB
	}
	s := &Store{o: o, leases: map[string]*lease{}, busy: map[string]chan struct{}{}, clone: cloneFile,
		freeMB: disk.FreeMB, resultIn: 15 * time.Minute, retry: 10 * time.Second}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	return s
}

// Open prepares the folder and finishes what a crash interrupted.
func Open(o Options) (*Store, error) {
	s := create(o)
	return s, s.open()
}

func (s *Store) open() error {
	// Disks of ended jobs whose decision was still open are not kept.
	if err := os.RemoveAll(s.dir("ended")); err != nil {
		return err
	}
	for _, d := range []string{"disks", "jobs", "ended", "clear"} {
		if err := os.MkdirAll(s.dir(d), 0o700); err != nil {
			return err
		}
	}
	jobs, err := filepath.Glob(s.dir("jobs", "*"))
	if err != nil {
		return err
	}
	for _, p := range jobs {
		var l lease
		raw, err := os.ReadFile(p)
		if err == nil {
			err = json.Unmarshal(raw, &l)
		}
		if err != nil || s.jobFile(l.Runner) != p {
			_ = remove(p)
			continue
		}
		s.leases[l.Runner] = &l
	}
	files, err := filepath.Glob(s.dir("disks", "*", "*"))
	if err != nil {
		return err
	}
	for _, p := range files {
		key, ext := s.split(p)
		switch {
		case ext == ".full":
		case !exists(s.file(key, ".img")): // the rest means nothing without it
			_ = remove(p)
		case ext == ".img" && s.small(key):
			s.o.Log.Info("removing a cache from an earlier version, whose disk leaves a job too little room", "error", s.erase(key))
		case ext == ".redo" || ext == ".next":
			s.settle(key)
		}
	}
	s.clear()
	if err := s.Trim(0); err != nil {
		s.o.Log.Warn("no room for caches", "error", err)
	}
	s.wg.Go(func() {
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-time.After(clearEvery):
				s.clear()
			}
		}
	})
	return nil
}

// Saving reports whether a disk is being changed, or a job that ended may still
// change one: its disk waits for GitHub's result, for resultIn at most. Close
// would drop such a disk.
func (s *Store) Saving() bool {
	if !s.saving.TryLock() {
		return true
	}
	s.saving.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, l := range s.leases {
		if l.collected {
			return true
		}
	}
	return false
}

// Close waits for running saves. What is still undecided is not kept.
func (s *Store) Close() {
	s.mu.Lock()
	s.cancel()
	s.mu.Unlock()
	s.wg.Wait()
}

func (s *Store) dir(parts ...string) string {
	return filepath.Join(append([]string{s.o.Dir}, parts...)...)
}

func hash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:16])
}

// keyOf names a job's disk. Repos have separate folders, and hashes keep names
// chosen by others out of paths. The workflow's branch is left out: a branch
// starts with the default branch's cache.
func keyOf(j runner.Job) string {
	path, _, _ := strings.Cut(j.Workflow, "@")
	return hash(strings.ToLower(j.Repo)) + "/" + hash(path+"\x00"+j.Name)
}

// file is one of a disk's files:
//
//	.img   the disk
//	.json  its entry
//	.next  changes that wait until no VM reads the disk
//	.redo  changes that are being written to the disk; repeated after a crash
//	.full  a refusal, also without a disk
func (s *Store) file(key, ext string) string { return s.dir("disks", key+ext) }

func (s *Store) split(path string) (key, ext string) {
	ext = filepath.Ext(path)
	return filepath.Base(filepath.Dir(path)) + "/" + strings.TrimSuffix(filepath.Base(path), ext), ext
}

func (s *Store) jobFile(runner string) string { return s.dir("jobs", hash(runner)+".json") }

// Placeholders puts two tiny disks into the folder of a VM that starts before
// its job is known.
func (s *Store) Placeholders(dir string) error {
	base := filepath.Join(dir, BaseFile)
	return errors.Join(blank(filepath.Join(dir, DiskFile), placeholder), blank(base, placeholder), os.Chmod(base, baseMode))
}

// lock reserves a disk for a change of its files, or for handing it out.
func (s *Store) lock(ctx context.Context, key string) error {
	for {
		s.mu.Lock()
		wait := s.busy[key]
		if wait == nil {
			s.busy[key] = make(chan struct{})
			s.mu.Unlock()
			return nil
		}
		s.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return fmt.Errorf("the cache is being updated: %w", ctx.Err())
		}
	}
}

func (s *Store) tryLock(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy[key] != nil {
		return false
	}
	s.busy[key] = make(chan struct{})
	return true
}

func (s *Store) unlock(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	close(s.busy[key])
	delete(s.busy, key)
}

// Attach replaces the placeholders in a VM's folder by the disks for a job.
// target is what the VM's runner is registered with, and j what GitHub says
// about the job it got. After an error the job goes on without a cache.
//
// While the changes of the job before are saved, this waits until ctx ends. The
// caller knows best how long the job can wait.
func (s *Store) Attach(ctx context.Context, name, target, dir string, j runner.Job) (Disk, error) {
	owner, _, _ := strings.Cut(j.Repo, "/")
	if name == "" || j.Name == "" || j.Workflow == "" || strings.Count(j.Repo, "/") != 1 ||
		!strings.EqualFold(target, j.Repo) && !strings.EqualFold(target, owner) {
		return Disk{}, fmt.Errorf("GitHub's description of the job does not fit a runner of %s", target)
	}
	s.mu.Lock()
	taken := s.leases[name] != nil
	s.mu.Unlock()
	if taken {
		return Disk{}, errors.New("the runner has a cache already")
	}
	took := StartSteps()
	s.clear()
	took.Done("clear")
	id, err := s.identify(ctx, j)
	if err != nil {
		return Disk{}, err
	}
	took.Done("github")
	if err := s.Trim(minRoomMB); err != nil {
		return Disk{}, err
	}
	took.Done("room")
	key := keyOf(j)
	l := &lease{Runner: name, Job: j, RepoID: id}
	base := key
	if !exists(s.file(key, ".img")) {
		base = ""
		// A job that cannot fill a cache of its own, such as one for pull
		// requests, uses the repo's latest.
		if latest := s.latest(key); latest != "" && s.never(ctx, j) {
			base = latest
		}
		took.Done("trust")
	} else if s.renew(key, j, id) {
		base = ""
	}
	if base != "" {
		if err := s.lock(ctx, base); err != nil {
			return Disk{}, err
		}
		defer s.unlock(base)
	}
	took.Done("lock")
	d, err := s.hand(l, base, dir, &took)
	if err != nil {
		return Disk{}, err
	}
	took.Done("create")
	d.ID, l.Size = key, d.Size
	s.mu.Lock()
	defer s.mu.Unlock()
	// The job waits, so not for the disk. No VM outlives a power cut, and open
	// drops a lease that one damaged.
	if err := config.WriteJSONUnsynced(s.jobFile(name), l); err != nil {
		return Disk{}, err
	}
	took.Done("lease")
	d.Took = took
	s.leases[name] = l
	return d, nil
}

// never reports whether it is certain already that a job may not change a cache,
// however it ends: its workflow is a reusable one, for example. Without an answer
// from GitHub it is not certain.
func (s *Store) never(ctx context.Context, j runner.Job) bool {
	if mayUpdate(j) != nil {
		return true
	}
	ask, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	j.Result = "succeeded"
	return errors.Is(s.o.Trusted(ask, j), errUntrusted)
}

// identify returns GitHub's number for a job's repo, after deleting the caches of
// another repo that had the same name.
func (s *Store) identify(ctx context.Context, j runner.Job) (int64, error) {
	repo := j.Repo
	if s.o.RepoID == nil {
		return 0, nil
	}
	ask, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	id, err := s.o.RepoID(ask, j)
	if err != nil {
		return 0, err
	}
	for _, key := range s.keys(hash(strings.ToLower(repo))) {
		if e, _ := s.entry(key); e.RepoID != id {
			s.o.Log.Info("removing the caches of another repo that had this name", "repo", repo)
			return id, s.Reset(repo)
		}
	}
	return id, nil
}

// hand creates the job's files. Callers hold the base's lock.
func (s *Store) hand(l *lease, base, dir string, took *Steps) (Disk, error) {
	mine, theirs := filepath.Join(dir, DiskFile), filepath.Join(dir, BaseFile)
	next := filepath.Join(dir, ".cache-new")
	// The service may have ended in the middle of this, and the VM asks again.
	if err := remove(next); err != nil {
		return Disk{}, err
	}
	defer os.Remove(next)
	fresh := func(size int64) error {
		// The VM's process may be another user, and only it can enter the folder.
		return errors.Join(blank(next, size), os.Chmod(next, 0o666), os.Rename(next, mine))
	}
	var have facts
	err := fs.ErrNotExist
	if base != "" {
		if have, err = look(s.file(base, ".img")); err == nil && s.small(base) {
			err = fs.ErrNotExist
		}
	}
	if errors.Is(err, fs.ErrNotExist) { // or it was removed just now
		size := int64(s.o.DiskMB) << 20
		return Disk{Size: size}, fresh(size)
	}
	if err != nil {
		return Disk{}, err
	}
	l.Base, l.Inode, l.Written = base, have.ino, have.written
	s.touch(base)
	took.Done("note")
	if s.clone(s.file(base, ".img"), next) == nil {
		return Disk{Size: have.size}, errors.Join(os.Chmod(next, 0o666), os.Rename(next, mine))
	}
	// The mode first: from the link on, the VM's process can reach the file.
	err = os.Chmod(s.file(base, ".img"), baseMode)
	if err == nil {
		err = os.Link(s.file(base, ".img"), next)
	}
	if err != nil {
		return Disk{}, fmt.Errorf("the cache cannot be shared with the VM: %w", err)
	}
	// The removal is for a second time: renaming does nothing, and next stays, if
	// both names are the same file already.
	if err := errors.Join(os.Rename(next, theirs), remove(next)); err != nil {
		return Disk{}, err
	}
	took.Done("link")
	l.Overlay = true
	size := changesSize(have.size)
	return Disk{Size: size, BaseSize: have.size}, fresh(size)
}

func (s *Store) touch(key string) {
	now := time.Now()
	if err := os.Chtimes(s.file(key, ".json"), now, now); err != nil {
		s.o.Log.Warn("cannot note the use of a cache", "error", err)
	}
}

func (s *Store) entry(key string) (e entry, err error) {
	raw, err := os.ReadFile(s.file(key, ".json"))
	if err == nil {
		err = json.Unmarshal(raw, &e)
	}
	if err != nil {
		return e, err
	}
	info, err := os.Stat(s.file(key, ".json"))
	if err == nil {
		e.Used = info.ModTime()
	}
	return e, err
}

// latest is the most recently used disk of the repo that key belongs to.
func (s *Store) latest(key string) string {
	repo, _, _ := strings.Cut(key, "/")
	all := s.keys(repo)
	if len(all) == 0 {
		return ""
	}
	return all[len(all)-1]
}

// Has reports whether there is a cache that a job of target, an "owner/repo" or
// an owner, might get.
func (s *Store) Has(target string) bool {
	if strings.Contains(target, "/") {
		return len(s.keys(hash(strings.ToLower(target)))) > 0
	}
	return slices.ContainsFunc(s.keys("*"), func(key string) bool {
		e, _ := s.entry(key)
		owner, _, _ := strings.Cut(e.Repo, "/")
		return strings.EqualFold(owner, target)
	})
}

// keys lists disks, the least recently used first.
func (s *Store) keys(repo string) []string {
	paths, _ := filepath.Glob(s.dir("disks", repo, "*.img"))
	used := map[string]time.Time{}
	var out []string
	for _, p := range paths {
		key, _ := s.split(p)
		e, _ := s.entry(key) // a damaged entry counts as never used
		used[key] = e.Used
		out = append(out, key)
	}
	slices.SortFunc(out, func(a, b string) int { return cmp.Or(used[a].Compare(used[b]), cmp.Compare(a, b)) })
	return out
}

// Collect takes the disk out of the folder of a VM whose process has ended.
// clean is the guest's word that the disk was unmounted properly: without it
// nothing is kept, and with it GitHub still decides.
func (s *Store) Collect(name, dir string, clean bool) error {
	s.mu.Lock()
	l := s.leases[name]
	if l == nil || l.collected {
		s.mu.Unlock()
		return nil
	}
	l.collected = true
	clean = clean && !l.Discard
	s.mu.Unlock()

	err := remove(filepath.Join(dir, BaseFile))
	if l.Overlay {
		// It may have been the last to read this disk.
		s.later(func() { _ = s.change(l.Base, func() error { return nil }) })
	}
	file := s.dir("ended", hash(name)+".img")
	if clean && err == nil {
		// Renaming and look never follow a link.
		if err = os.Rename(filepath.Join(dir, DiskFile), file); err == nil {
			var f facts
			if f, err = look(file); err == nil && f.size != l.Size {
				err = errors.New("the disk has another size than before")
			}
			if err == nil {
				err = os.Chmod(file, baseMode) // writable for the VM until now
			}
		}
	}
	if !clean || err != nil {
		_ = remove(file)
		s.forget(l, "the disk was not left in a good state")
		return err
	}
	s.mu.Lock()
	l.file = file
	if l.result == nil {
		l.drop = time.AfterFunc(s.resultIn, func() { s.forget(l, "GitHub did not report the job's result") })
	}
	s.mu.Unlock()
	s.decide(l)
	return nil
}

// JobEnded passes on GitHub's result for the job of a runner.
func (s *Store) JobEnded(name string, j runner.Job) {
	s.mu.Lock()
	l := s.leases[name]
	if l == nil || l.result != nil {
		s.mu.Unlock()
		return
	}
	l.result = &j
	s.mu.Unlock()
	s.decide(l)
}

// Recover forgets jobs whose VMs no longer exist after a restart.
func (s *Store) Recover(runners []string) {
	s.mu.Lock()
	var gone []*lease
	for name, l := range s.leases {
		if !slices.Contains(runners, name) && !l.collected {
			gone = append(gone, l)
		}
	}
	s.mu.Unlock()
	for _, l := range gone {
		s.forget(l, "its VM is gone")
	}
}

func (s *Store) later(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() == nil {
		s.pending.Add(1)
		s.wg.Go(func() { defer s.pending.Add(-1); f() })
	}
}

// decide acts once both the disk and GitHub's result are there.
func (s *Store) decide(l *lease) {
	s.mu.Lock()
	ready := l.result != nil && l.file != "" && !l.decided
	if ready {
		l.decided = true
		if l.drop != nil {
			l.drop.Stop()
		}
	}
	s.mu.Unlock()
	if !ready {
		return
	}
	s.later(func() {
		if err := s.keep(l); err != nil {
			s.forget(l, err.Error())
			return
		}
		s.forget(l, "")
		if err := s.Trim(0); err != nil {
			s.o.Log.Warn("no room for caches", "error", err)
		}
	})
}

func (s *Store) forget(l *lease, why string) {
	s.mu.Lock()
	if s.leases[l.Runner] != l {
		s.mu.Unlock()
		return
	}
	delete(s.leases, l.Runner)
	file := l.file
	_ = remove(s.jobFile(l.Runner))
	s.mu.Unlock()
	if file != "" {
		_ = remove(file)
	}
	if why == "" {
		s.o.Log.Info("cache updated", "repo", l.Job.Repo, "job", l.Job.Name)
	} else {
		s.o.Log.Info("cache not updated", "repo", l.Job.Repo, "job", l.Job.Name, "reason", why)
	}
}

// keep makes the job's disk, or its changes, part of the cache.
func (s *Store) keep(l *lease) error {
	j := *l.result
	// The disk was chosen by GitHub's first description of the job. The second
	// must name the same job, or the disk belongs to another one.
	key := keyOf(j)
	if key != keyOf(l.Job) || j.Run != l.Job.Run {
		return errors.New("GitHub describes another job than at the start")
	}
	if l.Base != "" && l.Base != key {
		return errors.New("it only borrowed another job's cache")
	}
	if err := s.trusted(j); err != nil {
		return err
	}
	if err := s.fits(l, key); err != nil {
		return err
	}
	s.clear()
	reset := func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if l.Discard {
			return errors.New("the cache was reset while the job ran")
		}
		return nil
	}
	return s.change(key, func() error {
		if err := reset(); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(s.file(key, "")), 0o700); err != nil {
			return err
		}
		if l.Overlay {
			if err := s.check(l, key); err != nil {
				return err
			}
			if err := move(l.file, s.file(key, ".next")); err != nil {
				return err
			}
		} else {
			// Changes to the old disk must never reach the new one.
			if err := remove(s.file(key, ".next"), s.file(key, ".redo")); err != nil {
				return err
			}
			if err := move(l.file, s.file(key, ".img")); err != nil {
				return err
			}
		}
		path, _, _ := strings.Cut(j.Workflow, "@")
		if err := config.WriteJSON(s.file(key, ".json"), entry{Repo: j.Repo, RepoID: l.RepoID, Workflow: path, Job: j.Name}); err != nil {
			return err
		}
		s.touch(key) // a file's own time is less exact
		if err := remove(s.file(key, ".full")); err != nil {
			return err
		}
		// A Reset since the first look may have come before there was a disk to delete.
		if err := reset(); err != nil {
			return errors.Join(err, s.erase(key))
		}
		return nil
	}, l.file)
}

func (s *Store) trusted(j runner.Job) (err error) {
	for range 3 {
		if err = s.o.Trusted(s.ctx, j); err == nil || errors.Is(err, errUntrusted) {
			return err
		}
		select {
		case <-s.ctx.Done():
			return s.ctx.Err()
		case <-time.After(s.retry):
		}
	}
	return err
}

// check makes sure that a job's changes fit the disk as it is now.
func (s *Store) check(l *lease, key string) error {
	now, err := look(s.file(key, ".img"))
	if err != nil || now.ino != l.Inode || now.written != l.Written {
		return errors.New("the disk it started from was changed or removed")
	}
	f, err := os.Open(l.file)
	if err != nil {
		return err
	}
	defer f.Close()
	total, err := measure(f, now.size)
	if err != nil {
		return err
	}
	return s.space(int(total>>20) + 1)
}

// change updates a disk's files with f, and then writes changes that wait to the
// disk. The given files are written out first, while the disk stays usable.
func (s *Store) change(key string, f func() error, files ...string) error {
	s.saving.Lock()
	defer s.saving.Unlock()
	for _, p := range files {
		if err := flush(p); err != nil {
			return err
		}
	}
	if err := s.lock(s.ctx, key); err != nil {
		return err
	}
	err := f()
	applied := false
	if err == nil {
		applied = s.settle(key)
	}
	s.unlock(key)
	if applied {
		s.finish(key)
	}
	return err
}

// settle writes waiting changes to a disk if nobody reads it, and reports
// whether finish must follow. Callers hold the disk's lock.
//
// The changes stay in .redo until the disk is safely written. A crash in between
// may leave the disk half changed, but nobody gets it before open has repeated
// the changes. VMs that got the disk after settle are not disturbed by that:
// repeating writes only what is there already.
func (s *Store) settle(key string) bool {
	img, next, redo := s.file(key, ".img"), s.file(key, ".next"), s.file(key, ".redo")
	if exists(redo) { // interrupted before
		if !s.write(key) || !s.finish(key) {
			return false
		}
	}
	have, err := look(img)
	if err != nil || have.links > 1 || !exists(next) {
		return false
	}
	return move(next, redo) == nil && s.write(key)
}

func (s *Store) write(key string) bool {
	in, err := os.Open(s.file(key, ".redo"))
	if err != nil {
		return s.broken(key, err)
	}
	defer in.Close()
	out, err := os.OpenFile(s.file(key, ".img"), os.O_WRONLY, 0)
	if err != nil {
		return s.broken(key, err)
	}
	if err := errors.Join(apply(in, out), out.Close()); err != nil {
		return s.broken(key, err)
	}
	return true
}

// finish makes a change permanent, which can take long.
func (s *Store) finish(key string) bool {
	err := flush(s.file(key, ".img"))
	if errors.Is(err, fs.ErrNotExist) {
		return false // removed to make room
	}
	if err = errors.Join(err, remove(s.file(key, ".redo"))); err != nil {
		return s.broken(key, err)
	}
	return true
}

func (s *Store) broken(key string, err error) bool {
	s.o.Log.Error("a cache could not be updated, so it is removed", "error", errors.Join(err, s.erase(key)))
	return false
}

// Trim deletes the least recently used caches until all of them fit their limit
// and needMB can be used without going below the floor. Disks that VMs read stay,
// because deleting them would free nothing yet. The error says that needMB are
// not there.
//
// If it is the space that lacks, what ended jobs left and nobody has decided on
// goes as well: first what is too large to be kept anyway, the rest at the end.
func (s *Store) Trim(needMB int) error {
	for {
		err := s.space(needMB)
		switch {
		case err != nil && s.dropLeft(int64(s.o.MaxMB)<<20):
		case (err != nil || s.used() > int64(s.o.LimitMB)<<20) && s.evict():
		case err != nil && (s.dropLeft(0) || s.dropWaiting()):
		default:
			return err
		}
	}
}

func (s *Store) space(needMB int) error {
	free, err := s.freeMB(s.o.Dir)
	if err == nil && free < s.o.KeepDiskMB+needMB {
		err = fmt.Errorf("not enough disk space for a cache: %d MB are free, %d MB are needed, and %d MB must stay free", free, needMB, s.o.KeepDiskMB)
	}
	return err
}

// used leaves out changes that wait to be written: they are gone in a while, and
// other jobs' caches must not go for them as long as the disk has room.
func (s *Store) used() (sum int64) {
	paths, _ := filepath.Glob(s.dir("disks", "*", "*.img"))
	for _, p := range paths {
		if f, err := look(p); err == nil {
			sum += f.used
		}
	}
	return sum
}

func (s *Store) evict() bool {
	for _, key := range s.keys("*") {
		if !s.tryLock(key) {
			continue
		}
		have, err := look(s.file(key, ".img"))
		if err != nil || have.links > 1 {
			s.unlock(key)
			continue
		}
		e, _ := s.entry(key)
		err = s.erase(key)
		s.unlock(key)
		if err == nil {
			s.o.Log.Info("removed a cache to make room", "repo", e.Repo, "job", e.Job, "last_used", e.Used)
			return true
		}
		s.o.Log.Error("cannot remove a cache", "error", err)
	}
	return false
}

// erase removes the disk before its changes: a half-changed disk without its
// .redo would look like a good one.
func (s *Store) erase(key string) error {
	if err := remove(s.file(key, ".img")); err != nil {
		return err
	}
	return remove(s.file(key, ".redo"), s.file(key, ".next"), s.file(key, ".json"), s.file(key, ".full"))
}

// Reset deletes all caches of a repo, or of all repos for "", for when one may be
// poisoned. Running jobs
// go on with what they have, and nothing of theirs is kept.
func (s *Store) Reset(repo string) error {
	var errs []error
	s.mu.Lock()
	for _, l := range s.leases {
		if repo == "" || strings.EqualFold(l.Job.Repo, repo) {
			l.Discard = true
			errs = append(errs, config.WriteJSON(s.jobFile(l.Runner), l))
		}
	}
	s.mu.Unlock()
	folder := "*"
	if repo != "" {
		folder = hash(strings.ToLower(repo))
	}
	refused, _ := filepath.Glob(s.dir("disks", folder, "*.full"))
	errs = append(errs, remove(refused...))
	for _, key := range s.keys(folder) {
		if err := s.lock(s.ctx, key); err != nil {
			return errors.Join(append(errs, err)...)
		}
		errs = append(errs, s.erase(key))
		s.unlock(key)
	}
	return errors.Join(errs...)
}
