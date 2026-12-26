package image

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/disk"
)

// ErrNone means that a folder holds no image at all.
var ErrNone = errors.New("there is no VM image")

// Dir is where the image that VMs start from is installed.
func Dir(p config.Paths) string { return filepath.Join(p.StateDir, "image") }

// BuildDir is where image/build.sh leaves the image for this machine.
func BuildDir() (string, error) {
	work := os.Getenv("HOMERUN_BUILD_DIR")
	if work == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		work = filepath.Join(home, ".cache", "homerun-build")
	}
	return filepath.Join(work, "out", Arch()), nil
}

// Repair finishes or undoes an installation that was cut short, such as by a
// power cut. Nobody may be installing one meanwhile.
func Repair(dir string) error {
	next, old := dir+".new", dir+".old"
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		if err := os.Rename(old, dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return errors.Join(os.RemoveAll(next), os.RemoveAll(old))
}

// Install checks the image in from and puts it in to, replacing an older one
// only when the new one is complete. It says whether anything changed. The disks
// are linked if possible, because they are large: a build replaces them by new
// files. It writes the manifest in place, so that one is always copied. VMs that
// already run keep the old files.
func Install(from, to string) (Image, bool, error) {
	if _, err := os.Stat(filepath.Join(from, "manifest.json")); errors.Is(err, fs.ErrNotExist) {
		return Image{}, false, fmt.Errorf("%w in %s", ErrNone, from)
	}
	img, err := Open(from)
	if err != nil {
		return Image{}, false, err
	}
	if have, err := Open(to); err == nil && reflect.DeepEqual(have.Manifest, img.Manifest) {
		return have, false, nil
	}
	next, old := to+".new", to+".old"
	defer os.RemoveAll(next)
	if err := errors.Join(os.RemoveAll(next), os.RemoveAll(old), os.MkdirAll(next, 0o700)); err != nil {
		return Image{}, false, err
	}
	for _, name := range []string{"vmlinux", "rootfs.img"} {
		if err := place(filepath.Join(from, name), filepath.Join(next, name)); err != nil {
			return Image{}, false, fmt.Errorf("installing the VM image: %w", err)
		}
	}
	raw, err := os.ReadFile(filepath.Join(from, "manifest.json"))
	if err == nil {
		err = config.WriteFile(filepath.Join(next, "manifest.json"), raw)
	}
	if err != nil {
		return Image{}, false, fmt.Errorf("installing the VM image: %w", err)
	}
	if _, err := Open(next); err != nil {
		return Image{}, false, err
	}
	if err := os.Rename(to, old); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return Image{}, false, err
	}
	if err := os.Rename(next, to); err != nil {
		return Image{}, false, errors.Join(err, os.Rename(old, to))
	}
	img, err = Open(to)
	return img, true, errors.Join(err, os.RemoveAll(old))
}

// place makes a file appear elsewhere: as a hard link, else as a copy that
// shares its disk blocks, else as a real copy.
func place(from, to string) error {
	if os.Link(from, to) == nil {
		return nil
	}
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	if clone(out, in) == nil {
		return out.Close()
	}
	if _, err := disk.Room(filepath.Dir(to), "the VM image", int(info.Size()>>20)+1, disk.KeepMB); err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	return errors.Join(out.Sync(), out.Close())
}

// Uninstall deletes an installed image, and nothing else in its folder. An
// installation that was cut short can have left more folders.
func Uninstall(dir string) error {
	var errs []error
	for _, d := range []string{dir, dir + ".new", dir + ".old"} {
		for _, name := range []string{"vmlinux", "rootfs.img", "manifest.json"} {
			if err := os.Remove(filepath.Join(d, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
		}
		_ = os.Remove(d)
	}
	return errors.Join(errs...)
}
