/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"fmt"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

// catchUpWindow bounds how far back a missed occurrence is replayed after the
// controller was unavailable or the policy was just created, so a long outage
// does not replay stale triggers.
const catchUpWindow = 10 * time.Minute

// parseCron parses a cron expression evaluated in the given location. Both the
// standard 5-field format (minute hour day-of-month month day-of-week) and the
// 6-field format with a leading seconds field are supported. The location is
// passed through the robfig "TZ=" spec prefix; an expression that already
// carries its own TZ=/CRON_TZ= prefix wins.
func parseCron(expr string, loc *time.Location) (cron.Schedule, error) {
	spec := expr
	if !strings.HasPrefix(expr, "TZ=") && !strings.HasPrefix(expr, "CRON_TZ=") {
		spec = "TZ=" + loc.String() + " " + expr
	}
	standard := cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)
	if sched, err := standard.Parse(spec); err == nil {
		return sched, nil
	}
	withSeconds := cron.NewParser(cron.Second | cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)
	if sched, err := withSeconds.Parse(spec); err == nil {
		return sched, nil
	}
	return nil, fmt.Errorf("invalid cron expression %q", expr)
}

// latestMissedOccurrence returns the latest occurrence of sched that is not
// later than now and strictly after lastApplied. When lastApplied is nil only
// occurrences inside the catchUp window before now are considered.
func latestMissedOccurrence(sched cron.Schedule, lastApplied *time.Time, now time.Time) (time.Time, bool) {
	start := now.Add(-catchUpWindow)
	if lastApplied != nil && lastApplied.After(start) {
		start = *lastApplied
	}
	var latest time.Time
	found := false
	for t := sched.Next(start); !t.After(now); t = sched.Next(t) {
		latest = t
		found = true
	}
	return latest, found
}
