package runner_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/RamonEspinosa/homerun/internal/runner"
	"github.com/RamonEspinosa/homerun/internal/runner/fake"
)

func TestGateFailsClosed(t *testing.T) {
	ctx := context.Background()
	if err := runner.Gate(ctx, &fake.Backend{ReadyErr: errors.New("no isolation")}); !errors.Is(err, runner.ErrGateClosed) {
		t.Fatalf("the backend has no isolation, but the gate says %v", err)
	}
	if err := runner.Gate(ctx, nil); !errors.Is(err, runner.ErrGateClosed) {
		t.Fatal(err)
	}
	if err := runner.Gate(ctx, fake.New()); err != nil {
		t.Fatalf("a complete proof was refused: %v", err)
	}
	hit := []runner.Probe{{Address: "a"}, {Address: "b", Reached: true}}
	for want, breakIt := range map[string]func(*fake.Backend){
		"no vm":                      func(b *fake.Backend) { b.ReadyErr = errors.New("no vm") },
		"could not be checked":       func(b *fake.Backend) { b.ProofErr = errors.New("x") },
		"did not try the internet":   func(b *fake.Backend) { b.Proof = runner.Proof{} },
		"proves nothing":             func(b *fake.Backend) { b.Proof.Internet = append(b.Proof.Internet, runner.Probe{}) },
		"can reach this machine (b)": func(b *fake.Backend) { b.Proof.Host = hit },
		"can reach the home network": func(b *fake.Backend) { b.Proof.Home = hit },
		"can reach Tailscale":        func(b *fake.Backend) { b.Proof.Tailscale = hit },
		"can reach IPv6":             func(b *fake.Backend) { b.Proof.IPv6 = hit },
		"did not try this machine":   func(b *fake.Backend) { b.Proof.Host = nil },
		"did not try IPv6":           func(b *fake.Backend) { b.Proof.IPv6 = nil },
	} {
		b := fake.New()
		breakIt(b)
		if err := runner.Gate(ctx, b); !errors.Is(err, runner.ErrGateClosed) || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q, got %v", want, err)
		}
	}
}

type preparer struct {
	*fake.Backend
	err   error
	asked int
}

func (p *preparer) Prepare(context.Context) error { p.asked++; return p.err }
func (p *preparer) Preparing() bool               { return false }

func TestGateStaysClosedUntilTheBackendIsPrepared(t *testing.T) {
	b := &preparer{Backend: fake.New(), err: errors.New("offline")}
	if err := runner.Gate(t.Context(), b); !errors.Is(err, runner.ErrGateClosed) || !errors.Is(err, runner.ErrUnprepared) || !strings.Contains(err.Error(), "offline") {
		t.Error(err)
	}
	b.err = nil
	if err := runner.Gate(t.Context(), b); err != nil {
		t.Error(err)
	}
	b.asked, b.Proof = 0, runner.Proof{}
	if err := runner.Gate(t.Context(), b); err == nil || b.asked != 0 {
		t.Error("it was prepared behind a block that is not proven")
	}
}

func TestReachedCountsEvenInAnIncompleteProof(t *testing.T) {
	p := runner.Proof{Home: []runner.Probe{{Address: "router", Reached: true}}}
	if err := p.Check(); !errors.Is(err, runner.ErrExposed) {
		t.Error(err)
	}
	if err := (runner.Proof{}).Check(); err == nil || errors.Is(err, runner.ErrExposed) {
		t.Error(err)
	}
}
