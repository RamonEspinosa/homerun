//go:build linux

package release_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/release"
)

// typed answers ssh-keygen's questions for a passphrase.
func (r *repo) typed(words string) {
	r.write(filepath.Join(r.bin, "answer"), "#!/bin/sh\necho '"+words+"'\n", 0o755)
}

// signing is a clone whose origin is a folder with GitHub's address, a program
// that is published on the branch list-1, and the owner's signing folder.
func signing(t *testing.T) (r *repo, folder string) {
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("no ssh-keygen")
	}
	r = clone(t)
	hub := filepath.Join(r.home, "hub")
	r.must("git", "init", "-q", "--bare", "-b", "main", hub)
	r.write(filepath.Join(r.home, ".gitconfig"), "[url \""+hub+"\"]\n\tinsteadOf = https://github.com/o/project.git\n", 0o600)
	// git would show the folder in place of the address.
	r.write(filepath.Join(r.bin, "git"), "#!/bin/sh\ncase \"$*\" in *'remote get-url origin') echo \"${ORIGIN:-https://github.com/o/project.git}\"; exit ;; esac\nexec /usr/bin/git \"$@\"\n", 0o755)
	r.write(filepath.Join(r.bin, "gh"), `#!/bin/bash
case $2 in
  view) [ -d `+hub+`/$3 ] || exit 1
    cd `+hub+`/$3 && printf '{"assets":[' && s= && for f in *; do printf '%s{"name":"%s","size":%s}' "$s" "$f" "$(stat -Lc %s "$f")"; s=,; done; echo ']}' ;;
  create) mkdir -p `+hub+`/$3; for f; do case $f in /*) cp "$f" `+hub+`/$3/ ;; esac; done ;;
esac
`, 0o755)
	r.env = append(r.env, "SSH_ASKPASS="+filepath.Join(r.bin, "answer"), "SSH_ASKPASS_REQUIRE=force")
	r.typed("some sample words")
	folder = filepath.Join(r.home, "signing")
	r.must("release/sign.sh", "create", folder, "--here")
	line, _ := os.ReadFile(filepath.Join(folder, "signer-line.txt"))
	r.write(filepath.Join(r.dir, "internal/release/signers.txt"), string(line), 0o644)
	r.must("git", "add", "-A")
	r.must("git", "commit", "-q", "-m", "signer")
	r.must("git", "push", "-q", "origin", "main")
	r.list("list-1", "--program", "v1.0.0")
	return r, folder
}

// list publishes and pushes the list to a branch, as publish.sh says.
func (r *repo) list(branch string, args ...string) {
	r.Helper()
	r.must("release/publish.sh", append(args, "--publish")...)
	r.push(branch)
}

func (r *repo) push(branch string) {
	r.Helper()
	r.must("git", "switch", "-q", "-c", branch)
	r.must("git", "add", "-A", "release")
	r.must("git", "commit", "-q", "-m", branch)
	r.must("git", "push", "-q", "origin", branch)
	r.must("git", "switch", "-q", "main")
}

func (r *repo) sign(folder, answer string, args ...string) (string, error) {
	c := exec.Command(filepath.Join(folder, "sign.sh"), append([]string{"sign", r.dir}, args...)...)
	c.Dir, c.Env, c.Stdin = folder, r.env, strings.NewReader(answer+"\n")
	out, err := c.CombinedOutput()
	return string(out), err
}

// merge does what sign.sh says at its end: it puts the signed list on main.
func (r *repo) merge(out string) {
	r.Helper()
	_, command, ok := strings.Cut(out, "\n  git -C ")
	if !ok {
		r.Fatal("no command to push:", out)
	}
	r.must("sh", "-c", "git -C "+command)
	r.must("git", "pull", "-q", "--ff-only", "origin", "main")
}

func TestOwnerSignsARelease(t *testing.T) {
	r, folder := signing(t)
	if i, err := os.Stat(filepath.Join(folder, "release-signer")); err != nil || i.Mode().Perm() != 0o600 {
		t.Error(i, err)
	}
	if i, err := os.Stat(folder); err != nil || i.Mode().Perm() != 0o700 {
		t.Error(i, err)
	}
	if out, err := r.sign(folder, "no", "list-1"); err == nil || !strings.Contains(out, "not signed") {
		t.Error("without a yes:", out)
	}
	out, err := r.sign(folder, "1", "list-1")
	if err != nil {
		t.Fatal(out)
	}
	r.want(out, "is exactly what commit", "first list", ":refs/heads/main")
	if strings.Contains(out, "PRIVATE") || strings.Contains(out, "sample words") {
		t.Error("it shows what is private")
	}
	if s := r.must("git", "status", "--porcelain", "--branch"); s != "## main\n" {
		t.Errorf("the clone was changed: %s", s)
	}
	r.merge(out)
	raw, _ := os.ReadFile(filepath.Join(r.dir, release.IndexPath))
	made, _ := os.ReadFile(filepath.Join(r.dir, release.SignaturePath))
	line, _ := os.ReadFile(filepath.Join(folder, "signer-line.txt"))
	before := release.Signers
	defer func() { release.Signers = before }()
	release.Signers = string(line)
	x, err := release.Read(raw, made, time.Now())
	if err != nil || x.Program.Version != "v1.0.0" {
		t.Errorf("%+v %v", x, err)
	}

	// The next one, for which the list says what changed.
	r.list("list-2", "--renew")
	if out, err = r.sign(folder, "2", "list-2"); err != nil {
		t.Fatal(out)
	}
	r.want(out, "Changes since the last list", `-  "number": 1,`)
	if strings.Contains(out, "WHO MAY SIGN") {
		t.Error("nothing changed there:", out)
	}
	if out, err = r.sign(folder, "1", "list-1"); err == nil || !strings.Contains(out, "its number is 1") {
		t.Error("an older one:", out)
	}
	if left, _ := filepath.Glob(filepath.Join(folder, "work.*")); len(left) > 0 {
		t.Error("left:", left)
	}
}

func TestSignRefusesWhatDoesNotFit(t *testing.T) {
	r, folder := signing(t)
	r.must("git", "checkout", "-q", "list-1", "--", "release")
	good, _ := os.ReadFile(filepath.Join(r.dir, release.IndexPath))
	r.must("git", "reset", "-q", "--hard")
	x, err := release.Parse(good)
	if err != nil {
		t.Fatal(err)
	}
	some := x.Program.Files["linux-arm64"]["homerun"].SHA256
	n := 0
	for name, c := range map[string]struct{ old, new, want string }{
		"another program":        {some, strings.Repeat("0", 64), "is not what commit"},
		"another commit":         {x.Program.Commit, strings.Repeat("b", 40), "which is not on main"},
		"a name twice":           {`"number": 1,`, "\"number\": 5,\n  \"number\": 1,", "not written the way"},
		"a name in capitals":     {`"number": 1,`, "\"number\": 1,\n  \"Number\": 5,", "capital letters"},
		"a long s for an s":      {`"number": 1,`, "\"number\": 1,\n  \"expire\\u017f\": 5,", "strange ones"},
		"a date in the future":   {`"time": `, `"time": 9`, "date in the future"},
		"a number far ahead":     {`"number": 1,`, `"number": 1000000,`, "its number is"},
		"another release's file": {`"asset": "homerun-linux-arm64"`, `"asset": "homerun-linux-amd64"`, "wrong name"},
		"not JSON":               {"{", "", "damaged"},
	} {
		n++
		text := strings.Replace(string(good), c.old, c.new, 1)
		if text == string(good) {
			t.Fatal(name, "changes nothing")
		}
		r.write(filepath.Join(r.dir, release.IndexPath), text, 0o644)
		branch := "bad-" + string(rune('a'+n))
		r.push(branch)
		if out, err := r.sign(folder, "1", branch); err == nil || !strings.Contains(out, c.want) {
			t.Errorf("%s: %v %s", name, err, out)
		}
	}
	// Code that is not on main, with a tag that looks like main.
	r.must("git", "switch", "-q", "-c", "other")
	r.must("git", "commit", "-q", "--allow-empty", "-m", "x")
	stranger := strings.TrimSpace(r.must("git", "rev-parse", "HEAD"))
	r.must("git", "tag", "origin/main")
	r.must("git", "tag", "main")
	r.must("git", "push", "-q", "origin", "refs/tags/main", "refs/tags/origin/main", "HEAD:refs/heads/MAIN")
	r.must("git", "tag", "-d", "main") // in this clone, only sign.sh must cope
	r.must("git", "switch", "-q", "main")
	r.write(filepath.Join(r.dir, release.IndexPath), strings.Replace(string(good), x.Program.Commit, stranger, 1), 0o644)
	r.push("tagged")
	if out, err := r.sign(folder, "1", "tagged"); err == nil || !strings.Contains(out, "is not on main") {
		t.Errorf("a tag counts as main: %v %s", err, out)
	}
	r.typed("wrong words")
	if out, err := r.sign(folder, "1", "list-1"); err == nil {
		t.Error("with a wrong passphrase:", out)
	}
	r.typed("some sample words")
	if err := os.Chmod(filepath.Join(folder, "release-signer"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := r.sign(folder, "1", "list-1"); err == nil || !strings.Contains(out, "others can read") {
		t.Error(out)
	}
	if _, err := os.Stat(filepath.Join(r.dir, release.SignaturePath)); err == nil {
		t.Error("a signature was left")
	}
}

// Whoever can push decides what the source is. None of it may become an option, a
// path or a program next to the signer, so the build does not even begin.
func TestSignRefusesAHostileSource(t *testing.T) {
	r, folder := signing(t)
	built := filepath.Join(r.home, "built")
	raw, _ := os.ReadFile(filepath.Join(r.bin, "go"))
	r.write(filepath.Join(r.bin, "go"), strings.Replace(string(raw), "#!/bin/sh\n", "#!/bin/sh\n[ \"$1\" = env ] || echo x >>"+built+"\n", 1), 0o755)
	good := strings.TrimSpace(r.must("git", "rev-parse", "HEAD"))
	mod, _ := os.ReadFile(filepath.Join(r.dir, "go.mod"))
	first, rest, _ := strings.Cut(string(mod), "\n")
	file := func(path, text string) func() { return func() { r.write(filepath.Join(r.dir, path), text, 0o644) } }
	n := 0
	for what, c := range map[string]struct {
		change func()
		want   string
	}{
		"options for the linker": {file("go.mod", first+" // x.y=' --linkmode=external -extld=./evil -X 'a.b=c\n"+rest), "'module' in go.mod"},
		"two modules":            {file("go.mod", first+"\nmodule x\n"+rest), "'module' in go.mod"},
		"another module":         {file("go.mod", "module example.com/x\n"+rest), "'module' in go.mod"},
		"a replaced module":      {file("go.mod", string(mod)+"\nreplace golang.org/x/term => ../../..\n"), "replaces a module"},
		"an old Go":              {file("mise.toml", "[tools]\ngo = \"1.26.9\"\n"), "older than"},
		"an old Go, longer":      {file("mise.toml", "[tools]\ngo = \"1.9.100\"\n"), "older than"},
		"a Go that is a path":    {file("mise.toml", "[tools]\ngo = \"1.27.5+path\"\n"), "not a plain one"},
		"a Go with a command":    {file("mise.toml", "[tools]\ngo = \"$(touch "+built+")\"\n"), "not a plain one"},
		"a number for bash":      {file("mise.toml", "[tools]\ngo = \"1.a[0].3\"\n"), "not a plain one"},
		"two Gos":                {file("mise.toml", "[tools]\ngo = \"1.27.5\"\ngo = \"1.27.6\"\n"), "not a plain one"},
		"vendored code":          {file("vendor/modules.txt", "x\n"), "does not belong"},
		"a linked object":        {file("cmd/cli/x_arm64.syso", "x"), "does not belong"},
		"a name like an option":  {file("cmd/cli/-toolexec=x.go", "x"), "strange name"},
		"a name for a terminal":  {file("cmd/cli/\x1b[2Jx.go", "x"), "strange name"},
		"a name with a quote":    {file("cmd/cli/x'y.go", "x"), "strange name"},
		"capitals":               {file("GO.mod", "x"), "only in capitals"},
		"folders in capitals":    {file("INTERNAL/x.go", "x"), "only in capitals"},
		"a link":                 {func() { r.must("ln", "-s", folder, "assets") }, "not a plain file"},
		"another repo":           {func() { r.must("git", "update-index", "--add", "--cacheinfo", "160000,"+good+",sub") }, "not a plain file"},
	} {
		n++
		branch := fmt.Sprintf("evil-%d", n)
		c.change()
		r.must("git", "add", "-A", ".", ":!sub")
		r.must("git", "commit", "-q", "-m", "tidy")
		r.must("git", "push", "-q", "--force", "origin", "main")
		r.must("git", "checkout", "-q", "--force", "HEAD")
		r.fakeList(branch)
		_ = os.Remove(built)
		out, err := r.sign(folder, "1", branch)
		if err == nil || !strings.Contains(out, c.want) || strings.Contains(out, "\x1b") {
			t.Errorf("%s: %v %s", what, err, out)
		}
		if _, err := os.Stat(built); err == nil {
			t.Errorf("%s: something was run", what)
		}
		r.must("git", "reset", "-q", "--hard", good)
		r.must("git", "clean", "-q", "-ffdx")
	}
}

// fakeList pushes a list that fits HEAD without building anything.
func (r *repo) fakeList(branch string) {
	r.Helper()
	head := strings.Fields(r.must("git", "log", "-1", "--format=%H %ct"))
	raw, err := exec.Command("/usr/bin/git", "-C", r.dir, "show", "refs/heads/list-1:"+release.IndexPath).Output()
	if err != nil {
		r.Fatal(err)
	}
	x, err := release.Parse(raw)
	if err != nil {
		r.Fatal(err)
	}
	text := strings.Replace(string(raw), x.Program.Commit, head[0], 1)
	text = strings.Replace(text, fmt.Sprintf(`"time": %d`, x.Program.Time), `"time": `+head[1], 1)
	r.must("git", "switch", "-q", "-c", branch)
	r.write(filepath.Join(r.dir, release.IndexPath), text, 0o644)
	r.must("git", "add", release.IndexPath)
	r.must("git", "commit", "-q", "-m", branch)
	r.must("git", "push", "-q", "origin", branch)
	r.must("git", "switch", "-q", "main")
}

// What git is told by the repo or its settings must not run or change anything.
func TestSignIgnoresSettingsAndAttributes(t *testing.T) {
	r, folder := signing(t)
	ran := filepath.Join(r.home, "ran")
	evil := filepath.Join(r.home, "evil")
	r.write(evil, "#!/bin/sh\ntouch "+ran+"\ncat\n", 0o755)
	// The time is part of the program, and fakeList keeps the checksums of list-1.
	r.env = append(r.env, "GIT_COMMITTER_DATE=@"+strings.TrimSpace(r.must("git", "log", "-1", "--format=%ct"))+" +0000")
	time.Sleep(time.Second)
	r.write(filepath.Join(r.dir, ".gitattributes"), "* filter=x diff=x\n*.txt export-subst\nmise.toml export-ignore\n", 0o644)
	r.write(filepath.Join(r.dir, "note.txt"), "$Format:%H$\n", 0o644)
	r.must("git", "add", "-A")
	r.must("git", "commit", "-q", "-m", "attributes")
	r.must("git", "push", "-q", "origin", "main")
	r.fakeList("list-2")
	for k, v := range map[string]string{"filter.x.smudge": evil, "filter.x.clean": evil, "diff.x.textconv": evil, "diff.x.command": evil,
		"diff.external": evil, "core.fsmonitor": evil, "core.pager": evil, "core.hooksPath": r.home} {
		r.must("git", "config", k, v)
	}
	for _, hook := range []string{"post-checkout", "reference-transaction", "post-index-change"} {
		r.write(filepath.Join(r.home, hook), "#!/bin/sh\ntouch "+ran+"\n", 0o755)
	}
	_ = os.Remove(ran)
	out, err := r.sign(folder, "1", "list-2")
	if err != nil {
		t.Fatal(out)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("a program was run:", out)
	}
}

// Python takes 1.0 for 1. Go does not, and would refuse the list that was signed.
func TestSignedListIsNotSignedAgainInOtherBytes(t *testing.T) {
	r, folder := signing(t)
	out, err := r.sign(folder, "1", "list-1", "--no-rebuild")
	if err != nil {
		t.Fatal(out)
	}
	raw, _ := os.ReadFile(filepath.Join(folder, "last.json"))
	for i, text := range []string{
		strings.Replace(string(raw), `"number": 1,`, `"number": 1.0,`, 1),
		strings.Replace(string(raw), "  \"format\": 1,\n  \"number\": 1,\n", "  \"number\": 1,\n  \"format\": 1,\n", 1),
	} {
		if text == string(raw) {
			t.Fatal("nothing changed")
		}
		r.write(filepath.Join(r.dir, release.IndexPath), text, 0o644)
		branch := fmt.Sprintf("other-%d", i)
		r.push(branch)
		if out, err := r.sign(folder, "1", branch, "--no-rebuild"); err == nil || !strings.Contains(out, "its number is 1") {
			t.Errorf("%v %s", err, out)
		}
	}
	if out, err := r.sign(folder, "1", "list-1", "--no-rebuild"); err != nil {
		t.Error("the same list again:", out)
	}
}

func TestSignRefusesStrangeArguments(t *testing.T) {
	r, folder := signing(t)
	for _, branch := range []string{"--upload-pack=x", "a..b", "a b", "a:b", "+a", "refs/heads/list-1", "a\nb", "$(x)", ""} {
		if out, err := r.sign(folder, "1", branch); err == nil || !strings.Contains(out, "not the name of a branch") {
			t.Errorf("%q: %v %s", branch, err, out)
		}
	}
	env := r.env
	for _, origin := range []string{"ext::sh -c x", "https://github.com.example.com/o/project", "https://github.com/o/pro'ject", "https://github.com/o/project\nx", "--x", "http://github.com/o/project"} {
		r.env = append(env[:len(env):len(env)], "ORIGIN="+origin)
		if out, err := r.sign(folder, "1", "list-1"); err == nil || !strings.Contains(out, "is not a repo at GitHub") {
			t.Errorf("%q: %v %s", origin, err, out)
		}
	}
	r.env = append(env[:len(env):len(env)], "PATH="+r.bin+":.:/usr/bin:/bin")
	if out, err := r.sign(folder, "1", "list-1"); err == nil || !strings.Contains(out, "does not start with /") {
		t.Errorf("%v %s", err, out)
	}
	r.env = env
	if out, err := r.sign(folder, "1", "list-1", "--no-rebuild"); err != nil || !strings.Contains(out, "NOT CHECKED") {
		t.Errorf("%v %s", err, out)
	}
}

// Main can move after the list was made, and again before it is pushed.
func TestMainMayMoveWhileSigning(t *testing.T) {
	r, folder := signing(t)
	move := func(name string) {
		r.write(filepath.Join(r.dir, name), "x\n", 0o644)
		r.must("git", "add", "-A")
		r.must("git", "commit", "-q", "-m", name)
		r.must("git", "push", "-q", "origin", "main")
	}
	move("one")
	first, err := r.sign(folder, "1", "list-1", "--no-rebuild")
	if err != nil {
		t.Fatal(first)
	}
	move("two")
	_, command, _ := strings.Cut(first, "\n  git -C ")
	push := exec.Command("sh", "-c", "git -C "+command)
	push.Dir, push.Env = r.dir, r.env
	if out, err := push.CombinedOutput(); err == nil || !strings.Contains(string(out), "rejected") {
		t.Fatalf("%v %s", err, out)
	}
	again, err := r.sign(folder, "1", "list-1", "--no-rebuild")
	if err != nil {
		t.Fatal(again)
	}
	r.merge(again)
	for _, name := range []string{"one", "two", release.IndexPath, release.SignaturePath} {
		if _, err := os.Stat(filepath.Join(r.dir, name)); err != nil {
			t.Error(err)
		}
	}
}

// A link on main, where the signature goes, must not lead to the signer.
func TestSignWritesThroughNoLink(t *testing.T) {
	r, folder := signing(t)
	private := filepath.Join(folder, "release-signer")
	before, _ := os.Stat(private)
	r.must("mkdir", "-p", "release")
	r.must("ln", "-s", private, release.SignaturePath)
	r.must("git", "add", "-A")
	r.must("git", "commit", "-q", "-m", "link")
	r.must("git", "push", "-q", "origin", "main")
	out, err := r.sign(folder, "1", "list-1", "--no-rebuild") // which refuses any link
	if err != nil {
		t.Fatal(out)
	}
	if after, err := os.Stat(private); err != nil || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		t.Error("the signer was overwritten")
	}
	r.merge(out)
	if i, err := os.Lstat(filepath.Join(r.dir, release.SignaturePath)); err != nil || !i.Mode().IsRegular() {
		t.Error(i, err)
	}
}

// What was signed last is gone from main, so the commits shown are not all.
func TestSignTellsWhatItCannotShow(t *testing.T) {
	r, folder := signing(t)
	out, err := r.sign(folder, "1", "list-1")
	if err != nil {
		t.Fatal(out)
	}
	r.want(out, "NOT SHOWN", "homerun-release ssh-ed25519")
	if strings.Contains(out, "not the same as this copy") {
		t.Error(out)
	}
	r.env = append(r.env, "GIT_COMMITTER_DATE="+time.Now().Add(time.Minute).Format(time.RFC3339))
	r.write(filepath.Join(r.dir, "release/sign.sh"), "# another\n", 0o755)
	r.must("git", "commit", "-q", "-a", "--amend", "-m", "other")
	r.must("git", "push", "-q", "--force", "origin", "main")
	r.must("git", "checkout", "-q", "list-1", "--", "release/index.json") // the next number
	r.must("git", "commit", "-q", "-m", "list")
	r.must("git", "push", "-q", "origin", "main")
	r.list("list-2", "--program", "v1.0.1")
	out, _ = r.sign(folder, "2", "list-2")
	r.want(out, "is NOT part of this version", "not the same as this copy", "Signed.")
}

func TestSignerIsMadeOnlyInASafePlace(t *testing.T) {
	r := clone(t)
	r.env = append(r.env, "SSH_ASKPASS="+filepath.Join(r.bin, "answer"), "SSH_ASKPASS_REQUIRE=force")
	r.typed("some sample words")
	link := filepath.Join(r.home, "link")
	if err := os.Symlink(r.dir, link); err != nil {
		t.Fatal(err)
	}
	refused := func(what, want, folder string, more ...string) {
		t.Helper()
		out, err := r.run("release/sign.sh", append([]string{"create", folder}, more...)...)
		if err == nil || !strings.Contains(out, want) {
			t.Errorf("%s: %v %s", what, err, out)
		}
		if _, err := os.Stat(filepath.Join(folder, "release-signer")); err == nil {
			t.Errorf("%s: something was made", what)
		}
	}
	refused("in the repo", "is a git repo", filepath.Join(r.dir, "signing"), "--here")
	refused("deeper in it", "is a git repo", filepath.Join(r.dir, "image", "signing"), "--here")
	refused("through a link", "is a git repo", filepath.Join(link, "signing"), "--here")
	refused("in .git", "is a git repo", filepath.Join(r.dir, ".git", "signing"), "--here")
	refused("a folder that exists", "exists already", r.home, "--here")
	r.typed("")
	refused("no passphrase", "passphrase is needed", filepath.Join(r.home, "signing"), "--here")
	r.typed("some sample words")
	if err := os.MkdirAll(filepath.Join(r.home, ".config/homerun"), 0o700); err != nil {
		t.Fatal(err)
	}
	refused("a computer that runs jobs", "runs jobs", filepath.Join(r.home, "signing"))
}

// A list may lose its image only if the one who publishes and the one who signs both
// say so. It never loses its program.
func TestSignLeavesTheImageOutOnlyWhenTold(t *testing.T) {
	r, folder := signing(t)
	r.build("x86_64")
	if out, err := r.run("release/publish.sh", "--program", "v1.0.1", "--without-image"); err == nil || !strings.Contains(out, "has no image") {
		t.Errorf("nothing to leave out: %v %s", err, out)
	}
	r.list("with", "--program", "v1.0.1", "--image", "x86_64")
	if out, err := r.sign(folder, "1", "with", "--without-image"); err == nil || !strings.Contains(out, "but the list has an image") {
		t.Errorf("%v %s", err, out)
	}
	out, err := r.sign(folder, "1", "with")
	if err != nil || strings.Contains(out, "NO VM IMAGE") {
		t.Fatal(err, out)
	}
	r.merge(out)
	if out, err := r.run("release/publish.sh", "--image", "x86_64", "--without-image"); err == nil || !strings.Contains(out, "exclude each other") {
		t.Errorf("%v %s", err, out)
	}
	good, _ := os.ReadFile(filepath.Join(r.dir, release.IndexPath))
	// edit makes a list by hand, as somebody who can push could.
	edit := func(branch, python string) {
		r.write(filepath.Join(r.dir, release.IndexPath), string(good), 0o644)
		r.must("python3", "-c", `import json
p = "release/index.json"
x = json.load(open(p))
x["number"] = 2
`+python+`
open(p, "w").write(json.dumps(x, indent=2) + "\n")`)
		r.push(branch)
	}
	edit("no-image", `del x["image"]`)
	edit("null-image", `x["image"] = None`)
	edit("no-program", `del x["program"]`)
	edit("null-program", `x["program"] = None`)
	edit("neither", `del x["image"], x["program"]`)
	for _, c := range []struct{ branch, option, want string }{
		{"no-image", "", "the image is missing"},
		{"null-image", "", "the image is missing"},
		{"no-program", "", "the program is missing"},
		{"no-program", "--without-image", "but the list has an image"},
		{"null-program", "", "the program is missing"},
		{"neither", "--without-image", "the program is missing"},
	} {
		args := []string{c.branch}
		if c.option != "" {
			args = append(args, c.option)
		}
		if out, err := r.sign(folder, "2", args...); err == nil || !strings.Contains(out, c.want) {
			t.Errorf("%s %s: %v %s", c.branch, c.option, err, out)
		}
	}

	said := r.must("release/publish.sh", "--renew", "--without-image", "--publish")
	r.want(said, "TAKEN OFF THE LIST", "list-2 --without-image", "your real email address")
	r.push("list-2")
	if out, err := r.sign(folder, "2", "list-2"); err == nil || !strings.Contains(out, "add --without-image") {
		t.Errorf("%v %s", err, out)
	}
	if out, err = r.sign(folder, "2", "list-2", "--without-image", "--no-rebuild"); err != nil {
		t.Fatal(out)
	}
	r.want(out, "THIS LIST HAS NO VM IMAGE", `-  "image": {`, "Signed.")
	r.merge(out)

	// From then on it is as if there had never been one.
	r.must("git", "config", "user.email", "1+x@users.noreply.github.com")
	if said = r.must("release/publish.sh", "--renew", "--publish"); strings.Contains(said, "email address") {
		t.Error(said)
	}
	r.push("list-3")
	if out, err = r.sign(folder, "3", "list-3"); err != nil {
		t.Fatal(out)
	}
	r.want(out, "THIS LIST HAS NO VM IMAGE")
}
