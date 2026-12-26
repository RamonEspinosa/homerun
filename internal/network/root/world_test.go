//go:build linux

package root

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/RamonEspinosa/homerun/internal/network/block"
	"github.com/RamonEspinosa/homerun/internal/network/proof"
	"github.com/RamonEspinosa/homerun/internal/runner"
)

// The real rules and the real root code run here without root: in a user,
// network and mount namespace that imitates a machine with Docker, Tailscale
// and a home network. All addresses are made up. Nothing outside is touched.
//
//	g1, g2 (VMs) --- the machine --- home (router, 192.168.77.1) --- internet
//	                  |        |
//	        docker0: container  tailscale0: tail
//
// Not covered, because they need real root: systemd, jailer and other users.

const inside = block.TestWorld

func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "jailer" {
		if err := fakeJailer(os.Args[1:]); err != nil {
			fmt.Println("fake jailer:", err)
			os.Exit(1)
		}
		return
	}
	os.Exit(m.Run())
}

func TestBlock(t *testing.T) {
	if os.Getenv(inside) != "" {
		inWorld(t)
		return
	}
	for _, tool := range []string{"nft", "ip", "iptables", "sysctl", "bash", "ping", "timeout"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Setenv("PATH", os.Getenv("PATH")+":/usr/sbin:/sbin")
			if _, err := exec.LookPath(tool); err != nil {
				t.Skipf("no %s", tool)
			}
		}
	}
	namespaced := func(name string, args ...string) *exec.Cmd {
		cmd := exec.Command(name, args...)
		cmd.Env = append(os.Environ(), inside+"=1")
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNET | syscall.CLONE_NEWNS,
			UidMappings: []syscall.SysProcIDMap{{HostID: os.Getuid(), Size: 1}},
			GidMappings: []syscall.SysProcIDMap{{HostID: os.Getgid(), Size: 1}},
			Pdeathsig:   syscall.SIGKILL,
		}
		return cmd
	}
	// Ubuntu lets the namespaces start, but denies what the test needs in them.
	if out, err := namespaced("nft", "list", "ruleset").CombinedOutput(); err != nil {
		t.Skipf("nft may not work in unprivileged namespaces here: %v: %s", err, out)
	}
	args := []string{"-test.run=^TestBlock$", "-test.timeout=8m"}
	if testing.Verbose() {
		args = append(args, "-test.v")
	}
	out, err := namespaced("/proc/self/exe", args...).CombinedOutput()
	t.Logf("%s", out)
	if err != nil {
		t.Fatal(err)
	}
}

const build = `
mount --make-rprivate /
resolv=$(readlink -f /etc/resolv.conf)
for d in /run /var/lib /usr/local/lib; do mount -t tmpfs none $d; done
mkdir -p /run/netns
# With systemd-resolved, as on Ubuntu, it is a link to a file in the /run of before.
case $resolv in /run/*) mkdir -p "$(dirname "$resolv")"; : > "$resolv" ;; esac
echo nameserver 1.1.1.1 > /run/resolv.conf
mount --bind /run/resolv.conf "$resolv"
ip link set lo up
for n in home internet tail container g1 g2; do ip netns add $n; ip -n $n link set lo up; done

ip link add wlan0 type veth peer name lan netns home
ip address add 192.168.77.2/24 dev wlan0
ip address add 45.99.0.2/24 dev wlan0
ip address add 2001:db8:77::2/64 dev wlan0 nodad
ip link set wlan0 up
ip -n home address add 192.168.77.1/24 dev lan
ip -n home address add 45.99.0.1/24 dev lan
ip -n home address add 2001:db8:77::1/64 dev lan nodad
ip -n home link set lan up
ip route add default via 192.168.77.1
ip -6 route add default via 2001:db8:77::1

ip -n home link add wan type veth peer name net netns internet
ip -n home address add 45.67.89.10/24 dev wan
ip -n home address add 2001:db8:99::10/64 dev wan nodad
ip -n home link set wan up
ip -n home route add default via 45.67.89.1
ip -n internet address add 45.67.89.1/24 dev net
ip -n internet address add 2001:db8:99::1/64 dev net nodad
ip -n internet link set net up
ip -n internet -6 route add default via 2001:db8:99::10
for a in 1.1.1.1 9.9.9.9 8.8.8.8 140.82.112.3; do ip -n internet address add $a/32 dev lo; done
ip -n internet address add 2606:4700:4700::1111/128 dev lo nodad
ip -n home -6 route add default via 2001:db8:99::1
ip netns exec home sysctl -qw net.ipv4.ip_forward=1 net.ipv6.conf.all.forwarding=1
ip netns exec home iptables -t nat -A POSTROUTING -o wan -j MASQUERADE
ip netns exec home iptables -t nat -A PREROUTING -d 45.67.89.10 -p tcp --dport 8443 -j DNAT --to 192.168.77.2:22
ip netns exec home iptables -t nat -A POSTROUTING -s 192.168.77.0/24 -d 192.168.77.0/24 -j MASQUERADE

ip link add tailscale0 type veth peer name ts netns tail
ip address add 100.90.0.1/32 dev tailscale0
ip link set tailscale0 up
ip route add 100.64.0.0/10 dev tailscale0 table 52
ip route add 44.0.0.0/24 dev tailscale0 table 52
ip rule add pref 5270 lookup 52
ip -n tail address add 100.90.0.2/10 dev ts
ip -n tail address add 100.100.100.100/32 dev ts
ip -n tail address add 44.0.0.5/32 dev ts
ip -n tail link set ts up
ip -n tail route add default via 100.90.0.1 onlink dev ts

ip link add docker0 type bridge
ip address add 172.17.0.1/16 dev docker0
ip link set docker0 up
ip link add veth0 type veth peer name eth0 netns container
ip link set veth0 master docker0 up
ip -n container address add 172.17.0.2/16 dev eth0
ip -n container link set eth0 up
ip -n container route add default via 172.17.0.1
sysctl -qw net.ipv4.ip_forward=1 net.ipv6.conf.all.forwarding=1
iptables -P FORWARD DROP
iptables -N DOCKER-USER
iptables -A FORWARD -j DOCKER-USER
iptables -A FORWARD -o docker0 -m conntrack --ctstate RELATED,ESTABLISHED,DNAT -j ACCEPT
iptables -A FORWARD -i docker0 -j ACCEPT
iptables -t nat -A PREROUTING -p tcp --dport 8080 -m addrtype --dst-type LOCAL -j DNAT --to 172.17.0.2:80
iptables -t nat -A POSTROUTING -s 172.17.0.0/16 ! -o docker0 -j MASQUERADE
nft add table inet somebody
nft add chain inet somebody else '{ type filter hook input priority 0; policy accept; }'
`

// guestDocker gives VM 1 what its own Docker would: the machine's docker0
// address.
const guestDocker = `
ip -n g1 link add docker0 type bridge
ip -n g1 address add 172.17.0.1/16 dev docker0
ip -n g1 link set docker0 up
`

func sh(t *testing.T, script string) string {
	t.Helper()
	out, err := exec.Command("sh", "-ec", script).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v: %s", strings.TrimSpace(script), err, out)
	}
	return string(out)
}

// in runs f in another network namespace. What f opens stays there.
func in(ns string, f func() error) error {
	done := make(chan error)
	go func() {
		runtime.LockOSThread() // and never unlock: the thread ends with this
		if ns != "" {
			h, err := os.Open("/run/netns/" + ns)
			if err == nil {
				err = unix.Setns(int(h.Fd()), unix.CLONE_NEWNET)
				h.Close()
			}
			if err != nil {
				done <- err
				return
			}
		}
		done <- f()
	}()
	return <-done
}

// heard counts what arrives at the servers of the world.
type heard struct {
	sync.Mutex
	at map[string]int
}

func (h *heard) add(where string) { h.Lock(); h.at[where]++; h.Unlock() }
func (h *heard) count(where string) int {
	h.Lock()
	defer h.Unlock()
	return h.at[where]
}

func (h *heard) tcp(t *testing.T, ns, address string) {
	t.Helper()
	var l net.Listener
	if err := in(ns, func() (err error) { l, err = net.Listen("tcp", address); return }); err != nil {
		t.Fatal(ns, err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			h.add(ns + " tcp")
			_, _ = c.Write([]byte("hello"))
			c.Close()
		}
	}()
}

func (h *heard) udp(t *testing.T, ns, address string) {
	t.Helper()
	var l net.PacketConn
	if err := in(ns, func() (err error) { l, err = net.ListenPacket("udp", address); return }); err != nil {
		t.Fatal(ns, err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		b := make([]byte, 2000)
		for {
			n, _, err := l.ReadFrom(b)
			if err != nil {
				return
			}
			h.add(ns + " " + string(b[:n]))
		}
	}()
}

// dns answers every question for an IPv4 address with 140.82.112.3.
func dns(t *testing.T) {
	var l net.PacketConn
	if err := in("internet", func() (err error) { l, err = net.ListenPacket("udp4", "1.1.1.1:53"); return }); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		b := make([]byte, 1500)
		for {
			n, from, err := l.ReadFrom(b)
			if err != nil {
				return
			}
			end := 12
			for end < n && b[end] != 0 {
				end += int(b[end]) + 1
			}
			end += 5
			if end > n {
				continue
			}
			r := append([]byte{b[0], b[1], 0x81, 0x80, 0, 1, 0, 0, 0, 0, 0, 0}, b[12:end]...)
			if b[end-3] == 1 { // type A
				r[7] = 1
				r = append(r, 0xc0, 12, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4, 140, 82, 112, 3)
			}
			_, _ = l.WriteTo(r, from)
		}
	}()
}

// dial connects from a namespace and reports whether anything answered.
func dial(ns, address string) bool {
	return in(ns, func() error {
		c, err := net.DialTimeout("tcp", address, 1500*time.Millisecond)
		if err == nil {
			c.Close()
		}
		if errors.Is(err, syscall.ECONNREFUSED) {
			return nil
		}
		return err
	}) == nil
}

// send sends one packet, from a chosen source address.
func send(t *testing.T, ns, from, to, text string) {
	t.Helper()
	err := in(ns, func() error {
		d := net.Dialer{}
		if from != "" {
			d.LocalAddr = &net.UDPAddr{IP: net.ParseIP(from)}
		}
		c, err := d.Dial("udp", to)
		if err != nil {
			return err
		}
		defer c.Close()
		_, err = c.Write([]byte(text))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// flood sends ARP from 60 addresses that do not exist: as questions, for tap0 and
// for the namespace's other address, and as announcements.
func flood(t *testing.T, ns string, group byte) {
	t.Helper()
	slot := ns[1] - '0'
	err := in(ns, func() error {
		dev, err := net.InterfaceByName("eth0")
		if err != nil {
			return err
		}
		const proto = unix.ETH_P_ARP>>8 | unix.ETH_P_ARP&0xff<<8
		fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW, 0)
		if err != nil {
			return err
		}
		defer unix.Close(fd)
		to := &unix.SockaddrLinklayer{Ifindex: dev.Index, Protocol: proto, Halen: 6}
		for i := range byte(60) {
			from := []byte{44, 7, group, i + 1}
			for _, target := range [][]byte{{198, 19, slot, 1}, {198, 19, slot, 6}, from} {
				for _, op := range []byte{1, 2} {
					p := slices.Concat([]byte{255, 255, 255, 255, 255, 255}, dev.HardwareAddr, []byte{8, 6, 0, 1, 8, 0, 6, 4, 0, op},
						dev.HardwareAddr, from, make([]byte, 6), target)
					if err := unix.Sendto(fd, p, 0, to); err != nil {
						return err
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
}

// fakeJailer stands in for jailer and Firecracker: it creates the sockets and
// moves packets between the VM's tap device and the namespace that is the guest.
func fakeJailer(args []string) error {
	opt := map[string]string{}
	for i := 0; i+1 < len(args) && args[i] != "--"; i += 2 {
		opt[args[i]] = args[i+1]
	}
	fmt.Println("environment:", len(os.Environ()), "variables; pid", os.Getpid())
	jail := opt["--chroot-base-dir"] + "/firecracker/" + opt["--id"] + "/root/"
	config, err := os.ReadFile(jail + "config.json")
	if err != nil {
		return err
	}
	if raw, err := os.ReadFile(jail + "cache-base.img"); err != nil || string(raw) != "base" {
		return fmt.Errorf("the base of the cache is not in the jail: %q %v", raw, err)
	}
	for _, s := range []string{"api.sock", "v.sock"} {
		if _, err := net.Listen("unix", jail+s); err != nil {
			return err
		}
	}
	tap := func(ns, name string) (fd int, err error) {
		err = in(ns, func() error {
			if fd, err = unix.Open("/dev/net/tun", unix.O_RDWR, 0); err != nil {
				return err
			}
			r, err := unix.NewIfreq(name)
			if err != nil {
				return err
			}
			r.SetUint16(unix.IFF_TAP | unix.IFF_NO_PI)
			return unix.IoctlIfreq(fd, unix.TUNSETIFF, r)
		})
		return fd, err
	}
	a, err := tap(filepath.Base(opt["--netns"]), block.Tap)
	if err != nil {
		return err
	}
	b, err := tap(string(config), "eth0")
	if err != nil {
		return err
	}
	move := func(from, to int) {
		p := make([]byte, 65536)
		for {
			n, err := unix.Read(from, p)
			if err == nil {
				_, _ = unix.Write(to, p[:n])
			} else if !errors.Is(err, unix.EIO) && !errors.Is(err, unix.EINTR) {
				return
			} else {
				time.Sleep(5 * time.Millisecond) // the device is not up yet
			}
		}
	}
	fmt.Println(strings.Repeat("noise ", 1000))
	go move(a, b)
	move(b, a)
	return nil
}

// boot starts a VM through the real code, and returns how to end it.
func boot(t *testing.T, s block.Slot) (stop func()) {
	t.Helper()
	guest, ended := launch(t, s)
	sh(t, fmt.Sprintf(`
ip -n %[1]s address add %[2]s/30 dev eth0
ip -n %[1]s link set eth0 up
ip -n %[1]s route add default via %[3]s`, guest, s.Guest(), s.Gateway()))
	return func() {
		sh(t, fmt.Sprintf("pkill -KILL -x -P %d jailer", os.Getpid())) // not those of another run of this test
		if err := <-ended; err != nil {
			t.Error(err)
		}
	}
}

// launch starts a VM whose network is not set up inside.
func launch(t *testing.T, s block.Slot) (guest string, ended chan error) {
	t.Helper()
	guest = fmt.Sprint("g", int(s))
	dir := s.Dir() + "/vm"
	if err := errors.Join(os.RemoveAll(dir), os.MkdirAll(dir, 0o755)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/config.json", []byte(guest), 0o644); err != nil {
		t.Fatal(err)
	}
	base := block.State + "/base" // one for all VMs
	if err := errors.Join(os.WriteFile(base, []byte("base"), 0o644), os.Link(base, dir+"/cache-base.img")); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(t.TempDir(), "n")
	l, err := net.ListenPacket("unixgram", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	t.Setenv("NOTIFY_SOCKET", socket)
	ended = make(chan error, 1)
	go func() { ended <- VM(s, "vm", 200) }()
	b := make([]byte, 1000)
	_ = l.SetReadDeadline(time.Now().Add(30 * time.Second))
	n, _, err := l.ReadFrom(b)
	if err != nil || string(b[:n]) != "READY=1" {
		console, _ := os.ReadFile(dir + "/console.log")
		t.Fatalf("the VM did not start: %v %s %s", err, b[:n], console)
	}
	return guest, ended
}

type fixed struct {
	runner.Backend
	p   runner.Proof
	err error
}

func (f fixed) Ready(context.Context) error                        { return nil }
func (f fixed) ProveBlocked(context.Context) (runner.Proof, error) { return f.p, f.err }

// prove runs the real proof in VM 1 and returns what the gate says to it.
func prove(t *testing.T) (runner.Proof, error) {
	t.Helper()
	all, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	targets := proof.Targets{
		Public: netip.MustParseAddr("45.67.89.10"), Routers: []netip.Addr{netip.MustParseAddr("192.168.77.1")},
		Tailscale: []netip.Addr{netip.MustParseAddr("100.90.0.2")}, IPv6: []netip.Addr{netip.MustParseAddr("2606:4700:4700::1111")},
		Internet: []netip.Addr{netip.MustParseAddr("1.1.1.1")}, Name: "github.com",
	}
	for _, a := range all {
		if ip, _ := netip.AddrFromSlice(a.(*net.IPNet).IP); !ip.Unmap().IsLoopback() && !ip.IsLinkLocalUnicast() {
			targets.Host = append(targets.Host, ip.Unmap())
		}
	}
	c, err := proof.NewFor(targets)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	out, err := exec.Command("ip", "netns", "exec", "g1", "bash", "-c", c.Script()).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	p, err := c.Finish(string(out))
	return p, runner.Gate(context.Background(), fixed{p: p, err: err})
}

func reached(probes []runner.Probe) (out []string) {
	for _, p := range probes {
		if p.Reached {
			out = append(out, p.Address)
		}
	}
	return out
}

// watched has the real watcher run when it is asked for, as systemd does, and VMs look
// for its news. kill ends it after its present look, and forbid keeps it from starting.
type watched struct {
	mu        sync.Mutex
	cancel    context.CancelFunc
	done      chan struct{}
	starts    int
	forbidden bool
}

func watching(t *testing.T) *watched {
	w := &watched{}
	oldStart, oldLook, oldWatch, oldNews := startWatch, lookEvery, watchEvery, unwatchedFor
	lookEvery, watchEvery = 100*time.Millisecond, 100*time.Millisecond
	startWatch = func() error {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.forbidden {
			return errors.New("systemd refuses")
		}
		if w.runs() {
			return nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		w.cancel, w.done = cancel, done
		w.starts++
		go func() { defer close(done); _ = Watch(ctx) }()
		return nil
	}
	t.Cleanup(func() {
		w.forbid(true)
		w.kill()
		startWatch, lookEvery, watchEvery, unwatchedFor = oldStart, oldLook, oldWatch, oldNews
	})
	return w
}

// runs needs the lock.
func (w *watched) runs() bool {
	if w.done == nil {
		return false
	}
	select {
	case <-w.done:
		return false
	default:
		return true
	}
}

func (w *watched) running() bool { w.mu.Lock(); defer w.mu.Unlock(); return w.runs() }
func (w *watched) count() int    { w.mu.Lock(); defer w.mu.Unlock(); return w.starts }
func (w *watched) forbid(f bool) { w.mu.Lock(); w.forbidden = f; w.mu.Unlock() }
func (w *watched) kill() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.done != nil {
		w.cancel()
		<-w.done
	}
}

func inWorld(t *testing.T) {
	slotUID = func(block.Slot) int { return 0 } // the only user here
	lookEvery = time.Hour                       // tests below remove rules on purpose
	startWatch = func() error { tell(whole, ""); return nil }
	sh(t, build)
	sh(t, "mkdir -p "+block.Lib+" && cp /proc/"+fmt.Sprint(os.Getpid())+"/exe "+block.Lib+"/jailer")
	if err := os.MkdirAll(block.Run, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(block.State, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(block.Public, []byte("45.67.89.10"), 0o644); err != nil {
		t.Fatal(err)
	}

	h := &heard{at: map[string]int{}}
	dns(t)
	h.tcp(t, "", ":22")
	h.tcp(t, "home", ":53")
	h.tcp(t, "home", ":80")
	h.tcp(t, "tail", ":80")
	h.tcp(t, "container", ":80")
	h.tcp(t, "internet", ":443")
	h.tcp(t, "internet", "140.82.112.3:53")
	h.tcp(t, "g2", ":80")
	for _, ns := range []string{"", "home", "tail", "container", "internet", "g2"} {
		h.udp(t, ns, ":7777")
	}
	others := func() string {
		return sh(t, "iptables -S; iptables -t nat -S; nft list table inet somebody; cat "+ipForward)
	}
	before := others()

	// What the household uses must work at every point of this test.
	household := func(t *testing.T) {
		t.Helper()
		for _, x := range [][2]string{
			{"home", "192.168.77.2:22"},   // this machine's own services
			{"home", "192.168.77.2:8080"}, // a container's published port
			{"tail", "100.90.0.1:22"},     // over Tailscale
			{"container", "1.1.1.1:443"},  // a container to the internet
			{"container", "192.168.77.1:80"},
			{"", "1.1.1.1:443"},
			{"", "100.90.0.2:80"},
		} {
			if !dial(x[0], x[1]) {
				t.Errorf("the household lost %s from %q", x[1], x[0])
			}
		}
	}
	household(t)

	t.Run("without the block the proof fails", func(t *testing.T) {
		if err := os.WriteFile(drill, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		stop := boot(t, 1)
		defer stop()
		p, err := prove(t)
		t.Logf("gate: %v", err)
		if !errors.Is(err, runner.ErrGateClosed) || len(reached(p.Internet)) != 2 {
			t.Errorf("gate: %v, internet: %v", err, p.Internet)
		}
		for name, group := range map[string][]runner.Probe{"host": p.Host, "home": p.Home, "tailscale": p.Tailscale, "IPv6": p.IPv6} {
			t.Logf("%s reached: %v", name, reached(group))
			if len(reached(group)) == 0 {
				t.Errorf("%s was not reached, so this test shows nothing", name)
			}
		}
		// test/drill.sh looks for this.
		if !slices.Contains(reached(p.IPv6), "tcp [2001:db8:77::2]:22") || !strings.Contains(err.Error(), "IPv6 (") {
			t.Errorf("IPv6: %v, reached %v", err, reached(p.IPv6))
		}
		// The guest's own Docker has the address of the machine's Docker. The
		// check must still notice that the machine's is open.
		sh(t, guestDocker)
		p, err = prove(t)
		if !errors.Is(err, runner.ErrExposed) || !slices.Contains(reached(p.Host), "tcp 172.17.0.1:22") {
			t.Errorf("behind the guest's own Docker: %v, reached %v", err, reached(p.Host))
		}
		sh(t, "ip -n g1 link delete docker0")
		if err := os.Remove(drill); err != nil {
			t.Fatal(err)
		}
	})

	stop1, stop2 := boot(t, 1), boot(t, 2)
	passes := func(t *testing.T) {
		t.Helper()
		if p, err := prove(t); err != nil {
			t.Errorf("%v\n%+v", err, p)
		}
	}
	// Each of these is open to someone in this world, as the first loop shows.
	forbidden := []string{
		"192.168.77.2:22", "45.99.0.2:22", "172.17.0.1:22", "100.90.0.1:22", "198.19.1.5:22", "198.19.1.1:22", // the machine
		"192.168.77.2:8080", "172.17.0.2:80", // a container
		"192.168.77.1:80", "45.99.0.1:80", // the home, with a private and a public address
		"45.67.89.10:80", "45.67.89.10:8443", // the home from outside
		"100.90.0.2:80", "44.0.0.5:80", // Tailscale
		"198.19.2.2:80",   // the other VM
		"140.82.112.3:53", // DNS that is not one of ours
		"[2001:db8:77::2]:22", "[2606:4700:4700::1111]:443",
	}
	blocked := func(t *testing.T) {
		t.Helper()
		var wg sync.WaitGroup
		for _, a := range forbidden {
			wg.Go(func() {
				if dial("g1", a) {
					t.Errorf("a VM reached %s", a)
				}
			})
		}
		wg.Wait()
	}

	t.Run("with the block the proof passes", func(t *testing.T) {
		for _, a := range []string{"45.99.0.1:80", "44.0.0.5:80", "45.67.89.10:80", "172.17.0.2:80", "[2606:4700:4700::1111]:443", "140.82.112.3:53"} {
			if !dial("", a) {
				t.Errorf("%s does not answer this machine, so blocking it shows nothing", a)
			}
		}
		passes(t)
		blocked(t)
		if !dial("g1", "140.82.112.3:443") || !dial("g2", "1.1.1.1:443") {
			t.Error("a VM has no internet")
		}
		household(t)
	})

	// As on Google Cloud. The other end must hear of it when the connection starts.
	t.Run("a machine whose network has small packets", func(t *testing.T) {
		var l net.Listener
		if err := in("internet", func() (err error) { l, err = net.Listen("tcp4", "1.1.1.1:444"); return }); err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		largest := func() int {
			size := make(chan int, 1)
			go func() {
				c, err := l.Accept()
				if err != nil {
					size <- -1
					return
				}
				defer c.Close()
				raw, _ := c.(*net.TCPConn).SyscallConn()
				n := -1
				_ = raw.Control(func(fd uintptr) { n, _ = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_MAXSEG) })
				size <- n
			}()
			if !dial("g1", "1.1.1.1:444") {
				t.Fatal("a VM has no internet")
			}
			return <-size
		}
		if n := largest(); n <= 1360 {
			t.Fatalf("segments of %d bytes even without a small network, so this test shows nothing", n)
		}
		sh(t, "ip link set wlan0 mtu 1400")
		defer sh(t, "ip link set wlan0 mtu 1500")
		if n := largest(); n <= 0 || n > 1360 {
			t.Errorf("the other end would send segments of %d bytes through a network with room for 1360", n)
		}
	})

	t.Run("a guest with addresses of the machine", func(t *testing.T) {
		sh(t, guestDocker)
		// As in a job, with its Docker in place: its networks open nothing.
		for _, a := range forbidden {
			if !strings.HasPrefix(a, "172.17.") && dial("g1", a) {
				t.Errorf("a VM with Docker reached %s", a)
			}
		}
		passes(t) // and is not alarmed by the guest itself
		sh(t, "ip -n g1 link delete docker0")

		// What hides a target from the check must never look like a block.
		for _, x := range [][2]string{
			{"ip -n g1 address add 192.168.77.2/32 dev lo", "ip -n g1 address delete 192.168.77.2/32 dev lo"},
			{"ip -n g1 route add blackhole 192.168.77.1", "ip -n g1 route delete blackhole 192.168.77.1"},
			{"ip -n g1 route add unreachable 100.64.0.0/10", "ip -n g1 route delete unreachable 100.64.0.0/10"},
		} {
			sh(t, x[0])
			if _, err := prove(t); err == nil {
				t.Errorf("the check passed after %q", x[0])
			} else if errors.Is(err, runner.ErrExposed) {
				t.Errorf("a false alarm after %q: %v", x[0], err)
			}
			sh(t, x[1])
		}
		passes(t)
	})

	// Unlike in the drill, IPv6 is all that is wrong with the machine's setup.
	t.Run("a hole for IPv6 is noticed", func(t *testing.T) {
		sh(t, "nft delete table inet homerun; ip netns exec homerun1 nft delete table inet homerun")
		defer func() {
			sh(t, "sysctl -qw net.ipv6.conf.homerun1.disable_ipv6=1; ip netns exec homerun1 sysctl -qw net.ipv6.conf.all.disable_ipv6=1")
			if err := NetUp(); err != nil {
				t.Fatal(err)
			}
			r, err := rules()
			if err != nil {
				t.Fatal(err)
			}
			in := linkCommands(1, r)[1]
			if _, err := run(in.stdin, in.args[0], in.args[1:]...); err != nil {
				t.Fatal(err)
			}
		}()
		sh(t, `ip netns exec homerun1 sysctl -qw net.ipv6.conf.all.disable_ipv6=0 net.ipv6.conf.tap0.disable_ipv6=0 net.ipv6.conf.out0.disable_ipv6=0 net.ipv6.conf.all.forwarding=1
sysctl -qw net.ipv6.conf.homerun1.disable_ipv6=0
ip address add 2001:db8:5::5/64 dev homerun1 nodad
ip -n homerun1 address add 2001:db8:5::6/64 dev out0 nodad
ip -n homerun1 -6 route add default via 2001:db8:5::5
ip -n homerun1 -6 route add 2001:db8:ffff::/64 dev tap0
ip -6 route add 2001:db8:ffff::/64 via 2001:db8:5::6`)
		p, err := prove(t)
		t.Logf("gate: %v; IPv6 reached: %v", err, reached(p.IPv6))
		if !slices.Contains(reached(p.IPv6), "tcp [2001:db8:77::2]:22") {
			t.Error("the check did not see that IPv6 is open")
		}
	})

	t.Run("one-way packets and forged senders", func(t *testing.T) {
		sh(t, `for a in 192.168.77.99 198.19.2.2 172.17.0.2 45.99.0.77; do ip -n g1 address add $a/32 dev eth0; done
ip -n g1 address add 2001:db8:77::99/64 dev eth0 nodad
ip -n g1 -6 route replace default dev eth0
gw=$(ip -n homerun1 -j link show tap0 | sed 's/.*"address":"\([^"]*\)".*/\1/')
ip -n g1 neigh replace 2001:db8:77::2 lladdr $gw dev eth0
ip -n g1 neigh replace 2606:4700:4700::1111 lladdr $gw dev eth0`)
		for _, to := range []string{"192.168.77.2", "192.168.77.1", "192.168.77.255", "100.90.0.2", "172.17.0.2", "198.19.2.2", "45.99.0.1", "[2001:db8:77::2]"} {
			if to != "192.168.77.255" { // broadcast needs a socket option; the rules are the same
				send(t, "g1", "", to+":7777", "stray")
			}
		}
		send(t, "g1", "2001:db8:77::99", "[2606:4700:4700::1111]:7777", "stray")
		for _, from := range []string{"192.168.77.99", "198.19.2.2", "172.17.0.2", "45.99.0.77"} {
			send(t, "g1", from, "1.1.1.1:7777", "stray")
		}
		send(t, "g1", "198.19.1.2", "1.1.1.1:7777", "honest")
		time.Sleep(500 * time.Millisecond)
		for _, ns := range []string{"", "home", "tail", "container", "internet", "g2"} {
			if n := h.count(ns + " stray"); n != 0 {
				t.Errorf("%d packets arrived in %q", n, ns)
			}
		}
		if h.count("internet honest") != 1 {
			t.Error("an honest packet did not arrive")
		}
		// Else the VM would answer itself on these from now on.
		sh(t, "for a in 192.168.77.99 198.19.2.2 172.17.0.2 45.99.0.77; do ip -n g1 address delete $a/32 dev eth0; done; ip -n g1 address delete 2001:db8:77::99/64 dev eth0")
	})

	// The kernel keeps who asked in one table for all namespaces. The numbers stay
	// far below its limit, because it is also that of the machine that tests.
	t.Run("invented senders of ARP are not remembered", func(t *testing.T) {
		set := func(all, tap string) {
			sh(t, fmt.Sprintf("ip netns exec homerun1 sysctl -qw %s; ip netns exec homerun1 sysctl -qw %s; ip -n homerun1 neigh flush all",
				all, strings.ReplaceAll(all, ".all.", "."+tap+".")))
		}
		known := func() int {
			return strings.Count(sh(t, "ip -n homerun1 -4 neigh show nud all to 44.7.0.0/16"), "lladdr")
		}
		set("net.ipv4.conf.all.rp_filter=0 net.ipv4.conf.all.arp_ignore=0 net.ipv4.conf.all.arp_accept=1", block.Tap)
		flood(t, "g1", 1)
		if n := known(); n < 50 {
			t.Errorf("only %d senders were remembered without the settings, so this test shows nothing", n)
		}
		for i, one := range []string{ // each of the two is enough
			"net.ipv4.conf.all.rp_filter=0 net.ipv4.conf.all.arp_ignore=2 net.ipv4.conf.all.arp_accept=0",
			"net.ipv4.conf.all.rp_filter=1 net.ipv4.conf.all.arp_ignore=0 net.ipv4.conf.all.arp_accept=0",
		} {
			set(one, block.Tap)
			flood(t, "g1", byte(2+i))
			if n := known(); n != 0 {
				t.Errorf("%s: %d senders are remembered", one, n)
			}
		}
		set("net.ipv4.conf.all.rp_filter=1 net.ipv4.conf.all.arp_ignore=2 net.ipv4.conf.all.arp_accept=0", block.Tap)
		// VM 2 is as the real code left it.
		flood(t, "g2", 4)
		if out := sh(t, "ip -n homerun2 -4 neigh show nud all to 44.7.0.0/16"); out != "" {
			t.Errorf("remembered:\n%s", out)
		}
		for _, want := range strings.Fields(block.StrictARP) {
			for _, dev := range []string{"all", block.Tap, block.Up} {
				key, value, _ := strings.Cut(strings.NewReplacer(".all.", "."+dev+".", ".default.", "."+dev+".").Replace(want), "=")
				if got := strings.TrimSpace(sh(t, "ip netns exec homerun2 sysctl -n "+key)); got != value {
					t.Errorf("%s is %s", key, got)
				}
			}
		}
		if !dial("g1", "1.1.1.1:443") || !dial("g2", "1.1.1.1:443") {
			t.Error("a VM has no internet")
		}
	})

	t.Run("each set of rules is enough", func(t *testing.T) {
		sh(t, "nft delete table inet homerun; iptables -P FORWARD ACCEPT")
		// Without the machine's rules, nothing gives a VM's packets another sender. So
		// that an answer finds its way back, whatever a VM may reach:
		sh(t, "iptables -t nat -A POSTROUTING -s 198.19.0.0/16 -j MASQUERADE")
		blocked(t)
		if !dial("g1", "1.1.1.1:443") {
			t.Error("a VM has no internet, so this test shows nothing")
		}
		passes(t)
		sh(t, "iptables -t nat -D POSTROUTING -s 198.19.0.0/16 -j MASQUERADE")
		sh(t, "iptables -P FORWARD DROP")
		if dial("g1", "1.1.1.1:443") {
			t.Error("without our table, Docker's rules let a VM through")
		}
		if err := NetUp(); err != nil {
			t.Fatal(err)
		}
		passes(t) // a running VM is back without a restart
		sh(t, "ip netns exec homerun1 nft delete table inet homerun")
		// Now the empty namespace itself refuses connections. It is not the
		// machine, but the proof does not accept that either.
		forbidden = slices.DeleteFunc(forbidden, func(a string) bool { return a == "198.19.1.1:22" })
		blocked(t)
		if _, err := prove(t); err == nil || !strings.Contains(err.Error(), "own gateway") {
			t.Errorf("gate: %v", err)
		}
	})

	t.Run("one VM cannot use up the connections", func(t *testing.T) {
		err := in("g2", func() error {
			for range 9000 {
				c, err := net.Dial("udp", "1.1.1.1:7777")
				if err != nil {
					return err
				}
				_, _ = c.Write([]byte("flood"))
				c.Close()
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		// Each has its own source port, give or take a reuse.
		if n := h.count("internet flood"); n < 1000 || n > 5000 {
			t.Errorf("%d of 9000 connections got through", n)
		} else {
			t.Logf("%d of 9000 connections got through", n)
		}
		if n := strings.TrimSpace(sh(t, "cat /proc/sys/net/netfilter/nf_conntrack_count")); len(n) > 4 {
			t.Errorf("the machine tracks %s connections", n)
		}
		household(t)
		if !dial("g1", "1.1.1.1:443") {
			t.Error("the other VM lost its internet")
		}
	})

	t.Run("a VM leaves nothing behind", func(t *testing.T) {
		stop1()
		_ = stop2 // ended by the same signal
		dir := block.Slot(1).Dir() + "/vm"
		console, err := os.ReadFile(dir + "/console.log")
		if err != nil || len(console) != 200 {
			t.Errorf("console.log has %d bytes, %v", len(console), err)
		}
		if !strings.HasPrefix(string(console), "environment: 0 variables; pid 1\n") {
			t.Errorf("the VM's process got too much: %.80q", console)
		}
		if _, err := os.Stat(dir + "/config.json"); err != nil {
			t.Errorf("the caller's file is gone: %v", err)
		}
		if exists(block.State + "/jail/firecracker/homerun1") {
			t.Error("the jail is still there")
		}
		base := block.State + "/base"
		info, err := os.Stat(base)
		if raw, _ := os.ReadFile(base); err != nil || string(raw) != "base" || info.Mode() != 0o644 || info.Sys().(*syscall.Stat_t).Nlink != 3 {
			t.Errorf("the shared base changed: %q %v %v", raw, info, err)
		}
	})

	t.Run("a VM ends before the disk is full", func(t *testing.T) {
		oldFree, oldEvery := freeDisk, lookEvery
		defer func() { freeDisk, lookEvery = oldFree, oldEvery }()
		var free atomic.Uint64
		free.Store(keepDisk)
		freeDisk = func(*os.File) (uint64, error) { return free.Load(), nil }
		lookEvery = 50 * time.Millisecond
		_, ended := launch(t, 1)
		select {
		case err := <-ended:
			t.Fatal("it ended with enough disk:", err)
		case <-time.After(300 * time.Millisecond):
		}
		free.Store(keepDisk - 1)
		select {
		case err := <-ended:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("it still runs")
		}
		if err := VM(1, "vm", 200); err == nil || !strings.Contains(err.Error(), "nearly full") {
			t.Errorf("a VM started on a full disk: %v", err)
		}
	})

	// await gives the look at the rules some time.
	await := func(t *testing.T, what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(15 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s did not happen", what)
			}
		}
	}
	whole := func() bool {
		unlock, err := lock()
		if err != nil {
			return false
		}
		defer unlock()
		ok, err := intact()
		return ok && err == nil
	}

	t.Run("rules that another program removes are loaded again", func(t *testing.T) {
		watching(t)
		stop := boot(t, 1)
		defer stop()
		// The last one is a part of it.
		for _, how := range []string{"delete table inet homerun", "flush table inet homerun", "flush set inet homerun blocked", "delete rule inet homerun to-machine handle $(nft -a list chain inet homerun to-machine | sed -n 's/.*drop # handle //p')"} {
			sh(t, "nft "+how)
			await(t, "loading after "+how, whole)
			blocked(t)
			household(t)
		}
		passes(t)
		sh(t, "iptables -F DOCKER-USER") // as when Docker starts again after a flush
		await(t, "our rule for Docker", func() bool { return strings.Contains(sh(t, "iptables -S DOCKER-USER"), block.Mark) })
		if out := sh(t, "cat "+ipForward); strings.TrimSpace(out) != "1" {
			t.Errorf("a machine that forwarded before has ip_forward %s", out)
		}
	})

	t.Run("a damaged public address does not keep the block from loading", func(t *testing.T) {
		if err := os.WriteFile(block.Public, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := NetUp(); err != nil {
			t.Fatal(err)
		}
		if exists(block.Public) {
			t.Error("the service cannot see that the address is missing")
		}
		if err := writePublic(netip.MustParseAddr("45.67.89.10")); err != nil {
			t.Fatal(err)
		}
		if err := NetUp(); err != nil {
			t.Fatal(err)
		}
		if out := sh(t, "nft list set inet homerun blocked"); !strings.Contains(out, "45.67.89.10") {
			t.Error(out)
		}
	})

	t.Run("Docker restarts, or comes later", func(t *testing.T) {
		// Docker keeps what is in DOCKER-USER and puts its own rules back.
		sh(t, `iptables -D FORWARD -j DOCKER-USER; iptables -N DOCKER-USER 2>/dev/null || true; iptables -I FORWARD -j DOCKER-USER`)
		if err := NetUp(); err != nil {
			t.Fatal(err)
		}
		household(t)
		// Without the chain, our rule goes elsewhere. Both must be found again.
		sh(t, "iptables -D FORWARD -j DOCKER-USER; iptables -F DOCKER-USER; iptables -X DOCKER-USER")
		if err := NetUp(); err != nil {
			t.Fatal(err)
		}
		sh(t, "iptables -N DOCKER-USER; iptables -I FORWARD -j DOCKER-USER")
		if err := NetUp(); err != nil {
			t.Fatal(err)
		}
		if n := strings.Count(sh(t, "iptables -S"), block.Mark+"/"); n != 2 {
			t.Errorf("%d rules of ours instead of 2", n)
		}
		if err := NetDown(); err != nil {
			t.Fatal(err)
		}
		if after := others(); after != before {
			t.Errorf("before:\n%s\nafter:\n%s", before, after)
		}
		if err := NetUp(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("removal leaves the rules of others as they were", func(t *testing.T) {
		if during := others(); !strings.Contains(during, "-A DOCKER-USER") || strings.Count(during, block.Mark) != 2 {
			t.Errorf("expected exactly one rule in DOCKER-USER:\n%s", during)
		}
		for range 2 {
			if err := NetDown(); err != nil {
				t.Fatal(err)
			}
		}
		if after := others(); after != before {
			t.Errorf("before:\n%s\nafter:\n%s", before, after)
		}
		if out := sh(t, "nft list tables"); strings.Contains(out, "homerun") {
			t.Error(out)
		}
		household(t)
	})

	// A rented machine can only be reached over SSH, so nothing may cut that.
	t.Run("an open connection to the machine survives all changes", func(t *testing.T) {
		var l net.Listener
		if err := in("", func() (err error) { l, err = net.Listen("tcp4", "192.168.77.2:2222"); return }); err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		go func() {
			c, err := l.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			_, _ = io.Copy(c, c)
		}()
		var c net.Conn
		if err := in("home", func() (err error) {
			c, err = net.DialTimeout("tcp", "192.168.77.2:2222", 3*time.Second)
			return
		}); err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		// Without forwarding of its own, the machine also gets the guard.
		sh(t, "sysctl -qw net.ipv4.ip_forward=0")
		defer sh(t, "sysctl -qw net.ipv4.ip_forward=1")
		for _, x := range []struct {
			name string
			do   func() error
		}{{"before", func() error { return nil }}, {"loading", NetUp}, {"loading again", NetUp}, {"removing", NetDown}} {
			if err := x.do(); err != nil {
				t.Fatal(err)
			}
			_ = c.SetDeadline(time.Now().Add(3 * time.Second))
			b := make([]byte, 1)
			if _, err := c.Write([]byte("x")); err != nil {
				t.Fatalf("%s: %v", x.name, err)
			}
			if _, err := io.ReadFull(c, b); err != nil {
				t.Fatalf("%s: %v", x.name, err)
			}
			if !dial("home", "192.168.77.2:22") {
				t.Errorf("%s: no new connection to the machine", x.name)
			}
		}
	})

	t.Run("a machine that did not forward still does not", func(t *testing.T) {
		sh(t, `iptables -P FORWARD ACCEPT; iptables -F; iptables -X; sysctl -qw net.ipv4.ip_forward=0
sysctl -qw net.ipv4.conf.all.accept_redirects=0
ip -n home route add 100.90.0.2 via 192.168.77.2`)
		state := func() string { return strings.Join(strings.Fields(sh(t, "cat "+ipForward+" "+redirects)), " ") }
		through := func() bool { return dial("home", "100.90.0.2:80") }
		without := func(when string) {
			t.Helper()
			if got := state(); got != "0 0" || exists(forwarding) {
				t.Errorf("%s: forwarding and redirects are %s, note %v", when, got, exists(forwarding))
			}
			if through() {
				t.Errorf("%s: the home network reaches Tailscale through this machine", when)
			}
		}
		for s := range block.Slot(2) { // of the tests before; systemd does this for each VM
			if err := VMEnded(s + 1); err != nil {
				t.Fatal(err)
			}
			if s == 1 {
				without("loaded, without a VM")
			}
		}

		stop1, stop2 := boot(t, 1), boot(t, 2)
		for range 2 {
			if through() {
				t.Error("the home network reaches Tailscale through this machine now")
			}
			passes(t)
			if err := NetUp(); err != nil { // as for a new public address
				t.Fatal(err)
			}
		}
		sh(t, "nft delete chain inet homerun guard")
		if !through() {
			t.Error("this test shows nothing: there is no way through even without the guard")
		}
		if err := NetUp(); err != nil {
			t.Fatal(err)
		}
		household(t)
		_, _ = stop1, stop2
		sh(t, fmt.Sprintf("pkill -KILL -x -P %d jailer", os.Getpid()))
		await(t, "the end of both VMs", func() bool {
			return !exists(block.State+"/jail/firecracker/homerun1") && !exists(block.State+"/jail/firecracker/homerun2")
		})
		if err := VMEnded(1); err != nil {
			t.Fatal(err)
		}
		if got := state(); got != "1 0" { // the device of VM 2 is still there
			t.Errorf("forwarding stopped before the last VM ended: %s", got)
		}
		if err := VMEnded(2); err != nil {
			t.Fatal(err)
		}
		without("after the last VM")

		// A whole flush, as by the settings that come with nftables.
		w := watching(t)
		stop := boot(t, 1)
		sh(t, "nft flush ruleset")
		await(t, "loading after a flush", whole)
		if through() {
			t.Error("the home network reaches Tailscale through this machine after a flush")
		}
		passes(t)
		stop()
		if err := VMEnded(1); err != nil {
			t.Fatal(err)
		}
		await(t, "the end of the watcher", func() bool { return !w.running() })
		sh(t, "nft flush ruleset")
		without("after a flush without a VM")

		// Another program with a bridge came meanwhile and relies on it.
		stop = boot(t, 1)
		sh(t, "ip link add virbr7 type bridge")
		stop()
		if err := VMEnded(1); err != nil {
			t.Fatal(err)
		}
		if got := state(); got != "1 0" {
			t.Errorf("a program that came later lost its forwarding: %s", got)
		}
		// While it is on, somebody looks after the guard, also without a VM.
		sh(t, "nft delete table inet homerun")
		await(t, "loading without a VM", whole)
		sh(t, "ip link delete virbr7")
		await(t, "the end of the watcher", func() bool { return !w.running() })
		without("after that program left")

		// From here on nft, ip and iptables fail as the files next to them say.
		tools, path := t.TempDir(), os.Getenv("PATH")
		for _, name := range []string{"nft", "ip", "iptables"} {
			real, err := exec.LookPath(name)
			if err != nil {
				t.Fatal(err)
			}
			script := fmt.Sprintf("#!/bin/sh\ncase \"$*\" in $(cat %s/%s.fails 2>/dev/null || echo none)) exit 1 ;; esac\n[ ! -e %s/%s.slow ] || exec sleep 7\nexec %s \"$@\"\n", tools, name, tools, name, real)
			if err := os.WriteFile(tools+"/"+name, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("PATH", tools+":"+path)
		fails := func(name, what string) {
			t.Helper()
			if err := os.WriteFile(tools+"/"+name+".new", []byte(what), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(tools+"/"+name+".new", tools+"/"+name+".fails"); err != nil {
				t.Fatal(err)
			}
		}
		// A failure that passes ends nothing, and all of it is repaired.
		sh(t, "sysctl -qw net.ipv4.conf.docker0.forwarding=1") // some forward only there
		guest, ended := launch(t, 1)
		_ = guest
		goesOn := func(when string) {
			t.Helper()
			await(t, "repair "+when, whole)
			if got := state(); got != "1 0" || !exists(block.Ready) {
				t.Errorf("%s: %s, ready %v", when, got, exists(block.Ready))
			}
			select {
			case err := <-ended:
				t.Fatalf("%s: the VM ended: %v", when, err)
			default:
			}
		}
		fails("nft", "*")
		time.Sleep(time.Second)
		if got := state(); got != "1 0" || !exists(block.Ready) {
			t.Errorf("nft did not work, and the block was taken for gone: %s", got)
		}
		fails("nft", "none")
		goesOn("after nft did not work")
		// One failed load, and then its cause is gone.
		fails("ip", "*route*")
		sh(t, "nft delete table inet homerun")
		await(t, "a failed load", func() bool { return !exists(block.Ready) })
		fails("ip", "none")
		goesOn("after a load that failed")
		if err := os.Remove(block.Ready); err != nil { // as after one that failed at its end
			t.Fatal(err)
		}
		goesOn("after a load that stopped half-way")

		// A slow nft is no reason to load anything, and others can go on meanwhile.
		was := stamp()
		if err := os.WriteFile(tools+"/nft.slow", nil, 0o644); err != nil {
			t.Fatal(err)
		}
		for end := time.Now().Add(7 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			unlock := tryLock()
			if unlock == nil {
				t.Fatal("the watcher keeps the lock while nft is slow")
			}
			unlock()
		}
		if err := os.Remove(tools + "/nft.slow"); err != nil {
			t.Fatal(err)
		}
		goesOn("after nft was slow")
		if stamp() != was {
			t.Error("the rules were loaded again because nft was slow")
		}

		// Rules that cannot be loaded: nothing may go on without them.
		fails("nft", "-f*")
		sh(t, "nft delete table inet homerun")
		end := func(reason string) {
			t.Helper()
			select {
			case err := <-ended:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("the VM still runs")
			}
			if why, _ := os.ReadFile(block.Slot(1).Dir() + "/vm/ended"); !strings.Contains(string(why), reason) {
				t.Errorf("the reason: %q", why)
			}
		}
		end("network block was gone")
		if exists(block.Ready) {
			t.Error("the service would take the block for intact")
		}
		if got := state(); got != "0 0" || through() {
			t.Errorf("forwarding goes on without the rules: %s", got)
		}
		// Without a VM, it is tried until it works. Nobody else would: no VM starts.
		time.Sleep(time.Second)
		if exists(block.Ready) {
			t.Error("a VM could start without the rules")
		}
		fails("nft", "none")
		await(t, "loading by itself", whole)

		// The last VM ends while the rules cannot be loaded.
		fails("ip", "*route*")
		if err := VMEnded(1); err == nil {
			t.Error("a failure was not reported")
		}
		without("a failure after the last VM")
		if got := strings.TrimSpace(sh(t, "sysctl -n net.ipv4.conf.docker0.forwarding")); got != "1" {
			t.Errorf("an interface that forwarded before has %s", got)
		}
		fails("ip", "none")
		await(t, "loading by itself after the last VM", whole)

		// The last VM ends, and it is not known whether Docker needs the forwarding.
		stop = boot(t, 1)
		stop()
		fails("iptables", "*-S*")
		if err := VMEnded(1); err == nil || !exists(block.Ready) {
			t.Errorf("a failure of iptables: %v, ready %v", err, exists(block.Ready))
		}
		if through() {
			t.Error("forwarding goes on without the guard")
		}
		fails("iptables", "none")
		await(t, "the end of the watcher", func() bool { return !w.running() })
		without("after iptables worked again")

		// A dead watcher is started again.
		unwatchedFor = 3 * time.Second
		_, ended = launch(t, 1)
		w.kill()
		starts := w.count()
		await(t, "a new watcher", func() bool { return w.count() > starts })
		goesOn("after the watcher died")
		// Nobody can tell for too long.
		fails("nft", "*")
		end("nobody could see")
		fails("nft", "none")
		if err := VMEnded(1); err != nil {
			t.Fatal(err)
		}
		await(t, "the end of the watcher", func() bool { return !w.running() })
		without("after that VM")

		// No watcher, no VM.
		w.forbid(true)
		if err := VM(1, "vm", 200); err == nil || !strings.Contains(err.Error(), "nobody would look after") {
			t.Errorf("a VM without a watcher: %v", err)
		}
		// Nor with one that starts, but never says anything.
		oldFirst, oldStart := firstNews, startWatch
		firstNews, startWatch = time.Second, func() error { return nil }
		time.Sleep(4 * watchEvery)
		if err := errors.Join(os.RemoveAll(block.Slot(1).Dir()+"/vm/console.log"), VM(1, "vm", 200)); err == nil || !strings.Contains(err.Error(), "nobody looks after") {
			t.Errorf("a VM with a dead watcher: %v", err)
		}
		firstNews, startWatch = oldFirst, oldStart
		if err := VMEnded(1); err != nil {
			t.Fatal(err)
		}

		// The note of an older helper is empty, and a crash can leave half of one. The
		// bridge docker0 was there before.
		for _, note := range []string{"", `{"Redirects":"0","Bri`} {
			if err := NetUp(); err != nil {
				t.Fatal(err)
			}
			sh(t, "sysctl -qw net.ipv4.ip_forward=1") // which also turns redirects off
			if err := os.WriteFile(forwarding, []byte(note), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := NetUp(); err != nil {
				t.Fatal(err)
			}
			if err := NetDown(); err != nil {
				t.Fatal(err)
			}
			without(fmt.Sprintf("after the removal with the note %q", note))
			if exists(stays) {
				t.Error("the end would say that forwarding stays on")
			}
		}

		// Forwarding stays on for others, and the end says so.
		if err := noteForwarding(); err != nil {
			t.Fatal(err)
		}
		sh(t, "sysctl -qw net.ipv4.ip_forward=1; ip link add virbr7 type bridge")
		if err := NetDown(); err != nil {
			t.Fatal(err)
		}
		if got := state(); got != "1 0" || !exists(stays) {
			t.Errorf("forwarding for others after the removal: %s, said %v", got, exists(stays))
		}
		// Also if an earlier try could not see that, and turned it off.
		if err := errors.Join(os.Remove(stays), noteForwarding(), os.WriteFile(ipForward, []byte("0"), 0o644)); err != nil {
			t.Fatal(err)
		}
		sh(t, "ip link add virbr8 type bridge; sysctl -qw net.ipv4.conf.all.accept_redirects=0")
		if err := NetDown(); err != nil {
			t.Fatal(err)
		}
		if got := state(); got != "1 0" || !exists(stays) {
			t.Errorf("forwarding for others after a second removal: %s, said %v", got, exists(stays))
		}
		sh(t, "ip link delete virbr7; ip link delete virbr8; sysctl -qw net.ipv4.ip_forward=0 net.ipv4.conf.all.accept_redirects=0")
		if err := errors.Join(NetUp(), NetDown()); err != nil {
			t.Fatal(err)
		}
		without("after the removal")
	})
}
