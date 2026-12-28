package release_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/credential"
	"github.com/RamonEspinosa/homerun/internal/githubapi"
	"github.com/RamonEspinosa/homerun/internal/release"
	"github.com/RamonEspinosa/homerun/internal/release/fake"
	"github.com/RamonEspinosa/homerun/internal/secret"
)

var ctx = context.Background()

func content(n int) []byte { return bytes.Repeat([]byte("0123456789abcdef"), n/16) }

func TestIndexSaysWhatIsMissing(t *testing.T) {
	s := fake.New(t)
	if _, err := s.Source().Index(ctx); !errors.Is(err, release.ErrNone) {
		t.Errorf("before the first release: %v", err)
	}
	s.Publish(release.Index{Image: s.Image("2027.01.01", 1, []byte("disk"))})
	if x, err := s.Source().Index(ctx); err != nil || x.Image.Version != "2027.01.01" {
		t.Errorf("%+v %v", x, err)
	}
	s.NoFiles = true
	if _, err := s.Source().Index(ctx); !errors.Is(err, release.ErrNoAccess) || !strings.Contains(err.Error(), "Contents: read") {
		t.Errorf("without the permission: %v", err)
	}
	s.Hidden = true
	if _, err := s.Source().Index(ctx); !errors.Is(err, release.ErrNoAccess) || !strings.Contains(err.Error(), "does not cover o/project") {
		t.Errorf("without the repo: %v", err)
	}
}

func TestDamagedIndexIsRefused(t *testing.T) {
	for name, raw := range map[string]string{
		"no JSON":         `<html>`,
		"a later format":  `{"format":2}`,
		"a path as a tag": `{"format":1,"number":1,"expires":1,"program":{"version":"v1","tag":"../x","time":1}}`,
		"no checksum":     `{"format":1,"number":1,"expires":1,"program":{"version":"v1","tag":"v1","time":1,"files":{"linux-arm64":{"homerun":{"asset":"a","size":1}}}}}`,
		"no number":       `{"format":1,"expires":1}`,
		"no last day":     `{"format":1,"number":1}`,
		"no date":         `{"format":1,"number":1,"expires":1,"image":{"version":"latest","tag":"x"}}`,
	} {
		if _, err := release.Parse([]byte(raw)); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if _, err := release.Parse([]byte(`{"format":1,"number":1,"expires":1}`)); err != nil {
		t.Errorf("an empty index: %v", err)
	}
}

// The connection breaks again and again, and the process ends in between.
func TestDownloadContinues(t *testing.T) {
	s, to := fake.New(t), filepath.Join(t.TempDir(), "new", "file")
	want := content(3 << 20)
	f := s.Put("v1", "a", want)
	s.Cut = 1 << 20
	stopped, cancel := context.WithCancel(ctx)
	err := s.Source().Fetch(stopped, "v1", f, to, func(n int64) {
		if n > 1<<20 {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := os.Stat(to); err == nil {
		t.Fatal("an incomplete file has the final name")
	}
	i, err := os.Stat(to + ".part")
	if err != nil || i.Size() == 0 {
		t.Fatal(i, err)
	}
	s.Set(func(s *fake.Server) { s.Requests = nil })
	if err := s.Source().Fetch(ctx, "v1", f, to, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(to); !bytes.Equal(got, want) {
		t.Error("the content differs")
	}
	if len(s.Requests) == 0 || strings.HasSuffix(s.Requests[0], " ") {
		t.Errorf("the second try began anew: %q", s.Requests)
	}
	if s.Leaked {
		t.Error("the storage server got the credential")
	}
	n := len(s.Requests)
	if err := s.Source().Fetch(ctx, "v1", f, to, nil); err != nil || len(s.Requests) != n {
		t.Errorf("a file that is there was downloaded again: %v", err)
	}
}

func TestDownloadWithoutRanges(t *testing.T) {
	s, to := fake.New(t), filepath.Join(t.TempDir(), "file")
	want := content(1 << 20)
	f := s.Put("v1", "a", want)
	s.NoRange = true
	_ = os.WriteFile(to+".part", want[:100], 0o600)
	if err := s.Source().Fetch(ctx, "v1", f, to, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(to); !bytes.Equal(got, want) {
		t.Error("the content differs")
	}
}

// What a power cut left has the right size and wrong content.
func TestDamagedPartIsDownloadedAnew(t *testing.T) {
	s, to := fake.New(t), filepath.Join(t.TempDir(), "file")
	want := content(1 << 20)
	f := s.Put("v1", "a", want)
	for _, part := range [][]byte{make([]byte, len(want)), make([]byte, 500), make([]byte, 2*len(want))} {
		_ = os.Remove(to)
		_ = os.WriteFile(to+".part", part, 0o600)
		if err := s.Source().Fetch(ctx, "v1", f, to, nil); err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(to); !bytes.Equal(got, want) {
			t.Error("the content differs")
		}
	}
}

func TestChangedReleaseIsNoticed(t *testing.T) {
	s, dir := fake.New(t), t.TempDir()
	f := s.Put("v1", "a", content(1<<20))
	other := content(1 << 20)
	other[7] = 'X'
	s.Put("v1", "a", other)
	for _, hidden := range []bool{false, true} {
		s.Set(func(s *fake.Server) { s.NoDigest, s.Requests = hidden, nil })
		if err := s.Source().Fetch(ctx, "v1", f, filepath.Join(dir, "a"), nil); !errors.Is(err, release.ErrChanged) {
			t.Errorf("changed content: %v", err)
		}
		if !hidden && len(s.Requests) > 0 {
			t.Error("GitHub's checksum already differed, but the file was downloaded")
		}
	}
	if left, _ := os.ReadDir(dir); len(left) > 0 {
		t.Errorf("left: %v", left)
	}
	if err := s.Source().Fetch(ctx, "v1", release.File{Asset: "b", File: f.File}, filepath.Join(dir, "b"), nil); err == nil {
		t.Error("a missing file was found")
	}
}

func TestSilentServerIsGivenUp(t *testing.T) {
	s := fake.New(t)
	f := s.Put("v1", "a", content(1<<20))
	s.Hang = true
	src := s.Source()
	src.Stall = 30 * time.Millisecond
	if err := src.Fetch(ctx, "v1", f, filepath.Join(t.TempDir(), "a"), nil); err == nil {
		t.Error("no error")
	}
}

// A few bytes now and then would otherwise keep a download going for ever.
func TestTricklingServerIsGivenUp(t *testing.T) {
	s := fake.New(t)
	f := s.Put("v1", "a", content(1<<20))
	s.Trickle = 5 * time.Millisecond
	src := s.Source()
	src.Stall = 50 * time.Millisecond
	slow, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := src.Fetch(slow, "v1", f, filepath.Join(t.TempDir(), "a"), nil); err == nil || slow.Err() != nil {
		t.Errorf("not given up: %v", err)
	}
}

// The link that GitHub redirects to works without a credential for a while, so
// it must not end up in logs or in `status`.
func TestErrorsDoNotShowTheDownloadLink(t *testing.T) {
	s := fake.New(t)
	f := s.Put("v1", "a", content(1<<20))
	s.Hang = true
	src := s.Source()
	src.Stall = 30 * time.Millisecond
	err := src.Fetch(ctx, "v1", f, filepath.Join(t.TempDir(), "a"), nil)
	if err == nil || strings.Contains(err.Error(), "http://") {
		t.Error(err)
	}
}

// The updates of a public repo go on when the machine's credential has ended, or if it
// has none. Those of a private one cannot, and the reason is the credential.
func TestPublicReleasesNeedNoCredential(t *testing.T) {
	for name, c := range map[string]credential.Credential{"ended": {Token: secret.New("ended")}, "none": {}} {
		s := fake.New(t)
		f := s.Put("v1", "program", content(1<<20))
		s.Publish(release.Index{})
		src := s.Source()
		src.API = githubapi.New(c)
		src.API.Base = s.URL
		to := filepath.Join(t.TempDir(), "program")

		for _, public := range []bool{false, true} {
			s.Set(func(s *fake.Server) { s.Public = public })
			for _, allowed := range []bool{false, true} {
				src.API.Public = allowed
				_, err := src.Index(ctx)
				if want := public && (allowed || c.Token.Empty()); (err == nil) != want {
					t.Errorf("%s, public %v, allowed %v: %v", name, public, allowed, err)
				}
				if err != nil && !c.Token.Empty() && githubapi.StatusOf(err) != 401 {
					t.Errorf("%s: the reason is hidden: %v", name, err)
				}
			}
		}
		if err := src.Fetch(ctx, "v1", f, to, nil); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if got, _ := os.ReadFile(to); !bytes.Equal(got, content(1<<20)) {
			t.Errorf("%s: another file", name)
		}
	}
}
