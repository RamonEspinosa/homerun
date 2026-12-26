// Package image finds the files a job VM is started from and checks them: the
// VM image (image/README.md) against its manifest, and the programs against the
// checksums built into this one.
//
// It only looks in local folders. Package release downloads images; there the
// manifest comes from this repository, not from the download. A manifest that
// lies next to the files only finds damage.
package image

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"sync"
	"syscall"
	"time"
)

// Contract is the newest version of docs/vm-contract.md that this program speaks. It
// speaks all from OldestContract on: an image of the first version has GitHub's runner
// inside, and one of the second has none.
const (
	OldestContract = 1
	Contract       = 2
)

// Speaks reports whether this program can start VMs of a version of the contract.
func Speaks(contract int) bool { return OldestContract <= contract && contract <= Contract }

// File is a file's expected content.
type File struct {
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Manifest is the part of manifest.json that is used here.
type Manifest struct {
	Contract      int    `json:"contract"`
	Arch          string `json:"arch"`
	ImageVersion  string `json:"image_version"`
	RunnerVersion string `json:"runner_version,omitempty"`
	// Runner is what an image without a runner needs, and nil for one that has it inside.
	Runner   *Runner         `json:"runner,omitempty"`
	BootArgs string          `json:"boot_args"`
	Files    map[string]File `json:"files"`
}

// Runner is a version of GitHub's runner, and what its archive at GitHub must be.
type Runner struct {
	Version string `json:"version"`
	File
}

// Image is a checked image.
type Image struct {
	Manifest
	Kernel, RootFS string
}

// Checksums of the programs in Firecracker's release v1.19.0 and slirp4netns
// v1.3.8, taken from the archives that image/versions.env pins.
//
//go:embed tools.json
var toolsJSON []byte

// Arch is this machine's name in manifests.
func Arch() string {
	if runtime.GOARCH == "amd64" {
		return "x86_64"
	}
	return runtime.GOARCH
}

// Peek reads an image's manifest and checks nothing.
func Peek(dir string) (m Manifest, err error) {
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err == nil {
		err = json.Unmarshal(raw, &m)
	}
	return m, err
}

// Versions are dates, with a number for a second one on the same day.
var versionRE = regexp.MustCompile(`^(\d{4})\.(\d{2})\.(\d{2})(?:\.(\d{1,3}))?$`)

func ValidVersion(v string) bool { return versionRE.MatchString(v) }

// Newer reports whether version a comes after b. One that is no date is older
// than any other.
func Newer(a, b string) bool {
	x, y := versionRE.FindStringSubmatch(a), versionRE.FindStringSubmatch(b)
	if x == nil || y == nil {
		return x != nil
	}
	for i := 1; i < len(x); i++ {
		m, _ := strconv.Atoi(x[i])
		n, _ := strconv.Atoi(y[i])
		if m != n {
			return m > n
		}
	}
	return false
}

// Made is the day in an image's version, or the zero time.
func (m Manifest) Made() time.Time {
	if x := versionRE.FindStringSubmatch(m.ImageVersion); x != nil {
		if t, err := time.Parse("2006.01.02", x[1]+"."+x[2]+"."+x[3]); err == nil {
			return t
		}
	}
	return time.Time{}
}

// Sum describes a file as it is now.
func Sum(path string) (File, error) {
	f, err := os.Open(path)
	if err != nil {
		return File{}, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	return File{Size: n, SHA256: hex.EncodeToString(h.Sum(nil))}, err
}

// Check reports whether a file has the expected content.
func Check(path string, want File) error { return check(path, want) }

// Open checks the image in a folder.
func Open(dir string) (Image, error) {
	img, err := open(dir)
	if err != nil {
		return Image{}, fmt.Errorf("the VM image in %s cannot be used: %w", dir, err)
	}
	return img, nil
}

func open(dir string) (Image, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return Image{}, err
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return Image{}, fmt.Errorf("manifest.json: %w", err)
	}
	switch {
	case !Speaks(m.Contract):
		return Image{}, fmt.Errorf("it speaks version %d of the VM contract, not %d to %d", m.Contract, OldestContract, Contract)
	case (m.Contract >= 2) != (m.Runner != nil) || m.Runner != nil && m.RunnerVersion != "":
		return Image{}, errors.New("manifest.json does not say whether GitHub's runner is in it")
	case m.Runner != nil && (m.Runner.Version == "" || m.Runner.Size <= 0 || len(m.Runner.SHA256) != 2*sha256.Size):
		return Image{}, errors.New("manifest.json has no checksum of GitHub's runner")
	case m.Arch != Arch():
		return Image{}, fmt.Errorf("it is for %q, and this machine is %s", m.Arch, Arch())
	case m.BootArgs == "":
		return Image{}, errors.New("manifest.json has no boot_args")
	}
	img := Image{Manifest: m, Kernel: filepath.Join(dir, "vmlinux"), RootFS: filepath.Join(dir, "rootfs.img")}
	for _, path := range []string{img.Kernel, img.RootFS} {
		if err := check(path, m.Files[filepath.Base(path)]); err != nil {
			return Image{}, err
		}
	}
	return img, nil
}

// Tool checks a program in a folder and returns its path.
func Tool(dir, name string) (string, error) {
	var pins map[string]map[string]File
	if err := json.Unmarshal(toolsJSON, &pins); err != nil {
		return "", err
	}
	want, ok := pins[Arch()][name]
	if !ok {
		return "", fmt.Errorf("there is no known version of %s for %s", name, Arch())
	}
	path := filepath.Join(dir, name)
	if err := check(path, want); err != nil {
		return "", fmt.Errorf("%s cannot be used: %w", name, err)
	}
	return path, nil
}

// ReadTool returns the content of a program. Unlike Tool, it checks the very
// bytes it returns, for a caller with more rights than the folder's owner.
func ReadTool(dir, name string) ([]byte, error) {
	var pins map[string]map[string]File
	if err := json.Unmarshal(toolsJSON, &pins); err != nil {
		return nil, err
	}
	want, ok := pins[Arch()][name]
	if !ok {
		return nil, fmt.Errorf("there is no known version of %s for %s", name, Arch())
	}
	f, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, want.Size+1))
	if err != nil {
		return nil, err
	}
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != want.SHA256 {
		return nil, fmt.Errorf("%s is not the expected version", name)
	}
	return raw, nil
}

// identity changes whenever a file's content could have.
type identity struct {
	dev, ino     uint64
	size         int64
	mtime, ctime int64
	sha256       string
}

// checked remembers good files: reading the image takes seconds, and it is
// looked at before every VM.
var checked sync.Map // path → identity

func check(path string, want File) error {
	if len(want.SHA256) != 2*sha256.Size {
		return fmt.Errorf("%s has no checksum", filepath.Base(path))
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() != want.Size {
		return fmt.Errorf("%s has %d bytes instead of %d", path, info.Size(), want.Size)
	}
	id := identity{size: info.Size(), mtime: info.ModTime().UnixNano(), sha256: want.SHA256}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		id.dev, id.ino, id.ctime = uint64(st.Dev), st.Ino, changed(st)
	}
	if old, ok := checked.Load(path); ok && old == id {
		return nil
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want.SHA256 {
		return fmt.Errorf("%s is damaged: its checksum is wrong", path)
	}
	// Times are coarse: a change right after another may not show in them.
	if time.Since(time.Unix(0, max(id.mtime, id.ctime))) > 2*time.Second {
		checked.Store(path, id)
	}
	return nil
}
