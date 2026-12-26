//go:build linux

package release_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/release"
)

// key is the public part of a signer, as in signers.txt.
func key(b byte) string {
	return base64.StdEncoding.EncodeToString(append([]byte("\x00\x00\x00\x0bssh-ed25519\x00\x00\x00\x20"), bytes.Repeat([]byte{b}, 32)...))
}

// What sign.sh shows the owner as "who may sign" is what a program takes: for every
// file, both name the same signers, or both refuse it.
func TestScriptAndProgramTrustTheSame(t *testing.T) {
	text, err := os.ReadFile("sign.sh")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, _ := strings.Cut(string(text), "\nmay_sign() {\n")
	body, _, ok := strings.Cut(rest, "\n}\n")
	if !ok {
		t.Fatal("sign.sh has no may_sign")
	}
	script := "set -euo pipefail; export LC_ALL=C; signer=homerun-release\nat() { cat \"$file\"; }\nmay_sign() {\n" + body + "\n}\nfile=$1; may_sign x"

	owner, other := key(1), key(2)
	a, b := "homerun-release ssh-ed25519 "+owner, "homerun-release ssh-ed25519 "+other
	const refused = "refused"
	before, opened := release.Signers, release.Open
	defer func() { release.Signers, release.Open = before, opened }()
	release.Open = "test"
	for name, c := range map[string]struct{ text, want string }{
		"one":                       {a + "\n", "a"},
		"two":                       {"# two\n\n" + a + "\n" + b + "\n", "ab"},
		"no newline at the end":     {a + "\n" + b, "ab"},
		"twice":                     {a + "\n" + a + "\n", "a"},
		"nobody":                    {"# nobody\n", ""},
		"empty":                     {"", ""},
		"a NUL in a comment":        {"# x\x00\n" + a + "\n" + b + "\n", refused},
		"a NUL far behind":          {a + "\n" + strings.Repeat("# pad\n", 2000) + "# \x00\n" + b + "\n", refused},
		"a NUL and 200 KB":          {a + "\n" + strings.Repeat("# pad pad\n", 20000) + "# \x00\n" + b + "\n", refused},
		"too large":                 {a + "\n#" + strings.Repeat("x", 16384) + "\n" + b + "\n", refused},
		"as large as it may be":     {a + "\n#" + strings.Repeat("x", 16384-len(a)-len(b)-3) + "\n" + b, "ab"},
		"one byte more":             {a + "\n#" + strings.Repeat("x", 16384-len(a)-len(b)-2) + "\n" + b, refused},
		"Windows line ends":         {a + "\r\n" + b + "\r\n", refused},
		"a hidden line":             {a + "\n# c\r" + b + "\n", refused},
		"tabs":                      {a + "\n" + strings.ReplaceAll(b, " ", "\t") + "\n", refused},
		"two spaces":                {a + "\n" + strings.Replace(b, " ", "  ", 1) + "\n", refused},
		"a space before":            {a + "\n " + b + "\n", refused},
		"a space behind":            {a + "\n" + b + " \n", refused},
		"a space before a comment":  {a + "\n # " + b + "\n", refused},
		"only a space":              {a + "\n \n", refused},
		"a no-break space":          {a + "\n\u00a0" + b + "\n", refused},
		"next line for a space":     {a + "\n" + strings.ReplaceAll(b, " ", "\u0085") + "\n", refused},
		"a form feed":               {a + "\n\f" + b + "\n", refused},
		"no UTF-8 in a comment":     {"# \xff\xfe\n" + a + "\n" + b + "\n", refused},
		"no UTF-8 before":           {a + "\n\xff" + b + "\n", refused},
		"other letters":             {"# é\n" + a + "\n", refused},
		"a mark at the start":       {"\ufeff" + a + "\n" + b + "\n", refused},
		"codes for the screen":      {a + "\n# \x1b[2J\n" + b + "\n", refused},
		"delete":                    {a + "\n# \x7f\n", refused},
		"options":                   {a + "\nhomerun-release cert-authority ssh-ed25519 " + other + "\n", refused},
		"a namespace":               {a + "\nhomerun-release namespaces=\"file\" ssh-ed25519 " + other + "\n", refused},
		"a comment behind the key":  {a + "\n" + b + " me\n", refused},
		"a name in quotes":          {a + "\n\"homerun-release\" ssh-ed25519 " + other + "\n", refused},
		"any name":                  {a + "\n* ssh-ed25519 " + other + "\n", refused},
		"two names":                 {a + "\nhomerun-release,x ssh-ed25519 " + other + "\n", refused},
		"another kind":              {a + "\nhomerun-release ssh-rsa " + other + "\n", refused},
		"a key cut short":           {a + "\n" + b[:len(b)-1] + "\n", refused},
		"a key with more":           {a + "\n" + b + "AAAA\n", refused},
		"a key with an equals sign": {a + "\n" + b[:len(b)-1] + "=\n", refused},
		"another length inside":     {a + "\n" + strings.Replace(b, "AAAAIAIC", "AAAAIQIC", 1) + "\n", refused},
	} {
		release.Signers = c.text
		program := ""
		for i, k := range []string{owner, other} {
			raw, _ := base64.StdEncoding.DecodeString(k)
			sum := sha256.Sum256(raw)
			if release.Trusted("SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])) {
				program += string("ab"[i])
			}
		}
		if err := release.Closed(); err != nil && err != release.ErrClosed {
			program = refused
		}
		file := filepath.Join(t.TempDir(), "signers.txt")
		if err := os.WriteFile(file, []byte(c.text), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command("bash", "-c", script, "x", file).Output()
		shown := ""
		if err != nil {
			shown = refused
		} else {
			for line := range strings.Lines(string(out)) {
				if mark := map[string]string{a + "\n": "a", b + "\n": "b"}[line]; mark == "" {
					t.Errorf("%s: the script shows %q", name, line)
				} else if !strings.Contains(shown, mark) {
					shown += mark
				}
			}
		}
		if program != c.want || shown != c.want {
			t.Errorf("%s: the program trusts %q, the script shows %q, want %q", name, program, shown, c.want)
		}
	}
}

// A stranger's signer that the owner would not be shown, in a list for a folder that
// has signed nothing yet, and in one that has.
func TestSignRefusesHiddenSigners(t *testing.T) {
	r, folder := signing(t)
	path := filepath.Join(r.dir, "internal/release/signers.txt")
	good, _ := os.ReadFile(path)
	stranger := "homerun-release ssh-ed25519 " + key(9) + "\n"
	try := func(n int, version, text string) (string, error) {
		r.Helper()
		r.write(path, text, 0o644)
		r.env = append(r.env, "GIT_COMMITTER_DATE="+time.Now().Add(time.Duration(n)*time.Minute).Format(time.RFC3339))
		r.must("git", "commit", "-q", "-am", "signers")
		r.must("git", "push", "-q", "origin", "main")
		branch := fmt.Sprint("try-", n)
		r.list(branch, "--program", version)
		return r.sign(folder, "1", branch, "--no-rebuild")
	}
	for i, text := range []string{
		"# x\x00\n" + string(good) + stranger,
		string(good) + strings.Repeat("# pad pad\n", 20000) + "# \x00\n" + stranger,
	} {
		out, err := try(i+1, fmt.Sprintf("v1.0.%d", i+1), text)
		if err == nil || strings.Contains(out, "Signed.") || !strings.Contains(out, "not signed: ") {
			t.Errorf("signed with a hidden signer:\n%s", out)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(folder, "last.json")); len(left) > 0 {
		t.Error("it remembers a list that was not signed")
	}
	out, err := try(3, "v1.0.3", string(good)+stranger)
	if err != nil {
		t.Fatal(out)
	}
	r.want(out, strings.TrimSpace(string(good)), strings.TrimSpace(stranger), "Signed.")
}
