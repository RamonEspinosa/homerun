package config

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// Size is what jobs with a label of their own get. Such jobs are a pool, named like
// the size.
type Size struct {
	CPUs     int `json:"cpus"`
	MemoryMB int `json:"memory_mb"`
}

func (s Size) String() string {
	return fmt.Sprintf("%d CPUs, %d MB", s.CPUs, s.MemoryMB)
}

// Letters only: names with a dash could not be told apart in runner names, and one
// with digits could be the ID of another machine.
var sizeRE = regexp.MustCompile(`^[a-z]{1,16}$`)

// reserved would be mistaken for other kinds of jobs.
var reserved = []string{PoolMacOS, "linux"}

// SizeNames lists the sizes besides the usual one.
func (s Settings) SizeNames() []string { return slices.Sorted(maps.Keys(s.Sizes)) }

// SetSize adds or changes a size.
func (s *Settings) SetSize(name string, size Size) error {
	next := *s
	if next.Sizes = maps.Clone(s.Sizes); next.Sizes == nil {
		next.Sizes = map[string]Size{}
	}
	next.Sizes[name] = size
	if err := next.Validate(); err != nil {
		return err
	}
	*s = next
	return nil
}

// RemoveSize reports false when there is no such size.
func (s *Settings) RemoveSize(name string) bool {
	if _, ok := s.Sizes[name]; !ok {
		return false
	}
	s.Sizes = maps.Clone(s.Sizes)
	delete(s.Sizes, name)
	return true
}

func (s Settings) validateSizes() error {
	if len(s.Sizes) > 0 && s.Mac != nil {
		return errors.New("a Mac has no job sizes yet")
	}
	for _, name := range s.SizeNames() {
		size := s.Sizes[name]
		switch {
		case !sizeRE.MatchString(name) || slices.Contains(reserved, name) || name == s.Machine:
			return fmt.Errorf("%q cannot name a size; use 1 to 16 lowercase letters, such as large", name)
		case !labelRE.MatchString(s.PoolLabel(name)):
			return fmt.Errorf("the label %s is too long", s.PoolLabel(name))
		case hostedRE.MatchString(s.PoolLabel(name)):
			return fmt.Errorf("the label %s is used by GitHub's own runners; pick another name", s.PoolLabel(name))
		case size.CPUs < 1:
			return fmt.Errorf("size %s must have at least 1 CPU", name)
		case size.MemoryMB < 1024:
			return fmt.Errorf("size %s must have at least 1024 MB of memory", name)
		}
	}
	return nil
}

// Has reports whether this machine has what one job of a size is to get. Like Fits,
// it is for new values only.
func (h Hardware) Has(size Size) error {
	if size.CPUs > h.CPUs {
		return fmt.Errorf("a job cannot have %d CPUs: this machine has %d CPU cores", size.CPUs, h.CPUs)
	}
	if size.MemoryMB > h.MemoryMB {
		return fmt.Errorf("a job cannot have %d MB: this machine has %d MB", size.MemoryMB, h.MemoryMB)
	}
	return nil
}

// Counted says so when a fixed max_jobs keeps jobs of different sizes from filling
// the machine; else it is empty.
func (s Settings) Counted() string {
	if len(s.Sizes) == 0 || s.MaxJobs == 0 {
		return ""
	}
	return fmt.Sprintf("max_jobs is %d, so never more jobs run at once, whatever their size. With auto, as many run as fit", s.MaxJobs)
}

// Labels lists what workflows can put in runs-on here.
func (s Settings) Labels() []string {
	var out []string
	for _, pool := range s.Pools() {
		out = append(out, s.PoolLabel(pool))
	}
	return out
}

// Variable is the repo variable that the docs use for the label of a pool.
func Variable(pool string) string {
	if pool == "" {
		return "CI_RUNNER"
	}
	return "CI_RUNNER_" + strings.ToUpper(pool)
}
