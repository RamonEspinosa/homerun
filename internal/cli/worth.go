package cli

import (
	"fmt"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/dispatch"
)

// What a minute on GitHub's standard runners for private repos costs, in thousandths
// of a dollar. Checked on 26 December 2026:
// https://docs.github.com/en/billing/reference/actions-runner-pricing
const (
	linuxX64Rate = 6
	linuxARMRate = 5
	macOSRate    = 62
)

// worth says what jobs of private repos would cost on GitHub, or nothing if none
// counts. arch is this machine's, in Go's words.
func worth(jobs []dispatch.JobRecord, arch string) string {
	count, minutes, cost := 0, 0, 0
	for _, j := range jobs {
		ran, known := j.Ran()
		if !known || !j.Private { // standard runners are free for public repos
			continue
		}
		rate := linuxX64Rate
		if arch == "arm64" {
			rate = linuxARMRate
		}
		if t, err := config.ParseID(j.Target); err == nil && t.Pool == config.PoolMacOS {
			rate = macOSRate
		}
		m := int((ran + time.Minute - 1) / time.Minute) // GitHub rounds each job up
		count++
		minutes += m
		cost += m * rate
	}
	if count == 0 {
		return ""
	}
	which, unit := fmt.Sprintf("Last %d jobs of private repos", count), "minutes"
	if count == 1 {
		which = "Last job of a private repo"
	}
	if minutes == 1 {
		unit = "minute"
	}
	cents := (cost + 5) / 10
	return fmt.Sprintf("%s: %d %s, worth about $%d.%02d at GitHub's price.", which, minutes, unit, cents/100, cents%100)
}
