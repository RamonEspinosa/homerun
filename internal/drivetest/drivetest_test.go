package drivetest

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func options(lines *[]string) Options {
	return Options{For: 400 * time.Millisecond, Stall: 20 * time.Second, Every: 100 * time.Millisecond, Size: 8 << 20,
		Say: func(s string) { *lines = append(*lines, s) }}
}

func TestAGoodDrivePasses(t *testing.T) {
	var said []string
	dir := t.TempDir()
	if err := Run(t.Context(), dir, options(&said)); err != nil {
		t.Fatal(err)
	}
	if text := strings.Join(said, "\n"); !strings.Contains(text, "MB/s") || !strings.Contains(text, "Longest waits") {
		t.Error(text)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Error("left behind:", left)
	}
	stopped, stop := context.WithCancel(t.Context())
	stop()
	if err := Run(stopped, dir, options(&said)); !errors.Is(err, context.Canceled) {
		t.Error("an interrupted test passed:", err)
	}
}

// Each kind of access can be the one that hangs, for ever.
func TestADriveThatStopsAnsweringIsNoticedAtOnce(t *testing.T) {
	for _, kind := range []string{"writing", "reading", "a small synced write"} {
		var said []string
		o := options(&said)
		o.For, o.Stall = time.Hour, 2*time.Second
		hang := make(chan struct{})
		began := time.Now()
		o.during = func(k string) {
			if k == kind && time.Since(began) > 200*time.Millisecond {
				<-hang
			}
		}
		done := make(chan error, 1)
		go func() { done <- Run(t.Context(), t.TempDir(), o) }()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "stopped answering: "+kind) {
				t.Errorf("%s: %v", kind, err)
			}
			if text := strings.Join(said, "\n"); !strings.Contains(text, "NO ANSWER") {
				t.Errorf("%s: no line said so:\n%s", kind, text)
			}
		case <-time.After(30 * time.Second):
			t.Errorf("%s: still waiting", kind)
		}
		t.Cleanup(func() { close(hang) })
	}
}

// A sync on a slow drive can take far longer than one request.
func TestASlowSyncIsNoFault(t *testing.T) {
	var said []string
	o := options(&said)
	o.For, o.Stall = 2500*time.Millisecond, time.Second
	o.during = func(k string) {
		if k == "a small synced write" || k == "finishing" {
			time.Sleep(1700 * time.Millisecond)
		}
	}
	if err := Run(t.Context(), t.TempDir(), o); err != nil {
		t.Error(err)
	}
}

func TestWrongDataIsNoticed(t *testing.T) {
	r := &run{seed: 7}
	b := make([]byte, block)
	r.fill(b, 5*block)
	if !r.same(b, 5*block) || r.same(b, 6*block) {
		t.Error("a place is mistaken for another")
	}
	b[block-1] ^= 1
	if r.same(b, 5*block) {
		t.Error("a changed bit goes unnoticed")
	}
}
