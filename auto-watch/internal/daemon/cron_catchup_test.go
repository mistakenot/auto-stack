package daemon

import (
	"testing"
	"time"

	"github.com/mistakenot/auto-watch/internal/config"
)

func TestEvaluateCron(t *testing.T) {
	newYork, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("no tzdata: %v", err)
	}
	utc := func(day, hour, minute int) time.Time {
		return time.Date(2026, 7, day, hour, minute, 0, 0, time.UTC)
	}
	var never time.Time

	cases := []struct {
		name string
		cron string
		last time.Time
		tick time.Time
		want cronEvaluation
	}{
		{
			name: "first evaluation off the due minute records a baseline and fires nothing for the past",
			cron: "0 12 * * *", last: never, tick: utc(6, 12, 5),
			want: cronEvaluation{Baseline: true, Cursor: utc(6, 12, 5)},
		},
		{
			name: "first evaluation on the due minute fires on time",
			cron: "0 12 * * *", last: never, tick: utc(6, 12, 0),
			want: cronEvaluation{Due: true, Cursor: utc(6, 12, 0)},
		},
		{
			name: "before the next due minute nothing is due",
			cron: "0 12 * * *", last: utc(6, 11, 0), tick: utc(6, 11, 59),
			want: cronEvaluation{},
		},
		{
			name: "exact minute fires on time, not as a catch-up",
			cron: "0 12 * * *", last: utc(5, 12, 0), tick: utc(6, 12, 0),
			want: cronEvaluation{Due: true, Cursor: utc(6, 12, 0), FirstMissed: utc(6, 12, 0)},
		},
		{
			name: "exact minute fires once: a second tick in the same minute is not due",
			cron: "0 12 * * *", last: utc(6, 12, 0), tick: utc(6, 12, 0),
			want: cronEvaluation{},
		},
		{
			name: "a tick one minute late catches up",
			cron: "0 12 * * *", last: utc(5, 12, 0), tick: utc(6, 12, 1),
			want: cronEvaluation{Due: true, CatchUp: true, Cursor: utc(6, 12, 0), FirstMissed: utc(6, 12, 0)},
		},
		{
			name: "several missed due minutes collapse into one fire",
			cron: "* * * * *", last: utc(6, 12, 0), tick: utc(6, 12, 10),
			want: cronEvaluation{Due: true, CatchUp: true, Cursor: utc(6, 12, 10), FirstMissed: utc(6, 12, 1), Skipped: 9},
		},
		{
			name: "missed a day: the oldest miss is past the lookback, so it is a stale catch-up",
			cron: "0 * * * *", last: utc(4, 12, 0), tick: utc(6, 12, 30),
			// 13:00 on the 4th is stale; the window from 12:30 on the 5th holds
			// 24 more due minutes, the last of which is the one fired.
			want: cronEvaluation{Due: true, CatchUp: true, Stale: true, Cursor: utc(6, 12, 0), FirstMissed: utc(4, 13, 0), Skipped: 24},
		},
		{
			name: "stale with no due minute inside the lookback still fires once",
			cron: "0 12 1 * *", last: utc(1, 11, 0), tick: utc(20, 9, 0),
			want: cronEvaluation{Due: true, CatchUp: true, Stale: true, Cursor: utc(20, 9, 0), FirstMissed: utc(1, 12, 0)},
		},
		{
			name: "a due minute exactly at the lookback edge is not stale",
			cron: "0 12 * * *", last: utc(5, 11, 0), tick: utc(6, 12, 0),
			want: cronEvaluation{Due: true, CatchUp: true, Cursor: utc(6, 12, 0), FirstMissed: utc(5, 12, 0), Skipped: 1},
		},
		{
			name: "a clock that went backwards fires nothing",
			cron: "* * * * *", last: utc(6, 12, 0), tick: utc(6, 11, 0),
			want: cronEvaluation{},
		},
		{
			name: "a schedule that never comes due fires nothing",
			cron: "0 0 30 2 *", last: utc(6, 12, 0), tick: utc(7, 12, 0),
			want: cronEvaluation{},
		},
		{
			name: "DST spring forward: the hour that does not exist is not a missed due minute",
			cron: "0 * * * *",
			last: time.Date(2026, 3, 8, 1, 0, 0, 0, newYork),
			tick: time.Date(2026, 3, 8, 3, 0, 0, 0, newYork),
			want: cronEvaluation{Due: true, Cursor: time.Date(2026, 3, 8, 3, 0, 0, 0, newYork), FirstMissed: time.Date(2026, 3, 8, 3, 0, 0, 0, newYork)},
		},
		{
			name: "DST spring forward: a daemon down across the change catches up once",
			cron: "0 * * * *",
			last: time.Date(2026, 3, 8, 0, 0, 0, 0, newYork),
			tick: time.Date(2026, 3, 8, 4, 20, 0, 0, newYork),
			// due at 01:00, 03:00 and 04:00 local: three, not four.
			want: cronEvaluation{Due: true, CatchUp: true, Cursor: time.Date(2026, 3, 8, 4, 0, 0, 0, newYork), FirstMissed: time.Date(2026, 3, 8, 1, 0, 0, 0, newYork), Skipped: 2},
		},
		{
			// The schedule library treats the repeated 01:30 as a second due
			// minute, as the exact-minute check always did; it is on time, not a
			// catch-up.
			name: "DST fall back: the repeated hour is a due minute of its own, fired on time",
			cron: "30 1 * * *",
			last: time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC).In(newYork), // 01:30 EDT
			tick: time.Date(2026, 11, 1, 6, 30, 0, 0, time.UTC).In(newYork), // 01:30 EST
			want: cronEvaluation{Due: true, Cursor: time.Date(2026, 11, 1, 6, 30, 0, 0, time.UTC), FirstMissed: time.Date(2026, 11, 1, 6, 30, 0, 0, time.UTC)},
		},
		{
			name: "DST fall back: a daemon down across the change catches up once",
			cron: "30 1 * * *",
			last: time.Date(2026, 10, 31, 1, 30, 0, 0, newYork),
			tick: time.Date(2026, 11, 1, 9, 0, 0, 0, newYork),
			want: cronEvaluation{Due: true, CatchUp: true, Cursor: time.Date(2026, 11, 1, 6, 30, 0, 0, time.UTC), FirstMissed: time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC), Skipped: 1},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			schedule, err := config.ParseCron(tc.cron)
			if err != nil {
				t.Fatalf("parse %q: %v", tc.cron, err)
			}
			got := evaluateCron(schedule, tc.last, tc.tick)
			if got.Due != tc.want.Due || got.Baseline != tc.want.Baseline || got.CatchUp != tc.want.CatchUp ||
				got.Stale != tc.want.Stale || got.Skipped != tc.want.Skipped ||
				!got.Cursor.Equal(tc.want.Cursor) || !got.FirstMissed.Equal(tc.want.FirstMissed) {
				t.Fatalf("evaluateCron(%q, last=%s, tick=%s)\n got %+v\nwant %+v", tc.cron, tc.last, tc.tick, got, tc.want)
			}
		})
	}
}
