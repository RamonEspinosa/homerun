// Package block defines the network that a job VM gets, and the firewall rules
// around it. It only produces text: internal/network/root applies it.
//
// Each VM has a network namespace of its own:
//
//	VM eth0 --- tap0 [namespace homerunN] out0 --- homerunN [the machine] --- internet
//
// The rules are applied twice, in the namespace and on the machine. Either set
// alone keeps VMs from every address in Blocked, and from this machine's addresses
// and networks as they were when the VM started. So a firewall tool that wipes the
// machine's rules opens nothing to running VMs, until those are loaded again.
package block

import (
	"fmt"
	"net/netip"
	"strings"

	"github.com/RamonEspinosa/homerun/internal/app"
)

const (
	// Table is the nftables table, in both places. Nothing else is touched in
	// nftables.
	Table = "inet " + app.Name
	// MaxSlots is how many VMs can exist at once. The real limit is the
	// machine's memory, which the job limit takes care of.
	MaxSlots = 32
	// Tap is the VM's network device, inside its namespace.
	Tap = "tap0"
	// Up is the namespace's way out.
	Up = "out0"
	// Mark is set on packets that our rules have approved. Docker and ufw drop
	// forwarded packets by default; the one rule we add there accepts this mark
	// only, so without our table it lets nothing through. The bit is not among
	// those that Tailscale (0xff0000) and Kubernetes (0xc000) use.
	Mark = "0x8000000"

	// StrictARP is set in a VM's namespace before it has a device. Nftables does not
	// see ARP there, and the kernel remembers who asks in a table that all namespaces
	// share: a VM that invents senders would fill it, and this machine would lose its
	// own network. rp_filter and arp_ignore each keep out all senders but the VM. The
	// machine's own value of arp_accept, which lets in more, would be inherited.
	StrictARP = "net.ipv4.conf.all.rp_filter=1 net.ipv4.conf.default.rp_filter=1 " +
		"net.ipv4.conf.all.arp_ignore=2 net.ipv4.conf.default.arp_ignore=2 " +
		"net.ipv4.conf.all.arp_accept=0 net.ipv4.conf.default.arp_accept=0"

	// LoadedAgain is what the root helper logs when it had to put the machine's rules
	// back while a VM ran.
	LoadedAgain = "the firewall rules for job VMs were gone or changed while a VM ran; they are loaded again"

	// maxConns is per VM. Even small machines can track 65536 in all.
	maxConns = 4096
	// newConns stops a flood from keeping the machine busy.
	newConns = "400/second burst 4000 packets"

	// uidBase is in a range that no distribution, systemd or container tool
	// hands out. The users need no entry in /etc/passwd.
	uidBase = 1_900_000_000
)

// Resolvers are the only DNS servers a VM can use: Cloudflare, Quad9, Google.
var Resolvers = []netip.Addr{
	netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("9.9.9.9"),
	netip.MustParseAddr("1.0.0.1"), netip.MustParseAddr("149.112.112.112"),
	netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("8.8.4.4"),
}

// Blocked is everything that is not the public internet. The VMs' own links
// are in 198.18.0.0/15, which home networks, Docker and Tailscale do not use.
var Blocked = []string{
	"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8",
	"168.63.129.16/32", // Azure's own services for its machines
	"169.254.0.0/16", "172.16.0.0/12",
	"192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "192.168.0.0/16", "198.18.0.0/15",
	"198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/3",
}

// Slot is one of the places for a VM, from 1 to MaxSlots.
type Slot int

// Valid must be checked for a number from outside.
func (s Slot) Valid() bool { return s >= 1 && s <= MaxSlots }

// Device is the machine's end of the link, and the namespace's name.
func (s Slot) Device() string { return fmt.Sprint(app.Name, int(s)) }

// UID is the user, and the group, that only this slot's Firecracker runs as.
func (s Slot) UID() int { return uidBase + int(s) }

func (s Slot) addr(n byte) netip.Addr { return netip.AddrFrom4([4]byte{198, 19, byte(s), n}) }

func (s Slot) Gateway() netip.Addr { return s.addr(1) } // tap0
func (s Slot) Guest() netip.Addr   { return s.addr(2) }
func (s Slot) Machine() netip.Addr { return s.addr(5) } // homerunN
func (s Slot) Inner() netip.Addr   { return s.addr(6) } // out0

// Rules are the parts of the machine's rules that depend on where it is.
type Rules struct {
	// Routes are networks that this machine has a route to, other than the
	// default one: the home network even if it has public addresses, Docker's
	// networks, VPNs. This machine's own addresses are among them, too.
	Routes []netip.Prefix
	// Public is the home's address on the internet. Routers often lead it back
	// into the home network. Zero if not known.
	Public netip.Addr
	// Guard keeps a machine that did not forward packets before from
	// forwarding any others now.
	Guard bool
	// Open leaves out the block, also for IPv6, to show that the proof then
	// fails. Only tests
	// and test/drill.sh set it.
	Open bool
}

// checks are what both places test on a VM's packet before connection tracking.
func (r Rules) checks(source string) string {
	if r.Open {
		return ""
	}
	var resolvers []string
	for _, a := range Resolvers {
		resolvers = append(resolvers, a.String())
	}
	return `		meta nfproto != ipv4 drop
		` + source + ` drop comment "forged source address"
		jump destination
		fib daddr type != unicast drop comment "this machine itself"
		meta l4proto != { tcp, udp, icmp } drop
		meta l4proto { tcp, udp } th dport { 53, 853 } ip daddr != { ` + strings.Join(resolvers, ", ") + ` } drop
`
}

const limits = `		ct state invalid drop
		ct state new add @connections { ip saddr ct count over %d } drop
		ct state new update @rate { ip saddr limit rate over %s } drop
`

// fitMTU tells both ends of a connection how large its packets may be. A VM
// believes in 1500 bytes, but some clouds and VPNs carry less (Google Cloud 1460),
// and many servers never hear that a packet of theirs was too large.
const fitMTU = `		tcp flags syn tcp option maxseg size set rt mtu
`

const sets = `	set connections {
		type ipv4_addr
		size 128
		flags dynamic
	}
	set rate {
		type ipv4_addr
		size 128
		flags dynamic
	}
`

func (r Rules) destination() string {
	if r.Open {
		return "\tchain destination {\n\t}\n"
	}
	all := append([]string(nil), Blocked...)
	for _, p := range r.Routes {
		if p.Addr().Is4() && p.Bits() > 0 {
			all = append(all, p.Masked().String())
		}
	}
	if r.Public.Is4() {
		all = append(all, r.Public.String())
	}
	return `	set blocked {
		type ipv4_addr
		flags interval
		auto-merge
		elements = { ` + strings.Join(all, ", ") + ` }
	}
	chain destination {
		ip daddr @blocked drop
	}
`
}

// replace makes loading the text atomic: there is no moment without rules.
func replace(body string) string {
	return "table " + Table + "\ndelete table " + Table + "\ntable " + Table + " {\n" + body + "}\n"
}

// Machine returns the rules for the machine itself. They run just before other
// tools' rules, and a drop here is final whatever those say.
func (r Rules) Machine() string {
	ours := `"` + app.Name + `*"`
	var links []string
	for s := Slot(1); s <= MaxSlots; s++ {
		links = append(links, fmt.Sprintf(`"%s" . %s`, s.Device(), s.Guest()))
	}
	b := sets + r.destination() + `	chain arrive {
		type filter hook prerouting priority raw; policy accept;
		iifname ` + ours + ` jump check
	}
	chain check {
` + r.checks("iifname . ip saddr != { "+strings.Join(links, ", ")+" }") + `	}
`
	if !r.Open {
		b += `	chain to-machine {
		type filter hook input priority filter - 10; policy accept;
		iifname ` + ours + ` drop
	}
	chain from-machine {
		type filter hook output priority filter - 10; policy accept;
		oifname ` + ours + ` icmp type destination-unreachable accept
		oifname ` + ours + ` drop
	}
`
	}
	b += `	chain forward {
		type filter hook forward priority filter - 10; policy accept;
		iifname ` + ours + ` goto from-vm
		oifname ` + ours + ` goto to-vm
	}
	chain from-vm {
		jump destination
` + fitMTU
	if !r.Open {
		b += `		oifname ` + ours + ` drop
		oifname "tailscale*" drop
`
	}
	b += fmt.Sprintf(limits, maxConns, newConns) + `		meta mark set meta mark or ` + Mark + ` accept
	}
	chain to-vm {
` + fitMTU + `		ct state established,related meta mark set meta mark or ` + Mark + ` accept
		drop
	}
	chain leave {
		type nat hook postrouting priority srcnat; policy accept;
		iifname ` + ours + ` masquerade
	}
`
	if r.Guard {
		b += `	chain guard {
		type filter hook forward priority filter; policy accept;
		iifname ` + ours + ` accept
		meta iifkind "bridge" accept
		ct state established,related accept
		ct status dnat accept
		drop
	}
`
	}
	return replace(b)
}

// Inner returns the rules for the VM's namespace. Nothing in the namespace
// itself may use the network, so a process that broke out of the VM cannot.
func (r Rules) Inner(s Slot) string {
	neighbours := ""
	if r.Open { // IPv6 needs them, as IPv4 needs ARP
		neighbours = "\t\tmeta l4proto ipv6-icmp accept\n"
	}
	b := sets + r.destination() + `	chain arrive {
		type filter hook prerouting priority raw; policy accept;
		iifname "` + Tap + `" jump check
	}
	chain check {
` + r.checks("ip saddr != "+s.Guest().String()) + `	}
	chain input {
		type filter hook input priority filter; policy drop;
` + neighbours + `	}
	chain output {
		type filter hook output priority filter; policy drop;
` + neighbours + `	}
	chain forward {
		type filter hook forward priority filter; policy drop;
		iifname "` + Tap + `" oifname "` + Up + `" jump from-vm
		iifname "` + Up + `" oifname "` + Tap + `" ct state established,related accept
	}
	chain from-vm {
` + fmt.Sprintf(limits, maxConns, newConns) + `		accept
	}
`
	return replace(b)
}
