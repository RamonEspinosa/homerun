package service

import (
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/credential"
	"github.com/RamonEspinosa/homerun/internal/runner/fake"
	"github.com/RamonEspinosa/homerun/internal/secret"
)

// onDrive is a backend whose drive can be pulled out.
type onDrive struct {
	prover
	gone atomic.Bool
}

func (b *onDrive) Storage() error {
	if b.gone.Load() {
		return errors.New("the drive is not there")
	}
	return nil
}

func TestNoJobsWithoutTheDriveAndANewStartWhenItIsBack(t *testing.T) {
	p := paths(t)
	_ = config.Save(p, config.Defaults())
	_ = credential.Save(p, credential.Credential{Token: secret.New("sample")})
	b := &onDrive{prover: prover{Backend: fake.New()}}
	run := func() chan error {
		done := make(chan error, 1)
		go func() {
			done <- Run(t.Context(), p, use(b), slog.New(slog.DiscardHandler), Options{
				Every: 2 * time.Millisecond, GateWait: time.Millisecond, Settle: time.Millisecond,
				Network: func() string { return "home" },
			})
		}()
		return done
	}
	ends := func(done chan error) {
		t.Helper()
		b.gone.Store(false)
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("no new start although the drive is back")
		}
	}
	missing := func(s Status) bool { return strings.Contains(s.JobsOff, "the drive is not there") }

	b.gone.Store(true) // at boot
	done := run()
	until(t, p, "missing at the start", missing)
	time.Sleep(50 * time.Millisecond)
	if n := b.checks.Load(); n != 0 {
		t.Errorf("%d VMs were started without the drive", n)
	}
	ends(done)

	done = run()
	until(t, p, "jobs run", func(s Status) bool { return s.JobsOff == "" && s.Limit > 0 })
	before := b.checks.Load()
	b.gone.Store(true) // while jobs run
	until(t, p, "missing later", missing)
	time.Sleep(50 * time.Millisecond)
	if n := b.checks.Load(); n != before {
		t.Error("the block was checked without the drive")
	}
	ends(done)
}
