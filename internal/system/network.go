package system

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/image"
	"github.com/RamonEspinosa/homerun/internal/network/block"
	"github.com/RamonEspinosa/homerun/internal/network/jailed"
)

const firecrackerVersion = "1.19.0" // its checksums are in internal/image/tools.json

var readTool = image.ReadTool // replaced in tests

const units = "/etc/systemd/system/"

func (in Install) tools() string { return filepath.Join(in.Paths.StateDir, "tools") }

// The four units. The names of other firewalls and VPNs only set the order at
// boot; none of them has to exist.
var (
	netUnit = fmt.Sprintf(`[Unit]
Description=%[1]s: keep job VMs away from this machine and the home network
After=nftables.service ufw.service firewalld.service docker.service tailscaled.service

[Service]
Type=oneshot
RemainAfterExit=yes
TimeoutStartSec=60
ExecStart=%[2]s net-up
ExecReload=%[2]s net-up
ExecStop=%[2]s net-down

[Install]
WantedBy=multi-user.target
`, app.Name, block.Helper)

	// Not enabled: the root helper starts it with a VM, and it ends by itself. It must
	// be the last thing to go when memory runs out.
	watchUnit = fmt.Sprintf(`[Unit]
Description=%[1]s: look after the firewall rules while job VMs run
After=%[3]s
PartOf=%[3]s
StartLimitIntervalSec=0

[Service]
ExecStart=%[2]s watch
Restart=on-failure
RestartSec=1
OOMScoreAdjust=-900
ProtectHome=yes
NoNewPrivileges=yes
`, app.Name, block.Helper, block.NetUnit)

	helperUnit = fmt.Sprintf(`[Unit]
Description=%[1]s: start or stop a job VM
CollectMode=inactive-or-failed

[Service]
ExecStart=%[2]s serve
StandardInput=socket
StandardOutput=socket
StandardError=journal
ProtectHome=yes
NoNewPrivileges=yes
`, app.Name, block.Helper)
)

func socketUnit(uid int) string {
	return fmt.Sprintf(`[Unit]
Description=%s: lets user %d, and nobody else, start and stop job VMs

[Socket]
ListenStream=%s
SocketUser=%[2]d
SocketMode=0600
Accept=yes
MaxConnections=16

[Install]
WantedBy=sockets.target
`, app.Name, uid, block.Socket)
}

const (
	socketName = app.Name + "-root.socket"
	helperName = app.Name + "-root@.service"
)

func (in Install) networkStep() Step {
	return Step{
		Name:        "Network block",
		Prove:       true,
		Why:         "keep jobs away from this machine and the home network, with firewall rules and a small root helper",
		Ready:       func() bool { return allDone(in.networkChanges()) },
		Do:          func() error { return doAll(in.networkChanges()) },
		Undo:        func() error { return doAll(in.networkRemoval()) },
		Preview:     func() string { return preview(in.networkChanges()) },
		UndoPreview: func() string { return preview(in.networkRemoval()) },
	}
}

func (in Install) networkChanges() []change {
	tool := func(name string) change {
		return file(block.Lib+"/"+name, 0o755, ": version "+firecrackerVersion+", checked against a built-in checksum",
			func() ([]byte, error) { return readTool(in.tools(), name) })
	}
	all := []change{
		{
			say:  "stop: the drive for job VMs is not there",
			done: func() bool { return jailed.Storage() == nil },
			do:   jailed.Storage, // or the folders would be made below it, on the system's disk
		},
		folder(block.Lib, 0, 0, 0o755),
		tool("firecracker"), tool("jailer"),
		file(block.Helper, 0o755, ": the root helper, copied from "+in.helper(), func() ([]byte, error) { return os.ReadFile(in.helper()) }),
		folder(block.State, 0, 0, 0o755),
		folder(block.State+"/jail", 0, 0, 0o755),
		folder(block.State+"/images", in.UID, 0, 0o755),
		folder(block.State+"/slots", 0, 0, 0o755),
	}
	for s := block.Slot(1); s <= block.MaxSlots; s++ {
		all = append(all, folder(s.Dir(), in.UID, s.UID(), 0o750|fs.ModeSetgid))
	}
	load := command("systemctl", "enable", "--now", block.NetUnit)
	load.detail = "which runs at every boot:\n\n" + describeNetwork()
	return append(all,
		textFile(units+block.NetUnit, netUnit),
		textFile(units+block.WatchUnit, watchUnit),
		textFile(units+socketName, socketUnit(in.UID)),
		textFile(units+helperName, helperUnit),
		change{done: networkRuns, do: func() error { return nil }}, // decides whether the commands are needed
		command("systemctl", "daemon-reload"),
		load,
		command("systemctl", "reload", block.NetUnit),
		command("systemctl", "try-restart", block.WatchUnit), // it may run an older helper
		command("systemctl", "enable", socketName),
		command("systemctl", "restart", socketName),
	)
}

// networkRuns must also work without root.
func networkRuns() bool {
	raw, err := os.ReadFile(block.Ready)
	return err == nil && string(raw) == block.Protocol &&
		exec.Command("systemctl", "is-active", "--quiet", block.NetUnit).Run() == nil &&
		exec.Command("systemctl", "is-enabled", "--quiet", block.NetUnit).Run() == nil &&
		exec.Command("systemctl", "is-active", "--quiet", socketName).Run() == nil
}

func (in Install) networkInstalled() bool {
	for _, p := range []string{units + block.NetUnit, units + block.WatchUnit, units + socketName, units + helperName, units + block.DriveUnit, block.Lib, block.State} {
		if _, err := os.Lstat(p); err == nil {
			return true
		}
	}
	return false
}

func (in Install) networkRemoval() []change {
	if !in.networkInstalled() {
		return nil
	}
	stop := func(unit string) change {
		c := command("systemctl", "disable", "--now", unit)
		c.done = func() bool { _, err := os.Lstat(units + unit); return errors.Is(err, fs.ErrNotExist) }
		return c
	}
	vms := command("systemctl", "stop", app.Name+"-vm-*.service")
	vms.detail = "ends any job that still runs"
	rules := stop(block.NetUnit)
	rules.detail = "which deletes the nftables table \"" + block.Table + "\", takes back the one iptables rule,\nand turns packet forwarding off again if this program had turned it on.\nIt stays on if Docker, or another program with a network bridge, needs it by now; then the end says so"
	watcher := command("systemctl", "stop", block.WatchUnit)
	watcher.done = func() bool { _, err := os.Lstat(units + block.WatchUnit); return errors.Is(err, fs.ErrNotExist) }
	return []change{
		stop(socketName), vms, watcher, rules,
		// systemd does not do that for a unit that failed to start, and does not
		// say so if it went wrong.
		{say: "make sure that these rules are gone", do: networkDown},
		// Unmounts the drive that ./use-drive set up. What is on it stays there.
		stop(block.DriveUnit), remove(units + block.DriveUnit), remove(block.DriveRule),
		remove(units + block.NetUnit), remove(units + block.WatchUnit), remove(units + socketName), remove(units + helperName),
		command("systemctl", "daemon-reload"),
		remove(block.Lib), remove(block.State), remove(block.Run),
		leftovers(),
	}
}

// leftovers are the empty files that "ip netns" leaves behind for each VM.
func leftovers() change {
	const names = "/run/netns/" + app.Name + "*"
	find := func() []string { all, _ := filepath.Glob(names); return all }
	return change{
		say:  "delete the empty files " + names,
		done: func() bool { return len(find()) == 0 },
		do: func() (err error) {
			for _, f := range find() {
				err = errors.Join(err, os.Remove(f))
			}
			return err
		},
	}
}

// Forget deletes the program and what FetchTools downloaded.
func (in Install) Forget() error {
	return errors.Join(in.ForgetTools(), deleteFiles(in.helper(), in.Binary))
}

// ForgetTools deletes only what FetchTools downloaded, for when the program
// belongs to another installation, too.
func (in Install) ForgetTools() error {
	if err := deleteFiles(in.tools()+"/firecracker", in.tools()+"/jailer"); err != nil {
		return err
	}
	_ = os.Remove(in.tools()) // only if nothing else is in it
	_ = os.Remove(in.Paths.StateDir)
	return nil
}

func deleteFiles(files ...string) error {
	for _, f := range files {
		if err := os.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (in Install) helper() string { return in.Binary + "-root" }

// FetchTools downloads Firecracker and its jailer into the user's own folder.
// It needs no rights; the root part checks the files again.
func (in Install) FetchTools(ctx context.Context) error {
	missing := false
	for _, name := range []string{"firecracker", "jailer"} {
		if _, err := image.Tool(in.tools(), name); err != nil {
			missing = true
		}
	}
	if !missing {
		return nil
	}
	arch := map[string]string{"arm64": "aarch64", "x86_64": "x86_64"}[image.Arch()]
	if arch == "" {
		return fmt.Errorf("there is no Firecracker for %s", image.Arch())
	}
	url := fmt.Sprintf("https://github.com/firecracker-microvm/firecracker/releases/download/v%[1]s/firecracker-v%[1]s-%[2]s.tgz", firecrackerVersion, arch)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("downloading Firecracker: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("downloading Firecracker: %s", resp.Status)
	}
	if err := unpackTools(resp.Body, in.tools(), arch); err != nil {
		return fmt.Errorf("downloading Firecracker: %w", err)
	}
	for _, name := range []string{"firecracker", "jailer"} {
		if _, err := image.Tool(in.tools(), name); err != nil {
			return err
		}
	}
	return nil
}

// unpackTools takes the two programs from the release, by their file names.
func unpackTools(r io.Reader, dir, arch string) error {
	z, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	t := tar.NewReader(io.LimitReader(z, 1<<30))
	for {
		h, err := t.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name, ok := strings.CutSuffix(path.Base(h.Name), "-v"+firecrackerVersion+"-"+arch)
		if !ok || h.Typeflag != tar.TypeReg || (name != "firecracker" && name != "jailer") {
			continue
		}
		f, err := os.CreateTemp(dir, ".new-*")
		if err != nil {
			return err
		}
		_, err = io.Copy(f, t)
		if err = errors.Join(err, f.Chmod(0o755), f.Close()); err == nil {
			err = os.Rename(f.Name(), filepath.Join(dir, name))
		}
		if err != nil {
			os.Remove(f.Name())
			return err
		}
	}
}
