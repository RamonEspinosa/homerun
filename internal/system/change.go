package system

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// change is one thing done to the system. The dry run prints the same list that
// a real run works through, so the two cannot differ.
type change struct {
	say    string
	detail string // such as a file's content
	// done reports that nothing needs to be done. nil means that it is needed
	// whenever another change is.
	done func() bool
	do   func() error
}

func allDone(all []change) bool {
	for _, c := range all {
		if c.done != nil && !c.done() {
			return false
		}
	}
	return true
}

func doAll(all []change) error {
	for _, c := range all {
		if c.done != nil && c.done() {
			continue
		}
		if err := c.do(); err != nil {
			return fmt.Errorf("%s: %w", c.say, err)
		}
	}
	return nil
}

// preview lists what doAll would do now.
func preview(all []change) string {
	var b strings.Builder
	if allDone(all) {
		return ""
	}
	for _, c := range all {
		if c.say == "" || c.done != nil && c.done() {
			continue
		}
		b.WriteString("  " + c.say + "\n")
		for line := range strings.Lines(c.detail) {
			b.WriteString("      " + strings.TrimRight(line, "\n") + "\n")
		}
	}
	return b.String()
}

// Replaced in tests, which have only one user.
var (
	chown   = os.Lchown
	ownedBy = func(_ string, i fs.FileInfo, uid, gid int) bool {
		st, ok := i.Sys().(*syscall.Stat_t)
		return ok && int(st.Uid) == uid && int(st.Gid) == gid
	}
)

func command(name string, args ...string) change {
	return change{say: "run: " + name + " " + strings.Join(args, " "), do: func() error { return run(name, args...) }}
}

// folder makes one that belongs to the given user and group.
func folder(path string, uid, gid int, mode fs.FileMode) change {
	return change{
		say: fmt.Sprintf("create the folder %s (owner %d, group %d, mode %s)", path, uid, gid, mode),
		done: func() bool {
			i, err := os.Lstat(path)
			if err != nil {
				return false
			}
			return i.IsDir() && ownedBy(path, i, uid, gid) && i.Mode() == mode|fs.ModeDir
		},
		do: func() error {
			if err := os.MkdirAll(path, 0o755); err != nil {
				return err
			}
			// The mode last: changing the owner can clear parts of it.
			return errors.Join(chown(path, uid, gid), os.Chmod(path, mode))
		},
	}
}

// file puts content in place in one step, so nothing ever sees half of it, even
// after a power cut. It belongs to root. The
// content is read once, when it is needed.
func file(path string, mode fs.FileMode, what string, content func() ([]byte, error)) change {
	return change{
		say: fmt.Sprintf("write %s (mode %04o)%s", path, mode, what),
		done: func() bool {
			want, err := content()
			if err != nil {
				return false
			}
			have, err := os.ReadFile(path)
			i, statErr := os.Lstat(path)
			return err == nil && statErr == nil && i.Mode() == mode && ownedBy(path, i, 0, 0) && bytes.Equal(have, want)
		},
		do: func() error {
			raw, err := content()
			if err != nil {
				return err
			}
			f, err := os.CreateTemp(filepath.Dir(path), ".new-*")
			if err != nil {
				return err
			}
			defer os.Remove(f.Name())
			_, err = f.Write(raw)
			if err := errors.Join(err, chown(f.Name(), 0, 0), f.Chmod(mode), f.Sync(), f.Close()); err != nil {
				return err
			}
			return os.Rename(f.Name(), path)
		},
	}
}

func textFile(path, content string) change {
	c := file(path, 0o644, "", func() ([]byte, error) { return []byte(content), nil })
	c.detail = content
	return c
}

// remove deletes a file or folder that is ours.
func remove(path string) change {
	return change{
		say:  "delete " + path,
		done: func() bool { _, err := os.Lstat(path); return errors.Is(err, fs.ErrNotExist) },
		do:   func() error { return os.RemoveAll(path) },
	}
}
