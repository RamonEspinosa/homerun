// Package drivetest finds out whether a drive survives what jobs do to it: large
// and scattered writes, reads, and small synced writes, all at once. A drive with
// too little power or a bad USB bridge often works until then.
package drivetest

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	mrand "math/rand/v2"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	block = 1 << 20
	small = 64 << 10
)

// direct keeps the machine's memory out of the way: without it, reads would be
// answered without the drive. Not every file system can do it.
var direct int

// Options for Run. Say gets a line now and then.
type Options struct {
	For   time.Duration
	Stall time.Duration // an answer that takes longer fails the drive; see patience
	Size  int64         // of the large file
	Every time.Duration // between two lines
	Say   func(string)

	during func(kind string) // in tests, a part of each access
}

// patience is how many times Stall a sync may take. It is many requests, waits for
// those of others, and has the drive empty its own memory, so a slow drive can take
// long without a fault. One that hangs is noticed by the other kinds, too.
const patience = 3

// access is one of the kinds of access that go on at the same time.
type access struct {
	kind  string
	stall time.Duration
	began atomic.Int64 // since the start, in ns; 0 when it does nothing
	worst atomic.Int64
	bytes atomic.Int64
}

type run struct {
	Options
	start  time.Time
	seed   uint64
	filled atomic.Int64 // of the large file, from its start
	write  access
	read   access
	sync   access
	last   access
}

// Run tests the drive that dir is on, and leaves nothing behind if it passes. It
// returns as soon as the drive stops answering: a call to such a drive can hang
// for minutes, and nothing can interrupt it.
func Run(ctx context.Context, dir string, o Options) error {
	r := &run{Options: o, start: time.Now()}
	r.write.kind, r.read.kind, r.sync.kind = "writing", "reading", "a small synced write"
	r.last.kind = "finishing"
	r.write.stall, r.read.stall, r.sync.stall, r.last.stall = o.Stall, o.Stall, patience*o.Stall, patience*o.Stall
	r.Size = max(r.Size/block, 4) * block
	var seed [8]byte
	_, _ = rand.Read(seed[:])
	r.seed = binary.NativeEndian.Uint64(seed[:]) // so that data of an earlier test is no answer
	work, cancel := context.WithTimeout(ctx, o.For)
	defer cancel()
	large, notes := filepath.Join(dir, "large"), filepath.Join(dir, "small")
	failed := make(chan error, 4)
	ended := make(chan struct{})
	go func() {
		var wg sync.WaitGroup
		for _, f := range []func() error{
			func() error { return r.writes(work, large) },
			func() error { return r.reads(work, large) },
			func() error { return r.syncs(work, notes) },
		} {
			wg.Go(func() {
				if err := f(); err != nil {
					failed <- err
					cancel()
				}
			})
		}
		wg.Wait()
		if err := r.do(&r.last, func() error { return errors.Join(os.Remove(large), os.Remove(notes)) }); err != nil {
			failed <- err
		}
		close(ended)
	}()
	if err := r.watch(ended, failed); err != nil {
		return err
	}
	return ctx.Err()
}

func (r *run) do(a *access, f func() error) error {
	began := time.Since(r.start)
	a.began.Store(int64(began))
	if r.during != nil {
		r.during(a.kind)
	}
	err := f()
	a.worst.Store(max(a.worst.Load(), int64(time.Since(r.start)-began)))
	a.began.Store(0)
	if err != nil {
		return fmt.Errorf("the drive failed while %s: %w", a.kind, err)
	}
	return nil
}

// watch looks from outside, because whoever talks to the drive may hang.
func (r *run) watch(ended <-chan struct{}, failed <-chan error) error {
	tick := time.NewTicker(min(r.Every, r.Stall) / 5)
	defer tick.Stop()
	said := time.Now()
	var wrote, read int64
	var slowest float64 = -1
	for {
		select {
		case err := <-failed:
			return err
		case <-ended:
			select {
			case err := <-failed:
				return err
			default:
			}
			r.Say(fmt.Sprintf("Longest waits: writing %v, reading %v, a small synced write %v. Slowest writing: %.0f MB/s",
				worst(&r.write), worst(&r.read), worst(&r.sync), max(slowest, 0)))
			return nil
		case <-tick.C:
		}
		silent := time.Duration(0)
		for _, a := range []*access{&r.write, &r.read, &r.sync, &r.last} {
			if began := a.began.Load(); began > 0 {
				d := time.Since(r.start) - time.Duration(began)
				if d > a.stall {
					return fmt.Errorf("the drive stopped answering: %s has taken %v", a.kind, d.Round(time.Second/10))
				}
				silent = max(silent, d)
			}
		}
		past := time.Since(said)
		if past < r.Every {
			continue
		}
		w, d := r.write.bytes.Load(), r.read.bytes.Load()
		speed := float64(w-wrote) / 1e6 / past.Seconds()
		if slowest < 0 || speed < slowest {
			slowest = speed
		}
		line := fmt.Sprintf("%6v  writing %4.0f MB/s, reading %4.0f MB/s", time.Since(r.start).Round(time.Second), speed, float64(d-read)/1e6/past.Seconds())
		if silent > r.Stall/4 {
			line += fmt.Sprintf("  NO ANSWER for %v", silent.Round(time.Second))
		}
		r.Say(line)
		said, wrote, read = time.Now(), w, d
	}
}

func worst(a *access) time.Duration {
	return time.Duration(a.worst.Load()).Round(10 * time.Millisecond)
}

func open(path string, flags int) (*os.File, error) {
	f, err := os.OpenFile(path, flags|direct, 0o600)
	if errors.Is(err, syscall.EINVAL) {
		f, err = os.OpenFile(path, flags, 0o600)
	}
	return f, err
}

// buffer is aligned to pages, as direct access needs.
func buffer() ([]byte, error) {
	return syscall.Mmap(-1, 0, block, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
}

// writes goes through the file from start to end, again and again, and in between
// to places all over what is there.
func (r *run) writes(ctx context.Context, path string) error {
	buf, err := buffer()
	if err != nil {
		return err
	}
	defer func() { _ = syscall.Munmap(buf) }()
	var f *os.File
	if err := r.do(&r.write, func() (err error) { f, err = open(path, os.O_CREATE|os.O_RDWR); return err }); err != nil {
		return err
	}
	defer f.Close()
	put := func(at int64, n int) error {
		r.fill(buf[:n], at)
		err := r.do(&r.write, func() error { _, err := f.WriteAt(buf[:n], at); return err })
		r.write.bytes.Add(int64(n))
		return err
	}
	for at := int64(0); ctx.Err() == nil; at = (at + block) % r.Size {
		if err := put(at, block); err != nil {
			return err
		}
		r.filled.Store(max(r.filled.Load(), at+block))
		if err := put(mrand.Int64N(r.filled.Load()/small)*small, small); err != nil {
			return err
		}
	}
	return r.do(&r.last, f.Sync)
}

// reads compares what comes back with what was written.
func (r *run) reads(ctx context.Context, path string) error {
	buf, err := buffer()
	if err != nil {
		return err
	}
	defer func() { _ = syscall.Munmap(buf) }()
	var f *os.File
	for ctx.Err() == nil {
		n := r.filled.Load() / block
		if n == 0 {
			time.Sleep(time.Millisecond)
			continue
		}
		if f == nil {
			if err := r.do(&r.read, func() (err error) { f, err = open(path, os.O_RDONLY); return err }); err != nil {
				return err
			}
			defer f.Close()
		}
		at := mrand.Int64N(n) * block
		if err := r.do(&r.read, func() error { _, err := f.ReadAt(buf, at); return err }); err != nil {
			return err
		}
		if !r.same(buf, at) {
			return errors.New("the drive returned other data than was written to it")
		}
		r.read.bytes.Add(block)
	}
	return nil
}

func (r *run) syncs(ctx context.Context, path string) error {
	var f *os.File
	if err := r.do(&r.sync, func() (err error) { f, err = os.Create(path); return err }); err != nil {
		return err
	}
	defer f.Close()
	text := make([]byte, 100)
	for ctx.Err() == nil {
		if err := r.do(&r.sync, func() error { _, err := f.WriteAt(text, 0); return errors.Join(err, f.Sync()) }); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
		case <-time.After(200 * time.Millisecond):
		}
	}
	return nil
}

// word is what belongs at a place in the large file. It depends on nothing else,
// so it can be written again while it is read.
func (r *run) word(at int64) uint64 { return (uint64(at) + r.seed) * 0x9e3779b97f4a7c15 }

func (r *run) fill(b []byte, at int64) {
	for i := 0; i < len(b); i += 8 {
		binary.NativeEndian.PutUint64(b[i:], r.word(at+int64(i)))
	}
}

func (r *run) same(b []byte, at int64) bool {
	for i := 0; i < len(b); i += 8 {
		if binary.NativeEndian.Uint64(b[i:]) != r.word(at+int64(i)) {
			return false
		}
	}
	return true
}
