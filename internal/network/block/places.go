package block

import (
	"fmt"
	"os"
	"regexp"
	"testing"

	"github.com/RamonEspinosa/homerun/internal/app"
)

// Where the installed parts live. All of it belongs to root, except the folders
// inside each slot. There is one set per machine, whatever folders a user names.
var (
	Lib    = base + "/usr/local/lib/" + app.Name // programs
	State  = base + "/var/lib/" + app.Name       // slots, jails and the public address
	Run    = base + "/run/" + app.Name           // gone after a reboot
	Helper = Lib + "/" + app.Name + "-root"
	Socket = Run + "/root.sock"
	Ready  = Run + "/ready"    // holds Protocol while the rules are loaded
	Public = State + "/public" // the home's public address

	// NoDrive is there if State should be on a drive of its own, but is not: it
	// lies where the drive gets mounted. ./use-drive makes it, and what follows.
	NoDrive = State + "/drive-missing"
)

// TestWorld is set in the environment of tests that have hidden this machine's
// folders behind empty ones, in a mount namespace of their own.
const TestWorld = "HOMERUN_TEST_WORLD"

// base leads all other tests to a place that does not exist: they may run on a
// machine that has real jobs, and once ended one of them.
var base = func() string {
	if testing.Testing() && os.Getenv(TestWorld) == "" {
		return "/nonexistent"
	}
	return ""
}()

const (
	NetUnit   = app.Name + "-net.service"
	WatchUnit = app.Name + "-watch.service"
	DriveUnit = app.Name + "-drive.service"
	DriveRule = "/etc/udev/rules.d/80-" + app.Name + "-drive.rules"

	// Protocol rises when the installed helper and the service must match again.
	Protocol = "1"
)

// Dir belongs to the service's user. The group is the slot's own, so that its
// Firecracker can enter and no other can.
func (s Slot) Dir() string { return fmt.Sprintf("%s/slots/%d", State, int(s)) }

// Unit is the systemd unit of the slot's VM.
func (s Slot) Unit() string { return fmt.Sprintf("%s-vm-%d.service", app.Name, int(s)) }

var id = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,19}$`)

// ValidID reports whether a VM's ID may be used as a folder name.
func ValidID(s string) bool { return id.MatchString(s) }

// Request is what the service can ask of root, as one line of JSON on Socket.
// There is no field for a path or a command.
type Request struct {
	Do   string `json:"do"` // start, stop or public
	Slot Slot   `json:"slot,omitempty"`
	// For start.
	ID           string `json:"id,omitempty"`
	MemoryMB     int    `json:"memory_mb,omitempty"`
	Seconds      int64  `json:"seconds,omitempty"` // after this the VM is ended
	ConsoleBytes int64  `json:"console_bytes,omitempty"`
	// For public.
	Address string `json:"address,omitempty"`
}

// Reply has an empty error for success.
type Reply struct {
	Error string `json:"error"`
}
