package credential

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/secret"
)

func TestSaveSwitchDelete(t *testing.T) {
	p := config.Paths{ConfigDir: filepath.Join(t.TempDir(), "c")}
	if _, err := Load(p); !errors.Is(err, ErrNone) {
		t.Fatal(err)
	}
	if err := Save(p, Credential{Token: secret.New("sample-one")}); err != nil {
		t.Fatal(err)
	}
	c, err := Load(p)
	if err != nil || c.Token.Reveal() != "sample-one" || c.IsApp() {
		t.Fatalf("%v %v", c, err)
	}
	stored := filepath.Join(p.ConfigDir, tokenName)
	for _, f := range []string{stored, p.CredentialFile()} {
		if fi, _ := os.Stat(f); fi.Mode().Perm() != 0o600 {
			t.Errorf("%s has mode %o", f, fi.Mode().Perm())
		}
	}
	if raw, _ := os.ReadFile(p.CredentialFile()); strings.Contains(string(raw), "sample-one") {
		t.Error("the record contains the secret")
	}
	if err := Save(p, Credential{ClientID: "Iv1", InstallationID: 7, PrivateKey: secret.New("sample-key")}); err != nil {
		t.Fatal(err)
	}
	if c, err = Load(p); err != nil || c.PrivateKey.Reveal() != "sample-key" || c.InstallationID != 7 {
		t.Fatalf("%v %v", c, err)
	}
	if _, err := os.Stat(stored); err == nil {
		t.Error("the old token was left behind")
	}
	if err := Delete(p); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(p); !errors.Is(err, ErrNone) {
		t.Fatal(err)
	}
}

func TestTokenFileInPlace(t *testing.T) {
	p := config.Paths{ConfigDir: filepath.Join(t.TempDir(), "c")}
	f := filepath.Join(t.TempDir(), "mine")
	_ = os.WriteFile(f, []byte("one\n"), 0o644)
	_ = os.Chmod(f, 0o644)
	if err := UseTokenFile(p, f); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(p); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Errorf("a file others can read was accepted: %v", err)
	}
	_ = os.Chmod(f, 0o600)
	a, err := Load(p)
	if err != nil || a.Token.Reveal() != "one" {
		t.Fatal(err)
	}
	_ = os.WriteFile(f, []byte("two\n"), 0o600)
	b, _ := Load(p)
	if a.Fingerprint() == b.Fingerprint() {
		t.Error("renewing the file did not change the fingerprint")
	}
	if err := Delete(p); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f); err != nil {
		t.Error("Delete removed a file it does not own")
	}
}

func TestRefusesSourceRepo(t *testing.T) {
	src := t.TempDir()
	app.SourceDir = src
	defer func() { app.SourceDir = "" }()
	p := config.Paths{ConfigDir: filepath.Join(src, "conf")}
	if Save(p, Credential{Token: secret.New("t")}) == nil {
		t.Error("saved inside the repository")
	}
	if UseTokenFile(config.Paths{ConfigDir: t.TempDir()}, filepath.Join(src, "mine")) == nil {
		t.Error("accepted a token inside the repository")
	}
}

func TestParseTokenErrorsHideInput(t *testing.T) {
	_, err := ParseToken("abc def")
	if err == nil || strings.Contains(err.Error(), "abc") {
		t.Errorf("%v", err)
	}
}

func TestTokenFileReplacesStoredSecret(t *testing.T) {
	p := config.Paths{ConfigDir: filepath.Join(t.TempDir(), "c")}
	if err := Save(p, Credential{Token: secret.New("sample-one")}); err != nil {
		t.Fatal(err)
	}
	stored := filepath.Join(p.ConfigDir, tokenName)
	if err := UseTokenFile(p, stored); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(p); err != nil {
		t.Errorf("the token in use was deleted: %v", err)
	}
	f := filepath.Join(t.TempDir(), "mine")
	_ = os.WriteFile(f, []byte("sample-two"), 0o600)
	if err := UseTokenFile(p, f); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stored); err == nil {
		t.Error("the unused token was left behind")
	}
}
