package gocron

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
)

// ci/cd produces a lot of false positive goroutine leaks for reasons
// I have not been able to pin down. All tests pass locally without leaks.
// Tests run in ci will use the TEST_ENV 'ci' to skip running leak detection.
const testEnvLocal = "local"

var testEnv = testEnvLocal

func init() {
	tmp := os.Getenv("TEST_ENV")
	if tmp != "" {
		testEnv = tmp
	}
}

var verifyNoGoroutineLeaks = func(t *testing.T) {
	if testEnv != testEnvLocal {
		return
	}
	goleak.VerifyNone(t)
}

func newTestScheduler(t *testing.T, options ...SchedulerOption) Scheduler {
	// default test options
	out := []SchedulerOption{
		WithLogger(NewLogger(LogLevelDebug)),
		WithStopTimeout(time.Second),
	}

	// append any additional options 2nd to override defaults if needed
	out = append(out, options...)
	s, err := NewScheduler(out...)
	require.NoError(t, err)
	return s
}

var _ Locker = new(errorLocker)

type errorLocker struct{}

func (e errorLocker) Lock(_ context.Context, _ string) (Lock, error) {
	return nil, errors.New("locked")
}

func TestScheduler_OneSecond_NoOptions(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)
	cronNoOptionsCh := make(chan struct{}, 10)
	durationNoOptionsCh := make(chan struct{}, 10)

	tests := []struct {
		name string
		ch   chan struct{}
		jd   JobDefinition
		tsk  Task
	}{
		{
			"cron",
			cronNoOptionsCh,
			CronJob(
				"* * * * * *",
				true,
			),
			NewTask(
				func() {
					cronNoOptionsCh <- struct{}{}
				},
			),
		},
		{
			"duration",
			durationNoOptionsCh,
			DurationJob(
				time.Second,
			),
			NewTask(
				func() {
					durationNoOptionsCh <- struct{}{}
				},
			),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestScheduler(t)

			_, err := s.NewJob(tt.jd, tt.tsk)
			require.NoError(t, err)

			s.Start()

			startTime := time.Now()
			var runCount int
			for runCount < 1 {
				<-tt.ch
				runCount++
			}
			require.NoError(t, s.Shutdown())
			stopTime := time.Now()

			select {
			case <-tt.ch:
				t.Fatal("job ran after scheduler was stopped")
			case <-time.After(time.Millisecond * 50):
			}

			runDuration := stopTime.Sub(startTime)
			assert.GreaterOrEqual(t, runDuration, time.Millisecond)
			assert.LessOrEqual(t, runDuration, 1500*time.Millisecond)
		})
	}
}

func TestScheduler_LongRunningJobs(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	if testEnv != testEnvLocal {
		// this test is flaky in ci, but always passes locally
		t.SkipNow()
	}

	durationCh := make(chan struct{}, 10)
	durationSingletonCh := make(chan struct{}, 10)

	tests := []struct {
		name         string
		ch           chan struct{}
		jd           JobDefinition
		tsk          Task
		opts         []JobOption
		options      []SchedulerOption
		expectedRuns int
	}{
		{
			"duration with stop time between executions",
			durationCh,
			DurationJob(
				time.Millisecond * 500,
			),
			NewTask(
				func() {
					time.Sleep(1 * time.Second)
					durationCh <- struct{}{}
				}),
			[]JobOption{WithStopAt(WithStopDateTime(time.Now().Add(time.Millisecond * 1100)))},
			[]SchedulerOption{WithStopTimeout(time.Second * 2)},
			2,
		},
		{
			"duration",
			durationCh,
			DurationJob(
				time.Millisecond * 500,
			),
			NewTask(
				func() {
					time.Sleep(1 * time.Second)
					durationCh <- struct{}{}
				},
			),
			nil,
			[]SchedulerOption{WithStopTimeout(time.Second * 2)},
			3,
		},
		{
			"duration singleton",
			durationSingletonCh,
			DurationJob(
				time.Millisecond * 500,
			),
			NewTask(
				func() {
					time.Sleep(1 * time.Second)
					durationSingletonCh <- struct{}{}
				},
			),
			[]JobOption{WithSingletonMode(LimitModeWait)},
			[]SchedulerOption{WithStopTimeout(time.Second * 5)},
			2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestScheduler(t, tt.options...)

			_, err := s.NewJob(tt.jd, tt.tsk, tt.opts...)
			require.NoError(t, err)

			s.Start()
			time.Sleep(1600 * time.Millisecond)
			require.NoError(t, s.Shutdown())

			var runCount int
			timeout := make(chan struct{})
			go func() {
				time.Sleep(2 * time.Second)
				close(timeout)
			}()
		Outer:
			for {
				select {
				case <-tt.ch:
					runCount++
				case <-timeout:
					break Outer
				}
			}

			assert.Equal(t, tt.expectedRuns, runCount)
		})
	}
}

func TestScheduler_Update(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	durationJobCh := make(chan struct{})

	tests := []struct {
		name               string
		initialJob         JobDefinition
		updateJob          JobDefinition
		tsk                Task
		ch                 chan struct{}
		runCount           int
		updateAfterCount   int
		expectedMinTime    time.Duration
		expectedMaxRunTime time.Duration
	}{
		{
			"duration, updated to another duration",
			DurationJob(
				time.Millisecond * 500,
			),
			DurationJob(
				time.Second,
			),
			NewTask(
				func() {
					durationJobCh <- struct{}{}
				},
			),
			durationJobCh,
			2,
			1,
			time.Second * 1,
			time.Second * 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestScheduler(t)

			j, err := s.NewJob(tt.initialJob, tt.tsk)
			require.NoError(t, err)

			startTime := time.Now()
			s.Start()

			var runCount int
			for runCount < tt.runCount {
				select {
				case <-tt.ch:
					runCount++
					if runCount == tt.updateAfterCount {
						_, err = s.Update(j.ID(), tt.updateJob, tt.tsk)
						require.NoError(t, err)
					}
				default:
				}
			}
			require.NoError(t, s.Shutdown())
			stopTime := time.Now()

			select {
			case <-tt.ch:
				t.Fatal("job ran after scheduler was stopped")
			case <-time.After(time.Millisecond * 50):
			}

			runDuration := stopTime.Sub(startTime)
			assert.GreaterOrEqual(t, runDuration, tt.expectedMinTime)
			assert.LessOrEqual(t, runDuration, tt.expectedMaxRunTime)
		})
	}
}

func TestScheduler_UpdateValidationError(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	tests := []struct {
		name       string
		definition JobDefinition
		task       Task
		options    []JobOption
		err        error
	}{
		{
			name:       "nil task",
			definition: DurationJob(2 * time.Second),
			err:        ErrNewJobTaskNil,
		},
		{
			name:       "invalid option",
			definition: DurationJob(2 * time.Second),
			task:       NewTask(func() {}),
			options:    []JobOption{WithName("")},
			err:        ErrWithNameEmpty,
		},
		{
			name:       "missing argument",
			definition: DurationJob(2 * time.Second),
			task:       NewTask(func(int) {}),
			err:        ErrNewJobWrongNumberOfParameters,
		},
		{
			name:       "invalid interval",
			definition: DurationJob(0),
			task:       NewTask(func() {}),
			err:        ErrDurationJobIntervalZero,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clock := clockwork.NewFakeClock()
			s := newTestScheduler(t, WithClock(clock))
			defer func() { require.NoError(t, s.Shutdown()) }()

			release := make(chan struct{})
			defer close(release)
			runs := make(chan context.Context, 2)
			original, err := s.NewJob(DurationJob(time.Second), NewTask(func(ctx context.Context) {
				runs <- ctx
				<-release
			}), WithName("original"))
			require.NoError(t, err)
			s.Start()
			clock.Advance(time.Second)

			var jobCtx context.Context
			select {
			case jobCtx = <-runs:
			case <-time.After(time.Second):
				t.Fatal("original job did not run")
			}
			next, err := original.NextRun()
			require.NoError(t, err)

			updated, err := s.Update(original.ID(), tt.definition, tt.task, tt.options...)
			require.ErrorIs(t, err, tt.err)
			require.Nil(t, updated)
			assert.NoError(t, jobCtx.Err(), "failed update canceled the original job")
			jobs := s.Jobs()
			require.Len(t, jobs, 1, "failed update removed the original job")
			assert.Equal(t, original.ID(), jobs[0].ID())
			assert.Equal(t, "original", jobs[0].Name())
			gotNext, err := original.NextRun()
			require.NoError(t, err)
			assert.Equal(t, next, gotNext)

			clock.Advance(time.Second)
			select {
			case ctx := <-runs:
				assert.NoError(t, ctx.Err())
			case <-time.After(time.Second):
				t.Fatal("original job did not run after the failed update")
			}
		})
	}
}

func TestScheduler_StopTimeout(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	tests := []struct {
		name string
		jd   JobDefinition
		f    any
		opts []JobOption
	}{
		{
			"duration",
			DurationJob(
				time.Millisecond * 100,
			),
			func(testDoneCtx context.Context) {
				select {
				case <-time.After(1 * time.Second):
				case <-testDoneCtx.Done():
				}
			},
			nil,
		},
		{
			"duration singleton",
			DurationJob(
				time.Millisecond * 100,
			),
			func(testDoneCtx context.Context) {
				select {
				case <-time.After(1 * time.Second):
				case <-testDoneCtx.Done():
				}
			},
			[]JobOption{WithSingletonMode(LimitModeWait)},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testDoneCtx, cancel := context.WithCancel(context.Background())
			s := newTestScheduler(t,
				WithStopTimeout(time.Millisecond*100),
			)

			_, err := s.NewJob(tt.jd, NewTask(tt.f, testDoneCtx), tt.opts...)
			require.NoError(t, err)

			s.Start()
			assert.ErrorIs(t, err, s.Shutdown())
			cancel()
			time.Sleep(2 * time.Second)
		})
	}
}

func TestScheduler_StopLongRunningJobs(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)
	t.Run("start, run job, stop jobs before job is completed", func(t *testing.T) {
		s := newTestScheduler(t,
			WithStopTimeout(50*time.Millisecond),
		)

		_, err := s.NewJob(
			DurationJob(
				50*time.Millisecond,
			),
			NewTask(
				func(ctx context.Context) {
					select {
					case <-ctx.Done():
					case <-time.After(100 * time.Millisecond):
						t.Fatal("job can not been canceled")
					}
				},
			),
			WithStartAt(
				WithStartImmediately(),
			),
			WithSingletonMode(LimitModeReschedule),
		)
		require.NoError(t, err)

		s.Start()

		time.Sleep(20 * time.Millisecond)
		// the running job is canceled, no unexpected timeout error
		require.NoError(t, s.StopJobs())
		time.Sleep(100 * time.Millisecond)

		require.NoError(t, s.Shutdown())
	})
	t.Run("start, run job, stop jobs before job is completed - manual context cancel", func(t *testing.T) {
		s := newTestScheduler(t,
			WithStopTimeout(50*time.Millisecond),
		)

		ctx, cancel := context.WithCancel(context.Background())

		_, err := s.NewJob(
			DurationJob(
				50*time.Millisecond,
			),
			NewTask(
				func(ctx context.Context) {
					select {
					case <-ctx.Done():
					case <-time.After(100 * time.Millisecond):
						t.Fatal("job can not been canceled")
					}
				}, ctx,
			),
			WithStartAt(
				WithStartImmediately(),
			),
			WithSingletonMode(LimitModeReschedule),
		)
		require.NoError(t, err)

		s.Start()

		time.Sleep(20 * time.Millisecond)
		// the running job is canceled, no unexpected timeout error
		cancel()
		require.NoError(t, s.StopJobs())
		time.Sleep(100 * time.Millisecond)

		require.NoError(t, s.Shutdown())
	})
	t.Run("start, run job, stop jobs before job is completed - manual context cancel WithContext", func(t *testing.T) {
		s := newTestScheduler(t,
			WithStopTimeout(50*time.Millisecond),
		)

		ctx, cancel := context.WithCancel(context.Background())

		_, err := s.NewJob(
			DurationJob(
				50*time.Millisecond,
			),
			NewTask(
				func(ctx context.Context) {
					select {
					case <-ctx.Done():
					case <-time.After(100 * time.Millisecond):
						t.Fatal("job can not been canceled")
					}
				},
			),
			WithStartAt(
				WithStartImmediately(),
			),
			WithSingletonMode(LimitModeReschedule),
			WithContext(ctx),
		)
		require.NoError(t, err)

		s.Start()

		time.Sleep(20 * time.Millisecond)
		// the running job is canceled, no unexpected timeout error
		cancel()
		require.NoError(t, s.StopJobs())
		time.Sleep(100 * time.Millisecond)

		require.NoError(t, s.Shutdown())
	})
}

func TestScheduler_StopAndStartLongRunningJobs(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)
	t.Run("start, run job, stop jobs before job is completed", func(t *testing.T) {
		s := newTestScheduler(t,
			WithStopTimeout(50*time.Millisecond),
		)

		_, err := s.NewJob(
			DurationJob(
				50*time.Millisecond,
			),
			NewTask(
				func(ctx context.Context) {
					select {
					case <-ctx.Done():
					case <-time.After(100 * time.Millisecond):
					}
				},
			),
			WithStartAt(
				WithStartImmediately(),
			),
			WithSingletonMode(LimitModeReschedule),
		)
		require.NoError(t, err)

		s.Start()

		time.Sleep(20 * time.Millisecond)
		// the running job is canceled, no unexpected timeout error
		require.NoError(t, s.StopJobs())

		s.Start()

		time.Sleep(200 * time.Millisecond)
		require.NoError(t, s.Shutdown())
	})
}

func TestScheduler_Shutdown(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	t.Run("start, stop, start, shutdown", func(t *testing.T) {
		s := newTestScheduler(t,
			WithStopTimeout(time.Second),
		)

		_, err := s.NewJob(
			DurationJob(
				50*time.Millisecond,
			),
			NewTask(
				func() {},
			),
			WithStartAt(
				WithStartImmediately(),
			),
		)
		require.NoError(t, err)

		s.Start()
		require.NoError(t, s.StopJobs())

		s.Start()

		require.NoError(t, s.Shutdown())
	})

	t.Run("calling Job methods after shutdown errors", func(t *testing.T) {
		s := newTestScheduler(t,
			WithStopTimeout(time.Second),
		)
		j, err := s.NewJob(
			DurationJob(
				100*time.Millisecond,
			),
			NewTask(
				func() {},
			),
			WithStartAt(
				WithStartImmediately(),
			),
		)
		require.NoError(t, err)

		s.Start()
		require.NoError(t, s.Shutdown())

		// After shutdown, Job accessors can no longer reach the
		// scheduler goroutine, so they surface ErrSchedulerBusy
		// (rather than the historically-misleading ErrJobNotFound;
		// see M4 in CODE_REVIEW.md). Callers who want a single
		// "job not usable" error should combine both with errors.Is.
		_, err = j.LastRun()
		assert.ErrorIs(t, err, ErrSchedulerBusy)

		_, err = j.NextRun()
		assert.ErrorIs(t, err, ErrSchedulerBusy)
	})

	t.Run("calling shutdown multiple times is a no-op", func(t *testing.T) {
		s := newTestScheduler(t)

		s.Start()

		assert.NoError(t, s.Shutdown())
		assert.NoError(t, s.Shutdown())
	})
}

func TestScheduler_ShutdownWithContext(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	t.Run("clean shutdown completes before context deadline", func(t *testing.T) {
		s := newTestScheduler(t, WithStopTimeout(time.Second))

		s.Start()

		ctx, cancel := context.WithTimeout(context.Background(), time.Second*5)
		defer cancel()

		require.NoError(t, s.ShutdownWithContext(ctx))
	})

	t.Run("shutdown times out if jobs block longer than context deadline", func(t *testing.T) {
		s := newTestScheduler(t, WithStopTimeout(time.Second))

		testCtx, testCancel := context.WithCancel(context.Background())
		defer testCancel()

		_, err := s.NewJob(
			DurationJob(10*time.Millisecond),
			NewTask(func() {
				<-testCtx.Done() // Block job intentionally
			}),
			WithStartAt(WithStartImmediately()),
		)
		require.NoError(t, err)

		s.Start()
		time.Sleep(50 * time.Millisecond) // Let job start

		// We give 50ms for shutdown context, this should timeout because the job is blocking until testCtx is done
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()

		err = s.ShutdownWithContext(ctx)
		assert.ErrorIs(t, err, context.DeadlineExceeded)

		testCancel() // Unblock job so test can clean up gracefully
		time.Sleep(50 * time.Millisecond)
	})
}

func TestScheduler_StopJobsWithContext(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	t.Run("clean stop completes before context deadline", func(t *testing.T) {
		s := newTestScheduler(t, WithStopTimeout(time.Second))

		s.Start()

		ctx, cancel := context.WithTimeout(context.Background(), time.Second*5)
		defer cancel()

		require.NoError(t, s.StopJobsWithContext(ctx))
		require.NoError(t, s.Shutdown()) // clean up
	})
	cancelPendingStop := func(t *testing.T) (Scheduler, *clockwork.FakeClock) {
		t.Helper()
		clock := clockwork.NewFakeClock()
		s := newTestScheduler(t, WithClock(clock), WithStopTimeout(time.Second))
		t.Cleanup(func() { assert.NoError(t, s.Shutdown()) })

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		started := make(chan struct{})
		release := make(chan struct{})
		_, err := s.NewJob(DurationJob(time.Hour), NewTask(func(jobCtx context.Context) {
			close(started)
			<-jobCtx.Done()
			cancel()
			<-release
		}), WithStartAt(WithStartImmediately()))
		require.NoError(t, err)
		t.Cleanup(func() { close(release) })

		s.Start()
		<-started
		require.ErrorIs(t, s.StopJobsWithContext(ctx), context.Canceled)

		// Wait for the executor timeout and scheduler watchdog to be armed.
		waitCtx, stopWaiting := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopWaiting()
		require.NoError(t, clock.BlockUntilContext(waitCtx, 2))
		return s, clock
	}

	t.Run("canceled stop does not pass its timeout to the next stop", func(t *testing.T) {
		s, clock := cancelPendingStop(t)
		clock.Advance(time.Second)
		require.NoError(t, s.StopJobs())
	})

	t.Run("canceled stop does not pass its timeout to shutdown", func(t *testing.T) {
		s, clock := cancelPendingStop(t)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		shutdownCtx := &observedDoneContext{Context: ctx, observed: make(chan struct{})}
		result := make(chan error, 1)
		go func() { result <- s.ShutdownWithContext(shutdownCtx) }()

		// Advance time only after shutdown is waiting for its result.
		select {
		case <-shutdownCtx.observed:
		case <-ctx.Done():
			t.Fatal("shutdown did not wait for its result")
		}
		clock.Advance(time.Second)
		require.NoError(t, <-result)
	})
}

func TestScheduler_Start(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	t.Run("calling start multiple times is a no-op", func(t *testing.T) {
		s := newTestScheduler(t)

		var counter int
		var mu sync.Mutex

		_, err := s.NewJob(
			DurationJob(
				100*time.Millisecond,
			),
			NewTask(
				func() {
					mu.Lock()
					counter++
					mu.Unlock()
				},
			),
		)
		require.NoError(t, err)

		s.Start()
		s.Start()
		s.Start()

		time.Sleep(1000 * time.Millisecond)

		require.NoError(t, s.Shutdown())

		assert.Contains(t, []int{9, 10}, counter)
	})

	t.Run("start returns when shutdown runs concurrently", func(t *testing.T) {
		// Regression test for #1011: Start used to block forever when
		// Shutdown ran while the scheduler loop was confirming the start.
		for i := range 1000 {
			s := newTestScheduler(t)

			_, err := s.NewJob(
				DurationJob(
					time.Hour,
				),
				NewTask(
					func() {},
				),
			)
			require.NoError(t, err)

			started := make(chan struct{})
			go func() {
				s.Start()
				close(started)
			}()
			require.NoError(t, s.Shutdown())

			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatalf("iteration %d: Start still blocked 5s after Shutdown returned", i)
			}
		}
	})
}

func TestScheduler_NewJob(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)
	tests := []struct {
		name string
		jd   JobDefinition
		tsk  Task
		opts []JobOption
	}{
		{
			"cron with timezone",
			CronJob(
				"CRON_TZ=America/Chicago * * * * * *",
				true,
			),
			NewTask(
				func() {},
			),
			nil,
		},
		{
			"cron with timezone, no seconds",
			CronJob(
				"CRON_TZ=America/Chicago * * * * *",
				false,
			),
			NewTask(
				func() {},
			),
			nil,
		},
		{
			"random duration",
			DurationRandomJob(
				time.Second,
				time.Second*5,
			),
			NewTask(
				func() {},
			),
			nil,
		},
		{
			"daily",
			DailyJob(
				1,
				NewAtTimes(
					NewAtTime(1, 0, 0),
				),
			),
			NewTask(
				func() {},
			),
			nil,
		},
		{
			"weekly",
			WeeklyJob(
				1,
				NewWeekdays(time.Monday),
				NewAtTimes(
					NewAtTime(1, 0, 0),
				),
			),
			NewTask(
				func() {},
			),
			nil,
		},
		{
			"monthly",
			MonthlyJob(
				1,
				NewDaysOfTheMonth(1, -1),
				NewAtTimes(
					NewAtTime(1, 0, 0),
				),
			),
			NewTask(
				func() {},
			),
			nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestScheduler(t)

			_, err := s.NewJob(tt.jd, tt.tsk, tt.opts...)
			require.NoError(t, err)

			s.Start()
			require.NoError(t, s.Shutdown())
		})
	}
}

func TestScheduler_NewJobErrors(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)
	tests := []struct {
		name string
		jd   JobDefinition
		opts []JobOption
		err  error
	}{
		{
			"cron with timezone",
			CronJob(
				"bad cron",
				true,
			),
			nil,
			ErrCronJobParse,
		},
		{
			"cron invalid date",
			CronJob(
				"* * * 31 FEB *",
				true,
			),
			nil,
			ErrCronJobInvalid,
		},
		{
			"context nil",
			DurationJob(time.Second),
			[]JobOption{WithContext(nil)}, //nolint:staticcheck
			ErrWithContextNil,
		},
		{
			"duration job time interval is zero",
			DurationJob(0 * time.Second),
			nil,
			ErrDurationJobIntervalZero,
		},
		{
			"duration job time interval is negative",
			DurationJob(-1 * time.Second),
			nil,
			ErrDurationJobIntervalNegative,
		},
		{
			"random with bad min/max",
			DurationRandomJob(
				time.Second*5,
				time.Second,
			),
			nil,
			ErrDurationRandomJobMinMax,
		},
		{
			"random with negative min",
			DurationRandomJob(
				-time.Second,
				time.Second,
			),
			nil,
			ErrDurationRandomJobPositive,
		},
		{
			"random with negative max",
			DurationRandomJob(
				-2*time.Second,
				-time.Second,
			),
			nil,
			ErrDurationRandomJobPositive,
		},
		{
			"daily job at times nil",
			DailyJob(
				1,
				nil,
			),
			nil,
			ErrDailyJobAtTimesNil,
		},
		{
			"daily job at times empty",
			DailyJob(
				1,
				func() []AtTime { return nil },
			),
			nil,
			ErrDailyJobAtTimesNil,
		},
		{
			"daily job at time nil",
			DailyJob(
				1,
				NewAtTimes(nil),
			),
			nil,
			ErrDailyJobAtTimeNil,
		},
		{
			"daily job hours out of range",
			DailyJob(
				1,
				NewAtTimes(
					NewAtTime(100, 0, 0),
				),
			),
			nil,
			ErrDailyJobHours,
		},
		{
			"daily job minutes out of range",
			DailyJob(
				1,
				NewAtTimes(
					NewAtTime(1, 100, 0),
				),
			),
			nil,
			ErrDailyJobMinutesSeconds,
		},
		{
			"daily job seconds out of range",
			DailyJob(
				1,
				NewAtTimes(
					NewAtTime(1, 0, 100),
				),
			),
			nil,
			ErrDailyJobMinutesSeconds,
		},
		{
			"daily job interval 0",
			DailyJob(
				0,
				NewAtTimes(
					NewAtTime(1, 0, 0),
				),
			),
			nil,
			ErrDailyJobZeroInterval,
		},
		{
			"weekly job at times nil",
			WeeklyJob(
				1,
				NewWeekdays(time.Monday),
				nil,
			),
			nil,
			ErrWeeklyJobAtTimesNil,
		},
		{
			"weekly job at times empty",
			WeeklyJob(
				1,
				NewWeekdays(time.Monday),
				func() []AtTime { return nil },
			),
			nil,
			ErrWeeklyJobAtTimesNil,
		},
		{
			"weekly job at time nil",
			WeeklyJob(
				1,
				NewWeekdays(time.Monday),
				NewAtTimes(nil),
			),
			nil,
			ErrWeeklyJobAtTimeNil,
		},
		{
			"weekly job weekdays nil",
			WeeklyJob(
				1,
				nil,
				NewAtTimes(
					NewAtTime(1, 0, 0),
				),
			),
			nil,
			ErrWeeklyJobDaysOfTheWeekNil,
		},
		{
			"weekly job weekday below Sunday",
			WeeklyJob(
				1,
				NewWeekdays(time.Sunday-1),
				NewAtTimes(NewAtTime(12, 0, 0)),
			),
			[]JobOption{WithDaylightSavingsTimePolicy(DaylightSavingsTimeSkip)},
			ErrWeeklyJobDaysOfTheWeek,
		},
		{
			"weekly job weekday above Saturday",
			WeeklyJob(
				1,
				NewWeekdays(time.Saturday+1),
				NewAtTimes(NewAtTime(12, 0, 0)),
			),
			[]JobOption{WithDaylightSavingsTimePolicy(DaylightSavingsTimeSkip)},
			ErrWeeklyJobDaysOfTheWeek,
		},
		{
			"weekly job valid and invalid weekdays",
			WeeklyJob(
				1,
				func() []time.Weekday { return []time.Weekday{time.Monday, 100} },
				NewAtTimes(NewAtTime(12, 0, 0)),
			),
			[]JobOption{WithDaylightSavingsTimePolicy(DaylightSavingsTimeSkip)},
			ErrWeeklyJobDaysOfTheWeek,
		},
		{
			"weekly job hours out of range",
			WeeklyJob(
				1,
				NewWeekdays(time.Monday),
				NewAtTimes(
					NewAtTime(100, 0, 0),
				),
			),
			nil,
			ErrWeeklyJobHours,
		},
		{
			"weekly job minutes out of range",
			WeeklyJob(
				1,
				NewWeekdays(time.Monday),
				NewAtTimes(
					NewAtTime(1, 100, 0),
				),
			),
			nil,
			ErrWeeklyJobMinutesSeconds,
		},
		{
			"weekly job seconds out of range",
			WeeklyJob(
				1,
				NewWeekdays(time.Monday),
				NewAtTimes(
					NewAtTime(1, 0, 100),
				),
			),
			nil,
			ErrWeeklyJobMinutesSeconds,
		},
		{
			"weekly job interval zero",
			WeeklyJob(
				0,
				NewWeekdays(time.Monday),
				NewAtTimes(
					NewAtTime(1, 0, 0),
				),
			),
			nil,
			ErrWeeklyJobZeroInterval,
		},
		{
			"monthly job at times nil",
			MonthlyJob(
				1,
				NewDaysOfTheMonth(1),
				nil,
			),
			nil,
			ErrMonthlyJobAtTimesNil,
		},
		{
			"monthly job at times empty",
			MonthlyJob(
				1,
				NewDaysOfTheMonth(1),
				func() []AtTime { return nil },
			),
			nil,
			ErrMonthlyJobAtTimesNil,
		},
		{
			"monthly job at time nil",
			MonthlyJob(
				1,
				NewDaysOfTheMonth(1),
				NewAtTimes(nil),
			),
			nil,
			ErrMonthlyJobAtTimeNil,
		},
		{
			"monthly job days out of range",
			MonthlyJob(
				1,
				NewDaysOfTheMonth(0),
				NewAtTimes(
					NewAtTime(1, 0, 0),
				),
			),
			nil,
			ErrMonthlyJobDays,
		},
		{
			"monthly job days out of range",
			MonthlyJob(
				1,
				nil,
				NewAtTimes(
					NewAtTime(1, 0, 0),
				),
			),
			nil,
			ErrMonthlyJobDaysNil,
		},
		{
			"monthly job hours out of range",
			MonthlyJob(
				1,
				NewDaysOfTheMonth(1),
				NewAtTimes(
					NewAtTime(100, 0, 0),
				),
			),
			nil,
			ErrMonthlyJobHours,
		},
		{
			"monthly job minutes out of range",
			MonthlyJob(
				1,
				NewDaysOfTheMonth(1),
				NewAtTimes(
					NewAtTime(1, 100, 0),
				),
			),
			nil,
			ErrMonthlyJobMinutesSeconds,
		},
		{
			"monthly job seconds out of range",
			MonthlyJob(
				1,
				NewDaysOfTheMonth(1),
				NewAtTimes(
					NewAtTime(1, 0, 100),
				),
			),
			nil,
			ErrMonthlyJobMinutesSeconds,
		},
		{
			"monthly job interval zero",
			MonthlyJob(
				0,
				NewDaysOfTheMonth(1),
				NewAtTimes(
					NewAtTime(1, 0, 0),
				),
			),
			nil,
			ErrMonthlyJobZeroInterval,
		},
		{
			"WithName no name",
			DurationJob(
				time.Second,
			),
			[]JobOption{WithName("")},
			ErrWithNameEmpty,
		},
		{
			"WithStartDateTime is zero",
			DurationJob(
				time.Second,
			),
			[]JobOption{WithStartAt(WithStartDateTime(time.Time{}))},
			ErrWithStartDateTimePast,
		},
		{
			"WithStartDateTime is in the past",
			DurationJob(
				time.Second,
			),
			[]JobOption{WithStartAt(WithStartDateTime(time.Now().Add(-time.Second)))},
			ErrWithStartDateTimePast,
		},
		{
			"WithStartDateTimePast is zero",
			DurationJob(
				time.Second,
			),
			[]JobOption{WithStartAt(WithStartDateTimePast(time.Time{}))},
			ErrWithStartDateTimePastZero,
		},
		{
			"WithStartDateTime is later than the end",
			DurationJob(
				time.Second,
			),
			[]JobOption{WithStopAt(WithStopDateTime(time.Now().Add(time.Second))), WithStartAt(WithStartDateTime(time.Now().Add(time.Hour)))},
			ErrStartTimeLaterThanEndTime,
		},
		{
			"WithStopDateTime is earlier than the start",
			DurationJob(
				time.Second,
			),
			[]JobOption{WithStartAt(WithStartDateTime(time.Now().Add(time.Hour))), WithStopAt(WithStopDateTime(time.Now().Add(time.Second)))},
			ErrStopTimeEarlierThanStartTime,
		},
		{
			"oneTimeJob start at is zero",
			OneTimeJob(OneTimeJobStartDateTime(time.Time{})),
			nil,
			ErrOneTimeJobStartDateTimePast,
		},
		{
			"oneTimeJob start at is in past",
			OneTimeJob(OneTimeJobStartDateTime(time.Now().Add(-time.Second))),
			nil,
			ErrOneTimeJobStartDateTimePast,
		},
		{
			"WithDistributedJobLocker is nil",
			DurationJob(
				time.Second,
			),
			[]JobOption{WithDistributedJobLocker(nil)},
			ErrWithDistributedJobLockerNil,
		},
		{
			"WithIdentifier is nil",
			DurationJob(
				time.Second,
			),
			[]JobOption{WithIdentifier(uuid.Nil)},
			ErrWithIdentifierNil,
		},
		{
			"WithLimitedRuns is zero",
			DurationJob(
				time.Second,
			),
			[]JobOption{WithLimitedRuns(0)},
			ErrWithLimitedRunsZero,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestScheduler(t,
				WithStopTimeout(time.Millisecond*50),
			)

			_, err := s.NewJob(tt.jd, NewTask(func() {}), tt.opts...)
			assert.ErrorIs(t, err, tt.err)
			require.NoError(t, s.Shutdown())
		})
		t.Run(tt.name+" global", func(t *testing.T) {
			s := newTestScheduler(t,
				WithStopTimeout(time.Millisecond*50),
				WithGlobalJobOptions(tt.opts...),
			)

			_, err := s.NewJob(tt.jd, NewTask(func() {}))
			assert.ErrorIs(t, err, tt.err)
			require.NoError(t, s.Shutdown())
		})
	}
}

func TestScheduler_NewJobTask(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	testFuncPtr := func() {}
	var nilFunc func()
	var nilCtxFunc func(context.Context)
	var nilFuncPtr *func()
	testFuncWithParams := func(_, _ string) {}
	testStruct := struct{}{}

	type count int
	n := 1
	pointer := &n

	tests := []struct {
		name string
		tsk  Task
		err  error
	}{
		{"task nil", nil, ErrNewJobTaskNil},
		{"task not func - nil", NewTask(nil), ErrNewJobTaskNotFunc},
		{"task not func - typed nil func", NewTask((func())(nil)), ErrNewJobTaskNotFunc},
		{"task not func - typed nil func var", NewTask(nilFunc), ErrNewJobTaskNotFunc},
		{"task not func - pointer to nil func", NewTask(&nilFunc), ErrNewJobTaskNotFunc},
		{"task not func - nil func pointer", NewTask(nilFuncPtr), ErrNewJobTaskNotFunc},
		{"task not func - typed nil context func", NewTask(nilCtxFunc), ErrNewJobTaskNotFunc},
		{"task not func - string", NewTask("not a func"), ErrNewJobTaskNotFunc},
		{"task func is pointer", NewTask(&testFuncPtr), nil},
		{"parameter number does not match", NewTask(testFuncWithParams, "one"), ErrNewJobWrongNumberOfParameters},
		{"parameter type does not match", NewTask(testFuncWithParams, "one", 2), ErrNewJobWrongTypeOfParameters},
		{"parameter number does not match - ptr", NewTask(&testFuncWithParams, "one"), ErrNewJobWrongNumberOfParameters},
		{"parameter type does not match - ptr", NewTask(&testFuncWithParams, "one", 2), ErrNewJobWrongTypeOfParameters},
		{"all good struct", NewTask(func(_ struct{}) {}, struct{}{}), nil},
		{"all good interface", NewTask(func(_ any) {}, struct{}{}), nil},
		{"all good any", NewTask(func(_ any) {}, struct{}{}), nil},
		{"all good slice", NewTask(func(_ []struct{}) {}, []struct{}{}), nil},
		{"all good chan", NewTask(func(_ chan struct{}) {}, make(chan struct{})), nil},
		{"all good pointer", NewTask(func(_ *struct{}) {}, &testStruct), nil},
		{"all good map", NewTask(func(_ map[string]struct{}) {}, make(map[string]struct{})), nil},
		{"all good", NewTask(&testFuncWithParams, "one", "two"), nil},
		{"parameter type does not match - different argument types against variadic parameters", NewTask(func(_ ...string) {}, "one", 2), ErrNewJobWrongTypeOfParameters},
		{"parameter number does not match - missing variadic fixed argument", NewTask(func(_ int, _ ...string) {}), ErrNewJobWrongNumberOfParameters},
		{"parameter number does not match - missing second variadic fixed argument", NewTask(func(_ int, _ string, _ ...bool) {}, 1), ErrNewJobWrongNumberOfParameters},
		{"parameter number does not match - variadic with injected context", NewTask(func(_ context.Context, _ int, _ ...string) {}), ErrNewJobWrongNumberOfParameters},
		{"parameter number does not match - variadic with explicit context", NewTask(func(_ context.Context, _ int, _ ...string) {}, context.Background()), ErrNewJobWrongNumberOfParameters},
		{"all good minimum arguments - variadic", NewTask(func(_ int, _ ...string) {}, 1), nil},
		{"all good minimum arguments - variadic with injected context", NewTask(func(_ context.Context, _ int, _ ...string) {}, 1), nil},
		{"all good string - variadic", NewTask(func(_ ...string) {}, "one", "two"), nil},
		{"all good mixed variadic", NewTask(func(_ int, _ ...string) {}, 1, "one", "two"), nil},
		{"all good struct - variadic", NewTask(func(_ ...any) {}, struct{}{}), nil},
		{"all good no arguments passed in - variadic", NewTask(func(_ ...any) {}), nil},
		{"all good - interface variadic, int, string", NewTask(func(_ ...any) {}, 1, "2", 3.0), nil},
		{"parameter type does not match - different argument types against interface variadic parameters", NewTask(func(_ ...io.Reader) {}, os.Stdout, any(3.0)), ErrNewJobWrongTypeOfParameters},
		{"string to any", NewTask(func(any) {}, "value"), nil},
		{"integer pointer", NewTask(func(*int) {}, &n), nil},
		{"nested pointer", NewTask(func(**int) {}, &pointer), nil},
		{"implemented interface", NewTask(func(fmt.Stringer) {}, time.Second), nil},
		{"typed nil pointer", NewTask(func(*int) {}, (*int)(nil)), nil},
		{"receive channel", NewTask(func(<-chan int) {}, make(chan int)), nil},
		{"named integer", NewTask(func(count) {}, count(1)), nil},
		{"variadic fixed pointer", NewTask(func(*int, ...string) {}, &n, "value"), nil},
		{"different struct", NewTask(func(struct{ A int }) {}, struct{ B int }{}), ErrNewJobWrongTypeOfParameters},
		{"different slice", NewTask(func([]int) {}, []string{}), ErrNewJobWrongTypeOfParameters},
		{"different map", NewTask(func(map[string]int) {}, map[string]string{}), ErrNewJobWrongTypeOfParameters},
		{"different function", NewTask(func(func(int)) {}, func(string) {}), ErrNewJobWrongTypeOfParameters},
		{"different pointer", NewTask(func(*int) {}, new(string)), ErrNewJobWrongTypeOfParameters},
		{"unimplemented interface", NewTask(func(fmt.Stringer) {}, struct{}{}), ErrNewJobWrongTypeOfParameters},
		{"convertible integer", NewTask(func(count) {}, 1), ErrNewJobWrongTypeOfParameters},
		{"wrong channel direction", NewTask(func(chan int) {}, make(<-chan int)), ErrNewJobWrongTypeOfParameters},
		{"untyped nil", NewTask(func(any) {}, nil), ErrNewJobWrongTypeOfParameters},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestScheduler(t)

			_, err := s.NewJob(DurationJob(time.Second), tt.tsk)
			assert.ErrorIs(t, err, tt.err)
			require.NoError(t, s.Shutdown())
		})
	}
}

func TestScheduler_WithOptionsErrors(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)
	tests := []struct {
		name string
		opt  SchedulerOption
		err  error
	}{
		{
			"WithClock nil",
			WithClock(nil),
			ErrWithClockNil,
		},
		{
			"WithDistributedElector nil",
			WithDistributedElector(nil),
			ErrWithDistributedElectorNil,
		},
		{
			"WithDistributedLocker nil",
			WithDistributedLocker(nil),
			ErrWithDistributedLockerNil,
		},
		{
			"WithLimitConcurrentJobs limit 0",
			WithLimitConcurrentJobs(0, LimitModeWait),
			ErrWithLimitConcurrentJobsZero,
		},
		{
			"WithLocation nil",
			WithLocation(nil),
			ErrWithLocationNil,
		},
		{
			"WithLogger nil",
			WithLogger(nil),
			ErrWithLoggerNil,
		},
		{
			"WithStopTimeout 0",
			WithStopTimeout(0),
			ErrWithStopTimeoutZeroOrNegative,
		},
		{
			"WithStopTimeout -1",
			WithStopTimeout(-1),
			ErrWithStopTimeoutZeroOrNegative,
		},
		{
			"WithMonitorer nil",
			WithMonitor(nil),
			ErrWithMonitorNil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewScheduler(tt.opt)
			assert.ErrorIs(t, err, tt.err)
		})
	}
}

func TestScheduler_Singleton(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)
	tests := []struct {
		name        string
		duration    time.Duration
		limitMode   LimitMode
		runCount    int
		expectedMin time.Duration
		expectedMax time.Duration
	}{
		{
			"singleton mode reschedule",
			time.Millisecond * 100,
			LimitModeReschedule,
			3,
			time.Millisecond * 600,
			time.Millisecond * 1100,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			jobRanCh := make(chan struct{}, 10)

			s := newTestScheduler(t,
				WithStopTimeout(1*time.Second),
				WithLocation(time.Local),
			)

			_, err := s.NewJob(
				DurationJob(
					tt.duration,
				),
				NewTask(func() {
					time.Sleep(tt.duration * 2)
					jobRanCh <- struct{}{}
				}),
				WithSingletonMode(tt.limitMode),
			)
			require.NoError(t, err)

			start := time.Now()
			s.Start()

			var runCount int
			for runCount < tt.runCount {
				select {
				case <-jobRanCh:
					runCount++
				case <-time.After(time.Second):
					t.Fatalf("timed out waiting for jobs to run")
				}
			}

			stop := time.Now()
			require.NoError(t, s.Shutdown())

			assert.GreaterOrEqual(t, stop.Sub(start), tt.expectedMin)
			assert.LessOrEqual(t, stop.Sub(start), tt.expectedMax)
		})
	}
}

func TestScheduler_Singleton_UpdateLimitMode(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)
	tests := []struct {
		name    string
		initial LimitMode
		updated LimitMode
	}{
		{
			"reschedule updated to wait",
			LimitModeReschedule,
			LimitModeWait,
		},
		{
			"wait updated to reschedule",
			LimitModeWait,
			LimitModeReschedule,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			jobRanCh := make(chan struct{}, 1000)
			task := NewTask(func() {
				jobRanCh <- struct{}{}
			})

			s := newTestScheduler(t)

			j, err := s.NewJob(
				DurationJob(10*time.Millisecond),
				task,
				WithSingletonMode(tt.initial),
			)
			require.NoError(t, err)

			s.Start()

			select {
			case <-jobRanCh:
			case <-time.After(time.Second):
				t.Fatalf("timed out waiting for the job to run before the update")
			}

			_, err = s.Update(
				j.ID(),
				DurationJob(10*time.Millisecond),
				task,
				WithSingletonMode(tt.updated),
			)
			require.NoError(t, err)

			// more runs than could have been buffered before the update
			for runCount := 0; runCount < 5; runCount++ {
				select {
				case <-jobRanCh:
				case <-time.After(time.Second):
					t.Fatalf("job stopped running after the update, runs seen: %d", runCount)
				}
			}

			require.NoError(t, s.Shutdown())
		})
	}
}

// A run queued in wait mode must not free the limiter block taken by a run
// queued after the update to reschedule mode.
func TestScheduler_Singleton_UpdateWaitToReschedule_QueuedRuns(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	var runs atomic.Int32
	started := make(chan struct{}, 10)
	release := make(chan struct{}, 10)
	task := NewTask(func() {
		runs.Add(1)
		started <- struct{}{}
		<-release
	})
	waitStarted := func() {
		t.Helper()
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for a run to start")
		}
	}
	// lets the executor take in a requested run before the next step.
	settle := func() { time.Sleep(50 * time.Millisecond) }

	s := newTestScheduler(t)
	j, err := s.NewJob(
		DurationJob(time.Hour),
		task,
		WithSingletonMode(LimitModeWait),
		WithStartAt(WithStartImmediately()),
	)
	require.NoError(t, err)
	s.Start()
	waitStarted() // run 1 blocks

	require.NoError(t, j.RunNow()) // run 2 queued in wait mode
	settle()

	j, err = s.Update(j.ID(), DurationJob(time.Hour), task, WithSingletonMode(LimitModeReschedule))
	require.NoError(t, err)

	require.NoError(t, j.RunNow()) // run 3 takes the limiter block
	settle()

	release <- struct{}{} // run 1 ends
	waitStarted()         // run 2 blocks

	require.NoError(t, j.RunNow()) // skipped: run 3 still holds the block
	settle()

	for i := 0; i < 5; i++ {
		release <- struct{}{}
	}
	waitStarted() // run 3
	settle()
	assert.Equal(t, int32(3), runs.Load())

	require.NoError(t, s.Shutdown())
}

func TestScheduler_LimitMode(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)
	tests := []struct {
		name        string
		numJobs     int
		limit       uint
		limitMode   LimitMode
		duration    time.Duration
		expectedMin time.Duration
		expectedMax time.Duration
	}{
		{
			"limit mode reschedule",
			10,
			2,
			LimitModeReschedule,
			time.Millisecond * 100,
			time.Millisecond * 400,
			time.Millisecond * 700,
		},
		{
			"limit mode wait",
			10,
			2,
			LimitModeWait,
			time.Millisecond * 100,
			time.Millisecond * 200,
			time.Millisecond * 500,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestScheduler(t,
				WithLimitConcurrentJobs(tt.limit, tt.limitMode),
				WithStopTimeout(2*time.Second),
			)

			jobRanCh := make(chan struct{}, 20)

			for i := 0; i < tt.numJobs; i++ {
				_, err := s.NewJob(
					DurationJob(tt.duration),
					NewTask(func() {
						time.Sleep(tt.duration / 2)
						jobRanCh <- struct{}{}
					}),
				)
				require.NoError(t, err)
			}

			start := time.Now()
			s.Start()

			var runCount int
			for runCount < tt.numJobs {
				select {
				case <-jobRanCh:
					runCount++
				case <-time.After(time.Second):
					t.Fatalf("timed out waiting for jobs to run")
				}
			}
			stop := time.Now()
			require.NoError(t, s.Shutdown())

			assert.GreaterOrEqual(t, stop.Sub(start), tt.expectedMin)
			assert.LessOrEqual(t, stop.Sub(start), tt.expectedMax)
		})
	}
}

func TestScheduler_LimitMode_StopAndStart(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)
	tests := []struct {
		name      string
		limitMode LimitMode
	}{
		{
			"limit mode reschedule",
			LimitModeReschedule,
		},
		{
			"limit mode wait",
			LimitModeWait,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestScheduler(t,
				WithLimitConcurrentJobs(1, tt.limitMode),
			)

			jobRanCh := make(chan struct{}, 1000)

			_, err := s.NewJob(
				DurationJob(time.Millisecond),
				NewTask(func() {
					jobRanCh <- struct{}{}
				}),
				WithStartAt(WithStartImmediately()),
			)
			require.NoError(t, err)

			// the job must run after every start, which under the race
			// detector also checks the executor's state across restarts.
			for i := 0; i < 3; i++ {
				s.Start()
				select {
				case <-jobRanCh:
				case <-time.After(time.Second):
					t.Fatalf("timed out waiting for the job to run after start %d", i+1)
				}
				require.NoError(t, s.StopJobs())
				// drop the runs of this start, so the next one has to run again.
				for len(jobRanCh) > 0 {
					<-jobRanCh
				}
			}
			require.NoError(t, s.Shutdown())
		})
	}
}

func TestScheduler_LimitModeAndSingleton(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)
	tests := []struct {
		name          string
		numJobs       int
		limit         uint
		limitMode     LimitMode
		singletonMode LimitMode
		duration      time.Duration
		expectedMin   time.Duration
		expectedMax   time.Duration
	}{
		{
			"limit mode reschedule",
			10,
			2,
			LimitModeReschedule,
			LimitModeReschedule,
			time.Millisecond * 100,
			time.Millisecond * 400,
			time.Millisecond * 700,
		},
		{
			"limit mode wait",
			10,
			2,
			LimitModeWait,
			LimitModeWait,
			time.Millisecond * 100,
			time.Millisecond * 200,
			time.Millisecond * 500,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestScheduler(t,
				WithLimitConcurrentJobs(tt.limit, tt.limitMode),
				WithStopTimeout(2*time.Second),
			)

			jobRanCh := make(chan int, 20)

			for i := 0; i < tt.numJobs; i++ {
				jobNum := i
				_, err := s.NewJob(
					DurationJob(tt.duration),
					NewTask(func() {
						time.Sleep(tt.duration / 2)
						jobRanCh <- jobNum
					}),
					WithSingletonMode(tt.singletonMode),
				)
				require.NoError(t, err)
			}

			start := time.Now()
			s.Start()

			jobsRan := make(map[int]int)
			var runCount int
			for runCount < tt.numJobs {
				select {
				case jobNum := <-jobRanCh:
					runCount++
					jobsRan[jobNum]++
				case <-time.After(time.Second):
					t.Fatalf("timed out waiting for jobs to run")
				}
			}
			stop := time.Now()
			require.NoError(t, s.Shutdown())

			assert.GreaterOrEqual(t, stop.Sub(start), tt.expectedMin)
			assert.LessOrEqual(t, stop.Sub(start), tt.expectedMax)
			for _, count := range jobsRan {
				if tt.singletonMode == LimitModeWait {
					assert.Equal(t, 1, count)
				} else {
					assert.LessOrEqual(t, count, 5)
				}
			}
		})
	}
}

func TestScheduler_OneTimeJob_DoesNotCleanupNext(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	schedulerStartTime := time.Date(2024, time.April, 3, 4, 5, 0, 0, time.UTC)

	tests := []struct {
		name      string
		runAt     time.Time
		fakeClock *clockwork.FakeClock
		assertErr require.ErrorAssertionFunc
		// asserts things about schedules, advance time and perform new assertions
		advanceAndAsserts []func(
			t *testing.T,
			j Job,
			clock *clockwork.FakeClock,
			runs *atomic.Uint32,
		)
	}{
		{
			name:      "exhausted run do does not cleanup next item",
			runAt:     time.Date(2024, time.April, 22, 4, 5, 0, 0, time.UTC),
			fakeClock: clockwork.NewFakeClockAt(schedulerStartTime),
			advanceAndAsserts: []func(t *testing.T, j Job, clock *clockwork.FakeClock, runs *atomic.Uint32){
				func(t *testing.T, j Job, clock *clockwork.FakeClock, runs *atomic.Uint32) {
					require.Equal(t, uint32(0), runs.Load())

					// last not initialized
					lastRunAt, err := j.LastRun()
					require.NoError(t, err)
					require.Equal(t, time.Time{}, lastRunAt)

					// next is now
					expected := time.Date(2024, time.April, 22, 4, 5, 0, 0, time.UTC)
					nextRunAt, err := j.NextRun()
					require.NoError(t, err)
					require.Equal(t, expected, nextRunAt.UTC())

					// advance and eventually run
					oneSecondAfterNextRun := expected.Add(1 * time.Second)

					clock.Advance(oneSecondAfterNextRun.Sub(schedulerStartTime))
					require.Eventually(t, func() bool {
						return uint32(1) == runs.Load()
					}, 3*time.Second, 100*time.Millisecond)

					// last was run
					lastRunAt, err = j.LastRun()
					require.NoError(t, err)
					require.WithinDuration(t, expected, lastRunAt, 1*time.Second)

					nextRunAt, err = j.NextRun()
					require.NoError(t, err)
					require.Equal(t, time.Time{}, nextRunAt)
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestScheduler(t, WithClock(tt.fakeClock), WithLocation(time.UTC))
			t.Cleanup(func() {
				require.NoError(t, s.Shutdown())
			})

			runs := atomic.Uint32{}
			j, err := s.NewJob(
				OneTimeJob(OneTimeJobStartDateTime(tt.runAt)),
				NewTask(func() {
					runs.Add(1)
				}),
			)
			if tt.assertErr != nil {
				tt.assertErr(t, err)
			} else {
				require.NoError(t, err)
				s.Start()

				for _, advanceAndAssert := range tt.advanceAndAsserts {
					advanceAndAssert(t, j, tt.fakeClock, &runs)
				}
			}
		})
	}
}

var _ Elector = (*testElector)(nil)

type testElector struct {
	mu            sync.Mutex
	leaderElected bool
	notLeader     chan struct{}
}

func (t *testElector) IsLeader(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return errors.New("done")
	default:
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.leaderElected {
		t.notLeader <- struct{}{}
		return errors.New("already elected leader")
	}
	t.leaderElected = true
	return nil
}

var _ Locker = (*testLocker)(nil)

type testLocker struct {
	mu        sync.Mutex
	jobLocked bool
	notLocked chan struct{}
}

func (t *testLocker) Lock(_ context.Context, _ string) (Lock, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.jobLocked {
		t.notLocked <- struct{}{}
		return nil, errors.New("job already locked")
	}
	t.jobLocked = true
	return &testLock{}, nil
}

var _ Lock = (*testLock)(nil)

type testLock struct{}

func (t testLock) Unlock(_ context.Context) error {
	return nil
}

func TestScheduler_WithDistributed(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)
	notLocked := make(chan struct{}, 10)
	notLeader := make(chan struct{}, 10)

	tests := []struct {
		name          string
		count         int
		runCount      int
		schedulerOpts []SchedulerOption
		jobOpts       []JobOption
		assertions    func(*testing.T)
	}{
		{
			"3 schedulers with elector",
			3,
			1,
			[]SchedulerOption{
				WithDistributedElector(&testElector{notLeader: notLeader}),
			},
			nil,
			func(t *testing.T) {
				timeout := time.Now().Add(1 * time.Second)
				var notLeaderCount int
				for !time.Now().After(timeout) {
					select {
					case <-notLeader:
						notLeaderCount++
					default:
					}
				}
				assert.Equal(t, 2, notLeaderCount)
			},
		},
		{
			"3 schedulers with locker",
			3,
			1,
			[]SchedulerOption{
				WithDistributedLocker(&testLocker{notLocked: notLocked}),
			},
			nil,
			func(_ *testing.T) {
				timeout := time.Now().Add(1 * time.Second)
				var notLockedCount int
				for !time.Now().After(timeout) {
					select {
					case <-notLocked:
						notLockedCount++
					default:
					}
				}

				assert.Equal(t, 2, notLockedCount)
			},
		},
		{
			"3 schedulers and job with Distributed locker",
			3,
			1,
			nil,
			[]JobOption{
				WithDistributedJobLocker(&testLocker{notLocked: notLocked}),
			},
			func(_ *testing.T) {
				timeout := time.Now().Add(1 * time.Second)
				var notLockedCount int
				for !time.Now().After(timeout) {
					select {
					case <-notLocked:
						notLockedCount++
					default:
					}
				}

				assert.Equal(t, 2, notLockedCount)
			},
		},
		{
			"3 schedulers and job with disabled Distributed locker",
			3,
			3,
			[]SchedulerOption{
				WithDistributedLocker(&testLocker{notLocked: notLocked}),
			},
			[]JobOption{
				WithDisabledDistributedJobLocker(true),
			},
			func(_ *testing.T) {
				timeout := time.Now().Add(1 * time.Second)
				var notLockedCount int
				for !time.Now().After(timeout) {
					select {
					case <-notLocked:
						notLockedCount++
					default:
					}
				}

				assert.Equal(t, 0, notLockedCount)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			jobsRan := make(chan struct{}, 20)
			ctx, cancel := context.WithCancel(context.Background())
			schedulersDone := make(chan struct{}, tt.count)

			var (
				runCount  int
				doneCount int
			)

			for i := tt.count; i > 0; i-- {
				s := newTestScheduler(t,
					tt.schedulerOpts...,
				)
				jobOpts := []JobOption{
					WithStartAt(
						WithStartImmediately(),
					),
					WithLimitedRuns(1),
				}
				jobOpts = append(jobOpts, tt.jobOpts...)

				go func() {
					s.Start()
					_, err := s.NewJob(
						DurationJob(
							time.Second,
						),
						NewTask(
							func() {
								time.Sleep(100 * time.Millisecond)
								jobsRan <- struct{}{}
							},
						),
						jobOpts...,
					)
					require.NoError(t, err)

					<-ctx.Done()
					err = s.Shutdown()
					require.NoError(t, err)
					schedulersDone <- struct{}{}
				}()
			}

		RunCountLoop:
			for {
				select {
				case <-jobsRan:
					runCount++
					if runCount >= tt.runCount {
						break RunCountLoop
					}
				case <-time.After(time.Second):
					t.Error("timed out waiting for job to run")
					break RunCountLoop
				}
			}

			cancel()
			assert.Equal(t, tt.runCount, runCount)

		DoneCountLoop:
			for {
				select {
				case <-schedulersDone:
					doneCount++
					if doneCount >= tt.count {
						break DoneCountLoop
					}
				case <-time.After(3 * time.Second):
					t.Error("timed out waiting for schedulers to shutdown")
					break DoneCountLoop
				}
			}

			assert.Equal(t, tt.count, doneCount)

			time.Sleep(time.Second)
			tt.assertions(t)
		})
	}
}

var _ Locker = (*ctxRecordingLocker)(nil)

type ctxRecordingLocker struct {
	unlockCtxErr chan error
}

func (l *ctxRecordingLocker) Lock(_ context.Context, _ string) (Lock, error) {
	return &ctxRecordingLock{unlockCtxErr: l.unlockCtxErr}, nil
}

var _ Lock = (*ctxRecordingLock)(nil)

type ctxRecordingLock struct {
	unlockCtxErr chan error
}

func (l *ctxRecordingLock) Unlock(ctx context.Context) error {
	l.unlockCtxErr <- ctx.Err()
	return ctx.Err()
}

func TestScheduler_WithDistributedLocker_UnlockAfterShutdown(t *testing.T) {
	tests := []struct {
		name          string
		schedulerOpts func(Locker) []SchedulerOption
		jobOpts       func(Locker) []JobOption
	}{
		{
			"scheduler locker",
			func(l Locker) []SchedulerOption { return []SchedulerOption{WithDistributedLocker(l)} },
			func(_ Locker) []JobOption { return nil },
		},
		{
			"job locker",
			func(_ Locker) []SchedulerOption { return nil },
			func(l Locker) []JobOption { return []JobOption{WithDistributedJobLocker(l)} },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			locker := &ctxRecordingLocker{unlockCtxErr: make(chan error, 1)}
			s := newTestScheduler(t, tt.schedulerOpts(locker)...)

			started := make(chan struct{}, 1)
			_, err := s.NewJob(
				DurationJob(time.Hour),
				NewTask(func(ctx context.Context) {
					started <- struct{}{}
					// return once the scheduler cancels the job's context
					<-ctx.Done()
				}),
				append([]JobOption{WithStartAt(WithStartImmediately())}, tt.jobOpts(locker)...)...,
			)
			require.NoError(t, err)

			s.Start()
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for the job to start")
			}

			require.NoError(t, s.Shutdown())

			select {
			case err := <-locker.unlockCtxErr:
				assert.NoError(t, err, "the lock must be released with a usable context")
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for the lock to be released")
			}
		})
	}
}

// TestScheduler_WithDistributedElector_NotLeaderNextRun asserts that a run
// skipped because the elector reports another leader leaves the job's next
// run in the future, as it does for a run skipped by a locker.
func TestScheduler_WithDistributedElector_NotLeaderNextRun(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	start := time.Date(2024, time.January, 1, 9, 0, 0, 0, time.UTC)
	fakeClock := clockwork.NewFakeClockAt(start)

	s := newTestScheduler(t,
		WithClock(fakeClock),
		WithDistributedElector(&testElector{leaderElected: true, notLeader: make(chan struct{}, 1)}),
	)
	j, err := s.NewJob(DurationJob(time.Second), NewTask(func() {}))
	require.NoError(t, err)

	s.Start()
	fakeClock.Advance(time.Second)

	require.Eventually(t, func() bool {
		nextRun, err := j.NextRun()
		return err == nil && nextRun.Equal(start.Add(2*time.Second))
	}, 3*time.Second, 100*time.Millisecond)

	require.NoError(t, s.Shutdown())
}

// TestScheduler_LimitModeReschedule_SkippedRunNextRun asserts that a run
// skipped because the job is still running leaves the job's next run in the
// future, as it does for a run skipped by a locker or an elector.
func TestScheduler_LimitModeReschedule_SkippedRunNextRun(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)
	tests := []struct {
		name         string
		schedulerOpt []SchedulerOption
		jobOpt       []JobOption
	}{
		{
			"singleton mode reschedule",
			nil,
			[]JobOption{WithSingletonMode(LimitModeReschedule)},
		},
		{
			"limit mode reschedule",
			[]SchedulerOption{WithLimitConcurrentJobs(1, LimitModeReschedule)},
			nil,
		},
		{
			"limit mode reschedule with singleton mode",
			[]SchedulerOption{WithLimitConcurrentJobs(2, LimitModeReschedule)},
			[]JobOption{WithSingletonMode(LimitModeReschedule)},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			start := time.Date(2024, time.January, 1, 9, 0, 0, 0, time.UTC)
			fakeClock := clockwork.NewFakeClockAt(start)

			s := newTestScheduler(t, append(tt.schedulerOpt, WithClock(fakeClock))...)

			jobStarted := make(chan struct{}, 1)
			jobRelease := make(chan struct{})
			j, err := s.NewJob(
				DurationJob(time.Second),
				NewTask(func() {
					jobStarted <- struct{}{}
					<-jobRelease
				}),
				tt.jobOpt...,
			)
			require.NoError(t, err)

			s.Start()
			fakeClock.Advance(time.Second)

			select {
			case <-jobStarted:
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for the job to start")
			}
			require.Eventually(t, func() bool {
				nextRun, err := j.NextRun()
				return err == nil && nextRun.Equal(start.Add(2*time.Second))
			}, 3*time.Second, 10*time.Millisecond)

			// the job is still running, so this run is skipped
			fakeClock.Advance(time.Second)

			require.Eventually(t, func() bool {
				nextRun, err := j.NextRun()
				return err == nil && nextRun.Equal(start.Add(3*time.Second))
			}, 3*time.Second, 10*time.Millisecond)

			close(jobRelease)
			require.NoError(t, s.Shutdown())
		})
	}
}

func TestScheduler_RemoveJob(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)
	tests := []struct {
		name   string
		addJob bool
		err    error
	}{
		{
			"success",
			true,
			nil,
		},
		{
			"job not found",
			false,
			ErrJobNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestScheduler(t)

			var id uuid.UUID
			if tt.addJob {
				j, err := s.NewJob(DurationJob(time.Second), NewTask(func() {}))
				require.NoError(t, err)
				id = j.ID()
			} else {
				id = uuid.New()
			}

			err := s.RemoveJob(id)
			assert.ErrorIs(t, err, tt.err)
			require.NoError(t, s.Shutdown())
		})
	}
}

func TestScheduler_JobsWaitingInQueue(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)
	tests := []struct {
		name            string
		limit           uint
		mode            LimitMode
		startAt         func() OneTimeJobStartAtOption
		expectedInQueue int
	}{
		{
			"with mode wait limit 1",
			1,
			LimitModeWait,
			func() OneTimeJobStartAtOption {
				return OneTimeJobStartDateTime(time.Now().Add(10 * time.Millisecond))
			},
			4,
		},
		{
			"with mode wait limit 10",
			10,
			LimitModeWait,
			func() OneTimeJobStartAtOption {
				return OneTimeJobStartDateTime(time.Now().Add(10 * time.Millisecond))
			},
			0,
		},
		{
			"with mode Reschedule",
			1,
			LimitModeReschedule,
			func() OneTimeJobStartAtOption {
				return OneTimeJobStartDateTime(time.Now().Add(10 * time.Millisecond))
			},
			0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestScheduler(t, WithLimitConcurrentJobs(tt.limit, tt.mode))
			for i := 0; i <= 4; i++ {
				_, err := s.NewJob(OneTimeJob(tt.startAt()), NewTask(func() { time.Sleep(500 * time.Millisecond) }))
				require.NoError(t, err)
			}
			s.Start()
			time.Sleep(20 * time.Millisecond)
			assert.Equal(t, tt.expectedInQueue, s.JobsWaitingInQueue())
			require.NoError(t, s.Shutdown())
		})
	}
}

func TestScheduler_RemoveLotsOfJobs(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)
	tests := []struct {
		name    string
		numJobs int
	}{
		{
			"10 successes",
			10,
		},
		{
			"100 successes",
			100,
		},
		{
			"1000 successes",
			1000,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestScheduler(t)

			var ids []uuid.UUID
			for i := 0; i < tt.numJobs; i++ {
				j, err := s.NewJob(DurationJob(time.Second), NewTask(func() { time.Sleep(20 * time.Second) }))
				require.NoError(t, err)
				ids = append(ids, j.ID())
			}

			for _, id := range ids {
				err := s.RemoveJob(id)
				require.NoError(t, err)
			}

			assert.Len(t, s.Jobs(), 0)
			require.NoError(t, s.Shutdown())
		})
	}
}

func TestScheduler_RemoveByTagsCopiesTags(t *testing.T) {
	s := &scheduler{
		shutdownCtx:        context.Background(),
		removeJobsByTagsCh: make(chan []string, 1),
	}
	tags := []string{"batch"}
	s.RemoveByTags(tags...)
	tags[0] = "keep"
	assert.Equal(t, []string{"batch"}, <-s.removeJobsByTagsCh)
}

func TestScheduler_RemoveJob_RemoveSelf(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)
	s := newTestScheduler(t)
	s.Start()

	_, err := s.NewJob(
		DurationJob(100*time.Millisecond),
		NewTask(func() {}),
		WithEventListeners(
			BeforeJobRuns(
				func(_ uuid.UUID, _ string) {
					s.RemoveByTags("tag1")
				},
			),
		),
		WithTags("tag1"),
	)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		return len(s.Jobs()) == 0
	}, time.Second, 10*time.Millisecond)
	assert.NoError(t, s.Shutdown())
}

func TestScheduler_WithEventListeners(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	listenerRunCh := make(chan error, 1)
	testErr := errors.New("test error")
	tests := []struct {
		name      string
		tsk       Task
		el        EventListener
		expectRun bool
		expectErr error
	}{
		{
			"AfterJobRuns",
			NewTask(func() {}),
			AfterJobRuns(func(_ uuid.UUID, _ string) {
				listenerRunCh <- nil
			}),
			true,
			nil,
		},
		{
			"AfterJobRunsWithError - error",
			NewTask(func() error { return testErr }),
			AfterJobRunsWithError(func(_ uuid.UUID, _ string, err error) {
				listenerRunCh <- err
			}),
			true,
			testErr,
		},
		{
			"AfterJobRunsWithError - multiple return values, including error",
			NewTask(func() (bool, error) { return false, testErr }),
			AfterJobRunsWithError(func(_ uuid.UUID, _ string, err error) {
				listenerRunCh <- err
			}),
			true,
			testErr,
		},
		{
			"AfterJobRunsWithError - no error",
			NewTask(func() error { return nil }),
			AfterJobRunsWithError(func(_ uuid.UUID, _ string, err error) {
				listenerRunCh <- err
			}),
			false,
			nil,
		},
		{
			"BeforeJobRuns",
			NewTask(func() {}),
			BeforeJobRuns(func(_ uuid.UUID, _ string) {
				listenerRunCh <- nil
			}),
			true,
			nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestScheduler(t)
			_, err := s.NewJob(
				DurationJob(time.Minute*10),
				tt.tsk,
				WithStartAt(
					WithStartImmediately(),
				),
				WithEventListeners(tt.el),
				WithLimitedRuns(1),
			)
			require.NoError(t, err)

			s.Start()
			if tt.expectRun {
				select {
				case err = <-listenerRunCh:
					assert.ErrorIs(t, err, tt.expectErr)
				case <-time.After(time.Second):
					t.Fatal("timed out waiting for listener to run")
				}
			} else {
				select {
				case err = <-listenerRunCh:
					t.Fatal("listener ran when it shouldn't have", err)
				case <-time.After(time.Millisecond * 100):
				}
			}

			require.NoError(t, s.Shutdown())
		})
	}
}

func TestScheduler_WithLocker_WithEventListeners(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	listenerRunCh := make(chan error, 1)
	tests := []struct {
		name      string
		locker    Locker
		tsk       Task
		el        EventListener
		expectRun bool
		expectErr error
	}{
		{
			"AfterLockError",
			errorLocker{},
			NewTask(func() {}),
			AfterLockError(func(_ uuid.UUID, _ string, _ error) {
				listenerRunCh <- nil
			}),
			true,
			nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestScheduler(t)
			_, err := s.NewJob(
				DurationJob(time.Minute*10),
				tt.tsk,
				WithStartAt(
					WithStartImmediately(),
				),
				WithDistributedJobLocker(tt.locker),
				WithEventListeners(tt.el),
				WithLimitedRuns(1),
			)
			require.NoError(t, err)

			s.Start()
			if tt.expectRun {
				select {
				case err = <-listenerRunCh:
					assert.ErrorIs(t, err, tt.expectErr)
				case <-time.After(time.Second):
					t.Fatal("timed out waiting for listener to run")
				}
			} else {
				select {
				case err = <-listenerRunCh:
					t.Fatal("listener ran when it shouldn't have", err)
				case <-time.After(time.Millisecond * 100):
				}
			}

			require.NoError(t, s.Shutdown())
		})
	}
}

func TestScheduler_ManyJobs(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	s := newTestScheduler(t)
	jobsRan := make(chan struct{}, 20000)

	for i := 1; i <= 1000; i++ {
		_, err := s.NewJob(
			DurationJob(
				time.Millisecond*100,
			),
			NewTask(
				func() {
					jobsRan <- struct{}{}
				},
			),
			WithStartAt(WithStartImmediately()),
		)
		require.NoError(t, err)
	}

	s.Start()
	time.Sleep(1 * time.Second)
	require.NoError(t, s.Shutdown())
	close(jobsRan)

	var count int
	for range jobsRan {
		count++
	}

	assert.GreaterOrEqual(t, count, 9900)
	assert.LessOrEqual(t, count, 11000)
}

func TestScheduler_RunJobNow(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	chDuration := make(chan struct{}, 10)
	chMonthly := make(chan struct{}, 10)
	chDurationImmediate := make(chan struct{}, 10)
	chDurationSingleton := make(chan struct{}, 10)
	chOneTime := make(chan struct{}, 10)

	tests := []struct {
		name         string
		ch           chan struct{}
		j            JobDefinition
		fun          any
		opts         []JobOption
		expectedDiff func() time.Duration
		expectedRuns int
	}{
		{
			"duration job",
			chDuration,
			DurationJob(time.Second * 10),
			func() {
				chDuration <- struct{}{}
			},
			nil,
			func() time.Duration {
				return 0
			},
			1,
		},
		{
			"monthly job",
			chMonthly,
			MonthlyJob(1, NewDaysOfTheMonth(1), NewAtTimes(NewAtTime(0, 0, 0))),
			func() {
				chMonthly <- struct{}{}
			},
			nil,
			func() time.Duration {
				return 0
			},
			1,
		},
		{
			"duration job - start immediately",
			chDurationImmediate,
			DurationJob(time.Second * 5),
			func() {
				chDurationImmediate <- struct{}{}
			},
			[]JobOption{
				WithStartAt(
					WithStartImmediately(),
				),
			},
			func() time.Duration {
				return 5 * time.Second
			},
			2,
		},
		{
			"duration job - singleton",
			chDurationSingleton,
			DurationJob(time.Second * 10),
			func() {
				chDurationSingleton <- struct{}{}
				time.Sleep(200 * time.Millisecond)
			},
			[]JobOption{
				WithStartAt(
					WithStartImmediately(),
				),
				WithSingletonMode(LimitModeReschedule),
			},
			func() time.Duration {
				return 10 * time.Second
			},
			1,
		},
		{
			"one time job",
			chOneTime,
			OneTimeJob(OneTimeJobStartImmediately()),
			func() {
				chOneTime <- struct{}{}
			},
			nil,
			nil,
			2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestScheduler(t)

			_, err := s.NewJob(tt.j, NewTask(tt.fun), tt.opts...)
			require.NoError(t, err)

			j := s.Jobs()[0]
			s.Start()

			var nextRunBefore time.Time
			if tt.expectedDiff != nil {
				for ; nextRunBefore.IsZero() || err != nil; nextRunBefore, err = j.NextRun() { //nolint:revive
				}
			}

			assert.NoError(t, err)

			time.Sleep(100 * time.Millisecond)
			require.NoError(t, j.RunNow())
			var runCount int

			select {
			case <-tt.ch:
				runCount++
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for job to run")
			}

			timeout := time.Now().Add(time.Second)
			for time.Now().Before(timeout) {
				select {
				case <-tt.ch:
					runCount++
				default:
				}
			}

			assert.Equal(t, tt.expectedRuns, runCount)

			nextRunAfter, err := j.NextRun()
			if tt.expectedDiff != nil && tt.expectedDiff() > 0 {
				for ; nextRunBefore.IsZero() || nextRunAfter.Equal(nextRunBefore); nextRunAfter, err = j.NextRun() { //nolint:revive
					time.Sleep(100 * time.Millisecond)
				}
			}

			assert.NoError(t, err)
			assert.NoError(t, s.Shutdown())

			if tt.expectedDiff != nil {
				assert.Equal(t, tt.expectedDiff(), nextRunAfter.Sub(nextRunBefore))
			}
		})
	}
}

func TestScheduler_LastRunSingleton(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	if testEnv != testEnvLocal {
		// this test is flaky in ci, but always passes locally
		t.SkipNow()
	}

	tests := []struct {
		name string
		f    func(t *testing.T, j Job, jobRan chan struct{})
	}{
		{
			"simple",
			func(_ *testing.T, _ Job, _ chan struct{}) {},
		},
		{
			"with runNow",
			func(t *testing.T, j Job, jobRan chan struct{}) {
				runTime := time.Now()
				assert.NoError(t, j.RunNow())

				// because we're using wait mode we need to wait here
				// to make sure the job queued with RunNow has finished running
				<-jobRan
				lastRun, err := j.LastRun()
				assert.NoError(t, err)
				assert.LessOrEqual(t, lastRun.Sub(runTime), time.Millisecond*225)
				assert.GreaterOrEqual(t, lastRun.Sub(runTime), time.Millisecond*175)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			jobRan := make(chan struct{}, 2)
			s := newTestScheduler(t)
			j, err := s.NewJob(
				DurationJob(time.Millisecond*100),
				NewTask(func() {
					jobRan <- struct{}{}
					time.Sleep(time.Millisecond * 200)
				}),
				WithSingletonMode(LimitModeWait),
			)
			require.NoError(t, err)

			startTime := time.Now()
			s.Start()

			lastRun, err := j.LastRun()
			assert.NoError(t, err)
			assert.True(t, lastRun.IsZero())

			<-jobRan

			lastRun, err = j.LastRun()
			assert.NoError(t, err)
			assert.LessOrEqual(t, lastRun.Sub(startTime), time.Millisecond*125)
			assert.GreaterOrEqual(t, lastRun.Sub(startTime), time.Millisecond*75)

			tt.f(t, j, jobRan)

			assert.NoError(t, s.Shutdown())
		})
	}
}

func TestScheduler_OneTimeJob(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	tests := []struct {
		name    string
		startAt func() OneTimeJobStartAtOption
	}{
		{
			"start now",
			func() OneTimeJobStartAtOption {
				return OneTimeJobStartImmediately()
			},
		},
		{
			"start in 100 ms",
			func() OneTimeJobStartAtOption {
				return OneTimeJobStartDateTime(time.Now().Add(100 * time.Millisecond))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			jobRan := make(chan struct{}, 2)

			s := newTestScheduler(t)

			_, err := s.NewJob(
				OneTimeJob(tt.startAt()),
				NewTask(func() {
					jobRan <- struct{}{}
				}),
			)
			require.NoError(t, err)

			s.Start()

			select {
			case <-jobRan:
			case <-time.After(500 * time.Millisecond):
				t.Fatal("timed out waiting for job to run")
			}

			assert.NoError(t, s.Shutdown())
		})
	}
}

func TestScheduler_AtTimesJob(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	n := time.Now().UTC()

	tests := []struct {
		name      string
		atTimes   []time.Time
		fakeClock *clockwork.FakeClock
		assertErr require.ErrorAssertionFunc
		// asserts things about schedules, advance time and perform new assertions
		advanceAndAsserts []func(
			t *testing.T,
			j Job,
			clock *clockwork.FakeClock,
			runs *atomic.Uint32,
		)
	}{
		{
			name:      "no at times",
			atTimes:   []time.Time{},
			fakeClock: clockwork.NewFakeClock(),
			assertErr: func(t require.TestingT, err error, _ ...any) {
				require.ErrorIs(t, err, ErrOneTimeJobStartDateTimePast)
			},
		},
		{
			name:      "all in the past",
			atTimes:   []time.Time{n.Add(-1 * time.Second)},
			fakeClock: clockwork.NewFakeClockAt(n),
			assertErr: func(t require.TestingT, err error, _ ...any) {
				require.ErrorIs(t, err, ErrOneTimeJobStartDateTimePast)
			},
		},
		{
			name:      "one run 1 millisecond in the future",
			atTimes:   []time.Time{n.Add(1 * time.Millisecond)},
			fakeClock: clockwork.NewFakeClockAt(n),
			advanceAndAsserts: []func(t *testing.T, j Job, clock *clockwork.FakeClock, runs *atomic.Uint32){
				func(t *testing.T, j Job, clock *clockwork.FakeClock, runs *atomic.Uint32) {
					require.Equal(t, uint32(0), runs.Load())

					// last not initialized
					lastRunAt, err := j.LastRun()
					require.NoError(t, err)
					require.Equal(t, time.Time{}, lastRunAt)

					// next is now
					nextRunAt, err := j.NextRun()
					require.NoError(t, err)
					require.Equal(t, n.Add(1*time.Millisecond), nextRunAt)

					// advance and eventually run
					clock.Advance(2 * time.Millisecond)
					require.Eventually(t, func() bool {
						return uint32(1) == runs.Load()
					}, 3*time.Second, 100*time.Millisecond)

					// last was run
					lastRunAt, err = j.LastRun()
					require.NoError(t, err)
					require.WithinDuration(t, n.Add(1*time.Millisecond), lastRunAt, 1*time.Millisecond)

					nextRunAt, err = j.NextRun()
					require.NoError(t, err)
					require.Equal(t, time.Time{}, nextRunAt)
				},
			},
		},
		{
			name:      "one run in the past and one in the future",
			atTimes:   []time.Time{n.Add(-1 * time.Millisecond), n.Add(1 * time.Millisecond)},
			fakeClock: clockwork.NewFakeClockAt(n),
			advanceAndAsserts: []func(t *testing.T, j Job, clock *clockwork.FakeClock, runs *atomic.Uint32){
				func(t *testing.T, j Job, clock *clockwork.FakeClock, runs *atomic.Uint32) {
					require.Equal(t, uint32(0), runs.Load())

					// last not initialized
					lastRunAt, err := j.LastRun()
					require.NoError(t, err)
					require.Equal(t, time.Time{}, lastRunAt)

					// next is now
					nextRunAt, err := j.NextRun()
					require.NoError(t, err)
					require.Equal(t, n.Add(1*time.Millisecond), nextRunAt)

					// advance and eventually run
					clock.Advance(2 * time.Millisecond)
					require.Eventually(t, func() bool {
						return uint32(1) == runs.Load()
					}, 3*time.Second, 100*time.Millisecond)

					// last was run
					lastRunAt, err = j.LastRun()
					require.NoError(t, err)
					require.WithinDuration(t, n.Add(1*time.Millisecond), lastRunAt, 1*time.Millisecond)
				},
			},
		},
		{
			name:      "two runs in the future - order is maintained even if times are provided out of order",
			atTimes:   []time.Time{n.Add(3 * time.Millisecond), n.Add(1 * time.Millisecond)},
			fakeClock: clockwork.NewFakeClockAt(n),
			advanceAndAsserts: []func(t *testing.T, j Job, clock *clockwork.FakeClock, runs *atomic.Uint32){
				func(t *testing.T, j Job, clock *clockwork.FakeClock, runs *atomic.Uint32) {
					require.Equal(t, uint32(0), runs.Load())

					// last not initialized
					lastRunAt, err := j.LastRun()
					require.NoError(t, err)
					require.Equal(t, time.Time{}, lastRunAt)

					// next is now
					nextRunAt, err := j.NextRun()
					require.NoError(t, err)
					require.Equal(t, n.Add(1*time.Millisecond), nextRunAt)

					// advance and eventually run
					clock.Advance(2 * time.Millisecond)
					require.Eventually(t, func() bool {
						return uint32(1) == runs.Load()
					}, 3*time.Second, 100*time.Millisecond)

					// last was run
					lastRunAt, err = j.LastRun()
					require.NoError(t, err)
					require.WithinDuration(t, n.Add(1*time.Millisecond), lastRunAt, 1*time.Millisecond)

					nextRunAt, err = j.NextRun()
					require.NoError(t, err)
					require.Equal(t, n.Add(3*time.Millisecond), nextRunAt)
				},

				func(t *testing.T, j Job, clock *clockwork.FakeClock, runs *atomic.Uint32) {
					// advance and eventually run
					clock.Advance(2 * time.Millisecond)
					require.Eventually(t, func() bool {
						return uint32(2) == runs.Load()
					}, 3*time.Second, 100*time.Millisecond)

					// last was run
					lastRunAt, err := j.LastRun()
					require.NoError(t, err)
					require.WithinDuration(t, n.Add(3*time.Millisecond), lastRunAt, 1*time.Millisecond)

					nextRunAt, err := j.NextRun()
					require.NoError(t, err)
					require.Equal(t, time.Time{}, nextRunAt)
				},
			},
		},

		{
			name:      "two runs in the future - order is maintained even if times are provided out of order - deduplication",
			atTimes:   []time.Time{n.Add(3 * time.Millisecond), n.Add(1 * time.Millisecond), n.Add(1 * time.Millisecond), n.Add(3 * time.Millisecond)},
			fakeClock: clockwork.NewFakeClockAt(n),
			advanceAndAsserts: []func(t *testing.T, j Job, clock *clockwork.FakeClock, runs *atomic.Uint32){
				func(t *testing.T, j Job, clock *clockwork.FakeClock, runs *atomic.Uint32) {
					require.Equal(t, uint32(0), runs.Load())

					// last not initialized
					lastRunAt, err := j.LastRun()
					require.NoError(t, err)
					require.Equal(t, time.Time{}, lastRunAt)

					// next is now
					nextRunAt, err := j.NextRun()
					require.NoError(t, err)
					require.Equal(t, n.Add(1*time.Millisecond), nextRunAt)

					// advance and eventually run
					clock.Advance(2 * time.Millisecond)
					require.Eventually(t, func() bool {
						return uint32(1) == runs.Load()
					}, 3*time.Second, 100*time.Millisecond)

					// last was run
					lastRunAt, err = j.LastRun()
					require.NoError(t, err)
					require.WithinDuration(t, n.Add(1*time.Millisecond), lastRunAt, 1*time.Millisecond)

					nextRunAt, err = j.NextRun()
					require.NoError(t, err)
					require.Equal(t, n.Add(3*time.Millisecond), nextRunAt)
				},

				func(t *testing.T, j Job, clock *clockwork.FakeClock, runs *atomic.Uint32) {
					// advance and eventually run
					clock.Advance(2 * time.Millisecond)
					require.Eventually(t, func() bool {
						return uint32(2) == runs.Load()
					}, 3*time.Second, 100*time.Millisecond)

					// last was run
					lastRunAt, err := j.LastRun()
					require.NoError(t, err)
					require.WithinDuration(t, n.Add(3*time.Millisecond), lastRunAt, 1*time.Millisecond)

					nextRunAt, err := j.NextRun()
					require.NoError(t, err)
					require.Equal(t, time.Time{}, nextRunAt)
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestScheduler(t, WithClock(tt.fakeClock))
			t.Cleanup(func() {
				require.NoError(t, s.Shutdown())
			})

			runs := atomic.Uint32{}
			j, err := s.NewJob(
				OneTimeJob(OneTimeJobStartDateTimes(tt.atTimes...)),
				NewTask(func() {
					runs.Add(1)
				}),
			)
			if tt.assertErr != nil {
				tt.assertErr(t, err)
			} else {
				require.NoError(t, err)
				s.Start()

				for _, advanceAndAssert := range tt.advanceAndAsserts {
					advanceAndAssert(t, j, tt.fakeClock, &runs)
				}
			}
		})
	}
}

func TestScheduler_WithLimitedRuns(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	tests := []struct {
		name          string
		schedulerOpts []SchedulerOption
		job           JobDefinition
		jobOpts       []JobOption
		runLimit      uint
		expectedRuns  int
	}{
		{
			"simple",
			nil,
			DurationJob(time.Millisecond * 100),
			nil,
			1,
			1,
		},
		{
			"OneTimeJob, WithLimitConcurrentJobs",
			[]SchedulerOption{
				WithLimitConcurrentJobs(1, LimitModeWait),
			},
			OneTimeJob(OneTimeJobStartImmediately()),
			nil,
			1,
			1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestScheduler(t, tt.schedulerOpts...)

			jobRan := make(chan struct{}, 10)

			jobOpts := []JobOption{
				WithLimitedRuns(tt.runLimit),
			}
			jobOpts = append(jobOpts, tt.jobOpts...)

			_, err := s.NewJob(
				tt.job,
				NewTask(func() {
					jobRan <- struct{}{}
				}),
				jobOpts...,
			)
			require.NoError(t, err)

			s.Start()
			time.Sleep(time.Millisecond * 150)

			assert.NoError(t, s.Shutdown())

			var runCount int
			for runCount < tt.expectedRuns {
				select {
				case <-jobRan:
					runCount++
				case <-time.After(time.Second):
					t.Fatal("timed out waiting for job to run")
				}
			}
			select {
			case <-jobRan:
				t.Fatal("job ran more than expected")
			default:
			}
			assert.Equal(t, tt.expectedRuns, runCount)
		})
	}
}

func TestScheduler_Jobs(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	tests := []struct {
		name string
	}{
		{
			"order is equal",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestScheduler(t)

			for i := 0; i <= 20; i++ {
				_, err := s.NewJob(
					DurationJob(time.Second),
					NewTask(func() {}),
				)
				require.NoError(t, err)
			}

			jobsFirst := s.Jobs()
			jobsSecond := s.Jobs()

			assert.Equal(t, jobsFirst, jobsSecond)
			assert.NoError(t, s.Shutdown())
		})
	}
}

type testMonitor struct {
	mu      sync.Mutex
	counter map[string]int
	time    map[string][]time.Duration
}

func newTestMonitor() *testMonitor {
	return &testMonitor{
		counter: make(map[string]int),
		time:    make(map[string][]time.Duration),
	}
}

func (t *testMonitor) IncrementJob(_ uuid.UUID, name string, _ []string, _ JobStatus) {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, ok := t.counter[name]
	if !ok {
		t.counter[name] = 0
	}
	t.counter[name]++
}

func (t *testMonitor) RecordJobTiming(startTime, endTime time.Time, _ uuid.UUID, name string, _ []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, ok := t.time[name]
	if !ok {
		t.time[name] = make([]time.Duration, 0)
	}
	t.time[name] = append(t.time[name], endTime.Sub(startTime))
}

func TestScheduler_WithMonitor(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)
	tests := []struct {
		name    string
		jd      JobDefinition
		jobName string
	}{
		{
			"scheduler with monitor",
			DurationJob(time.Millisecond * 50),
			"job",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ch := make(chan struct{}, 20)
			monitor := newTestMonitor()
			s := newTestScheduler(t, WithMonitor(monitor))

			opt := []JobOption{
				WithName(tt.jobName),
				WithStartAt(
					WithStartImmediately(),
				),
			}
			_, err := s.NewJob(
				tt.jd,
				NewTask(func() {
					ch <- struct{}{}
				}),
				opt...,
			)
			require.NoError(t, err)
			s.Start()
			time.Sleep(150 * time.Millisecond)
			require.NoError(t, s.Shutdown())
			close(ch)
			expectedCount := 0
			for range ch {
				expectedCount++
			}

			got := monitor.counter[tt.jobName]
			if got != expectedCount {
				t.Fatalf("job %q counter expected %d, got %d", tt.jobName, expectedCount, got)
			}
		})
	}
}

func TestScheduler_WithStartAtDateTimePast(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	// Monday
	testTime := time.Date(2024, time.January, 1, 9, 0, 0, 0, time.UTC)

	fakeClock := clockwork.NewFakeClockAt(testTime)

	s := newTestScheduler(t, WithClock(fakeClock), WithLocation(time.UTC))
	j, err := s.NewJob(
		WeeklyJob(2, NewWeekdays(time.Sunday), NewAtTimes(NewAtTime(10, 0, 0))),
		NewTask(func() {}),
		WithStartAt(
			// The start time is in the past (Dec 30, 2023 9am) which is a Saturday
			WithStartDateTimePast(testTime.Add(-time.Hour*24*2)),
		),
	)
	require.NoError(t, err)

	s.Start()

	nextRun, err := j.NextRun()
	require.NoError(t, err)

	require.NoError(t, s.Shutdown())

	// Because the start time was in the past - we expect it to schedule 2 intervals ahead, pasing the first available Sunday
	// which was in the past Dec 31, 2023, so the next is Jan 7, 2024
	assert.Equal(t, time.Date(2024, time.January, 7, 10, 0, 0, 0, time.UTC), nextRun)
}

func TestScheduler_WithStartAt_DifferentLocation(t *testing.T) {
	newYork, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)

	// Monday, Jan 1 2024 09:00 UTC (04:00 in New York)
	testTime := time.Date(2024, time.January, 1, 9, 0, 0, 0, time.UTC)
	// the start time is given in UTC, while the scheduler runs in New York
	start := testTime.Add(time.Hour)

	atNine := NewAtTimes(NewAtTime(9, 0, 0))
	tests := []struct {
		name          string
		definition    JobDefinition
		startAtOption StartAtOption
		expected      []time.Time
	}{
		{
			"daily, start in the future",
			DailyJob(1, atNine),
			WithStartDateTime(start),
			[]time.Time{
				start,
				time.Date(2024, time.January, 1, 9, 0, 0, 0, newYork),
				time.Date(2024, time.January, 2, 9, 0, 0, 0, newYork),
			},
		},
		{
			"daily, start in the past",
			DailyJob(1, atNine),
			// a start time in the past is advanced to the first run after now
			WithStartDateTimePast(testTime.Add(-time.Hour)),
			[]time.Time{
				time.Date(2024, time.January, 1, 9, 0, 0, 0, newYork),
				time.Date(2024, time.January, 2, 9, 0, 0, 0, newYork),
			},
		},
		{
			"weekly",
			WeeklyJob(1, NewWeekdays(time.Monday, time.Wednesday), atNine),
			WithStartDateTime(start),
			[]time.Time{
				start,
				time.Date(2024, time.January, 1, 9, 0, 0, 0, newYork),
				time.Date(2024, time.January, 3, 9, 0, 0, 0, newYork),
			},
		},
		{
			"monthly",
			MonthlyJob(1, NewDaysOfTheMonth(1, 15), atNine),
			WithStartDateTime(start),
			[]time.Time{
				start,
				time.Date(2024, time.January, 1, 9, 0, 0, 0, newYork),
				time.Date(2024, time.January, 15, 9, 0, 0, 0, newYork),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer verifyNoGoroutineLeaks(t)

			s := newTestScheduler(t,
				WithClock(clockwork.NewFakeClockAt(testTime)),
				WithLocation(newYork),
			)
			j, err := s.NewJob(tt.definition, NewTask(func() {}), WithStartAt(tt.startAtOption))
			require.NoError(t, err)

			s.Start()

			// the runs after the start time follow the at-times
			// in the scheduler's location
			nextRuns, err := j.NextRuns(len(tt.expected))
			require.NoError(t, err)
			require.NoError(t, s.Shutdown())

			require.Len(t, nextRuns, len(tt.expected))
			for i, expected := range tt.expected {
				assert.Truef(t, expected.Equal(nextRuns[i]), "run %d: expected %s, got %s", i, expected.In(newYork), nextRuns[i].In(newYork))
			}
		})
	}
}

func BenchmarkSchedulerJobs(b *testing.B) {
	cases := []struct {
		name string
		n    int
	}{
		{"10", 10},
		{"100", 100},
		{"500", 500},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			s, err := NewScheduler(WithLogger(NewLogger(LogLevelError)))
			if err != nil {
				b.Fatal(err)
			}
			for i := 0; i < tc.n; i++ {
				_, err := s.NewJob(DurationJob(time.Hour), NewTask(func() {}))
				if err != nil {
					b.Fatal(err)
				}
			}
			s.Start()
			b.Cleanup(func() { _ = s.Shutdown() })
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_ = s.Jobs()
			}
		})
	}
}

func TestScheduler_JobSchedule(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	tests := []struct {
		name       string
		jd         JobDefinition
		assertFunc func(t *testing.T, schedule JobSchedule)
	}{
		{
			"cron",
			CronJob(
				"*/5 * * * *",
				false,
			),
			func(t *testing.T, schedule JobSchedule) {
				require.NotNil(t, schedule)
				assert.Equal(t, CronJobType, schedule.JobType())
				cronSchedule, ok := schedule.(CronJobSchedule)
				require.True(t, ok)
				assert.Equal(t, "*/5 * * * *", cronSchedule.Crontab)
			},
		},
		{
			"cron with seconds",
			CronJob(
				"*/5 * * * * *",
				true,
			),
			func(t *testing.T, schedule JobSchedule) {
				require.NotNil(t, schedule)
				assert.Equal(t, CronJobType, schedule.JobType())
				cronSchedule, ok := schedule.(CronJobSchedule)
				require.True(t, ok)
				assert.Equal(t, "*/5 * * * * *", cronSchedule.Crontab)
			},
		},
		{
			"duration",
			DurationJob(
				5 * time.Second,
			),
			func(t *testing.T, schedule JobSchedule) {
				require.NotNil(t, schedule)
				assert.Equal(t, DurationJobType, schedule.JobType())
				durationSchedule, ok := schedule.(DurationJobSchedule)
				require.True(t, ok)
				assert.Equal(t, 5*time.Second, durationSchedule.Duration)
			},
		},
		{
			"duration random",
			DurationRandomJob(
				time.Second,
				5*time.Second,
			),
			func(t *testing.T, schedule JobSchedule) {
				require.NotNil(t, schedule)
				assert.Equal(t, DurationRandomJobType, schedule.JobType())
				durationRandomSchedule, ok := schedule.(DurationRandomJobSchedule)
				require.True(t, ok)
				assert.Equal(t, time.Second, durationRandomSchedule.Min)
				assert.Equal(t, 5*time.Second, durationRandomSchedule.Max)
			},
		},
		{
			"daily",
			DailyJob(
				2,
				NewAtTimes(
					NewAtTime(1, 30, 0),
					NewAtTime(12, 0, 0),
				),
			),
			func(t *testing.T, schedule JobSchedule) {
				require.NotNil(t, schedule)
				assert.Equal(t, DailyJobType, schedule.JobType())
				dailySchedule, ok := schedule.(DailyJobSchedule)
				require.True(t, ok)
				assert.Equal(t, uint(2), dailySchedule.Interval)
				assert.Len(t, dailySchedule.AtTimes, 2)
			},
		},
		{
			"weekly",
			WeeklyJob(
				1,
				NewWeekdays(time.Monday, time.Wednesday, time.Friday),
				NewAtTimes(
					NewAtTime(9, 0, 0),
				),
			),
			func(t *testing.T, schedule JobSchedule) {
				require.NotNil(t, schedule)
				assert.Equal(t, WeeklyJobType, schedule.JobType())
				weeklySchedule, ok := schedule.(WeeklyJobSchedule)
				require.True(t, ok)
				assert.Equal(t, uint(1), weeklySchedule.Interval)
				assert.Len(t, weeklySchedule.DaysOfWeek, 3)
				assert.Contains(t, weeklySchedule.DaysOfWeek, time.Monday)
				assert.Contains(t, weeklySchedule.DaysOfWeek, time.Wednesday)
				assert.Contains(t, weeklySchedule.DaysOfWeek, time.Friday)
				assert.Len(t, weeklySchedule.AtTimes, 1)
			},
		},
		{
			"monthly",
			MonthlyJob(
				1,
				NewDaysOfTheMonth(1, 15, -1),
				NewAtTimes(
					NewAtTime(8, 0, 0),
				),
			),
			func(t *testing.T, schedule JobSchedule) {
				require.NotNil(t, schedule)
				assert.Equal(t, MonthlyJobType, schedule.JobType())
				monthlySchedule, ok := schedule.(MonthlyJobSchedule)
				require.True(t, ok)
				assert.Equal(t, uint(1), monthlySchedule.Interval)
				assert.Contains(t, monthlySchedule.Days, 1)
				assert.Contains(t, monthlySchedule.Days, 15)
				assert.Contains(t, monthlySchedule.DaysFromEnd, -1)
				assert.Len(t, monthlySchedule.AtTimes, 1)
			},
		},
		{
			"one time",
			OneTimeJob(
				OneTimeJobStartDateTime(time.Now().Add(time.Hour)),
			),
			func(t *testing.T, schedule JobSchedule) {
				require.NotNil(t, schedule)
				assert.Equal(t, OneTimeJobType, schedule.JobType())
				oneTimeSchedule, ok := schedule.(OneTimeJobSchedule)
				require.True(t, ok)
				assert.Len(t, oneTimeSchedule.StartAt, 1)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestScheduler(t)

			j, err := s.NewJob(tt.jd, NewTask(func() {}))
			require.NoError(t, err)

			tt.assertFunc(t, j.Schedule())

			require.NoError(t, s.Shutdown())
		})
	}
}

func TestScheduler_WithStopDateTime_JobRemovedAfterStopTime(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	for _, tc := range []struct {
		name  string
		delay time.Duration
	}{
		{"immediate start at stop time", time.Minute},
		{"immediate start after stop time", 2 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := clockwork.NewFakeClock()
			s := newTestScheduler(t, WithClock(clock))
			var runs atomic.Uint32
			_, err := s.NewJob(
				DurationJob(time.Hour),
				NewTask(func() { runs.Add(1) }),
				WithStartAt(WithStartImmediately()),
				WithStopAt(WithStopDateTime(clock.Now().Add(time.Minute))),
				WithIntervalFromCompletion(),
			)
			require.NoError(t, err)

			clock.Advance(tc.delay)
			s.Start()

			assert.Empty(t, s.Jobs())
			require.NoError(t, s.Shutdown())
			assert.Zero(t, runs.Load())
		})
	}

	t.Run("job is removed from scheduler after stop time elapses", func(t *testing.T) {
		monitor := newTestSchedulerMonitor()
		s := newTestScheduler(t, WithSchedulerMonitor(monitor))

		_, err := s.NewJob(
			DurationJob(50*time.Millisecond),
			NewTask(func() {}),
			WithStopAt(WithStopDateTime(time.Now().Add(200*time.Millisecond))),
			WithStartAt(WithStartImmediately()),
		)
		require.NoError(t, err)

		s.Start()

		require.Eventually(t, func() bool {
			return len(s.Jobs()) == 0
		}, time.Second, 10*time.Millisecond, "job should be removed after stop time")

		assert.GreaterOrEqual(t, monitor.getJobUnregCount(), int64(1), "monitor should receive JobUnregistered notification")

		require.NoError(t, s.Shutdown())
	})

	t.Run("job added before start is removed on start when stop time already elapsed", func(t *testing.T) {
		monitor := newTestSchedulerMonitor()
		s := newTestScheduler(t, WithSchedulerMonitor(monitor))

		_, err := s.NewJob(
			DurationJob(time.Hour),
			NewTask(func() {}),
			WithStopAt(WithStopDateTime(time.Now().Add(100*time.Millisecond))),
		)
		require.NoError(t, err)

		// wait until stop time has passed, then start the scheduler
		time.Sleep(150 * time.Millisecond)
		s.Start()

		require.Eventually(t, func() bool {
			return len(s.Jobs()) == 0
		}, time.Second, 10*time.Millisecond, "job should be removed when scheduler starts after stop time")

		require.NoError(t, s.Shutdown())
	})

	t.Run("RemoveJob on already auto-removed job returns ErrJobNotFound", func(t *testing.T) {
		s := newTestScheduler(t)

		j, err := s.NewJob(
			DurationJob(50*time.Millisecond),
			NewTask(func() {}),
			WithStopAt(WithStopDateTime(time.Now().Add(150*time.Millisecond))),
			WithStartAt(WithStartImmediately()),
		)
		require.NoError(t, err)

		s.Start()

		require.Eventually(t, func() bool {
			return len(s.Jobs()) == 0
		}, time.Second, 10*time.Millisecond, "job should be auto-removed after stop time")

		// Explicitly removing an already auto-removed job should return ErrJobNotFound
		err = s.RemoveJob(j.ID())
		assert.ErrorIs(t, err, ErrJobNotFound)

		require.NoError(t, s.Shutdown())
	})
}

func TestScheduler_WithStopDateTime_LastRunBeforeStopTime(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	tests := []struct {
		name             string
		schedulerOptions []SchedulerOption
		jobOptions       []JobOption
	}{
		{
			"no limit",
			nil,
			nil,
		},
		{
			"singleton mode reschedule",
			nil,
			[]JobOption{WithSingletonMode(LimitModeReschedule)},
		},
		{
			"singleton mode wait",
			nil,
			[]JobOption{WithSingletonMode(LimitModeWait)},
		},
		{
			"limit concurrent jobs reschedule",
			[]SchedulerOption{WithLimitConcurrentJobs(1, LimitModeReschedule)},
			nil,
		},
		{
			"limit concurrent jobs wait",
			[]SchedulerOption{WithLimitConcurrentJobs(1, LimitModeWait)},
			nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestScheduler(t, tt.schedulerOptions...)

			var runs atomic.Int32
			// runs are due at 100ms and 200ms; the next one (300ms) is past the stop time
			opts := append([]JobOption{
				WithStopAt(WithStopDateTime(time.Now().Add(250 * time.Millisecond))),
			}, tt.jobOptions...)
			_, err := s.NewJob(
				DurationJob(100*time.Millisecond),
				NewTask(func() { runs.Add(1) }),
				opts...,
			)
			require.NoError(t, err)

			s.Start()

			require.Eventually(t, func() bool {
				return len(s.Jobs()) == 0
			}, time.Second, 10*time.Millisecond, "job should be removed after stop time")
			assert.Equal(t, int32(2), runs.Load())

			require.NoError(t, s.Shutdown())
		})
	}
}

// TestScheduler_WithLimitedRuns_ContextNotCanceledDuringTask asserts that the
// context passed to a task running under WithLimitedRuns is not canceled
// while the task function is still executing. Regression test for #925.
func TestScheduler_WithLimitedRuns_ContextNotCanceledDuringTask(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	s := newTestScheduler(t)

	ctxErrCh := make(chan error, 1)
	_, err := s.NewJob(
		DurationJob(time.Hour),
		NewTask(func(ctx context.Context) {
			// Hold the task open briefly so the scheduler has time to
			// process the after-rescheduling signal and (incorrectly)
			// cancel the context before this function returns.
			time.Sleep(100 * time.Millisecond)
			ctxErrCh <- ctx.Err()
		}),
		WithStartAt(WithStartImmediately()),
		WithLimitedRuns(1),
	)
	require.NoError(t, err)

	s.Start()

	select {
	case ctxErr := <-ctxErrCh:
		require.NoError(t, ctxErr, "task context must not be canceled while task is still running")
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for task to run")
	}

	require.NoError(t, s.Shutdown())
}

// zeroNextCron is a pathological Cron implementation whose Next always
// returns the zero time. Used to verify the scheduler does not hang when
// a custom Cron implementation fails to produce a forward-progressing time.
// Regression test for the infinite loop in selectExecJobsOutForRescheduling /
// selectNewJob / selectStart documented as C2 in CODE_REVIEW.md.
type zeroNextCron struct{}

func (zeroNextCron) IsValid(_ string, _ *time.Location, _ time.Time) error {
	return nil
}

func (zeroNextCron) Next(_ time.Time) time.Time {
	return time.Time{}
}

func TestScheduler_CronWithZeroNext_DoesNotHang(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	s := newTestScheduler(t)

	// Use a fail-safe context timeout so a regression hangs the test
	// rather than the entire test binary.
	done := make(chan struct{})
	go func() {
		defer close(done)

		_, err := s.NewJob(
			CronJob("* * * * *", false),
			NewTask(func() {}),
			WithCronImplementation(zeroNextCron{}),
		)
		require.NoError(t, err)

		s.Start()

		// Give the scheduler a moment to attempt rescheduling.
		time.Sleep(100 * time.Millisecond)

		// Jobs() must respond promptly even though the cron impl
		// produces a zero-time next run. The job should have been
		// removed because no forward-progressing time can be found.
		jobs := s.Jobs()
		require.Empty(t, jobs, "job with zero-next cron should be removed, not retained in a spin loop")

		require.NoError(t, s.Shutdown())
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("scheduler hung when custom Cron.Next returned zero time")
	}
}

// TestScheduler_WithGlobalJobOptions_MultipleCallsAppend asserts that
// passing WithGlobalJobOptions multiple times to NewScheduler results
// in all option lists being applied to each job (in order), rather
// than the last call silently overwriting earlier calls. See H6 in
// CODE_REVIEW.md.
func TestScheduler_WithGlobalJobOptions_MultipleCallsAppend(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	s := newTestScheduler(t,
		WithGlobalJobOptions(WithTags("shared-tag")),
		WithGlobalJobOptions(WithName("shared-name")),
	)

	j, err := s.NewJob(
		DurationJob(time.Hour),
		NewTask(func() {}),
	)
	require.NoError(t, err)

	// Both option lists must have applied. If WithGlobalJobOptions
	// had overwritten instead of appended, only the "shared-name"
	// option (from the second call) would be present and Tags()
	// would be empty.
	require.Equal(t, []string{"shared-tag"}, j.Tags())
	require.Equal(t, "shared-name", j.Name())

	require.NoError(t, s.Shutdown())
}

func TestScheduler_WithGlobalJobOptions_JobStartAtOverridesGlobal(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	now := time.Date(2024, time.January, 1, 9, 0, 0, 0, time.UTC)

	t.Run("start date time overrides global start immediately", func(t *testing.T) {
		s := newTestScheduler(t,
			WithClock(clockwork.NewFakeClockAt(now)),
			WithLocation(time.UTC),
			WithGlobalJobOptions(WithStartAt(WithStartImmediately())),
		)

		startAt := now.Add(10 * time.Minute)
		j, err := s.NewJob(
			DurationJob(time.Hour),
			NewTask(func() {}),
			WithStartAt(WithStartDateTime(startAt)),
		)
		require.NoError(t, err)

		s.Start()

		nextRun, err := j.NextRun()
		require.NoError(t, err)
		assert.Equal(t, startAt, nextRun)

		require.NoError(t, s.Shutdown())
	})

	t.Run("start immediately overrides global start date time", func(t *testing.T) {
		s := newTestScheduler(t,
			WithClock(clockwork.NewFakeClockAt(now)),
			WithLocation(time.UTC),
			WithGlobalJobOptions(WithStartAt(WithStartDateTime(now.Add(2*time.Hour)))),
		)

		_, err := s.NewJob(
			DurationJob(time.Hour),
			NewTask(func() {}),
			WithStartAt(WithStartImmediately()),
			WithStopAt(WithStopDateTime(now.Add(time.Hour))),
		)
		require.NoError(t, err)

		require.NoError(t, s.Shutdown())
	})
}

// TestScheduler_WithLimitedRuns_SkippedRunsDoNotConsumeBudget asserts
// that runs aborted before the task function executes (for example,
// by BeforeJobRunsSkipIfBeforeFuncErrors returning an error) do not
// count against the WithLimitedRuns budget. See C3 in CODE_REVIEW.md.
func TestScheduler_WithLimitedRuns_SkippedRunsDoNotConsumeBudget(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	s := newTestScheduler(t)

	var skipCalls atomic.Int32
	var runs atomic.Int32
	const forcedSkips = 3

	_, err := s.NewJob(
		DurationJob(20*time.Millisecond),
		NewTask(func() { runs.Add(1) }),
		WithStartAt(WithStartImmediately()),
		WithLimitedRuns(2),
		WithEventListeners(
			BeforeJobRunsSkipIfBeforeFuncErrors(func(_ uuid.UUID, _ string) error {
				// Force the first `forcedSkips` invocations to skip;
				// afterward let the task run.
				if skipCalls.Add(1) <= forcedSkips {
					return errors.New("forced skip")
				}
				return nil
			}),
		),
	)
	require.NoError(t, err)

	s.Start()
	// Wait long enough for forcedSkips skips + 2 real runs at 20ms
	// intervals to play out with margin for CI noise.
	time.Sleep(400 * time.Millisecond)
	require.NoError(t, s.Shutdown())

	require.GreaterOrEqual(t, skipCalls.Load(), int32(forcedSkips),
		"beforeFunc should have fired at least forcedSkips times")
	require.Equal(t, int32(2), runs.Load(),
		"task should have executed exactly WithLimitedRuns(2) times, "+
			"regardless of how many prior invocations were skipped")
}

// TestScheduler_NextRuns_ReturnsAscendingAfterRescheduleCycles asserts
// that after many reschedule cycles, Job.NextRuns returns strictly
// ascending times. This locks in the internalJob.nextScheduled
// sort invariant that NextRun/NextRuns rely on (job.go:1614/1627/1633).
// See H4 in CODE_REVIEW.md.
func TestScheduler_NextRuns_ReturnsAscendingAfterRescheduleCycles(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	s := newTestScheduler(t)
	j, err := s.NewJob(
		DurationJob(15*time.Millisecond),
		NewTask(func() {}),
		WithStartAt(WithStartImmediately()),
	)
	require.NoError(t, err)

	s.Start()

	// Poll NextRuns while the scheduler cycles the job.
	deadline := time.Now().Add(300 * time.Millisecond)
	checks := 0
	for time.Now().Before(deadline) {
		runs, err := j.NextRuns(5)
		require.NoError(t, err)
		for i := 1; i < len(runs); i++ {
			require.False(t, runs[i].Before(runs[i-1]),
				"NextRuns must return strictly ascending times: "+
					"idx %d (%v) < idx %d (%v); full result: %v",
				i, runs[i], i-1, runs[i-1], runs)
		}
		checks++
		time.Sleep(5 * time.Millisecond)
	}
	require.Greater(t, checks, 10, "sanity: expected many polling iterations")

	require.NoError(t, s.Shutdown())
}

// TestScheduler_CronJob_DefinitionReuseDoesNotAliasCronImpl asserts
// that reusing a JobDefinition across multiple NewJob calls yields
// jobs with independent Cron implementations. Previously, all jobs
// derived from the same definition shared the same *defaultCron
// pointer, which was mutated by IsValid during setup — creating a
// latent data race when Update ran concurrently with Job.NextRuns.
func TestScheduler_CronJob_DefinitionReuseDoesNotAliasCronImpl(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	def := CronJob("*/5 * * * *", false)
	s := newTestScheduler(t)

	j1, err := s.NewJob(def, NewTask(func() {}))
	require.NoError(t, err)
	j2, err := s.NewJob(def, NewTask(func() {}))
	require.NoError(t, err)

	// Reach into the scheduler's job map (test-only access via the
	// concrete type) to confirm that each cronJob holds its own
	// Cron instance rather than aliasing the definition's inner
	// pointer.
	sched := s.(*scheduler)
	ij1 := sched.jobs[j1.ID()]
	ij2 := sched.jobs[j2.ID()]
	cj1, ok := ij1.jobSchedule.(*cronJob)
	require.True(t, ok, "expected *cronJob jobSchedule for j1")
	cj2, ok := ij2.jobSchedule.(*cronJob)
	require.True(t, ok, "expected *cronJob jobSchedule for j2")
	require.NotSame(t, cj1.cronSchedule, cj2.cronSchedule,
		"each job derived from the same JobDefinition must hold its own Cron instance")

	require.NoError(t, s.Shutdown())
}

// TestScheduler_DurationRandomJob_NextRunsIsRaceFree hammers
// Job.NextRuns from many goroutines while the scheduler is running,
// which previously tripped `-race` because durationRandomJob used a
// non-concurrent *rand.Rand shared between the scheduler goroutine
// and user callers of NextRuns.
func TestScheduler_DurationRandomJob_NextRunsIsRaceFree(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	s := newTestScheduler(t)
	j, err := s.NewJob(
		DurationRandomJob(10*time.Millisecond, 20*time.Millisecond),
		NewTask(func() {}),
	)
	require.NoError(t, err)
	s.Start()

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200 {
				runs, err := j.NextRuns(5)
				require.NoError(t, err)
				require.NotNil(t, runs)
			}
		}()
	}
	wg.Wait()
	require.NoError(t, s.Shutdown())
}

// TestScheduler_OneTimeJob_PastStartTime_DoesNotSpin is a regression test
// for issue #943 (100% CPU spin under LimitModeWait + OneTimeJobStartDateTime).
//
// The v2.21.2 spin worked as follows: selectStart (and selectNewJob) had
//
//	if next.Before(s.now()) {
//	    for next.Before(s.now()) {
//	        next = j.next(next)
//	    }
//	}
//
// For a oneTimeJob whose sortedTimes has been exhausted, next() returns
// time.Time{} — which is also Before(s.now()). The subsequent call
// next(time.Time{}) binary-searches to idx=0 and returns sortedTimes[0]
// (the original past time). The loop oscillates between the past time
// and the zero time forever, pegging one CPU core inside time.Now().
// The reporter's pprof profile showed 94% of CPU accounted for by
// exactly these two lines (see issue #943 attachment).
//
// The fix (PR #930) is advancePastNow, which detects both the zero-time
// return and any non-monotonic step and removes the job cleanly.
//
// To force the exhausted-schedule condition deterministically we use a
// fake clock: register the job with a startAt one minute in the future
// (so setup validation passes), then advance the clock past startAt
// before starting the scheduler. selectStart then observes
// next.Before(s.now()) and would spin on v2.21.2. With the fix, the job
// is removed and Start() returns promptly.
func TestScheduler_OneTimeJob_PastStartTime_DoesNotSpin(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	schedulerStart := time.Date(2026, time.July, 9, 12, 0, 0, 0, time.UTC)
	fakeClock := clockwork.NewFakeClockAt(schedulerStart)

	s := newTestScheduler(t, WithClock(fakeClock))

	// One minute in the future relative to the fake clock — passes
	// oneTimeJobDefinition.setup's !at.After(now) validation.
	startAt := schedulerStart.Add(time.Minute)
	j, err := s.NewJob(
		OneTimeJob(OneTimeJobStartDateTime(startAt)),
		NewTask(func() {}),
	)
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil, j.ID())

	// Advance past startAt so selectStart sees a job whose only
	// schedule time is in the past.
	fakeClock.Advance(5 * time.Minute)

	// Start() blocks on <-s.startedCh until the scheduler goroutine
	// signals ready after selectStart completes. If selectStart spins
	// (v2.21.2 behavior), this signal never arrives and Start() hangs.
	done := make(chan struct{})
	go func() {
		s.Start()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("scheduler.Start() did not return within 2s — regression: selectStart is spinning on a past OneTimeJob (issue #943)")
	}

	// Past OneTimeJob should be silently removed at Start(), not retained
	// in a poison state.
	require.Empty(t, s.Jobs(), "exhausted OneTimeJob should be removed by selectStart, not retained")

	require.NoError(t, s.Shutdown())
}

// A MonthlyJob whose interval is a multiple of 12 only ever looks at the
// month it starts in. When that month lacks the day (the 31st in April)
// next() has no run to return, the schedule is exhausted and the job is
// removed. Searching on forever would freeze the scheduler goroutine.
func TestScheduler_MonthlyJob_DayMissingFromStartMonth_DoesNotSpin(t *testing.T) {
	schedulerStart := time.Date(2026, time.April, 15, 12, 0, 0, 0, time.UTC)
	yearlyOn31st := MonthlyJob(12, NewDaysOfTheMonth(31), NewAtTimes(NewAtTime(9, 0, 0)))

	for _, startFirst := range []bool{false, true} {
		name := "added before Start"
		if startFirst {
			name = "added after Start"
		}
		t.Run(name, func(t *testing.T) {
			defer verifyNoGoroutineLeaks(t)

			s := newTestScheduler(t, WithClock(clockwork.NewFakeClockAt(schedulerStart)))

			done := make(chan struct{})
			go func() {
				defer close(done)
				if startFirst {
					s.Start()
				}
				_, err := s.NewJob(yearlyOn31st, NewTask(func() {}))
				require.NoError(t, err)
				if !startFirst {
					s.Start()
				}
			}()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("Start() or NewJob() did not return within 2s")
			}

			require.Empty(t, s.Jobs(), "a job with no run should be removed")
			require.NoError(t, s.Shutdown())
		})
	}
}

// TestScheduler_WithStartAtGrace covers the WithStartAtGrace JobOption,
// which lets callers opt into a bounded tolerance for late first-run
// dispatch. Without grace, a job whose scheduled start time has already
// elapsed by dispatch is silently removed (strict semantics, preserved
// as the default). With grace, if the elapsed drift is within the
// configured window the run fires immediately; if it exceeds the window
// the strict behavior kicks in.
//
// See WithStartAtGrace docstring and issue #943 for the workload that
// motivated this option.
func TestScheduler_WithStartAtGrace(t *testing.T) {
	t.Run("within grace fires the missed one-time run", func(t *testing.T) {
		defer verifyNoGoroutineLeaks(t)

		schedulerStart := time.Date(2026, time.July, 9, 12, 0, 0, 0, time.UTC)
		fakeClock := clockwork.NewFakeClockAt(schedulerStart)

		s := newTestScheduler(t, WithClock(fakeClock))

		var runs atomic.Uint32
		done := make(chan struct{}, 1)
		startAt := schedulerStart.Add(time.Minute)
		_, err := s.NewJob(
			OneTimeJob(OneTimeJobStartDateTime(startAt)),
			NewTask(func() {
				runs.Add(1)
				select {
				case done <- struct{}{}:
				default:
				}
			}),
			WithStartAtGrace(10*time.Minute),
		)
		require.NoError(t, err)

		// Advance past startAt but still within the 10-minute grace window.
		fakeClock.Advance(5 * time.Minute)
		s.Start()

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("expected grace-triggered fire within 2s")
		}
		require.Equal(t, uint32(1), runs.Load())

		require.NoError(t, s.Shutdown())
	})

	t.Run("outside grace drops the job", func(t *testing.T) {
		defer verifyNoGoroutineLeaks(t)

		schedulerStart := time.Date(2026, time.July, 9, 12, 0, 0, 0, time.UTC)
		fakeClock := clockwork.NewFakeClockAt(schedulerStart)

		s := newTestScheduler(t, WithClock(fakeClock))

		var runs atomic.Uint32
		startAt := schedulerStart.Add(time.Minute)
		_, err := s.NewJob(
			OneTimeJob(OneTimeJobStartDateTime(startAt)),
			NewTask(func() { runs.Add(1) }),
			WithStartAtGrace(2*time.Minute),
		)
		require.NoError(t, err)

		// Advance past startAt by more than the grace window (10m > 2m).
		fakeClock.Advance(10 * time.Minute)
		s.Start()

		// Give the scheduler time to process the queue and remove the job.
		time.Sleep(100 * time.Millisecond)
		require.Empty(t, s.Jobs(), "job past its grace window should be removed")
		require.Equal(t, uint32(0), runs.Load(), "no run should happen for a dropped job")

		require.NoError(t, s.Shutdown())
	})

	t.Run("default (no option) preserves strict drop behavior", func(t *testing.T) {
		defer verifyNoGoroutineLeaks(t)

		schedulerStart := time.Date(2026, time.July, 9, 12, 0, 0, 0, time.UTC)
		fakeClock := clockwork.NewFakeClockAt(schedulerStart)

		s := newTestScheduler(t, WithClock(fakeClock))

		var runs atomic.Uint32
		startAt := schedulerStart.Add(time.Minute)
		_, err := s.NewJob(
			OneTimeJob(OneTimeJobStartDateTime(startAt)),
			NewTask(func() { runs.Add(1) }),
			// No WithStartAtGrace — must behave identically to pre-feature.
		)
		require.NoError(t, err)

		fakeClock.Advance(5 * time.Minute)
		s.Start()

		time.Sleep(100 * time.Millisecond)
		require.Empty(t, s.Jobs(), "default (grace=0) must drop past OneTimeJob")
		require.Equal(t, uint32(0), runs.Load())

		require.NoError(t, s.Shutdown())
	})

	t.Run("grace of zero is equivalent to no option", func(t *testing.T) {
		defer verifyNoGoroutineLeaks(t)

		schedulerStart := time.Date(2026, time.July, 9, 12, 0, 0, 0, time.UTC)
		fakeClock := clockwork.NewFakeClockAt(schedulerStart)

		s := newTestScheduler(t, WithClock(fakeClock))

		var runs atomic.Uint32
		startAt := schedulerStart.Add(time.Minute)
		_, err := s.NewJob(
			OneTimeJob(OneTimeJobStartDateTime(startAt)),
			NewTask(func() { runs.Add(1) }),
			WithStartAtGrace(0),
		)
		require.NoError(t, err)

		fakeClock.Advance(5 * time.Minute)
		s.Start()

		time.Sleep(100 * time.Millisecond)
		require.Empty(t, s.Jobs())
		require.Equal(t, uint32(0), runs.Load())

		require.NoError(t, s.Shutdown())
	})

	t.Run("negative grace returns an error at NewJob", func(t *testing.T) {
		defer verifyNoGoroutineLeaks(t)

		s := newTestScheduler(t)
		_, err := s.NewJob(
			OneTimeJob(OneTimeJobStartImmediately()),
			NewTask(func() {}),
			WithStartAtGrace(-1*time.Second),
		)
		require.ErrorIs(t, err, ErrWithStartAtGraceNegative)

		require.NoError(t, s.Shutdown())
	})

	t.Run("grace-triggered fire respects stopTime", func(t *testing.T) {
		defer verifyNoGoroutineLeaks(t)

		schedulerStart := time.Date(2026, time.July, 9, 12, 0, 0, 0, time.UTC)
		fakeClock := clockwork.NewFakeClockAt(schedulerStart)

		s := newTestScheduler(t, WithClock(fakeClock))

		var runs atomic.Uint32
		startAt := schedulerStart.Add(time.Minute)
		stopAt := schedulerStart.Add(2 * time.Minute)
		_, err := s.NewJob(
			OneTimeJob(OneTimeJobStartDateTime(startAt)),
			NewTask(func() { runs.Add(1) }),
			WithStartAtGrace(1*time.Hour),
			WithStopAt(WithStopDateTime(stopAt)),
		)
		require.NoError(t, err)

		// Advance past BOTH startAt and stopAt — within grace but past stop.
		fakeClock.Advance(10 * time.Minute)
		s.Start()

		time.Sleep(100 * time.Millisecond)
		require.Empty(t, s.Jobs(), "grace must not fire a job past its stopTime")
		require.Equal(t, uint32(0), runs.Load())

		require.NoError(t, s.Shutdown())
	})

	t.Run("applies to first run of recurring schedules and does not catch up", func(t *testing.T) {
		defer verifyNoGoroutineLeaks(t)

		schedulerStart := time.Date(2026, time.July, 9, 12, 0, 0, 0, time.UTC)
		fakeClock := clockwork.NewFakeClockAt(schedulerStart)

		s := newTestScheduler(t, WithClock(fakeClock))

		var runs atomic.Uint32
		firstFired := make(chan struct{}, 1)
		startAt := schedulerStart.Add(time.Minute)
		_, err := s.NewJob(
			DurationJob(30*time.Second),
			NewTask(func() {
				runs.Add(1)
				select {
				case firstFired <- struct{}{}:
				default:
				}
			}),
			WithStartAt(WithStartDateTime(startAt)),
			WithStartAtGrace(30*time.Minute),
		)
		require.NoError(t, err)

		// Advance five minutes past startAt — well within grace, well past
		// several 30-second intervals. We expect exactly ONE grace-triggered
		// fire on Start(), NOT catch-up fires for every missed 30s tick.
		fakeClock.Advance(5 * time.Minute)
		s.Start()

		select {
		case <-firstFired:
		case <-time.After(2 * time.Second):
			t.Fatal("expected first grace-triggered fire within 2s")
		}

		// Give the scheduler a moment to (incorrectly) queue catch-ups if
		// it were going to. It shouldn't.
		time.Sleep(100 * time.Millisecond)
		require.Equal(t, uint32(1), runs.Load(), "exactly one grace-triggered fire, no catch-up")

		require.NoError(t, s.Shutdown())
	})
}

// stubSchedule is a test jobSchedule whose next() behavior is fully
// controlled by nextFunc, letting tests simulate exhausted or
// misbehaving schedules (zero / non-advancing next values).
type stubSchedule struct {
	nextFunc func(lastRun time.Time) time.Time
}

func (s stubSchedule) next(lastRun time.Time) time.Time {
	return s.nextFunc(lastRun)
}

// TestScheduler_advanceNextPastDuplicates covers the guard that prevents
// selectExecJobsOutForRescheduling from looping forever (or arming a
// zero-time timer that busy-loops) when a schedule's next() returns the
// zero time or fails to advance while skipping duplicate nextScheduled
// entries. See issue #943 for the failure class.
func TestScheduler_advanceNextPastDuplicates(t *testing.T) {
	base := time.Date(2026, time.July, 9, 12, 0, 0, 0, time.UTC)
	s := &scheduler{location: time.UTC}

	t.Run("no duplicate returns next unchanged", func(t *testing.T) {
		j := internalJob{
			jobSchedule:   stubSchedule{nextFunc: func(_ time.Time) time.Time { t.Fatal("next must not be called"); return time.Time{} }},
			nextScheduled: []time.Time{base.Add(time.Hour)},
		}
		got, ok := s.advanceNextPastDuplicates(j, base)
		require.True(t, ok)
		require.Equal(t, base, got)
	})

	t.Run("advances past duplicate to a future non-duplicate", func(t *testing.T) {
		dup := base.Add(time.Minute)
		want := base.Add(2 * time.Minute)
		j := internalJob{
			jobSchedule:   stubSchedule{nextFunc: func(_ time.Time) time.Time { return want }},
			nextScheduled: []time.Time{dup},
		}
		got, ok := s.advanceNextPastDuplicates(j, dup)
		require.True(t, ok)
		require.Equal(t, want, got)
	})

	t.Run("non-advancing next returns ok=false instead of spinning", func(t *testing.T) {
		dup := base.Add(time.Minute)
		j := internalJob{
			// next() keeps returning the same duplicate value -> no forward progress.
			jobSchedule:   stubSchedule{nextFunc: func(_ time.Time) time.Time { return dup }},
			nextScheduled: []time.Time{dup},
		}
		done := make(chan struct{})
		var ok bool
		go func() {
			_, ok = s.advanceNextPastDuplicates(j, dup)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("advanceNextPastDuplicates spun on a non-advancing next() (regression)")
		}
		require.False(t, ok, "non-advancing schedule must be reported as exhausted")
	})

	t.Run("zero next returns ok=false", func(t *testing.T) {
		dup := base.Add(time.Minute)
		j := internalJob{
			jobSchedule:   stubSchedule{nextFunc: func(_ time.Time) time.Time { return time.Time{} }},
			nextScheduled: []time.Time{dup},
		}
		_, ok := s.advanceNextPastDuplicates(j, dup)
		require.False(t, ok, "zero next must be reported as exhausted")
	})
}

// TestScheduler_advancePastNow exercises the past-time guard directly,
// complementing the integration-level regression test
// TestScheduler_OneTimeJob_PastStartTime_DoesNotSpin.
func TestScheduler_advancePastNow(t *testing.T) {
	now := time.Date(2026, time.July, 9, 12, 0, 0, 0, time.UTC)
	s := &scheduler{location: time.UTC}
	s.exec.clock = clockwork.NewFakeClockAt(now)

	t.Run("already-future next returned unchanged", func(t *testing.T) {
		future := now.Add(time.Hour)
		j := internalJob{jobSchedule: stubSchedule{nextFunc: func(_ time.Time) time.Time { t.Fatal("next must not be called"); return time.Time{} }}}
		got, ok := s.advancePastNow(j, future)
		require.True(t, ok)
		require.Equal(t, future, got)
	})

	t.Run("non-advancing next returns ok=false instead of spinning", func(t *testing.T) {
		past := now.Add(-time.Hour)
		j := internalJob{jobSchedule: stubSchedule{nextFunc: func(lastRun time.Time) time.Time { return lastRun }}}
		done := make(chan struct{})
		var ok bool
		go func() {
			_, ok = s.advancePastNow(j, past)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("advancePastNow spun on a non-advancing next() (regression)")
		}
		require.False(t, ok)
	})
}

// TestScheduler_ExecutionTimeUsesInjectedClock verifies that job timing
// metrics are measured with the scheduler's injected clock rather than the
// wall clock. With a fake clock, a job that advances the clock by a known
// duration during execution must report that same duration as its execution
// time. Prior to the fix, runJob captured start/end via time.Now(), so the
// reported duration reflected wall time (~0) instead of the injected clock.
func TestScheduler_ExecutionTimeUsesInjectedClock(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	fakeClock := clockwork.NewFakeClockAt(time.Date(2050, time.January, 1, 0, 0, 0, 0, time.UTC))
	monitor := newTestSchedulerMonitor()

	s := newTestScheduler(t,
		WithClock(fakeClock),
		WithSchedulerMonitor(monitor),
	)

	const jobDuration = 5 * time.Second
	ran := make(chan struct{}, 1)
	_, err := s.NewJob(
		DurationJob(time.Hour),
		NewTask(func() {
			// Simulate work that takes jobDuration on the injected clock.
			fakeClock.Advance(jobDuration)
			select {
			case ran <- struct{}{}:
			default:
			}
		}),
		WithStartAt(WithStartImmediately()),
	)
	require.NoError(t, err)

	s.Start()

	select {
	case <-ran:
	case <-time.After(2 * time.Second):
		t.Fatal("job did not run within 2s")
	}

	require.NoError(t, s.Shutdown())

	monitor.mu.RLock()
	execTimes := append([]time.Duration(nil), monitor.jobExecutionTimes...)
	monitor.mu.RUnlock()

	require.NotEmpty(t, execTimes, "expected at least one JobExecutionTime notification")
	// With the injected clock, execution time equals the advanced duration.
	// With the wall-clock bug it would be sub-millisecond.
	require.GreaterOrEqual(t, execTimes[0], jobDuration,
		"execution time must be measured on the injected clock (got %s, want >= %s)", execTimes[0], jobDuration)
}

func TestScheduler_VariadicTaskExecution(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)
	for _, args := range [][]any{nil, {1}, {1, 2, 3}} {
		t.Run(fmt.Sprint(args), func(t *testing.T) {
			s := newTestScheduler(t)
			defer func() { require.NoError(t, s.Shutdown()) }()
			result := make(chan []int, 1)
			failed := make(chan error, 1)
			_, err := s.NewJob(DurationJob(time.Hour), NewTask(func(values ...int) {
				result <- values
			}, args...), WithStartAt(WithStartImmediately()), WithEventListeners(
				AfterJobRunsWithError(func(_ uuid.UUID, _ string, err error) { failed <- err }),
			))
			require.NoError(t, err)
			s.Start()
			select {
			case got := <-result:
				require.Len(t, got, len(args))
				for i, value := range got {
					require.Equal(t, args[i], value)
				}
			case err := <-failed:
				t.Fatalf("variadic task did not execute: %v", err)
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for variadic task")
			}
		})
	}
}

func TestNewJobVariadicArgumentValidation(t *testing.T) {
	type count int
	tests := []struct {
		name string
		fn   any
		arg  any
	}{
		{"named int for variadic of different named type", func(...count) {}, 1},
		{"wrong slice type", func(...[]int) {}, []string{"x"}},
		{"nil argument for interface variadic", func(...any) {}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestScheduler(t)
			defer func() { require.NoError(t, s.Shutdown()) }()
			defer func() {
				if p := recover(); p != nil {
					t.Errorf("NewJob panicked: %v", p)
				}
			}()
			_, err := s.NewJob(DurationJob(time.Hour), NewTask(tc.fn, tc.arg))
			if !errors.Is(err, ErrNewJobWrongTypeOfParameters) {
				t.Errorf("expected ErrNewJobWrongTypeOfParameters, got %v", err)
			}
		})
	}
}

func TestScheduler_TaskFunctionPointer(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)
	for depth := range 3 {
		t.Run(fmt.Sprintf("depth=%d", depth), func(t *testing.T) {
			s := newTestScheduler(t)
			defer func() { require.NoError(t, s.Shutdown()) }()
			result := make(chan string, 1)
			fn := func(ctx context.Context, value string) {
				if err := ctx.Err(); err != nil {
					result <- err.Error()
					return
				}
				result <- value
			}
			pointer := &fn
			var taskFunc any = fn
			switch depth {
			case 1:
				taskFunc = pointer
			case 2:
				taskFunc = &pointer
			}
			_, err := s.NewJob(DurationJob(time.Hour), NewTask(taskFunc, "original"),
				WithStartAt(WithStartImmediately()),
				WithEventListeners(AfterJobRunsWithPanic(func(_ uuid.UUID, _ string, recovered any) {
					result <- fmt.Sprintf("panic: %v", recovered)
				})))
			require.NoError(t, err)
			s.Start()
			select {
			case got := <-result:
				require.Equal(t, "original", got)
			case <-time.After(time.Second):
				t.Fatal("task function did not execute")
			}
		})
	}
}

func TestWithTagsInputDoesNotChangeRegisteredJobs(t *testing.T) {
	for _, update := range []bool{false, true} {
		name := "NewJob"
		if update {
			name = "Update"
		}
		t.Run(name, func(t *testing.T) {
			s := newTestScheduler(t)
			t.Cleanup(func() { require.NoError(t, s.Shutdown()) })
			tags := []string{"keep"}
			j, err := s.NewJob(DurationJob(time.Hour), NewTask(func() {}), WithTags(tags...))
			require.NoError(t, err)
			if update {
				j, err = s.Update(j.ID(), DurationJob(time.Hour), NewTask(func() {}), WithTags(tags...))
				require.NoError(t, err)
			}
			other, err := s.NewJob(DurationJob(time.Hour), NewTask(func() {}), WithTags("remove"))
			require.NoError(t, err)

			// Reuse the caller's input storage only after registration returns.
			tags[0] = "remove"
			require.Equal(t, []string{"keep"}, j.Tags())
			for _, registered := range s.Jobs() {
				if registered.ID() == j.ID() {
					require.Equal(t, []string{"keep"}, registered.Tags())
				}
			}
			s.RemoveByTags("remove")
			remaining := s.Jobs()
			require.Len(t, remaining, 1)
			require.Equal(t, j.ID(), remaining[0].ID())
			require.NotEqual(t, other.ID(), remaining[0].ID())
		})
	}
}

func TestWithTagsSharedOptionInputDoesNotChangeJobs(t *testing.T) {
	tags := []string{"shared"}
	s := newTestScheduler(t, WithGlobalJobOptions(WithTags(tags...)))
	t.Cleanup(func() { require.NoError(t, s.Shutdown()) })
	ids := make(map[uuid.UUID]bool)
	for range 2 {
		j, addErr := s.NewJob(DurationJob(time.Hour), NewTask(func() {}))
		require.NoError(t, addErr)
		ids[j.ID()] = true
	}
	tags[0] = "unrelated"
	s.RemoveByTags("unrelated")
	jobs := s.Jobs()
	require.Len(t, jobs, 2)
	for _, j := range jobs {
		require.True(t, ids[j.ID()])
		require.Equal(t, []string{"shared"}, j.Tags())
	}
}

func TestWithTagsPreservesValues(t *testing.T) {
	for _, tc := range []struct {
		name string
		tags []string
	}{
		{name: "nil"},
		{name: "empty", tags: []string{}},
		{name: "ordered duplicates", tags: []string{"second", "first", "second"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestScheduler(t)
			t.Cleanup(func() { require.NoError(t, s.Shutdown()) })
			j, err := s.NewJob(DurationJob(time.Hour), NewTask(func() {}), WithTags(tc.tags...))
			require.NoError(t, err)
			require.Equal(t, tc.tags, j.Tags())
		})
	}
}

// perJobLocationCron models a permitted per-job custom Cron implementation
// without internal locking (see Cron docs: callers may supply a fresh instance
// per job instead of synchronizing IsValid/Next). If ChangeLocation calls
// IsValid on a live instance while Job.NextRuns reads Next, -race detects the
// data race; if IsValid mutates state before returning an error, rollback fails
// to restore it.
type perJobLocationCron struct {
	location     *time.Location
	failFor      string
	isValidCalls atomic.Int32
}

func (c *perJobLocationCron) IsValid(_ string, location *time.Location, _ time.Time) error {
	c.isValidCalls.Add(1)
	c.location = location
	if c.failFor != "" && location.String() == c.failFor {
		return ErrCronJobInvalid
	}
	return nil
}

func (c *perJobLocationCron) Next(lastRun time.Time) time.Time {
	loc := c.location
	inLoc := lastRun.In(loc)
	next := time.Date(inLoc.Year(), inLoc.Month(), inLoc.Day(), 9, 0, 0, 0, loc)
	if !next.After(inLoc) {
		next = next.AddDate(0, 0, 1)
	}
	return next
}

func TestScheduler_ChangeLocation_Nil(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	fakeClock := clockwork.NewFakeClockAt(time.Date(2026, time.January, 5, 6, 0, 0, 0, time.UTC))
	s := newTestScheduler(t, WithClock(fakeClock), WithLocation(time.UTC))
	defer func() { require.NoError(t, s.Shutdown()) }()

	j, err := s.NewJob(DailyJob(1, NewAtTimes(NewAtTime(9, 0, 0))), NewTask(func() {}))
	require.NoError(t, err)

	require.ErrorIs(t, s.ChangeLocation(nil), ErrChangeLocationNil)

	s.Start()
	require.ErrorIs(t, s.ChangeLocation(nil), ErrChangeLocationNil)

	nextRun, err := j.NextRun()
	require.NoError(t, err)
	assert.True(t, nextRun.Equal(time.Date(2026, time.January, 5, 9, 0, 0, 0, time.UTC)))
	assert.Equal(t, time.UTC.String(), nextRun.Location().String())
}

func TestScheduler_ChangeLocation_BeforeStart(t *testing.T) {
	newYork, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)

	// Monday, Jan 5 2026 06:00 UTC (01:00 EST in New York)
	baseTime := time.Date(2026, time.January, 5, 6, 0, 0, 0, time.UTC)

	tests := []struct {
		name     string
		def      JobDefinition
		expected time.Time
		checkAt  bool
	}{
		{
			name:     "cron",
			def:      CronJob("0 9 * * *", false),
			expected: time.Date(2026, time.January, 5, 9, 0, 0, 0, newYork),
		},
		{
			name:     "cron with seconds",
			def:      CronJob("30 0 9 * * *", true),
			expected: time.Date(2026, time.January, 5, 9, 0, 30, 0, newYork),
		},
		{
			name:     "daily",
			def:      DailyJob(1, NewAtTimes(NewAtTime(9, 0, 0))),
			expected: time.Date(2026, time.January, 5, 9, 0, 0, 0, newYork),
			checkAt:  true,
		},
		{
			name:     "weekly",
			def:      WeeklyJob(1, NewWeekdays(time.Monday), NewAtTimes(NewAtTime(9, 0, 0))),
			expected: time.Date(2026, time.January, 5, 9, 0, 0, 0, newYork),
			checkAt:  true,
		},
		{
			name:     "monthly",
			def:      MonthlyJob(1, NewDaysOfTheMonth(5), NewAtTimes(NewAtTime(9, 0, 0))),
			expected: time.Date(2026, time.January, 5, 9, 0, 0, 0, newYork),
			checkAt:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer verifyNoGoroutineLeaks(t)

			fakeClock := clockwork.NewFakeClockAt(baseTime)
			s := newTestScheduler(t, WithClock(fakeClock), WithLocation(time.UTC))
			defer func() { require.NoError(t, s.Shutdown()) }()

			ran := make(chan struct{}, 2)
			j, err := s.NewJob(tt.def, NewTask(func() { ran <- struct{}{} }))
			require.NoError(t, err)

			require.NoError(t, s.ChangeLocation(newYork))

			// A job added after ChangeLocation (still before Start) also inherits the new location.
			jAddedAfter, err := s.NewJob(DailyJob(1, NewAtTimes(NewAtTime(9, 0, 0))), NewTask(func() {}))
			require.NoError(t, err)

			s.Start()

			nextRun, err := j.NextRun()
			require.NoError(t, err)
			assert.Truef(t, tt.expected.Equal(nextRun), "expected %s, got %s", tt.expected, nextRun)
			assert.Equal(t, newYork.String(), nextRun.Location().String())

			addedNext, err := jAddedAfter.NextRun()
			require.NoError(t, err)
			expectedAdded := time.Date(2026, time.January, 5, 9, 0, 0, 0, newYork)
			assert.Truef(t, expectedAdded.Equal(addedNext), "expected %s, got %s", expectedAdded, addedNext)

			if tt.checkAt {
				for _, registered := range s.Jobs() {
					if registered.ID() != j.ID() {
						continue
					}
					switch sched := registered.Schedule().(type) {
					case DailyJobSchedule:
						require.Len(t, sched.AtTimes, 1)
						assert.Equal(t, newYork.String(), sched.AtTimes[0].Location().String())
					case WeeklyJobSchedule:
						require.Len(t, sched.AtTimes, 1)
						assert.Equal(t, newYork.String(), sched.AtTimes[0].Location().String())
					case MonthlyJobSchedule:
						require.Len(t, sched.AtTimes, 1)
						assert.Equal(t, newYork.String(), sched.AtTimes[0].Location().String())
					}
				}
			}

			// Advancing to the old UTC schedule time (09:00 UTC) must not trigger the job.
			fakeClock.Advance(3 * time.Hour)
			select {
			case <-ran:
				t.Fatal("job ran at old UTC schedule time")
			case <-time.After(50 * time.Millisecond):
			}

			// Advancing to the new New York schedule time must trigger the job.
			fakeClock.Advance(tt.expected.Sub(fakeClock.Now()))
			select {
			case <-ran:
			case <-time.After(time.Second):
				t.Fatal("job did not run at new location schedule time")
			}
		})
	}
}

func TestScheduler_ChangeLocation_AfterStart(t *testing.T) {
	newYork, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	require.NoError(t, err)

	// Monday, Jan 5 2026 06:00 UTC (01:00 EST in New York, 15:00 JST in Tokyo)
	baseTime := time.Date(2026, time.January, 5, 6, 0, 0, 0, time.UTC)

	tests := []struct {
		name           string
		def            JobDefinition
		initialNextUTC time.Time
		targetLoc      *time.Location
		expectedRuns   []time.Time
	}{
		{
			name:           "cron UTC to New York",
			def:            CronJob("0 9 * * *", false),
			initialNextUTC: time.Date(2026, time.January, 5, 9, 0, 0, 0, time.UTC),
			targetLoc:      newYork,
			expectedRuns: []time.Time{
				time.Date(2026, time.January, 5, 9, 0, 0, 0, newYork),
				time.Date(2026, time.January, 6, 9, 0, 0, 0, newYork),
			},
		},
		{
			name:           "cron with seconds UTC to Tokyo",
			def:            CronJob("15 0 9 * * *", true),
			initialNextUTC: time.Date(2026, time.January, 5, 9, 0, 15, 0, time.UTC),
			targetLoc:      tokyo,
			expectedRuns: []time.Time{
				time.Date(2026, time.January, 6, 9, 0, 15, 0, tokyo),
				time.Date(2026, time.January, 7, 9, 0, 15, 0, tokyo),
			},
		},
		{
			name:           "daily UTC to New York",
			def:            DailyJob(1, NewAtTimes(NewAtTime(9, 0, 0))),
			initialNextUTC: time.Date(2026, time.January, 5, 9, 0, 0, 0, time.UTC),
			targetLoc:      newYork,
			expectedRuns: []time.Time{
				time.Date(2026, time.January, 5, 9, 0, 0, 0, newYork),
				time.Date(2026, time.January, 6, 9, 0, 0, 0, newYork),
			},
		},
		{
			name:           "daily UTC to Tokyo rolls to next day",
			def:            DailyJob(1, NewAtTimes(NewAtTime(9, 0, 0))),
			initialNextUTC: time.Date(2026, time.January, 5, 9, 0, 0, 0, time.UTC),
			targetLoc:      tokyo,
			expectedRuns: []time.Time{
				time.Date(2026, time.January, 6, 9, 0, 0, 0, tokyo),
				time.Date(2026, time.January, 7, 9, 0, 0, 0, tokyo),
			},
		},
		{
			name:           "weekly UTC to New York",
			def:            WeeklyJob(1, NewWeekdays(time.Monday), NewAtTimes(NewAtTime(9, 0, 0))),
			initialNextUTC: time.Date(2026, time.January, 5, 9, 0, 0, 0, time.UTC),
			targetLoc:      newYork,
			expectedRuns: []time.Time{
				time.Date(2026, time.January, 5, 9, 0, 0, 0, newYork),
				time.Date(2026, time.January, 12, 9, 0, 0, 0, newYork),
			},
		},
		{
			name:           "weekly UTC to Tokyo rolls to next week",
			def:            WeeklyJob(1, NewWeekdays(time.Monday), NewAtTimes(NewAtTime(9, 0, 0))),
			initialNextUTC: time.Date(2026, time.January, 5, 9, 0, 0, 0, time.UTC),
			targetLoc:      tokyo,
			expectedRuns: []time.Time{
				time.Date(2026, time.January, 12, 9, 0, 0, 0, tokyo),
				time.Date(2026, time.January, 19, 9, 0, 0, 0, tokyo),
			},
		},
		{
			name:           "monthly UTC to New York",
			def:            MonthlyJob(1, NewDaysOfTheMonth(5), NewAtTimes(NewAtTime(9, 0, 0))),
			initialNextUTC: time.Date(2026, time.January, 5, 9, 0, 0, 0, time.UTC),
			targetLoc:      newYork,
			expectedRuns: []time.Time{
				time.Date(2026, time.January, 5, 9, 0, 0, 0, newYork),
				time.Date(2026, time.February, 5, 9, 0, 0, 0, newYork),
			},
		},
		{
			name:           "monthly UTC to Tokyo rolls to next month",
			def:            MonthlyJob(1, NewDaysOfTheMonth(5), NewAtTimes(NewAtTime(9, 0, 0))),
			initialNextUTC: time.Date(2026, time.January, 5, 9, 0, 0, 0, time.UTC),
			targetLoc:      tokyo,
			expectedRuns: []time.Time{
				time.Date(2026, time.February, 5, 9, 0, 0, 0, tokyo),
				time.Date(2026, time.March, 5, 9, 0, 0, 0, tokyo),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer verifyNoGoroutineLeaks(t)

			fakeClock := clockwork.NewFakeClockAt(baseTime)
			s := newTestScheduler(t, WithClock(fakeClock), WithLocation(time.UTC))
			defer func() { require.NoError(t, s.Shutdown()) }()

			ran := make(chan time.Time, 4)
			j, err := s.NewJob(tt.def, NewTask(func() {
				ran <- fakeClock.Now()
			}))
			require.NoError(t, err)

			s.Start()

			initialNext, err := j.NextRun()
			require.NoError(t, err)
			require.Truef(t, tt.initialNextUTC.Equal(initialNext), "initial expected %s, got %s", tt.initialNextUTC, initialNext)

			require.NoError(t, s.ChangeLocation(tt.targetLoc))

			nextRuns, err := j.NextRuns(len(tt.expectedRuns))
			require.NoError(t, err)
			require.Len(t, nextRuns, len(tt.expectedRuns))
			for i, expected := range tt.expectedRuns {
				assert.Truef(t, expected.Equal(nextRuns[i]), "run %d: expected %s, got %s", i, expected, nextRuns[i])
				assert.Equal(t, tt.targetLoc.String(), nextRuns[i].Location().String())
			}

			// Old UTC timer must have been cancelled.
			fakeClock.Advance(tt.initialNextUTC.Sub(fakeClock.Now()))
			select {
			case firedAt := <-ran:
				t.Fatalf("job unexpectedly fired at old schedule time %s", firedAt)
			case <-time.After(50 * time.Millisecond):
			}

			// Advancing to the recalculated first run must fire the job.
			fakeClock.Advance(tt.expectedRuns[0].Sub(fakeClock.Now()))
			select {
			case firedAt := <-ran:
				assert.Truef(t, tt.expectedRuns[0].Equal(firedAt), "expected fire at %s, got %s", tt.expectedRuns[0], firedAt)
			case <-time.After(time.Second):
				t.Fatal("job did not fire at recalculated next run")
			}
		})
	}
}

func TestScheduler_ChangeLocation_AfterStopJobs(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	newYork, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)

	fakeClock := clockwork.NewFakeClockAt(time.Date(2026, time.January, 5, 6, 0, 0, 0, time.UTC))
	s := newTestScheduler(t, WithClock(fakeClock), WithLocation(time.UTC))
	defer func() { require.NoError(t, s.Shutdown()) }()

	j, err := s.NewJob(DailyJob(1, NewAtTimes(NewAtTime(9, 0, 0))), NewTask(func() {}))
	require.NoError(t, err)

	s.Start()
	initialNext, err := j.NextRun()
	require.NoError(t, err)
	require.True(t, initialNext.Equal(time.Date(2026, time.January, 5, 9, 0, 0, 0, time.UTC)))

	require.NoError(t, s.StopJobs())
	require.NoError(t, s.ChangeLocation(newYork))

	s.Start()
	nextRun, err := j.NextRun()
	require.NoError(t, err)
	expected := time.Date(2026, time.January, 5, 9, 0, 0, 0, newYork)
	assert.Truef(t, expected.Equal(nextRun), "expected %s, got %s", expected, nextRun)
	assert.Equal(t, newYork.String(), nextRun.Location().String())
}

func TestScheduler_ChangeLocation_PreservesExplicitTimezoneAndNonCalendarJobs(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	newYork, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	require.NoError(t, err)

	baseTime := time.Date(2026, time.January, 5, 6, 0, 0, 0, time.UTC)
	fakeClock := clockwork.NewFakeClockAt(baseTime)
	s := newTestScheduler(t, WithClock(fakeClock), WithLocation(time.UTC))
	defer func() { require.NoError(t, s.Shutdown()) }()

	durationRan := make(chan time.Time, 2)
	durationJob, err := s.NewJob(DurationJob(time.Hour), NewTask(func() {
		durationRan <- fakeClock.Now()
	}))
	require.NoError(t, err)

	oneTimeTarget := baseTime.Add(90 * time.Minute)
	oneTimeJob, err := s.NewJob(OneTimeJob(OneTimeJobStartDateTime(oneTimeTarget)), NewTask(func() {}))
	require.NoError(t, err)

	explicitTZCron, err := s.NewJob(CronJob("CRON_TZ=Asia/Tokyo 0 18 * * *", false), NewTask(func() {}))
	require.NoError(t, err)

	immediateCount := atomic.Int32{}
	immediateRan := make(chan struct{}, 2)
	immediateJob, err := s.NewJob(
		DailyJob(1, NewAtTimes(NewAtTime(9, 0, 0))),
		NewTask(func() {
			immediateCount.Add(1)
			immediateRan <- struct{}{}
		}),
		WithStartAt(WithStartImmediately()),
	)
	require.NoError(t, err)

	stopAt := time.Date(2026, time.January, 5, 12, 0, 0, 0, time.UTC)
	boundedJob, err := s.NewJob(
		DailyJob(1, NewAtTimes(NewAtTime(9, 0, 0))),
		NewTask(func() {}),
		WithStopAt(WithStopDateTime(stopAt)),
	)
	require.NoError(t, err)

	explicitStart := baseTime.Add(2 * time.Hour) // 08:00 UTC
	explicitStartJob, err := s.NewJob(
		DailyJob(1, NewAtTimes(NewAtTime(9, 0, 0))),
		NewTask(func() {}),
		WithStartAt(WithStartDateTime(explicitStart)),
	)
	require.NoError(t, err)

	// Past Saturday Jan 3 2026 09:00 UTC with 2-week Sunday schedule.
	pastStart := time.Date(2026, time.January, 3, 9, 0, 0, 0, time.UTC)
	pastStartJob, err := s.NewJob(
		WeeklyJob(2, NewWeekdays(time.Sunday), NewAtTimes(NewAtTime(10, 0, 0))),
		NewTask(func() {}),
		WithStartAt(WithStartDateTimePast(pastStart)),
	)
	require.NoError(t, err)

	s.Start()
	select {
	case <-immediateRan:
	case <-time.After(time.Second):
		t.Fatal("start-immediately job did not run")
	}

	// Advance 30 minutes before changing location to confirm duration timer is not reset.
	fakeClock.Advance(30 * time.Minute)
	require.NoError(t, s.ChangeLocation(newYork))

	// DurationJob keeps its original 07:00 UTC fire instant.
	durNext, err := durationJob.NextRun()
	require.NoError(t, err)
	assert.True(t, durNext.Equal(baseTime.Add(time.Hour)))
	assert.Equal(t, newYork.String(), durNext.Location().String())

	// OneTimeJob keeps its exact explicit instant.
	otNext, err := oneTimeJob.NextRun()
	require.NoError(t, err)
	assert.True(t, otNext.Equal(oneTimeTarget))

	// Explicit CRON_TZ job keeps 18:00 JST (= 09:00 UTC).
	explicitNext, err := explicitTZCron.NextRun()
	require.NoError(t, err)
	assert.True(t, explicitNext.Equal(time.Date(2026, time.January, 5, 18, 0, 0, 0, tokyo)))

	// Start-immediately job must not fire a second time on ChangeLocation, and reschedules to 09:00 EST.
	select {
	case <-immediateRan:
		t.Fatal("start-immediately job fired again on ChangeLocation")
	case <-time.After(50 * time.Millisecond):
	}
	assert.Equal(t, int32(1), immediateCount.Load())
	immNext, err := immediateJob.NextRun()
	require.NoError(t, err)
	assert.True(t, immNext.Equal(time.Date(2026, time.January, 5, 9, 0, 0, 0, newYork)))

	// Bounded job's recalculated run (14:00 UTC) is after stopAt (12:00 UTC), so it has no upcoming run.
	boundedNext, err := boundedJob.NextRun()
	require.NoError(t, err)
	assert.True(t, boundedNext.IsZero())

	// Explicit future WithStartDateTime preserves its first run instant and computes subsequent runs in newYork.
	explicitStartRuns, err := explicitStartJob.NextRuns(2)
	require.NoError(t, err)
	require.Len(t, explicitStartRuns, 2)
	assert.True(t, explicitStartRuns[0].Equal(explicitStart))
	assert.True(t, explicitStartRuns[1].Equal(time.Date(2026, time.January, 5, 9, 0, 0, 0, newYork)))
	assert.Equal(t, newYork.String(), explicitStartRuns[1].Location().String())

	// WithStartDateTimePast recalculates its phase-aligned future run in newYork.
	pastStartNext, err := pastStartJob.NextRun()
	require.NoError(t, err)
	assert.True(t, pastStartNext.Equal(time.Date(2026, time.January, 11, 10, 0, 0, 0, newYork)))
	assert.Equal(t, newYork.String(), pastStartNext.Location().String())

	// Advancing 30 more minutes (to 07:00 UTC) fires DurationJob on schedule.
	fakeClock.Advance(30 * time.Minute)
	select {
	case firedAt := <-durationRan:
		assert.True(t, firedAt.Equal(baseTime.Add(time.Hour)))
	case <-time.After(time.Second):
		t.Fatal("duration job did not fire at its preserved schedule time")
	}
}

func TestScheduler_ChangeLocation_AtomicOnValidationError(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	fakeClock := clockwork.NewFakeClockAt(time.Date(2026, time.January, 5, 6, 0, 0, 0, time.UTC))
	s := newTestScheduler(t, WithClock(fakeClock), WithLocation(time.UTC))
	defer func() { require.NoError(t, s.Shutdown()) }()

	daily, err := s.NewJob(DailyJob(1, NewAtTimes(NewAtTime(9, 0, 0))), NewTask(func() {}))
	require.NoError(t, err)
	cronJ, err := s.NewJob(CronJob("0 9 * * *", false), NewTask(func() {}))
	require.NoError(t, err)

	s.Start()

	invalidForCron := time.FixedZone("CUSTOM_NON_IANA_TZ", 3600)
	err = s.ChangeLocation(invalidForCron)
	require.ErrorIs(t, err, ErrCronJobParse)

	expectedUTC := time.Date(2026, time.January, 5, 9, 0, 0, 0, time.UTC)
	dailyNext, err := daily.NextRun()
	require.NoError(t, err)
	assert.True(t, dailyNext.Equal(expectedUTC))
	assert.Equal(t, time.UTC.String(), dailyNext.Location().String())

	cronNext, err := cronJ.NextRun()
	require.NoError(t, err)
	assert.True(t, cronNext.Equal(expectedUTC))
	assert.Equal(t, time.UTC.String(), cronNext.Location().String())

	// A newly added job must still use the unchanged UTC location.
	added, err := s.NewJob(DailyJob(1, NewAtTimes(NewAtTime(9, 0, 0))), NewTask(func() {}))
	require.NoError(t, err)
	addedNext, err := added.NextRun()
	require.NoError(t, err)
	assert.True(t, addedNext.Equal(expectedUTC))
	assert.Equal(t, time.UTC.String(), addedNext.Location().String())
}

func TestScheduler_ChangeLocation_CustomCronUnsupported(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	newYork, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	require.NoError(t, err)

	fakeClock := clockwork.NewFakeClockAt(time.Date(2026, time.January, 5, 6, 0, 0, 0, time.UTC))
	s := newTestScheduler(t, WithClock(fakeClock), WithLocation(time.UTC))
	defer func() { require.NoError(t, s.Shutdown()) }()

	// A permitted per-job non-mutex Cron that mutates location before failing on Tokyo.
	custom := &perJobLocationCron{failFor: tokyo.String()}
	customJob, err := s.NewJob(CronJob("0 9 * * *", false), NewTask(func() {}), WithCronImplementation(custom))
	require.NoError(t, err)
	defaultCustomJob, err := s.NewJob(CronJob("0 9 * * *", false), NewTask(func() {}), WithCronImplementation(NewDefaultCron(false)))
	require.NoError(t, err)
	dailyJob, err := s.NewJob(DailyJob(1, NewAtTimes(NewAtTime(9, 0, 0))), NewTask(func() {}))
	require.NoError(t, err)

	s.Start()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_, _ = customJob.NextRuns(3)
				_, _ = defaultCustomJob.NextRuns(3)
			}
		}
	}()
	defer func() {
		close(stop)
		wg.Wait()
	}()

	// Attempting to change location while any custom Cron job is registered must
	// return ErrChangeLocationUnsupportedCron without touching live state.
	for range 20 {
		require.ErrorIs(t, s.ChangeLocation(newYork), ErrChangeLocationUnsupportedCron)
		require.ErrorIs(t, s.ChangeLocation(tokyo), ErrChangeLocationUnsupportedCron)
	}
	assert.Equal(t, int32(1), custom.isValidCalls.Load(), "ChangeLocation must not invoke IsValid on a live custom Cron")
	assert.Equal(t, time.UTC, custom.location, "custom Cron location must remain unchanged")

	// No-op ChangeLocation to the current location still succeeds.
	require.NoError(t, s.ChangeLocation(time.UTC))

	expectedUTC := time.Date(2026, time.January, 5, 9, 0, 0, 0, time.UTC)
	for _, j := range []Job{customJob, defaultCustomJob, dailyJob} {
		next, err := j.NextRun()
		require.NoError(t, err)
		assert.True(t, next.Equal(expectedUTC))
		assert.Equal(t, time.UTC.String(), next.Location().String())
	}

	// Removing the custom Cron job allows ChangeLocation to succeed, including
	// for a job configured via WithCronImplementation(NewDefaultCron(false)).
	require.NoError(t, s.RemoveJob(customJob.ID()))
	require.Eventually(t, func() bool { return len(s.Jobs()) == 2 }, time.Second, 5*time.Millisecond)
	require.NoError(t, s.ChangeLocation(newYork))

	expectedNY := time.Date(2026, time.January, 5, 9, 0, 0, 0, newYork)
	for _, j := range []Job{defaultCustomJob, dailyJob} {
		next, err := j.NextRun()
		require.NoError(t, err)
		assert.True(t, next.Equal(expectedNY))
		assert.Equal(t, newYork.String(), next.Location().String())
	}
}

func TestScheduler_ChangeLocation_InFlightRunDoesNotClobberNewSchedule(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	newYork, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)

	fakeClock := clockwork.NewFakeClockAt(time.Date(2026, time.January, 5, 6, 0, 0, 0, time.UTC))
	s := newTestScheduler(t, WithClock(fakeClock), WithLocation(time.UTC))
	defer func() { require.NoError(t, s.Shutdown()) }()

	started := make(chan struct{}, 2)
	release := make(chan struct{})
	j, err := s.NewJob(
		DailyJob(1, NewAtTimes(NewAtTime(9, 0, 0))),
		NewTask(func() {
			started <- struct{}{}
			<-release
		}),
		WithIntervalFromCompletion(),
	)
	require.NoError(t, err)

	s.Start()

	// Trigger the 09:00 UTC run and hold it in flight.
	fakeClock.Advance(3 * time.Hour)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("initial run did not start")
	}

	// Change location to New York while the UTC run is still in flight (09:00 UTC == 04:00 EST).
	require.NoError(t, s.ChangeLocation(newYork))
	close(release)

	expectedNY := time.Date(2026, time.January, 5, 9, 0, 0, 0, newYork)
	require.Eventually(t, func() bool {
		next, err := j.NextRun()
		return err == nil && next.Equal(expectedNY)
	}, time.Second, 10*time.Millisecond)

	// Advancing to 09:00 EST (14:00 UTC) must fire the job on the new schedule.
	fakeClock.Advance(5 * time.Hour)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("job did not fire at recalculated New York schedule time")
	}
}

func TestScheduler_ChangeLocation_ConcurrentRaceSafety(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	newYork, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	require.NoError(t, err)
	london, err := time.LoadLocation("Europe/London")
	require.NoError(t, err)
	locations := []*time.Location{time.UTC, newYork, tokyo, london}

	fakeClock := clockwork.NewFakeClockAt(time.Date(2026, time.January, 5, 6, 0, 0, 0, time.UTC))
	s := newTestScheduler(t, WithClock(fakeClock), WithLocation(time.UTC))

	j1, err := s.NewJob(DailyJob(1, NewAtTimes(NewAtTime(9, 0, 0))), NewTask(func() {}))
	require.NoError(t, err)
	j2, err := s.NewJob(CronJob("0 9 * * *", false), NewTask(func() {}))
	require.NoError(t, err)
	s.Start()

	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range 25 {
				loc := locations[(worker+i)%len(locations)]
				assert.NoError(t, s.ChangeLocation(loc))
			}
		}(g)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 40 {
			_, _ = j1.NextRun()
			_, _ = j1.NextRuns(3)
			_, _ = j2.NextRun()
			_, _ = j2.NextRuns(3)
			_ = s.Jobs()
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 15 {
			added, addErr := s.NewJob(WeeklyJob(1, NewWeekdays(time.Monday), NewAtTimes(NewAtTime(10, 0, 0))), NewTask(func() {}))
			if assert.NoError(t, addErr) {
				_, _ = added.NextRun()
			}
		}
	}()

	wg.Wait()

	// Final ChangeLocation settles every registered job onto the final location.
	require.NoError(t, s.ChangeLocation(newYork))
	for _, registered := range s.Jobs() {
		next, err := registered.NextRun()
		require.NoError(t, err)
		assert.Equal(t, newYork.String(), next.Location().String())
	}

	require.NoError(t, s.Shutdown())
	// Calling ChangeLocation after Shutdown returns without blocking or erroring.
	require.NoError(t, s.ChangeLocation(tokyo))
}

func TestScheduler_Update_ConcurrentChangeLocation(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	newYork, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	require.NoError(t, err)

	t.Run("revalidation failure preserves original job", func(t *testing.T) {
		baseTime := time.Date(2026, time.January, 5, 6, 0, 0, 0, time.UTC)
		fakeClock := clockwork.NewFakeClockAt(baseTime)
		s := newTestScheduler(t, WithClock(fakeClock), WithLocation(time.UTC))
		defer func() { require.NoError(t, s.Shutdown()) }()

		release := make(chan struct{})
		defer close(release)
		runs := make(chan context.Context, 2)
		original, err := s.NewJob(
			DailyJob(1, NewAtTimes(NewAtTime(9, 0, 0))),
			NewTask(func(ctx context.Context) {
				runs <- ctx
				<-release
			}),
			WithName("original-daily"),
			WithStartAt(WithStartImmediately()),
		)
		require.NoError(t, err)
		s.Start()

		var jobCtx context.Context
		select {
		case jobCtx = <-runs:
		case <-time.After(time.Second):
			t.Fatal("original job did not start")
		}

		// Switch the scheduler to a non-IANA FixedZone after Update captures loc=UTC
		// and before selectNewJob installs the replacement CronJob. The existing
		// DailyJob accepts FixedZone, so ChangeLocation succeeds, and then
		// selectNewJob's revalidation of the CronJob fails with ErrCronJobParse.
		invalidForCron := time.FixedZone("CUSTOM_NON_IANA_TZ", 3600)
		changeDuringUpdate := func(_ *internalJob, _ time.Time) error {
			return s.ChangeLocation(invalidForCron)
		}

		updated, err := s.Update(
			original.ID(),
			CronJob("0 9 * * *", false),
			NewTask(func() {}),
			changeDuringUpdate,
		)
		require.ErrorIs(t, err, ErrCronJobParse)
		require.Nil(t, updated)

		assert.NoError(t, jobCtx.Err(), "failed Update must not cancel the original job")
		jobs := s.Jobs()
		require.Len(t, jobs, 1, "failed Update must not remove the original job")
		assert.Equal(t, original.ID(), jobs[0].ID())
		assert.Equal(t, "original-daily", jobs[0].Name())

		// Original DailyJob was cleanly moved to FixedZone (+01:00 -> 09:00+01:00 == 08:00 UTC).
		next, err := original.NextRun()
		require.NoError(t, err)
		expectedNext := time.Date(2026, time.January, 5, 9, 0, 0, 0, invalidForCron)
		assert.Truef(t, expectedNext.Equal(next), "expected %s, got %s", expectedNext, next)
		assert.Equal(t, invalidForCron.String(), next.Location().String())

		// Advancing to 08:00 UTC (= 09:00+01:00) must fire the preserved original job.
		fakeClock.Advance(2 * time.Hour)
		select {
		case ctx := <-runs:
			assert.NoError(t, ctx.Err())
		case <-time.After(time.Second):
			t.Fatal("preserved original job did not run after failed Update")
		}
	})

	t.Run("revalidation success replaces original job in new location", func(t *testing.T) {
		baseTime := time.Date(2026, time.January, 5, 6, 0, 0, 0, time.UTC)
		fakeClock := clockwork.NewFakeClockAt(baseTime)
		s := newTestScheduler(t, WithClock(fakeClock), WithLocation(time.UTC))
		defer func() { require.NoError(t, s.Shutdown()) }()

		release := make(chan struct{})
		defer close(release)
		origRuns := make(chan context.Context, 2)
		original, err := s.NewJob(
			DailyJob(1, NewAtTimes(NewAtTime(9, 0, 0))),
			NewTask(func(ctx context.Context) {
				origRuns <- ctx
				<-release
			}),
			WithName("original-daily"),
			WithStartAt(WithStartImmediately()),
		)
		require.NoError(t, err)
		s.Start()

		var jobCtx context.Context
		select {
		case jobCtx = <-origRuns:
		case <-time.After(time.Second):
			t.Fatal("original job did not start")
		}

		updatedRan := make(chan struct{}, 2)
		changeDuringUpdate := func(_ *internalJob, _ time.Time) error {
			return s.ChangeLocation(newYork)
		}

		updated, err := s.Update(
			original.ID(),
			CronJob("0 9 * * *", false),
			NewTask(func() { updatedRan <- struct{}{} }),
			WithName("updated-cron"),
			changeDuringUpdate,
		)
		require.NoError(t, err)
		require.NotNil(t, updated)
		assert.Equal(t, original.ID(), updated.ID())
		assert.ErrorIs(t, jobCtx.Err(), context.Canceled, "successful Update must cancel the replaced job")

		next, err := updated.NextRun()
		require.NoError(t, err)
		expectedNY := time.Date(2026, time.January, 5, 9, 0, 0, 0, newYork)
		assert.Truef(t, expectedNY.Equal(next), "expected %s, got %s", expectedNY, next)
		assert.Equal(t, newYork.String(), next.Location().String())

		// Advance from 06:00 UTC to 14:00 UTC (= 09:00 EST) to verify the updated job fires.
		fakeClock.Advance(8 * time.Hour)
		select {
		case <-updatedRan:
		case <-time.After(time.Second):
			t.Fatal("updated job did not fire in new location")
		}
	})

	t.Run("custom cron revalidation failure preserves original job", func(t *testing.T) {
		baseTime := time.Date(2026, time.January, 5, 6, 0, 0, 0, time.UTC)
		fakeClock := clockwork.NewFakeClockAt(baseTime)
		s := newTestScheduler(t, WithClock(fakeClock), WithLocation(time.UTC))
		defer func() { require.NoError(t, s.Shutdown()) }()

		release := make(chan struct{})
		defer close(release)
		runs := make(chan context.Context, 2)
		original, err := s.NewJob(
			DailyJob(1, NewAtTimes(NewAtTime(9, 0, 0))),
			NewTask(func(ctx context.Context) {
				runs <- ctx
				<-release
			}),
			WithName("original-daily"),
			WithStartAt(WithStartImmediately()),
		)
		require.NoError(t, err)
		s.Start()

		var jobCtx context.Context
		select {
		case jobCtx = <-runs:
		case <-time.After(time.Second):
			t.Fatal("original job did not start")
		}

		rejectingCustom := &perJobLocationCron{failFor: tokyo.String()}
		changeDuringUpdate := func(_ *internalJob, _ time.Time) error {
			return s.ChangeLocation(tokyo)
		}

		updated, err := s.Update(
			original.ID(),
			CronJob("0 9 * * *", false),
			NewTask(func() {}),
			WithCronImplementation(rejectingCustom),
			changeDuringUpdate,
		)
		require.ErrorIs(t, err, ErrCronJobInvalid)
		require.Nil(t, updated)
		assert.NoError(t, jobCtx.Err(), "failed custom Cron Update must not cancel the original job")

		jobs := s.Jobs()
		require.Len(t, jobs, 1)
		assert.Equal(t, original.ID(), jobs[0].ID())
		assert.Equal(t, "original-daily", jobs[0].Name())
	})

	t.Run("custom cron revalidation success installs in new location", func(t *testing.T) {
		baseTime := time.Date(2026, time.January, 5, 6, 0, 0, 0, time.UTC)
		fakeClock := clockwork.NewFakeClockAt(baseTime)
		s := newTestScheduler(t, WithClock(fakeClock), WithLocation(time.UTC))
		defer func() { require.NoError(t, s.Shutdown()) }()

		original, err := s.NewJob(
			DailyJob(1, NewAtTimes(NewAtTime(9, 0, 0))),
			NewTask(func() {}),
			WithName("original-daily"),
		)
		require.NoError(t, err)
		s.Start()

		custom := &perJobLocationCron{}
		changeDuringUpdate := func(_ *internalJob, _ time.Time) error {
			return s.ChangeLocation(newYork)
		}

		updated, err := s.Update(
			original.ID(),
			CronJob("0 9 * * *", false),
			NewTask(func() {}),
			WithCronImplementation(custom),
			changeDuringUpdate,
		)
		require.NoError(t, err)
		require.NotNil(t, updated)

		next, err := updated.NextRun()
		require.NoError(t, err)
		expectedNY := time.Date(2026, time.January, 5, 9, 0, 0, 0, newYork)
		assert.Truef(t, expectedNY.Equal(next), "expected %s, got %s", expectedNY, next)
		assert.Equal(t, newYork.String(), next.Location().String())
	})
}

func TestScheduler_ChangeLocation_PreservesCalendarInterval(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	ny, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	at := NewAtTimes(NewAtTime(9, 0, 0))
	start := time.Date(2026, time.January, 5, 6, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name            string
		def             JobDefinition
		change, pending time.Time
	}{
		{"daily", DailyJob(2, at), start.AddDate(0, 0, 1), start.AddDate(0, 0, 2)},
		{"weekly", WeeklyJob(2, NewWeekdays(time.Monday), at), start.AddDate(0, 0, 10), start.AddDate(0, 0, 14)},
		{"monthly", MonthlyJob(2, NewDaysOfTheMonth(5), at), start.AddDate(0, 1, 10), start.AddDate(0, 2, 0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := clockwork.NewFakeClockAt(start)
			s := newTestScheduler(t, WithClock(clock), WithLocation(time.UTC))
			defer func() { require.NoError(t, s.Shutdown()) }()
			// The pending run fits before the stop time in UTC and New York,
			// but not in UTC-9.
			utcRun := tc.pending.Add(3 * time.Hour)
			j, err := s.NewJob(tc.def, NewTask(func() {}), WithStopAt(WithStopDateTime(utcRun.Add(7*time.Hour))))
			require.NoError(t, err)
			s.Start()
			clock.Advance(3 * time.Hour)
			require.Eventually(t, func() bool {
				next, err := j.NextRun()
				return err == nil && next.Equal(utcRun)
			}, time.Second, time.Millisecond)
			clock.Advance(tc.change.Sub(clock.Now()))
			require.NoError(t, s.ChangeLocation(ny))
			next, err := j.NextRun()
			require.NoError(t, err)
			want := time.Date(tc.pending.Year(), tc.pending.Month(), tc.pending.Day(), 9, 0, 0, 0, ny)
			assert.Equal(t, want, next)

			require.NoError(t, s.ChangeLocation(time.FixedZone("UTC-9", -9*60*60)))
			next, err = j.NextRun()
			require.NoError(t, err)
			assert.True(t, next.IsZero())
			require.NoError(t, s.ChangeLocation(ny))
			next, err = j.NextRun()
			require.NoError(t, err)
			assert.Equal(t, want, next)

			require.NoError(t, s.StopJobs())
			require.NoError(t, s.ChangeLocation(time.UTC))
			s.Start()
			next, err = j.NextRun()
			require.NoError(t, err)
			assert.Equal(t, utcRun, next)
		})
	}
}

func TestScheduler_ChangeLocation_PendingDateAlreadyPassed(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	// Saturday, January 31 in UTC is already Sunday, February 1 in Tokyo.
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	require.NoError(t, err)
	at := NewAtTimes(NewAtTime(23, 30, 0))
	for _, tc := range []struct {
		name string
		def  JobDefinition
		want time.Time
	}{
		{"daily", DailyJob(2, at), time.Date(2026, time.February, 2, 23, 30, 0, 0, tokyo)},
		{"weekly", WeeklyJob(2, NewWeekdays(time.Saturday), at), time.Date(2026, time.February, 14, 23, 30, 0, 0, tokyo)},
		{"monthly", MonthlyJob(2, NewDaysOfTheMonth(-1), at), time.Date(2026, time.March, 31, 23, 30, 0, 0, tokyo)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := clockwork.NewFakeClockAt(time.Date(2026, time.January, 31, 23, 0, 0, 0, time.UTC))
			s := newTestScheduler(t, WithClock(clock), WithLocation(time.UTC))
			defer func() { require.NoError(t, s.Shutdown()) }()
			j, err := s.NewJob(tc.def, NewTask(func() {}))
			require.NoError(t, err)
			s.Start()
			require.NoError(t, s.ChangeLocation(tokyo))
			next, err := j.NextRun()
			require.NoError(t, err)
			assert.Equal(t, tc.want, next)
		})
	}
}

func TestScheduler_ChangeLocation_WaitsForCompletion(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	ny, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	for _, limit := range []uint{1, 2} {
		t.Run(fmt.Sprintf("limit=%d", limit), func(t *testing.T) {
			clock := clockwork.NewFakeClockAt(time.Date(2026, time.January, 5, 6, 0, 0, 0, time.UTC))
			s := newTestScheduler(t, WithClock(clock), WithLocation(time.UTC))
			defer func() { require.NoError(t, s.Shutdown()) }()
			started := make(chan struct{}, 2)
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			j, err := s.NewJob(DailyJob(1, NewAtTimes(NewAtTime(9, 0, 0))), NewTask(func() {
				started <- struct{}{}
				<-release
			}), WithIntervalFromCompletion(), WithLimitedRuns(limit))
			require.NoError(t, err)
			s.Start()
			clock.Advance(3 * time.Hour)
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("initial run did not start")
			}
			require.NoError(t, s.ChangeLocation(ny))
			next, err := j.NextRun()
			require.NoError(t, err)
			require.Truef(t, next.IsZero(), "armed timer for %s before completion", next)
			clock.Advance(6 * time.Hour)
			unblock()
			require.Eventually(t, func() bool {
				next, err := j.NextRun()
				if limit == 1 {
					return errors.Is(err, ErrJobNotFound)
				}
				return err == nil && next.Equal(time.Date(2026, time.January, 6, 9, 0, 0, 0, ny))
			}, time.Second, time.Millisecond)
			assert.Empty(t, started)
		})
	}
}

type reentrantCron struct {
	perJobLocationCron

	s Scheduler
}

func (c *reentrantCron) IsValid(spec string, loc *time.Location, now time.Time) error {
	done := make(chan struct{})
	go func() {
		c.s.Jobs()
		close(done)
	}()
	select {
	case <-done:
		return c.perJobLocationCron.IsValid(spec, loc, now)
	case <-time.After(time.Second):
		return errors.New("scheduler blocked during cron validation")
	}
}

func TestScheduler_ChangeLocation_ReentrantCronValidation(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	s := newTestScheduler(t, WithLocation(time.UTC))
	defer func() { require.NoError(t, s.Shutdown()) }()
	loc := time.FixedZone("shifted", 3*60*60)
	custom := &reentrantCron{s: s}
	_, err := s.NewJob(CronJob("0 9 * * *", false), NewTask(func() {}),
		WithCronImplementation(custom),
		func(_ *internalJob, _ time.Time) error { return s.ChangeLocation(loc) })
	require.NoError(t, err)
	assert.Equal(t, loc, custom.location)
	assert.Equal(t, int32(2), custom.isValidCalls.Load())
}
