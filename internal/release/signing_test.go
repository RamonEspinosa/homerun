package release_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/release"
	"github.com/RamonEspinosa/homerun/internal/release/fake"
)

func TestSignersFileIsReadable(t *testing.T) {
	before := release.Open
	defer func() { release.Open = before }()
	release.Open = "test"
	lines := 0
	for line := range strings.Lines(release.Signers) {
		if line = strings.TrimSpace(line); line != "" && line[0] != '#' {
			lines++
		}
	}
	if err := release.Closed(); (err == nil) != (lines > 0) {
		t.Errorf("%d signers: %v", lines, err)
	} else if err != nil && err != release.ErrClosed {
		t.Error(err)
	}
}

func TestNothingIsTakenWithoutGoodSigners(t *testing.T) {
	s := fake.New(t)
	s.Publish(release.Index{})
	raw, sig := s.Files()
	good := fake.Owner().Line()
	f := strings.Fields(good)
	for name, text := range map[string]string{
		"empty":             "",
		"only comments":     "# nobody\n",
		"another name":      "somebody " + f[1] + " " + f[2],
		"another kind":      f[0] + " ssh-rsa " + f[2],
		"options":           f[0] + " cert-authority " + f[1] + " " + f[2],
		"cut short":         f[0] + " " + f[1] + " " + f[2][:40],
		"zeros":             f[0] + " " + f[1] + " " + base64.StdEncoding.EncodeToString(make([]byte, 51)),
		"good and a broken": good + "x\n",
	} {
		release.Signers = text // New's cleanup puts it back
		if err := release.Closed(); !errors.Is(err, release.ErrClosed) {
			t.Errorf("%s: open: %v", name, err)
		}
		if _, err := release.Read(raw, sig, time.Now()); !errors.Is(err, release.ErrUntrusted) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestOnlyTheSignedListIsRead(t *testing.T) {
	s := fake.New(t)
	x := release.Index{Image: s.Image("2027.01.01", 1, []byte("disk"))}
	s.Publish(x)
	raw, sig := s.Files()
	s.Publish(release.Index{Number: 9})
	_, other := s.Files()
	flipped := bytes.Clone(raw)
	flipped[bytes.Index(raw, []byte(`"sha256":"`))+12] ^= 1
	block := func(change func([]byte) []byte) []byte {
		lines := strings.Split(strings.TrimSpace(string(sig)), "\n")
		body, err := base64.StdEncoding.DecodeString(strings.Join(lines[1:len(lines)-1], ""))
		if err != nil {
			t.Fatal(err)
		}
		return []byte(lines[0] + "\n" + base64.StdEncoding.EncodeToString(change(body)) + "\n" + lines[len(lines)-1] + "\n")
	}
	if _, err := release.Read(raw, block(func(b []byte) []byte { return b }), time.Now()); err != nil {
		t.Fatal("the test's own packing:", err)
	}
	for name, c := range map[string][2][]byte{
		"no signature":           {raw, nil},
		"one changed character":  {flipped, sig},
		"a space at the end":     {append(bytes.Clone(raw), ' '), sig},
		"cut short":              {raw[:len(raw)-1], sig},
		"nothing":                {nil, sig},
		"another list's":         {raw, other},
		"a stranger's":           {raw, fake.NewSigner().Sign(raw, release.Namespace)},
		"made for a file":        {raw, fake.Owner().Sign(raw, "file")},
		"made for a later kind":  {raw, fake.Owner().Sign(raw, "homerun-index-v2")},
		"a signature cut short":  {raw, sig[:len(sig)/2]},
		"no armor":               {raw, []byte("signature")},
		"something behind it":    {raw, append(bytes.Clone(sig), sig...)},
		"too large":              {raw, append(bytes.Repeat([]byte("\n"), 5000), sig...)},
		"a changed last byte":    {raw, block(func(b []byte) []byte { b[len(b)-1] ^= 1; return b })},
		"a changed first number": {raw, block(func(b []byte) []byte { b[9] = 2; return b })},
		"a byte less":            {raw, block(func(b []byte) []byte { return b[:len(b)-1] })},
		"a byte more":            {raw, block(func(b []byte) []byte { return append(b, 0) })},
		"empty inside":           {raw, block(func([]byte) []byte { return nil })},
	} {
		if _, err := release.Read(c[0], c[1], time.Now()); !errors.Is(err, release.ErrUntrusted) {
			t.Errorf("%s: %v", name, err)
		}
		s.Replace(c[0], c[1])
		if _, err := s.Source().Index(ctx); err == nil {
			t.Errorf("%s was taken from GitHub", name)
		}
	}
	s.Replace(raw, sig)
	if got, err := s.Source().Index(ctx); err != nil || got.Image.Version != "2027.01.01" || !release.Trusted(got.Signer) || got.Sum == "" {
		t.Errorf("%+v %v", got, err)
	}
	// GitHub's answer is cut at 1 MB, so a larger list is never the signed one.
	big := append(bytes.Clone(raw), bytes.Repeat([]byte(" "), 1<<20)...)
	s.Replace(big, fake.Owner().Sign(big, release.Namespace))
	if _, err := s.Source().Index(ctx); !errors.Is(err, release.ErrUntrusted) {
		t.Errorf("too large: %v", err)
	}
}

// A signed list that is damaged inside is refused as well.
func TestSignatureIsNoExcuse(t *testing.T) {
	fake.New(t)
	raw := []byte(`{"format":1,"number":1,"expires":4000000000,"program":{"version":"v1","tag":"../x","time":1}}`)
	if _, err := release.Read(raw, fake.Owner().Sign(raw, release.Namespace), time.Now()); err == nil {
		t.Error("taken")
	}
}

func TestOldListIsRefused(t *testing.T) {
	s := fake.New(t)
	end := time.Now().Add(time.Hour)
	s.Publish(release.Index{Expires: end.Unix()})
	raw, sig := s.Files()
	if _, err := release.Read(raw, sig, end.Add(-time.Minute)); err != nil {
		t.Error(err)
	}
	if _, err := release.Read(raw, sig, end); !errors.Is(err, release.ErrUntrusted) || !strings.Contains(err.Error(), "valid until") {
		t.Error(err)
	}
}

func TestSecondSigner(t *testing.T) {
	fake.New(t)
	spare := fake.NewSigner()
	raw, _ := json.Marshal(release.Index{Format: release.Format, Number: 1, Expires: time.Now().Add(time.Hour).Unix()})
	sig := spare.Sign(raw, release.Namespace)
	release.Signers = fake.Owner().Line() + spare.Line()
	x, err := release.Read(raw, sig, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	release.Signers = fake.Owner().Line() // the spare one was stolen
	if _, err := release.Read(raw, sig, time.Now()); err == nil || release.Trusted(x.Signer) {
		t.Error("still trusted:", err)
	}
}

// The real tool makes the signature, and reads signers.txt.
func TestOpenSSHAgrees(t *testing.T) {
	tool, err := exec.LookPath("ssh-keygen")
	if err != nil {
		t.Skip("no ssh-keygen")
	}
	s, d := fake.New(t), t.TempDir()
	run := func(stdin []byte, args ...string) error {
		c := exec.Command(tool, args...)
		c.Stdin = bytes.NewReader(stdin)
		out, err := c.CombinedOutput()
		if err != nil {
			t.Logf("%v: %s", args, out)
		}
		return err
	}
	at, list := filepath.Join(d, "throwaway"), filepath.Join(d, "index.json")
	if err := run(nil, "-q", "-t", "ed25519", "-N", "", "-f", at); err != nil {
		t.Fatal(err)
	}
	public, _ := os.ReadFile(at + ".pub")
	f := strings.Fields(string(public))
	s.Publish(release.Index{})
	raw, ours := s.Files()
	_ = os.WriteFile(list, raw, 0o600)
	if err := run(nil, "-q", "-Y", "sign", "-f", at, "-n", release.Namespace, list); err != nil {
		t.Fatal(err)
	}
	theirs, _ := os.ReadFile(list + ".sig")
	release.Signers = "# two\n" + fake.Owner().Line() + release.Signer + " " + f[0] + " " + f[1] + "\n"
	if _, err := release.Read(raw, theirs, time.Now()); err != nil {
		t.Error(err)
	}
	allowed := filepath.Join(d, "signers.txt")
	_ = os.WriteFile(allowed, []byte(release.Signers), 0o600)
	_ = os.WriteFile(list+".sig", ours, 0o600)
	if err := run(raw, "-Y", "verify", "-f", allowed, "-I", release.Signer, "-n", release.Namespace, "-s", list+".sig"); err != nil {
		t.Error("ssh-keygen refuses ours")
	}
}

// An expired list is a lack of news; any other fault of a list is not.
func TestOnlyAgeMakesAListExpired(t *testing.T) {
	s := fake.New(t)
	s.Publish(release.Index{Expires: time.Now().Add(time.Hour).Unix()})
	raw, sig := s.Files()
	if _, err := release.Read(raw, sig, time.Now().Add(1000*24*time.Hour)); !errors.Is(err, release.ErrExpired) || !errors.Is(err, release.ErrUntrusted) {
		t.Error(err)
	}
	if _, err := release.Read(append(raw, ' '), sig, time.Now().Add(1000*24*time.Hour)); err == nil || errors.Is(err, release.ErrExpired) {
		t.Error(err)
	}
}
