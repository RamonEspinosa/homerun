//go:build linux

package root

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/RamonEspinosa/homerun/internal/network/block"
)

// One watcher per machine looks after the rules. It has a unit of its own, because
// a busy VM slows down everything in the VM's unit. After each look that found the
// rules whole it writes a new line, and a VM without news ends. So a watcher that is
// dead or stuck does not go unnoticed.

// seen has the watcher's last line: whole, or gone and why.
var seen = block.Run + "/watched"

const whole, gone = "whole ", "gone "

// Replaced in tests.
var (
	watchEvery = 2 * time.Second
	// unwatchedFor is how long a VM goes on without news.
	unwatchedFor = time.Minute
	// firstNews is how long a VM that starts waits for a watcher that works.
	firstNews  = 15 * time.Second
	startWatch = func() error {
		_, err := runFor(5*time.Second, "", "systemctl", "--no-block", "start", block.WatchUnit)
		return err
	}
)

type watch struct {
	looks, failed int
	next          time.Time // when to try to load them again
}

// Watch runs until there is nothing left to look after.
func Watch(ctx context.Context) error {
	var w watch
	for !w.look() {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(watchEvery):
		}
	}
	return nil
}

func tell(what, why string) {
	line := fmt.Sprintf("%s%d %s", what, time.Now().UnixNano(), strings.ReplaceAll(why, "\n", " "))
	if err := writeWhole(seen, []byte(line)); err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
}

// look never waits for the lock: whoever has it loads the rules or takes them away,
// and the next look sees what became of it. It also never has the lock while it looks.
func (w *watch) look() (idle bool) {
	w.looks++
	before := stamp()
	ok, err := intact()
	if err != nil { // nft is slow or does not work. That says nothing about the rules
		fmt.Fprintln(os.Stderr, "cannot see whether the firewall rules for job VMs are there:", err)
		return false
	}
	if !ok {
		w.repair(before)
		return false
	}
	w.failed, w.next = 0, time.Time{}
	tell(whole, "")
	if w.looks%10 == 0 {
		// Docker or ufw may have started again, and dropped our one rule there. VMs
		// have no internet without it, so this protects nothing and may fail.
		if _, there := markedIn(); !there {
			if unlock := tryLock(); unlock != nil {
				_ = acceptMarked()
				unlock()
			}
		}
	}
	return w.idle()
}

// idle also ends forwarding that nobody needs any more, if that failed after the last
// VM or if that VM was from an older helper. While it is on, the guard is looked after.
func (w *watch) idle() bool {
	if !noVMs() {
		return false
	}
	if !exists(forwarding) {
		return true
	}
	if w.looks%5 != 0 {
		return false
	}
	if needed, err := othersForward(); err != nil || needed { // slow, so without the lock
		return false
	}
	unlock := tryLock()
	if unlock == nil {
		return false
	}
	defer unlock()
	if vmsRun() {
		return false
	}
	_, err := load(false)
	return err == nil
}

// noVMs is only true if it is certain.
func noVMs() bool {
	unlock := tryLock()
	if unlock == nil {
		return false
	}
	defer unlock()
	return !vmsRun()
}

func (w *watch) repair(before string) {
	if time.Now().Before(w.next) {
		return
	}
	unlock := tryLock()
	if unlock == nil {
		return
	}
	defer unlock()
	if stamp() != before {
		return // somebody loaded them meanwhile
	}
	if _, err := load(vmsRun()); err != nil {
		fmt.Fprintln(os.Stderr, "loading the firewall rules for job VMs again:", err)
		if w.failed++; w.failed >= 3 {
			tell(gone, err.Error())
			w.next = time.Now().Add(min(watchEvery<<min(w.failed-2, 10), time.Minute))
		}
		return
	}
	fmt.Fprintln(os.Stderr, block.LoadedAgain)
}

// stamp changes with each load.
func stamp() string {
	var out string
	for _, f := range []string{loaded, block.Ready} {
		if i, err := os.Stat(f); err == nil {
			out += fmt.Sprint(i.ModTime().UnixNano(), " ")
		}
	}
	return out
}

func tryLock() (unlock func()) {
	f, err := os.OpenFile(block.Run+"/lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil
	}
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		f.Close()
		return nil
	}
	return func() { f.Close() }
}

// news is what a VM knows from the watcher.
type news struct {
	line  string
	at    time.Time // when it changed
	asked time.Time // when the watcher was last started
}

func newNews() *news {
	raw, _ := os.ReadFile(seen)
	return &news{line: string(raw), at: time.Now(), asked: time.Now()}
}

// first returns when the watcher works. A line of the last seconds is good enough, so
// this does not hold up a VM while others run.
func (n *news) first() error {
	for end := time.Now().Add(firstNews); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		raw, _ := os.ReadFile(seen)
		at, ok := strings.CutPrefix(string(raw), whole)
		if !ok {
			continue
		}
		ns, err := strconv.ParseInt(strings.TrimSpace(at), 10, 64)
		if age := time.Since(time.Unix(0, ns)); err == nil && (string(raw) != n.line || age >= 0 && age < 3*watchEvery) {
			n.line, n.at = string(raw), time.Now()
			return nil
		}
	}
	return fmt.Errorf("nobody looks after the network block; journalctl -u %s says more", block.WatchUnit)
}

// read reports why the VM must end, or nil. It only reads a file, unless there is no
// news: the watcher may have ended just when the VM started.
func (n *news) read() error {
	raw, _ := os.ReadFile(seen)
	if line := string(raw); line != n.line && line != "" {
		n.line, n.at = line, time.Now()
		if why, ok := strings.CutPrefix(line, gone); ok {
			_, why, _ = strings.Cut(why, " ")
			return fmt.Errorf("the network block was gone and could not be loaded again: %s", why)
		}
		return nil
	}
	if time.Since(n.at) > unwatchedFor {
		return fmt.Errorf("nobody could see for %s whether the network block is there; journalctl -u %s says more", unwatchedFor, block.WatchUnit)
	}
	if time.Since(n.at) > unwatchedFor/6 && time.Since(n.asked) > unwatchedFor/6 {
		n.asked = time.Now()
		if err := startWatch(); err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
	}
	return nil
}
