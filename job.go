//go:generate mockgen -destination=mocks/job.go -package=gocronmocks . Job
package gocron

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"github.com/robfig/cron/v3"
)

// DaylightSavingsTimePolicy defines the behavior when a scheduled wall-clock time falls
// within a Daylight Saving Time spring-forward gap (i.e., the time does
// not exist because clocks jumped forward).
type DaylightSavingsTimePolicy int

const (
	// DaylightSavingsTimeDefault preserves the existing behavior for each job type:
	// CronJob skips to the next valid occurrence; DailyJob, WeeklyJob,
	// and MonthlyJob run at the clock-adjusted time after the transition.
	DaylightSavingsTimeDefault DaylightSavingsTimePolicy = iota

	// DaylightSavingsTimeSkip causes the scheduler to skip any occurrence whose
	// wall-clock time falls within a Daylight Saving Time spring-forward gap.
	// The job will wait for its next regularly scheduled occurrence.
	DaylightSavingsTimeSkip

	// DaylightSavingsTimeRunAfterTransition causes the scheduler to run the job at
	// the clock-adjusted time immediately following the Daylight Saving Time
	// spring-forward transition when its scheduled wall-clock time
	// does not exist.
	// For CronJob, this adjustment applies to the default cron implementation;
	// custom Cron implementations control spring-forward behavior through Next.
	DaylightSavingsTimeRunAfterTransition
)

// internalJob stores the information needed by the scheduler
// to manage scheduling, starting and stopping the job
type internalJob struct {
	jobSchedule

	ctx                       context.Context
	parentCtx                 context.Context
	cancel                    context.CancelFunc
	id                        uuid.UUID
	name                      string
	tags                      []string
	cron                      Cron
	daylightSavingsTimePolicy DaylightSavingsTimePolicy

	// nextScheduled holds upcoming scheduled invocation times for the
	// job. Ordered ascending by wall-clock instant (see ascendingTime).
	// Job.NextRun and Job.NextRuns rely on this invariant. All
	// mutations must go through insertNextScheduled or the filter
	// helpers in the scheduler; do NOT append directly.
	//
	// As some jobs may queue up, it's possible to have multiple
	// nextScheduled times.
	nextScheduled []time.Time

	lastRun             time.Time
	lastRunStartedAt    time.Time
	lastRunCompletedAt  time.Time
	function            any
	parameters          []any
	timer               clockwork.Timer
	singletonMode       bool
	singletonLimitMode  LimitMode
	limitRunsTo         *limitRunsTo
	startTime           time.Time
	configuredStartTime time.Time
	startImmediately    bool
	scheduleGen         uint64
	// startAtGrace is the maximum tolerated lateness for the first
	// scheduled run. If the scheduler dispatches a job and finds that
	// the computed first-run time has already passed, the run fires
	// immediately at the current time when now-firstRun <= startAtGrace,
	// and is otherwise treated as exhausted (strict behavior, preserved
	// as the default when startAtGrace is 0). See WithStartAtGrace.
	startAtGrace           time.Duration
	stopTime               time.Time
	intervalFromCompletion bool
	// event listeners
	afterJobRuns                        func(jobID uuid.UUID, jobName string)
	beforeJobRuns                       func(jobID uuid.UUID, jobName string)
	beforeJobRunsSkipIfBeforeFuncErrors func(jobID uuid.UUID, jobName string) error
	afterJobRunsWithError               func(jobID uuid.UUID, jobName string, err error)
	afterJobRunsWithPanic               func(jobID uuid.UUID, jobName string, recoverData any)
	afterLockError                      func(jobID uuid.UUID, jobName string, err error)
	disabledLocker                      bool

	locker Locker
}

// stop is used to stop the job's timer and cancel the context
// stopping the timer is critical for cleaning up jobs that are
// sleeping in a time.AfterFunc timer when the job is being stopped.
// cancelling the context keeps the executor from continuing to try
// and run the job.
func (j *internalJob) stop() {
	if j.timer != nil {
		j.timer.Stop()
	}
	j.cancel()
}

func (j *internalJob) stopTimeReached(now time.Time) bool {
	if j.stopTime.IsZero() {
		return false
	}
	return j.stopTime.Before(now)
}

// pruneStaleScheduled removes any entries in j.nextScheduled that are
// at or before now (i.e. no longer upcoming). The remaining entries
// keep their ascending-time ordering; see the docstring on
// internalJob.nextScheduled.
//
// Callers of Job.NextRuns() receive a subslice of j.nextScheduled
// and read from it on their own goroutine. This function therefore
// MUST allocate a fresh backing array rather than reusing the
// existing one via j.nextScheduled[:0]; otherwise concurrent reads
// from previously-returned subslices race with our writes. This is
// verified by TestScheduler_NextRuns_ReturnsAscendingAfterRescheduleCycles
// under -race.
func (j *internalJob) pruneStaleScheduled(now time.Time) {
	var kept []time.Time
	for _, t := range j.nextScheduled {
		if t.After(now) {
			kept = append(kept, t)
		}
	}
	j.nextScheduled = kept
}

// task stores the function and parameters
// that are actually run when the job is executed.
type task struct {
	function   any
	parameters []any
}

// Task defines a function that returns the task
// function and parameters.
type Task func() task

// NewTask provides the job's task function and parameters.
// If you set the first argument of your Task func to be a context.Context,
// gocron will pass in a context (either the default Job context, or one
// provided via WithContext) to the job and will cancel the context on shutdown.
// This allows you to listen for and handle cancellation within your job.
func NewTask(function any, parameters ...any) Task {
	return func() task {
		return task{
			function:   function,
			parameters: parameters,
		}
	}
}

// limitRunsTo is used for managing the number of runs
// when the user only wants the job to run a certain
// number of times and then be removed from the scheduler.
type limitRunsTo struct {
	limit    uint
	runCount uint
}

// -----------------------------------------------
// -----------------------------------------------
// --------------- Custom Cron -------------------
// -----------------------------------------------
// -----------------------------------------------

// Cron defines the interface that must be
// implemented to provide a custom cron implementation for
// the job. Pass in the implementation using the JobOption WithCronImplementation.
//
// IsValid parses crontab and returns nil if it is a syntactically valid
// expression with at least one future run relative to now. Implementations
// SHOULD honor the location argument as the default timezone, but MAY be
// overridden by an explicit timezone prefix on the crontab itself (see the
// defaultCron.IsValid docstring for the precedence rules gocron ships with).
//
// Next returns the next scheduled run after lastRun. Callers assume the
// returned time is strictly after lastRun; returning lastRun or an earlier
// value can cause the scheduler to spin.
//
// If a custom implementation caches parsed state in IsValid for later
// use by Next, it must either be safe for concurrent use across the
// goroutines that call NewJob/Update, next-computation in the
// scheduler, and Job.NextRuns from user code, or the caller must
// supply a fresh instance per job via WithCronImplementation. The
// default implementation is cloned per job automatically to avoid
// aliasing when the same JobDefinition is reused across NewJob calls.
type Cron interface {
	IsValid(crontab string, location *time.Location, now time.Time) error
	Next(lastRun time.Time) time.Time
}

// -----------------------------------------------
// -----------------------------------------------
// --------------- Job Variants ------------------
// -----------------------------------------------
// -----------------------------------------------

// JobDefinition defines the interface that must be
// implemented to create a job from the definition.
type JobDefinition interface {
	setup(j *internalJob, l *time.Location, now time.Time) error
}

// Default cron implementation

func newDefaultCronImplementation(withSeconds bool) Cron {
	return &defaultCron{
		withSeconds: withSeconds,
	}
}

// NewDefaultCron returns the default cron implementation for use outside the
// scheduling of a job. For example, validating crontab syntax before passing to the
// NewJob function.
func NewDefaultCron(cronStatementsIncludeSeconds bool) Cron {
	return &defaultCron{
		withSeconds: cronStatementsIncludeSeconds,
	}
}

var _ Cron = (*defaultCron)(nil)

type defaultCron struct {
	cronSchedule cron.Schedule
	withSeconds  bool
}

// IsValid parses crontab against the given location.
//
// Timezone precedence:
//  1. If crontab starts with "TZ=" or "CRON_TZ=", that prefix wins and
//     the location argument is ignored.
//  2. Otherwise the location is prepended as "CRON_TZ=<location.String()>".
//     location.String() is used verbatim (e.g. "UTC", "America/New_York",
//     "Local"). Some platforms/locales may report location names that
//     robfig/cron does not accept; callers who need portability should
//     supply a standard IANA zone via WithLocation.
//
// Returns ErrCronJobParse (wrapping the parser's error) on syntactic
// failure, or ErrCronJobInvalid when the crontab parses but produces
// no future run relative to now (e.g. a one-shot expression already in
// the past).
func (c *defaultCron) IsValid(crontab string, location *time.Location, now time.Time) error {
	var withLocation string
	if strings.HasPrefix(crontab, "TZ=") || strings.HasPrefix(crontab, "CRON_TZ=") {
		withLocation = crontab
	} else {
		// since the user didn't provide a timezone default to the location
		// passed in by the scheduler. Default: time.Local
		withLocation = fmt.Sprintf("CRON_TZ=%s %s", location.String(), crontab)
	}

	var (
		cronSchedule cron.Schedule
		err          error
	)

	if c.withSeconds {
		p := cron.NewParser(cron.SecondOptional | cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)
		cronSchedule, err = p.Parse(withLocation)
	} else {
		cronSchedule, err = cron.ParseStandard(withLocation)
	}
	if err != nil {
		return errors.Join(ErrCronJobParse, err)
	}
	if cronSchedule.Next(now).IsZero() {
		return ErrCronJobInvalid
	}
	c.cronSchedule = cronSchedule
	return nil
}

func (c *defaultCron) Next(lastRun time.Time) time.Time {
	return c.cronSchedule.Next(lastRun)
}

// default cron job implementation
var _ JobDefinition = (*cronJobDefinition)(nil)

type cronJobDefinition struct {
	crontab string
	cron    Cron
}

func (c cronJobDefinition) setup(j *internalJob, location *time.Location, now time.Time) error {
	cronImpl := c.cron
	if j.cron != nil {
		cronImpl = j.cron
	} else if dc, ok := cronImpl.(*defaultCron); ok {
		// Give each job its own defaultCron so parsing state written
		// by IsValid isn't shared across jobs derived from the same
		// JobDefinition, and isn't concurrently mutated by later
		// setups (e.g. Update) while another goroutine is reading
		// through Job.NextRuns.
		cronImpl = &defaultCron{withSeconds: dc.withSeconds}
	}

	if err := cronImpl.IsValid(c.crontab, location, now); err != nil {
		return err
	}

	j.jobSchedule = &cronJob{crontab: c.crontab, cronSchedule: cronImpl, daylightSavingsTimePolicy: j.daylightSavingsTimePolicy}
	return nil
}

// CronJob defines a new job using the crontab syntax: `* * * * *`.
// An optional 6th field can be used at the beginning if withSeconds
// is set to true: `* * * * * *`.
// The timezone can be set on the Scheduler using WithLocation, or in the
// crontab in the form `TZ=America/Chicago * * * * *` or
// `CRON_TZ=America/Chicago * * * * *`
func CronJob(crontab string, withSeconds bool) JobDefinition {
	return cronJobDefinition{
		crontab: crontab,
		cron:    newDefaultCronImplementation(withSeconds),
	}
}

var _ JobDefinition = (*durationJobDefinition)(nil)

type durationJobDefinition struct {
	duration time.Duration
}

func (d durationJobDefinition) setup(j *internalJob, _ *time.Location, _ time.Time) error {
	if d.duration == 0 {
		return ErrDurationJobIntervalZero
	}
	if d.duration < 0 {
		return ErrDurationJobIntervalNegative
	}
	j.jobSchedule = &durationJob{duration: d.duration}
	return nil
}

// DurationJob defines a new job using time.Duration
// for the interval.
func DurationJob(duration time.Duration) JobDefinition {
	return durationJobDefinition{
		duration: duration,
	}
}

var _ JobDefinition = (*durationRandomJobDefinition)(nil)

type durationRandomJobDefinition struct {
	min, max time.Duration
}

func (d durationRandomJobDefinition) setup(j *internalJob, _ *time.Location, _ time.Time) error {
	if d.min >= d.max {
		return ErrDurationRandomJobMinMax
	}

	if d.min <= 0 || d.max <= 0 {
		return ErrDurationRandomJobPositive
	}

	j.jobSchedule = &durationRandomJob{
		min: d.min,
		max: d.max,
	}
	return nil
}

// DurationRandomJob defines a new job that runs on a random interval
// between the min and max duration values provided.
//
// To achieve a similar behavior as tools that use a splay/jitter technique
// consider the median value as the baseline and the difference between the
// max-median or median-min as the splay/jitter.
//
// For example, if you want a job to run every 5 minutes, but want to add
// up to 1 min of jitter to the interval, you could use
// DurationRandomJob(4*time.Minute, 6*time.Minute)
func DurationRandomJob(minDuration, maxDuration time.Duration) JobDefinition {
	return durationRandomJobDefinition{
		min: minDuration,
		max: maxDuration,
	}
}

// DailyJob runs the job on the interval of days, and at the set times.
// By default, the job will start the next available day, considering the last run to be now,
// and the time and day based on the interval and times you input. This means, if you
// select an interval greater than 1, your job by default will run X (interval) days from now
// if there are no atTimes left in the current day. You can use WithStartAt to tell the
// scheduler to start the job sooner.
func DailyJob(interval uint, atTimes AtTimes) JobDefinition {
	return dailyJobDefinition{
		interval: interval,
		atTimes:  atTimes,
	}
}

var _ JobDefinition = (*dailyJobDefinition)(nil)

type dailyJobDefinition struct {
	interval uint
	atTimes  AtTimes
}

func (d dailyJobDefinition) setup(j *internalJob, location *time.Location, _ time.Time) error {
	atTimesDate, err := convertAtTimesToDateTime(d.atTimes, location)
	switch {
	case errors.Is(err, errAtTimesNil):
		return ErrDailyJobAtTimesNil
	case errors.Is(err, errAtTimeNil):
		return ErrDailyJobAtTimeNil
	case errors.Is(err, errAtTimeHours):
		return ErrDailyJobHours
	case errors.Is(err, errAtTimeMinSec):
		return ErrDailyJobMinutesSeconds
	}

	if d.interval == 0 {
		return ErrDailyJobZeroInterval
	}

	ds := dailyJob{
		interval:                  d.interval,
		atTimes:                   atTimesDate,
		daylightSavingsTimePolicy: j.daylightSavingsTimePolicy,
		location:                  location,
	}
	j.jobSchedule = ds
	return nil
}

var _ JobDefinition = (*weeklyJobDefinition)(nil)

type weeklyJobDefinition struct {
	interval      uint
	daysOfTheWeek Weekdays
	atTimes       AtTimes
}

func (w weeklyJobDefinition) setup(j *internalJob, location *time.Location, _ time.Time) error {
	var ws weeklyJob
	if w.interval == 0 {
		return ErrWeeklyJobZeroInterval
	}
	ws.interval = w.interval

	if w.daysOfTheWeek == nil {
		return ErrWeeklyJobDaysOfTheWeekNil
	}

	daysOfTheWeek := slices.Clone(w.daysOfTheWeek())
	for _, day := range daysOfTheWeek {
		if day < time.Sunday || day > time.Saturday {
			return ErrWeeklyJobDaysOfTheWeek
		}
	}
	slices.Sort(daysOfTheWeek)
	ws.daysOfWeek = daysOfTheWeek

	atTimesDate, err := convertAtTimesToDateTime(w.atTimes, location)
	switch {
	case errors.Is(err, errAtTimesNil):
		return ErrWeeklyJobAtTimesNil
	case errors.Is(err, errAtTimeNil):
		return ErrWeeklyJobAtTimeNil
	case errors.Is(err, errAtTimeHours):
		return ErrWeeklyJobHours
	case errors.Is(err, errAtTimeMinSec):
		return ErrWeeklyJobMinutesSeconds
	}
	ws.atTimes = atTimesDate
	ws.daylightSavingsTimePolicy = j.daylightSavingsTimePolicy
	ws.location = location

	j.jobSchedule = ws
	return nil
}

// Weekdays defines a function that returns a list of week days.
type Weekdays func() []time.Weekday

// NewWeekdays provide the days of the week the job should run.
func NewWeekdays(weekday time.Weekday, weekdays ...time.Weekday) Weekdays {
	return func() []time.Weekday {
		return append([]time.Weekday{weekday}, weekdays...)
	}
}

// WeeklyJob runs the job on the interval of weeks, on the specific days of the week
// specified, and at the set times.
//
// By default, the job will start the next available day, considering the last run to be now,
// and the time and day based on the interval, days and times you input. This means, if you
// select an interval greater than 1, your job by default will run X (interval) weeks from now
// if there are no daysOfTheWeek left in the current week. You can use WithStartAt to tell the
// scheduler to start the job sooner.
func WeeklyJob(interval uint, daysOfTheWeek Weekdays, atTimes AtTimes) JobDefinition {
	return weeklyJobDefinition{
		interval:      interval,
		daysOfTheWeek: daysOfTheWeek,
		atTimes:       atTimes,
	}
}

var _ JobDefinition = (*monthlyJobDefinition)(nil)

type monthlyJobDefinition struct {
	interval       uint
	daysOfTheMonth DaysOfTheMonth
	atTimes        AtTimes
}

func (m monthlyJobDefinition) setup(j *internalJob, location *time.Location, _ time.Time) error {
	var ms monthlyJob
	if m.interval == 0 {
		return ErrMonthlyJobZeroInterval
	}
	ms.interval = m.interval

	if m.daysOfTheMonth == nil {
		return ErrMonthlyJobDaysNil
	}

	var daysStart, daysEnd []int
	for _, day := range m.daysOfTheMonth() {
		if day > 31 || day == 0 || day < -31 {
			return ErrMonthlyJobDays
		}
		if day > 0 {
			daysStart = append(daysStart, day)
		} else {
			daysEnd = append(daysEnd, day)
		}
	}
	daysStart = removeSliceDuplicatesInt(daysStart)
	ms.days = daysStart

	daysEnd = removeSliceDuplicatesInt(daysEnd)
	ms.daysFromEnd = daysEnd

	atTimesDate, err := convertAtTimesToDateTime(m.atTimes, location)
	switch {
	case errors.Is(err, errAtTimesNil):
		return ErrMonthlyJobAtTimesNil
	case errors.Is(err, errAtTimeNil):
		return ErrMonthlyJobAtTimeNil
	case errors.Is(err, errAtTimeHours):
		return ErrMonthlyJobHours
	case errors.Is(err, errAtTimeMinSec):
		return ErrMonthlyJobMinutesSeconds
	}
	ms.atTimes = atTimesDate
	ms.daylightSavingsTimePolicy = j.daylightSavingsTimePolicy
	ms.location = location

	j.jobSchedule = ms
	return nil
}

type days []int

// DaysOfTheMonth defines a function that returns a list of days.
type DaysOfTheMonth func() days

// NewDaysOfTheMonth provide the days of the month the job should
// run. The days can be positive 1 to 31 and/or negative -31 to -1.
// Negative values count backwards from the end of the month.
// For example: -1 == the last day of the month.
//
//	-5 == 5 days before the end of the month.
func NewDaysOfTheMonth(day int, moreDays ...int) DaysOfTheMonth {
	return func() days {
		return append([]int{day}, moreDays...)
	}
}

type atTime struct {
	hours, minutes, seconds uint
}

func (a atTime) time(location *time.Location) time.Time {
	return time.Date(0, 0, 0, int(a.hours), int(a.minutes), int(a.seconds), 0, location)
}

// TimeFromAtTime is a helper function to allow converting AtTime into a time.Time value
// Note: the time.Time value will have zero values for all Time fields except Hours, Minutes, Seconds.
//
//	For example: time.Date(0, 0, 0, 1, 1, 1, 0, time.UTC)
func TimeFromAtTime(at AtTime, loc *time.Location) time.Time {
	return at().time(loc)
}

// AtTime defines a function that returns the internal atTime
type AtTime func() atTime

// NewAtTime provide the hours, minutes and seconds at which
// the job should be run
func NewAtTime(hours, minutes, seconds uint) AtTime {
	return func() atTime {
		return atTime{hours: hours, minutes: minutes, seconds: seconds}
	}
}

// AtTimes define a list of AtTime
type AtTimes func() []AtTime

// NewAtTimes provide the hours, minutes and seconds at which
// the job should be run
func NewAtTimes(atTime AtTime, atTimes ...AtTime) AtTimes {
	return func() []AtTime {
		return append([]AtTime{atTime}, atTimes...)
	}
}

// MonthlyJob runs the job on the interval of months, on the specific days of the month
// specified, and at the set times. Days of the month can be 1 to 31 or negative (-1 to -31), which
// count backwards from the end of the month. E.g. -1 is the last day of the month.
//
// If a day of the month is selected that does not exist in all months (e.g. 31st)
// any month that does not have that day will be skipped.
//
// By default, the job will start the next available day, considering the last run to be now,
// and the time and month based on the interval, days and times you input.
// This means, if you select an interval greater than 1, your job by default will run
// X (interval) months from now if there are no daysOfTheMonth left in the current month.
// You can use WithStartAt to tell the scheduler to start the job sooner.
//
// Carefully consider your configuration!
//   - For example: an interval of 2 months on the 31st of each month, starting 12/31
//     would skip Feb, April, June, and next run would be in August.
func MonthlyJob(interval uint, daysOfTheMonth DaysOfTheMonth, atTimes AtTimes) JobDefinition {
	return monthlyJobDefinition{
		interval:       interval,
		daysOfTheMonth: daysOfTheMonth,
		atTimes:        atTimes,
	}
}

var _ JobDefinition = (*oneTimeJobDefinition)(nil)

type oneTimeJobDefinition struct {
	startAt OneTimeJobStartAtOption
}

func (o oneTimeJobDefinition) setup(j *internalJob, _ *time.Location, now time.Time) error {
	sortedTimes := append([]time.Time{}, o.startAt(j)...)
	slices.SortStableFunc(sortedTimes, ascendingTime)
	// deduplicate the times
	sortedTimes = slices.CompactFunc(sortedTimes, time.Time.Equal)
	// keep only schedules that are in the future
	idx, found := slices.BinarySearchFunc(sortedTimes, now, ascendingTime)
	if found {
		idx++
	}
	sortedTimes = sortedTimes[idx:]
	if !j.startImmediately && len(sortedTimes) == 0 {
		return ErrOneTimeJobStartDateTimePast
	}
	if len(sortedTimes) > 0 {
		// Record the earliest scheduled run so downstream scheduling logic
		// (selectStart / selectNewJob / firstRunOrGrace) has a concrete
		// reference point rather than relying on oneTimeJob.next(now) to
		// re-derive it. This matters for WithStartAtGrace, where the fake
		// or wall clock may advance past sortedTimes[0] between setup and
		// dispatch: without this, oneTimeJob.next(now) returns zero (all
		// entries already elapsed) and grace has no drift to measure.
		j.startTime = sortedTimes[0]
	}
	j.jobSchedule = oneTimeJob{sortedTimes: sortedTimes}
	return nil
}

// OneTimeJobStartAtOption defines when the one time job is run
type OneTimeJobStartAtOption func(*internalJob) []time.Time

// OneTimeJobStartImmediately tells the scheduler to run the one time job immediately.
func OneTimeJobStartImmediately() OneTimeJobStartAtOption {
	return func(j *internalJob) []time.Time {
		j.startImmediately = true
		return []time.Time{}
	}
}

// OneTimeJobStartDateTime sets the date & time at which the job should run.
// This datetime must be in the future (according to the scheduler clock).
func OneTimeJobStartDateTime(start time.Time) OneTimeJobStartAtOption {
	return func(_ *internalJob) []time.Time {
		return []time.Time{start}
	}
}

// OneTimeJobStartDateTimes sets the date & times at which the job should run.
// At least one of the date/times must be in the future (according to the scheduler clock).
func OneTimeJobStartDateTimes(times ...time.Time) OneTimeJobStartAtOption {
	return func(_ *internalJob) []time.Time {
		return times
	}
}

// OneTimeJob is to run a job once at a specified time and not on
// any regular schedule.
func OneTimeJob(startAt OneTimeJobStartAtOption) JobDefinition {
	return oneTimeJobDefinition{
		startAt: startAt,
	}
}

// -----------------------------------------------
// -----------------------------------------------
// ----------------- Job Options -----------------
// -----------------------------------------------
// -----------------------------------------------

// JobOption defines the constructor for job options.
type JobOption func(*internalJob, time.Time) error

// WithDistributedJobLocker sets the locker to be used by multiple
// Scheduler instances to ensure that only one instance of each
// job is run.
func WithDistributedJobLocker(locker Locker) JobOption {
	return func(j *internalJob, _ time.Time) error {
		if locker == nil {
			return ErrWithDistributedJobLockerNil
		}
		j.locker = locker
		return nil
	}
}

// WithDisabledDistributedJobLocker disables the distributed job locker.
// This is useful when a global distributed locker has been set on the scheduler
// level using WithDistributedLocker and need to be disabled for specific jobs.
func WithDisabledDistributedJobLocker(disabled bool) JobOption {
	return func(j *internalJob, _ time.Time) error {
		j.disabledLocker = disabled
		return nil
	}
}

// WithEventListeners sets the event listeners that should be
// run for the job.
func WithEventListeners(eventListeners ...EventListener) JobOption {
	return func(j *internalJob, _ time.Time) error {
		for _, eventListener := range eventListeners {
			if err := eventListener(j); err != nil {
				return err
			}
		}
		return nil
	}
}

// WithLimitedRuns limits the number of executions of this job to n.
// Upon reaching the limit, the job is removed from the scheduler.
func WithLimitedRuns(limit uint) JobOption {
	return func(j *internalJob, _ time.Time) error {
		if limit == 0 {
			return ErrWithLimitedRunsZero
		}
		j.limitRunsTo = &limitRunsTo{
			limit:    limit,
			runCount: 0,
		}
		return nil
	}
}

// WithName sets the name of the job. Name provides
// a human-readable identifier for the job.
func WithName(name string) JobOption {
	return func(j *internalJob, _ time.Time) error {
		if name == "" {
			return ErrWithNameEmpty
		}
		j.name = name
		return nil
	}
}

// WithCronImplementation sets the custom Cron implementation for the job.
// This is only utilized for the CronJob type.
func WithCronImplementation(c Cron) JobOption {
	return func(j *internalJob, _ time.Time) error {
		j.cron = c
		return nil
	}
}

// WithDaylightSavingsTimePolicy configures how a job handles Daylight Saving Time
// spring-forward gaps. When a job's scheduled wall-clock time falls
// within a Daylight Saving Time gap (e.g., 2:30 AM when clocks jump from 2:00 AM to
// 3:00 AM), this policy determines whether the job is skipped or
// run at the adjusted time after the transition.
//
// This option is relevant for CronJob, DailyJob, WeeklyJob, and
// MonthlyJob. Duration-based jobs (DurationJob, DurationRandomJob)
// are not affected by Daylight Saving Time gaps as they schedule based on elapsed time.
func WithDaylightSavingsTimePolicy(policy DaylightSavingsTimePolicy) JobOption {
	return func(j *internalJob, _ time.Time) error {
		j.daylightSavingsTimePolicy = policy
		return nil
	}
}

// WithSingletonMode keeps the job from running again if it is already running.
// This is useful for jobs that should not overlap, and that occasionally
// (but not consistently) run longer than the interval between job runs.
func WithSingletonMode(mode LimitMode) JobOption {
	return func(j *internalJob, _ time.Time) error {
		j.singletonMode = true
		j.singletonLimitMode = mode
		return nil
	}
}

// WithIntervalFromCompletion configures the job to calculate the next run time
// from the job's completion time rather than its scheduled start time.
// This ensures consistent rest periods between job executions regardless of
// how long each execution takes.
//
// By default (without this option), a job scheduled to run every N time units
// will start N time units after its previous scheduled start time. For example,
// if a job is scheduled to run every 5 minutes starting at 09:00 and takes 2 minutes
// to complete, the next run will start at 09:05 (5 minutes from 09:00), giving
// only 3 minutes of rest between completion and the next start.
//
// With this option enabled, the next run will start N time units after the job
// completes. Using the same example, if the job completes at 09:02, the next run
// will start at 09:07 (5 minutes from 09:02), ensuring a full 5 minutes of rest.
//
// Note: This option only makes sense with interval-based jobs (DurationJob, DurationRandomJob).
// For time-based jobs (CronJob, DailyJob, etc.) that run at specific times, this option
// will be ignored as those jobs are inherently scheduled at fixed times.
//
// Example:
//
//	s.NewJob(
//	    gocron.DurationJob(5*time.Minute),
//	    gocron.NewTask(func() {
//	        // Job that takes variable time to complete
//	        doWork()
//	    }),
//	    gocron.WithIntervalFromCompletion(),
//	)
//
// In this example, no matter how long doWork() takes, there will always be
// exactly 5 minutes between when it completes and when it starts again.
func WithIntervalFromCompletion() JobOption {
	return func(j *internalJob, _ time.Time) error {
		j.intervalFromCompletion = true
		return nil
	}
}

// WithStartAt sets the option for starting the job at
// a specific datetime.
func WithStartAt(option StartAtOption) JobOption {
	return func(j *internalJob, now time.Time) error {
		return option(j, now)
	}
}

// WithStartAtGrace configures the maximum tolerated lateness for the
// job's first scheduled run. It is a robustness knob for jobs whose
// scheduled first-run time may already have passed by the time the
// scheduler dispatches them.
//
// NewJob validates and enqueues a job synchronously, but the scheduler
// dispatch loop processes new jobs asynchronously. Under load
// (heavy LimitModeWait queues, GC pauses, event storms) or with race-y
// scheduling patterns such as
//
//	OneTimeJob(OneTimeJobStartDateTime(time.Now().Add(randomDelay)))
//
// dispatch can lag past the intended start time. Without a grace
// setting the scheduler treats the missed first run as exhausted and
// silently removes the job (see issue #943 for the workload that
// motivated this option).
//
// Semantics:
//   - Applies to the FIRST scheduled run only. Subsequent runs of
//     recurring schedules follow the schedule's normal next()
//     progression.
//   - When dispatch observes firstRun.Before(now):
//   - if now.Sub(firstRun) <= grace, the job fires immediately at
//     the current time (the original firstRun is preserved on the
//     job for observability via Job.NextRun / event listeners);
//   - otherwise the job is treated as exhausted (existing behavior).
//   - A grace-triggered fire still respects stopTime: if stopTime has
//     already passed, the job is removed rather than fired.
//   - A grace-triggered fire still respects LimitMode: the run enters
//     the executor queue like any other dispatch.
//   - No catch-up is performed for recurring schedules. If the
//     scheduler was down long enough to miss multiple cron ticks, at
//     most one grace-triggered fire happens on startup, and the
//     schedule resumes from schedule.Next(now).
//
// Default: 0 (strict — any past first-run time at dispatch is treated
// as exhausted). A negative value returns ErrWithStartAtGraceNegative.
func WithStartAtGrace(grace time.Duration) JobOption {
	return func(j *internalJob, _ time.Time) error {
		if grace < 0 {
			return ErrWithStartAtGraceNegative
		}
		j.startAtGrace = grace
		return nil
	}
}

// StartAtOption defines options for starting the job
type StartAtOption func(*internalJob, time.Time) error

// WithStartImmediately tells the scheduler to run the job immediately
// regardless of the type or schedule of job. After this immediate run
// the job is scheduled from this time based on the job definition.
func WithStartImmediately() StartAtOption {
	return func(j *internalJob, _ time.Time) error {
		j.startImmediately = true
		// replace a start time set by an earlier option, e.g. a global one
		j.startTime = time.Time{}
		j.configuredStartTime = time.Time{}
		return nil
	}
}

// WithStartDateTime sets the first date & time at which the job should run.
// This datetime must be in the future.
func WithStartDateTime(start time.Time) StartAtOption {
	return func(j *internalJob, now time.Time) error {
		if start.IsZero() || start.Before(now) {
			return ErrWithStartDateTimePast
		}
		if !j.stopTime.IsZero() && j.stopTime.Before(start) {
			return ErrStartTimeLaterThanEndTime
		}
		j.startTime = start
		j.configuredStartTime = start
		// replace WithStartImmediately set by an earlier option, e.g. a global one
		j.startImmediately = false
		return nil
	}
}

// WithStartDateTimePast sets the first date & time at which the job should run
// from a time in the past. This is useful when you want to backdate
// the start time of a job to a time in the past, for example
// if you want to start a job from a specific date in the past
// and have it run on its schedule from then.
// The start time can be in the past, but not zero.
// If the start time is in the future, it behaves the same as WithStartDateTime.
func WithStartDateTimePast(start time.Time) StartAtOption {
	return func(j *internalJob, _ time.Time) error {
		if start.IsZero() {
			return ErrWithStartDateTimePastZero
		}
		if !j.stopTime.IsZero() && j.stopTime.Before(start) {
			return ErrStartTimeLaterThanEndTime
		}
		j.startTime = start
		j.configuredStartTime = start
		j.startImmediately = false
		return nil
	}
}

// WithStopAt sets the option for stopping the job from running
// after the specified time.
func WithStopAt(option StopAtOption) JobOption {
	return func(j *internalJob, now time.Time) error {
		return option(j, now)
	}
}

// StopAtOption defines options for stopping the job
type StopAtOption func(*internalJob, time.Time) error

// WithStopDateTime sets the final date & time after which the job should stop.
// This must be in the future and should be after the startTime (if specified).
// A run that would start at or after the stop time is not scheduled, so the
// job's final run is the last one before the stop time.
func WithStopDateTime(end time.Time) StopAtOption {
	return func(j *internalJob, now time.Time) error {
		if end.IsZero() || end.Before(now) {
			return ErrWithStopDateTimePast
		}
		if end.Before(j.startTime) {
			return ErrStopTimeEarlierThanStartTime
		}
		j.stopTime = end
		return nil
	}
}

// WithTags sets the tags for the job. Tags provide
// a way to identify jobs by a set of tags and remove
// multiple jobs by tag.
func WithTags(tags ...string) JobOption {
	return func(j *internalJob, _ time.Time) error {
		j.tags = slices.Clone(tags)
		return nil
	}
}

// WithIdentifier sets the identifier for the job. The identifier
// is used to uniquely identify the job and is used for logging
// and metrics.
func WithIdentifier(id uuid.UUID) JobOption {
	return func(j *internalJob, _ time.Time) error {
		if id == uuid.Nil {
			return ErrWithIdentifierNil
		}

		j.id = id
		return nil
	}
}

// WithContext sets the parent context for the job.
// If you set the first argument of your Task func to be a context.Context,
// gocron will pass in the provided context to the job and will cancel the
// context on shutdown. If you cancel the context the job will no longer be
// scheduled as well. This allows you to both control the job via a context
// and listen for and handle cancellation within your job.
func WithContext(ctx context.Context) JobOption {
	return func(j *internalJob, _ time.Time) error {
		if ctx == nil {
			return ErrWithContextNil
		}
		j.parentCtx = ctx
		return nil
	}
}

// -----------------------------------------------
// -----------------------------------------------
// ------------- Job Event Listeners -------------
// -----------------------------------------------
// -----------------------------------------------

// EventListener defines the constructor for event
// listeners that can be used to listen for job events.
type EventListener func(*internalJob) error

// BeforeJobRuns is used to listen for when a job is about to run and
// then run the provided function.
func BeforeJobRuns(eventListenerFunc func(jobID uuid.UUID, jobName string)) EventListener {
	return func(j *internalJob) error {
		if eventListenerFunc == nil {
			return ErrEventListenerFuncNil
		}
		j.beforeJobRuns = eventListenerFunc
		return nil
	}
}

// BeforeJobRunsSkipIfBeforeFuncErrors is used to listen for when a job is about to run and
// then runs the provided function. If the provided function returns an error, the job will be
// rescheduled and the current run will be skipped.
func BeforeJobRunsSkipIfBeforeFuncErrors(eventListenerFunc func(jobID uuid.UUID, jobName string) error) EventListener {
	return func(j *internalJob) error {
		if eventListenerFunc == nil {
			return ErrEventListenerFuncNil
		}
		j.beforeJobRunsSkipIfBeforeFuncErrors = eventListenerFunc
		return nil
	}
}

// AfterJobRuns is used to listen for when a job has run
// without an error, and then run the provided function.
func AfterJobRuns(eventListenerFunc func(jobID uuid.UUID, jobName string)) EventListener {
	return func(j *internalJob) error {
		if eventListenerFunc == nil {
			return ErrEventListenerFuncNil
		}
		j.afterJobRuns = eventListenerFunc
		return nil
	}
}

// AfterJobRunsWithError is used to listen for when a job has run and
// returned an error, and then run the provided function.
func AfterJobRunsWithError(eventListenerFunc func(jobID uuid.UUID, jobName string, err error)) EventListener {
	return func(j *internalJob) error {
		if eventListenerFunc == nil {
			return ErrEventListenerFuncNil
		}
		j.afterJobRunsWithError = eventListenerFunc
		return nil
	}
}

// AfterJobRunsWithPanic is used to listen for when a job has run and
// returned panicked recover data, and then run the provided function.
func AfterJobRunsWithPanic(eventListenerFunc func(jobID uuid.UUID, jobName string, recoverData any)) EventListener {
	return func(j *internalJob) error {
		if eventListenerFunc == nil {
			return ErrEventListenerFuncNil
		}
		j.afterJobRunsWithPanic = eventListenerFunc
		return nil
	}
}

// AfterLockError is used to when the distributed locker returns an error and
// then run the provided function.
func AfterLockError(eventListenerFunc func(jobID uuid.UUID, jobName string, err error)) EventListener {
	return func(j *internalJob) error {
		if eventListenerFunc == nil {
			return ErrEventListenerFuncNil
		}
		j.afterLockError = eventListenerFunc
		return nil
	}
}

// -----------------------------------------------
// -----------------------------------------------
// ------------- Public Job Schedules ------------
// -----------------------------------------------
// -----------------------------------------------

// JobType is used to determine the type of job.
type JobType int

const (
	// CronJobType defines a job that runs on a cron schedule.
	CronJobType JobType = iota
	// DurationJobType defines a job that runs on a fixed duration interval.
	DurationJobType
	// DurationRandomJobType defines a job that runs on a random duration interval.
	DurationRandomJobType
	// DailyJobType defines a job that runs daily at specified times.
	DailyJobType
	// WeeklyJobType defines a job that runs weekly on specified days and times.
	WeeklyJobType
	// MonthlyJobType defines a job that runs monthly on specified days and times.
	MonthlyJobType
	// OneTimeJobType defines a job that runs once at a specified time.
	OneTimeJobType
)

// JobSchedule defines the interface for the schedule
// information a job uses to determine when to run.
// The underlying type of a JobSchedule can be type-asserted
// to the specific schedule type to get the schedule details.
type JobSchedule interface {
	// JobType returns the type of the job schedule.
	JobType() JobType
}

var _ JobSchedule = CronJobSchedule{}

// CronJobSchedule holds the schedule details for a cron job.
type CronJobSchedule struct {
	// Crontab is the crontab expression used to schedule the job.
	Crontab string
}

// JobType returns the type of the job schedule.
func (c CronJobSchedule) JobType() JobType {
	return CronJobType
}

var _ JobSchedule = DurationJobSchedule{}

// DurationJobSchedule holds the schedule details for a duration job.
type DurationJobSchedule struct {
	// Duration is the interval between job runs.
	Duration time.Duration
}

// JobType returns the type of the job schedule.
func (d DurationJobSchedule) JobType() JobType {
	return DurationJobType
}

var _ JobSchedule = DurationRandomJobSchedule{}

// DurationRandomJobSchedule holds the schedule details for a random duration job.
type DurationRandomJobSchedule struct {
	// Min is the minimum duration between job runs.
	Min time.Duration
	// Max is the maximum duration between job runs.
	Max time.Duration
}

// JobType returns the type of the job schedule.
func (d DurationRandomJobSchedule) JobType() JobType {
	return DurationRandomJobType
}

var _ JobSchedule = DailyJobSchedule{}

// DailyJobSchedule holds the schedule details for a daily job.
type DailyJobSchedule struct {
	// Interval is the number of days between job runs.
	Interval uint
	// AtTimes are the times of day the job should run.
	AtTimes []time.Time
}

// JobType returns the type of the job schedule.
func (d DailyJobSchedule) JobType() JobType {
	return DailyJobType
}

var _ JobSchedule = WeeklyJobSchedule{}

// WeeklyJobSchedule holds the schedule details for a weekly job.
type WeeklyJobSchedule struct {
	// Interval is the number of weeks between job runs.
	Interval uint
	// DaysOfWeek are the days of the week the job should run.
	DaysOfWeek []time.Weekday
	// AtTimes are the times of day the job should run.
	AtTimes []time.Time
}

// JobType returns the type of the job schedule.
func (w WeeklyJobSchedule) JobType() JobType {
	return WeeklyJobType
}

var _ JobSchedule = MonthlyJobSchedule{}

// MonthlyJobSchedule holds the schedule details for a monthly job.
type MonthlyJobSchedule struct {
	// Interval is the number of months between job runs.
	Interval uint
	// Days are the days of the month the job should run.
	// Positive values count from the start of the month (1-31).
	Days []int
	// DaysFromEnd are the days from the end of the month the job should run.
	// These are negative values (-1 is the last day, -2 is the second to last, etc.).
	DaysFromEnd []int
	// AtTimes are the times of day the job should run.
	AtTimes []time.Time
}

// JobType returns the type of the job schedule.
func (m MonthlyJobSchedule) JobType() JobType {
	return MonthlyJobType
}

var _ JobSchedule = OneTimeJobSchedule{}

// OneTimeJobSchedule holds the schedule details for a one-time job.
type OneTimeJobSchedule struct {
	// StartAt are the scheduled start time(s) for the one-time job.
	StartAt []time.Time
}

// JobType returns the type of the job schedule.
func (o OneTimeJobSchedule) JobType() JobType {
	return OneTimeJobType
}

// -----------------------------------------------
// -----------------------------------------------
// ------------- Internal Job Schedules ----------
// -----------------------------------------------
// -----------------------------------------------

type jobSchedule interface {
	next(lastRun time.Time) time.Time
}

func rebindAtTimesLocation(atTimes []time.Time, location *time.Location) []time.Time {
	if len(atTimes) == 0 {
		return nil
	}
	rebound := make([]time.Time, len(atTimes))
	for i, at := range atTimes {
		hour, minute, second := at.Clock()
		rebound[i] = time.Date(0, 0, 0, hour, minute, second, 0, location)
	}
	slices.SortStableFunc(rebound, ascendingTime)
	return rebound
}

// updateJobScheduleLocation returns a fresh copy of js updated for location,
// whether the schedule's fire instants depend on the scheduler's location
// (requiring running timers to be recalculated), and any validation error.
// Live schedules and slices are never mutated in place so concurrent
// Job.NextRuns and Job.Schedule snapshots cannot race and failed location
// changes leave all state untouched. Custom Cron implementations cannot be
// cloned or validated in isolation, so they return
// ErrChangeLocationUnsupportedCron.
func updateJobScheduleLocation(js jobSchedule, location *time.Location, now time.Time) (jobSchedule, bool, error) {
	switch v := js.(type) {
	case *cronJob:
		dc, ok := v.cronSchedule.(*defaultCron)
		if !ok {
			return nil, false, ErrChangeLocationUnsupportedCron
		}
		if strings.HasPrefix(v.crontab, "TZ=") || strings.HasPrefix(v.crontab, "CRON_TZ=") {
			return v, false, nil
		}
		nextCron := &defaultCron{withSeconds: dc.withSeconds}
		if err := nextCron.IsValid(v.crontab, location, now); err != nil {
			return nil, false, err
		}
		return &cronJob{
			crontab:                   v.crontab,
			cronSchedule:              nextCron,
			daylightSavingsTimePolicy: v.daylightSavingsTimePolicy,
		}, true, nil
	case dailyJob:
		v.atTimes = rebindAtTimesLocation(v.atTimes, location)
		v.location = location
		return v, true, nil
	case weeklyJob:
		v.atTimes = rebindAtTimesLocation(v.atTimes, location)
		v.location = location
		return v, true, nil
	case monthlyJob:
		v.atTimes = rebindAtTimesLocation(v.atTimes, location)
		v.location = location
		return v, true, nil
	default:
		return js, false, nil
	}
}

// nextAfterLocationChange keeps the calendar phase of the pending run.
// Compare civil dates in their own locations: converting the pending instant
// to the new zone can change its day, week or month.
func (j *internalJob) nextAfterLocationChange(now time.Time) time.Time {
	// A stop timer has no pending run. Keep the phase of the date that
	// would have run if the stop time had not cut it off.
	pending := j.startTime
	if len(j.nextScheduled) > 0 {
		pending = j.nextScheduled[len(j.nextScheduled)-1]
	}
	if pending.IsZero() {
		return j.next(now)
	}
	switch v := j.jobSchedule.(type) {
	case dailyJob:
		return v.nextFrom(now, intervalOffset(calendarDays(now, pending), v.interval))
	case weeklyJob:
		// Weeks begin on Sunday.
		days := calendarDays(now, pending) + int(now.Weekday()) - int(pending.Weekday())
		return v.nextFrom(now, intervalOffset(days/7, v.interval))
	case monthlyJob:
		months := 12*(pending.Year()-now.Year()) + int(pending.Month()-now.Month())
		return v.nextFrom(now, intervalOffset(months, v.interval))
	default:
		return j.next(now)
	}
}

func calendarDays(from, to time.Time) int {
	start := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC)
	end := time.Date(to.Year(), to.Month(), to.Day(), 0, 0, 0, 0, time.UTC)
	return int((end.Unix() - start.Unix()) / 86400)
}

// intervalOffset returns the number of periods until the next active one.
// The pending date may already be in the past in the new time zone.
func intervalOffset(delta int, interval uint) int {
	offset := delta % int(interval)
	if offset < 0 {
		offset += int(interval)
	}
	return offset
}

// daylightSavingsTimeRunAfterTransitionTime computes the post-transition equivalent
// of a time that was normalized by time.Date because its wall-clock value falls
// in a Daylight Saving Time spring-forward gap. Depending on the zone, Go's
// time.Date normalizes such a time backwards into the pre-transition period
// (e.g. America/New_York) or forwards past the transition (e.g. Europe/Berlin).
// A time normalized backwards is moved forward by the difference between the
// requested and actual wall-clock values. A time normalized forwards on the
// requested day is already the post-transition equivalent and is returned as is.
//
// This function should only be called when a Daylight Saving Time spring-forward
// gap has been detected (i.e., the normalized time's wall-clock values differ from
// the requested values).
func daylightSavingsTimeRunAfterTransitionTime(normalized time.Time, requestedDay, requestedHour, requestedMin, requestedSec int) time.Time {
	offset := time.Duration(requestedHour-normalized.Hour())*time.Hour +
		time.Duration(requestedMin-normalized.Minute())*time.Minute +
		time.Duration(requestedSec-normalized.Second())*time.Second
	if offset < 0 && normalized.Day() != requestedDay {
		// A gap that starts at local midnight normalizes the requested time
		// onto the previous calendar day (e.g. 00:30 becomes 23:30 the day
		// before), so the wall-clock difference wraps around midnight.
		offset += 24 * time.Hour
	}
	if offset <= 0 {
		// The normalized time is already after the transition (time.Date
		// moved it forward on the requested day), or it was not in a
		// spring-forward gap (e.g., fall-back scenario). Return it unchanged.
		return normalized
	}
	return normalized.Add(offset)
}

// daylightSavingsTimeGapAdjust applies the Daylight Saving Time policy to an
// at-time whose wall-clock value does not exist on the requested day. It
// reports false when the occurrence should be skipped. The default policy keeps
// Go's normalized time, unless that normalization moved the run onto an earlier
// calendar day (a gap at local midnight); then the job runs at the
// clock-adjusted time after the transition on the requested day.
func daylightSavingsTimeGapAdjust(atDate time.Time, requestedDay int, at time.Time, policy DaylightSavingsTimePolicy) (time.Time, bool) {
	switch policy {
	case DaylightSavingsTimeSkip:
		return atDate, false
	case DaylightSavingsTimeRunAfterTransition:
		return daylightSavingsTimeRunAfterTransitionTime(atDate, requestedDay, at.Hour(), at.Minute(), at.Second()), true
	default:
		if atDate.Day() != requestedDay {
			return daylightSavingsTimeRunAfterTransitionTime(atDate, requestedDay, at.Hour(), at.Minute(), at.Second()), true
		}
		return atDate, true
	}
}

var _ jobSchedule = (*cronJob)(nil)

type cronJob struct {
	crontab                   string
	cronSchedule              Cron
	daylightSavingsTimePolicy DaylightSavingsTimePolicy
}

func (j *cronJob) next(lastRun time.Time) time.Time {
	next := j.cronSchedule.Next(lastRun)
	if next.IsZero() {
		return next
	}

	// Handle Daylight Saving Time fall-back: during a "fall back" transition the same
	// wall-clock time occurs twice (e.g. 01:30 EDT then 01:30 EST).
	// The underlying cron library may return the second occurrence as the
	// next match after the first, which would cause a duplicate execution
	// on the same calendar day.  Because cron.Next always advances at
	// least one second in absolute time, identical wall-clock date+time
	// can only happen during a Daylight Saving Time fall-back.  Skip ahead when detected.
	// The wall clocks are read in the time zone the crontab is evaluated in,
	// which a TZ=/CRON_TZ= prefix can make differ from the scheduler's location.
	// A custom Cron keeps the comparison of the times as it returned them.
	lastWall, nextWall := lastRun, next
	if cronImpl, ok := j.cronSchedule.(*defaultCron); ok {
		if spec, ok := cronImpl.cronSchedule.(*cron.SpecSchedule); ok && spec.Location != time.Local {
			lastWall, nextWall = lastRun.In(spec.Location), next.In(spec.Location)
		}
	}
	if lastWall.Year() == nextWall.Year() &&
		lastWall.Month() == nextWall.Month() &&
		lastWall.Day() == nextWall.Day() &&
		lastWall.Hour() == nextWall.Hour() &&
		lastWall.Minute() == nextWall.Minute() &&
		lastWall.Second() == nextWall.Second() {
		return j.cronSchedule.Next(next)
	}

	// Handle Daylight Saving Time spring-forward with RunAfterTransition policy:
	// The cron library skips non-existent times during a Daylight Saving Time gap.
	// When the policy is DaylightSavingsTimeRunAfterTransition, check the days from
	// lastRun's day (the gap may still be ahead on it) up to next for one where the
	// target wall-clock time falls in a Daylight Saving Time gap. If found, return the
	// clock-adjusted (normalized) time for that day instead of skipping, but only if
	// the expression permits it.
	if j.daylightSavingsTimePolicy == DaylightSavingsTimeRunAfterTransition {
		// Next alone cannot tell us whether a custom cron intended to run on an
		// intermediate date. Only adjust parsed, calendar-based default schedules.
		cronImpl, ok := j.cronSchedule.(*defaultCron)
		if !ok {
			return next
		}
		spec, ok := cronImpl.cronSchedule.(*cron.SpecSchedule)
		if !ok {
			return next
		}
		loc := spec.Location
		if loc == time.Local {
			loc = lastRun.Location()
		}
		nextLocal := next.In(loc)
		// Use a copy in UTC to test the requested wall-clock time without a DST
		// gap. This delegates all expression rules, including DOM/DOW wildcard
		// and OR semantics, to the parser's schedule without mutating shared state.
		wallSchedule := *spec
		wallSchedule.Location = time.UTC
		for day := lastRun.In(loc); day.Before(next); day = day.AddDate(0, 0, 1) {
			candidate := time.Date(day.Year(), day.Month(), day.Day(),
				nextLocal.Hour(), nextLocal.Minute(), nextLocal.Second(), 0, loc)
			if candidate.Hour() != nextLocal.Hour() || candidate.Minute() != nextLocal.Minute() || candidate.Second() != nextLocal.Second() {
				wallTime := time.Date(day.Year(), day.Month(), day.Day(),
					nextLocal.Hour(), nextLocal.Minute(), nextLocal.Second(), 0, time.UTC)
				if !wallSchedule.Next(wallTime.Add(-time.Second)).Equal(wallTime) {
					continue
				}
				candidate = daylightSavingsTimeRunAfterTransitionTime(candidate, day.Day(), nextLocal.Hour(), nextLocal.Minute(), nextLocal.Second())
				if candidate.After(lastRun) && candidate.Before(next) {
					return candidate.In(lastRun.Location())
				}
			}
		}
	}

	return next
}

var _ jobSchedule = (*durationJob)(nil)

type durationJob struct {
	duration time.Duration
}

func (j *durationJob) next(lastRun time.Time) time.Time {
	return lastRun.Add(j.duration)
}

var _ jobSchedule = (*durationRandomJob)(nil)

type durationRandomJob struct {
	min, max time.Duration
}

func (j *durationRandomJob) next(lastRun time.Time) time.Time {
	// math/rand/v2's top-level functions use a per-goroutine generator
	// derived from a shared, cryptographically-seeded source, so this
	// is safe to call concurrently from the scheduler goroutine and
	// from user goroutines invoking Job.NextRuns.
	r := rand.Int64N(int64(j.max - j.min))
	return lastRun.Add(j.min + time.Duration(r))
}

// inLocation returns t in the given location, or t unchanged when the
// location is nil.
//
// The daily, weekly and monthly schedules take the calendar date and the
// at times of the next run from the location of the run they are
// calculating from. That run can be a start time the caller provided in
// another location (e.g. WithStartDateTime(time.Now()) on a host whose
// time.Local differs from the scheduler's WithLocation), so it is moved
// into the scheduler's location first.
func inLocation(t time.Time, location *time.Location) time.Time {
	if location == nil {
		return t
	}
	return t.In(location)
}

var _ jobSchedule = (*dailyJob)(nil)

type dailyJob struct {
	interval                  uint
	atTimes                   []time.Time
	daylightSavingsTimePolicy DaylightSavingsTimePolicy
	// location is the scheduler's location, in which the at times apply
	location *time.Location
}

func (d dailyJob) next(lastRun time.Time) time.Time {
	return d.nextFrom(inLocation(lastRun, d.location), 0)
}

func (d dailyJob) nextFrom(lastRun time.Time, dayOffset int) time.Time {
	next := d.nextDay(lastRun, dayOffset)
	if !next.IsZero() {
		return next
	}
	dayOffset += int(d.interval)
	next = d.nextDay(lastRun, dayOffset)
	if !next.IsZero() {
		return next
	}

	// When DaylightSavingsTimeSkip causes all at-times on the next interval day to be
	// skipped (because they fall in a Daylight Saving Time gap), advance to subsequent
	// interval days until we find a valid next run.
	if d.daylightSavingsTimePolicy == DaylightSavingsTimeSkip {
		for next.IsZero() {
			dayOffset += int(d.interval)
			next = d.nextDay(lastRun, dayOffset)
		}
	}

	return next
}

func (d dailyJob) nextDay(lastRun time.Time, dayOffset int) time.Time {
	// Keep the calendar date independent of local midnight, which may not exist.
	date := time.Date(lastRun.Year(), lastRun.Month(), lastRun.Day()+dayOffset, 0, 0, 0, 0, time.UTC)
	return nextAtTime(lastRun, date, d.atTimes, d.daylightSavingsTimePolicy)
}

func nextAtTime(lastRun, date time.Time, atTimes []time.Time, policy DaylightSavingsTimePolicy) time.Time {
	year, month, day := date.Date()
	var next time.Time
	for i, at := range atTimes {
		hour, minute, second := at.Clock()
		candidate := time.Date(year, month, day, hour, minute, second, 0, lastRun.Location())
		if candidate.Day() != day || candidate.Hour() != hour || candidate.Minute() != minute || candidate.Second() != second {
			var ok bool
			if candidate, ok = daylightSavingsTimeGapAdjust(candidate, day, at, policy); !ok {
				continue
			}
		}
		if !candidate.After(lastRun) {
			continue
		}
		if next.IsZero() {
			next = candidate
			if i == len(atTimes)-1 {
				break
			}
			// Away from a zone transition the sorted wall times are already chronological.
			// Near a transition, normalizing a missing time can put it before or after a neighbor.
			start, end := candidate.ZoneBounds()
			if (start.IsZero() || candidate.Sub(start) >= 24*time.Hour) &&
				(end.IsZero() || end.Sub(candidate) >= 24*time.Hour) {
				break
			}
		} else if candidate.Before(next) {
			next = candidate
		}
	}
	return next
}

var _ jobSchedule = (*weeklyJob)(nil)

type weeklyJob struct {
	interval                  uint
	daysOfWeek                []time.Weekday
	atTimes                   []time.Time
	daylightSavingsTimePolicy DaylightSavingsTimePolicy
	// location is the scheduler's location, in which the at times apply
	location *time.Location
}

func (w weeklyJob) next(lastRun time.Time) time.Time {
	return w.nextFrom(inLocation(lastRun, w.location), 0)
}

func (w weeklyJob) nextFrom(lastRun time.Time, weekOffset int) time.Time {
	dayOffset := max(0, weekOffset*7-int(lastRun.Weekday()))
	next := w.nextWeekDayAtTime(lastRun, dayOffset)
	if !next.IsZero() {
		return next
	}

	dayOffset = (weekOffset+int(w.interval))*7 - int(lastRun.Weekday())
	next = w.nextWeekDayAtTime(lastRun, dayOffset)
	if !next.IsZero() {
		return next
	}

	// When DaylightSavingsTimeSkip causes all at-times in the next interval week to be
	// skipped, advance to subsequent interval weeks until we find a valid run.
	if w.daylightSavingsTimePolicy == DaylightSavingsTimeSkip {
		for next.IsZero() {
			dayOffset += int(w.interval * 7)
			next = w.nextWeekDayAtTime(lastRun, dayOffset)
		}
	}

	return next
}

func (w weeklyJob) nextWeekDayAtTime(lastRun time.Time, dayOffset int) time.Time {
	// A local midnight transition must not change the interval's starting weekday.
	date := time.Date(lastRun.Year(), lastRun.Month(), lastRun.Day()+dayOffset, 0, 0, 0, 0, time.UTC)
	for _, wd := range w.daysOfWeek {
		// checking if we're on the same day or later in the same week
		if wd >= date.Weekday() {
			weekday := date.AddDate(0, 0, int(wd-date.Weekday()))
			if next := nextAtTime(lastRun, weekday, w.atTimes, w.daylightSavingsTimePolicy); !next.IsZero() {
				return next
			}
		}
	}
	return time.Time{}
}

var _ jobSchedule = (*monthlyJob)(nil)

type monthlyJob struct {
	interval                  uint
	days                      []int
	daysFromEnd               []int
	atTimes                   []time.Time
	daylightSavingsTimePolicy DaylightSavingsTimePolicy
	// location is the scheduler's location, in which the at times apply
	location *time.Location
}

func (m monthlyJob) next(lastRun time.Time) time.Time {
	return m.nextFrom(inLocation(lastRun, m.location), 0)
}

func (m monthlyJob) nextFrom(lastRun time.Time, monthOffset int) time.Time {
	// Reuse one stack buffer for the day list of each month. append grows it
	// when a job has more than 32 days.
	var buf [32]int
	// Keep the calendar month independent of local midnight, which may not
	// exist (a Daylight Saving Time change at 00:00 on the first of a month
	// would otherwise put the month start on the last day of the month before).
	month := time.Date(lastRun.Year(), lastRun.Month()+time.Month(monthOffset), 1, 0, 0, 0, 0, time.UTC)
	firstDay := lastRun.Day()
	if monthOffset > 0 {
		firstDay = 1
	}
	daysFromEnd := m.handleNegativeDays(month, m.days, m.daysFromEnd, buf[:0])
	next := m.nextMonthDayAtTime(lastRun, month, firstDay, daysFromEnd)
	if !next.IsZero() {
		return next
	}

	// a multiple of 12 months revisits one calendar month, so the day may
	// never exist (e.g. the 31st every 12 months from April). The leap years
	// repeat every 400 years, so a stride of whole years repeats within 400
	// steps: if none matched by then, none will.
	for i := 0; next.IsZero() && i < 400; i++ {
		month = month.AddDate(0, int(m.interval), 0)
		daysFromEnd = m.handleNegativeDays(month, m.days, m.daysFromEnd, buf[:0])
		next = m.nextMonthDayAtTime(lastRun, month, 1, daysFromEnd)
	}

	return next
}

// handleNegativeDays returns the sorted days of the month of from, a UTC date,
// with the days counted from the end of the month resolved.
func (m monthlyJob) handleNegativeDays(from time.Time, days, negativeDays, out []int) []int {
	out = out[:0]
	// getting a list of the days from the end of the following month
	// -1 == the last day of the month
	if len(negativeDays) > 0 {
		firstDayNextMonth := time.Date(from.Year(), from.Month()+1, 1, 0, 0, 0, 0, from.Location())
		for _, daySub := range negativeDays {
			day := firstDayNextMonth.AddDate(0, 0, daySub).Day()
			out = append(out, day)
		}
	}
	out = append(out, days...)
	slices.Sort(out)
	return out
}

// nextMonthDayAtTime returns the first run after lastRun on or after firstDay of
// month, a UTC date, or the zero time if there is none in that month.
func (m monthlyJob) nextMonthDayAtTime(lastRun, month time.Time, firstDay int, days []int) time.Time {
	// find the next day in the month that should run and then check for an at time
	for _, day := range days {
		if day < firstDay {
			continue
		}
		date := time.Date(month.Year(), month.Month(), day, 0, 0, 0, 0, time.UTC)
		if date.Month() != month.Month() {
			// this check handles if we're setting a day not in the current month
			// e.g. setting day 31 in Feb results in March 2nd
			continue
		}
		if next := nextAtTime(lastRun, date, m.atTimes, m.daylightSavingsTimePolicy); !next.IsZero() {
			return next
		}
	}
	return time.Time{}
}

var _ jobSchedule = (*oneTimeJob)(nil)

type oneTimeJob struct {
	sortedTimes []time.Time
}

// next finds the next item in a sorted list of times using binary-search.
//
// example: sortedTimes: [2, 4, 6, 8]
//
// lastRun: 1 => [idx=0,found=false] => next is 2 - sorted[idx] idx=0
// lastRun: 2 => [idx=0,found=true] => next is 4 - sorted[idx+1] idx=1
// lastRun: 3 => [idx=1,found=false] => next is 4 - sorted[idx] idx=1
// lastRun: 4 => [idx=1,found=true] => next is 6 - sorted[idx+1] idx=2
// lastRun: 7 => [idx=3,found=false] => next is 8 - sorted[idx] idx=3
// lastRun: 8 => [idx=3,found=found] => next is none
// lastRun: 9 => [idx=3,found=found] => next is none
func (o oneTimeJob) next(lastRun time.Time) time.Time {
	idx, found := slices.BinarySearchFunc(o.sortedTimes, lastRun, ascendingTime)
	// if found, the next run is the following index
	if found {
		idx++
	}
	// exhausted runs
	if idx >= len(o.sortedTimes) {
		return time.Time{}
	}

	return o.sortedTimes[idx]
}

// -----------------------------------------------
// -----------------------------------------------
// ---------------- Job Interface ----------------
// -----------------------------------------------
// -----------------------------------------------

// Job provides the available methods on the job
// available to the caller.
type Job interface {
	// ID returns the job's unique identifier.
	ID() uuid.UUID
	// IsRunning returns true if the job is currently running.
	// This can be used to determine if a job's function is still
	// executing. For example, if a job runs at 9am and takes 10
	// minutes, IsRunning will return true between 9am and 9:10am.
	IsRunning() (bool, error)
	// Deprecated: use LastRunStartedAt instead.
	// LastRun returns the time of the job's last run
	LastRun() (time.Time, error)
	// LastRunCompletedAt returns the time of the job's last completed run.
	// This differs from LastRunStartedAt, which returns when the last run started.
	// For example, if a job started at 9am and completed at 9:10am,
	// LastRunStartedAt returns 9am and LastRunCompletedAt returns 9:10am.
	LastRunCompletedAt() (time.Time, error)
	// LastRunStartedAt returns the time of the job's last run start.
	// For example, if a job started at 9am and completed at 9:10am,
	// LastRunStartedAt returns 9am and LastRunCompletedAt returns 9:10am.
	LastRunStartedAt() (time.Time, error)
	// Name returns the name defined on the job.
	Name() string
	// NextRun returns the time of the job's next scheduled run.
	// This value is only available once the scheduler has been started
	// with Scheduler.Start(). Before that, it returns the zero time value.
	NextRun() (time.Time, error)
	// NextRuns returns the requested number of calculated next run values.
	// These values are only available once the scheduler has been started
	// with Scheduler.Start(). Before that, it returns nil.
	// For a job with WithLimitedRuns, it returns no more than the runs
	// the job has left. A count of zero or less returns nil.
	NextRuns(int) ([]time.Time, error)
	// RunNow runs the job once, now. This does not alter
	// the existing run schedule, and will respect all job
	// and scheduler limits. This means that running a job now may
	// cause the job's regular interval to be rescheduled due to
	// the instance being run by RunNow blocking your run limit.
	RunNow() error
	// Schedule returns the job's schedule information.
	// The return value can be type-asserted to the specific schedule type
	// to get the schedule details for the job type.
	Schedule() JobSchedule
	// Tags returns the job's string tags.
	Tags() []string
}

var _ Job = (*job)(nil)

// job is the internal struct that implements
// the public interface. This is used to avoid
// leaking information the caller never needs
// to have or tinker with.
type job struct {
	id            uuid.UUID
	name          string
	tags          []string
	jobOutRequest chan *jobOutRequest
	runJobRequest chan runJobRequest
	schedule      JobSchedule
}

func (j job) ID() uuid.UUID {
	return j.id
}

func (j job) IsRunning() (bool, error) {
	ij, err := requestJob(j.id, j.jobOutRequest)
	if err != nil {
		return false, err
	}
	if ij == nil || ij.id == uuid.Nil {
		return false, ErrJobNotFound
	}
	if ij.lastRunStartedAt.IsZero() {
		return false, nil
	}
	return ij.lastRunStartedAt.After(ij.lastRunCompletedAt), nil
}

func (j job) LastRun() (time.Time, error) {
	ij, err := requestJob(j.id, j.jobOutRequest)
	if err != nil {
		return time.Time{}, err
	}
	if ij == nil || ij.id == uuid.Nil {
		return time.Time{}, ErrJobNotFound
	}
	return ij.lastRun, nil
}

func (j job) LastRunCompletedAt() (time.Time, error) {
	ij, err := requestJob(j.id, j.jobOutRequest)
	if err != nil {
		return time.Time{}, err
	}
	if ij == nil || ij.id == uuid.Nil {
		return time.Time{}, ErrJobNotFound
	}
	return ij.lastRunCompletedAt, nil
}

func (j job) LastRunStartedAt() (time.Time, error) {
	ij, err := requestJob(j.id, j.jobOutRequest)
	if err != nil {
		return time.Time{}, err
	}
	if ij == nil || ij.id == uuid.Nil {
		return time.Time{}, ErrJobNotFound
	}
	return ij.lastRunStartedAt, nil
}

func (j job) Name() string {
	return j.name
}

func (j job) NextRun() (time.Time, error) {
	ij, err := requestJob(j.id, j.jobOutRequest)
	if err != nil {
		return time.Time{}, err
	}
	if ij == nil || ij.id == uuid.Nil {
		return time.Time{}, ErrJobNotFound
	}
	if len(ij.nextScheduled) == 0 {
		return time.Time{}, nil
	}
	// the first element is the next scheduled run with subsequent
	// runs following after in the slice
	return ij.nextScheduled[0], nil
}

func (j job) NextRuns(count int) ([]time.Time, error) {
	ij, err := requestJob(j.id, j.jobOutRequest)
	if err != nil {
		return nil, err
	}
	if ij == nil || ij.id == uuid.Nil {
		return nil, ErrJobNotFound
	}
	if count <= 0 {
		return nil, nil
	}
	// a job with WithLimitedRuns is removed once it has run limit times,
	// so it never has more upcoming runs than the runs it has left
	if ij.limitRunsTo != nil {
		if ij.limitRunsTo.runCount >= ij.limitRunsTo.limit {
			return nil, nil
		}
		if remaining := ij.limitRunsTo.limit - ij.limitRunsTo.runCount; uint(count) > remaining {
			count = int(remaining)
		}
	}

	lengthNextScheduled := len(ij.nextScheduled)
	if lengthNextScheduled == 0 {
		return nil, nil
	} else if count <= lengthNextScheduled {
		return slices.Clone(ij.nextScheduled[:count]), nil
	}

	out := make([]time.Time, count)
	for i := range count {
		if i < lengthNextScheduled {
			out[i] = ij.nextScheduled[i]
			continue
		}

		from := out[i-1]
		next := ij.next(from)
		if next.IsZero() {
			return out[:i], nil
		}
		if !ij.stopTime.IsZero() && !next.Before(ij.stopTime) {
			return out[:i], nil
		}
		out[i] = next
	}

	return out, nil
}

func (j job) Tags() []string {
	return j.tags
}

func (j job) Schedule() JobSchedule {
	return j.schedule
}

func (j job) RunNow() error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultRunNowResultTimeout)
	defer cancel()
	resp := make(chan error, 1)

	t := time.NewTimer(defaultRunNowSendTimeout)
	select {
	case j.runJobRequest <- runJobRequest{
		id:      j.id,
		outChan: resp,
	}:
		t.Stop()
	case <-t.C:
		return ErrJobRunNowFailed
	}
	var err error
	select {
	case <-ctx.Done():
		return ErrJobRunNowFailed
	case errReceived := <-resp:
		err = errReceived
	}
	return err
}
