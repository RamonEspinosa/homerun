package service

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/secret"
)

// PingTiming holds the waits for pings; DefaultPingTiming is right outside tests.
type PingTiming struct {
	Every   time.Duration
	Retry   time.Duration // after one that failed
	Timeout time.Duration
}

var DefaultPingTiming = PingTiming{Every: 5 * time.Minute, Retry: time.Minute, Timeout: 10 * time.Second}

// Ping is what became of the last ping.
type Ping struct {
	At      time.Time `json:"at,omitzero"` // zero if there was none yet
	Problem string    `json:"problem,omitempty"`
}

// CanTakeJobs reports that nothing is known to keep jobs away. A machine that is busy
// or waits to update still can.
func (s Status) CanTakeJobs() bool {
	for _, t := range s.Targets {
		if t.Problem != "" {
			return false
		}
	}
	return s.JobsOff == "" && s.Problem == "" && !s.TokenRefused
}

// HoldsPings reports that no ping may be sent now. It is stricter than CanTakeJobs: a
// repo that is still connecting has no problem yet, and neither has one that listens
// on for a while with an expired token.
func (s Status) HoldsPings() bool {
	for _, t := range s.Targets {
		if t.State == "connecting" {
			return true
		}
	}
	return !s.CanTakeJobs() || !s.TokenExpires.IsZero() && time.Now().After(s.TokenExpires)
}

// pinger calls the URL that the owner chose, so that a monitoring service notices when
// the calls stop. The main loop decides about each one: if it hangs, they stop, too.
// The URL is a secret, so no log, status or error may contain any part of it.
type pinger struct {
	t   PingTiming
	log *slog.Logger
	wg  sync.WaitGroup

	mu      sync.Mutex
	url     secret.Value
	sending bool
	next    time.Time
	last    Ping
}

// step sends a ping in the background if one is due and jobs can run. It returns nil
// if pings are off.
func (x *pinger) step(ctx context.Context, p config.Paths, hold bool) *Ping {
	u, err := config.PingURL(p)
	x.mu.Lock()
	defer x.mu.Unlock()
	if u != x.url {
		x.url, x.next, x.last = u, time.Time{}, Ping{}
	}
	if err != nil {
		return &Ping{Problem: fmt.Sprintf("its URL cannot be read. Run `%s ping set` again", app.Name)}
	}
	if u.Empty() {
		return nil
	}
	if !hold && !x.sending && !time.Now().Before(x.next) {
		x.sending = true
		x.wg.Go(func() { x.send(ctx, u) })
	}
	last := x.last
	return &last
}

func (x *pinger) send(ctx context.Context, u secret.Value) {
	problem := ping(ctx, u, x.t.Timeout)
	x.mu.Lock()
	defer x.mu.Unlock()
	x.sending = false
	if x.url != u || ctx.Err() != nil {
		return
	}
	switch {
	case problem != "" && problem != x.last.Problem:
		x.log.Warn("the ping failed; jobs are not affected", "reason", problem)
	case problem == "" && x.last.Problem != "":
		x.log.Info("the ping works again")
	}
	x.last = Ping{At: time.Now(), Problem: problem}
	x.next = time.Now().Add(x.t.Every)
	if problem != "" {
		x.next = time.Now().Add(x.t.Retry)
	}
}

// ping returns why it failed, or "". Go's own errors name the URL or its host, so they
// are only sorted into kinds.
func ping(ctx context.Context, u secret.Value, timeout time.Duration) (problem string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.Reveal(), nil)
	if err != nil {
		return "its URL is not valid"
	}
	req.Header.Set("User-Agent", app.Name)
	client := http.Client{Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse // following one would tell the next server the URL, as the referrer
	}}
	resp, err := client.Do(req)
	var (
		slow net.Error
		name *net.DNSError
		cert *tls.CertificateVerificationError
	)
	switch {
	case err == nil:
	case errors.As(err, &slow) && slow.Timeout():
		return "no answer in time"
	case errors.As(err, &name):
		return "the server's name was not found"
	case errors.As(err, &cert):
		return "the server's certificate is not valid"
	default:
		return "the server cannot be reached"
	}
	defer resp.Body.Close()
	_, _ = io.CopyN(io.Discard, resp.Body, 4<<10)
	switch resp.StatusCode / 100 {
	case 2:
		return ""
	case 3:
		return fmt.Sprintf("the server answered %d, which points to another URL. Use that one", resp.StatusCode)
	}
	return fmt.Sprintf("the server answered %d", resp.StatusCode)
}
