//go:build linux

package firecracker

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/runner"
)

// A VM powers off soon after its job, also while nobody listens. The service then
// does not know whether the job was over, unless the root part left a reason.
func TestAVMFoundDeadIsNotBlamed(t *testing.T) {
	for why, known := range map[string]bool{"": false, "it ran out of memory": true} {
		end := make(chan struct{})
		r := fresh(t, func(g *guest, _ request) { g.say(running); <-end })
		r.configure(t, false)
		i, err := r.Start(t.Context(), spec)
		if err != nil {
			t.Fatal(err)
		}
		dir := i.(*vm).Dir
		r.JobStarted(spec.Name, runner.Job{Repo: "o/r", Name: "test", Run: 1})
		r.Close()
		if why != "" {
			if err := os.WriteFile(filepath.Join(dir, "ended"), []byte(why), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		close(end)
		r.until(t, "the VM is gone", func() bool { return r.net.guest(i.(*vm).ID) == nil || r.net.Wait(t.Context(), i.(*vm).ID) == nil })
		next := newRig(t, r.o.Dir, r.net)
		found, err := next.Recover(t.Context())
		if err != nil || len(found) != 1 {
			t.Fatalf("found %v, %v", found, err)
		}
		var ended *runner.Ended
		if err := found[0].Wait(t.Context()); err == nil || errors.As(err, &ended) != known || known && (ended.Why != why || time.Since(ended.At).Abs() > time.Minute) {
			t.Errorf("%q: %v, blamed: %+v", why, err, ended)
		}
		_ = found[0].Destroy(t.Context())
	}
}

// What a job said last is lost if it talked too much before.
func TestAVMThatTalkedTooMuchIsNotBlamed(t *testing.T) {
	r := fresh(t, func(g *guest, _ request) {
		g.say(running)
		for range 20 {
			g.say(`{"type":"log","data":"` + strings.Repeat("x", 60<<10) + `"}`)
		}
		time.Sleep(200 * time.Millisecond)
	})
	r.configure(t, false)
	i, err := r.Start(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	var ended *runner.Ended
	if err := i.Wait(t.Context()); err == nil || errors.As(err, &ended) {
		t.Errorf("%v", err)
	}
}

func TestADiskThatFillsAfterTheJobIsNotItsEnd(t *testing.T) {
	r := fresh(t, func(g *guest, _ request) { g.say(running); g.say(finished); <-g.end })
	r.configure(t, false)
	i, err := r.Start(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() { waited <- i.Wait(t.Context()) }()
	r.until(t, "it finished", i.(*vm).done)
	i.(*vm).stop(&runner.Ended{Why: "the disk was nearly full"})
	var ended *runner.Ended
	if err := <-waited; err == nil || !strings.Contains(err.Error(), "disk") || errors.As(err, &ended) {
		t.Errorf("%v", err)
	}
}

func TestOnlyJobsThatRunAreListed(t *testing.T) {
	end := make(chan struct{})
	r := fresh(t, func(g *guest, _ request) { g.say(running); <-end })
	r.configure(t, false)
	i, err := r.Start(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	next := newRig(t, r.o.Dir, r.net) // as after a restart
	count := func() int {
		jobs, err := next.RunningJobs()
		if err != nil {
			t.Fatal(err)
		}
		return len(jobs)
	}
	if count() != 0 {
		t.Error("a runner without a job is listed")
	}
	r.JobStarted(spec.Name, runner.Job{Repo: "o/r", Name: "test", Run: 1})
	r.Close() // waits for the note
	if count() != 1 {
		t.Error("the job is not listed")
	}
	close(end)
	r.until(t, "the VM ends", func() bool { return r.net.Wait(t.Context(), i.(*vm).ID) == nil })
	if count() != 0 {
		t.Error("a VM that ended is listed")
	}
}

// A VM is alive for some seconds after its job, or can be silent.
func TestAJobThatIsOverIsNotListed(t *testing.T) {
	for state, listed := range map[string]bool{
		running:                  true,
		`{"type":"job_started"}`: true,
		finished:                 false,
		"":                       false, // never says anything that can be read
	} {
		r := fresh(t, func(g *guest, _ request) { g.say(running); <-g.end })
		r.configure(t, false)
		i, err := r.Start(t.Context(), spec)
		if err != nil {
			t.Fatal(err)
		}
		r.JobStarted(spec.Name, runner.Job{Repo: "o/r", Name: "test", Run: 1})
		r.Close()
		r.net.guest(i.(*vm).ID).say(state)
		jobs, err := newRig(t, r.o.Dir, r.net).RunningJobs()
		if err != nil || (len(jobs) == 1) != listed {
			t.Errorf("%q: %v, %v", state, jobs, err)
		}
		_ = i.Destroy(t.Context())
	}
}

// How a VM can answer CONNECT to keep the service waiting.
var bad = map[string]func(net.Conn){
	"silent":   func(net.Conn) {},
	"refusing": func(c net.Conn) { fmt.Fprintln(c, "NO"); c.Close() },
	"dripping": func(c net.Conn) {
		for {
			if _, err := c.Write([]byte("O")); err != nil {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	},
	"refusing, then silent": func() func(net.Conn) {
		var first sync.Map
		return func(c net.Conn) {
			if _, again := first.LoadOrStore(c.LocalAddr().String(), true); !again {
				c.Close()
			}
		}
	}(),
	"dripping after the greeting": func(c net.Conn) {
		_, err := fmt.Fprintln(c, "OK 7")
		for err == nil {
			_, err = c.Write([]byte("x"))
			time.Sleep(20 * time.Millisecond)
		}
	},
}

// Jobs behind a broken network block must end, so no VM may delay the question
// what they were, and the others must still be named.
func TestNoVMDelaysTheEndOfAllJobs(t *testing.T) {
	for _, many := range []int{1, 12} {
		for kind, answer := range bad {
			t.Run(fmt.Sprint(many, " ", kind), func(t *testing.T) {
				r := fresh(t, func(g *guest, _ request) { g.say(running); <-g.end })
				r.configure(t, false)
				var ids []string
				for n := range many + 1 {
					s := spec
					s.Name = fmt.Sprint("m-", n)
					i, err := r.Start(t.Context(), s)
					if err != nil {
						t.Fatal(err)
					}
					r.JobStarted(s.Name, runner.Job{Repo: "o/r", Name: s.Name, Run: int64(n + 1)})
					ids = append(ids, i.(*vm).ID)
				}
				r.Close()
				for _, id := range ids[1:] {
					r.net.pretend(t, id, answer)
				}
				next := newRig(t, r.o.Dir, r.net)
				began := time.Now()
				jobs, err := next.RunningJobs()
				took := time.Since(began)
				if err != nil || len(jobs) != 1 || jobs["m-0"].Run != 1 {
					t.Errorf("%v, %v", jobs, err)
				}
				t.Logf("took %v", took.Round(time.Millisecond))
				if took > askTime+500*time.Millisecond {
					t.Errorf("took %v", took)
				}
			})
		}
	}
}

// pretend puts another program behind a VM's socket.
func (n *fakeNet) pretend(t *testing.T, id string, answer func(net.Conn)) {
	t.Helper()
	n.guest(id).l.Close()
	dir := filepath.Join(n.dir, id)
	if err := os.Remove(filepath.Join(dir, "v.sock")); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(dir) // the path itself can be too long for a socket
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	l, err := net.Listen("unix", fmt.Sprintf("/proc/self/fd/%d/v.sock", f.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { c.Close() })
			go answer(c)
		}
	}()
}
