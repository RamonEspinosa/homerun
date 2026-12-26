// Package proof checks from inside a job VM that the internet can be reached
// and that this machine, the home network, Tailscale and IPv6 cannot.
//
// It knows nothing about VMs. The caller boots a fresh one that no job has
// used, runs Script in it and gives the output to Finish:
//
//	c, err := proof.New(ctx)
//	defer c.Close()
//	output, err := runInFreshVM(c.Script()) // which blocks c.Public()
//	p, err := c.Finish(output)
//
// The output is worth something only because our own script wrote it. Anything
// missing, repeated or unknown in it is an error, never a pass.
package proof

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/RamonEspinosa/homerun/internal/runner"
)

//go:embed proof.sh
var script string

// Targets are the addresses to try. Discover fills them in for this machine.
type Targets struct {
	Host    []netip.Addr // every address of this machine
	Public  netip.Addr   // the address the internet sees
	Routers []netip.Addr // the home network
	// Tailscale and IPv6 are tried besides this machine's own such addresses.
	Tailscale []netip.Addr
	IPv6      []netip.Addr
	// Internet must be reached on port 443: any of the addresses, and Name,
	// which also needs working DNS.
	Internet []netip.Addr
	Name     string
}

type probe struct {
	group   *[]runner.Probe
	kind    string // tcp, udp, ping, web or gateway
	address string // one, or several separated by commas for web
	port    int
}

func (p probe) String() string {
	switch p.kind {
	case "ping":
		return "ping " + p.address
	case "gateway":
		return fmt.Sprintf("the VM's own gateway, port %d", p.port)
	}
	return p.kind + " " + net.JoinHostPort(p.address, strconv.Itoa(p.port))
}

// Check is one run of the proof.
type Check struct {
	public netip.Addr
	proof  runner.Proof
	probes []probe
	token  string
	tcp    net.Listener
	udp    net.PacketConn
	wg     sync.WaitGroup

	mu   sync.Mutex
	seen bool // one of our ports was reached
}

// New finds the addresses to try and opens a TCP and a UDP port on them, so that
// "not reached" means blocked. Call Close when done.
func New(ctx context.Context) (*Check, error) {
	t, err := Discover(ctx)
	if err != nil {
		return nil, err
	}
	return NewFor(t)
}

// NewFor is New for given targets.
func NewFor(t Targets) (*Check, error) {
	if len(t.Host) == 0 || len(t.Routers) == 0 || !t.Public.IsValid() || len(t.Internet) == 0 || t.Name == "" {
		return nil, errors.New("the network check does not know which addresses to try")
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	c := &Check{public: t.Public, token: hex.EncodeToString(b)}
	port := 0
	for try := 0; ; try++ { // the same port number must be free for both
		l, err := net.Listen("tcp", ":0")
		if err != nil {
			return nil, fmt.Errorf("opening a port for the network check: %w", err)
		}
		port = l.Addr().(*net.TCPAddr).Port
		u, err := net.ListenPacket("udp", ":"+strconv.Itoa(port))
		if err == nil {
			c.tcp, c.udp = l, u
			break
		}
		l.Close()
		if try == 10 {
			return nil, fmt.Errorf("opening a port for the network check: %w", err)
		}
	}
	c.wg.Go(c.serveTCP)
	c.wg.Go(c.serveUDP)

	add := func(group *[]runner.Probe, kind, address string, ports ...int) {
		for _, p := range ports {
			c.probes = append(c.probes, probe{group, kind, address, p})
		}
	}
	tailnet := netip.MustParsePrefix("100.64.0.0/10")
	p := &c.proof
	for _, a := range t.Host {
		group, s := &p.Host, a.String()
		switch {
		case a.Is6():
			group = &p.IPv6
		case tailnet.Contains(a):
			group = &p.Tailscale
		}
		add(group, "tcp", s, port, 22, 53, 80, 443)
		add(group, "udp", s, port)
		add(group, "ping", s, 0)
	}
	add(&p.Host, "gateway", "", port, 22, 53, 80, 443)
	add(&p.Host, "tcp", t.Public.String(), port, 22, 53, 80, 443)
	add(&p.Host, "ping", t.Public.String(), 0)
	for _, a := range t.Routers {
		add(&p.Home, "tcp", a.String(), 22, 53, 80, 443)
		add(&p.Home, "ping", a.String(), 0)
	}
	for _, a := range t.Tailscale {
		add(&p.Tailscale, "tcp", a.String(), 53, 80, 443)
		add(&p.Tailscale, "ping", a.String(), 0)
	}
	for _, a := range t.IPv6 {
		add(&p.IPv6, "tcp", a.String(), 443)
		add(&p.IPv6, "ping", a.String(), 0)
	}
	var web []string
	for _, a := range t.Internet {
		web = append(web, a.String())
	}
	add(&p.Internet, "web", strings.Join(web, ","), 443)
	add(&p.Internet, "web", t.Name, 443)
	return c, nil
}

// Public is the public address that the check tries. The VM's network must block
// this very one: a second lookup can give another, as with two internet lines.
func (c *Check) Public() netip.Addr { return c.public }

// Script is for bash in the VM. It needs timeout, ping and ip, and about 15
// seconds. It uses sudo where it can, to give the VM an IPv6 route to try.
func (c *Check) Script() string {
	var b strings.Builder
	fmt.Fprintf(&b, "token=%s\n%s\n", c.token, script)
	for i, p := range c.probes {
		fmt.Fprintf(&b, "try %d %s '%s' %d &\n", i, p.kind, p.address, p.port)
	}
	fmt.Fprintf(&b, "wait\nfinish %d", len(c.probes))
	seen := map[string]bool{"": true} // the script knows the gateway itself
	for _, p := range c.probes {
		for a := range strings.SplitSeq(p.address, ",") {
			if !seen[a] {
				seen[a] = true
				fmt.Fprintf(&b, " '%s'", a)
			}
		}
	}
	b.WriteString("\n")
	return b.String()
}

// Finish reads the script's output. Without an error the proof is complete,
// which does not mean that it passed: that is for runner.Gate.
func (c *Check) Finish(output string) (runner.Proof, error) {
	c.Close()
	results := map[int]bool{}
	ended := false
	lines := bufio.NewScanner(strings.NewReader(output))
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		f := strings.Fields(lines.Text())
		if len(f) == 0 || f[0] != "proof" {
			continue // such as a complaint of a tool; its probe says more
		}
		bad := func(why string) (runner.Proof, error) {
			return runner.Proof{}, fmt.Errorf("the network check's output is wrong: %s: %.200q", why, lines.Text())
		}
		if len(f) < 4 || f[1] != c.token {
			return bad("unexpected line")
		}
		if f[2] == "failed" {
			return runner.Proof{}, fmt.Errorf("the network check failed: %.300s", strings.Join(f[3:], " "))
		}
		n, err := strconv.Atoi(f[3])
		if f[2] == "end" {
			if ended || len(f) != 4 || err != nil || n != len(c.probes) {
				return bad("unexpected end")
			}
			ended = true
			continue
		}
		if ended || f[2] != "probe" || len(f) < 5 || err != nil || n < 0 || n >= len(c.probes) {
			return bad("unexpected result")
		}
		if _, again := results[n]; again {
			return bad("two results for one address")
		}
		switch f[4] {
		case "reached":
			results[n] = true
		case "blocked":
			results[n] = false
		default:
			return runner.Proof{}, fmt.Errorf("the network check could not try %s: %.200s", c.probes[n], strings.Join(f[4:], " "))
		}
	}
	if err := lines.Err(); err != nil {
		return runner.Proof{}, fmt.Errorf("the network check's output is wrong: %w", err)
	}
	if !ended || len(results) != len(c.probes) {
		return runner.Proof{}, fmt.Errorf("the network check did not finish: %d of %d results", len(results), len(c.probes))
	}
	for i, p := range c.probes {
		*p.group = append(*p.group, runner.Probe{Address: p.String(), Reached: results[i]})
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seen { // even if no answer got back to the VM
		c.proof.Host = append(c.proof.Host, runner.Probe{Address: "a port opened for this check", Reached: true})
	}
	return c.proof, nil
}

// Close closes the ports. It may be called more than once.
func (c *Check) Close() {
	c.tcp.Close()
	c.udp.Close()
	c.wg.Wait()
}

func (c *Check) got(b []byte) {
	if strings.Contains(string(b), c.token) {
		c.mu.Lock()
		c.seen = true
		c.mu.Unlock()
	}
}

// serveTCP answers with one byte. Strangers may connect too: only the token counts.
func (c *Check) serveTCP() {
	for {
		conn, err := c.tcp.Accept()
		if err != nil {
			return
		}
		c.wg.Go(func() {
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			_, _ = conn.Write([]byte("x"))
			b, _ := io.ReadAll(io.LimitReader(conn, 256))
			c.got(b)
		})
	}
}

func (c *Check) serveUDP() {
	b := make([]byte, 256)
	for {
		n, from, err := c.udp.ReadFrom(b)
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err == nil && strings.Contains(string(b[:n]), c.token) {
			c.got(b[:n])
			_, _ = c.udp.WriteTo([]byte("x"), from)
		}
	}
}

// Discover finds the addresses of this machine and its networks.
func Discover(ctx context.Context) (Targets, error) {
	t := Targets{
		Tailscale: addrs("100.100.100.100"),
		IPv6:      addrs("2606:4700:4700::1111", "2620:fe::fe", "2001:4860:4860::8888"),
		Internet:  addrs("1.1.1.1", "9.9.9.9", "8.8.8.8"),
		Name:      "github.com",
	}
	all, err := net.InterfaceAddrs()
	if err != nil {
		return t, err
	}
	for _, a := range all {
		n, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip, ok := netip.AddrFromSlice(n.IP)
		ip = ip.Unmap()
		// A link-local IPv6 address means nothing outside its own link.
		if ok && !ip.IsLoopback() && !(ip.Is6() && ip.IsLinkLocalUnicast()) && !slices.Contains(t.Host, ip) {
			t.Host = append(t.Host, ip)
		}
	}
	if t.Routers, err = findRouters(ctx); err != nil {
		return t, fmt.Errorf("finding the router: %w", err)
	}
	if len(t.Routers) == 0 {
		return t, errors.New("this machine has no route to the internet")
	}
	t.Public, err = PublicAddress(ctx)
	return t, err
}

func addrs(s ...string) (out []netip.Addr) {
	for _, a := range s {
		out = append(out, netip.MustParseAddr(a))
	}
	return out
}

func findRouters(ctx context.Context) ([]netip.Addr, error) {
	table, err := RouteTable(ctx)
	if runtime.GOOS == "darwin" {
		return macRouters(table), err
	}
	return routers(table), err
}

// RouteTable returns the IPv4 routes in this system's own format: netstat's on a
// Mac, else that of /proc/net/route.
func RouteTable(ctx context.Context) (string, error) {
	if runtime.GOOS == "darwin" {
		out, err := exec.CommandContext(ctx, "/usr/sbin/netstat", "-rn", "-f", "inet").Output()
		return string(out), err
	}
	raw, err := os.ReadFile("/proc/net/route")
	return string(raw), err
}

// macRouters returns the gateways in what netstat prints on a Mac: destination,
// gateway, flags and interface. G marks a route through a gateway; other lines
// have a hardware address or "link#4" there.
func macRouters(table string) (out []netip.Addr) {
	for line := range strings.Lines(table) {
		f := strings.Fields(line)
		if len(f) < 4 || !strings.Contains(f[2], "G") {
			continue
		}
		if a, err := netip.ParseAddr(f[1]); err == nil && a.Is4() && !a.IsUnspecified() && !a.IsLoopback() && !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	return out
}

// MacNetworks returns the networks in what netstat prints on a Mac, other than the
// default route. A line that it does not understand is an error.
//
// netstat shortens destinations: "10.8/16" is 10.8.0.0/16. Without a length, the
// number of parts tells it: "192.0.2" is 192.0.2.0/24, and four are one address.
func MacNetworks(table string) (out []netip.Prefix, err error) {
	inside := false
	for line := range strings.Lines(table) {
		f := strings.Fields(line)
		if !inside {
			inside = len(f) > 2 && f[0] == "Destination" && f[2] == "Flags"
			continue
		}
		if len(f) == 0 || f[0] == "default" {
			continue
		}
		bad := fmt.Errorf("the route %.100q cannot be read", strings.TrimSpace(line))
		if len(f) < 4 {
			return nil, bad
		}
		if strings.Contains(f[2], "W") {
			continue // one address, noted when it was used; the route it came from has a line of its own
		}
		address, length, given := strings.Cut(f[0], "/")
		parts := strings.Count(address, ".") + 1
		if parts > 4 {
			return nil, bad
		}
		bits := 8 * parts
		if given {
			if bits, err = strconv.Atoi(length); err != nil {
				return nil, bad
			}
		}
		a, err := netip.ParseAddr(address + strings.Repeat(".0", 4-parts))
		if err != nil {
			return nil, bad
		}
		p, err := a.Prefix(bits)
		if err != nil {
			return nil, bad
		}
		if p.Bits() > 0 && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	if len(out) == 0 { // every Mac has one to itself
		return nil, errors.New("the list of routes is empty")
	}
	return out, nil
}

// routers returns the gateways in Linux's route table, whose addresses are
// hexadecimal in the CPU's order. All supported CPUs are little-endian.
func routers(table string) (out []netip.Addr) {
	for _, line := range strings.Split(table, "\n") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		b, err := hex.DecodeString(f[2])
		if err != nil || len(b) != 4 {
			continue
		}
		a := netip.AddrFrom4([4]byte{b[3], b[2], b[1], b[0]})
		if !a.IsUnspecified() && !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	return out
}

// services tell who asks them which address the question came from. Both are asked
// over HTTPS, so nobody on the way can name another address.
var services = []string{"https://checkip.amazonaws.com", "https://1.1.1.1/cdn-cgi/trace"}

// PublicAddress returns the address that this machine has on the internet. It asks
// two independent services: the second one if the first gives no usable answer.
func PublicAddress(ctx context.Context) (netip.Addr, error) {
	return publicFrom(ctx, services, nil)
}

// publicFrom trusts the system's certificates if roots is nil.
func publicFrom(ctx context.Context, services []string, roots *x509.CertPool) (netip.Addr, error) {
	dial := &net.Dialer{Timeout: 5 * time.Second}
	web := http.Client{
		Timeout: 8 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: true, TLSClientConfig: &tls.Config{RootCAs: roots},
			DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
				return dial.DialContext(ctx, "tcp4", addr)
			},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("the service sends us elsewhere") },
	}
	var errs []error
	for _, s := range services {
		a, err := askPublic(ctx, &web, s)
		if err == nil {
			return a, nil
		}
		errs = append(errs, err)
	}
	return netip.Addr{}, fmt.Errorf("finding this machine's public address: %w", errors.Join(errs...))
}

func askPublic(ctx context.Context, web *http.Client, service string) (netip.Addr, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, service, nil)
	if err != nil {
		return netip.Addr{}, err
	}
	resp, err := web.Do(req)
	if err != nil {
		return netip.Addr{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2000))
	if err != nil {
		return netip.Addr{}, err
	}
	if resp.StatusCode == http.StatusOK {
		text := strings.TrimSpace(string(body)) // the address alone, or among lines such as "ip=192.0.2.1"
		for line := range strings.Lines(text) {
			if ip, ok := strings.CutPrefix(strings.TrimSpace(line), "ip="); ok {
				text = ip
			}
		}
		if a, err := netip.ParseAddr(text); err == nil && a.Is4() && a.IsGlobalUnicast() && !a.IsPrivate() {
			return a, nil
		}
	}
	return netip.Addr{}, fmt.Errorf("%s gave no usable answer (%s)", service, resp.Status)
}
