package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/credential"
	"github.com/RamonEspinosa/homerun/internal/dispatch"
	"github.com/RamonEspinosa/homerun/internal/runner"
	"github.com/RamonEspinosa/homerun/internal/runner/fake"
	"github.com/RamonEspinosa/homerun/internal/secret"
)

const pingPath = "/sample-ping-id"

// monitor is a monitoring service on this machine.
type monitor struct {
	*httptest.Server
	pings  atomic.Int32
	answer atomic.Int32
}

func monitoring(t *testing.T) *monitor {
	m := &monitor{}
	m.answer.Store(200)
	m.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodGet || r.URL.String() != pingPath || len(body) > 0 {
			t.Errorf("%s %s with %d bytes", r.Method, r.URL, len(body))
		}
		for name := range r.Header {
			if name != "User-Agent" && name != "Accept-Encoding" {
				t.Errorf("the ping has a header %s", name)
			}
		}
		m.pings.Add(1)
		w.WriteHeader(int(m.answer.Load()))
	}))
	t.Cleanup(m.Close)
	return m
}

func (m *monitor) url() secret.Value { return secret.New(m.URL + pingPath) }

// more waits for another ping, and none checks that they have stopped. One may be under
// way when they are called.
func (m *monitor) more(t *testing.T) {
	t.Helper()
	before := m.pings.Load()
	for end := time.Now().Add(30 * time.Second); m.pings.Load() <= before+1; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("no ping")
		}
	}
}

func (m *monitor) none(t *testing.T) {
	t.Helper()
	time.Sleep(50 * time.Millisecond)
	before := m.pings.Load()
	time.Sleep(100 * time.Millisecond)
	if n := m.pings.Load() - before; n > 1 {
		t.Errorf("%d pings", n)
	}
}

type syncBuffer struct {
	sync.Mutex
	bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.Lock()
	defer b.Unlock()
	return b.Buffer.Write(p)
}

func pinged(t *testing.T, b runner.Backend) (p config.Paths, log *syncBuffer) {
	p, log = paths(t), &syncBuffer{}
	if err := errors.Join(config.Save(p, config.Defaults()), credential.Save(p, credential.Credential{Token: secret.New("sample")})); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, p, use(b), slog.New(slog.NewTextHandler(log, nil)), Options{Every: 2 * time.Millisecond, GateWait: 10 * time.Millisecond,
			PingTiming: PingTiming{Every: 5 * time.Millisecond, Retry: 5 * time.Millisecond, Timeout: 5 * time.Second}})
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return p, log
}

func TestPingsOnlyWithAURL(t *testing.T) {
	m := monitoring(t)
	p, log := pinged(t, fake.New())
	if s := until(t, p, "jobs can run", func(s Status) bool { return s.JobsOff == "" && s.Limit > 0 }); s.Ping != nil {
		t.Errorf("%+v", s.Ping)
	}
	m.none(t)
	if m.pings.Load() != 0 {
		t.Error("a ping without a URL")
	}

	_ = config.SavePingURL(p, m.url())
	until(t, p, "a ping that worked", func(s Status) bool { return s.Ping != nil && !s.Ping.At.IsZero() && s.Ping.Problem == "" })
	m.more(t)
	m.answer.Store(404)
	until(t, p, "a ping that failed", func(s Status) bool {
		return s.Ping != nil && strings.Contains(s.Ping.Problem, "404") && s.CanTakeJobs()
	})
	m.answer.Store(200)
	until(t, p, "it works again", func(s Status) bool { return s.Ping != nil && !s.Ping.At.IsZero() && s.Ping.Problem == "" })

	_ = config.SavePingURL(p, secret.Value{})
	until(t, p, "off", func(s Status) bool { return s.Ping == nil })
	m.none(t)
	raw, _ := os.ReadFile(statusFile(p))
	log.Lock()
	defer log.Unlock()
	if text := log.String() + string(raw); strings.Contains(text, "sample-ping") || strings.Contains(text, m.URL) || !strings.Contains(text, "the ping failed") {
		t.Error(text)
	}
}

func TestNoPingsWhileJobsCannotRun(t *testing.T) {
	m := monitoring(t)
	b := &prover{Backend: fake.New()}
	exposed := errors.Join(runner.ErrExposed, errors.New("the router answers"))
	b.verdict.Store(&exposed)
	p, _ := pinged(t, b)
	_ = config.SavePingURL(p, m.url())
	until(t, p, "the gate is closed", func(s Status) bool { return s.Ping != nil && strings.Contains(s.JobsOff, "the router answers") })
	m.none(t)
	b.verdict.Store(nil)
	m.more(t)
	_ = config.WriteFile(p.SettingsFile(), []byte("{broken"))
	until(t, p, "a problem", func(s Status) bool { return s.Problem != "" })
	m.none(t)
}

func TestWhatHoldsPings(t *testing.T) {
	listening := func(problem string) []dispatch.TargetStatus {
		return []dispatch.TargetStatus{{Name: "o/a", State: "listening"}, {Name: "o/b", State: "listening", Problem: problem}}
	}
	for name, c := range map[string]struct {
		s    Status
		hold bool
	}{
		"idle":             {Status{Targets: listening("")}, false},
		"busy":             {Status{Targets: listening(""), Limit: 1, Runners: make([]dispatch.RunnerStatus, 1), Saving: true}, false},
		"before a change":  {Status{Targets: []dispatch.TargetStatus{{State: "finishing jobs before a change"}}}, false},
		"check failed":     {Status{Targets: listening(""), JobsOff: "jobs are off"}, true},
		"broken settings":  {Status{Targets: listening(""), Problem: "not valid"}, true},
		"one repo refused": {Status{Targets: listening("401")}, true},
		"connecting":       {Status{Targets: []dispatch.TargetStatus{{State: "connecting"}}}, true},
		"token has ended":  {Status{Targets: listening(""), TokenExpires: time.Now().Add(-time.Minute)}, true},
		"token still good": {Status{Targets: listening(""), TokenExpires: time.Now().Add(time.Minute)}, false},
	} {
		if got := c.s.HoldsPings(); got != c.hold {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// A slow monitoring service holds up neither the main loop nor its end.
func TestAPingThatHangsDelaysNothing(t *testing.T) {
	asked, release := make(chan struct{}, 100), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { asked <- struct{}{}; <-release }))
	defer srv.Close()
	defer close(release)
	p := paths(t)
	x := &pinger{t: PingTiming{Every: time.Hour, Retry: time.Hour, Timeout: time.Hour}, log: slog.New(slog.DiscardHandler)}
	_ = config.SavePingURL(p, secret.New(srv.URL+pingPath))
	ctx, cancel := context.WithCancel(t.Context())
	for range 5 {
		if last := x.step(ctx, p, false); last == nil || !last.At.IsZero() {
			t.Errorf("%+v", last)
		}
	}
	<-asked
	cancel()
	x.wg.Wait()
	if len(asked) > 0 {
		t.Error("a second ping began before the first one ended")
	}
}

func TestPingProblemsNameNoURL(t *testing.T) {
	release := make(chan struct{})
	var followed atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/sample-slow", func(http.ResponseWriter, *http.Request) { <-release })
	mux.HandleFunc("/sample-moved", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/sample-new", http.StatusFound) })
	mux.HandleFunc("/sample-new", func(http.ResponseWriter, *http.Request) { followed.Store(true) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	defer close(release)
	untrusted := httptest.NewUnstartedServer(mux)
	untrusted.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, 0)
	untrusted.StartTLS()
	defer untrusted.Close()
	gone := httptest.NewServer(mux)
	gone.Close()
	for url, want := range map[string]string{
		srv.URL + "/sample-slow":       "no answer in time",
		srv.URL + "/sample-moved":      "points to another URL",
		untrusted.URL + "/sample-new":  "certificate",
		gone.URL + "/sample-new":       "cannot be reached",
		"http://sample.invalid/sample": "", // the words depend on this machine's name server
	} {
		timeout := 30 * time.Second
		if strings.HasSuffix(url, "slow") {
			timeout = 100 * time.Millisecond
		}
		got := ping(t.Context(), secret.New(url), timeout)
		if got == "" || !strings.Contains(got, want) || strings.Contains(got, "sample") || strings.Contains(got, "127.0.0.1") {
			t.Errorf("%s: %q", url, got)
		}
	}
	if followed.Load() {
		t.Error("it followed to another URL")
	}
}

func TestPingsAreShownAsOnDuringTheFirstCheck(t *testing.T) {
	p := paths(t)
	_ = config.SavePingURL(p, secret.New("https://ping.example"+pingPath))
	(&service{paths: p, log: slog.New(slog.DiscardHandler)}).starting()
	if s, err := readFile(p); err != nil || s.Ping == nil || !s.HoldsPings() {
		t.Errorf("%+v %v", s.Ping, err)
	}
}

func TestADamagedPingFileIsShown(t *testing.T) {
	p := paths(t)
	_ = config.WriteFile(p.PingFile(), []byte(`{"url":"sample-ping`))
	x := &pinger{log: slog.New(slog.DiscardHandler)}
	raw, _ := json.Marshal(x.step(t.Context(), p, false))
	if !strings.Contains(string(raw), "ping set") || strings.Contains(string(raw), "sample-ping") {
		t.Errorf("%s", raw)
	}
	x.wg.Wait()
}
