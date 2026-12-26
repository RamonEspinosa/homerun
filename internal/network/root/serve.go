//go:build linux

package root

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"strings"

	"github.com/RamonEspinosa/homerun/internal/network/block"
)

// Serve answers one request. systemd starts it for each connection to the
// socket, which only the service's user can open.
func Serve(in io.Reader, out io.Writer) error {
	var q block.Request
	d := json.NewDecoder(io.LimitReader(in, 4096))
	d.DisallowUnknownFields()
	err := d.Decode(&q)
	if err == nil {
		err = answer(q)
	}
	var r block.Reply
	if err != nil {
		r.Error = err.Error()
	}
	return errors.Join(err, json.NewEncoder(out).Encode(r))
}

func answer(q block.Request) error {
	switch q.Do {
	case "start":
		args, err := startArgs(q)
		if err != nil {
			return err
		}
		_, _ = run("", "systemctl", "reset-failed", q.Slot.Unit()) // from an earlier VM
		if _, err := run("", "systemd-run", args...); err != nil {
			why, _ := run("", "systemctl", "show", "--property=StatusText", "--value", q.Slot.Unit())
			if why = strings.TrimSpace(why); why != "" {
				return errors.New(why)
			}
			return err
		}
		return nil
	case "stop":
		if !q.Slot.Valid() {
			return errors.New("no such slot")
		}
		_, stopErr := run("", "systemctl", "stop", q.Slot.Unit())
		if _, err := run("", "systemctl", "is-active", q.Slot.Unit()); err == nil {
			return fmt.Errorf("the VM did not stop: %w", stopErr)
		}
		_, _ = run("", "systemctl", "reset-failed", q.Slot.Unit())
		return nil
	case "public":
		a, err := netip.ParseAddr(q.Address)
		if err != nil || !a.Is4() || !a.IsGlobalUnicast() {
			return errors.New("not a public address")
		}
		if err := writePublic(a); err != nil {
			return err
		}
		_, err = run("", "systemctl", "reload", block.NetUnit)
		return err
	}
	return errors.New("unknown request")
}

// What a VM may take beyond the job's own memory, in MB. Firecracker itself needs
// little. The rest is data on its way to the disk, which a slow SD card lets
// pile up. From softMB on, the kernel slows the VM down and writes that data
// out. Memory that it cannot free this way hardly grows any more, so hardMB,
// where the kernel kills the VM, is for bursts.
const softMB, hardMB = 256, 1024

// startArgs is the complete command line for a VM's unit. Only checked numbers
// and the ID come from the request.
func startArgs(q block.Request) ([]string, error) {
	switch {
	case !q.Slot.Valid():
		return nil, errors.New("no such slot")
	case !block.ValidID(q.ID):
		return nil, errors.New("bad VM name")
	case q.MemoryMB < 128 || q.MemoryMB > 1<<20:
		return nil, errors.New("bad memory size")
	case q.Seconds < 1 || q.Seconds > 7*24*3600:
		return nil, errors.New("bad lifetime")
	case q.ConsoleBytes < 0 || q.ConsoleBytes > 64<<20:
		return nil, errors.New("bad console size")
	}
	return []string{
		"--quiet", "--unit=" + q.Slot.Unit(), "--service-type=notify",
		// Without the block the unit does not start, and it ends with it.
		"--property=Requires=" + block.NetUnit, "--property=After=" + block.NetUnit,
		"--property=PrivateMounts=yes", "--property=ProtectHome=yes", "--property=NoNewPrivileges=yes",
		"--property=KillSignal=SIGKILL", "--property=TimeoutStartSec=60",
		fmt.Sprintf("--property=RuntimeMaxSec=%d", q.Seconds),
		// The machine's other work goes first, and the VM dies first when
		// memory runs out. Then systemd leaves the rest to VM, which says why.
		fmt.Sprintf("--property=MemoryHigh=%dM", q.MemoryMB+softMB), fmt.Sprintf("--property=MemoryMax=%dM", q.MemoryMB+hardMB),
		"--property=MemorySwapMax=0", "--property=OOMPolicy=continue",
		"--property=CPUWeight=20", "--property=IOWeight=20", "--property=TasksMax=128", "--property=OOMScoreAdjust=500",
		// Also when the VM was killed. Forwarding must not stay on without one.
		fmt.Sprintf("--property=ExecStopPost=%s vm-ended %d", block.Helper, int(q.Slot)),
		block.Helper, "vm", fmt.Sprint(int(q.Slot)), q.ID, fmt.Sprint(q.ConsoleBytes),
	}, nil
}
