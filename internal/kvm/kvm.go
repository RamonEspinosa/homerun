// Package kvm says whether this machine can start job VMs, and what to do if not.
package kvm

import (
	"errors"
	"os"
	"slices"
	"strings"
)

// Check returns nil if the machine offers KVM. The jailer opens it as root, so
// the user needs no access.
func Check() error {
	if _, err := os.Stat("/dev/kvm"); err == nil {
		return nil
	}
	cpu, _ := os.ReadFile("/proc/cpuinfo")
	return errors.New("this machine has no /dev/kvm, which job VMs need. " + advice(string(cpu)))
}

// advice reads x86's /proc/cpuinfo. ARM's does not mention virtualization.
func advice(cpuinfo string) string {
	var flags []string
	for line := range strings.Lines(cpuinfo) {
		if name, value, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(name) == "flags" {
			flags = strings.Fields(value)
			break
		}
	}
	has := func(flag string) bool { return slices.Contains(flags, flag) }
	switch {
	case has("vmx"):
		return "Its processor can do it: run `sudo modprobe kvm_intel`. If that fails, turn on virtualization (VT-x) in the BIOS"
	case has("svm"):
		return "Its processor can do it: run `sudo modprobe kvm_amd`. If that fails, turn on virtualization (SVM) in the BIOS"
	case has("hypervisor"):
		return "It is a virtual machine without nested virtualization. Turn that on where you rent or run it, or use another type of machine"
	}
	return "Turn on virtualization in the BIOS, or use another machine"
}
