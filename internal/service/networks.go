package service

import (
	"context"
	"net"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/network/proof"
)

// link is one IPv4 address of this machine, with its interface.
type link struct{ name, address string }

// networks describes the networks this machine is in.
func networks() string {
	var links []link
	all, _ := net.Interfaces()
	for _, i := range all {
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil {
				links = append(links, link{i.Name, n.String()})
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	routes, _ := proof.RouteTable(ctx)
	return describe(runtime.GOOS == "darwin", links, routes)
}

// describe names the addresses and default routes, in a text that is the same
// until one of them changes. This machine's own links to job VMs do not count.
func describe(mac bool, links []link, routes string) string {
	var out []string
	for _, l := range links {
		if !toVMs(mac, l.name) {
			out = append(out, l.name+" "+l.address)
		}
	}
	for line := range strings.Lines(routes) {
		f := strings.Fields(line)
		switch {
		case mac && len(f) > 3 && f[0] == "default" && !toVMs(mac, f[3]):
			// Destination, gateway, flags, interface.
			out = append(out, strings.Join([]string{f[3], f[0], f[1]}, " "))
		case !mac && len(f) > 2 && f[1] == "00000000" && !toVMs(mac, f[0]):
			// Interface, destination, gateway: a default route has destination 0.
			out = append(out, strings.Join(f[:3], " "))
		}
	}
	slices.Sort(out)
	return strings.Join(out, "\n")
}

// toVMs reports whether an interface leads only to VMs. On a Mac, macOS makes
// one for each network of VMs and removes it with the last VM. It numbers them
// from bridge100 on; bridge0 and the next ones are the user's.
func toVMs(mac bool, name string) bool {
	if !mac {
		return strings.HasPrefix(name, app.Name)
	}
	number, ok := strings.CutPrefix(name, "bridge")
	n, err := strconv.Atoi(number)
	return ok && err == nil && n >= 100
}
