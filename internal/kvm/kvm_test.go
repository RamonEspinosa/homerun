package kvm

import (
	"strings"
	"testing"
)

func TestAdvice(t *testing.T) {
	for cpuinfo, want := range map[string]string{
		"processor\t: 0\nflags\t\t: fpu vmx sse2\nvmx flags\t: ept\n": "modprobe kvm_intel",
		"flags\t\t: fpu svm hypervisor\n":                             "modprobe kvm_amd",
		"flags\t\t: fpu sse2 hypervisor\n":                            "nested virtualization",
		"flags\t\t: fpu sse2 svm_lock\n":                              "BIOS",
		"processor\t: 0\nFeatures\t: fp asimd\n":                      "another machine",
		"":                                                            "another machine",
	} {
		if got := advice(cpuinfo); !strings.Contains(got, want) {
			t.Errorf("%q: %s", cpuinfo, got)
		}
	}
}
