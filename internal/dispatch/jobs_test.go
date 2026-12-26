package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/actions/scaleset"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/credential"
	"github.com/RamonEspinosa/homerun/internal/githubapi"
	"github.com/RamonEspinosa/homerun/internal/runner"
	"github.com/RamonEspinosa/homerun/internal/runner/fake"
	"github.com/RamonEspinosa/homerun/internal/secret"
)

// last returns what is remembered of the only job.
func (r *rig) last() JobRecord {
	r.Helper()
	r.d.mu.Lock()
	defer r.d.mu.Unlock()
	if len(r.d.jobs) != 1 {
		r.Fatalf("%d jobs: %+v", len(r.d.jobs), r.d.jobs)
	}
	return r.d.jobs[0]
}

// GitHub's result and the end of the runner come in any order.
func TestJobsAreRemembered(t *testing.T) {
	queued := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)
	for _, resultFirst := range []bool{true, false} {
		h := newHub()
		h.jobs["o/a"] = 1
		store := onDisk(t)
		r := start(t, h, fake.New(), store, fast)
		r.apply(1, "l", "o/a")
		i := r.another()
		i.Cache = runner.CacheUsed
		begun := runner.Job{Repo: "o/a", Name: "te\x1bst", Run: 7, Queued: queued, Began: queued.Add(4 * time.Second)}
		h.set("o/a", 1, Report{Started: []string{i.Name()}, Jobs: map[string]runner.Job{i.Name(): begun}})
		over := begun
		over.Result, over.Ended = "succeeded", queued.Add(64*time.Second)
		said := Report{Completed: []string{i.Name()}, Results: map[string]runner.Job{i.Name(): over}}
		if resultFirst {
			h.set("o/a", 0, said)
			i.Finish()
			r.released(i)
		} else {
			i.Finish()
			r.released(i)
			h.set("o/a", 0, said)
		}
		h.set("o/a", 0, said) // GitHub may repeat itself
		r.stop()              // saves what is not saved yet
		all, err := ReadJobs(store.path)
		if err != nil || len(all) != 1 {
			t.Fatalf("%+v %v", all, err)
		}
		j := all[0]
		waited, _ := j.Waited()
		ran, _ := j.Ran()
		if j.Repo != "o/a" || j.Job != "te st" || j.Run != 7 || j.Result != "succeeded" || j.Cache != "used" || j.Why != "" ||
			waited != 4*time.Second || ran != time.Minute {
			t.Errorf("result first %v: %+v", resultFirst, j)
		}
	}
}

// What nobody said stays unknown, and a job that the machine ended says why.
func TestAnEndedJobIsRememberedWithoutAResult(t *testing.T) {
	h := newHub()
	h.jobs["o/a"] = 1
	r := start(t, h, fake.New(), nil, fast)
	r.apply(1, "l", "o/a")
	i := r.another()
	h.set("o/a", 1, named(i, "test", 7))
	i.Fail(noMemory)
	r.released(i)
	j := r.last()
	_, waited := j.Waited()
	_, ran := j.Ran()
	if j.Job != "test" || j.Why != noMemory.Why || j.Result != "" || j.Cache != "" || waited || ran {
		t.Errorf("%+v", j)
	}
}

func TestRunnersWithoutAJobAreNotRemembered(t *testing.T) {
	h := newHub()
	h.jobs["o/a"] = 1
	r := start(t, h, fake.New(), nil, fast)
	r.apply(1, "l", "o/a")
	i := r.another()
	h.set("o/a", 0, Report{})
	r.released(i)
	r.d.mu.Lock()
	defer r.d.mu.Unlock()
	if len(r.d.jobs) != 0 {
		t.Errorf("%+v", r.d.jobs)
	}
}

// The service can crash or restart in the middle of a job, and the machine, too:
// then the job's VM is found dead.
func TestJobsAreRememberedAcrossARestart(t *testing.T) {
	h, b, store := newHub(), fake.New(), onDisk(t)
	h.jobs["o/a"] = 1
	r := start(t, h, b, store, fast)
	r.apply(1, "l", "o/a")
	i := r.another()
	h.set("o/a", 1, named(i, "test", 7))
	r.until("it is recorded", func() bool { return len(r.store.Runners()) == 1 })
	r.stop()
	if all, err := ReadJobs(store.path); err != nil || len(all) != 0 {
		t.Fatalf("a running job is listed as ended: %+v %v", all, err)
	}
	h.jobs["o/a"] = 0
	i.Fail(&runner.Ended{Why: "the VM ended before its job did"})
	r = start(t, h, b, store, fast)
	r.released(i)
	if j := r.last(); j.Job != "test" || j.Run != 7 || j.Result != "" || j.Why == "" {
		t.Errorf("%+v", j)
	}
}

func TestTheListOfJobsIsShortAndWrittenSeldom(t *testing.T) {
	store := onDisk(t)
	if err := os.WriteFile(JobsFile(store.path), []byte("{damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	write, saves := store.write, 0
	store.write = func(path string, v any) error {
		if path == JobsFile(store.path) {
			saves++
		}
		return write(path, v)
	}
	slow := fast
	slow.Gather = time.Hour
	r := start(t, newHub(), fake.New(), store, slow)
	r.d.mu.Lock()
	for n := range keptJobs + 5 {
		r.d.record("m-"+time.Duration(n).String(), "o/a", runner.Job{Run: int64(n + 1), Result: "failed"}, "", Reason{})
	}
	r.d.mu.Unlock()
	r.stop()
	all, err := ReadJobs(store.path)
	if err != nil || len(all) != keptJobs || all[0].Run != 6 || saves != 1 {
		t.Errorf("%d jobs, %d saves, %v", len(all), saves, err)
	}
}

func TestTimesComeFromGitHub(t *testing.T) {
	at := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)
	j := describe(scaleset.JobMessageBase{QueueTime: at, RunnerAssignTime: at.Add(1), FinishTime: at.Add(2)}, "")
	if j.Queued != at || j.Began != at.Add(1) || j.Ended != at.Add(2) {
		t.Errorf("%+v", j)
	}
	if _, known := (JobRecord{Began: at.Add(1), Ended: at}).Ran(); known {
		t.Error("a job cannot end before it began")
	}
}

// More jobs can end at once than notes are kept for `status`.
func TestEachEndedJobKeepsItsReason(t *testing.T) {
	const many = 2*keptEndings + 4
	h := newHub()
	h.jobs["o/a"] = many
	// GitHub has not said that some of these runners have a job, and wants none any more.
	// Within a tick they would go as idle ones, before their VMs end below.
	timing := fast
	timing.Surplus = time.Hour
	r := start(t, h, fake.New(), nil, timing)
	r.apply(many, "l", "o/a")
	r.live(many)
	all := r.backend.Live()
	for n, i := range all {
		switch n % 4 {
		case 0: // named in time
			h.set("o/a", many, named(i, fmt.Sprint("job ", n), int64(n+1)))
		case 1: // only its start is known, as with polling
			h.set("o/a", many, Report{Started: []string{i.Name()}})
		} // the others: only after their end
	}
	h.set("o/a", 0, Report{})
	for _, i := range all {
		i.Fail(noMemory)
	}
	said := Report{Results: map[string]runner.Job{}} // one message about all of them
	for n, i := range all {
		r.released(i)
		said.Results[i.Name()] = outcome(i, fmt.Sprint("job ", n), int64(n+1), "failed").Results[i.Name()]
	}
	h.set("o/a", 0, said)
	r.d.mu.Lock()
	defer r.d.mu.Unlock()
	if len(r.d.jobs) != many {
		t.Errorf("%d jobs", len(r.d.jobs))
	}
	for _, j := range r.d.jobs {
		if j.Why != noMemory.Why || j.Job == "" || j.Run == 0 || j.Result != "failed" {
			t.Errorf("%+v", j)
		}
	}
}

func TestJobsEndedWithoutADispatcherAreListed(t *testing.T) {
	store := onDisk(t)
	if err := store.AddRunner("m-1", RunnerRecord{Target: "o/a", ID: 1}); err != nil {
		t.Fatal(err)
	}
	if err := store.NoteEnded(map[string]runner.Job{"m-1": {Repo: "o/a", Name: "test", Run: 7}}, "a reason"); err != nil {
		t.Fatal(err)
	}
	r := start(t, newHub(), fake.New(), store, fast)
	if j := r.last(); j.Job != "test" || j.Run != 7 || j.Why != "a reason" {
		t.Errorf("%+v", j)
	}
}

func TestLongRepoNamesStayWhole(t *testing.T) {
	repo := strings.Repeat("o", 39) + "/" + strings.Repeat("r", 100)
	r := start(t, newHub(), fake.New(), nil, fast)
	r.d.mu.Lock()
	r.d.record("m-1", repo, runner.Job{Repo: repo, Run: 1}, "", Reason{})
	r.d.mu.Unlock()
	if j := r.last(); j.Repo != repo {
		t.Error(j.Repo)
	}
}

// Many jobs that end while the disk is full cost one write once it is back.
func TestAFullDiskCausesOneWriteOfTheList(t *testing.T) {
	store := inMemory()
	var full, begun atomic.Bool
	var writes, kept atomic.Int32
	full.Store(true)
	store.write = func(_ string, v any) error {
		all, ok := v.([]JobRecord)
		if !ok {
			return nil
		}
		if full.Load() {
			begun.Store(true)
			return errors.New("disk full")
		}
		writes.Add(1)
		kept.Store(int32(len(all)))
		return nil
	}
	slow := fast
	slow.RetryMin, slow.RetryMax = 100*time.Millisecond, 100*time.Millisecond
	r := start(t, newHub(), fake.New(), store, slow)
	for n := range 50 {
		r.d.mu.Lock()
		r.d.record(fmt.Sprint("m-", n), "o/a", runner.Job{Run: int64(n + 1)}, "", Reason{})
		r.d.mu.Unlock()
		if n == 0 {
			r.until("the first try", begun.Load)
		}
		time.Sleep(time.Millisecond) // for a try of its own, if it had one
	}
	full.Store(false)
	r.until("the list is saved", func() bool { return kept.Load() == 50 })
	time.Sleep(3 * slow.RetryMax)
	if n := writes.Load(); n != 1 {
		t.Errorf("%d writes", n)
	}
}

// The list must not keep a reason that turned out to be wrong, however many jobs were
// killed at once. `status` has notes about the last few only.
func TestWrongReasonsAreTakenBack(t *testing.T) {
	const many = keptEndings + 3
	for _, late := range []bool{true, false} {
		h := newHub()
		h.jobs["o/a"] = many
		r := start(t, h, fake.New(), nil, fast)
		r.apply(many, "l", "o/a")
		r.live(many)
		all := r.backend.Live()
		for n, i := range all {
			h.set("o/a", many, named(i, "test", int64(n+1)))
		}
		h.set("o/a", 0, Report{})
		kill := time.Now().Add(-time.Hour)
		for _, i := range all {
			i.Fail(&runner.Ended{Why: "no memory", At: kill})
			r.released(i)
		}
		reasons := func() (n int) {
			r.d.mu.Lock()
			defer r.d.mu.Unlock()
			for _, j := range r.d.jobs {
				if j.Why != "" {
					n++
				}
			}
			return n
		}
		if n := reasons(); n != many {
			t.Errorf("%d reasons before GitHub's word", n)
		}
		for n, i := range all {
			over := outcome(i, "test", int64(n+1), "failed")
			j := over.Results[i.Name()]
			j.Ended = kill.Add(-5 * time.Second) // by itself
			if late {
				j.Ended = kill.Add(10 * time.Minute) // GitHub noticed the loss
			}
			over.Results[i.Name()] = j
			h.set("o/a", 0, over)
		}
		if n := reasons(); late && n != many || !late && n != 0 {
			t.Errorf("late %v: %d reasons", late, n)
		}
	}
}

// Messages made up after the record of a real job, run 51821910368: it had the times
// of the start and the end, and none of the queue.
const (
	startedMessage = `{"messageType":"JobStarted","runnerId":7,"runnerName":"RUNNER","runnerRequestId":5,"repositoryName":"a","ownerName":"o",
		"jobWorkflowRef":"o/a/.github/workflows/web.yml@refs/heads/main","jobDisplayName":"web","workflowRunId":51,"eventName":"workflow_dispatch",
		"requestLabels":["ci-linux-x64"],"queueTime":"0001-01-01T00:00:00Z","runnerAssignTime":"2026-12-25T17:28:09.518722735Z"}`
	completedMessage = `{"messageType":"JobCompleted","result":"succeeded","runnerId":7,"runnerName":"RUNNER","runnerRequestId":5,"repositoryName":"a","ownerName":"o",
		"jobWorkflowRef":"o/a/.github/workflows/web.yml@refs/heads/main","jobDisplayName":"web","workflowRunId":51,"eventName":"workflow_dispatch",
		"runnerAssignTime":"2026-12-25T17:28:09.518722735Z","finishTime":"2026-12-25T17:28:36.790267521Z"}`
)

// datedHub answers questions about jobs as GitHub's REST API does.
type datedHub struct {
	*hub
	api *githubapi.Client
}

func (h datedHub) Open(ctx context.Context, t config.Target, o Options, replace bool) (Source, error) {
	src, err := h.hub.Open(ctx, t, o, replace)
	return datedSource{src.(*hubSource), &scaleSetSource{api: h.api, target: t}}, err
}

type datedSource struct {
	*hubSource
	real *scaleSetSource
}

func (s datedSource) Queued(ctx context.Context, runner string, j runner.Job) (time.Time, error) {
	return s.real.Queued(ctx, runner, j)
}

// The messages do not say when a job was queued, but GitHub knows.
func TestTheWaitOfAJobIsKnown(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		runner string // of the job that GitHub lists; empty for the right one
		waited time.Duration
	}{
		"known":              {status: http.StatusOK, waited: 6518722735},
		"another runner's":   {status: http.StatusOK, runner: "m-other"},
		"no permission":      {status: http.StatusForbidden},
		"the run is deleted": {status: http.StatusNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			var asked, writes atomic.Int32
			var listed atomic.Value
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked.Add(1)
				if r.URL.Path != "/repos/o/a/actions/runs/51/jobs" {
					t.Errorf("asked for %s", r.URL)
				}
				w.WriteHeader(c.status)
				fmt.Fprintf(w, `{"jobs":[{"id":1,"run_id":51,"name":"web","runner_name":"m-earlier","created_at":"2026-12-25T16:00:00Z"},
					{"id":2,"run_id":51,"name":"web","status":"completed","conclusion":"success","runner_name":%q,"created_at":"2026-12-25T17:28:03Z","started_at":"2026-12-25T17:28:11Z"}]}`, listed.Load())
			}))
			defer srv.Close()
			api := githubapi.New(credential.Credential{Token: secret.New("sample")})
			api.Base = srv.URL
			store := onDisk(t)
			write := store.write
			store.write = func(path string, v any) error {
				err := write(path, v)
				if path == JobsFile(store.path) {
					writes.Add(1)
				}
				return err
			}
			timing := fast
			timing.Gather = 300 * time.Millisecond
			h := newHub()
			h.jobs["o/a"] = 1
			r := start(t, h, fake.New(), store, timing)
			target, _ := config.ParseTarget("o/a")
			r.d.Apply(Plan{Provider: datedHub{h, api}, Options: Options{Name: "m", Label: "l"}, Limit: 1, Targets: []config.Target{target}})
			i := r.another()
			listed.Store(i.Name())
			if c.runner != "" {
				listed.Store(c.runner)
			}
			say := func(wanted int, raw string) {
				var m scaleset.RunnerScaleSetMessage
				raw = strings.ReplaceAll(raw, "RUNNER", i.Name())
				if strings.Contains(raw, "JobStarted") {
					m.JobStartedMessages = []*scaleset.JobStarted{{}}
					must(t, json.Unmarshal([]byte(raw), m.JobStartedMessages[0]))
				} else {
					m.JobCompletedMessages = []*scaleset.JobCompleted{{}}
					must(t, json.Unmarshal([]byte(raw), m.JobCompletedMessages[0]))
				}
				must(t, handle(t.Context(), nil, &m, func(rep Report) { h.set("o/a", wanted, rep) }, slog.New(slog.DiscardHandler)))
			}
			say(1, startedMessage)
			say(0, completedMessage)
			say(0, completedMessage) // GitHub may repeat itself
			i.Finish()
			r.released(i)
			r.until("the list is saved", func() bool { return writes.Load() > 0 })
			all, err := ReadJobs(store.path)
			if err != nil || len(all) != 1 {
				t.Fatalf("%+v %v", all, err)
			}
			waited, known := all[0].Waited()
			if ran, _ := all[0].Ran(); known != (c.waited != 0) || known && waited != c.waited || ran.Round(time.Second) != 27*time.Second {
				t.Errorf("waited %v %v, ran %v", waited, known, ran)
			}
			time.Sleep(timing.Gather + 100*time.Millisecond)
			if asked.Load() != 1 || writes.Load() != 1 {
				t.Errorf("asked %d times, %d writes", asked.Load(), writes.Load())
			}
		})
	}
}

// A time in a message is as good, and saves the question.
func TestAKnownQueueTimeIsNotAskedFor(t *testing.T) {
	h := newHub()
	h.jobs["o/a"] = 1
	r := start(t, h, fake.New(), nil, fast)
	target, _ := config.ParseTarget("o/a")
	// Its API would panic if it was asked.
	r.d.Apply(Plan{Provider: datedHub{h, nil}, Options: Options{Name: "m", Label: "l"}, Limit: 1, Targets: []config.Target{target}})
	i := r.another()
	over := outcome(i, "test", 7, "succeeded")
	j := over.Results[i.Name()]
	j.Queued = time.Now()
	over.Results[i.Name()] = j
	h.set("o/a", 0, over)
	i.Finish()
	r.released(i)
	if r.last().Queued.IsZero() {
		t.Error("the time was lost")
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// What a job would cost on GitHub depends on it.
func TestJobsOfPrivateReposAreMarked(t *testing.T) {
	for _, public := range []bool{true, false} {
		h, store := newHub(), onDisk(t)
		h.jobs["o/a"] = 1
		h.repoID, h.public["o/a"] = map[string]int64{"o/a": 7}, public
		r := start(t, h, fake.New(), store, fast)
		p := r.plan(1, "l", "o/a")
		if public {
			p.Public = map[string]int64{"o/a": 7}
		}
		r.d.Apply(p)
		i := r.another()
		h.set("o/a", 1, named(i, "test", 7))
		i.Finish()
		r.released(i)
		h.set("o/a", 0, outcome(i, "test", 7, "succeeded")) // the runner is gone by now
		r.stop()
		all, err := ReadJobs(store.path)
		if err != nil || len(all) != 1 || all[0].Result != "succeeded" || all[0].Private == public {
			t.Errorf("public %v: %+v %v", public, all, err)
		}
	}
}

// The runner began while the repo was private, and its job ends after that.
func TestJobsOfReposThatBecamePublicAreNotMarkedPrivate(t *testing.T) {
	for _, allowed := range []bool{false, true} {
		h := newHub()
		h.jobs["o/a"] = 1
		h.repoID = map[string]int64{"o/a": 7}
		r := start(t, h, fake.New(), nil, fast)
		r.apply(1, "l", "o/a")
		i := r.another()
		h.set("o/a", 1, named(i, "test", 7))
		h.with(func() { h.public["o/a"] = true })
		p := r.plan(1, "l", "o/a")
		if allowed {
			p.Public = map[string]int64{"o/a": 7}
		} else {
			p.Revision = "asks GitHub again"
		}
		r.d.Apply(p)
		r.until("it is noticed", func() bool {
			r.d.mu.Lock()
			defer r.d.mu.Unlock()
			return allowed || r.d.targets["o/a"].public
		})
		i.Finish()
		r.released(i)
		if r.last().Private {
			t.Errorf("allowed %v: marked as private", allowed)
		}
	}
}

func TestARestartKeepsWhetherAJobIsPrivate(t *testing.T) {
	for _, public := range []bool{true, false} {
		h, b, store := newHub(), fake.New(), onDisk(t)
		h.jobs["o/a"] = 1
		h.repoID, h.public["o/a"] = map[string]int64{"o/a": 7}, public
		r := start(t, h, b, store, fast)
		p := r.plan(1, "l", "o/a")
		if public {
			p.Public = map[string]int64{"o/a": 7}
		}
		r.d.Apply(p)
		i := r.another()
		h.set("o/a", 1, named(i, "test", 7))
		r.until("it is recorded", func() bool { return len(r.store.Runners()) == 1 })
		r.stop()
		h.jobs["o/a"] = 0
		i.Fail(&runner.Ended{Why: "the VM ended before its job did"})
		r = start(t, h, b, store, fast)
		r.released(i)
		if r.last().Private == public {
			t.Errorf("public %v: %+v", public, r.last())
		}
	}
}

func TestAJobOfAnUnknownRunnerIsNotCalledPrivate(t *testing.T) {
	r := start(t, newHub(), fake.New(), nil, fast)
	r.d.mu.Lock()
	r.d.runs["m-1"] = &run{name: "m-1"}
	r.d.record("m-1", "", runner.Job{Repo: "o/a", Run: 1}, "", Reason{})
	delete(r.d.runs, "m-1")
	r.d.mu.Unlock()
	if r.last().Private {
		t.Error("nobody said so")
	}
}
