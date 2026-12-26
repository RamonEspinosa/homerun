package service

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/network/block"
)

// halfWritten matches files that were being written, under names that nothing
// reads. A power cut leaves them behind, and nobody else would delete them.
func halfWritten(p config.Paths, exe string) []string {
	return []string{
		filepath.Join(p.ConfigDir, ".tmp-*"), filepath.Join(p.StateDir, ".tmp-*"),
		filepath.Join(p.StateDir, "*-vms", "vms", ".tmp-*"), filepath.Join(p.StateDir, "*-vms", "logs", ".tmp-*"),
		filepath.Join(p.StateDir, "*-vms", "cache", "clear", ".tmp-*"),
		filepath.Join(p.StateDir, "mac", ".tmp-*"), filepath.Join(p.StateDir, "mac", "runs", ".tmp-*"),
		filepath.Join(p.StateDir, "updates", "next", "image", ".tmp-*"),
		filepath.Join(p.StateDir, "updates", "previous", ".*.new-*"),
		filepath.Join(p.StateDir, "tools", ".new-*"), filepath.Join(p.StateDir, "runner", ".tmp-*"),
		filepath.Join(block.State, "images", ".new-*"),
		filepath.Join(filepath.Dir(exe), "."+filepath.Base(exe)+"*.new-*"),
	}
}

// tidy deletes what is still there, unchanged, some time after the start: a
// file's age cannot be trusted while the clock may be wrong, and a command could
// be writing one right now.
func tidy(ctx context.Context, patterns []string, wait time.Duration, log *slog.Logger) {
	seen := map[string]os.FileInfo{}
	for _, pattern := range patterns {
		all, _ := filepath.Glob(pattern)
		for _, f := range all {
			if i, err := os.Lstat(f); err == nil && i.Mode().IsRegular() {
				seen[f] = i
			}
		}
	}
	if len(seen) == 0 {
		return
	}
	select {
	case <-ctx.Done():
		return
	case <-time.After(wait):
	}
	for f, old := range seen {
		if i, err := os.Lstat(f); err == nil && os.SameFile(i, old) && i.Size() == old.Size() && i.ModTime().Equal(old.ModTime()) {
			if err := os.Remove(f); err == nil {
				log.Info("deleted a file left half-written", "file", f)
			}
		}
	}
}
