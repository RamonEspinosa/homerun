package jailed

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/network/block"
)

// A check right after this machine joined another network tries the public address
// there. If only the old one is blocked, a router that answers on the new one looks
// like a broken block, and all running jobs are ended for it.
func TestACheckBlocksThePublicAddressOfNow(t *testing.T) {
	var asked []string
	var helper error
	home, cafe := netip.MustParseAddr("45.67.89.10"), netip.MustParseAddr("45.67.89.99")
	now, lookup := home, error(nil)
	n := New()
	n.known = filepath.Join(t.TempDir(), "public")
	n.public = func(context.Context) (netip.Addr, error) { return now, lookup }
	n.ask = func(q block.Request) error {
		if helper != nil {
			return helper
		}
		asked = append(asked, q.Address)
		return os.WriteFile(n.known, []byte(q.Address), 0o600)
	}
	none := netip.Addr{}
	step := func(what string, tries netip.Addr, ok bool, want ...string) {
		t.Helper()
		asked = nil
		if err := n.blockPublic(t.Context(), tries); (err == nil) != ok {
			t.Errorf("%s: %v", what, err)
		}
		if !slices.Equal(asked, want) {
			t.Errorf("%s: blocked %v, want %v", what, asked, want)
		}
	}
	step("the first VM", none, true, "45.67.89.10")
	now = cafe
	step("a job a moment later", none, true)
	// The check looked it up itself. Another lookup could fail, or give another
	// address, as with two internet lines.
	lookup = errors.New("no answer")
	step("a check", cafe, true, "45.67.89.99")
	step("another check", cafe, true)
	step("a job after a check", none, true)

	n.asked = time.Time{}
	step("a job without an answer", none, true)
	lookup, now = nil, home
	helper = errors.New("it broke")
	step("a check whose address was not blocked", home, false)
	step("a job whose address was not blocked", none, false)
	helper, now = nil, cafe // which is blocked, so each step below moves

	// The time asleep counts, which only the wall clock knows. It can also be
	// set back.
	for _, asked := range []time.Duration{-recheck - time.Second, time.Hour} {
		n.asked = time.Now().Round(0).Add(asked)
		now = map[bool]netip.Addr{true: cafe, false: home}[now == home]
		step("a job after "+asked.String(), none, true, now.String())
	}
	if n.asked != n.asked.Round(0) {
		t.Error("the time asleep would not count")
	}
}
