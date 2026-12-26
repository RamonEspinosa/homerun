package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/credential"
	"github.com/RamonEspinosa/homerun/internal/dispatch"
	"github.com/RamonEspinosa/homerun/internal/githubapi"
	"github.com/RamonEspinosa/homerun/internal/runner/fake"
	"github.com/RamonEspinosa/homerun/internal/secret"
)

// idle is a GitHub that accepts everything and has no jobs.
type idle struct{ dispatch.Source }

func (idle) Allowed(context.Context, config.Target) error                      { return nil }
func (idle) Unregister(context.Context, config.Target, dispatch.Options) error { return nil }
func (idle) Open(context.Context, config.Target, dispatch.Options, bool) (dispatch.Source, error) {
	return idle{}, nil
}
func (idle) Listen(ctx context.Context, _ func() dispatch.Offer, report func(dispatch.Report)) error {
	report(dispatch.Report{})
	<-ctx.Done()
	return ctx.Err()
}

func TestSizesOfARepoShareOneQuestion(t *testing.T) {
	var lists atomic.Int32
	old := time.Now().Add(-time.Hour).Format(time.RFC3339)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/jobs") {
			fmt.Fprintf(w, `{"jobs":[{"id":1,"status":"queued","created_at":%q,"labels":["x","ci-large"]}]}`, old)
			return
		}
		lists.Add(1)
		fmt.Fprint(w, `{"workflow_runs":[{"id":1}]}`)
	}))
	defer srv.Close()
	base := githubapi.DefaultBase
	githubapi.DefaultBase = srv.URL
	defer func() { githubapi.DefaultBase = base }()

	ctx, cancel := context.WithCancel(t.Context())
	store, err := dispatch.OpenStore(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	d, err := dispatch.New(ctx, fake.New(), store, dispatch.DefaultTiming, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); d.Wait() }()
	repo := config.Target{Owner: "o", Repo: "r"}
	d.Apply(dispatch.Plan{Provider: idle{}, Targets: []config.Target{repo, repo.In("large"), repo.In("xl")}, Limit: 1})
	for listening := 0; listening < 3; time.Sleep(time.Millisecond) {
		listening = 0
		targets, _ := d.Status()
		for _, x := range targets {
			if x.State == "listening" {
				listening++
			}
		}
	}
	s := strays{label: func(pool string) string { return "ci-" + pool }}
	s.look(ctx, githubapi.New(credential.Credential{Token: secret.New("sample")}), d, 1)
	for end := time.Now().Add(10 * time.Second); len(s.hints()) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("no hint")
		}
	}
	if n := lists.Load(); n != 2 || len(s.hints()) != 1 || !strings.Contains(s.hints()[0], "ci-large") {
		t.Errorf("%d lists of runs, want the queued and the running ones once; hints %q", n, s.hints())
	}
}

type open struct{ idle }

func (open) Allowed(context.Context, config.Target) error {
	return &githubapi.PublicError{Target: "o/r", ID: 7}
}

// Nobody looks at the jobs of a public repo, of which strangers can send thousands. But
// status warns if GitHub runs them without asking.
func TestAPublicRepoIsAskedAboutApprovalOnly(t *testing.T) {
	var asked, others atomic.Int32
	policy := atomic.Value{}
	policy.Store("first_time_contributors")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/fork-pr-contributor-approval") {
			others.Add(1)
			return
		}
		asked.Add(1)
		fmt.Fprintf(w, `{"approval_policy":%q}`, policy.Load())
	}))
	defer srv.Close()
	base := githubapi.DefaultBase
	githubapi.DefaultBase = srv.URL
	defer func() { githubapi.DefaultBase = base }()
	ctx, cancel := context.WithCancel(t.Context())
	store, err := dispatch.OpenStore(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	d, err := dispatch.New(ctx, fake.New(), store, dispatch.DefaultTiming, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); d.Wait() }()
	repo := config.Target{Owner: "o", Repo: "r"}
	d.Apply(dispatch.Plan{Provider: open{}, Targets: []config.Target{repo, repo.In("large")}, Limit: 1, Public: map[string]int64{"o/r": 7}})
	for listening := 0; listening < 2; time.Sleep(time.Millisecond) {
		listening = 0
		targets, _ := d.Status()
		for _, x := range targets {
			if x.State == "listening" && x.Public {
				listening++
			}
		}
	}
	s := strays{label: func(pool string) string { return "ci-" + pool }}
	api := githubapi.New(credential.Credential{Token: secret.New("sample")})
	hints := func(n int) {
		t.Helper()
		s.next = time.Time{}
		s.look(ctx, api, d, 1)
		for end := time.Now().Add(10 * time.Second); len(s.hints()) != n; time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%q", s.hints())
			}
		}
	}
	hints(1)
	if h := s.hints()[0]; !strings.Contains(h, "Require approval for all external contributors") || !strings.Contains(h, "without asking") {
		t.Error(h)
	}
	policy.Store(githubapi.ApproveAll)
	hints(0)
	if asked.Load() != 2 || others.Load() != 0 {
		t.Errorf("asked %d times about the approval, and %d other questions", asked.Load(), others.Load())
	}
}

// The whole way: a repo that was allowed is seen to be private, so the word for it goes.
// And a list that cannot be read stops nothing else, but status says so.
func TestTheServiceTakesTheWordBack(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/o/r" {
			fmt.Fprint(w, `{"id":7,"private":true}`)
			return
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	base := githubapi.DefaultBase
	githubapi.DefaultBase = srv.URL
	defer func() { githubapi.DefaultBase = base }()
	p := paths(t)
	set := config.Defaults()
	set.AddRepo("o/r")
	set.AllowPublic("o/r", 7)
	if err := errors.Join(config.Save(p, set), credential.Save(p, credential.Credential{Token: secret.New("sample")})); err != nil {
		t.Fatal(err)
	}
	stop := launch(t, p, fake.New())
	defer stop() // before the stand-in for GitHub goes
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if now, err := config.Load(p); err == nil && len(now.Public) == 0 && now.HasRepo("o/r") {
			break
		}
		if time.Now().After(end) {
			t.Fatal("still allowed")
		}
	}
	if err := config.WriteFile(p.PublicFile(), []byte("{")); err != nil {
		t.Fatal(err)
	}
	set.MaxJobs = 5
	set.AllowPublic("o/r", 0)
	if err := config.WriteJSON(p.SettingsFile(), set); err != nil {
		t.Fatal(err)
	}
	s := until(t, p, "the hint", func(s Status) bool {
		return s.Limit == 5 && strings.Contains(strings.Join(s.Hints, " "), "public.json")
	})
	if s.Problem != "" {
		t.Errorf("%q", s.Problem)
	}
}
