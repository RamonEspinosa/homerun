package dispatch

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/actions/scaleset"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/credential"
	"github.com/RamonEspinosa/homerun/internal/githubapi"
	"github.com/RamonEspinosa/homerun/internal/secret"
)

// session is a scripted message queue: it redelivers until deletion, and holds
// polls open like GitHub does.
type session struct {
	queue    []*scaleset.RunnerScaleSetMessage
	offers   []int
	acquired []int64
	polled   chan int
}

func (s *session) GetMessage(ctx context.Context, last, capacity int) (*scaleset.RunnerScaleSetMessage, error) {
	s.offers = append(s.offers, capacity)
	if len(s.queue) > 0 {
		return s.queue[0], nil
	}
	s.polled <- capacity
	<-ctx.Done()
	return nil, fmt.Errorf("wrapped: %w", ctx.Err())
}

func (s *session) DeleteMessage(_ context.Context, id int) error {
	if s.queue[0].MessageID != id {
		return errors.New("wrong message")
	}
	s.queue = s.queue[1:]
	return nil
}

func (s *session) AcquireJobs(_ context.Context, ids []int64) ([]int64, error) {
	s.acquired = append(s.acquired, ids...)
	return ids, nil
}

func TestListen(t *testing.T) {
	stats := func(n int) *scaleset.RunnerScaleSetStatistic {
		return &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: n}
	}
	s := &session{polled: make(chan int), queue: []*scaleset.RunnerScaleSetMessage{
		{MessageID: 1, Statistics: stats(2), JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 9}}}},
		{MessageID: 2, JobStartedMessages: []*scaleset.JobStarted{{RunnerName: "x", JobMessageBase: scaleset.JobMessageBase{OwnerName: "o", RepositoryName: "r", JobDisplayName: "j"}}},
			JobCompletedMessages: []*scaleset.JobCompleted{{RunnerName: "x", Result: "succeeded", JobMessageBase: scaleset.JobMessageBase{OwnerName: "o", RepositoryName: "r"}}, {Result: "canceled"}}},
	}}
	var got []Report
	changed := make(chan struct{})
	offers := []Offer{{1, nil, false}, {1, nil, false}, {1, changed, false}, {0, nil, false}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() {
		done <- listen(ctx, s, &scaleset.RunnerScaleSetMessage{Statistics: stats(0)}, func() Offer { o := offers[0]; offers = offers[1:]; return o },
			func(r Report) { got = append(got, r) }, slog.New(slog.DiscardHandler))
	}()
	if n := <-s.polled; n != 1 {
		t.Errorf("polled with %d", n)
	}
	close(changed) // the open poll must be replaced, not waited for
	select {
	case n := <-s.polled:
		if n != 0 {
			t.Errorf("polled with %d after the change", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the changed offer did not interrupt the poll")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
	var short []string
	for _, r := range got {
		short = append(short, fmt.Sprint(r.Wanted, r.Started, r.Completed))
	}
	if want := "[0 [] [] 2 [] [] -1 [x] [x]]"; fmt.Sprint(short) != want {
		t.Errorf("got %v", got)
	}
	if j := got[len(got)-1].Results; len(j) != 1 || j["x"].Result != "succeeded" || j["x"].Repo != "o/r" {
		t.Errorf("results %v", j)
	}
	if j := got[len(got)-1].Jobs; len(j) != 1 || j["x"].Name != "j" || j["x"].Repo != "o/r" {
		t.Errorf("started %v", j)
	}
	if fmt.Sprint(s.acquired) != "[9]" {
		t.Errorf("acquired %v", s.acquired)
	}
}

// GitHub holds back the news that a job started until a poll ends.
func TestPollsAreShortWhileAJobStarts(t *testing.T) {
	s := &session{polled: make(chan int)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() {
		done <- listen(ctx, s, &scaleset.RunnerScaleSetMessage{}, func() Offer { return Offer{Jobs: 1, Expecting: true} },
			func(Report) {}, slog.New(slog.DiscardHandler))
	}()
	for range 2 {
		select {
		case <-s.polled:
		case <-time.After(2 * expectPoll):
			t.Fatal("the poll stayed open")
		}
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
}

// slowSession answers every poll, but only after a while.
type slowSession struct {
	session
	takes time.Duration
}

func (s *slowSession) GetMessage(ctx context.Context, last, capacity int) (*scaleset.RunnerScaleSetMessage, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(s.takes):
		return s.session.GetMessage(ctx, last, capacity)
	}
}

func TestNewsOfAJobComesThroughASlowConnection(t *testing.T) {
	t.Parallel()
	s := &slowSession{takes: expectPoll + time.Second, session: session{polled: make(chan int, 9), queue: []*scaleset.RunnerScaleSetMessage{
		{MessageID: 1, JobStartedMessages: []*scaleset.JobStarted{{RunnerName: "x"}}}}}}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	heard := false
	_ = listen(ctx, s, &scaleset.RunnerScaleSetMessage{}, func() Offer { return Offer{Jobs: 1, Expecting: true} },
		func(r Report) {
			if len(r.Started) == 1 {
				heard = true
				cancel()
			}
		}, slog.New(slog.DiscardHandler))
	if !heard {
		t.Error("the news never came")
	}
}

// queue is GitHub's message queue behind the real client: a request fails with
// the next of the given codes, and after those it gets the news of a started job.
func queue(t *testing.T, codes ...int) (*scaleset.MessageSessionClient, func() int) {
	t.Setenv("GITHUB_ACTIONS_FORCE_GHES", "1") // the test server is not github.com
	claims := base64.RawURLEncoding.EncodeToString(fmt.Appendf(nil, `{"exp":%d}`, time.Now().Add(time.Hour).Unix()))
	token := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + claims + ".c2FtcGxl"
	var mu sync.Mutex
	asked := 0
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/registration-token"):
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"token":"sample"}`)
		case strings.HasSuffix(r.URL.Path, "/runner-registration"):
			fmt.Fprintf(w, `{"url":"%s/tenant/","token":"%s"}`, srv.URL, token)
		case strings.HasSuffix(r.URL.Path, "/sessions"):
			fmt.Fprintf(w, `{"sessionId":"6f1f0c1e-0b1d-4c55-9f0e-3b1f0a2f7c11","messageQueueUrl":"%s/queue","messageQueueAccessToken":"sample"}`, srv.URL)
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			mu.Lock()
			defer mu.Unlock()
			if asked++; asked <= len(codes) {
				w.Header().Set("Retry-After", "60") // counts for 429 only, not for 502
				w.WriteHeader(codes[asked-1])
				return
			}
			fmt.Fprint(w, `{"messageId":1,"messageType":"RunnerScaleSetJobMessages","body":"[{\"messageType\":\"JobStarted\",\"runnerName\":\"x\"}]"}`)
		}
	}))
	t.Cleanup(srv.Close)
	c, err := scaleset.NewClientWithPersonalAccessToken(scaleset.NewClientWithPersonalAccessTokenConfig{
		GitHubConfigURL: srv.URL + "/o/r", PersonalAccessToken: "sample"})
	if err != nil {
		t.Fatal(err)
	}
	s, err := c.MessageSessionClient(t.Context(), 1, "m")
	if err != nil {
		t.Fatal(err)
	}
	return s, func() int { mu.Lock(); defer mu.Unlock(); return asked }
}

// A new session takes longer than a job waits for its cache, so a short outage
// must not end this one, just as it does not while polls are long.
func TestShortPollsSurviveAShortOutage(t *testing.T) {
	s, _ := queue(t, http.StatusBadGateway, http.StatusBadGateway)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	heard := false
	err := listen(ctx, s, &scaleset.RunnerScaleSetMessage{}, func() Offer { return Offer{Jobs: 1, Expecting: true} },
		func(r Report) {
			if len(r.Started) == 1 {
				heard = true
				cancel()
			}
		}, slog.New(slog.DiscardHandler))
	if !heard {
		t.Errorf("the session ended: %v", err)
	}
}

// Cutting a poll that waits as GitHub asked would only ask again too early.
func TestShortPollsObeyARateLimit(t *testing.T) {
	s, asked := queue(t, http.StatusTooManyRequests, http.StatusTooManyRequests, http.StatusTooManyRequests)
	ctx, cancel := context.WithTimeout(t.Context(), 2*expectPoll+time.Second)
	defer cancel()
	err := listen(ctx, s, &scaleset.RunnerScaleSetMessage{}, func() Offer { return Offer{Jobs: 1, Expecting: true} },
		func(Report) {}, slog.New(slog.DiscardHandler))
	if err == nil || ctx.Err() != nil || asked() != 1 {
		t.Errorf("asked %d times: %v", asked(), err)
	}
}

// Polling registers runners one by one, so removing a repo must remove them,
// but only this machine's.
func TestPollingUnregistersItsRunners(t *testing.T) {
	var deleted []string
	busy := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			if busy {
				w.WriteHeader(http.StatusUnprocessableEntity)
				return
			}
			deleted = append(deleted, path.Base(r.URL.Path))
			w.WriteHeader(http.StatusNoContent)
			return
		}
		fmt.Fprint(w, `{"runners":[{"id":1,"name":"m-a"},{"id":2,"name":"mine-b"},{"id":3,"name":"m-c"}]}`)
	}))
	defer srv.Close()
	api := githubapi.New(credential.Credential{Token: secret.New("sample")})
	api.Base = srv.URL
	p, to := &Polling{API: api}, config.Target{Owner: "o", Repo: "r"}
	if err := p.Unregister(context.Background(), to, Options{Name: "m"}); err != nil || fmt.Sprint(deleted) != "[1 3]" {
		t.Errorf("deleted %v, %v", deleted, err)
	}
	busy = true
	if err := p.Unregister(context.Background(), to, Options{Name: "m"}); !errors.Is(err, ErrBusy) {
		t.Errorf("a runner with a job: %v", err)
	}
}

// A repo counts as gone only if GitHub hides it from a credential that works.
func TestOnlyAMissingRepoIsGone(t *testing.T) {
	for _, c := range []struct {
		what                string
		runners, repo, user int
		gone                bool
	}{
		{"deleted, or not included", 404, 404, 200, true},
		{"the credential is refused", 404, 404, 401, false},
		{"GitHub fails", 404, 404, 503, false},
		{"only the runners are hidden", 404, 200, 200, false},
		{"it expired", 401, 401, 401, false},
		{"no permission", 403, 200, 200, false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			code, ok := map[string]int{"/repos/o/r": c.repo, "/user": c.user}[r.URL.Path]
			if !ok {
				code = c.runners // the list of them, or the registration token
			}
			w.WriteHeader(code)
			fmt.Fprint(w, `{"private":true}`)
		}))
		api := githubapi.New(credential.Credential{Token: secret.New("sample")})
		api.Base, api.HTTP = srv.URL, srv.Client()
		err := (&Polling{API: api}).Unregister(t.Context(), config.Target{Owner: "o", Repo: "r"}, Options{Name: "m"})
		if gone := new(GoneError); err == nil || errors.As(err, &gone) != c.gone {
			t.Errorf("%s: %v", c.what, err)
		}
		// The scale set library asks for a registration token first.
		sets, err := scaleset.NewClientWithPersonalAccessToken(scaleset.NewClientWithPersonalAccessTokenConfig{
			GitHubConfigURL: srv.URL + "/o/r", PersonalAccessToken: "sample"})
		if err != nil {
			t.Fatal(err)
		}
		if c.runners == http.StatusNotFound {
			_, err = sets.GetRunnerScaleSet(t.Context(), defaultGroup, "m")
			err = orGone(t.Context(), api, config.Target{Owner: "o", Repo: "r"}, err)
			if gone := new(GoneError); err == nil || errors.As(err, &gone) != c.gone {
				t.Errorf("%s, with scale sets: %v", c.what, err)
			}
		}
		srv.Close()
	}
}

// Polling sees only that a job is gone. How it ended decides when its VM may be
// ended, so it has to ask.
func TestPollingTellsHowJobsEnded(t *testing.T) {
	var mu sync.Mutex
	job := `{"id":7,"run_id":3,"name":"build","status":"in_progress","runner_name":"m-a"}`
	listed := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/jobs/7"):
			fmt.Fprint(w, job)
		case strings.HasSuffix(r.URL.Path, "/runs/3/jobs") && listed:
			fmt.Fprintf(w, `{"jobs":[%s]}`, job)
		case r.URL.Query().Get("status") == "in_progress" && listed:
			fmt.Fprint(w, `{"workflow_runs":[{"id":3}]}`)
		default:
			fmt.Fprint(w, `{}`)
		}
	}))
	defer srv.Close()
	api := githubapi.New(credential.Credential{Token: secret.New("sample")})
	api.Base = srv.URL
	p := &Polling{API: api, Every: 2 * time.Millisecond}
	listen := func(until func(Report) bool) Report {
		// A new connection each time: what was seen before must not be lost.
		src, err := p.Open(context.Background(), config.Target{Owner: "o", Repo: "r"}, Options{Name: "m", Label: "l"}, false)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		var last Report
		_ = src.Listen(ctx, nil, func(r Report) {
			if ctx.Err() == nil {
				if last = r; until(r) {
					cancel()
				}
			}
		})
		return last
	}
	if r := listen(func(r Report) bool { return len(r.Started) > 0 }); r.Wanted != 1 || len(r.Completed) > 0 {
		t.Fatalf("%+v", r)
	}
	// Missing from one answer, but not over.
	mu.Lock()
	listed = false
	mu.Unlock()
	if r := listen(func(Report) bool { return true }); len(r.Completed) > 0 {
		t.Errorf("a job that goes on was reported as ended: %+v", r)
	}
	mu.Lock()
	job = strings.Replace(job, `"in_progress"`, `"completed","conclusion":"success"`, 1)
	mu.Unlock()
	r := listen(func(r Report) bool { return len(r.Completed) > 0 })
	if j := r.Results["m-a"]; fmt.Sprint(r.Completed) != "[m-a]" || j.Result != "succeeded" || j.Repo != "o/r" || j.Run != 3 || j.Workflow != "" {
		t.Errorf("%+v", r)
	}
	if r := listen(func(Report) bool { return true }); len(r.Completed) > 0 {
		t.Error("reported twice")
	}
}

// GitHub does not tell a scale set without an offer that jobs wait for it.
func TestWaitingJobsAreListedByTheirLabel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/jobs") {
			fmt.Fprint(w, `{"jobs":[{"id":1,"status":"queued","labels":["ci"]},{"id":2,"status":"in_progress","labels":["ci-large"]},
				{"id":3,"status":"queued","labels":["self-hosted","ci-large"]},{"id":4,"status":"queued","labels":["CI-large"]}]}`)
			return
		}
		fmt.Fprint(w, `{"workflow_runs":[{"id":1}]}`)
	}))
	defer srv.Close()
	old := githubapi.DefaultBase
	githubapi.DefaultBase = srv.URL
	defer func() { githubapi.DefaultBase = old }()
	s := &scaleSetSource{api: githubapi.New(credential.Credential{Token: secret.New("sample")}), target: config.Target{Owner: "o", Repo: "r", Pool: "large"}}
	if got, err := s.Waiting(t.Context()); err != nil || fmt.Sprint(got) != "map[1:ci 4:CI-large]" {
		t.Errorf("%v %v", got, err)
	}
	s.target.Repo = ""
	if _, err := s.Waiting(t.Context()); err == nil {
		t.Error("an organization has no such list")
	}
}
