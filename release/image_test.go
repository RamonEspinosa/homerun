//go:build linux

package release_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/image"
	"github.com/RamonEspinosa/homerun/internal/release"
	"github.com/RamonEspinosa/homerun/internal/release/fake"
	"github.com/RamonEspinosa/homerun/internal/update"
)

// The whole way of an image, with the scripts that the owner uses: published, signed
// with a signer that exists only here, and installed from a server of this test.
func TestAPublishedImageCanBeInstalled(t *testing.T) {
	r, folder := signing(t)
	r.build("x86_64")
	r.build("arm64")
	r.list("image", "--program", "v1.0.1", "--image", "arm64,x86_64")
	out, err := r.sign(folder, "1", "image", "--no-rebuild")
	if err != nil {
		t.Fatal(out)
	}
	r.merge(out)

	srv := fake.New(t) // puts Signers back at the end
	line, _ := os.ReadFile(filepath.Join(folder, "signer-line.txt"))
	index, _ := os.ReadFile(filepath.Join(r.dir, release.IndexPath))
	signature, _ := os.ReadFile(filepath.Join(r.dir, release.SignaturePath))
	srv.Replace(index, signature)
	version := strings.TrimSpace(r.must("sed", "-n", "s/^IMAGE_VERSION=//p", "image/versions.env"))
	shelf := filepath.Join(r.home, "hub", "image-"+version)
	files, err := os.ReadDir(shelf)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		raw, _ := os.ReadFile(filepath.Join(shelf, f.Name()))
		srv.Put("image-"+version, f.Name(), raw)
	}

	p := config.Paths{ConfigDir: filepath.Join(r.home, "c"), StateDir: filepath.Join(r.home, "s")}
	install := func() (image.Image, error) {
		x := &update.Updater{Paths: p, Source: func() (release.Source, error) { return srv.Source(), nil }}
		if _, err := x.Look(context.Background(), true); err != nil {
			return image.Image{}, err
		}
		if err := x.GetImage(context.Background(), nil); err != nil {
			return image.Image{}, err
		}
		return x.TakeImage()
	}
	// The throwaway signer counts only where a test says so.
	if _, err := install(); !errors.Is(err, release.ErrUntrusted) {
		t.Errorf("a list from an unknown signer: %v", err)
	}
	release.Signers = string(line)
	img, err := install()
	if err != nil || img.ImageVersion != version {
		t.Fatalf("%+v %v", img, err)
	}
	if raw, _ := os.ReadFile(img.RootFS); string(raw) != "rootfs.img"+image.Arch() {
		t.Errorf("installed: %q", raw)
	}
	// Machines take the image of their kind alone. The sources are for people.
	for _, asked := range srv.Requests {
		if strings.Contains(asked, "sources") || strings.Contains(asked, fake.Other()) {
			t.Errorf("a machine downloaded %s", asked)
		}
	}
}
