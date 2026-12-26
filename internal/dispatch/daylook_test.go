package dispatch

import (
	"context"
	"hash/fnv"
	"time"
)

// Waiting lists at most 100 jobs of each target.
func (s *daySource) Waiting(context.Context) (map[int64]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.looks++
	out := map[int64]string{}
	for name, x := range s.sources {
		if x.target != s.target {
			continue
		}
		h := fnv.New32()
		h.Write([]byte(name))
		if s.odd == name {
			out[int64(h.Sum32())<<16] = x.label
		}
		if x.stranded[name] || time.Since(s.start) >= s.late[name] {
			for i := s.taken[name]; i < min(len(s.waits[name]), s.taken[name]+100); i++ {
				out[int64(h.Sum32())<<16+int64(i)] = x.label
			}
		}
	}
	return out, nil
}
