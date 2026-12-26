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
	"github.com/RamonEspinosa/homerun/internal/runner"
	"github.com/RamonEspinosa/homerun/internal/runner/fake"
	"github.com/RamonEspinosa/homerun/internal/secret"
)

// prover answers each check as told.
type prover struct {
	*fake.Backend
	checks  atomic.Int32
	verdict atomic.Pointer[error]
	ended   atomic.Bool
}

func (b *prover) ProveBlocked(ctx context.Context) (runner.Proof, error) {
	b.checks.Add(1)
	if err := b.verdict.Load(); err != nil && *err != nil {
		return runner.Proof{}, *err
	}
	return b.Backend.ProveBlocked(ctx)
}

func (b *prover) DestroyAll(ctx context.Context) error {
	b.ended.Store(true)
	return b.Backend.DestroyAll(ctx)
}

func TestNetworkChangeClosesTheGateUntilProvenAgain(t *testing.T) {
	p := paths(t)
	_ = config.Save(p, config.Defaults())
	_ = credential.Save(p, credential.Credential{Token: secret.New("sample")})
	b := &prover{Backend: fake.New()}
	var where atomic.Value
	where.Store("home")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, p, use(b), slog.New(slog.DiscardHandler), Options{
			Every: 2 * time.Millisecond, GateWait: 50 * time.Millisecond, Settle: 50 * time.Millisecond,
			Network: func() string { return where.Load().(string) },
		})
	}()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	open := func(s Status) bool { return s.JobsOff == "" && s.Limit > 0 }
	until(t, p, "the gate is open", open)
	time.Sleep(100 * time.Millisecond)
	if n := b.checks.Load(); n != 1 {
		t.Fatalf("%d checks although nothing changed", n)
	}

	where.Store("café")
	until(t, p, "closed at once", func(s Status) bool { return strings.Contains(s.JobsOff, "the network changed") })
	until(t, p, "open again", open)
	if n := b.checks.Load(); n != 2 {
		t.Errorf("%d checks after one change", n)
	}

	exposed := errors.Join(runner.ErrExposed, errors.New("the router answers"))
	b.verdict.Store(&exposed)
	where.Store("hotel")
	until(t, p, "still closed", func(s Status) bool { return strings.Contains(s.JobsOff, "the router answers") })
	if !b.ended.Load() {
		t.Error("jobs behind a broken block were not ended")
	}
	b.verdict.Store(nil)
	until(t, p, "open after a later check", open)
}

// The addresses and routes of a Mac at home, and what changes when a VM starts.
// The format is that of macOS's netstat -rn -f inet; the lines are made up.
func TestVMsOfAMacAreNoNetworkChange(t *testing.T) {
	const table = `Routing tables

Internet:
Destination        Gateway            Flags               Netif Expire
default            192.0.2.1          UGScg                 en0
127                127.0.0.1          UCS                   lo0
192.0.2.1          2:0:0:0:0:1        UHLWIir               en0   1182
`
	const vm = "default            link#22            UCSIg           bridge100      !\n"
	links := []link{{"lo0", "127.0.0.1/8"}, {"en0", "192.0.2.10/24"}}
	home := describe(true, links, table)
	if want := "en0 192.0.2.10/24\nen0 default 192.0.2.1\nlo0 127.0.0.1/8"; home != want {
		t.Errorf("%q", home)
	}
	with := func(l link) []link { return append([]link{l}, links...) }
	for _, l := range []link{{"bridge100", "192.168.64.1/24"}, {"bridge101", "192.168.65.1/24"}} {
		if got := describe(true, with(l), table+vm); got != home {
			t.Errorf("a VM on %s changes it to %q", l.name, got)
		}
	}
	later := strings.Replace(table, "1182", "1100", 1)
	if describe(true, links, later) != home {
		t.Error("it changes with time alone")
	}
	for what, got := range map[string]string{
		"another router":      describe(true, links, strings.Replace(table, "192.0.2.1 ", "192.0.2.9 ", 1)),
		"another address":     describe(true, []link{links[0], {"en0", "192.0.2.11/24"}}, table),
		"a VPN":               describe(true, with(link{"utun4", "10.8.0.2/32"}), table),
		"a bridge of a user":  describe(true, with(link{"bridge0", "198.51.100.2/24"}), table),
		"no route":            describe(true, links, ""),
		"a second connection": describe(true, links, table+"default 198.51.100.1 UGScIg en1\n"),
	} {
		if got == home {
			t.Errorf("%s goes unnoticed", what)
		}
	}
}

func TestVMsOnLinuxAreNoNetworkChange(t *testing.T) {
	const table = "Iface\tDestination\tGateway\tFlags\nwlan0\t00000000\t0107A8C0\t0003\nwlan0\t0007A8C0\t00000000\t0001\n"
	home := describe(false, []link{{"wlan0", "192.168.7.2/24"}}, table)
	if want := "wlan0 00000000 0107A8C0\nwlan0 192.168.7.2/24"; home != want {
		t.Errorf("%q", home)
	}
	if got := describe(false, []link{{"homerun3", "10.1.2.3/31"}, {"wlan0", "192.168.7.2/24"}}, table); got != home {
		t.Errorf("a VM changes it to %q", got)
	}
	if got := describe(false, []link{{"bridge100", "10.1.2.3/24"}, {"wlan0", "192.168.7.2/24"}}, table); got == home {
		t.Error("a Mac's rule holds on Linux, too")
	}
}

func TestNetworksNamesThisMachinesAddresses(t *testing.T) {
	if n := networks(); !strings.Contains(n, "127.0.0.1") || n != networks() {
		t.Errorf("%q", n)
	}
}
