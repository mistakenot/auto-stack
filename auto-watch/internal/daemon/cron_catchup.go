package daemon

import (
	"time"

	"github.com/robfig/cron/v3"
)

// cronCatchUpLookback bounds how far back a cron Trigger's missed due minutes
// are counted. A Trigger whose oldest missed due minute is older than this
// still fires once, flagged as a stale catch-up.
const cronCatchUpLookback = 24 * time.Hour

// cronEvaluation is what one tick decides for a cron Trigger.
type cronEvaluation struct {
	// Due means the Trigger fires on this tick, exactly once.
	Due bool
	// Baseline means this is the Trigger's first evaluation and the tick is not
	// itself a due minute: nothing fires, and Cursor is stored so later ticks
	// have a point to catch up from.
	Baseline bool
	// Cursor is the value to store as last_due_minute: the latest due minute at
	// or before the tick, or the tick minute itself when there is none in reach.
	Cursor time.Time
	// CatchUp means the fire is late: at least one due minute passed without a
	// tick landing on it.
	CatchUp bool
	// FirstMissed is the oldest due minute after the stored cursor.
	FirstMissed time.Time
	// Skipped is how many due minutes are dropped rather than fired. When Stale
	// it is a lower bound: only the lookback window is counted.
	Skipped int
	// Stale means FirstMissed is older than cronCatchUpLookback.
	Stale bool
}

// evaluateCron decides whether a cron Trigger is due at tick, given the stored
// last_due_minute (zero when the Trigger has never been evaluated). The check
// is level-based: the Trigger is due when its next due minute after last is at
// or before tick, however late the tick is. Any number of missed due minutes
// collapse into one fire. tick must be minute-truncated; last and tick must be
// in the location the schedule is to be read in.
func evaluateCron(schedule cron.Schedule, last, tick time.Time) cronEvaluation {
	if last.IsZero() {
		if schedule.Next(tick.Add(-time.Minute)).Equal(tick) {
			return cronEvaluation{Due: true, Cursor: tick}
		}
		return cronEvaluation{Baseline: true, Cursor: tick}
	}
	first := schedule.Next(last)
	// A schedule that can never be satisfied yields the zero time.
	if first.IsZero() || first.After(tick) {
		return cronEvaluation{}
	}
	result := cronEvaluation{Due: true, Cursor: tick, CatchUp: !first.Equal(tick), FirstMissed: first}
	count := 0
	from := last
	if floor := tick.Add(-cronCatchUpLookback); first.Before(floor) {
		result.Stale = true
		count = 1 // first itself, which lies outside the window counted below
		from = floor.Add(-time.Minute)
	}
	for next := schedule.Next(from); !next.IsZero() && !next.After(tick); next = schedule.Next(next) {
		count++
		result.Cursor = next
	}
	result.Skipped = count - 1
	return result
}
