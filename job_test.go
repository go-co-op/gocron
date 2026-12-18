package gocron

import (
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDurationJob_next(t *testing.T) {
	tests := []time.Duration{
		time.Millisecond,
		time.Second,
		100 * time.Second,
		1000 * time.Second,
		5 * time.Second,
		50 * time.Second,
		time.Minute,
		5 * time.Minute,
		100 * time.Minute,
		time.Hour,
		2 * time.Hour,
		100 * time.Hour,
		1000 * time.Hour,
	}

	lastRun := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

	for _, duration := range tests {
		t.Run(duration.String(), func(t *testing.T) {
			d := durationJob{duration: duration}
			next := d.next(lastRun)
			expected := lastRun.Add(duration)

			assert.Equal(t, expected, next)
		})
	}
}

func TestCronJob_next_DaylightSavingsTime(t *testing.T) {
	americaNewYork, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)

	tests := []struct {
		name            string
		crontab         string
		lastRun         time.Time
		expectedNextRun time.Time
	}{
		{
			// Daylight Saving Time fall-back: Nov 1 2026, 02:00 EDT → 01:00 EST.
			// A job scheduled at "30 1 * * *" runs at 01:30 EDT;
			// next must be the following day, not 01:30 EST (duplicate).
			"fall back - cron job should not run twice",
			"30 1 * * *",
			time.Date(2026, 11, 1, 1, 30, 0, 0, americaNewYork), // 01:30 EDT
			time.Date(2026, 11, 2, 1, 30, 0, 0, americaNewYork), // 01:30 EST next day
		},
		{
			"fall back - retain both distinct times in the first occurrence",
			"0,30 1 * * *",
			time.Date(2026, 11, 1, 5, 0, 0, 0, time.UTC).In(americaNewYork),
			time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC).In(americaNewYork),
		},
		{
			"fall back - skip the second occurrence even with two distinct times",
			"CRON_TZ=America/New_York 0,30 1 * * *",
			time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC),
			time.Date(2026, 11, 2, 6, 0, 0, 0, time.UTC),
		},
		{
			"fall back - keep the run at the end of the second occurrence",
			"CRON_TZ=America/New_York 0,30 1,2 * * *",
			time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC),
			time.Date(2026, 11, 1, 7, 0, 0, 0, time.UTC),
		},
		{
			"fall back - skip a repeated half hour",
			"CRON_TZ=Australia/Lord_Howe 40,50 1 * * *",
			time.Date(2026, 4, 4, 14, 50, 0, 0, time.UTC),
			time.Date(2026, 4, 5, 15, 10, 0, 0, time.UTC),
		},
		{
			"fall back - keep a schedule started during the second occurrence",
			"CRON_TZ=America/New_York 0,30 1 * * *",
			time.Date(2026, 11, 1, 6, 15, 0, 0, time.UTC),
			time.Date(2026, 11, 1, 6, 30, 0, 0, time.UTC),
		},
		{
			// Daylight Saving Time spring-forward: March 8 2026, 02:00 EST → 03:00 EDT.
			// 2:30 AM does not exist on this day.  The underlying cron
			// library correctly skips the non-existent time and schedules
			// the next occurrence on March 9.  This matches standard Unix
			// cron behavior — no "make-up" run should happen at a different
			// time on the same day.
			"spring forward - cron job correctly skips non-existent time",
			"30 2 * * *",
			time.Date(2026, 3, 7, 2, 30, 0, 0, americaNewYork), // March 7 02:30 EST
			time.Date(2026, 3, 9, 2, 30, 0, 0, americaNewYork), // March 9 02:30 EDT (skips March 8)
		},
		{
			// Normal day - should schedule for the next day at the same time.
			"normal day - cron job next day",
			"30 1 * * *",
			time.Date(2026, 6, 15, 1, 30, 0, 0, americaNewYork),
			time.Date(2026, 6, 16, 1, 30, 0, 0, americaNewYork),
		},
		{
			// The scheduler runs in UTC and the crontab names New York.
			// 05:30 UTC is 01:30 EDT and 06:30 UTC is 01:30 EST.
			"fall back - crontab time zone differs from the scheduler, should not run twice",
			"CRON_TZ=America/New_York 30 1 * * *",
			time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC),
			time.Date(2026, 11, 2, 6, 30, 0, 0, time.UTC),
		},
		{
			// The scheduler runs in New York and the crontab names UTC, which
			// has no fall-back. 05:30 UTC and 06:30 UTC are both 01:30 in New York.
			"fall back - crontab in UTC keeps both runs",
			"TZ=UTC 30 5,6 * * *",
			time.Date(2026, 11, 1, 1, 30, 0, 0, americaNewYork),              // 05:30 UTC
			time.Date(2026, 11, 1, 6, 30, 0, 0, time.UTC).In(americaNewYork), // 01:30 EST
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cronImpl := newDefaultCronImplementation(false)
			// IsValid needs a "now" before the first expected match so the
			// parsed schedule can find at least one future occurrence.
			err := cronImpl.IsValid(tt.crontab, tt.lastRun.Location(), tt.lastRun.Add(-time.Hour))
			require.NoError(t, err)

			j := cronJob{crontab: tt.crontab, cronSchedule: cronImpl}
			next := j.next(tt.lastRun)
			assert.Equal(t, tt.expectedNextRun, next)
		})
	}
}

func TestDaylightSavingsTimePolicy_CronJob(t *testing.T) {
	americaNewYork, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)

	tests := []struct {
		name                      string
		crontab                   string
		daylightSavingsTimePolicy DaylightSavingsTimePolicy
		lastRun                   time.Time
		expectedNextRun           time.Time
	}{
		{
			// Default behavior: cron library skips March 8 (2:30 doesn't exist)
			"default - spring forward skips to next day",
			"30 2 * * *",
			DaylightSavingsTimeDefault,
			time.Date(2026, 3, 7, 2, 30, 0, 0, americaNewYork),
			time.Date(2026, 3, 9, 2, 30, 0, 0, americaNewYork),
		},
		{
			// DaylightSavingsTimeSkip: same as default for cron - skips to next day
			"skip - spring forward skips to next day",
			"30 2 * * *",
			DaylightSavingsTimeSkip,
			time.Date(2026, 3, 7, 2, 30, 0, 0, americaNewYork),
			time.Date(2026, 3, 9, 2, 30, 0, 0, americaNewYork),
		},
		{
			// DaylightSavingsTimeRunAfterTransition: run at adjusted time on March 8
			// 2:30 AM doesn't exist; time.Date normalizes to 3:30 AM EDT
			"run after transition - spring forward runs at adjusted time",
			"30 2 * * *",
			DaylightSavingsTimeRunAfterTransition,
			time.Date(2026, 3, 7, 2, 30, 0, 0, americaNewYork),
			time.Date(2026, 3, 8, 3, 30, 0, 0, americaNewYork),
		},
		{
			// Normal day with RunAfterTransition - no change
			"run after transition - normal day unchanged",
			"30 2 * * *",
			DaylightSavingsTimeRunAfterTransition,
			time.Date(2026, 6, 15, 2, 30, 0, 0, americaNewYork),
			time.Date(2026, 6, 16, 2, 30, 0, 0, americaNewYork),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cronImpl := newDefaultCronImplementation(false)
			err := cronImpl.IsValid(tt.crontab, americaNewYork, tt.lastRun.Add(-time.Hour))
			require.NoError(t, err)

			j := cronJob{crontab: tt.crontab, cronSchedule: cronImpl, daylightSavingsTimePolicy: tt.daylightSavingsTimePolicy}
			next := j.next(tt.lastRun)
			assert.Equal(t, tt.expectedNextRun, next)
		})
	}
}

func TestDaylightSavingsTimePolicy_CronJob_CalendarConstraints(t *testing.T) {
	americaNewYork, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)

	// March 8, 2026 is a Sunday with no 02:30 wall-clock time in New York.
	march2 := time.Date(2026, 3, 2, 3, 0, 0, 0, americaNewYork)
	march7 := time.Date(2026, 3, 7, 3, 0, 0, 0, americaNewYork)
	adjusted := time.Date(2026, 3, 8, 3, 30, 0, 0, americaNewYork)
	monday := time.Date(2026, 3, 9, 2, 30, 0, 0, americaNewYork)
	april1 := time.Date(2026, 4, 1, 2, 30, 0, 0, americaNewYork)

	tests := []struct {
		name            string
		crontab         string
		withSeconds     bool
		lastRun         time.Time
		expectedNextRun time.Time
	}{
		{"daily adjusts on transition day", "30 2 * * *", false, march7, adjusted},
		{"daily from earlier on transition day", "30 2 * * *", false, time.Date(2026, 3, 8, 1, 0, 0, 0, americaNewYork), adjusted},
		{"seconds from earlier on transition day", "15 30 2 * * *", true, time.Date(2026, 3, 8, 0, 0, 0, 0, americaNewYork), adjusted.Add(15 * time.Second)},
		{"adjusted run is not repeated", "30 2 * * *", false, adjusted, time.Date(2026, 3, 9, 2, 30, 0, 0, americaNewYork)},
		{"daily before transition", "30 2 * * *", false, march2, time.Date(2026, 3, 3, 2, 30, 0, 0, americaNewYork)},
		{"weekday excludes Sunday", "30 2 * * MON", false, march2, monday},
		{"weekday includes Sunday", "30 2 * * SUN", false, march2, adjusted},
		{"day of month excludes eighth", "30 2 9 * *", false, march2, monday},
		{"day of month includes eighth", "30 2 8 * *", false, march2, adjusted},
		{"month excludes March", "30 2 * APR *", false, march2, april1},
		{"month includes March", "30 2 * MAR *", false, march7, adjusted},
		{"weekday range excludes Sunday", "30 2 * * MON-FRI", false, march7, monday},
		{"weekday range includes Sunday", "30 2 * * SUN-MON", false, march7, adjusted},
		{"weekday list excludes Sunday", "30 2 * * MON,WED", false, march7, monday},
		{"weekday list includes Sunday", "30 2 * * SUN,MON", false, march7, adjusted},
		{"day of month range excludes eighth", "30 2 9-10 * *", false, march7, monday},
		{"day of month range includes eighth", "30 2 8-9 * *", false, march7, adjusted},
		{"day of month list excludes eighth", "30 2 9,15 * *", false, march7, monday},
		{"day of month list includes eighth", "30 2 8,15 * *", false, march7, adjusted},
		{"month range excludes March", "30 2 * APR-MAY *", false, march7, april1},
		{"month range includes March", "30 2 * MAR-APR *", false, march7, adjusted},
		{"month list excludes March", "30 2 * APR,JUN *", false, march7, april1},
		{"month list includes March", "30 2 * MAR,JUN *", false, march7, adjusted},
		{"DOM or DOW matches only DOM", "30 2 8 * MON", false, march7, adjusted},
		{"DOM or DOW matches only DOW", "30 2 9 * SUN", false, march7, adjusted},
		{"DOM or DOW matches neither", "30 2 9 * MON", false, march7, monday},
		{"month still required with DOM or DOW", "30 2 8 APR SUN", false, march7, time.Date(2026, 4, 5, 2, 30, 0, 0, americaNewYork)},
		{"DOM wildcard bit requires DOW", "30 2 */1 * MON", false, march7, monday},
		{"DOW wildcard bit requires DOM", "30 2 9 * */1", false, march7, monday},
		{"question mark wildcard requires DOW", "30 2 ? * MON", false, march7, monday},
		{"stepped wildcard uses DOM or DOW", "30 2 */2 * SUN", false, march7, adjusted},
		{"full DOM range uses DOM or DOW", "30 2 1-31 * MON", false, march7, adjusted},
		{"seconds with excluded day", "15 30 2 9 * MON", true, march7, monday.Add(15 * time.Second)},
		{"seconds with included day", "15 30 2 8 * MON", true, march7, adjusted.Add(15 * time.Second)},
		{"optional seconds with excluded day", "30 2 * * MON", true, march7, monday},
		{"TZ directive includes transition day", "TZ=America/New_York 30 2 * * *", false, march7.UTC(), adjusted.UTC()},
		{"TZ directive excludes transition day", "TZ=America/New_York 30 2 * * MON", false, march7.UTC(), monday.UTC()},
		{"CRON_TZ directive includes transition day", "CRON_TZ=America/New_York 30 2 * * *", false, march7.UTC(), adjusted.UTC()},
		{"CRON_TZ directive excludes transition day", "CRON_TZ=America/New_York 30 2 * * MON", false, march7.UTC(), monday.UTC()},
		{"UTC directive has no DST gap", "CRON_TZ=UTC 30 2 * * MON", false, march7, time.Date(2026, 3, 9, 2, 30, 0, 0, time.UTC).In(americaNewYork)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cronImpl := newDefaultCronImplementation(tt.withSeconds)
			err := cronImpl.IsValid(tt.crontab, tt.lastRun.Location(), tt.lastRun.Add(-time.Hour))
			require.NoError(t, err)

			j := cronJob{
				crontab:                   tt.crontab,
				cronSchedule:              cronImpl,
				daylightSavingsTimePolicy: DaylightSavingsTimeRunAfterTransition,
			}
			assert.Equal(t, tt.expectedNextRun, j.next(tt.lastRun))
		})
	}
}

type daylightSavingsTimeTestCron struct {
	nextRun time.Time
}

func (daylightSavingsTimeTestCron) IsValid(_ string, _ *time.Location, _ time.Time) error {
	return nil
}

func (c daylightSavingsTimeTestCron) Next(_ time.Time) time.Time {
	return c.nextRun
}

func TestDaylightSavingsTimePolicy_CronJob_CustomImplementation(t *testing.T) {
	americaNewYork, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)

	lastRun := time.Date(2026, 3, 2, 3, 0, 0, 0, americaNewYork)
	monday := time.Date(2026, 3, 9, 2, 30, 0, 0, americaNewYork)
	tests := []struct {
		name    string
		crontab string
		nextRun time.Time
	}{
		{"custom syntax", "custom calendar", monday},
		{"custom semantics for standard syntax", "30 2 * * *", monday},
		{"custom adjustment", "custom calendar", time.Date(2026, 3, 8, 3, 30, 0, 0, americaNewYork)},
		{"exhausted custom schedule", "custom calendar", time.Time{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			j := cronJob{
				crontab:                   tt.crontab,
				cronSchedule:              daylightSavingsTimeTestCron{nextRun: tt.nextRun},
				daylightSavingsTimePolicy: DaylightSavingsTimeRunAfterTransition,
			}
			assert.Equal(t, tt.nextRun, j.next(lastRun))
		})
	}
}

type hourlyUTCTestCron struct{}

func (hourlyUTCTestCron) IsValid(_ string, _ *time.Location, _ time.Time) error {
	return nil
}

func (hourlyUTCTestCron) Next(lastRun time.Time) time.Time {
	return lastRun.Add(time.Hour).UTC()
}

// The fall-back guard compares the times of a custom Cron as it returned them.
func TestCronJob_FallBack_CustomImplementationOtherZone(t *testing.T) {
	americaNewYork, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)

	lastRun := time.Date(2026, 11, 1, 1, 30, 0, 0, americaNewYork) // 01:30 EDT
	j := cronJob{cronSchedule: hourlyUTCTestCron{}}
	// 06:30 UTC is 01:30 EST, the same wall clock as lastRun.
	assert.Equal(t, lastRun.Add(time.Hour).UTC(), j.next(lastRun))
}

func TestDaylightSavingsTimePolicy_CronJob_Execution(t *testing.T) {
	americaNewYork, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)

	march7 := time.Date(2026, 3, 7, 3, 0, 0, 0, americaNewYork)
	tests := []struct {
		name            string
		crontab         string
		start           time.Time
		expectedNextRun time.Time
	}{
		{"Monday job runs on Monday", "30 2 * * MON", march7, time.Date(2026, 3, 9, 2, 30, 0, 0, americaNewYork)},
		{"daily job runs after transition", "30 2 * * *", march7, time.Date(2026, 3, 8, 3, 30, 0, 0, americaNewYork)},
		{"started on transition day before the gap", "30 2 * * *", time.Date(2026, 3, 8, 1, 0, 0, 0, americaNewYork), time.Date(2026, 3, 8, 3, 30, 0, 0, americaNewYork)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer verifyNoGoroutineLeaks(t)
			start := tt.start
			clock := clockwork.NewFakeClockAt(start)
			s := newTestScheduler(t, WithClock(clock), WithLocation(americaNewYork))
			defer func() { require.NoError(t, s.Shutdown()) }()

			fired := make(chan time.Time, 1)
			j, err := s.NewJob(
				CronJob(tt.crontab, false),
				NewTask(func() { fired <- clock.Now() }),
				WithDaylightSavingsTimePolicy(DaylightSavingsTimeRunAfterTransition),
			)
			require.NoError(t, err)
			s.Start()
			next, err := j.NextRun()
			require.NoError(t, err)
			require.Equal(t, tt.expectedNextRun, next)

			clock.Advance(tt.expectedNextRun.Sub(start))
			select {
			case at := <-fired:
				assert.Equal(t, tt.expectedNextRun, at)
			case <-time.After(2 * time.Second):
				t.Fatal("job did not run at its scheduled time")
			}
		})
	}
}

func TestDaylightSavingsTimePolicy_MultipleAtTimes(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	day := func(hour, minute int) time.Time {
		return time.Date(2027, time.March, 14, hour, minute, 0, 0, loc)
	}

	for _, tc := range []struct {
		name   string
		policy DaylightSavingsTimePolicy
		times  AtTimes
		want   []time.Time
	}{
		{
			"adjusted forward", DaylightSavingsTimeRunAfterTransition,
			NewAtTimes(NewAtTime(2, 30, 0), NewAtTime(3, 15, 0)),
			[]time.Time{day(3, 15), day(3, 30)},
		},
		{
			"normalized backward", DaylightSavingsTimeDefault,
			NewAtTimes(NewAtTime(1, 45, 0), NewAtTime(2, 30, 0)),
			[]time.Time{day(1, 30), day(1, 45)},
		},
	} {
		for _, schedule := range []struct {
			name string
			def  JobDefinition
		}{
			{"daily", DailyJob(1, tc.times)},
			{"weekly", WeeklyJob(1, NewWeekdays(time.Sunday), tc.times)},
			{"monthly", MonthlyJob(1, NewDaysOfTheMonth(14), tc.times)},
		} {
			t.Run(tc.name+"/"+schedule.name, func(t *testing.T) {
				s := newTestScheduler(t, WithLocation(loc), WithClock(clockwork.NewFakeClockAt(day(0, 0))))
				t.Cleanup(func() { assert.NoError(t, s.Shutdown()) })
				j, err := s.NewJob(schedule.def, NewTask(func() {}), WithDaylightSavingsTimePolicy(tc.policy))
				require.NoError(t, err)
				s.Start()
				runs, err := j.NextRuns(2)
				require.NoError(t, err)
				assert.Equal(t, tc.want, runs)
			})
		}
	}
}

func TestDaylightSavingsTimePolicy_DailyJob(t *testing.T) {
	americaNewYork, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)

	tests := []struct {
		name                      string
		interval                  uint
		atTimes                   []time.Time
		daylightSavingsTimePolicy DaylightSavingsTimePolicy
		lastRun                   time.Time
		expectedNextRun           time.Time
	}{
		{
			// Default behavior: time.Date normalizes 2:30 backwards into
			// the pre-transition period. The job runs at the Go-normalized time.
			"default - spring forward runs at normalized time",
			1,
			[]time.Time{
				time.Date(0, 0, 0, 2, 30, 0, 0, americaNewYork),
			},
			DaylightSavingsTimeDefault,
			time.Date(2026, 3, 7, 2, 30, 0, 0, americaNewYork),
			// Go normalizes 2:30 AM → 1:30 AM EST on the Daylight Saving Time day
			time.Date(2026, 3, 8, 1, 30, 0, 0, americaNewYork),
		},
		{
			// DaylightSavingsTimeRunAfterTransition: run at post-transition time (3:30 AM EDT)
			"run after transition - spring forward runs at adjusted time",
			1,
			[]time.Time{
				time.Date(0, 0, 0, 2, 30, 0, 0, americaNewYork),
			},
			DaylightSavingsTimeRunAfterTransition,
			time.Date(2026, 3, 7, 2, 30, 0, 0, americaNewYork),
			time.Date(2026, 3, 8, 3, 30, 0, 0, americaNewYork),
		},
		{
			// DaylightSavingsTimeSkip: skip March 8 entirely, run on March 9
			"skip - spring forward skips to next day",
			1,
			[]time.Time{
				time.Date(0, 0, 0, 2, 30, 0, 0, americaNewYork),
			},
			DaylightSavingsTimeSkip,
			time.Date(2026, 3, 7, 2, 30, 0, 0, americaNewYork),
			time.Date(2026, 3, 9, 2, 30, 0, 0, americaNewYork),
		},
		{
			// DaylightSavingsTimeSkip with interval=2: skip Daylight Saving Time day, advance to next interval
			"skip with interval 2 - spring forward advances to next interval",
			2,
			[]time.Time{
				time.Date(0, 0, 0, 2, 30, 0, 0, americaNewYork),
			},
			DaylightSavingsTimeSkip,
			time.Date(2026, 3, 6, 2, 30, 0, 0, americaNewYork),
			time.Date(2026, 3, 10, 2, 30, 0, 0, americaNewYork),
		},
		{
			// Normal day with DaylightSavingsTimeSkip - no change
			"skip - normal day unchanged",
			1,
			[]time.Time{
				time.Date(0, 0, 0, 2, 30, 0, 0, americaNewYork),
			},
			DaylightSavingsTimeSkip,
			time.Date(2026, 6, 15, 2, 30, 0, 0, americaNewYork),
			time.Date(2026, 6, 16, 2, 30, 0, 0, americaNewYork),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := dailyJob{
				interval:                  tt.interval,
				atTimes:                   tt.atTimes,
				daylightSavingsTimePolicy: tt.daylightSavingsTimePolicy,
			}

			next := d.next(tt.lastRun)
			assert.Equal(t, tt.expectedNextRun, next)
		})
	}
}

func TestDaylightSavingsTimePolicy_WeeklyJob(t *testing.T) {
	americaNewYork, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)

	// March 8, 2026 is a Sunday - Daylight Saving Time spring-forward day
	tests := []struct {
		name                      string
		interval                  uint
		daysOfWeek                []time.Weekday
		atTimes                   []time.Time
		daylightSavingsTimePolicy DaylightSavingsTimePolicy
		lastRun                   time.Time
		expectedNextRun           time.Time
	}{
		{
			// Default behavior for weekly job on Daylight Saving Time day: time.Date normalizes backwards
			"default - spring forward runs at normalized time",
			1,
			[]time.Weekday{time.Sunday},
			[]time.Time{
				time.Date(0, 0, 0, 2, 30, 0, 0, americaNewYork),
			},
			DaylightSavingsTimeDefault,
			time.Date(2026, 3, 1, 2, 30, 0, 0, americaNewYork),
			// Go normalizes 2:30 AM → 1:30 AM EST on March 8 (Daylight Saving Time day)
			time.Date(2026, 3, 8, 1, 30, 0, 0, americaNewYork),
		},
		{
			// DaylightSavingsTimeRunAfterTransition: run at post-transition time
			"run after transition - spring forward runs at adjusted time",
			1,
			[]time.Weekday{time.Sunday},
			[]time.Time{
				time.Date(0, 0, 0, 2, 30, 0, 0, americaNewYork),
			},
			DaylightSavingsTimeRunAfterTransition,
			time.Date(2026, 3, 1, 2, 30, 0, 0, americaNewYork),
			time.Date(2026, 3, 8, 3, 30, 0, 0, americaNewYork),
		},
		{
			// DaylightSavingsTimeSkip: skip March 8 (Daylight Saving Time Sunday), run on March 15
			"skip - spring forward skips to next week",
			1,
			[]time.Weekday{time.Sunday},
			[]time.Time{
				time.Date(0, 0, 0, 2, 30, 0, 0, americaNewYork),
			},
			DaylightSavingsTimeSkip,
			time.Date(2026, 3, 1, 2, 30, 0, 0, americaNewYork),
			time.Date(2026, 3, 15, 2, 30, 0, 0, americaNewYork),
		},
		{
			// Normal week with DaylightSavingsTimeSkip - no change
			"skip - normal week unchanged",
			1,
			[]time.Weekday{time.Sunday},
			[]time.Time{
				time.Date(0, 0, 0, 2, 30, 0, 0, americaNewYork),
			},
			DaylightSavingsTimeSkip,
			time.Date(2026, 6, 14, 2, 30, 0, 0, americaNewYork),
			time.Date(2026, 6, 21, 2, 30, 0, 0, americaNewYork),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := weeklyJob{
				interval:                  tt.interval,
				daysOfWeek:                tt.daysOfWeek,
				atTimes:                   tt.atTimes,
				daylightSavingsTimePolicy: tt.daylightSavingsTimePolicy,
			}

			next := w.next(tt.lastRun)
			assert.Equal(t, tt.expectedNextRun, next)
		})
	}
}

func TestDaylightSavingsTimePolicy_MonthlyJob(t *testing.T) {
	americaNewYork, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)

	// March 8, 2026 is Daylight Saving Time spring-forward day
	tests := []struct {
		name                      string
		interval                  uint
		days                      []int
		daysFromEnd               []int
		atTimes                   []time.Time
		daylightSavingsTimePolicy DaylightSavingsTimePolicy
		lastRun                   time.Time
		expectedNextRun           time.Time
	}{
		{
			// Default behavior for monthly job on Daylight Saving Time day: time.Date normalizes backwards
			"default - spring forward runs at normalized time",
			1,
			[]int{8},
			nil,
			[]time.Time{
				time.Date(0, 0, 0, 2, 30, 0, 0, americaNewYork),
			},
			DaylightSavingsTimeDefault,
			time.Date(2026, 2, 8, 2, 30, 0, 0, americaNewYork),
			// Go normalizes 2:30 AM → 1:30 AM EST on March 8 (Daylight Saving Time day)
			time.Date(2026, 3, 8, 1, 30, 0, 0, americaNewYork),
		},
		{
			// DaylightSavingsTimeRunAfterTransition: run at post-transition time
			"run after transition - spring forward runs at adjusted time",
			1,
			[]int{8},
			nil,
			[]time.Time{
				time.Date(0, 0, 0, 2, 30, 0, 0, americaNewYork),
			},
			DaylightSavingsTimeRunAfterTransition,
			time.Date(2026, 2, 8, 2, 30, 0, 0, americaNewYork),
			time.Date(2026, 3, 8, 3, 30, 0, 0, americaNewYork),
		},
		{
			// DaylightSavingsTimeSkip: skip March 8 (Daylight Saving Time day), run on April 8
			"skip - spring forward skips to next month",
			1,
			[]int{8},
			nil,
			[]time.Time{
				time.Date(0, 0, 0, 2, 30, 0, 0, americaNewYork),
			},
			DaylightSavingsTimeSkip,
			time.Date(2026, 2, 8, 2, 30, 0, 0, americaNewYork),
			time.Date(2026, 4, 8, 2, 30, 0, 0, americaNewYork),
		},
		{
			// Normal month with DaylightSavingsTimeSkip - no change
			"skip - normal month unchanged",
			1,
			[]int{8},
			nil,
			[]time.Time{
				time.Date(0, 0, 0, 2, 30, 0, 0, americaNewYork),
			},
			DaylightSavingsTimeSkip,
			time.Date(2026, 5, 8, 2, 30, 0, 0, americaNewYork),
			time.Date(2026, 6, 8, 2, 30, 0, 0, americaNewYork),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := monthlyJob{
				interval:                  tt.interval,
				days:                      tt.days,
				daysFromEnd:               tt.daysFromEnd,
				atTimes:                   tt.atTimes,
				daylightSavingsTimePolicy: tt.daylightSavingsTimePolicy,
			}

			next := m.next(tt.lastRun)
			assert.Equal(t, tt.expectedNextRun, next)
		})
	}
}

func TestDailyJob_next(t *testing.T) {
	americaChicago, err := time.LoadLocation("America/Chicago")
	require.NoError(t, err)

	tests := []struct {
		name                      string
		interval                  uint
		atTimes                   []time.Time
		lastRun                   time.Time
		expectedNextRun           time.Time
		expectedDurationToNextRun time.Duration
	}{
		{
			"daily at midnight",
			1,
			[]time.Time{
				time.Date(0, 0, 0, 0, 0, 0, 0, time.UTC),
			},
			time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC),
			time.Date(2000, 1, 2, 0, 0, 0, 0, time.UTC),
			24 * time.Hour,
		},
		{
			"daily multiple at times",
			1,
			[]time.Time{
				time.Date(0, 0, 0, 5, 30, 0, 0, time.UTC),
				time.Date(0, 0, 0, 12, 30, 0, 0, time.UTC),
			},
			time.Date(2000, 1, 1, 5, 30, 0, 0, time.UTC),
			time.Date(2000, 1, 1, 12, 30, 0, 0, time.UTC),
			7 * time.Hour,
		},
		{
			"every 2 days multiple at times",
			2,
			[]time.Time{
				time.Date(0, 0, 0, 5, 30, 0, 0, time.UTC),
				time.Date(0, 0, 0, 12, 30, 0, 0, time.UTC),
			},
			time.Date(2000, 1, 1, 12, 30, 0, 0, time.UTC),
			time.Date(2000, 1, 3, 5, 30, 0, 0, time.UTC),
			41 * time.Hour,
		},
		{
			"daily at time with daylight savings time",
			1,
			[]time.Time{
				time.Date(0, 0, 0, 5, 30, 0, 0, americaChicago),
			},
			time.Date(2023, 3, 11, 5, 30, 0, 0, americaChicago),
			time.Date(2023, 3, 12, 5, 30, 0, 0, americaChicago),
			23 * time.Hour,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := dailyJob{
				interval: tt.interval,
				atTimes:  tt.atTimes,
			}

			next := d.next(tt.lastRun)
			assert.Equal(t, tt.expectedNextRun, next)
			assert.Equal(t, tt.expectedDurationToNextRun, next.Sub(tt.lastRun))
		})
	}
}

func TestWeeklyJobOwnsWeekdayInput(t *testing.T) {
	now := time.Date(2024, 1, 7, 0, 0, 0, 0, time.UTC) // Sunday
	s := newTestScheduler(t, WithClock(clockwork.NewFakeClockAt(now)), WithLocation(time.UTC))
	t.Cleanup(func() { assert.NoError(t, s.Shutdown()) })

	days := []time.Weekday{time.Friday, time.Monday}
	j, err := s.NewJob(
		WeeklyJob(1, func() []time.Weekday { return days }, NewAtTimes(NewAtTime(9, 0, 0))),
		NewTask(func() {}),
	)
	require.NoError(t, err)
	assert.Equal(t, []time.Weekday{time.Friday, time.Monday}, days, "registration reordered caller weekdays")

	days[0], days[1] = time.Tuesday, time.Thursday
	s.Start()
	runs, err := j.NextRuns(2)
	require.NoError(t, err)
	assert.Equal(t, []time.Time{
		time.Date(2024, 1, 8, 9, 0, 0, 0, time.UTC),
		time.Date(2024, 1, 12, 9, 0, 0, 0, time.UTC),
	}, runs, "changing caller weekdays changed the registered schedule")
}

func TestWeeklyJob_next(t *testing.T) {
	americaChicago, err := time.LoadLocation("America/Chicago")
	require.NoError(t, err)

	tests := []struct {
		name                      string
		interval                  uint
		daysOfWeek                []time.Weekday
		atTimes                   []time.Time
		lastRun                   time.Time
		expectedNextRun           time.Time
		expectedDurationToNextRun time.Duration
	}{
		{
			"last run Monday, next run is Thursday",
			1,
			[]time.Weekday{time.Monday, time.Thursday},
			[]time.Time{
				time.Date(0, 0, 0, 0, 0, 0, 0, time.UTC),
			},
			time.Date(2000, 1, 3, 0, 0, 0, 0, time.UTC),
			time.Date(2000, 1, 6, 0, 0, 0, 0, time.UTC),
			3 * 24 * time.Hour,
		},
		{
			"last run Thursday, next run is Monday",
			1,
			[]time.Weekday{time.Monday, time.Thursday},
			[]time.Time{
				time.Date(0, 0, 0, 5, 30, 0, 0, time.UTC),
			},
			time.Date(2000, 1, 6, 5, 30, 0, 0, time.UTC),
			time.Date(2000, 1, 10, 5, 30, 0, 0, time.UTC),
			4 * 24 * time.Hour,
		},
		{
			"last run before daylight savings time, next run after",
			1,
			[]time.Weekday{time.Saturday},
			[]time.Time{
				time.Date(0, 0, 0, 5, 30, 0, 0, americaChicago),
			},
			time.Date(2023, 3, 11, 5, 30, 0, 0, americaChicago),
			time.Date(2023, 3, 18, 5, 30, 0, 0, americaChicago),
			7*24*time.Hour - time.Hour,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := weeklyJob{
				interval:   tt.interval,
				daysOfWeek: tt.daysOfWeek,
				atTimes:    tt.atTimes,
			}

			next := w.next(tt.lastRun)
			assert.Equal(t, tt.expectedNextRun, next)
			assert.Equal(t, tt.expectedDurationToNextRun, next.Sub(tt.lastRun))
		})
	}
}

func TestMonthlyJob_next(t *testing.T) {
	americaChicago, err := time.LoadLocation("America/Chicago")
	require.NoError(t, err)

	tests := []struct {
		name                      string
		interval                  uint
		days                      []int
		daysFromEnd               []int
		atTimes                   []time.Time
		lastRun                   time.Time
		expectedNextRun           time.Time
		expectedDurationToNextRun time.Duration
	}{
		{
			"same day - before at time",
			1,
			[]int{1},
			nil,
			[]time.Time{
				time.Date(0, 0, 0, 5, 30, 0, 0, time.UTC),
			},
			time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC),
			time.Date(2000, 1, 1, 5, 30, 0, 0, time.UTC),
			5*time.Hour + 30*time.Minute,
		},
		{
			"same day - after at time, runs next available date",
			1,
			[]int{1, 10},
			nil,
			[]time.Time{
				time.Date(0, 0, 0, 0, 0, 0, 0, time.UTC),
			},
			time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC),
			time.Date(2000, 1, 10, 0, 0, 0, 0, time.UTC),
			9 * 24 * time.Hour,
		},
		{
			"same day - after at time, runs next available date, following interval month",
			2,
			[]int{1},
			nil,
			[]time.Time{
				time.Date(0, 0, 0, 5, 30, 0, 0, time.UTC),
			},
			time.Date(2000, 1, 1, 5, 30, 0, 0, time.UTC),
			time.Date(2000, 3, 1, 5, 30, 0, 0, time.UTC),
			60 * 24 * time.Hour,
		},
		{
			"daylight savings time",
			1,
			[]int{5},
			nil,
			[]time.Time{
				time.Date(0, 0, 0, 5, 30, 0, 0, americaChicago),
			},
			time.Date(2023, 11, 1, 0, 0, 0, 0, americaChicago),
			time.Date(2023, 11, 5, 5, 30, 0, 0, americaChicago),
			4*24*time.Hour + 6*time.Hour + 30*time.Minute,
		},
		{
			"negative days",
			1,
			nil,
			[]int{-1, -3, -5},
			[]time.Time{
				time.Date(0, 0, 0, 5, 30, 0, 0, time.UTC),
			},
			time.Date(2000, 1, 29, 5, 30, 0, 0, time.UTC),
			time.Date(2000, 1, 31, 5, 30, 0, 0, time.UTC),
			2 * 24 * time.Hour,
		},
		{
			"day not in current month, runs next month (leap year)",
			1,
			[]int{31},
			nil,
			[]time.Time{
				time.Date(0, 0, 0, 5, 30, 0, 0, time.UTC),
			},
			time.Date(2000, 1, 31, 5, 30, 0, 0, time.UTC),
			time.Date(2000, 3, 31, 5, 30, 0, 0, time.UTC),
			29*24*time.Hour + 31*24*time.Hour,
		},
		{
			"multiple days not in order",
			1,
			[]int{10, 7, 19, 2},
			nil,
			[]time.Time{
				time.Date(0, 0, 0, 5, 30, 0, 0, time.UTC),
			},
			time.Date(2000, 1, 2, 5, 30, 0, 0, time.UTC),
			time.Date(2000, 1, 7, 5, 30, 0, 0, time.UTC),
			5 * 24 * time.Hour,
		},
		{
			"day not in next interval month, selects next available option, skips Feb, April & June",
			2,
			[]int{31},
			nil,
			[]time.Time{
				time.Date(0, 0, 0, 5, 30, 0, 0, time.UTC),
			},
			time.Date(1999, 12, 31, 5, 30, 0, 0, time.UTC),
			time.Date(2000, 8, 31, 5, 30, 0, 0, time.UTC),
			244 * 24 * time.Hour,
		},
		{
			"handle -1 with differing month's day count",
			1,
			nil,
			[]int{-1},
			[]time.Time{
				time.Date(0, 0, 0, 5, 30, 0, 0, time.UTC),
			},
			time.Date(2024, 1, 31, 5, 30, 0, 0, time.UTC),
			time.Date(2024, 2, 29, 5, 30, 0, 0, time.UTC),
			29 * 24 * time.Hour,
		},
		{
			"handle -1 with another differing month's day count",
			1,
			nil,
			[]int{-1},
			[]time.Time{
				time.Date(0, 0, 0, 5, 30, 0, 0, time.UTC),
			},
			time.Date(2024, 2, 29, 5, 30, 0, 0, time.UTC),
			time.Date(2024, 3, 31, 5, 30, 0, 0, time.UTC),
			31 * 24 * time.Hour,
		},
		{
			"handle -1 every 3 months next run in February",
			3,
			nil,
			[]int{-1},
			[]time.Time{
				time.Date(0, 0, 0, 5, 30, 0, 0, time.UTC),
			},
			time.Date(2023, 11, 30, 5, 30, 0, 0, time.UTC),
			time.Date(2024, 2, 29, 5, 30, 0, 0, time.UTC),
			91 * 24 * time.Hour,
		},
		{
			"every 12 months on Feb 29, skips the years without it",
			12,
			[]int{29},
			nil,
			[]time.Time{
				time.Date(0, 0, 0, 5, 30, 0, 0, time.UTC),
			},
			time.Date(2097, 2, 10, 5, 30, 0, 0, time.UTC),
			time.Date(2104, 2, 29, 5, 30, 0, 0, time.UTC),
			2574 * 24 * time.Hour,
		},
		{
			"every 12 months on the 31st, start month has 30 days, no run",
			12,
			[]int{31},
			nil,
			[]time.Time{
				time.Date(0, 0, 0, 5, 30, 0, 0, time.UTC),
			},
			time.Date(2000, 4, 10, 12, 0, 0, 0, time.UTC),
			time.Time{},
			0,
		},
		{
			"every 24 months on Feb 29, start year is never a leap year, no run",
			24,
			[]int{29},
			nil,
			[]time.Time{
				time.Date(0, 0, 0, 5, 30, 0, 0, time.UTC),
			},
			time.Date(2001, 2, 10, 12, 0, 0, 0, time.UTC),
			time.Time{},
			0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := monthlyJob{
				interval:    tt.interval,
				days:        tt.days,
				daysFromEnd: tt.daysFromEnd,
				atTimes:     tt.atTimes,
			}

			next := m.next(tt.lastRun)
			assert.Equal(t, tt.expectedNextRun, next)
			if !next.IsZero() {
				assert.Equal(t, tt.expectedDurationToNextRun, next.Sub(tt.lastRun))
			}
		})
	}
}

func TestDurationRandomJob_next(t *testing.T) {
	tests := []struct {
		name        string
		min         time.Duration
		max         time.Duration
		lastRun     time.Time
		expectedMin time.Time
		expectedMax time.Time
	}{
		{
			"min 1s, max 5s",
			time.Second,
			5 * time.Second,
			time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC),
			time.Date(2000, 1, 1, 0, 0, 1, 0, time.UTC),
			time.Date(2000, 1, 1, 0, 0, 5, 0, time.UTC),
		},
		{
			"min 100ms, max 1s",
			100 * time.Millisecond,
			1 * time.Second,
			time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC),
			time.Date(2000, 1, 1, 0, 0, 0, 100000000, time.UTC),
			time.Date(2000, 1, 1, 0, 0, 1, 0, time.UTC),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rj := durationRandomJob{
				min: tt.min,
				max: tt.max,
			}

			for range 100 {
				next := rj.next(tt.lastRun)
				assert.GreaterOrEqual(t, next, tt.expectedMin)
				assert.LessOrEqual(t, next, tt.expectedMax)
			}
		})
	}
}

func TestOneTimeJob_next(t *testing.T) {
	otj := oneTimeJob{}
	assert.Zero(t, otj.next(time.Time{}))
}

func TestOneTimeJobEqualInstants(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	now := time.Now()
	first := now.Add(24 * time.Hour)
	second := first.Add(time.Hour)
	offset := time.FixedZone("offset", 3600)
	zoneA := time.FixedZone("zone A", 0)
	zoneB := time.FixedZone("zone B", 0)
	for _, tt := range []struct {
		name  string
		times []time.Time
		want  []time.Time
	}{
		{
			name:  "different locations",
			times: []time.Time{second.UTC(), first.UTC(), first.In(offset)},
			want:  []time.Time{first.UTC(), second.UTC()},
		},
		{
			name:  "different location names with the same offset",
			times: []time.Time{first.In(zoneA), second, first.In(zoneB)},
			want:  []time.Time{first.In(zoneA), second},
		},
		{
			name:  "with and without monotonic readings",
			times: []time.Time{first, first.Round(0), second},
			want:  []time.Time{first, second},
		},
		{
			name:  "identical values",
			times: []time.Time{first, first, second, second},
			want:  []time.Time{first, second},
		},
		{
			name:  "same wall clock values at different instants",
			times: []time.Time{first.UTC(), first.Add(-time.Hour).In(offset)},
			want:  []time.Time{first.Add(-time.Hour).In(offset), first.UTC()},
		},
		{
			name:  "equivalent times at now are all excluded",
			times: []time.Time{first, now.UTC(), now.In(offset), now.Add(-time.Hour), second},
			want:  []time.Time{first, second},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestScheduler(t, WithClock(clockwork.NewFakeClockAt(now)))
			t.Cleanup(func() { require.NoError(t, s.Shutdown()) })
			input := slices.Clone(tt.times)
			j, err := s.NewJob(OneTimeJob(OneTimeJobStartDateTimes(tt.times...)), NewTask(func() {}))
			require.NoError(t, err)
			require.Equal(t, input, tt.times, "registration changed the input times")
			require.Equal(t, tt.want, j.Schedule().(OneTimeJobSchedule).StartAt)

			s.Start()
			runs, err := j.NextRuns(len(tt.want))
			require.NoError(t, err)
			require.Len(t, runs, len(tt.want))
			for i, expected := range tt.want {
				require.True(t, runs[i].Equal(expected), "run %d: got %s, want %s", i, runs[i], expected)
			}
		})
	}
}

func TestJob_RunNow_Error(t *testing.T) {
	s := newTestScheduler(t)

	j, err := s.NewJob(
		DurationJob(time.Second),
		NewTask(func() {}),
	)
	require.NoError(t, err)

	require.NoError(t, s.Shutdown())

	assert.EqualError(t, j.RunNow(), ErrJobRunNowFailed.Error())
}

func TestJob_RunNow_SchedulerNotRunning(t *testing.T) {
	tests := []struct {
		name string
		stop func(t *testing.T, s Scheduler)
	}{
		{
			"before start",
			func(_ *testing.T, _ Scheduler) {},
		},
		{
			"after stop jobs",
			func(t *testing.T, s Scheduler) {
				s.Start()
				require.NoError(t, s.StopJobs())
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestScheduler(t)

			ran := make(chan struct{}, 1)
			j, err := s.NewJob(
				DurationJob(time.Hour),
				NewTask(func() {
					ran <- struct{}{}
				}),
			)
			require.NoError(t, err)

			tt.stop(t, s)

			assert.EqualError(t, j.RunNow(), ErrJobRunNowFailed.Error())

			// the scheduler must still accept requests after the failed RunNow
			started := make(chan struct{})
			go func() {
				s.Start()
				close(started)
			}()
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for the scheduler to start")
			}

			require.NoError(t, j.RunNow())
			select {
			case <-ran:
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for the job to run")
			}

			require.NoError(t, s.Shutdown())
		})
	}
}

func TestJob_LastRun(t *testing.T) {
	testTime := time.Date(2000, 1, 1, 0, 0, 0, 0, time.Local)
	fakeClock := clockwork.NewFakeClockAt(testTime)

	s := newTestScheduler(t,
		WithClock(fakeClock),
	)

	j, err := s.NewJob(
		DurationJob(
			time.Second,
		),
		NewTask(
			func() {},
		),
		WithStartAt(WithStartImmediately()),
	)
	require.NoError(t, err)

	s.Start()
	time.Sleep(10 * time.Millisecond)

	lastRun, err := j.LastRun()
	assert.NoError(t, err)

	err = s.Shutdown()
	require.NoError(t, err)

	assert.Equal(t, testTime, lastRun)
}

func TestWithEventListeners(t *testing.T) {
	tests := []struct {
		name           string
		eventListeners []EventListener
		err            error
	}{
		{
			"no event listeners",
			nil,
			nil,
		},
		{
			"beforeJobRuns",
			[]EventListener{
				BeforeJobRuns(func(_ uuid.UUID, _ string) {}),
			},
			nil,
		},
		{
			"afterJobRuns",
			[]EventListener{
				AfterJobRuns(func(_ uuid.UUID, _ string) {}),
			},
			nil,
		},
		{
			"afterJobRunsWithError",
			[]EventListener{
				AfterJobRunsWithError(func(_ uuid.UUID, _ string, _ error) {}),
			},
			nil,
		},
		{
			"afterJobRunsWithPanic",
			[]EventListener{
				AfterJobRunsWithPanic(func(_ uuid.UUID, _ string, _ any) {}),
			},
			nil,
		},
		{
			"afterLockError",
			[]EventListener{
				AfterLockError(func(_ uuid.UUID, _ string, _ error) {}),
			},
			nil,
		},
		{
			"multiple event listeners",
			[]EventListener{
				AfterJobRuns(func(_ uuid.UUID, _ string) {}),
				AfterJobRunsWithError(func(_ uuid.UUID, _ string, _ error) {}),
				BeforeJobRuns(func(_ uuid.UUID, _ string) {}),
				AfterLockError(func(_ uuid.UUID, _ string, _ error) {}),
			},
			nil,
		},
		{
			"nil after job runs listener",
			[]EventListener{
				AfterJobRuns(nil),
			},
			ErrEventListenerFuncNil,
		},
		{
			"nil after job runs with error listener",
			[]EventListener{
				AfterJobRunsWithError(nil),
			},
			ErrEventListenerFuncNil,
		},
		{
			"nil before job runs listener",
			[]EventListener{
				BeforeJobRuns(nil),
			},
			ErrEventListenerFuncNil,
		},
		{
			"nil before job runs error listener",
			[]EventListener{
				BeforeJobRunsSkipIfBeforeFuncErrors(nil),
			},
			ErrEventListenerFuncNil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var ij internalJob
			err := WithEventListeners(tt.eventListeners...)(&ij, time.Now())
			assert.Equal(t, tt.err, err)

			if err != nil {
				return
			}
			var count int
			if ij.beforeJobRuns != nil {
				count++
			}
			if ij.afterJobRuns != nil {
				count++
			}
			if ij.afterJobRunsWithError != nil {
				count++
			}
			if ij.afterJobRunsWithPanic != nil {
				count++
			}
			if ij.afterLockError != nil {
				count++
			}
			assert.Equal(t, len(tt.eventListeners), count)
		})
	}
}

func TestJob_NextRun(t *testing.T) {
	tests := []struct {
		name string
		f    func()
	}{
		{
			"simple",
			func() {},
		},
		{
			"sleep 3 seconds",
			func() {
				time.Sleep(300 * time.Millisecond)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testTime := time.Now()

			s := newTestScheduler(t)

			j, err := s.NewJob(
				DurationJob(
					100*time.Millisecond,
				),
				NewTask(
					func() {},
				),
				WithStartAt(WithStartDateTime(testTime.Add(100*time.Millisecond))),
				WithSingletonMode(LimitModeReschedule),
			)
			require.NoError(t, err)

			s.Start()
			nextRun, err := j.NextRun()
			require.NoError(t, err)

			assert.Equal(t, testTime.Add(100*time.Millisecond), nextRun)

			time.Sleep(150 * time.Millisecond)

			nextRun, err = j.NextRun()
			assert.NoError(t, err)

			assert.Equal(t, testTime.Add(200*time.Millisecond), nextRun)
			assert.Equal(t, 200*time.Millisecond, nextRun.Sub(testTime))

			err = s.Shutdown()
			require.NoError(t, err)
		})
	}
}

func TestJob_NextRuns(t *testing.T) {
	tests := []struct {
		name      string
		jd        JobDefinition
		assertion func(t *testing.T, previousRun, nextRun time.Time)
	}{
		{
			"simple - milliseconds",
			DurationJob(
				100 * time.Millisecond,
			),
			func(t *testing.T, previousRun, nextRun time.Time) {
				assert.Equal(t, previousRun.UnixMilli()+100, nextRun.UnixMilli())
			},
		},
		{
			"weekly",
			WeeklyJob(
				2,
				NewWeekdays(time.Tuesday),
				NewAtTimes(
					NewAtTime(0, 0, 0),
				),
			),
			func(t *testing.T, previousRun, nextRun time.Time) {
				// With the fix for NextRun accuracy, the immediate run (Jan 1) is removed
				// from nextScheduled after it completes. So all intervals should be 14 days
				// (2 weeks as configured).
				diff := time.Hour * 14 * 24
				assert.Equal(t, previousRun.Add(diff).Day(), nextRun.Day())
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testTime := time.Date(2000, 1, 1, 0, 0, 0, 0, time.Local)
			fakeClock := clockwork.NewFakeClockAt(testTime)

			s := newTestScheduler(t,
				WithClock(fakeClock),
			)

			j, err := s.NewJob(
				tt.jd,
				NewTask(
					func() {},
				),
				WithStartAt(WithStartImmediately()),
			)
			require.NoError(t, err)

			s.Start()
			time.Sleep(10 * time.Millisecond)

			nextRuns, err := j.NextRuns(5)
			require.NoError(t, err)

			assert.Len(t, nextRuns, 5)

			for i := range nextRuns {
				if i == 0 {
					// skipping because there is no previous run
					continue
				}
				tt.assertion(t, nextRuns[i-1], nextRuns[i])
			}

			assert.NoError(t, s.Shutdown())
		})
	}
}

func TestJob_NextRuns_DaylightSavingsFallBack(t *testing.T) {
	now := time.Date(2026, 11, 1, 4, 45, 0, 0, time.UTC)
	s := newTestScheduler(t, WithClock(clockwork.NewFakeClockAt(now)), WithLocation(time.UTC))
	defer func() { require.NoError(t, s.Shutdown()) }()

	j, err := s.NewJob(
		CronJob("CRON_TZ=America/New_York 0,30 1 * * *", false),
		NewTask(func() {}),
	)
	require.NoError(t, err)
	s.Start()

	runs, err := j.NextRuns(4)
	require.NoError(t, err)
	assert.Equal(t, []time.Time{
		time.Date(2026, 11, 1, 5, 0, 0, 0, time.UTC),
		time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC),
		time.Date(2026, 11, 2, 6, 0, 0, 0, time.UTC),
		time.Date(2026, 11, 2, 6, 30, 0, 0, time.UTC),
	}, runs)
}

func TestJob_NextRuns_WildcardHourDuringFallBack(t *testing.T) {
	for _, hour := range []string{"*", "*/1", "0-23"} {
		t.Run(hour, func(t *testing.T) {
			now := time.Date(2026, 11, 1, 5, 44, 0, 0, time.UTC)
			s := newTestScheduler(t, WithClock(clockwork.NewFakeClockAt(now)), WithLocation(time.UTC))
			defer func() { require.NoError(t, s.Shutdown()) }()

			j, err := s.NewJob(
				CronJob("CRON_TZ=America/New_York */15 "+hour+" * * *", false),
				NewTask(func() {}),
			)
			require.NoError(t, err)
			s.Start()

			runs, err := j.NextRuns(6)
			require.NoError(t, err)
			assert.Equal(t, []time.Time{
				time.Date(2026, 11, 1, 5, 45, 0, 0, time.UTC),
				time.Date(2026, 11, 1, 6, 0, 0, 0, time.UTC),
				time.Date(2026, 11, 1, 6, 15, 0, 0, time.UTC),
				time.Date(2026, 11, 1, 6, 30, 0, 0, time.UTC),
				time.Date(2026, 11, 1, 6, 45, 0, 0, time.UTC),
				time.Date(2026, 11, 1, 7, 0, 0, 0, time.UTC),
			}, runs)
		})
	}
}

func TestJob_NextRuns_StopTimeOnRunBoundary(t *testing.T) {
	testTime := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	fakeClock := clockwork.NewFakeClockAt(testTime)

	s := newTestScheduler(t,
		WithClock(fakeClock),
		WithLocation(time.UTC),
	)

	// The stop time lands exactly on the third run, which must not be scheduled.
	j, err := s.NewJob(
		DurationJob(time.Second),
		NewTask(func() {}),
		WithStopAt(WithStopDateTime(testTime.Add(3*time.Second))),
	)
	require.NoError(t, err)

	s.Start()
	time.Sleep(10 * time.Millisecond)

	nextRuns, err := j.NextRuns(5)
	require.NoError(t, err)
	assert.Equal(t, []time.Time{
		testTime.Add(time.Second),
		testTime.Add(2 * time.Second),
	}, nextRuns)

	assert.NoError(t, s.Shutdown())
}

func TestJob_NextRuns_AfterStopJobs(t *testing.T) {
	testTime := time.Date(2000, 1, 1, 0, 0, 0, 0, time.Local)

	tests := []struct {
		name    string
		options []JobOption
		advance time.Duration
		first   time.Duration
	}{
		{
			"restarted before the first run",
			nil,
			20 * time.Minute,
			time.Hour,
		},
		{
			"restarted after runs were missed",
			nil,
			3*time.Hour + 10*time.Minute,
			4 * time.Hour,
		},
		{
			"restarted with start immediately",
			[]JobOption{WithStartAt(WithStartImmediately())},
			40 * time.Minute,
			100 * time.Minute,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClock := clockwork.NewFakeClockAt(testTime)

			s := newTestScheduler(t,
				WithClock(fakeClock),
			)

			j, err := s.NewJob(
				DurationJob(
					time.Hour,
				),
				NewTask(
					func() {},
				),
				tt.options...,
			)
			require.NoError(t, err)

			s.Start()
			time.Sleep(10 * time.Millisecond)
			require.NoError(t, s.StopJobs())

			fakeClock.Advance(tt.advance)
			s.Start()
			time.Sleep(10 * time.Millisecond)

			want := []time.Time{
				testTime.Add(tt.first),
				testTime.Add(tt.first + time.Hour),
				testTime.Add(tt.first + 2*time.Hour),
			}

			nextRun, err := j.NextRun()
			require.NoError(t, err)
			assert.Equal(t, want[0], nextRun)

			nextRuns, err := j.NextRuns(len(want))
			require.NoError(t, err)
			assert.Equal(t, want, nextRuns)

			assert.NoError(t, s.Shutdown())
		})
	}
}

func TestJob_NextRuns_StopTime(t *testing.T) {
	stopTime := time.Now().Add(350 * time.Millisecond)

	s := newTestScheduler(t)
	j, err := s.NewJob(
		DurationJob(100*time.Millisecond),
		NewTask(func() {}),
		WithStopAt(WithStopDateTime(stopTime)),
	)
	require.NoError(t, err)

	s.Start()
	time.Sleep(50 * time.Millisecond)

	// nextScheduled must not contain any time at or after stopTime
	ij, err := requestJob(j.ID(), j.(*job).jobOutRequest)
	require.NoError(t, err)
	require.NotNil(t, ij)
	for _, ns := range ij.nextScheduled {
		assert.True(t, ns.Before(stopTime), "nextScheduled contains time after stopTime: %v >= %v", ns, stopTime)
	}

	// NextRuns with a large count must all be before stopTime
	runs, err := j.NextRuns(100)
	require.NoError(t, err)
	for _, r := range runs {
		assert.True(t, r.Before(stopTime), "NextRuns returned time after stopTime: %v >= %v", r, stopTime)
	}

	require.NoError(t, s.Shutdown())
}

func TestJob_NextRuns_EndOfSchedule(t *testing.T) {
	now := time.Date(2026, time.April, 1, 12, 0, 0, 0, time.UTC)
	first := now.Add(24 * time.Hour)
	second := now.Add(48 * time.Hour)

	tests := []struct {
		name    string
		jd      JobDefinition
		options []JobOption
		want    []time.Time
	}{
		{
			"one time job with fewer runs than asked for",
			OneTimeJob(OneTimeJobStartDateTimes(first, second)),
			nil,
			[]time.Time{first, second},
		},
		{
			"monthly job starting in a month without its day",
			MonthlyJob(12, NewDaysOfTheMonth(31), NewAtTimes(NewAtTime(9, 0, 0))),
			[]JobOption{WithStartAt(WithStartDateTime(first))},
			[]time.Time{first},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestScheduler(t, WithClock(clockwork.NewFakeClockAt(now)))
			j, err := s.NewJob(tt.jd, NewTask(func() {}), tt.options...)
			require.NoError(t, err)
			s.Start()

			runs, err := j.NextRuns(5)
			require.NoError(t, err)
			assert.Equal(t, tt.want, runs)
			require.NoError(t, s.Shutdown())
		})
	}
}

func TestJob_NextRuns_LimitedRuns(t *testing.T) {
	now := time.Date(2026, time.April, 1, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name  string
		jd    JobDefinition
		limit uint
		count int
		want  []time.Time
	}{
		{
			"duration job with fewer runs left than asked for",
			DurationJob(time.Hour),
			2,
			5,
			[]time.Time{now.Add(time.Hour), now.Add(2 * time.Hour)},
		},
		{
			"daily job with fewer runs left than asked for",
			DailyJob(1, NewAtTimes(NewAtTime(9, 0, 0))),
			3,
			5,
			[]time.Time{
				time.Date(2026, time.April, 2, 9, 0, 0, 0, time.UTC),
				time.Date(2026, time.April, 3, 9, 0, 0, 0, time.UTC),
				time.Date(2026, time.April, 4, 9, 0, 0, 0, time.UTC),
			},
		},
		{
			"duration job with more runs left than asked for",
			DurationJob(time.Hour),
			10,
			2,
			[]time.Time{now.Add(time.Hour), now.Add(2 * time.Hour)},
		},
		{
			"zero count",
			DurationJob(time.Hour),
			2,
			0,
			nil,
		},
		{
			"negative count",
			DurationJob(time.Hour),
			2,
			-1,
			nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestScheduler(t,
				WithClock(clockwork.NewFakeClockAt(now)),
				WithLocation(time.UTC),
			)
			j, err := s.NewJob(tt.jd, NewTask(func() {}), WithLimitedRuns(tt.limit))
			require.NoError(t, err)
			s.Start()

			runs, err := j.NextRuns(tt.count)
			require.NoError(t, err)
			assert.Equal(t, tt.want, runs)
			require.NoError(t, s.Shutdown())
		})
	}
}

func TestJob_NextRuns_LimitedRuns_RemainingBudget(t *testing.T) {
	now := time.Date(2026, time.April, 1, 12, 0, 0, 0, time.UTC)
	fakeClock := clockwork.NewFakeClockAt(now)
	s := newTestScheduler(t,
		WithClock(fakeClock),
		WithLocation(time.UTC),
	)

	ran := make(chan struct{}, 3)
	j, err := s.NewJob(
		DurationJob(time.Hour),
		NewTask(func() { ran <- struct{}{} }),
		WithLimitedRuns(3),
	)
	require.NoError(t, err)
	s.Start()

	runs, err := j.NextRuns(5)
	require.NoError(t, err)
	assert.Equal(t, []time.Time{now.Add(time.Hour), now.Add(2 * time.Hour), now.Add(3 * time.Hour)}, runs)

	// run the job once; NextRuns should then list only the two runs it has left
	fakeClock.Advance(time.Hour)
	select {
	case <-ran:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for the job to run")
	}

	want := []time.Time{now.Add(2 * time.Hour), now.Add(3 * time.Hour)}
	require.Eventually(t, func() bool {
		runs, err = j.NextRuns(5)
		return err == nil && assert.ObjectsAreEqual(want, runs)
	}, 3*time.Second, 10*time.Millisecond, "got %v, want %v", runs, want)

	require.NoError(t, s.Shutdown())
}

func TestJob_NextRuns_LimitedRuns_Exhausted(t *testing.T) {
	now := time.Date(2026, time.April, 1, 12, 0, 0, 0, time.UTC)
	fakeClock := clockwork.NewFakeClockAt(now)
	s := newTestScheduler(t,
		WithClock(fakeClock),
		WithLocation(time.UTC),
	)

	started := make(chan struct{})
	release := make(chan struct{})
	j, err := s.NewJob(
		DurationJob(time.Hour),
		NewTask(func() {
			close(started)
			<-release
		}),
		WithLimitedRuns(1),
	)
	require.NoError(t, err)
	s.Start()

	runs, err := j.NextRuns(5)
	require.NoError(t, err)
	assert.Equal(t, []time.Time{now.Add(time.Hour)}, runs)

	// start the final run and hold it open: the job is only removed once
	// the task returns, so NextRuns can still be queried and should report
	// that no runs are left
	fakeClock.Advance(time.Hour)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for the job to run")
	}

	require.Eventually(t, func() bool {
		runs, err = j.NextRuns(5)
		return err == nil && runs == nil
	}, 3*time.Second, 10*time.Millisecond, "got %v, %v", runs, err)

	close(release)
	require.NoError(t, s.Shutdown())
}

// TestJob_NextRuns_LimitedRuns_ConcurrentRuns queries NextRuns while a
// limited job keeps running, so `go test -race` catches NextRuns reading
// the run counter while the scheduler updates it.
func TestJob_NextRuns_LimitedRuns_ConcurrentRuns(t *testing.T) {
	now := time.Date(2026, time.April, 1, 12, 0, 0, 0, time.UTC)
	fakeClock := clockwork.NewFakeClockAt(now)
	s := newTestScheduler(t,
		WithClock(fakeClock),
		WithLocation(time.UTC),
	)

	const limit = 20
	ran := make(chan struct{}, limit)
	j, err := s.NewJob(
		DurationJob(time.Minute),
		NewTask(func() { ran <- struct{}{} }),
		WithLimitedRuns(limit),
	)
	require.NoError(t, err)
	s.Start()

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			runs, err := j.NextRuns(limit + 5)
			if err == nil && len(runs) > limit {
				t.Errorf("NextRuns returned %d runs, want at most %d", len(runs), limit)
				return
			}
		}
	}()

	for i := range limit {
		fakeClock.Advance(time.Minute)
		select {
		case <-ran:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for run %d", i+1)
		}
	}
	close(stop)
	<-done

	require.NoError(t, s.Shutdown())
}

func TestJob_PanicOccurred(t *testing.T) {
	gotCh := make(chan any)
	errCh := make(chan error)
	s := newTestScheduler(t)
	_, err := s.NewJob(
		DurationJob(10*time.Millisecond),
		NewTask(func() {
			a := 0
			_ = 1 / a
		}),
		WithEventListeners(
			AfterJobRunsWithPanic(func(_ uuid.UUID, _ string, recoverData any) {
				gotCh <- recoverData
			}), AfterJobRunsWithError(func(_ uuid.UUID, _ string, err error) {
				errCh <- err
			}),
		),
	)
	require.NoError(t, err)

	s.Start()
	got := <-gotCh
	require.EqualError(t, got.(error), "runtime error: integer divide by zero")

	err = <-errCh
	require.ErrorIs(t, err, ErrPanicRecovered)
	require.EqualError(t, err, "gocron: panic recovered from runtime error: integer divide by zero")

	require.NoError(t, s.Shutdown())
	close(gotCh)
	close(errCh)
}

func TestTimeFromAtTime(t *testing.T) {
	testTimeUTC := time.Date(0, 0, 0, 1, 1, 1, 0, time.UTC)
	cst, err := time.LoadLocation("America/Chicago")
	require.NoError(t, err)
	testTimeCST := time.Date(0, 0, 0, 1, 1, 1, 0, cst)

	tests := []struct {
		name         string
		at           AtTime
		loc          *time.Location
		expectedTime time.Time
		expectedStr  string
	}{
		{
			"UTC",
			NewAtTime(
				uint(testTimeUTC.Hour()),
				uint(testTimeUTC.Minute()),
				uint(testTimeUTC.Second()),
			),
			time.UTC,
			testTimeUTC,
			"01:01:01",
		},
		{
			"CST",
			NewAtTime(
				uint(testTimeCST.Hour()),
				uint(testTimeCST.Minute()),
				uint(testTimeCST.Second()),
			),
			cst,
			testTimeCST,
			"01:01:01",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := TimeFromAtTime(tt.at, tt.loc)
			assert.Equal(t, tt.expectedTime, result)

			resultFmt := result.Format("15:04:05")
			assert.Equal(t, tt.expectedStr, resultFmt)
		})
	}
}

func TestNewAtTimes(t *testing.T) {
	at := NewAtTimes(
		NewAtTime(1, 1, 1),
		NewAtTime(2, 2, 2),
	)

	var times []string
	for _, att := range at() {
		timeStr := TimeFromAtTime(att, time.UTC).Format("15:04")
		times = append(times, timeStr)
	}

	var timesAgain []string
	for _, att := range at() {
		timeStr := TimeFromAtTime(att, time.UTC).Format("15:04")
		timesAgain = append(timesAgain, timeStr)
	}

	assert.Equal(t, times, timesAgain)
}

func TestNewWeekdays(t *testing.T) {
	wd := NewWeekdays(
		time.Monday,
		time.Tuesday,
	)

	var dayStrings []string
	for _, w := range wd() {
		dayStrings = append(dayStrings, w.String())
	}

	var dayStringsAgain []string
	for _, w := range wd() {
		dayStringsAgain = append(dayStringsAgain, w.String())
	}

	assert.Equal(t, dayStrings, dayStringsAgain)
}

func TestNewDaysOfTheMonth(t *testing.T) {
	dom := NewDaysOfTheMonth(1, 2, 3)

	var domInts []int
	for _, d := range dom() {
		domInts = append(domInts, d)
	}

	var domIntsAgain []int
	for _, d := range dom() {
		domIntsAgain = append(domIntsAgain, d)
	}

	assert.Equal(t, domInts, domIntsAgain)
}

func TestWithIntervalFromCompletion_BasicFunctionality(t *testing.T) {
	t.Run("interval calculated from completion time", func(t *testing.T) {
		s, err := NewScheduler()
		require.NoError(t, err)
		defer func() { _ = s.Shutdown() }()

		var mu sync.Mutex
		executions := []struct {
			startTime    time.Time
			completeTime time.Time
		}{}

		jobExecutionTime := 200 * time.Millisecond
		scheduledInterval := 500 * time.Millisecond

		_, err = s.NewJob(
			DurationJob(scheduledInterval),
			NewTask(func() {
				start := time.Now()
				time.Sleep(jobExecutionTime)
				complete := time.Now()

				mu.Lock()
				executions = append(executions, struct {
					startTime    time.Time
					completeTime time.Time
				}{start, complete})
				mu.Unlock()
			}),
			WithIntervalFromCompletion(),
		)
		require.NoError(t, err)

		s.Start()

		// Wait for at least 3 executions
		// With intervalFromCompletion:
		// Execution 1: 0ms-200ms
		// Wait: 500ms (from 200ms to 700ms)
		// Execution 2: 700ms-900ms
		// Wait: 500ms (from 900ms to 1400ms)
		// Execution 3: 1400ms-1600ms
		time.Sleep(1800 * time.Millisecond)

		mu.Lock()
		executionCount := len(executions)
		mu.Unlock()

		require.GreaterOrEqual(t, executionCount, 2,
			"Expected at least 2 executions")

		mu.Lock()
		defer mu.Unlock()

		for i := 1; i < len(executions); i++ {
			prev := executions[i-1]
			curr := executions[i]

			completionToStartGap := curr.startTime.Sub(prev.completeTime)

			assert.InDelta(t, scheduledInterval.Seconds(), completionToStartGap.Seconds(), 0.15,
				"Gap from completion to start should match the interval")
		}
	})
}

func TestWithIntervalFromCompletion_VariableExecutionTime(t *testing.T) {
	s, err := NewScheduler()
	require.NoError(t, err)
	defer func() { _ = s.Shutdown() }()

	var mu sync.Mutex
	executions := []struct {
		startTime    time.Time
		completeTime time.Time
		executionDur time.Duration
	}{}

	executionTimes := []time.Duration{
		100 * time.Millisecond,
		300 * time.Millisecond,
		50 * time.Millisecond,
	}
	currentExecution := atomic.Int32{}
	scheduledInterval := 400 * time.Millisecond

	_, err = s.NewJob(
		DurationJob(scheduledInterval),
		NewTask(func() {
			idx := int(currentExecution.Add(1)) - 1
			if idx >= len(executionTimes) {
				return
			}

			start := time.Now()
			executionTime := executionTimes[idx]
			time.Sleep(executionTime)
			complete := time.Now()

			mu.Lock()
			executions = append(executions, struct {
				startTime    time.Time
				completeTime time.Time
				executionDur time.Duration
			}{start, complete, executionTime})
			mu.Unlock()
		}),
		WithIntervalFromCompletion(),
	)
	require.NoError(t, err)

	s.Start()

	// Wait for all 3 executions
	// Execution 1: 0ms-100ms, wait 400ms → next at 500ms
	// Execution 2: 500ms-800ms, wait 400ms → next at 1200ms
	// Execution 3: 1200ms-1250ms
	time.Sleep(1500 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()

	require.GreaterOrEqual(t, len(executions), 2, "Expected at least 2 executions")

	for i := 1; i < len(executions); i++ {
		prev := executions[i-1]
		curr := executions[i]

		restPeriod := curr.startTime.Sub(prev.completeTime)

		assert.InDelta(t, scheduledInterval.Seconds(), restPeriod.Seconds(), 0.15,
			"Rest period should be consistent regardless of execution time")
	}
}

func TestWithIntervalFromCompletion_LongRunningJob(t *testing.T) {
	s, err := NewScheduler()
	require.NoError(t, err)
	defer func() { _ = s.Shutdown() }()

	var mu sync.Mutex
	executions := []struct {
		startTime    time.Time
		completeTime time.Time
	}{}

	jobExecutionTime := 600 * time.Millisecond
	scheduledInterval := 300 * time.Millisecond

	_, err = s.NewJob(
		DurationJob(scheduledInterval),
		NewTask(func() {
			start := time.Now()
			time.Sleep(jobExecutionTime)
			complete := time.Now()

			mu.Lock()
			executions = append(executions, struct {
				startTime    time.Time
				completeTime time.Time
			}{start, complete})
			mu.Unlock()
		}),
		WithIntervalFromCompletion(),
		WithSingletonMode(LimitModeReschedule),
	)
	require.NoError(t, err)

	s.Start()

	// Wait for 2 executions
	// Execution 1: 0ms-600ms, wait 300ms → next at 900ms
	// Execution 2: 900ms-1500ms, wait 300ms → next at 1800ms
	// Need to wait at least 1600ms for 2 executions + buffer
	time.Sleep(2200 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()

	require.GreaterOrEqual(t, len(executions), 2, "Expected at least 2 executions")

	if len(executions) < 2 {
		t.Logf("Only got %d execution(s), skipping gap assertion", len(executions))
		return
	}

	prev := executions[0]
	curr := executions[1]

	completionGap := curr.startTime.Sub(prev.completeTime)

	assert.InDelta(t, scheduledInterval.Seconds(), completionGap.Seconds(), 0.15,
		"Gap should be the full interval even when execution time exceeds interval")
}

func TestWithIntervalFromCompletion_ComparedToDefault(t *testing.T) {
	jobExecutionTime := 200 * time.Millisecond
	scheduledInterval := 500 * time.Millisecond

	t.Run("default behavior - interval from scheduled time", func(t *testing.T) {
		s, err := NewScheduler()
		require.NoError(t, err)
		defer func() { _ = s.Shutdown() }()

		var mu sync.Mutex
		executions := []struct {
			startTime    time.Time
			completeTime time.Time
		}{}

		_, err = s.NewJob(
			DurationJob(scheduledInterval),
			NewTask(func() {
				start := time.Now()
				time.Sleep(jobExecutionTime)
				complete := time.Now()

				mu.Lock()
				executions = append(executions, struct {
					startTime    time.Time
					completeTime time.Time
				}{start, complete})
				mu.Unlock()
			}),
		)
		require.NoError(t, err)

		s.Start()
		time.Sleep(1300 * time.Millisecond)

		mu.Lock()
		defer mu.Unlock()

		require.GreaterOrEqual(t, len(executions), 2, "Expected at least 2 executions")

		prev := executions[0]
		curr := executions[1]
		completionGap := curr.startTime.Sub(prev.completeTime)

		expectedGap := scheduledInterval - jobExecutionTime
		assert.InDelta(t, expectedGap.Seconds(), completionGap.Seconds(), 0.15,
			"Default behavior: gap should be interval minus execution time")
	})

	t.Run("with intervalFromCompletion - interval from completion time", func(t *testing.T) {
		s, err := NewScheduler()
		require.NoError(t, err)
		defer func() { _ = s.Shutdown() }()

		var mu sync.Mutex
		executions := []struct {
			startTime    time.Time
			completeTime time.Time
		}{}

		_, err = s.NewJob(
			DurationJob(scheduledInterval),
			NewTask(func() {
				start := time.Now()
				time.Sleep(jobExecutionTime)
				complete := time.Now()

				mu.Lock()
				executions = append(executions, struct {
					startTime    time.Time
					completeTime time.Time
				}{start, complete})
				mu.Unlock()
			}),
			WithIntervalFromCompletion(),
		)
		require.NoError(t, err)

		s.Start()
		time.Sleep(1500 * time.Millisecond)

		mu.Lock()
		defer mu.Unlock()

		require.GreaterOrEqual(t, len(executions), 2, "Expected at least 2 executions")

		prev := executions[0]
		curr := executions[1]
		completionGap := curr.startTime.Sub(prev.completeTime)

		assert.InDelta(t, scheduledInterval.Seconds(), completionGap.Seconds(), 0.15,
			"With intervalFromCompletion: gap should be the full interval")
	})
}

func TestWithIntervalFromCompletion_DurationRandomJob(t *testing.T) {
	s, err := NewScheduler()
	require.NoError(t, err)
	defer func() { _ = s.Shutdown() }()

	var mu sync.Mutex
	executions := []struct {
		startTime    time.Time
		completeTime time.Time
	}{}

	jobExecutionTime := 100 * time.Millisecond
	minInterval := 300 * time.Millisecond
	maxInterval := 400 * time.Millisecond

	_, err = s.NewJob(
		DurationRandomJob(minInterval, maxInterval),
		NewTask(func() {
			start := time.Now()
			time.Sleep(jobExecutionTime)
			complete := time.Now()

			mu.Lock()
			executions = append(executions, struct {
				startTime    time.Time
				completeTime time.Time
			}{start, complete})
			mu.Unlock()
		}),
		WithIntervalFromCompletion(),
	)
	require.NoError(t, err)

	s.Start()

	time.Sleep(1500 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()

	require.GreaterOrEqual(t, len(executions), 2, "Expected at least 2 executions")

	for i := 1; i < len(executions); i++ {
		prev := executions[i-1]
		curr := executions[i]

		restPeriod := curr.startTime.Sub(prev.completeTime)
		assert.GreaterOrEqual(t, restPeriod.Seconds(), minInterval.Seconds()-0.15,
			"Rest period should be at least minInterval")
		assert.LessOrEqual(t, restPeriod.Seconds(), maxInterval.Seconds()+0.15,
			"Rest period should be at most maxInterval")
	}
}

func TestWithIntervalFromCompletion_FirstRun(t *testing.T) {
	s, err := NewScheduler()
	require.NoError(t, err)
	defer func() { _ = s.Shutdown() }()

	var mu sync.Mutex
	var firstRunTime time.Time

	_, err = s.NewJob(
		DurationJob(500*time.Millisecond),
		NewTask(func() {
			mu.Lock()
			if firstRunTime.IsZero() {
				firstRunTime = time.Now()
			}
			mu.Unlock()
		}),
		WithIntervalFromCompletion(),
		WithStartAt(WithStartImmediately()),
	)
	require.NoError(t, err)

	startTime := time.Now()
	s.Start()

	time.Sleep(200 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()

	require.False(t, firstRunTime.IsZero(), "Job should have run at least once")

	timeSinceStart := firstRunTime.Sub(startTime)
	assert.Less(t, timeSinceStart.Seconds(), 0.2,
		"First run should happen quickly with WithStartImmediately")
}

func TestWithIntervalFromCompletion_LimitConcurrentJobs(t *testing.T) {
	tests := []struct {
		name string
		opts []SchedulerOption
	}{
		{
			"no limit",
			nil,
		},
		{
			"limit mode reschedule",
			[]SchedulerOption{WithLimitConcurrentJobs(1, LimitModeReschedule)},
		},
		{
			"limit mode wait",
			[]SchedulerOption{WithLimitConcurrentJobs(1, LimitModeWait)},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testTime := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
			fakeClock := clockwork.NewFakeClockAt(testTime)

			s := newTestScheduler(t,
				append([]SchedulerOption{WithClock(fakeClock), WithLocation(time.UTC)}, tt.opts...)...,
			)

			j, err := s.NewJob(
				DurationJob(time.Hour),
				NewTask(func() {
					// the run takes a minute on the injected clock
					fakeClock.Advance(time.Minute)
				}),
				WithIntervalFromCompletion(),
				WithStartAt(WithStartImmediately()),
			)
			require.NoError(t, err)

			s.Start()

			var nextRun time.Time
			require.Eventually(t, func() bool {
				nextRun, err = j.NextRun()
				return err == nil && nextRun.After(testTime)
			}, 5*time.Second, 10*time.Millisecond)

			// the next run is an hour after the run completed
			assert.Equal(t, testTime.Add(time.Minute+time.Hour), nextRun)

			require.NoError(t, s.Shutdown())
		})
	}
}

func TestJob_NextRun_MultipleJobsSimultaneously(t *testing.T) {
	// This test reproduces the bug where multiple jobs completing simultaneously
	// would cause NextRun() to return stale values due to race conditions in
	// nextScheduled cleanup.

	testTime := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	fakeClock := clockwork.NewFakeClockAt(testTime)

	s := newTestScheduler(t,
		WithClock(fakeClock),
		WithLocation(time.UTC),
	)

	jobsCompleted := make(chan struct{}, 4)

	// Create multiple jobs with different intervals that will complete around the same time
	job1, err := s.NewJob(
		DurationJob(1*time.Minute),
		NewTask(func() {
			jobsCompleted <- struct{}{}
		}),
		WithName("job1"),
		WithStartAt(WithStartImmediately()),
	)
	require.NoError(t, err)

	job2, err := s.NewJob(
		DurationJob(2*time.Minute),
		NewTask(func() {
			jobsCompleted <- struct{}{}
		}),
		WithName("job2"),
		WithStartAt(WithStartImmediately()),
	)
	require.NoError(t, err)

	job3, err := s.NewJob(
		DurationJob(3*time.Minute),
		NewTask(func() {
			jobsCompleted <- struct{}{}
		}),
		WithName("job3"),
		WithStartAt(WithStartImmediately()),
	)
	require.NoError(t, err)

	job4, err := s.NewJob(
		DurationJob(4*time.Minute),
		NewTask(func() {
			jobsCompleted <- struct{}{}
		}),
		WithName("job4"),
		WithStartAt(WithStartImmediately()),
	)
	require.NoError(t, err)

	s.Start()

	// Wait for all 4 jobs to complete their immediate run
	for range 4 {
		<-jobsCompleted
	}

	// Give the scheduler time to process the completions and reschedule
	time.Sleep(50 * time.Millisecond)

	// Verify that NextRun() returns the correct next scheduled time for each job
	// and not a stale value from the just-completed run

	nextRun1, err := job1.NextRun()
	require.NoError(t, err)
	assert.Equal(t, testTime.Add(1*time.Minute), nextRun1, "job1 NextRun should be 1 minute from start")

	nextRun2, err := job2.NextRun()
	require.NoError(t, err)
	assert.Equal(t, testTime.Add(2*time.Minute), nextRun2, "job2 NextRun should be 2 minutes from start")

	nextRun3, err := job3.NextRun()
	require.NoError(t, err)
	assert.Equal(t, testTime.Add(3*time.Minute), nextRun3, "job3 NextRun should be 3 minutes from start")

	nextRun4, err := job4.NextRun()
	require.NoError(t, err)
	assert.Equal(t, testTime.Add(4*time.Minute), nextRun4, "job4 NextRun should be 4 minutes from start")

	// Advance time to trigger job1's next run
	fakeClock.Advance(1 * time.Minute)

	// Wait for job1 to complete
	<-jobsCompleted
	time.Sleep(50 * time.Millisecond)

	// After job1's second run, it should be scheduled for +2 minutes from start
	nextRun1, err = job1.NextRun()
	require.NoError(t, err)
	assert.Equal(t, testTime.Add(2*time.Minute), nextRun1, "job1 NextRun should be 2 minutes from start after first interval")

	require.NoError(t, s.Shutdown())
}

func TestJob_NextRun_ConcurrentCompletions(t *testing.T) {
	// This test verifies that when multiple jobs complete at exactly the same time,
	// their NextRun() values are correctly updated without race conditions.

	testTime := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	fakeClock := clockwork.NewFakeClockAt(testTime)

	s := newTestScheduler(t,
		WithClock(fakeClock),
		WithLocation(time.UTC), // Set scheduler to use UTC to match our test time
	)

	var wg sync.WaitGroup
	jobCompletionBarrier := make(chan struct{})

	// Create jobs that will all complete at the same instant
	createJob := func(name string, interval time.Duration) Job {
		job, err := s.NewJob(
			DurationJob(interval),
			NewTask(func() {
				wg.Done()
				<-jobCompletionBarrier // Wait until all jobs are ready to complete
			}),
			WithName(name),
			WithStartAt(WithStartImmediately()),
		)
		require.NoError(t, err)
		return job
	}

	wg.Add(4)
	job1 := createJob("concurrent-job1", 1*time.Minute)
	job2 := createJob("concurrent-job2", 2*time.Minute)
	job3 := createJob("concurrent-job3", 3*time.Minute)
	job4 := createJob("concurrent-job4", 4*time.Minute)

	s.Start()

	wg.Wait()
	close(jobCompletionBarrier)

	// Give the scheduler time to process all completions
	time.Sleep(100 * time.Millisecond)

	// Verify NextRun() for all jobs concurrently to stress test the race condition
	var testWg sync.WaitGroup
	testWg.Add(4)

	go func() {
		defer testWg.Done()
		for range 10 {
			nextRun, err := job1.NextRun()
			require.NoError(t, err)
			assert.Equal(t, testTime.Add(1*time.Minute), nextRun)
		}
	}()

	go func() {
		defer testWg.Done()
		for range 10 {
			nextRun, err := job2.NextRun()
			require.NoError(t, err)
			assert.Equal(t, testTime.Add(2*time.Minute), nextRun)
		}
	}()

	go func() {
		defer testWg.Done()
		for range 10 {
			nextRun, err := job3.NextRun()
			require.NoError(t, err)
			assert.Equal(t, testTime.Add(3*time.Minute), nextRun)
		}
	}()

	go func() {
		defer testWg.Done()
		for range 10 {
			nextRun, err := job4.NextRun()
			require.NoError(t, err)
			assert.Equal(t, testTime.Add(4*time.Minute), nextRun)
		}
	}()

	testWg.Wait()
	require.NoError(t, s.Shutdown())
}

func TestJob_LastRunCompletedAt(t *testing.T) {
	s := newTestScheduler(t)

	ch := make(chan struct{}, 1)

	j, err := s.NewJob(
		DurationJob(
			time.Second,
		),
		NewTask(
			func() {
				time.Sleep(50 * time.Millisecond)
				ch <- struct{}{}
			},
		),
		WithStartAt(WithStartImmediately()),
	)
	require.NoError(t, err)

	// Before starting, LastRunCompletedAt should be zero
	completedAt, err := j.LastRunCompletedAt()
	assert.NoError(t, err)
	assert.True(t, completedAt.IsZero())

	s.Start()

	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for job to complete")
	}

	// Poll until the timing update propagates to the scheduler
	require.Eventually(t, func() bool {
		completedAt, err = j.LastRunCompletedAt()
		return err == nil && !completedAt.IsZero()
	}, 5*time.Second, 10*time.Millisecond)

	err = s.Shutdown()
	require.NoError(t, err)
}

func TestJob_LastRunStartedAt(t *testing.T) {
	testTime := time.Date(2000, 1, 1, 0, 0, 0, 0, time.Local)
	fakeClock := clockwork.NewFakeClockAt(testTime)

	s := newTestScheduler(t,
		WithClock(fakeClock),
	)

	ran := make(chan struct{}, 1)

	j, err := s.NewJob(
		DurationJob(
			time.Hour,
		),
		NewTask(
			func() {
				// the run takes a minute on the injected clock
				fakeClock.Advance(time.Minute)
				ran <- struct{}{}
			},
		),
		WithIntervalFromCompletion(),
		WithStartAt(WithStartImmediately()),
	)
	require.NoError(t, err)

	s.Start()

	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for job to run")
	}

	// Poll until the completion update propagates to the scheduler
	var completedAt time.Time
	require.Eventually(t, func() bool {
		completedAt, err = j.LastRunCompletedAt()
		return err == nil && !completedAt.IsZero()
	}, 5*time.Second, 10*time.Millisecond)

	startedAt, err := j.LastRunStartedAt()
	assert.NoError(t, err)
	assert.Equal(t, testTime, startedAt)
	assert.Equal(t, testTime.Add(time.Minute), completedAt)

	require.NoError(t, s.Shutdown())
}

func TestJob_IsRunning(t *testing.T) {
	s := newTestScheduler(t)

	started := make(chan struct{}, 1)
	finish := make(chan struct{})

	j, err := s.NewJob(
		DurationJob(
			10*time.Second,
		),
		NewTask(
			func() {
				started <- struct{}{}
				<-finish
			},
		),
		WithStartAt(WithStartImmediately()),
	)
	require.NoError(t, err)

	// Before starting, IsRunning should be false
	running, err := j.IsRunning()
	assert.NoError(t, err)
	assert.False(t, running)

	s.Start()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for job to start")
	}

	// Poll until the timing update propagates
	require.Eventually(t, func() bool {
		running, err = j.IsRunning()
		return err == nil && running
	}, 5*time.Second, 10*time.Millisecond)

	// Signal the job to finish
	close(finish)

	// Poll until the job completion propagates
	require.Eventually(t, func() bool {
		running, err = j.IsRunning()
		return err == nil && !running
	}, 5*time.Second, 10*time.Millisecond)

	err = s.Shutdown()
	require.NoError(t, err)
}

func TestCalendarJobNextMidnightTransition(t *testing.T) {
	location, err := time.LoadLocation("America/Santiago")
	require.NoError(t, err)
	atTimes := NewAtTimes(NewAtTime(9, 0, 0))
	tests := []struct {
		name       string
		definition JobDefinition
		lastRun    time.Time
	}{
		{"daily", DailyJob(1, atTimes), time.Date(2024, 9, 7, 9, 0, 0, 0, location)},
		{"daily interval two", DailyJob(2, atTimes), time.Date(2024, 9, 6, 9, 0, 0, 0, location)},
		{"weekly", WeeklyJob(1, NewWeekdays(time.Sunday), atTimes), time.Date(2024, 9, 1, 9, 0, 0, 0, location)},
		{"weekly interval two", WeeklyJob(2, NewWeekdays(time.Sunday), atTimes), time.Date(2024, 8, 25, 9, 0, 0, 0, location)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, policy := range []DaylightSavingsTimePolicy{
				DaylightSavingsTimeDefault,
				DaylightSavingsTimeSkip,
				DaylightSavingsTimeRunAfterTransition,
			} {
				j := &internalJob{daylightSavingsTimePolicy: policy}
				require.NoError(t, tt.definition.setup(j, location, tt.lastRun))
				require.Equal(t, time.Date(2024, 9, 8, 9, 0, 0, 0, location), j.next(tt.lastRun), "policy %v", policy)
			}
		})
	}
}

func TestCalendarJobNextMidnightGapSkip(t *testing.T) {
	location, err := time.LoadLocation("America/Santiago")
	require.NoError(t, err)
	atTimes := NewAtTimes(NewAtTime(0, 30, 0))
	tests := []struct {
		name       string
		definition JobDefinition
		lastRun    time.Time
		skippedDay int
	}{
		{"daily", DailyJob(1, atTimes), time.Date(2024, 9, 7, 0, 30, 0, 0, location), 9},
		{"daily interval two", DailyJob(2, atTimes), time.Date(2024, 9, 6, 0, 30, 0, 0, location), 10},
		{"weekly", WeeklyJob(1, NewWeekdays(time.Sunday), atTimes), time.Date(2024, 9, 1, 0, 30, 0, 0, location), 15},
		{"weekly interval two", WeeklyJob(2, NewWeekdays(time.Sunday), atTimes), time.Date(2024, 8, 25, 0, 30, 0, 0, location), 22},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			j := &internalJob{daylightSavingsTimePolicy: DaylightSavingsTimeSkip}
			require.NoError(t, tt.definition.setup(j, location, tt.lastRun))
			require.Equal(t, time.Date(2024, 9, tt.skippedDay, 0, 30, 0, 0, location), j.next(tt.lastRun))
		})
	}
}

func TestSchedulerNextRunSkippedCalendarDate(t *testing.T) {
	// Apia skipped December 30, 2011. Normalizing noon on that date changes
	// the date without changing the clock time.
	location, err := time.LoadLocation("Pacific/Apia")
	require.NoError(t, err)
	atTimes := NewAtTimes(NewAtTime(12, 0, 0))
	tests := []struct {
		name       string
		definition JobDefinition
		startDay   int
		want       time.Time
	}{
		{"daily interval two", DailyJob(2, atTimes), 28, time.Date(2012, 1, 1, 12, 0, 0, 0, location)},
		{"weekly Friday", WeeklyJob(1, NewWeekdays(time.Friday), atTimes), 29, time.Date(2012, 1, 6, 12, 0, 0, 0, location)},
		{"monthly 30th", MonthlyJob(1, NewDaysOfTheMonth(30), atTimes), 29, time.Date(2012, 1, 30, 12, 0, 0, 0, location)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, policy := range []DaylightSavingsTimePolicy{
				DaylightSavingsTimeDefault,
				DaylightSavingsTimeSkip,
				DaylightSavingsTimeRunAfterTransition,
			} {
				s, err := NewScheduler(
					WithClock(clockwork.NewFakeClockAt(time.Date(2011, 12, tt.startDay, 13, 0, 0, 0, location))),
					WithLocation(location),
				)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, s.Shutdown()) })
				j, err := s.NewJob(tt.definition, NewTask(func() {}), WithDaylightSavingsTimePolicy(policy))
				require.NoError(t, err)
				s.Start()
				next, err := j.NextRun()
				require.NoError(t, err)
				want := tt.want
				if policy != DaylightSavingsTimeSkip {
					want = time.Date(2011, 12, 31, 12, 0, 0, 0, location)
				}
				assert.Equal(t, want, next, "policy %v", policy)
			}
		})
	}
}

func TestSchedulerNextRunsMidnightTransition(t *testing.T) {
	location, err := time.LoadLocation("America/Santiago")
	require.NoError(t, err)
	atTimes := NewAtTimes(NewAtTime(9, 0, 0))
	tests := []struct {
		name       string
		definition JobDefinition
		startDay   int
	}{
		{"daily", DailyJob(1, atTimes), 7},
		{"weekly", WeeklyJob(1, NewWeekdays(time.Sunday), atTimes), 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clock := clockwork.NewFakeClockAt(time.Date(2024, 9, tt.startDay, 8, 0, 0, 0, location))
			s, err := NewScheduler(WithClock(clock), WithLocation(location))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, s.Shutdown()) })
			j, err := s.NewJob(tt.definition, NewTask(func() {}))
			require.NoError(t, err)
			s.Start()
			next, err := j.NextRuns(2)
			require.NoError(t, err)
			require.Equal(t, []time.Time{
				time.Date(2024, 9, tt.startDay, 9, 0, 0, 0, location),
				time.Date(2024, 9, 8, 9, 0, 0, 0, location),
			}, next)
		})
	}
}

func TestCalendarJobNextMidnightGapRunAfterTransition(t *testing.T) {
	// America/Santiago springs forward at local midnight on 2026-09-06, so
	// 00:30 does not exist that day and time.Date normalizes it to 23:30 on
	// the previous day. The job must run on the requested day at the
	// clock-adjusted time and keep its regular schedule afterwards (#972).
	location, err := time.LoadLocation("America/Santiago")
	require.NoError(t, err)
	atTimes := NewAtTimes(NewAtTime(0, 30, 0))
	adjusted := time.Date(2026, 9, 6, 1, 30, 0, 0, location)
	tests := []struct {
		name       string
		definition JobDefinition
		lastRun    time.Time
		afterGap   time.Time
	}{
		{"daily", DailyJob(1, atTimes), time.Date(2026, 9, 5, 0, 30, 0, 0, location), time.Date(2026, 9, 7, 0, 30, 0, 0, location)},
		{"daily interval two", DailyJob(2, atTimes), time.Date(2026, 9, 4, 0, 30, 0, 0, location), time.Date(2026, 9, 8, 0, 30, 0, 0, location)},
		{"weekly", WeeklyJob(1, NewWeekdays(time.Sunday), atTimes), time.Date(2026, 8, 30, 0, 30, 0, 0, location), time.Date(2026, 9, 13, 0, 30, 0, 0, location)},
		{"monthly", MonthlyJob(1, NewDaysOfTheMonth(6), atTimes), time.Date(2026, 8, 6, 0, 30, 0, 0, location), time.Date(2026, 10, 6, 0, 30, 0, 0, location)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, policy := range []DaylightSavingsTimePolicy{
				DaylightSavingsTimeDefault,
				DaylightSavingsTimeRunAfterTransition,
			} {
				j := &internalJob{daylightSavingsTimePolicy: policy}
				require.NoError(t, tt.definition.setup(j, location, tt.lastRun))
				next := j.next(tt.lastRun)
				require.Equal(t, adjusted, next, "policy %v", policy)
				require.Equal(t, tt.afterGap, j.next(next), "policy %v", policy)
			}
		})
	}
}

func TestMonthlyJobNextMidnightGapOnFirstOfMonth(t *testing.T) {
	// America/Asuncion sprang forward at local midnight on 2023-10-01, so the
	// first of October had no 00:00 and time.Date normalizes it to 23:00 on
	// 2023-09-30. The month after September must still be October.
	location, err := time.LoadLocation("America/Asuncion")
	require.NoError(t, err)
	at10 := NewAtTimes(NewAtTime(10, 0, 0))
	at0030 := NewAtTimes(NewAtTime(0, 30, 0))
	tests := []struct {
		name       string
		definition JobDefinition
		policy     DaylightSavingsTimePolicy
		lastRun    time.Time
		expected   time.Time
	}{
		{"first day", MonthlyJob(1, NewDaysOfTheMonth(1), at10), DaylightSavingsTimeDefault, time.Date(2023, 9, 1, 10, 0, 0, 0, location), time.Date(2023, 10, 1, 10, 0, 0, 0, location)},
		{"mid month", MonthlyJob(1, NewDaysOfTheMonth(15), at10), DaylightSavingsTimeDefault, time.Date(2023, 9, 15, 10, 0, 0, 0, location), time.Date(2023, 10, 15, 10, 0, 0, 0, location)},
		{"first and last", MonthlyJob(1, NewDaysOfTheMonth(1, 31), at10), DaylightSavingsTimeDefault, time.Date(2023, 9, 1, 10, 0, 0, 0, location), time.Date(2023, 10, 1, 10, 0, 0, 0, location)},
		{"last day of the month", MonthlyJob(1, NewDaysOfTheMonth(-1), at10), DaylightSavingsTimeDefault, time.Date(2023, 8, 31, 10, 0, 0, 0, location), time.Date(2023, 9, 30, 10, 0, 0, 0, location)},
		{"interval two", MonthlyJob(2, NewDaysOfTheMonth(5), at10), DaylightSavingsTimeDefault, time.Date(2023, 8, 5, 10, 0, 0, 0, location), time.Date(2023, 10, 5, 10, 0, 0, 0, location)},
		{"at time in the gap", MonthlyJob(1, NewDaysOfTheMonth(1), at0030), DaylightSavingsTimeDefault, time.Date(2023, 9, 1, 0, 30, 0, 0, location), time.Date(2023, 10, 1, 1, 30, 0, 0, location)},
		{"at time in the gap run after transition", MonthlyJob(1, NewDaysOfTheMonth(1), at0030), DaylightSavingsTimeRunAfterTransition, time.Date(2023, 9, 1, 0, 30, 0, 0, location), time.Date(2023, 10, 1, 1, 30, 0, 0, location)},
		{"at time in the gap skip", MonthlyJob(1, NewDaysOfTheMonth(1), at0030), DaylightSavingsTimeSkip, time.Date(2023, 9, 1, 0, 30, 0, 0, location), time.Date(2023, 11, 1, 0, 30, 0, 0, location)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			j := &internalJob{daylightSavingsTimePolicy: tt.policy}
			require.NoError(t, tt.definition.setup(j, location, tt.lastRun))
			assert.Equal(t, tt.expected, j.next(tt.lastRun))
		})
	}
}

func TestMonthlyJobNextLastDayMidnightGap(t *testing.T) {
	// Atlantic/Azores springs forward at local midnight on 2030-03-31, the last
	// day of March, so counting back from 2030-04-01 must not land on the 30th.
	location, err := time.LoadLocation("Atlantic/Azores")
	require.NoError(t, err)
	j := &internalJob{}
	require.NoError(t, MonthlyJob(1, NewDaysOfTheMonth(-1), NewAtTimes(NewAtTime(10, 0, 0))).setup(j, location, time.Time{}))
	next := j.next(time.Date(2030, 2, 28, 10, 0, 0, 0, location))
	assert.Equal(t, time.Date(2030, 3, 31, 10, 0, 0, 0, location), next)
	assert.Equal(t, time.Date(2030, 4, 30, 10, 0, 0, 0, location), j.next(next))
}

func TestCalendarJobNextForwardGapRunAfterTransition(t *testing.T) {
	// Europe/Berlin springs forward from 02:00 to 03:00 on 2026-03-29. East of
	// UTC, time.Date normalizes 02:30 forward to 03:30 on the same day, which is
	// already the time after the transition, so the job must run then (#987).
	location, err := time.LoadLocation("Europe/Berlin")
	require.NoError(t, err)
	atTimes := NewAtTimes(NewAtTime(2, 30, 0))
	adjusted := time.Date(2026, 3, 29, 3, 30, 0, 0, location)
	tests := []struct {
		name       string
		definition JobDefinition
		lastRun    time.Time
		afterGap   time.Time
	}{
		{"daily", DailyJob(1, atTimes), time.Date(2026, 3, 28, 2, 30, 0, 0, location), time.Date(2026, 3, 30, 2, 30, 0, 0, location)},
		{"weekly", WeeklyJob(1, NewWeekdays(time.Sunday), atTimes), time.Date(2026, 3, 22, 2, 30, 0, 0, location), time.Date(2026, 4, 5, 2, 30, 0, 0, location)},
		{"monthly", MonthlyJob(1, NewDaysOfTheMonth(29), atTimes), time.Date(2026, 1, 29, 2, 30, 0, 0, location), time.Date(2026, 4, 29, 2, 30, 0, 0, location)},
		{"cron", CronJob("30 2 * * *", false), time.Date(2026, 3, 28, 2, 30, 0, 0, location), time.Date(2026, 3, 30, 2, 30, 0, 0, location)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			j := &internalJob{daylightSavingsTimePolicy: DaylightSavingsTimeRunAfterTransition}
			require.NoError(t, tt.definition.setup(j, location, tt.lastRun))
			next := j.next(tt.lastRun)
			require.Equal(t, adjusted, next)
			require.Equal(t, tt.afterGap, j.next(next))
		})
	}
}

func TestSchedulerNextRunsMidnightGap(t *testing.T) {
	location, err := time.LoadLocation("America/Santiago")
	require.NoError(t, err)
	clock := clockwork.NewFakeClockAt(time.Date(2026, 9, 4, 12, 0, 0, 0, location))
	s, err := NewScheduler(WithClock(clock), WithLocation(location))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Shutdown()) })
	j, err := s.NewJob(DailyJob(1, NewAtTimes(NewAtTime(0, 30, 0))), NewTask(func() {}))
	require.NoError(t, err)
	s.Start()
	next, err := j.NextRuns(4)
	require.NoError(t, err)
	require.Equal(t, []time.Time{
		time.Date(2026, 9, 5, 0, 30, 0, 0, location),
		time.Date(2026, 9, 6, 1, 30, 0, 0, location),
		time.Date(2026, 9, 7, 0, 30, 0, 0, location),
		time.Date(2026, 9, 8, 0, 30, 0, 0, location),
	}, next)
}

func BenchmarkMonthlyJob_next(b *testing.B) {
	at := []time.Time{time.Date(0, 0, 0, 5, 30, 0, 0, time.UTC)}
	lastRun := time.Date(2026, 6, 15, 10, 30, 0, 0, time.UTC)
	tests := []struct {
		name    string
		job     monthlyJob
		lastRun time.Time
	}{
		{"same month", monthlyJob{interval: 1, days: []int{20}, atTimes: at}, lastRun},
		{"next month", monthlyJob{interval: 1, days: []int{1, 5, 10}, atTimes: at}, lastRun},
		{"days from end", monthlyJob{interval: 1, days: []int{3}, daysFromEnd: []int{-1, -3}, atTimes: at}, lastRun},
		{"31st every 12 months", monthlyJob{interval: 12, days: []int{31}, atTimes: at}, time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)},
	}
	for _, tt := range tests {
		b.Run(tt.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_ = tt.job.next(tt.lastRun)
			}
		})
	}
}

func TestJobNextRunsDoesNotExposeSchedulerStorage(t *testing.T) {
	for _, count := range []int{1, 2} {
		t.Run(fmt.Sprintf("count_%d", count), func(t *testing.T) {
			now := time.Date(2026, time.November, 17, 12, 0, 0, 0, time.UTC)
			s, err := NewScheduler(WithClock(clockwork.NewFakeClockAt(now)))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, s.Shutdown()) })
			j, err := s.NewJob(DurationJob(time.Hour), NewTask(func() {}))
			require.NoError(t, err)
			s.Start()
			first, err := j.NextRuns(count)
			require.NoError(t, err)
			require.Len(t, first, count)
			expected := first[0]
			first[0] = now.Add(-time.Hour)
			next, err := j.NextRun()
			require.NoError(t, err)
			require.Equal(t, expected, next)
			second, err := j.NextRuns(count)
			require.NoError(t, err)
			require.Equal(t, expected, second[0])
		})
	}
}

func TestJobNextRunsOwnsQueuedResults(t *testing.T) {
	for _, count := range []int{1, 2, 3} {
		t.Run(fmt.Sprintf("count_%d", count), func(t *testing.T) {
			now := time.Date(2026, time.November, 17, 12, 0, 0, 0, time.UTC)
			expected := []time.Time{now.Add(time.Hour), now.Add(2 * time.Hour)}
			queued := append([]time.Time(nil), expected...)
			requests := make(chan *jobOutRequest)
			j := job{id: uuid.New(), jobOutRequest: requests}
			done := make(chan struct{})
			go func() {
				defer close(done)
				request := <-requests
				request.outChan <- internalJob{
					id:            j.id,
					jobSchedule:   &durationJob{duration: time.Hour},
					nextScheduled: queued,
				}
				close(request.outChan)
			}()
			runs, err := j.NextRuns(count)
			<-done
			require.NoError(t, err)
			require.Len(t, runs, count)
			require.Equal(t, expected[:min(count, len(expected))], runs[:min(count, len(expected))])
			if count > len(expected) {
				require.Equal(t, now.Add(3*time.Hour), runs[2])
			}
			runs[count-1] = time.Time{}
			require.Equal(t, expected, queued, "returned values must not change queued times")
		})
	}
}
