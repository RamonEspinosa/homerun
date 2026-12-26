//go:build linux

package rootless

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// group is the VM's process group, or 0 when nothing of it runs.
func (n *Network) group(id string) int {
	raw, err := os.ReadFile(filepath.Join(n.place(id), "process"))
	if err != nil {
		return 0
	}
	boot, line, _ := strings.Cut(string(raw), "\n")
	now, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil || strings.TrimSpace(string(now)) != boot {
		return 0
	}
	leader, ok := parseStat(line)
	if !ok || leader.pid <= 1 {
		return 0
	}
	// The kernel does not reuse the number of a group that still has members.
	// So if a process has the number now and is not ours, our group is gone.
	if raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", leader.pid)); err == nil {
		if p, ok := parseStat(string(raw)); !ok || p.started != leader.started {
			return 0
		}
	}
	if len(members(leader.pid)) == 0 {
		return 0
	}
	return leader.pid
}

type stat struct {
	pid, group     int
	state, started string
}

// parseStat reads /proc/<pid>/stat. The program's name in it can hold anything.
func parseStat(s string) (stat, bool) {
	head, _, ok := strings.Cut(s, " (")
	i := strings.LastIndex(s, ") ")
	if !ok || i < 0 {
		return stat{}, false
	}
	f := strings.Fields(s[i+2:])
	if len(f) < 20 {
		return stat{}, false
	}
	pid, err1 := strconv.Atoi(head)
	group, err2 := strconv.Atoi(f[2])
	return stat{pid, group, f[0], f[19]}, err1 == nil && err2 == nil
}

// members returns the live processes of a group.
func members(group int) []int {
	if syscall.Kill(-group, 0) != nil {
		return nil
	}
	var out []int
	all, _ := filepath.Glob("/proc/[0-9]*/stat")
	for _, p := range all {
		raw, _ := os.ReadFile(p)
		if s, ok := parseStat(string(raw)); ok && s.group == group && s.state != "Z" {
			out = append(out, s.pid)
		}
	}
	return out
}

// MemoryUsed returns the MB a VM's processes occupy now.
func (n *Network) MemoryUsed(id string) int {
	g := n.group(id)
	if g == 0 {
		return 0
	}
	pages := 0
	for _, pid := range members(g) {
		raw, _ := os.ReadFile(fmt.Sprintf("/proc/%d/statm", pid))
		if f := strings.Fields(string(raw)); len(f) > 1 {
			n, _ := strconv.Atoi(f[1])
			pages += n
		}
	}
	return pages * os.Getpagesize() >> 20
}
