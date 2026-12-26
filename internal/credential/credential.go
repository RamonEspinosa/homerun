// Package credential stores the machine's one GitHub credential: a token or a
// GitHub App. Files are private to the user and stay outside the repository.
package credential

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/secret"
)

// ErrNone means nobody has logged in on this machine yet.
var ErrNone = fmt.Errorf("no GitHub credential yet; run `%s login`", app.Name)

// The secret of each kind is stored under these names in the configuration folder.
const (
	tokenName  = "token"
	appKeyName = "github-app"
)

// Credential holds either Token or the App fields.
type Credential struct {
	Token          secret.Value
	ClientID       string
	InstallationID int64
	PrivateKey     secret.Value
}

func (c Credential) IsApp() bool { return c.ClientID != "" }

// Kind describes the credential without revealing it.
func (c Credential) Kind() string {
	if c.IsApp() {
		return "GitHub App " + c.ClientID
	}
	return "token"
}

// Fingerprint changes when the credential does. Keep it in memory only.
func (c Credential) Fingerprint() [32]byte {
	return sha256.Sum256(fmt.Appendf(nil, "%s\x00%s\x00%d\x00%s", c.Token.Reveal(), c.ClientID, c.InstallationID, c.PrivateKey.Reveal()))
}

// record is credential.json. It points at the secret's file and holds no secret.
type record struct {
	Kind           string `json:"kind"`
	File           string `json:"file"`
	ClientID       string `json:"client_id,omitempty"`
	InstallationID int64  `json:"installation_id,omitempty"`
}

// ReadTokenFile reads a token from a file that must be private to this user.
func ReadTokenFile(path string) (secret.Value, error) {
	raw, err := readPrivate(path)
	if err != nil {
		return secret.Value{}, err
	}
	return ParseToken(string(raw))
}

// ReadKeyFile reads a GitHub App's private key, with the same rule.
func ReadKeyFile(path string) (secret.Value, error) {
	raw, err := readPrivate(path)
	return secret.New(string(raw)), err
}

// ParseToken tidies a pasted token. Errors never repeat the input.
func ParseToken(s string) (secret.Value, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return secret.Value{}, errors.New("the token is empty")
	}
	if strings.ContainsFunc(s, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return secret.Value{}, errors.New("that does not look like a token: it contains spaces or unusual characters")
	}
	return secret.New(s), nil
}

// Load reads the current credential.
func Load(p config.Paths) (Credential, error) {
	raw, err := os.ReadFile(p.CredentialFile())
	if errors.Is(err, fs.ErrNotExist) {
		return Credential{}, ErrNone
	}
	if err != nil {
		return Credential{}, err
	}
	var r record
	if json.Unmarshal(raw, &r) == nil {
		switch r.Kind {
		case "token":
			t, err := ReadTokenFile(r.File)
			return Credential{Token: t}, err
		case "app":
			key, err := ReadKeyFile(r.File)
			return Credential{ClientID: r.ClientID, InstallationID: r.InstallationID, PrivateKey: key}, err
		}
	}
	return Credential{}, fmt.Errorf("%s is damaged; run `%s login` again", p.CredentialFile(), app.Name)
}

// Save stores the credential's secret in the configuration folder and makes it
// the current one.
func Save(p config.Paths, c Credential) error {
	if inSource(p.ConfigDir) {
		return fmt.Errorf("the configuration folder %s is inside the source repository; credentials must stay outside it", p.ConfigDir)
	}
	r := record{Kind: "token", File: filepath.Join(p.ConfigDir, tokenName)}
	content, unused := c.Token, appKeyName
	if c.IsApp() {
		r = record{Kind: "app", File: filepath.Join(p.ConfigDir, appKeyName), ClientID: c.ClientID, InstallationID: c.InstallationID}
		content, unused = c.PrivateKey, tokenName
	}
	if err := config.WriteFile(r.File, []byte(content.Reveal())); err != nil {
		return err
	}
	if err := config.WriteJSON(p.CredentialFile(), r); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(p.ConfigDir, unused))
	return nil
}

// UseTokenFile makes a token file that lives elsewhere the current credential.
// The file is read in place, never copied, so replacing it renews the token.
func UseTokenFile(p config.Paths, path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if inSource(abs) {
		return fmt.Errorf("%s is inside the source repository; keep the token outside it", abs)
	}
	if err := config.WriteJSON(p.CredentialFile(), record{Kind: "token", File: abs}); err != nil {
		return err
	}
	for _, name := range []string{tokenName, appKeyName} { // stored earlier, and unused now
		if old := filepath.Join(p.ConfigDir, name); !sameFile(old, abs) {
			_ = os.Remove(old)
		}
	}
	return nil
}

func sameFile(a, b string) bool {
	x, errA := os.Stat(a)
	y, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(x, y)
}

// Delete forgets the credential. A token file that lives elsewhere is left alone.
func Delete(p config.Paths) error {
	var errs []error
	for _, f := range []string{tokenName, appKeyName, filepath.Base(p.CredentialFile())} {
		if err := os.Remove(filepath.Join(p.ConfigDir, f)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func inSource(path string) bool {
	if app.SourceDir == "" { // a published program does not know where the source is
		for d := filepath.Dir(path); ; d = filepath.Dir(d) {
			if _, err := os.Stat(filepath.Join(d, "internal", "app", "app.go")); err == nil {
				return true
			}
			if d == filepath.Dir(d) {
				return false
			}
		}
	}
	rel, err := filepath.Rel(app.SourceDir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// readPrivate refuses files that other users can read.
func readPrivate(path string) ([]byte, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("the credential file %s is missing; run `%s login`", path, app.Name)
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > 64<<10 {
		return nil, fmt.Errorf("%s is not a credential file", path)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && os.Getuid() != 0 && int(st.Uid) != os.Getuid() {
		return nil, fmt.Errorf("%s belongs to another user", path)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("other users can read %s; make it private with: chmod 600 %s", path, path)
	}
	return io.ReadAll(f)
}
