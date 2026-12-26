package service

import (
	"context"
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

type losable struct {
	prover
	lost atomic.Bool
}

func (b *losable) Blocked(context.Context) error {
	if b.lost.Load() {
		return errors.New("the network block is not in place")
	}
	return nil
}

func TestTheStatusSaysThatTheBlockIsGone(t *testing.T) {
	p := paths(t)
	_ = config.Save(p, config.Defaults())
	_ = credential.Save(p, credential.Credential{Token: secret.New("sample")})
	b := &losable{prover: prover{Backend: fake.New()}}
	go func() {
		_ = Run(t.Context(), p, use(b), slog.New(slog.DiscardHandler), Options{
			Every: 2 * time.Millisecond, GateWait: time.Hour, Settle: time.Hour, Network: func() string { return "home" },
		})
	}()
	says := func(what string, ok func(Status) bool) {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			st, _, err := ReadStatus(p)
			if err == nil && st.Isolation != "" && ok(st) {
				return
			}
			if time.Now().After(end) {
				t.Fatalf("%s: %+v %v", what, st, err)
			}
		}
	}
	says("in place", func(st Status) bool { return st.JobsOff == "" })
	b.lost.Store(true)
	says("lost", func(st Status) bool { return strings.Contains(st.JobsOff, "not in place") && !st.CanTakeJobs() })
	b.lost.Store(false)
	says("back", func(st Status) bool { return st.JobsOff == "" })
}
