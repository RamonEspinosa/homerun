package dispatch

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/credential"
	"github.com/RamonEspinosa/homerun/internal/githubapi"
	"github.com/RamonEspinosa/homerun/internal/runner/fake"
	"github.com/RamonEspinosa/homerun/internal/secret"
)

// rest is a stand-in for GitHub's REST API with one repo and one job.
type rest struct {
	*httptest.Server
	mu      sync.Mutex
	job     githubapi.Job
	broken  bool
	runner  string // the registered one
	lookups int    // how often the job itself was asked for
	polls   int
}

func newRest(t *testing.T) *rest {
	g := &rest{job: githubapi.Job{ID: 7, Run: 3, Name: "build", Status: "queued", Labels: []string{"l"}}}
	g.Server = httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(g.Close)
	return g
}

func (g *rest) serve(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	active := g.job.Status != "completed"
	switch path := r.URL.Path; {
	case path == "/repos/o/r":
		fmt.Fprint(w, `{"private":true}`)
	case g.broken:
		w.WriteHeader(http.StatusBadGateway)
	case strings.HasSuffix(path, "/generate-jitconfig"):
		var in struct{ Name string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		g.runner = in.Name
		fmt.Fprint(w, `{"runner":{"id":1},"encoded_jit_config":"x"}`)
	case r.Method == http.MethodDelete: // a single-use runner goes with its job
		switch {
		case g.job.Status == "in_progress":
			w.WriteHeader(http.StatusUnprocessableEntity)
		case g.runner == "":
			w.WriteHeader(http.StatusNotFound)
		}
	case strings.HasSuffix(path, "/jobs/7"):
		g.lookups++
		_ = json.NewEncoder(w).Encode(g.job)
	case strings.HasSuffix(path, "/runs/3/jobs") && active:
		_ = json.NewEncoder(w).Encode(map[string]any{"jobs": []githubapi.Job{g.job}})
	case strings.HasSuffix(path, "/actions/runs"):
		g.polls++
		if active && r.URL.Query().Get("status") == g.job.Status {
			fmt.Fprint(w, `{"workflow_runs":[{"id":3}]}`)
			return
		}
		fmt.Fprint(w, `{}`)
	default:
		fmt.Fprint(w, `{}`)
	}
}

func (g *rest) with(f func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	f()
}

// poll applies settings, which brings a new provider each time.
func (r *rig) poll(g *rest, limit int) {
	api := githubapi.New(credential.Credential{Token: secret.New("sample")})
	api.Base = g.URL
	r.d.Apply(Plan{Provider: &Polling{API: api, Every: 2 * time.Millisecond}, Options: Options{Name: "m", Label: "l"},
		Limit: limit, Targets: []config.Target{{Owner: "o", Repo: "r"}}})
}

func (r *rig) busy() bool {
	_, runners := r.d.Status()
	return len(runners) == 1 && runners[0].State == "running a job"
}

// The backend ends a hung VM soon after it hears of its job's end. With polling,
// it must hear of it, too, even if settings changed and GitHub was away meanwhile.
func TestPollingTellsTheBackendOfTheEnd(t *testing.T) {
	g := newRest(t)
	r := start(t, newHub(), fake.New(), nil, fast)
	r.poll(g, 1)
	r.live(1)
	name := r.backend.Live()[0].Name()
	g.with(func() { g.job.Status, g.job.Runner = "in_progress", name })
	r.until("the job runs", r.busy)
	r.poll(g, 2)
	g.with(func() { g.broken = true })
	r.until("the connection is lost", func() bool { ts, _ := r.d.Status(); return ts[0].Problem != "" })
	g.with(func() { g.broken, g.job.Status, g.job.Conclusion, g.runner = false, "completed", "success", "" })
	r.until("the backend knows", func() bool { return r.backend.Job(name).Result == "succeeded" })
	if len(r.backend.Live()) != 1 {
		t.Error("the VM did not get its time to end by itself")
	}
	var polls int
	g.with(func() { polls = g.polls })
	r.until("more polls", func() bool { g.mu.Lock(); defer g.mu.Unlock(); return g.polls > polls+6 })
	g.with(func() {
		if g.lookups != 1 {
			t.Errorf("%d requests for one result", g.lookups)
		}
	})
}

// A job that starts and ends between two polls has no result. Its VM, if it
// hangs, must not keep the slot for a day.
func TestPollingFreesTheSlotOfAJobItNeverSaw(t *testing.T) {
	g := newRest(t)
	r := start(t, newHub(), fake.New(), nil, fast)
	r.poll(g, 1)
	r.live(1)
	g.with(func() { g.job.Status, g.runner = "completed", "" })
	r.steady(0)
	g.with(func() {
		if g.lookups != 0 {
			t.Errorf("%d requests about a job that was never seen", g.lookups)
		}
	})
}

// Every poll lists all jobs of a repo, and strangers can send thousands to a public one.
func TestPollingIsNotForPublicRepos(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"id":7,"private":false}`)
	}))
	defer srv.Close()
	api := githubapi.New(credential.Credential{Token: secret.New("sample")})
	api.Base = srv.URL
	d := &Dispatcher{}
	p := Plan{Provider: &Polling{API: api}, Public: map[string]int64{"o/r": 7}}
	err := d.allowed(t.Context(), p, config.Target{Owner: "o", Repo: "r"})
	if err == nil || !strings.Contains(err.Error(), "dispatch=polling") {
		t.Error(err)
	}
	p.Provider = &ScaleSets{API: api}
	if err := d.allowed(t.Context(), p, config.Target{Owner: "o", Repo: "r"}); err != nil {
		t.Error(err)
	}
}
