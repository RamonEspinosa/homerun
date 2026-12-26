package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/RamonEspinosa/homerun/internal/secret"
)

// PingFile holds the URL that the service calls while this machine can take jobs. It
// is not part of the settings file: a version from before would refuse to start with a
// setting that it does not know, and `config` prints settings, while this is a secret.
func (p Paths) PingFile() string { return filepath.Join(p.ConfigDir, "ping.json") }

type pingFile struct {
	URL string `json:"url"`
}

// PingURL returns the stored URL, which is empty if pings are off. Errors do not
// contain it.
func PingURL(p Paths) (secret.Value, error) {
	raw, err := os.ReadFile(p.PingFile())
	if errors.Is(err, fs.ErrNotExist) {
		return secret.Value{}, nil
	}
	if err != nil {
		return secret.Value{}, err
	}
	var file pingFile
	if json.Unmarshal(raw, &file) != nil {
		return secret.Value{}, fmt.Errorf("%s is damaged", p.PingFile())
	}
	return ParsePingURL(file.URL)
}

// ParsePingURL checks what a person typed. Errors do not repeat it.
func ParsePingURL(text string) (secret.Value, error) {
	text = strings.TrimSpace(text)
	u, err := url.Parse(text)
	if err != nil || u.Scheme != "https" && u.Scheme != "http" || u.Hostname() == "" {
		return secret.Value{}, errors.New("this is not a web address that starts with https:// or http://")
	}
	return secret.New(text), nil
}

// SavePingURL stores the URL, or turns pings off if it is empty.
func SavePingURL(p Paths, u secret.Value) error {
	if u.Empty() {
		if err := os.Remove(p.PingFile()); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	return WriteJSON(p.PingFile(), pingFile{u.Reveal()})
}
