//go:build linux

package cache

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
)

// A changes file is a persistent snapshot store of the Linux device mapper
// (drivers/md/dm-snap-persistent.c), written by the VM: the blocks a job
// changed, and where on the base disk they belong.
//
//	chunk 0:       header
//	then, repeated: one chunk of pairs (chunk on the base, chunk in this file),
//	               followed by the data chunks that these pairs name
//
// The VM is not trusted, so every number is checked before it is used. The data
// itself is only copied, never interpreted.
const (
	changesMagic   = 0x70416e53
	changesVersion = 1
	sector         = 512
)

// changesSize is how large a changes file must be for a job to be able to
// rewrite the whole base disk.
func changesSize(base int64) int64 { return base + base/128 + 2<<20 }

// walk calls f for each run of changed bytes: copy n bytes at from in the
// changes file to position to on the base disk. It refuses anything that would
// leave either file, and more data than the base disk has room for.
func walk(changes io.ReaderAt, size, base int64, f func(to, from, n int64) error) error {
	head := make([]byte, 16)
	if _, err := changes.ReadAt(head, 0); err != nil {
		return err
	}
	le := binary.LittleEndian
	if le.Uint32(head) != changesMagic || le.Uint32(head[8:]) != changesVersion {
		return errors.New("the changes have an unknown format")
	}
	if le.Uint32(head[4:]) != 1 {
		return errors.New("the VM gave up recording changes")
	}
	chunk := int64(le.Uint32(head[12:])) * sector
	if chunk < 4096 || chunk > 1<<20 || chunk&(chunk-1) != 0 || base%chunk != 0 {
		return fmt.Errorf("the changes have an impossible block size (%d)", chunk)
	}
	var to, from, n, total int64
	flush := func() error {
		if n == 0 {
			return nil
		}
		return f(to, from, n)
	}
	table := make([]byte, chunk)
	for at := chunk; ; at += chunk * (chunk/16 + 1) {
		if at > size-chunk {
			return errors.New("the list of changes has no end")
		}
		if _, err := changes.ReadAt(table, at); err != nil {
			return err
		}
		for e := table; len(e) > 0; e = e[16:] {
			old, now := le.Uint64(e), le.Uint64(e[8:])
			if now == 0 {
				return flush()
			}
			if old >= uint64(base/chunk) || now >= uint64(size/chunk) {
				return errors.New("a change lies outside the disk")
			}
			if total += chunk; total > base {
				return errors.New("there are more changes than the disk has room for")
			}
			t, s := int64(old)*chunk, int64(now)*chunk
			if n > 0 && t == to+n && s == from+n {
				n += chunk
				continue
			}
			if err := flush(); err != nil {
				return err
			}
			to, from, n = t, s, chunk
		}
	}
}

// measure checks a changes file completely and returns how much it holds.
func measure(changes *os.File, base int64) (total int64, err error) {
	info, err := changes.Stat()
	if err != nil {
		return 0, err
	}
	err = walk(changes, info.Size(), base, func(_, _, n int64) error { total += n; return nil })
	return total, err
}

// apply writes the changes to the base disk. Doing it again changes nothing, so
// after a crash it is simply repeated.
func apply(changes, base *os.File) error {
	info, err := changes.Stat()
	if err != nil {
		return err
	}
	disk, err := base.Stat()
	if err != nil {
		return err
	}
	buf := make([]byte, 1<<20)
	return walk(changes, info.Size(), disk.Size(), func(to, from, n int64) error {
		_, err := io.CopyBuffer(struct{ io.Writer }{io.NewOffsetWriter(base, to)}, struct{ io.Reader }{io.NewSectionReader(changes, from, n)}, buf)
		return err
	})
}
