package cli

import (
	"bytes"
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/credential"
	"github.com/RamonEspinosa/homerun/internal/githubapi"
	"github.com/RamonEspinosa/homerun/internal/secret"
)

const good = "sample-good-credential"

// github accepts one credential, which may serve o/private but not o/limited.
func github(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+good {
			w.WriteHeader(401)
			return
		}
		body := map[string]string{
			"GET /user/repos":      `[{"full_name":"o/private","private":true,"permissions":{"admin":true}}]`,
			"GET /repos/o/private": `{"private":true}`,
			"GET /repos/o/second":  `{"private":true}`,
			"GET /repos/o/public":  `{"id":7,"private":false}`,
			"GET /repos/o/careful": `{"id":7,"private":false}`,
			"GET /repos/o/careful/actions/permissions/fork-pr-contributor-approval": `{"approval_policy":"all_external_contributors"}`,
			"GET /repos/o/public/actions/permissions/fork-pr-contributor-approval":  `{"approval_policy":"first_time_contributors"}`,
			"POST /repos/o/public/actions/runners/registration-token":               `{}`,
			"POST /repos/o/careful/actions/runners/registration-token":              `{}`,
			"GET /repos/o/second/actions/runs":                                      `{}`,
			"POST /repos/o/private/actions/runners/registration-token":              `{}`,
			"POST /repos/o/second/actions/runners/registration-token":               `{}`,
		}[r.Method+" "+r.URL.Path]
		if body == "" {
			w.WriteHeader(403) // also o/private's runs: that permission is missing
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	old := githubapi.DefaultBase
	githubapi.DefaultBase = srv.URL
	t.Cleanup(func() { srv.Close(); githubapi.DefaultBase = old })
}

type machine struct {
	*testing.T
	paths config.Paths
	file  string // a private file with the good credential
}

func fresh(t *testing.T) machine {
	if os.Geteuid() == 0 {
		t.Skip("the commands refuse to run as root")
	}
	github(t)
	d := t.TempDir()
	t.Setenv("HOMERUN_BUILD_DIR", filepath.Join(d, "build")) // not this machine's own
	m := machine{t, config.Paths{ConfigDir: filepath.Join(d, "c"), StateDir: filepath.Join(d, "s")}, filepath.Join(d, "mine")}
	if err := os.WriteFile(m.file, []byte(good+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return m
}

func (m machine) run(stdin string, args ...string) (string, error) {
	m.Helper()
	var out bytes.Buffer
	cmd := root(m.paths, &ui{out: &out})
	cmd.SetArgs(args)
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetErr(&out)
	err := cmd.ExecuteContext(context.Background())
	text := out.String()
	if err != nil {
		text += err.Error()
	}
	if strings.Contains(text, good) || strings.Contains(text, "sample-bad") {
		m.Errorf("%v printed a credential: %s", args, text)
	}
	if strings.Contains(text, "\x1b") {
		m.Errorf("%v printed terminal codes outside a terminal", args)
	}
	return text, err
}

func (m machine) want(text, part string) {
	m.Helper()
	if !strings.Contains(text, part) {
		m.Errorf("%q is missing in:\n%s", part, text)
	}
}

func TestUnattendedSetup(t *testing.T) {
	m := fresh(t)
	out, err := m.run("", "setup", "--no-system")
	if err == nil {
		t.Fatal("setup without answers passed")
	}
	m.want(out, "--token-file")
	out, _ = m.run(good+"\n", "setup", "--no-system", "--token-stdin")
	m.want(out, "--repo owner/repo")
	// It continues with the credential from the previous try.
	out, err = m.run("", "setup", "--no-system", "--repo", "o/private", "--set", "max_jobs=3")
	m.want(out, "signed in from before")
	m.want(out, "3 jobs at a time")
	m.want(out, "Actions: read")
	m.want(out, "jobs are off")
	m.want(out, "image/build.sh")
	if err == nil {
		t.Error("setup claims success although nothing isolates jobs")
	}
	s, err := config.Load(m.paths)
	if err != nil || len(s.Repos) != 1 || s.MaxJobs != 3 {
		t.Errorf("%+v %v", s, err)
	}
	machine := s.Machine
	_, _ = m.run("", "setup", "--no-system", "--repo", "o/second")
	if s, _ = config.Load(m.paths); s.Machine != machine || len(s.Repos) != 2 || s.MaxJobs != 3 {
		t.Errorf("setup again changed answers: %+v", s)
	}
}

func TestPublicRepoIsRefused(t *testing.T) {
	m := fresh(t)
	out, err := m.run("", "setup", "--no-system", "--token-file", m.file, "--repo", "o/public")
	if err == nil {
		t.Error("accepted")
	}
	m.want(out, "public repos are refused")
	if _, err := config.Load(m.paths); err == nil {
		t.Error("saved a public repo")
	}
	_, _ = m.run("", "setup", "--no-system", "--repo", "o/private")
	if out, err = m.run("", "repo", "add", "o/second", "o/public"); err == nil {
		t.Error("accepted")
	}
	m.want(out, "nothing was added")
	if out, _ := m.run("", "repo", "list"); out != "o/private\n" {
		t.Errorf("%q", out)
	}
}

// A public repo comes in only by a person's word, for this one repo, after the risk was
// shown; and that word can be taken back.
func TestAPublicRepoNeedsAPersonsWord(t *testing.T) {
	m := fresh(t)
	allowed := func(want ...string) {
		t.Helper()
		s, err := config.Load(m.paths)
		if got := slices.Sorted(maps.Keys(s.Public)); err != nil || !slices.Equal(got, want) {
			t.Errorf("allowed: %q %v, not %q", got, err, want)
		}
	}
	_, _ = m.run("", "setup", "--no-system", "--token-file", m.file, "--repo", "o/private")
	out, err := m.run("", "repo", "add", "o/public")
	m.want(out, "repo add o/public --public")
	if err == nil {
		t.Error("added without a word")
	}
	out, err = m.run("", "repo", "add", "o/public", "--public")
	m.want(out, "Anyone on GitHub can open a pull request")
	m.want(out, "add --yes")
	if err == nil {
		t.Error("added without an answer")
	}
	allowed()

	out, err = m.run("", "repo", "add", "o/public", "--public", "--yes")
	if err != nil {
		t.Fatal(out)
	}
	m.want(out, "without asking you")
	m.want(out, "https://github.com/o/public/settings/actions")
	allowed("o/public")
	if out, _ = m.run("", "repo", "add", "o/careful", "--public", "--yes"); strings.Contains(out, "Approval") {
		t.Errorf("warns although every pull request waits for a person:\n%s", out)
	}
	out, _ = m.run("", "repo", "add", "o/second", "--public", "--yes")
	m.want(out, "nothing to allow")
	allowed("o/careful", "o/public")
	// It was allowed and is private now. The service is stopped, so nobody else noticed.
	was, _ := config.Load(m.paths)
	was.AllowPublic("o/second", 9)
	if err := config.Save(m.paths, was); err != nil {
		t.Fatal(err)
	}
	if out, err = m.run("", "repo", "add", "o/second", "--public", "--yes"); err != nil {
		t.Error(out)
	}
	allowed("o/careful", "o/public")
	out, _ = m.run("", "repo", "list")
	m.want(out, "o/public  (public repo allowed)")
	m.want(out, "o/second\n")
	if out, _ = m.run("", "repo", "add", "o/unknown", "--public", "--yes"); strings.Contains(out, "nothing to allow") {
		t.Errorf("says that a repo is private without knowing it:\n%s", out)
	}
	if out, err = m.run("", "repo", "add", "o", "--public", "--yes"); err == nil {
		t.Errorf("a whole organization: %s", out)
	}

	// A version from before must be able to read the settings.
	raw, err := os.ReadFile(m.paths.SettingsFile())
	if err != nil || strings.Contains(string(raw), "careful\"]") || strings.Contains(string(raw), `"public"`) {
		t.Errorf("%s %v", raw, err)
	}

	if out, err = m.run("", "repo", "add", "O/Public", "--public=false"); err != nil {
		t.Error(out)
	}
	allowed("o/careful")
	if s, _ := config.Load(m.paths); !s.HasRepo("o/public") {
		t.Error("no longer listed")
	}
	// It must work even if the list cannot be read.
	list, _ := os.ReadFile(m.paths.PublicFile())
	if err := os.WriteFile(m.paths.PublicFile(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err = m.run("", "repo", "add", "o/public", "--public=false"); err != nil {
		t.Error(out)
	}
	allowed()
	if err := os.WriteFile(m.paths.PublicFile(), list, 0o600); err != nil {
		t.Fatal(err)
	}
	// Polling would let strangers use up the token.
	if out, err = m.run("", "config", "dispatch", "polling"); err == nil {
		t.Error("polling with a public repo")
	}
	m.want(out, "dispatch=polling")
	// Removed and added again, it needs a new word.
	_, _ = m.run("", "repo", "remove", "o/careful")
	allowed()
	if _, err := os.Stat(m.paths.PublicFile()); err == nil {
		t.Error("an empty list is left")
	}
	if out, err = m.run("", "repo", "add", "o/careful"); err == nil {
		t.Errorf("came back without a word: %s", out)
	}
}

func TestSetupTakesAPublicRepoByName(t *testing.T) {
	m := fresh(t)
	out, _ := m.run("", "setup", "--no-system", "--token-file", m.file, "--repo", "o/private", "--public-repo", "o/careful")
	m.want(out, "Anyone on GitHub can open a pull request")
	m.want(out, "o/careful, public: strangers can send jobs")
	s, err := config.Load(m.paths)
	if err != nil || len(s.Repos) != 2 || len(s.Public) != 1 || s.PublicID("o/careful") != 7 {
		t.Errorf("%+v %v", s, err)
	}
	// Setup again keeps it and does not ask again.
	out, _ = m.run("", "setup", "--no-system")
	if strings.Contains(out, "Anyone on GitHub") {
		t.Error("asks again")
	}
	m.want(out, "o/careful, public")
}

func TestLoginKeepsTheOldCredentialUntilTheNewOneWorks(t *testing.T) {
	m := fresh(t)
	_, _ = m.run("", "setup", "--no-system", "--token-file", m.file, "--repo", "o/private")
	out, err := m.run("sample-bad", "login", "--token-stdin")
	if err == nil {
		t.Error("accepted a bad credential")
	}
	m.want(out, "not saved")
	if c, err := credential.Load(m.paths); err != nil || c.Token.Reveal() != good {
		t.Errorf("the old credential is gone: %v", err)
	}
	if _, err := m.run(good, "login", "--token-stdin"); err != nil {
		t.Error(err)
	}
}

func TestPollingNeedsItsPermission(t *testing.T) {
	m := fresh(t)
	_, _ = m.run("", "setup", "--no-system", "--token-file", m.file, "--repo", "o/private")
	out, err := m.run("", "config", "dispatch", "polling")
	if err == nil {
		t.Error("accepted")
	}
	m.want(out, "Actions: read")
	_, _ = m.run("", "repo", "add", "o/second")
	if _, err := m.run("", "repo", "remove", "o/private"); err != nil {
		t.Error(err)
	}
	if out, err := m.run("", "config", "dispatch", "polling"); err != nil {
		t.Error(out)
	}
}

func TestStatusWithoutService(t *testing.T) {
	m := fresh(t)
	out, err := m.run("", "status")
	if err == nil {
		t.Error("healthy without setup")
	}
	m.want(out, app.Name+" setup")
	_, _ = m.run("", "setup", "--no-system", "--token-file", m.file, "--repo", "o/private")
	out, err = m.run("", "status")
	if err == nil {
		t.Error("healthy without a service")
	}
	m.want(out, "not running")
	out, _ = m.run("", "status", "--json")
	m.want(out, `"running": false`)
}

func TestEveryCommandExplainsItself(t *testing.T) {
	m := fresh(t)
	for _, c := range root(m.paths, &ui{out: &bytes.Buffer{}}).Commands() {
		if c.Short == "" {
			t.Errorf("%s has no description", c.Name())
		}
	}
	out, err := m.run("", "__complete", "config", "")
	if err != nil {
		t.Error(err)
	}
	m.want(out, "max_jobs")
	_, _ = m.run("", "setup", "--no-system", "--token-file", m.file, "--repo", "o/private")
	out, _ = m.run("", "__complete", "repo", "remove", "")
	m.want(out, "o/private")
}

func TestBootServiceFile(t *testing.T) {
	m := fresh(t)
	out, err := m.run("", "system", "show", "--user", "me", "--home", "/home/me", "--binary", "/home/me/bin/x", "--config-dir", "/c", "--state-dir", "/s")
	if err != nil {
		t.Fatal(err)
	}
	m.want(out, "/home/me/bin/x")
	m.want(out, app.Name)
}

func TestUninstallNamesWhatStillWorks(t *testing.T) {
	token := stillWorks(credential.Credential{Token: secret.New("sample-one")})
	if !strings.Contains(token, "token still works") || !strings.Contains(token, "https://github.com/settings/personal-access-tokens") || strings.Contains(token, "sample") {
		t.Error(token)
	}
	if app := stillWorks(credential.Credential{ClientID: "sample-id"}); !strings.Contains(app, "https://github.com/settings/apps") {
		t.Error(app)
	}
}
