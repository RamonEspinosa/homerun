// Package ghrunner keeps GitHub's runner current without a new VM image: it finds
// the newest release, and remembers the disks that were made of it. For an image without
// a runner, it also gets the first one. VMs get such a
// disk beside the image's own; see docs/runner-updates.md. Making and trying a disk
// happens in a VM, which package firecracker does.
package ghrunner

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/RamonEspinosa/homerun/internal/image"
)

// The scripts for the VM that makes a disk, and for the one that tries it.
var (
	//go:embed build.sh
	buildScript string
	//go:embed try.sh
	tryScript string
)

// DiskMB is the largest disk that a runner may become, and maxArchive the largest
// archive. Both are far above today's 160 MB, and only limit what can go wrong.
const (
	DiskMB     = 1024
	maxArchive = 512 << 20
)

// ErrGone means that GitHub has no such archive. ErrWrong means that what came is not
// the expected file.
var (
	ErrGone  = errors.New("GitHub does not have it any more")
	ErrWrong = errors.New("it is not the expected file")
)

// Release is a version of GitHub's runner for this machine's processor.
type Release struct {
	Version   string    `json:"version"`
	URL       string    `json:"url"`
	SHA256    string    `json:"sha256"`
	Size      int64     `json:"size"`
	Published time.Time `json:"published"`
}

// Build is the script that turns the archive into a disk.
func (r Release) Build() string {
	return fmt.Sprintf("size=%d sum=%s\n%s", r.Size, r.SHA256, buildScript)
}

// Try is the script that tries a runner, and Works what it prints last if that went well.
func Try(version string) string   { return "version=" + version + "\n" + tryScript }
func Works(version string) string { return "works " + version }

var (
	api      = "https://api.github.com/repos/actions/runner/releases/latest"
	download = "https://github.com/actions/runner/releases/download/"
	client   = &http.Client{CheckRedirect: func(q *http.Request, via []*http.Request) error {
		if q.URL.Scheme != "https" || len(via) > 5 {
			return errors.New("refused to follow a redirect")
		}
		return nil
	}}

	stall     = time.Minute // see pace
	sumRE     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	versionRE = regexp.MustCompile(`^(\d{1,4})\.(\d{1,6})\.(\d{1,6})$`)
)

// arch is this processor's name in GitHub's files.
func arch() string {
	if runtime.GOARCH == "amd64" {
		return "x64"
	}
	return runtime.GOARCH
}

// First is the runner that an image without one names. Its checksum comes from the
// image's manifest, not from GitHub.
func First(r image.Runner) (Release, error) {
	if !versionRE.MatchString(r.Version) || !sumRE.MatchString(r.SHA256) || r.Size <= 0 || r.Size > maxArchive {
		return Release{}, errors.New("the VM image does not name a usable version of GitHub's runner")
	}
	return Release{Version: r.Version, URL: address(r.Version), SHA256: r.SHA256, Size: r.Size}, nil
}

func address(version string) string { return download + "v" + version + "/" + file(version) }

func file(version string) string {
	return "actions-runner-linux-" + arch() + "-" + version + ".tar.gz"
}

// Newer reports whether version a comes after b. What is no version is older than any.
func Newer(a, b string) bool {
	x, y := versionRE.FindStringSubmatch(a), versionRE.FindStringSubmatch(b)
	if x == nil || y == nil {
		return x != nil && y == nil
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

// Latest asks GitHub for its newest runner. That is public, so no credential is sent.
func Latest(ctx context.Context) (r Release, err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("finding GitHub's newest runner: %w", err)
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	q, err := http.NewRequestWithContext(ctx, http.MethodGet, api, nil)
	if err != nil {
		return r, err
	}
	a, err := client.Do(q)
	if err != nil {
		return r, err
	}
	defer a.Body.Close()
	if a.StatusCode != http.StatusOK {
		return r, errors.New(a.Status)
	}
	var found struct {
		Tag       string    `json:"tag_name"`
		Published time.Time `json:"published_at"`
		Assets    []struct {
			Name   string `json:"name"`
			URL    string `json:"browser_download_url"`
			Digest string `json:"digest"`
			Size   int64  `json:"size"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(a.Body, 4<<20)).Decode(&found); err != nil {
		return r, err
	}
	// The version becomes part of a script and of a folder's name.
	version := strings.TrimPrefix(found.Tag, "v")
	if !versionRE.MatchString(version) {
		return r, fmt.Errorf("%.40q is not a version", found.Tag)
	}
	name := file(version)
	for _, f := range found.Assets {
		sum, ok := strings.CutPrefix(f.Digest, "sha256:")
		if f.Name == name && ok && sumRE.MatchString(sum) && f.URL == address(version) && f.Size > 0 && f.Size <= maxArchive {
			return Release{version, f.URL, sum, f.Size, found.Published}, nil
		}
	}
	return r, fmt.Errorf("version %s has no usable file %s with a checksum", version, name)
}

// Withdrawn reports whether GitHub does not offer a version any more. Without a clear
// answer it is an error.
func Withdrawn(ctx context.Context, version string) (bool, error) {
	if !versionRE.MatchString(version) {
		return false, fmt.Errorf("%.40q is not a version", version)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	q, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(api, "latest")+"tags/v"+version, nil)
	if err != nil {
		return false, err
	}
	a, err := client.Do(q)
	if err != nil {
		return false, err
	}
	defer a.Body.Close()
	switch a.StatusCode {
	case http.StatusNotFound:
		return true, nil
	case http.StatusOK:
		return false, nil
	}
	return false, fmt.Errorf("asking GitHub about its runner %s: %s", version, a.Status)
}

// pace is what a download must bring within a minute. One that is slower would hold up
// everything that waits for it.
const pace = 256 << 10

// steady ends a request that does not keep the pace.
type steady struct {
	io.Reader
	watch *time.Timer
	got   int
}

func (s *steady) Read(p []byte) (int, error) {
	n, err := s.Reader.Read(p)
	if s.got += n; s.got >= pace {
		s.got = 0
		s.watch.Reset(stall)
	}
	return n, err
}

// size is that of the file, filled up to whole sectors, because it becomes a VM's disk.
func (r Release) size() int64 { return (r.Size + 511) / 512 * 512 }

// here reports whether a file is the archive, from a try that failed later.
func (r Release) here(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() || info.Size() != r.size() {
		return false
	}
	h := sha256.New()
	_, err = io.CopyN(h, f, r.Size)
	return err == nil && hex.EncodeToString(h.Sum(nil)) == r.SHA256
}

// Fetch downloads the archive to a file and checks it, unless it is there already. A
// download that ended early goes on where it stopped, also after a restart: a slow line
// can need several tries. The file appears only when all of it is there and right.
func (r Release) Fetch(ctx context.Context, path string) (err error) {
	if r.here(path) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, time.Hour)
	defer cancel()
	var stalled atomic.Bool
	watch := time.AfterFunc(stall, func() { stalled.Store(true); cancel() })
	defer func() {
		watch.Stop()
		if err != nil {
			if stalled.Load() {
				err = errors.New("the download stalled")
			}
			err = fmt.Errorf("downloading GitHub's runner %s: %w", r.Version, err)
		}
	}()
	// Named after the checksum, so that it never goes on with another file.
	part := path + "." + r.SHA256 + partEnd
	f, err := os.OpenFile(part, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	for {
		at, err := f.Seek(0, io.SeekEnd)
		if err != nil {
			return err
		}
		if at < r.Size {
			err = r.some(ctx, f, at, path, watch)
		}
		if err == nil {
			err = r.check(f)
		}
		if err == nil {
			break
		}
		wrong := errors.Is(err, ErrWrong)
		if at > 0 && (wrong || errors.Is(err, errRange)) {
			// Only a file that came in one piece says something about the one at GitHub.
			if err := f.Truncate(0); err != nil {
				return err
			}
			watch.Reset(stall)
			continue
		}
		if wrong || errors.Is(err, ErrGone) {
			_ = os.Remove(part)
		}
		return err
	}
	// A VM reads it as another user, whatever this process's umask is. It is public.
	if err := errors.Join(f.Chmod(0o644), f.Truncate(r.size())); err != nil {
		return err
	}
	return os.Rename(part, path)
}

const partEnd = ".part"

// errRange means that the server does not go on where it was asked to.
var errRange = errors.New("the download cannot go on where it ended")

// some makes one request, for what is missing in the file from a place on.
func (r Release) some(ctx context.Context, f *os.File, at int64, path string, watch *time.Timer) error {
	q, err := http.NewRequestWithContext(ctx, http.MethodGet, r.URL, nil)
	if err != nil {
		return err
	}
	if at > 0 {
		q.Header.Set("Range", fmt.Sprintf("bytes=%d-", at))
	}
	a, err := client.Do(q)
	if err != nil {
		return err
	}
	defer a.Body.Close()
	switch {
	case a.StatusCode == http.StatusNotFound:
		return ErrGone
	case at > 0 && a.StatusCode == http.StatusRequestedRangeNotSatisfiable,
		a.StatusCode == http.StatusPartialContent && !strings.HasPrefix(a.Header.Get("Content-Range"), fmt.Sprintf("bytes %d-", at)):
		return errRange
	case at > 0 && a.StatusCode == http.StatusPartialContent:
	case a.StatusCode == http.StatusOK: // all of it, whatever was asked for
		if at, err = f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		if err := f.Truncate(0); err != nil {
			return err
		}
	default:
		return errors.New(a.Status)
	}
	// This one comes, so what is left of others only takes room.
	old, _ := filepath.Glob(path + ".*" + partEnd)
	for _, name := range append(old, path) {
		if name != f.Name() {
			_ = os.Remove(name)
		}
	}
	_, err = io.Copy(f, io.LimitReader(&steady{Reader: a.Body, watch: watch}, r.Size-at+1))
	return err
}

// check reports whether an open file is all of the archive.
func (r Release) check(f *os.File) error {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(h, f)
	switch {
	case err != nil:
		return err
	case n != r.Size:
		return fmt.Errorf("%w: it has not the %d bytes that it should have", ErrWrong, r.Size)
	case hex.EncodeToString(h.Sum(nil)) != r.SHA256:
		return fmt.Errorf("%w: its checksum is wrong", ErrWrong)
	}
	return nil
}
