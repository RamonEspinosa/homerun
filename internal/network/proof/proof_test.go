package proof

import (
	"context"
	"crypto/x509"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/runner"
)

func sample(t *testing.T) *Check {
	c, err := NewFor(Targets{
		Host: addrs("192.168.7.2", "100.64.0.5", "2001:db8::5"), Public: netip.MustParseAddr("45.67.89.10"),
		Routers: addrs("192.168.7.1"), Tailscale: addrs("100.100.100.100"), IPv6: addrs("2606:4700:4700::1111"),
		Internet: addrs("1.1.1.1"), Name: "github.com",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

// good is the output of a VM that is blocked and has internet.
func good(c *Check) []string {
	var out []string
	for i, p := range c.probes {
		result := "blocked"
		if p.kind == "web" {
			result = "reached"
		}
		out = append(out, fmt.Sprintf("proof %s probe %d %s", c.token, i, result))
	}
	return append(out, fmt.Sprintf("proof %s end %d", c.token, len(c.probes)))
}

type fixed struct {
	runner.Backend
	p runner.Proof
}

func (f fixed) Ready(context.Context) error                        { return nil }
func (f fixed) ProveBlocked(context.Context) (runner.Proof, error) { return f.p, nil }

func gate(p runner.Proof) error { return runner.Gate(context.Background(), fixed{p: p}) }

func TestCompleteOutputPasses(t *testing.T) {
	c := sample(t)
	out := append([]string{"noise from a tool"}, good(c)...)
	p, err := c.Finish(strings.Join(out, "\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := gate(p); err != nil {
		t.Fatal(err)
	}
}

func TestAnyReachedAddressClosesTheGate(t *testing.T) {
	n := len(sample(t).probes)
	for i := range n {
		c := sample(t)
		out := good(c)
		if c.probes[i].kind == "web" {
			out[i] = strings.Replace(out[i], "reached", "blocked", 1)
		} else {
			out[i] = strings.Replace(out[i], "blocked", "reached", 1)
		}
		p, err := c.Finish(strings.Join(out, "\n"))
		if err != nil {
			t.Fatal(err)
		}
		if gate(p) == nil {
			t.Errorf("the gate opened although %q went wrong", out[i])
		}
	}
}

func TestBadOutputIsNeverAProof(t *testing.T) {
	for name, change := range map[string]func(token string, out []string) []string{
		"empty":         func(string, []string) []string { return nil },
		"no end":        func(_ string, o []string) []string { return o[:len(o)-1] },
		"only the end":  func(_ string, o []string) []string { return o[len(o)-1:] },
		"one missing":   func(_ string, o []string) []string { return o[1:] },
		"one twice":     func(_ string, o []string) []string { return append([]string{o[0]}, o...) },
		"cut in a line": func(_ string, o []string) []string { o[3] = o[3][:len(o[3])-4]; return o },
		"no result":     func(token string, o []string) []string { o[0] = "proof " + token + " probe 0"; return o },
		"tool missing":  func(token string, o []string) []string { o[0] = "proof " + token + " probe 0 error no ping"; return o },
		"unknown number": func(token string, o []string) []string {
			return append([]string{"proof " + token + " probe 999 blocked"}, o...)
		},
		"wrong count":   func(token string, o []string) []string { o[len(o)-1] = "proof " + token + " end 1"; return o },
		"two ends":      func(_ string, o []string) []string { return append(o, o[len(o)-1]) },
		"after the end": func(_ string, o []string) []string { return append(o[1:], o[0]) },
		"of another check": func(token string, o []string) []string {
			return strings.Split(strings.ReplaceAll(strings.Join(o, "\n"), token, "0123"), "\n")
		},
		"a huge line": func(_ string, o []string) []string { return append([]string{strings.Repeat("x", 2<<20)}, o...) },
	} {
		c := sample(t)
		p, err := c.Finish(strings.Join(change(c.token, good(c)), "\n"))
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
		if gate(p) == nil {
			t.Errorf("%s: the gate opened", name)
		}
	}
}

func TestMissingTargetsAreRefused(t *testing.T) {
	if _, err := NewFor(Targets{}); err == nil {
		t.Fatal("a check without targets was accepted")
	}
}

func TestScriptIsValidBash(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	cmd := exec.Command(bash, "-n")
	cmd.Stdin = strings.NewReader(sample(t).Script())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}

// Loopback stands in for an address that is not blocked. Nothing leaves this
// machine.
func TestReachableAddressIsNoticed(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	c := sample(t)
	c.probes = slices.DeleteFunc(c.probes, func(p probe) bool { return p.address != "192.168.7.2" || p.kind == "ping" })
	for i := range c.probes {
		c.probes[i].address = "127.0.0.1"
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	// The part that changes routes must not run here.
	text := strings.ReplaceAll(c.Script(), "$root ip", "true ip")
	// Loopback is inside, of course.
	text = strings.Replace(text, "\ntry ", "\noutside() { :; }\ntry ", 1)
	out, err := exec.CommandContext(ctx, "bash", "-c", text).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	p, err := c.Finish(string(out))
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	// Including the ports that nobody listens on: a refusal is an answer.
	for _, x := range p.Host {
		if !x.Reached {
			t.Errorf("not noticed: %s", x.Address)
		}
	}
	if last := p.Host[len(p.Host)-1]; !strings.Contains(last.Address, "opened for this check") {
		t.Error("the listener did not notice the visit")
	}
}

// An address that the VM has itself, or reaches over an interface of its own,
// must fail the check: neither "reached" nor "blocked" would be true. All
// commands that could change or leave this machine are replaced.
func TestTriesThatStayInsideTheVMProveNothing(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	const standIns = `
after=$(mktemp)
trap 'rm -f "$after"' EXIT
sudo() { shift; [ -z "$nosudo" ] && "$@"; }
id() { echo 1001; }
timeout() { echo x >> "$after"; return 124; }
ping() { return 1; }
sleep() { :; }
getent() { echo "140.82.112.3 STREAM"; }
ip() {
  case "$*" in
    "$missing"*) return 127 ;;
    "-4 route show default") echo "default via 10.0.0.1 dev eth0" ;;
    "-o link show") printf '1: lo: <UP>\n2: eth0: <UP>\n3: docker0: <UP>\n4: veth1@if2: <UP>\n' ;;
    "address flush dev "*) [ "$4" != "$broken" ] ;;
    "-4 neigh show "*) echo "10.0.0.1 lladdr $mac REACHABLE" ;;
    "-6 "*" replace "*) [ "$2" != "$no6" ] ;;
    "-6 route get $inside") echo "$way" ;;
    "-6 route get "*) echo "$4 ${from}via fe80::1 dev eth0 src 2001:db8:ffff::2 metric 1024 pref medium" ;;
    "-4 route get $inside") if [ -n "$late" ] && [ ! -s "$after" ]; then echo "$4 via 10.0.0.1 dev eth0"; else echo "$way"; fi ;;
    "-4 route get "*) echo "$4 via 10.0.0.1 dev eth0 src 10.0.0.2 uid 1001" ;;
  esac
}
`
	const none = "missing=none mac=06:00:00:00:00:01;"
	// The answers for IPv6 are those of the real ip. Version 6.19, in the VM,
	// leaves out the "from ::" that 6.1 prints.
	const six = "2606:4700:4700::1111"
	way6 := func(way string) string { return none + "inside=" + six + ` way="` + way + `"` }
	for name, x := range map[string]struct{ vars, problem string }{
		"all is well":            {none, ""},
		"over another interface": {none + `inside=192.168.7.2 way="192.168.7.2 dev docker0 src 172.17.0.1"`, "the way to 192.168.7.2"},
		"another one, by router": {none + `inside=192.168.7.2 way="192.168.7.2 via 172.17.0.9 dev docker0"`, "the way to 192.168.7.2"},
		"a similar interface":    {none + `inside=192.168.7.2 way="192.168.7.2 dev eth01"`, "the way to 192.168.7.2"},
		"the VM's own address":   {none + `inside=192.168.7.1 way="local 192.168.7.1 dev lo src 192.168.7.1"`, "the way to 192.168.7.1"},
		"own address, no lo":     {none + `inside=192.168.7.1 way="local 192.168.7.1 dev eth0 src 192.168.7.1"`, "the way to 192.168.7.1"},
		"unreachable":            {none + `inside=100.64.0.5 way="unreachable 100.64.0.5 dev lo"`, "the way to 100.64.0.5"},
		"no answer":              {none + `inside=100.64.0.5 way=""`, "no answer"},
		"the public address":     {none + `inside=45.67.89.10 way="local 45.67.89.10 dev lo"`, "the way to 45.67.89.10"},
		"the gateway":            {none + `inside=10.0.0.1 way="local 10.0.0.1 dev lo"`, "the way to 10.0.0.1"},
		"the internet":           {none + `inside=1.1.1.1 way="1.1.1.1 dev docker0"`, "the way to 1.1.1.1"},
		"the internet by name":   {none + `inside=140.82.112.3 way="140.82.112.3 dev docker0"`, "the way to 140.82.112.3"},
		"an address comes back":  {none + `late=1 inside=192.168.7.2 way="local 192.168.7.2 dev lo"`, "the way to 192.168.7.2"},
		"a flush that fails":     {none + "broken=veth1", "veth1 away"},
		"IPv6, older ip":         {none + `from="from :: "`, ""},
		"IPv6 stays inside":      {way6("local " + six + " dev lo table local proto kernel src " + six + " metric 0 pref medium"), "the way to " + six},
		"IPv6 inside, older ip":  {way6("local " + six + " from :: dev lo table local proto kernel src " + six + " metric 0 pref medium"), "the way to " + six},
		"IPv6, wrong hop":        {way6(six + " via fe80::9 dev eth0 src 2001:db8:ffff::2 metric 1024 pref medium"), "the way to " + six},
		"IPv6, longer hop":       {way6(six + " from :: via fe80::11 dev eth0 src 2001:db8:ffff::2 metric 1024 pref medium"), "the way to " + six},
		"IPv6, wrong device":     {way6(six + " via fe80::1 dev docker0 src 2001:db8:ffff::2 metric 1024 pref medium"), "the way to " + six},
		"IPv6, similar device":   {way6(six + " from :: via fe80::1 dev eth01 src 2001:db8:ffff::2 metric 1024 pref medium"), "the way to " + six},
		"IPv6, no hop":           {way6(six + " dev eth0 src 2001:db8:ffff::2 metric 1024 pref medium"), "the way to " + six},
		"IPv6, other address":    {way6("2620:fe::fe from :: via fe80::1 dev eth0 src 2001:db8:ffff::2"), "the way to " + six},
		"IPv6, only ends in via": {way6(six + " dev docker0 xvia fe80::1 dev eth0 src 2001:db8:ffff::2"), "the way to " + six},
		"IPv6, on a second line": {way6(six + " dev docker0\n" + six + " via fe80::1 dev eth0 src 2001:db8:ffff::2"), "the way to " + six},
		"IPv6 unreachable":       {way6("unreachable " + six + " dev lo metric 1024 error 4294967183 pref medium"), "the way to " + six},
		"IPv6, no route":         {way6("RTNETLINK answers: Network is unreachable"), "the way to " + six},
		"IPv6, no answer":        {way6(""), "no answer"},
		"IPv6 cannot be routed":  {none + "no6=route", "IPv6 route"},
		"no hardware address":    {"missing=none;", "hardware address"},
		"no sudo":                {none + "nosudo=1", "away"},
		"no ip command":          {`missing=""`, "cannot be listed"},
		"no route get":           {`mac=06:00:00:00:00:01 missing="-4 route get"`, "no answer"},
	} {
		c := sample(t)
		out, err := exec.Command("bash", "-c", x.vars+standIns+c.Script()).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v: %s", name, err, out)
		}
		_, err = c.Finish(string(out))
		if x.problem == "" && err != nil || x.problem != "" && (err == nil || !strings.Contains(err.Error(), x.problem)) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Even with a good result for every address, a wrong route at the end counts.
func TestFailureAtTheEndCounts(t *testing.T) {
	c := sample(t)
	out := good(c)
	out[len(out)-1] = "proof " + c.token + " failed the way to 192.168.7.2 does not leave the VM"
	if _, err := c.Finish(strings.Join(out, "\n")); err == nil || !strings.Contains(err.Error(), "192.168.7.2") {
		t.Error(err)
	}
}

func TestRouters(t *testing.T) {
	table := "Iface\tDestination\tGateway\tFlags\nwlan0\t00000000\t0107A8C0\t0003\nwlan0\t0007A8C0\t00000000\t0001\n"
	if got := routers(table); len(got) != 1 || got[0].String() != "192.168.7.1" {
		t.Fatal(got)
	}
}

// The format is that of macOS's netstat -rn -f inet; the lines are made up. One
// router is of the home network, one of a VPN; the VM's own bridge has none.
func TestMacRouters(t *testing.T) {
	const table = `Routing tables

Internet:
Destination        Gateway            Flags               Netif Expire
default            192.0.2.1          UGScg                 en0
default            link#22            UCSIg           bridge100      !
10.8/16            10.8.0.1           UGSc                utun4
127                127.0.0.1          UCS                   lo0
127.0.0.1          127.0.0.1          UH                    lo0
192.0.2            link#6             UCS                   en0      !
192.0.2.1          2:0:0:0:0:1        UHLWIir               en0   1182
`
	got := macRouters(table)
	if len(got) != 2 || got[0].String() != "192.0.2.1" || got[1].String() != "10.8.0.1" {
		t.Errorf("routers: %v", got)
	}
}

// The lines are made up, in the format of macOS's netstat -rn -f inet: a home
// network with public addresses, and two VPNs.
func TestMacNetworks(t *testing.T) {
	const head = "Routing tables\n\nInternet:\nDestination        Gateway            Flags               Netif Expire\n"
	const table = head + `default            192.0.2.1          UGScg                 en0
default            link#22            UCSIg           bridge100      !
10.8/16            10.8.0.1           UGSc                utun4
44                 link#18            UCS                 utun5
45.7.8/22          10.8.0.1           UGSc                utun4
45.9.1.7           10.8.0.1           UGHS                utun4
127                127.0.0.1          UCS                   lo0
127.0.0.1          127.0.0.1          UH                    lo0
169.254            link#6             UCS                   en0      !
192.0.2            link#6             UCS                   en0      !
192.0.2.1/32       link#6             UCS                   en0      !
192.0.2.1          2:0:0:0:0:1        UHLWIir               en0   1182
203.0.113.9        192.0.2.1          UGHWI                 en0
224.0.0/4          link#6             UmCS                  en0      !
255.255.255.255/32 link#6             UCS                   en0      !
`
	got, err := MacNetworks(table)
	if want := "[10.8.0.0/16 44.0.0.0/8 45.7.8.0/22 45.9.1.7/32 127.0.0.0/8 127.0.0.1/32 169.254.0.0/16 192.0.2.0/24 192.0.2.1/32 224.0.0.0/4 255.255.255.255/32]"; err != nil || fmt.Sprint(got) != want {
		t.Errorf("%v %v\nnot %s", got, err, want)
	}
	if got, err := MacNetworks(head + "0/1 10.8.0.1 UGSc utun4\n128.0/1 10.8.0.1 UGSc utun4\n"); err != nil || fmt.Sprint(got) != "[0.0.0.0/1 128.0.0.0/1]" {
		t.Errorf("a VPN that takes everything: %v %v", got, err)
	}
	for _, bad := range []string{"", "nonsense", head, head + "default 192.0.2.1 UGScg en0\n", table + "45.7/x link#1 UCS en0\n",
		table + "45.7/40 link#1 UCS en0\n", table + "45.300 link#1 UCS en0\n", table + "1.2.3.4.5 link#1 UCS en0\n", table + "45.7\n", table + "example link#1 UCS en0\n"} {
		if got, err := MacNetworks(bad); err == nil {
			t.Errorf("%.40q gave %v", strings.TrimPrefix(bad, table), got)
		}
	}
}

// Two services on this machine, with a certificate that only the test trusts.
func TestPublicAddress(t *testing.T) {
	type service struct {
		status int
		says   string
	}
	good, other := service{200, "45.67.89.10\n"}, service{200, "fl=1\nip=45.67.89.11\nts=1.5\n"}
	for name, c := range map[string]struct {
		services []service
		want     string
	}{
		"the first":                {[]service{good, other}, "45.67.89.10"},
		"the first is down":        {[]service{{503, "45.67.89.10"}, other}, "45.67.89.11"},
		"the first says nonsense":  {[]service{{200, "<html>"}, other}, "45.67.89.11"},
		"the first is private":     {[]service{{200, "192.168.1.5"}, other}, "45.67.89.11"},
		"the first has IPv6":       {[]service{{200, "2001:db8::1"}, other}, "45.67.89.11"},
		"the first sends us away":  {[]service{{302, ""}, other}, "45.67.89.11"},
		"neither has an answer":    {[]service{{200, ""}, {200, "ip=\n"}}, ""},
		"both say something wrong": {[]service{{200, "0.0.0.0"}, {200, "ip=10.0.0.1\n"}}, ""},
	} {
		roots := x509.NewCertPool()
		var urls []string
		for _, x := range c.services {
			s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if x.status == http.StatusFound {
					if r.URL.Path == "/away" {
						fmt.Fprint(w, "45.67.89.99")
						return
					}
					w.Header().Set("Location", "/away")
				}
				w.WriteHeader(x.status)
				fmt.Fprint(w, x.says)
			}))
			defer s.Close()
			roots.AddCert(s.Certificate())
			urls = append(urls, s.URL)
		}
		a, err := publicFrom(t.Context(), urls, roots)
		if c.want == "" && err == nil || c.want != "" && (err != nil || a.String() != c.want) {
			t.Errorf("%s: %v %v", name, a, err)
		}
		// Whoever stands in for the services has no certificate for it.
		if a, err := publicFrom(t.Context(), urls, x509.NewCertPool()); err == nil {
			t.Errorf("%s: believed %v without a certificate", name, a)
		}
	}
	for _, s := range services {
		if !strings.HasPrefix(s, "https://") {
			t.Errorf("%s is not asked over HTTPS", s)
		}
	}
}
