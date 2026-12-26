//go:build linux

package firecracker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/RamonEspinosa/homerun/internal/cache"
	"github.com/RamonEspinosa/homerun/internal/runner"
)

// CacheDir is where caches belong in Options.Dir. Forget deletes it.
const CacheDir = "cache"

// A missing cache can cost a job minutes, so a job waits for one as long as the
// guest does: that goes on without after 60 seconds.
const (
	// The disk must be found by then. Another job's changes may still be written
	// to it, which can take most of this on a slow disk.
	attachTime = 48 * time.Second
	// The VM must have it by then.
	swapTime = 57 * time.Second
)

// How long a job waits for GitHub to say which one it is, if there is no cache
// that may be its own, and if there is one.
const (
	jobKnown       = 15 * time.Second
	jobKnownCached = 35 * time.Second
)

// Drives of the cache, in the order the contract gives them.
const (
	cacheDrive = "cache"
	baseDrive  = "cache_base" // Firecracker's API refuses names with other signs than letters, digits and _
)

// caches reports whether new VMs get drives for a cache disk.
func (b *Backend) caches(s runner.Setup) bool { return b.o.Cache != nil && s.Cache }

func cacheDrives(engine string) []any {
	return []any{
		drive(cacheDrive, cache.DiskFile, false, engine),
		drive(baseDrive, cache.BaseFile, true, engine),
	}
}

// cacheAnswer tells the guest which disk it has now; null means none.
type cacheAnswer struct {
	Type  string     `json:"type"`
	Cache *cacheDisk `json:"cache"`
}

type cacheDisk struct {
	ID       string `json:"id"`
	Size     int64  `json:"size"`
	BaseSize int64  `json:"base_size,omitempty"`
}

// JobStarted notes which job a runner got, for the choice of its cache.
func (b *Backend) JobStarted(name string, j runner.Job) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.jobs[name] = j
	b.runnerHeard(name)
	for _, v := range b.vms {
		if v.Runner == name {
			v.Job = &j
			b.note(v)
		}
	}
}

// giveCache answers a guest whose job has started. It always answers, because
// the job waits for that.
func (v *vm) giveCache(ctx context.Context) {
	v.mu.Lock()
	again := v.asked
	v.asked = true
	v.mu.Unlock()
	if again {
		return
	}
	v.asks <- struct{}{} // never blocks: this comes once
	began := time.Now()
	d, err := v.attachCache(ctx)
	answer := cacheAnswer{Type: "cache"}
	if err != nil {
		v.b.o.Log.Warn("a job runs without a cache", "runner", v.Runner, "reason", err)
		v.setUse(runner.CacheNone)
	} else {
		answer.Cache = &cacheDisk{d.ID, d.Size, d.BaseSize}
		v.given = []any{"runner", v.Runner, "seconds", time.Since(began).Seconds(), "steps", d.Took.String()}
	}
	if err := v.c.send(answer); err != nil {
		v.b.o.Log.Warn("could not tell a VM about its cache", "runner", v.Runner, "error", err)
	}
}

// mounted logs what became of the cache that a VM was sent: the guest may have
// stopped waiting, or not be able to use it. This is the guest's word, so it
// is for people only.
func (v *vm) mounted(state string) {
	if v.given == nil {
		return
	}
	switch state {
	case "warm", "new", "reset":
		v.b.o.Log.Info("a job got its cache", append(v.given, "state", state)...)
		v.setUse(map[bool]string{true: runner.CacheUsed, false: runner.CacheEmpty}[state == "warm"])
	default:
		v.setUse(runner.CacheNone)
		v.b.o.Log.Warn("a job runs without a cache", append(v.given, "reason", "the VM had stopped waiting for it, or could not use it")...)
	}
	v.given = nil
}

func (v *vm) attachCache(ctx context.Context) (cache.Disk, error) {
	if v.b.o.Cache == nil {
		return cache.Disk{}, errors.New("this machine has no caches")
	}
	swap, cancel := context.WithTimeout(ctx, swapTime)
	defer cancel()
	ctx, cancel = context.WithTimeout(ctx, v.b.attachTime)
	defer cancel()
	wait := v.b.jobKnown
	if v.b.o.Cache.Has(v.Target) {
		wait = v.b.jobKnownCached
	}
	j, err := v.b.job(ctx, v.Runner, wait)
	if err != nil {
		return cache.Disk{}, err
	}
	d, err := v.b.o.Cache.Attach(ctx, v.Runner, v.Target, v.Dir, j)
	if err != nil {
		return d, err
	}
	// The names stay the same: this makes Firecracker open the new files.
	if d.BaseSize > 0 {
		err = patchDrive(swap, v.Dir, baseDrive, cache.BaseFile)
	}
	err = errors.Join(err, patchDrive(swap, v.Dir, cacheDrive, cache.DiskFile))
	d.Took.Done("firecracker")
	return d, err
}

// job waits for GitHub's word on what a runner is doing.
func (b *Backend) job(ctx context.Context, name string, wait time.Duration) (runner.Job, error) {
	for end := time.Now().Add(wait); ; {
		b.mu.Lock()
		j, ok := b.jobs[name]
		b.mu.Unlock()
		if ok {
			return j, nil
		}
		if time.Now().After(end) {
			return j, errors.New("GitHub did not say in time which job it is")
		}
		select {
		case <-ctx.Done():
			return j, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// collectCache takes the disk of a VM whose process has ended.
func (v *vm) collectCache() {
	if v.b.o.Cache == nil {
		return
	}
	v.mu.Lock()
	clean := v.finished && v.clean && v.why == nil
	v.mu.Unlock()
	if err := v.b.o.Cache.Collect(v.Runner, v.Dir, clean); err != nil {
		v.b.o.Log.Warn("could not keep a cache", "runner", v.Runner, "error", err)
	}
}

// dropCache forgets a VM that is gone. A disk that was collected is not affected.
func (b *Backend) dropCache(v *vm) {
	b.mu.Lock()
	delete(b.jobs, v.Runner)
	b.mu.Unlock()
	if b.o.Cache != nil && v.Runner != "" {
		_ = b.o.Cache.Collect(v.Runner, v.Dir, false)
	}
}

// trimCaches makes room by removing caches. It reports whether there is room.
func (b *Backend) trimCaches(needMB int) bool {
	return b.o.Cache != nil && b.o.Cache.Trim(needMB) == nil
}

// Saving reports whether caches of ended jobs are still being saved.
func (b *Backend) Saving() bool { return b.o.Cache != nil && b.o.Cache.Saving() }

// Refused says whose caches are too large to be kept.
func (b *Backend) Refused() []string {
	if b.o.Cache == nil {
		return nil
	}
	return b.o.Cache.Refused()
}

// MakeRoom removes caches until needMB can be used, if it can.
func (b *Backend) MakeRoom(needMB int) { b.trimCaches(needMB) }

// patchDrive makes Firecracker open a drive's file again.
func patchDrive(ctx context.Context, dir, id, path string) error {
	f, err := os.Open(dir) // see dial for why not by its path
	if err != nil {
		return err
	}
	defer f.Close()
	client := http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", fmt.Sprintf("/proc/self/fd/%d/api.sock", f.Fd()))
		}}}
	raw, err := json.Marshal(map[string]string{"drive_id": id, "path_on_host": path})
	if err != nil {
		return err
	}
	q, err := http.NewRequestWithContext(ctx, http.MethodPatch, "http://firecracker/drives/"+id, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	q.Header.Set("Content-Type", "application/json")
	r, err := client.Do(q)
	if err != nil {
		return fmt.Errorf("swapping a disk of %s: %w", filepath.Base(dir), err)
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusNoContent {
		why, _ := io.ReadAll(io.LimitReader(r.Body, 500))
		return fmt.Errorf("Firecracker refused to swap a disk: %s %s", r.Status, bytes.TrimSpace(why))
	}
	return nil
}
