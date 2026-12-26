package tart

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/disk"
)

// Kind is a kind of VM. The text is for people, and for our notes.
type Kind string

const (
	Linux Kind = "Linux"
	MacOS Kind = "macOS"
)

// Kinds lists them, the one that is always needed first.
var Kinds = []Kind{Linux, MacOS}

// image is the name of the VM that jobs are copied from.
func (k Kind) image() string { return "image-" + strings.ToLower(string(k)) }

// shell runs a script of ours with bash, in a login shell's environment: that is
// where the images set the PATH to their tools.
func (k Kind) shell(script string, args ...string) []string {
	if k == MacOS {
		return append([]string{"/bin/zsh", "-lc", `exec /bin/bash -c "$0" script "$@"`, script}, args...)
	}
	return append([]string{"/bin/bash", "-lc", script, "script"}, args...)
}

// GitHub gives no jobs to a runner that is 30 days older than the newest one.
const imageAge = 25 * 24 * time.Hour

// Image is what is known about a prepared image.
type Image struct {
	Source  string    `json:"source"` // as in the settings
	Exact   string    `json:"exact"`  // with the checksum of what was downloaded
	Runner  string    `json:"runner"` // GitHub's runner in it
	Created time.Time `json:"created"`
}

// ErrNoImage means that setup has not prepared an image yet.
var ErrNoImage = errors.New("there is no VM image")

func (b *Backend) imageFile(k Kind) string { return filepath.Join(b.o.Dir, k.image()+".json") }

// Image describes the prepared image of a kind.
func (b *Backend) Image(k Kind) (Image, error) {
	var i Image
	raw, err := os.ReadFile(b.imageFile(k))
	if err == nil {
		err = json.Unmarshal(raw, &i)
	}
	if errors.Is(err, fs.ErrNotExist) || err == nil && !b.exists(k.image()) {
		return Image{}, fmt.Errorf("%w for %s jobs yet; run `%s setup`", ErrNoImage, k, app.Name)
	}
	return i, err
}

// Source is the image to prepare for a kind, or "" for none. macOS is the
// version of this Mac: a VM should not run a newer one than its host.
func Source(k Kind, m *config.Mac, macOS int) string {
	switch {
	case k == Linux:
		return m.LinuxImage
	case m.Image == config.ImageOff:
		return ""
	case m.Image != config.ImageAuto:
		return m.Image
	case macOS >= 27:
		return "ghcr.io/cirruslabs/macos-golden-gate-xcode:latest"
	}
	return "ghcr.io/cirruslabs/macos-tahoe-xcode:latest"
}

// needMB is the free disk that preparing takes: the download is unpacked while
// it arrives, and the copy that becomes the image shares its blocks. For macOS
// it is the largest of the known images, and some gigabytes to work with.
func (k Kind) needMB() int {
	if k == MacOS {
		return 160 << 10
	}
	return 25 << 10
}

//go:embed prepare-linux.sh
var prepareLinux string

//go:embed prepare-macos.sh
var prepareMacOS string

// Prepare downloads an image, adds what jobs need in a VM with the same network
// block, and puts the result in place of the kind's image. Running jobs keep
// theirs. After an error the earlier image is still there.
func (b *Backend) Prepare(ctx context.Context, k Kind, source string, progress io.Writer) error {
	if err := b.private(); err != nil {
		return err
	}
	if _, err := b.o.Room(b.o.Dir, "the "+string(k)+" image", k.needMB(), disk.KeepMB); err != nil {
		return err
	}
	rel, err := latestRunner(ctx, k)
	if err != nil {
		return err
	}
	t, err := b.o.Tools(ctx)
	if err != nil {
		return err
	}
	pull := b.command(ctx, t, "pull", source)
	pull.Stdout, pull.Stderr = progress, progress
	if err := pull.Run(); err != nil {
		return fmt.Errorf("downloading %s: %w", source, err)
	}
	exact, err := b.tart(ctx, "fqn", source)
	if err != nil {
		return err
	}
	set, script := []string{"--cpu", "4", "--memory", "4096", "--disk-size", "60"}, prepareLinux
	if k == MacOS {
		set, script = []string{"--cpu", "4", "--memory", "8192"}, prepareMacOS
	}
	v, err := b.place(ctx, record{Name: newName("new"), Kind: k}, time.Hour)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Hour)
	defer cancel()
	if err := b.start(ctx, v, source, set...); err != nil {
		return err
	}
	fail := func(err error) error {
		b.discard(ctx, v)
		return fmt.Errorf("preparing the %s image: %w", k, err)
	}
	out, err := b.guest(ctx, v.rec.Name, "", k.shell(script, rel.URL, rel.SHA256)...)
	if out = strings.TrimSpace(out); err != nil || !strings.HasSuffix(out, "prepared") {
		return fail(fmt.Errorf("%w; its output ended with %q", errors.Join(errors.New("the script did not finish"), err), out[max(0, len(out)-600):]))
	}
	// The guest was told to shut down, which writes everything to its disk.
	for wait := time.Now().Add(b.o.Times.Boot); v.alive(); time.Sleep(b.o.Times.Poll) {
		if ctx.Err() != nil || time.Now().After(wait) {
			return fail(errors.New("the VM did not shut down"))
		}
	}
	// From here on the VM is the image, and no longer one to clean up. Stopping
	// halfway would leave no image at all, so an interruption comes too late.
	ctx, done := context.WithTimeout(context.WithoutCancel(ctx), cleanUp)
	defer done()
	old := k.image() + "-old"
	drop := func() error {
		if !b.exists(old) {
			return nil
		}
		_, err := b.tart(ctx, "delete", old)
		return err
	}
	if b.exists(k.image()) {
		if err := drop(); err != nil {
			return fail(err)
		}
		if _, err := b.tart(ctx, "rename", k.image(), old); err != nil {
			return fail(err)
		}
	}
	if _, err := b.tart(ctx, "rename", v.rec.Name, k.image()); err != nil {
		if b.exists(old) {
			_, undo := b.tart(ctx, "rename", old, k.image())
			err = errors.Join(err, undo)
		}
		return fail(err)
	}
	b.discard(ctx, v) // only its notes are left
	if err := drop(); err != nil {
		b.o.Log.Warn("the earlier image was not deleted", "image", old, "error", err)
	}
	return config.WriteJSON(b.imageFile(k), Image{Source: source, Exact: strings.TrimSpace(exact), Runner: rel.Version, Created: time.Now()})
}

type release struct{ Version, URL, SHA256 string }

var (
	releaseAPI = "https://api.github.com/repos/actions/runner/releases/latest" // a variable for tests
	sha256RE   = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// latestRunner asks GitHub for its newest runner. It is public, so this needs no
// credential and sends none.
func latestRunner(ctx context.Context, k Kind) (release, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, releaseAPI, nil)
	if err != nil {
		return release{}, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return release{}, fmt.Errorf("finding GitHub's newest runner: %w", err)
	}
	defer resp.Body.Close()
	var r struct {
		Tag    string `json:"tag_name"`
		Assets []struct {
			Name   string `json:"name"`
			URL    string `json:"browser_download_url"`
			Digest string `json:"digest"`
		} `json:"assets"`
	}
	if resp.StatusCode != http.StatusOK {
		return release{}, fmt.Errorf("finding GitHub's newest runner: %s", resp.Status)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&r); err != nil {
		return release{}, fmt.Errorf("finding GitHub's newest runner: %w", err)
	}
	version := strings.TrimPrefix(r.Tag, "v")
	name := "actions-runner-linux-arm64-" + version + ".tar.gz"
	if k == MacOS {
		name = "actions-runner-osx-arm64-" + version + ".tar.gz"
	}
	for _, a := range r.Assets {
		sum, ok := strings.CutPrefix(a.Digest, "sha256:")
		if a.Name == name && ok && sha256RE.MatchString(sum) && strings.HasPrefix(a.URL, "https://github.com/actions/runner/releases/download/") {
			return release{version, a.URL, sum}, nil
		}
	}
	return release{}, fmt.Errorf("GitHub's newest runner has no file %s with a checksum", name)
}
