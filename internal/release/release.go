// Package release finds and downloads what this project publishes: the VM image
// and ready-made programs, as files of GitHub releases in its own repo.
//
// A release can be changed after it was published, also by whoever steals a
// credential that may write releases. So nothing in a release says what is right.
// That is in release/index.json, on the repo's default branch: the current
// versions, and the size and SHA-256 of every file. The owner signs its exact bytes
// on another computer, and nothing in it is read before that signature is checked.
package release

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/disk"
	"github.com/RamonEspinosa/homerun/internal/githubapi"
	"github.com/RamonEspinosa/homerun/internal/image"
)

// IndexPath is the index in the repo.
const IndexPath = "release/index.json"

// Format is the version of the index this program reads.
const Format = 1

// Index says what is current.
type Index struct {
	Format int `json:"format"`
	// Number goes up with every list, so that an old one is not taken again.
	Number int64 `json:"number"`
	// Expires, in Unix seconds, ends the time in which newer lists can be kept from
	// a machine without its noticing.
	Expires int64    `json:"expires"`
	Program *Program `json:"program,omitempty"`
	Image   *Image   `json:"image,omitempty"`

	// Signer made the signature, and Sum is the SHA-256 of what was signed.
	Signer string `json:"-"`
	Sum    string `json:"-"`
}

// Program is a published version of this program.
type Program struct {
	Version string `json:"version"`
	Tag     string `json:"tag"`
	Commit  string `json:"commit"`
	// Time is when Commit was made, in Unix seconds. Newer is what has a later
	// one, also compared with a program that was built from source.
	Time  int64                      `json:"time"`
	Files map[string]map[string]File `json:"files"` // by Platform, then by the program's name
}

// Image is a published VM image. Its files are vmlinux-<arch> and
// rootfs-<arch>.img.
type Image struct {
	Version   string                     `json:"version"`
	Tag       string                     `json:"tag"`
	Manifests map[string]json.RawMessage `json:"manifests"` // by image.Arch
}

// File is one file of a release.
type File struct {
	Asset string `json:"asset"`
	image.File
}

// Platform is this machine's name in Program.Files.
func Platform() string { return runtime.GOOS + "-" + runtime.GOARCH }

// Mine returns the files for this machine, by program name.
func (p Program) Mine() (map[string]File, bool) {
	files := p.Files[Platform()]
	_, ok := files[app.Name]
	if _, root := files[app.Name+"-root"]; runtime.GOOS == "linux" && !root {
		ok = false
	}
	return files, ok
}

// Mine returns the manifest for this machine and the files it names.
func (i Image) Mine() (image.Manifest, map[string]File, bool) {
	var m image.Manifest
	raw, ok := i.Manifests[image.Arch()]
	if !ok || json.Unmarshal(raw, &m) != nil {
		return m, nil, false
	}
	return m, map[string]File{
		"vmlinux":    {"vmlinux-" + image.Arch(), m.Files["vmlinux"]},
		"rootfs.img": {"rootfs-" + image.Arch() + ".img", m.Files["rootfs.img"]},
	}, true
}

var (
	nameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)
	sumRE  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Parse reads an index and refuses one that is incomplete. It does not check the
// signature: see Read.
func Parse(raw []byte) (Index, error) {
	var x Index
	if err := json.Unmarshal(raw, &x); err != nil {
		return Index{}, fmt.Errorf("the list of releases cannot be read: %w", err)
	}
	if x.Format != Format {
		return Index{}, fmt.Errorf("the list of releases is written for another version of %s (format %d, not %d). Get the newest source and run ./install", app.Name, x.Format, Format)
	}
	bad := func(what string) (Index, error) {
		return Index{}, fmt.Errorf("the list of releases is damaged: %s", what)
	}
	good := func(files map[string]File) bool {
		for _, f := range files {
			if !nameRE.MatchString(f.Asset) || !sumRE.MatchString(f.SHA256) || f.Size <= 0 || f.Size > 4<<30 {
				return false
			}
		}
		return true
	}
	if x.Number <= 0 || x.Expires <= 0 {
		return bad("its number or its last day")
	}
	if p := x.Program; p != nil {
		if !nameRE.MatchString(p.Version) || !nameRE.MatchString(p.Tag) || p.Time <= 0 {
			return bad("the program's version")
		}
		for platform, files := range p.Files {
			if !good(files) {
				return bad("the program's files for " + platform)
			}
		}
	}
	if i := x.Image; i != nil {
		if !image.ValidVersion(i.Version) || !nameRE.MatchString(i.Tag) {
			return bad("the image's version")
		}
		if _, ok := i.Manifests[image.Arch()]; ok {
			m, files, ok := i.Mine()
			if !ok || !good(files) || m.ImageVersion != i.Version || m.Arch != image.Arch() {
				return bad("the image's manifest")
			}
		}
	}
	return x, nil
}

// Fingerprint changes with anything in v, which is a part of an index.
func Fingerprint(v any) string {
	raw, _ := json.Marshal(v)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// Open is empty as long as the owner has not turned releases on, which needs a
// signer in signers.txt, too (docs/signing.md). Until then, nothing is looked for,
// downloaded or installed, whatever is published. Tests set it, also with the
// linker.
var Open = "on"

// ErrClosed means that this program takes no releases yet.
var ErrClosed = errors.New("releases are not signed yet, so none is downloaded or installed")

// Closed returns ErrClosed, or nil once releases may be used.
func Closed() error {
	all, err := signers()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrClosed, err)
	}
	if Open == "" || len(all) == 0 {
		return ErrClosed
	}
	return nil
}

var (
	// ErrNoAccess means that the credential cannot read this project's repo.
	ErrNoAccess = errors.New("no access to the releases")
	// ErrNone means that nothing has been published yet.
	ErrNone = errors.New("nothing has been published yet")
	// ErrChanged means that a file is not the one that the index names.
	ErrChanged = errors.New("the published file is not the expected one")
)

// Source is where releases come from.
type Source struct {
	API  *githubapi.Client
	Repo config.Target
	// Stall is how long a download may bring nothing before it is tried again.
	Stall time.Duration
}

func (s Source) noAccess(why string) error {
	return fmt.Errorf(`%w: the credential %s %s. On GitHub, add that repo and the permission "Contents: read" to the token, or run `+"`%s login --updates`", ErrNoAccess, why, s.Repo, app.Name)
}

// Index gets the current one and checks it.
func (s Source) Index(ctx context.Context) (Index, error) {
	x, err := s.index(ctx)
	if errors.Is(err, ErrUntrusted) {
		// A new list may have come between the two requests for it and its signature.
		x, err = s.index(ctx)
	}
	return x, err
}

func (s Source) index(ctx context.Context) (Index, error) {
	raw, err := s.API.RepoFile(ctx, s.Repo, IndexPath)
	switch githubapi.StatusOf(err) {
	case http.StatusForbidden:
		var refused *githubapi.Error
		if errors.As(err, &refused) && refused.Wait > 0 {
			return Index{}, err
		}
		return Index{}, s.noAccess("may not read the files of")
	case http.StatusNotFound:
		// GitHub answers the same for a repo that the credential does not cover.
		if e := s.API.CanSee(ctx, s.Repo); githubapi.StatusOf(e) == http.StatusNotFound {
			return Index{}, s.noAccess("does not cover")
		} else if e != nil {
			return Index{}, e
		}
		return Index{}, fmt.Errorf("%w in %s", ErrNone, s.Repo)
	}
	if err != nil {
		return Index{}, err
	}
	signature, err := s.API.RepoFile(ctx, s.Repo, SignaturePath)
	if err != nil && githubapi.StatusOf(err) != http.StatusNotFound {
		return Index{}, err
	}
	return Read(raw, signature, time.Now())
}

// Fetch downloads a file of a release to a path, unless it is there. A download
// that was cut short goes on where it stopped, also after a restart. The file
// appears under its name only when it is complete and right.
func (s Source) Fetch(ctx context.Context, tag string, f File, to string, progress func(int64)) error {
	if image.Check(to, f.File) == nil {
		return nil
	}
	assets, err := s.API.Assets(ctx, s.Repo, tag)
	if err != nil {
		return fmt.Errorf("looking up the release %s: %w", tag, err)
	}
	var asset githubapi.Asset
	for _, a := range assets {
		if a.Name == f.Asset {
			asset = a
		}
	}
	changed := func() error {
		return fmt.Errorf("%w: %s in the release %s differs from the checksum in %s, so it was not installed", ErrChanged, f.Asset, tag, IndexPath)
	}
	switch {
	case asset.ID == 0:
		return fmt.Errorf("the release %s has no file %s", tag, f.Asset)
	case asset.Size != f.Size, asset.Digest != "" && asset.Digest != "sha256:"+f.SHA256:
		return changed() // no need to download it first
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		return err
	}
	part, err := os.OpenFile(to+".part", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer part.Close()
	for fresh := false; ; fresh = true {
		if err := s.fill(ctx, part, asset.ID, f.Size, progress); err != nil {
			return fmt.Errorf("downloading %s: %w", f.Asset, err)
		}
		if err := part.Sync(); err != nil {
			return err
		}
		if _, err := part.Seek(0, io.SeekStart); err != nil {
			return err
		}
		h := sha256.New()
		if _, err := io.Copy(h, part); err != nil {
			return err
		}
		if hex.EncodeToString(h.Sum(nil)) == f.SHA256 {
			break
		}
		// What an earlier try left can be of another version, or damaged by a power
		// cut. Only a second failure says something about the release.
		if err := part.Truncate(0); err != nil {
			return err
		}
		if fresh {
			_ = os.Remove(part.Name())
			return changed()
		}
	}
	return os.Rename(part.Name(), to)
}

// pace is what a download must bring within Stall. Without a least speed, one
// that trickles would keep every other update waiting for ever.
const pace = 256 << 10

// fill appends what is missing to the file.
func (s Source) fill(ctx context.Context, part *os.File, id, size int64, progress func(int64)) error {
	for idle := 0; ; {
		at, err := part.Seek(0, io.SeekEnd)
		if err != nil {
			return err
		}
		if at > size {
			if err := part.Truncate(0); err != nil {
				return err
			}
			continue
		}
		if progress != nil {
			progress(at)
		}
		if at == size {
			return nil
		}
		if _, err := disk.Room(filepath.Dir(part.Name()), "the download", int((size-at)>>20)+1, disk.KeepMB); err != nil && !reserved(part, size) {
			return err
		}
		disk.Reserve(part, size)
		n, err := s.some(ctx, part, id, at, size, progress)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if status := githubapi.StatusOf(err); status == http.StatusRequestedRangeNotSatisfiable {
			if err := part.Truncate(0); err != nil {
				return err
			}
		} else if status/100 == 4 || errors.Is(err, fs.ErrPermission) {
			return err
		}
		if n >= min(pace, size-at) {
			idle = 0
			continue
		}
		if idle++; idle == 5 {
			if err == nil {
				err = io.ErrUnexpectedEOF
			}
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(idle) * s.stall() / 30):
		}
	}
}

func (s Source) stall() time.Duration {
	if s.Stall == 0 {
		return time.Minute
	}
	return s.Stall
}

// some makes one request and returns how much it brought.
func (s Source) some(ctx context.Context, part *os.File, id, at, size int64, progress func(int64)) (int64, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	watch := time.AfterFunc(s.stall(), cancel)
	defer watch.Stop()
	resp, err := s.API.OpenAsset(ctx, s.Repo, id, at)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if at > 0 && (resp.StatusCode != http.StatusPartialContent || !strings.HasPrefix(resp.Header.Get("Content-Range"), fmt.Sprintf("bytes %d-", at))) {
		// It sends everything again.
		if err := part.Truncate(0); err != nil {
			return 0, err
		}
		if at, err = part.Seek(0, io.SeekStart); err != nil {
			return 0, err
		}
	}
	buf, got, counted := make([]byte, 256<<10), int64(0), int64(0)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if at+got+int64(n) > size {
				return 0, errors.New("the server sent more than the file's size")
			}
			if _, err := part.Write(buf[:n]); err != nil {
				return got, err
			}
			got += int64(n)
			if got-counted >= pace {
				counted = got
				watch.Reset(s.stall())
			}
			if progress != nil {
				progress(at + got)
			}
		}
		if err == io.EOF {
			return got, nil
		}
		if err != nil {
			return got, err
		}
	}
}
