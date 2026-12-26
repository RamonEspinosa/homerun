package dispatch

import "time"

// saver is the state of a file that one goroutine at a time writes.
type saver struct {
	running bool
	stale   bool // there is news that the latest write may lack
}

// save writes soon, and repeats that until it works or the service stops: a disk
// can be full or away for a while. However much news comes meanwhile, there is one
// try at a time and one write for all of it. A write begins after gather, or at once
// when the service stops, and takes its data itself. Callers hold mu.
func (d *Dispatcher) save(s *saver, gather time.Duration, write func() error) {
	s.stale = true
	if s.running {
		return
	}
	s.running = true
	d.wg.Go(func() {
		for wait, retry := gather, d.timing.RetryMin; ; {
			select {
			case <-d.ctx.Done():
			case <-time.After(wait):
			}
			d.mu.Lock()
			s.stale = false // news from here on may miss this write, and needs another
			d.mu.Unlock()
			err := write()
			if err != nil {
				d.log.Error("cannot save state", "error", err, "retry_in", retry)
				wait, retry = retry, min(2*retry, d.timing.RetryMax)
			} else {
				wait, retry = gather, d.timing.RetryMin
			}
			d.mu.Lock()
			if err == nil && !s.stale || err != nil && d.ctx.Err() != nil {
				s.running = false
				d.mu.Unlock()
				return
			}
			d.mu.Unlock()
		}
	})
}
