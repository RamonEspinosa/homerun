package config

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"

	"github.com/RamonEspinosa/homerun/internal/network/block"
)

// reserveMB is memory kept for the machine itself and whatever else it runs.
const reserveMB = 2048

// mostJobs is what the network has places for. One place is for the VM that waits
// for the next job, and one for the network check. More jobs than that would be
// taken from GitHub and then fail.
const mostJobs = block.MaxSlots - 2

// Hardware is what the automatic job limit is derived from.
type Hardware struct {
	CPUs     int
	MemoryMB int
}

func (h Hardware) String() string {
	return fmt.Sprintf("%d CPU cores, %.1f GB memory", h.CPUs, float64(h.MemoryMB)/1024)
}

// JobLimit is the number of jobs this machine runs at once, over all repos.
func (s Settings) JobLimit(h Hardware) int {
	if s.MaxJobs > 0 {
		return min(s.MaxJobs, mostJobs)
	}
	// With several sizes this is only the most there can be; the dispatcher adds up
	// what the jobs at hand take.
	cpus, memoryMB := s.JobCPUs, s.JobMemoryMB
	for _, size := range s.Sizes {
		cpus, memoryMB = min(cpus, size.CPUs), min(memoryMB, size.MemoryMB)
	}
	return max(1, min(h.CPUs/cpus, (h.MemoryMB-reserveMB)/memoryMB, mostJobs))
}

// Capped says so when max_jobs asks for more than JobLimit allows; else it is empty.
func (s Settings) Capped() string {
	if s.MaxJobs <= mostJobs {
		return ""
	}
	return fmt.Sprintf("max_jobs is %d, but homerun runs at most %d jobs at once", s.MaxJobs, mostJobs)
}

// Fits reports whether this machine has what one job is to get by the setting key.
// It is for new values only: a settings file that asks for more still loads.
func (s Settings) Fits(h Hardware, key string) error {
	switch {
	case key == "job_cpus" && s.JobCPUs > h.CPUs:
		return fmt.Errorf("job_cpus cannot be %d: this machine has %d CPU cores", s.JobCPUs, h.CPUs)
	case key == "job_memory_mb" && s.JobMemoryMB > h.MemoryMB:
		return fmt.Errorf("job_memory_mb cannot be %d: this machine has %d MB", s.JobMemoryMB, h.MemoryMB)
	}
	return nil
}

// Uncached says so when the way of finding jobs makes the cache setting useless;
// else it is empty.
func (s Settings) Uncached() string {
	if s.Dispatch != DispatchPolling || !s.Caches() {
		return ""
	}
	return "with dispatch polling, jobs start without a cache and leave none"
}

func DetectHardware() (Hardware, error) {
	h := Hardware{CPUs: runtime.NumCPU()}
	var err error
	if runtime.GOOS == "darwin" {
		var out []byte
		if out, err = exec.Command("/usr/sbin/sysctl", "-n", "hw.memsize").Output(); err == nil {
			var n int64
			n, err = strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
			h.MemoryMB = int(n >> 20)
		}
	} else {
		var raw []byte
		if raw, err = os.ReadFile("/proc/meminfo"); err == nil {
			h.MemoryMB, err = parseMeminfo(string(raw))
		}
	}
	if err != nil {
		return h, fmt.Errorf("cannot read this machine's memory size: %w", err)
	}
	return h, nil
}

func parseMeminfo(s string) (int, error) {
	for line := range strings.Lines(s) {
		if f := strings.Fields(line); len(f) >= 2 && f[0] == "MemTotal:" {
			kb, err := strconv.Atoi(f[1])
			return kb / 1024, err
		}
	}
	return 0, errors.New("no MemTotal in /proc/meminfo")
}
