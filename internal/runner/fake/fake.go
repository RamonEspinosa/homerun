// Package fake is a runner backend for tests. It starts nothing: a "runner" is
// an entry in memory that ends when the test says so. No job code ever runs.
package fake

import (
	"context"
	"errors"
	"sync"

	"github.com/RamonEspinosa/homerun/internal/runner"
)

type Backend struct {
	ReadyErr error
	Proof    runner.Proof
	ProofErr error

	mu       sync.Mutex
	startErr error
	live     map[string]*Instance
	Started  []runner.Spec
	Peak     int
	// Setups and Jobs record the calls of Configure and JobEnded.
	Setups []runner.Setup
	Jobs   map[string]runner.Job
	begun  map[string]runner.Job
	// ConfigureErr refuses every setup.
	ConfigureErr error
	Closed       bool
}

// New returns a backend that passes the gate.
func New() *Backend {
	no := []runner.Probe{{Address: "fake"}}
	return &Backend{
		live:  map[string]*Instance{},
		Jobs:  map[string]runner.Job{},
		begun: map[string]runner.Job{},
		Proof: runner.Proof{Internet: []runner.Probe{{Address: "fake", Reached: true}}, Host: no, Home: no, Tailscale: no, IPv6: no},
	}
}

func (b *Backend) Name() string                { return "fake" }
func (b *Backend) Ready(context.Context) error { return b.ReadyErr }
func (b *Backend) ProveBlocked(context.Context) (runner.Proof, error) {
	return b.Proof, b.ProofErr
}

func (b *Backend) Configure(s runner.Setup) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ConfigureErr == nil {
		b.Setups = append(b.Setups, s)
	}
	return b.ConfigureErr
}

func (b *Backend) JobStarted(name string, j runner.Job) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.begun[name] = j
}

func (b *Backend) JobEnded(name string, j runner.Job) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.Jobs[name] = j
}

// Job returns what JobEnded was told about a runner.
func (b *Backend) Job(name string) runner.Job {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Jobs[name]
}

func (b *Backend) DestroyAll(ctx context.Context) error {
	for _, i := range b.Live() {
		_ = i.Destroy(ctx)
	}
	return nil
}

func (b *Backend) Close() { b.Closed = true }

// FailStarts makes every later Start fail; nil makes them work again.
func (b *Backend) FailStarts(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.startErr = err
}

func (b *Backend) Start(_ context.Context, s runner.Spec) (runner.Instance, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.Started = append(b.Started, s)
	if b.startErr != nil {
		return nil, b.startErr
	}
	i := &Instance{backend: b, Spec: s, ended: make(chan struct{}), asks: make(chan struct{})}
	b.live[s.Name] = i
	b.Peak = max(b.Peak, len(b.live))
	return i, nil
}

func (b *Backend) Recover(context.Context) ([]runner.Instance, error) {
	var out []runner.Instance
	for _, i := range b.Live() {
		out = append(out, i)
	}
	return out, nil
}

// Live returns the runners that were started and not destroyed.
func (b *Backend) Live() []*Instance {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []*Instance
	for _, i := range b.live {
		out = append(out, i)
	}
	return out
}

type Instance struct {
	Spec    runner.Spec
	backend *Backend
	once    sync.Once
	ended   chan struct{}
	err     error // set before ended is closed
	asks    chan struct{}
	Cache   string // what CacheUse says; set it before the end
}

func (i *Instance) Name() string { return i.Spec.Name }

// Described returns what JobStarted was told.
func (i *Instance) Described() (runner.Job, bool) {
	i.backend.mu.Lock()
	defer i.backend.mu.Unlock()
	j, ok := i.backend.begun[i.Spec.Name]
	return j, ok
}

func (i *Instance) CacheUse() string { return i.Cache }

// Ask claims that the job began, and returns once the service has heard it.
func (i *Instance) Ask() { i.asks <- struct{}{} }

func (i *Instance) Asks() <-chan struct{} { return i.asks }

// Finish ends the runner, as a job does when it is done.
func (i *Instance) Finish() { i.once.Do(func() { close(i.ended) }) }

// Fail ends the runner with an error, as when its VM was killed.
func (i *Instance) Fail(err error) { i.once.Do(func() { i.err = err; close(i.ended) }) }

func (i *Instance) Wait(ctx context.Context) error {
	select {
	case <-i.ended:
		return i.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (i *Instance) Destroy(context.Context) error {
	i.Finish()
	i.backend.mu.Lock()
	defer i.backend.mu.Unlock()
	delete(i.backend.live, i.Spec.Name)
	return nil
}

var _ runner.Backend = (*Backend)(nil)

// ErrStart is a ready-made failure for FailStarts.
var ErrStart = errors.New("fake start failure")
