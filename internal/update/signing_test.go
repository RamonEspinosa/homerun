package update

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/image"
	"github.com/RamonEspinosa/homerun/internal/release"
	"github.com/RamonEspinosa/homerun/internal/release/fake"
)

// Somebody who can push puts back a list that the owner did sign once.
func TestOldSignedListIsNotTakenAgain(t *testing.T) {
	r := machine(t)
	r.srv.Publish(release.Index{Program: r.program("v2", 2000)})
	oldList, oldSignature := r.srv.Files()
	r.srv.Publish(release.Index{Program: r.program("v3", 3000)})
	if s := r.get(); s.Program == nil || s.Program.Version != "v3" || s.List.Number != 2 {
		t.Fatalf("%+v", s)
	}
	r.srv.Replace(oldList, oldSignature)
	for _, byHand := range []bool{false, true} {
		s, err := r.Look(ctx, byHand)
		if !errors.Is(err, release.ErrUntrusted) || !strings.Contains(s.Problem, "an old one back") {
			t.Errorf("%v %+v", err, s)
		}
		if s.Program == nil || s.Program.Version != "v3" || s.List.Number != 2 {
			t.Errorf("the newer one is gone: %+v", s)
		}
	}
	// Two lists with one number.
	r.srv.Publish(release.Index{Number: 2, Program: r.program("v4", 4000)})
	if s, err := r.Look(ctx, false); !errors.Is(err, release.ErrUntrusted) || s.Program.Version != "v3" {
		t.Errorf("%v %+v", err, s)
	}
	r.srv.Publish(release.Index{Number: 3, Program: r.program("v4", 4000)})
	if s, err := r.Look(ctx, false); err != nil || s.Program.Version != "v4" {
		t.Errorf("%v %+v", err, s)
	}
}

// A stolen signer must not use up the numbers of the owner's lists.
func TestNumberMayNotJump(t *testing.T) {
	r := machine(t)
	refused := func(number int64) {
		t.Helper()
		before := r.state().List
		r.srv.Publish(release.Index{Number: number, Program: r.program("v2", 2000)})
		s, err := r.Look(ctx, true)
		if !errors.Is(err, release.ErrUntrusted) || !strings.Contains(s.Problem, "jumps that far") || s.Program != nil {
			t.Errorf("%d: %v %+v", number, err, s)
		}
		if after := s.List; (after == nil) != (before == nil) || after != nil && *after != *before {
			t.Errorf("%d was remembered: %+v", number, after)
		}
	}
	taken := func(number int64) {
		t.Helper()
		r.srv.Publish(release.Index{Number: number})
		if s, err := r.Look(ctx, false); err != nil || s.List.Number != number {
			t.Errorf("%d: %v %+v", number, err, s)
		}
	}
	refused(1<<63 - 1) // the first list that this machine sees
	refused(1001)
	taken(1000)
	refused(2001)
	refused(1<<63 - 1)
	taken(2000)
	taken(2001)
}

// The owner had to go above 1000 to overtake a thief. Machines that remember
// nothing, or a lower number, must be able to follow.
func TestRaisedFirstNumber(t *testing.T) {
	defer func(n int64) { firstNumber = n }(firstNumber)
	r := machine(t)
	r.srv.Publish(release.Index{Number: 1500, Program: r.program("v2", 2000)})
	if _, err := r.Look(ctx, false); !errors.Is(err, release.ErrUntrusted) {
		t.Error(err)
	}
	firstNumber = 1499
	if s, err := r.Look(ctx, false); err != nil || s.List.Number != 1500 {
		t.Errorf("%v %+v", err, s)
	}
	r.srv.Publish(release.Index{Number: 2501, Program: r.program("v3", 3000)})
	if _, err := r.Look(ctx, false); !errors.Is(err, release.ErrUntrusted) {
		t.Error(err)
	}
}

func TestLostStateDoesNotTakeAnOldList(t *testing.T) {
	r := machine(t)
	r.srv.Publish(release.Index{Program: r.program("v2", 2000)})
	oldList, oldSignature := r.srv.Files()
	r.get()
	early, err := os.ReadFile(stateFile(r.Paths))
	r.do("state", err)
	r.srv.Publish(release.Index{Program: r.program("v3", 3000)})
	r.get()
	r.srv.Replace(oldList, oldSignature)
	for name, lose := range map[string]func() error{
		"gone":          func() error { return os.Remove(stateFile(r.Paths)) },
		"damaged":       func() error { return os.WriteFile(stateFile(r.Paths), []byte("{"), 0o600) },
		"an old backup": func() error { return os.WriteFile(stateFile(r.Paths), early, 0o600) },
	} {
		r.do(name, lose())
		if s, err := r.Look(ctx, false); !errors.Is(err, release.ErrUntrusted) || s.List == nil || s.List.Number != 2 {
			t.Errorf("%s: %v %+v", name, err, s)
		}
	}
	r.do("second place", os.WriteFile(listFile(r.Paths), []byte("{"), 0o600))
	if s := r.state(); s.List == nil { // the state remembers it, too
		t.Errorf("%+v", s)
	}
	r.do("forget", Forget(r.Paths))
	if s := r.state(); s.List != nil {
		t.Errorf("uninstall leaves %+v", s.List)
	}
}

func TestUnsignedListChangesNothing(t *testing.T) {
	r := machine(t)
	r.srv.Publish(release.Index{Program: r.program("v2", 2000)})
	raw, _ := r.srv.Files()
	for name, signature := range map[string][]byte{"none": nil, "a stranger's": fake.NewSigner().Sign(raw, release.Namespace)} {
		r.srv.Replace(raw, signature)
		s, err := r.Look(ctx, true)
		if !errors.Is(err, release.ErrUntrusted) || s.Program != nil || s.List != nil || s.Problem == "" {
			t.Errorf("%s: %v %+v", name, err, s)
		}
	}
	if len(r.srv.Requests) > 0 {
		t.Error("files were downloaded:", r.srv.Requests)
	}
}

// The files of a release are right for themselves, but belong to another one.
func TestMixedReleasesAreRefused(t *testing.T) {
	r := machine(t)
	old := r.program("v2", 2000)
	r.srv.Publish(release.Index{Program: r.program("v3", 3000)})
	_, err := r.Look(ctx, false)
	r.do("look", err)
	for name := range old.Files[release.Platform()] { // v3's release now holds v2's files
		r.srv.Put("v3", name+"-"+release.Platform(), []byte(name+" v2"))
	}
	if err := r.GetProgram(ctx); !errors.Is(err, release.ErrChanged) {
		t.Error(err)
	}
	if s := r.state(); s.Program.Ready {
		t.Errorf("%+v", s.Program)
	}
	r.has("v1", "")
}

// A stolen signer has put something on a machine's list, and the owner then
// installs a version that does not trust it any more.
func TestWhatADroppedSignerLeftIsForgotten(t *testing.T) {
	r := machine(t)
	thief := fake.NewSigner()
	owner := release.Signers
	release.Signers = owner + thief.Line() // fake.New's cleanup puts it back
	r.srv.Publish(release.Index{Number: 900, Program: r.program("v3", 3000), Image: r.srv.Image("2099.01.01", image.OldestContract, []byte("x"))})
	raw, _ := r.srv.Files()
	r.srv.Replace(raw, thief.Sign(raw, release.Namespace))
	if s := r.get(); s.Program == nil || !s.Program.Ready || !s.Image.Ready {
		t.Fatalf("%+v", s)
	}
	release.Signers = owner
	if s := r.state(); s.Program != nil || s.Image != nil || s.List != nil || len(s.Known) > 0 {
		t.Errorf("%+v", s)
	}
	if err := r.Switch(ctx, false, false); err == nil {
		t.Error("it was installed")
	}
	r.srv.Publish(release.Index{Number: 5, Expires: time.Now().Add(time.Hour).Unix(), Program: r.program("v3", 3500)})
	if s, err := r.Look(ctx, false); err != nil || s.Program == nil || s.List.Number != 5 {
		t.Errorf("the owner's list is locked out: %v %+v", err, s)
	}
}
