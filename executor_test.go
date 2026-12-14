package gocron

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"
)

type observedDoneContext struct {
	context.Context

	observed chan struct{}
	once     sync.Once
}

func (c *observedDoneContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.observed) })
	return c.Context.Done()
}

func TestExecutor_LimitModeRunnerCancellation(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	tests := []struct {
		name           string
		cancelExecutor bool
		cancelJob      bool
	}{
		{"job cancellation", false, true},
		{"executor cancellation", true, false},
		{"normal rescheduling", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			jobCtx, cancelJob := context.WithCancel(context.Background())
			defer cancelJob()
			observed := make(chan struct{})
			j := internalJob{
				id:            uuid.New(),
				ctx:           &observedDoneContext{Context: jobCtx, observed: observed},
				singletonMode: true,
			}
			in := make(chan jobIn)
			limiter := make(chan struct{}, 1)
			limiter <- struct{}{}
			e := executor{
				ctx:                    ctx,
				clock:                  clockwork.NewRealClock(),
				logger:                 noOpLogger{},
				jobOutRequest:          make(chan *jobOutRequest),
				jobsOutForRescheduling: make(chan uuid.UUID),
				jobUpdateNextRuns:      make(chan uuid.UUID, 1),
				jobsOutCompleted:       make(chan jobOutCompleted, 1),
				jobTimingUpdateCh:      make(chan jobTimingUpdate, 2),
				limitMode: &limitModeConfig{
					singletonJobs: map[uuid.UUID]struct{}{j.id: {}},
				},
			}
			wg := &waitGroupWithMutex{}
			wg.Add(1)
			exited := make(chan struct{})
			go func() {
				e.limitModeRunner("test", in, wg, LimitModeReschedule, limiter)
				close(exited)
			}()
			defer func() {
				cancel()
				<-exited
			}()

			in <- jobIn{id: j.id, shouldSendOut: true}
			request := <-e.jobOutRequest
			request.outChan <- j
			// Wait until the duplicate singleton reaches the rescheduling select.
			<-observed
			if tt.cancelExecutor {
				cancel()
			} else {
				if tt.cancelJob {
					cancelJob()
				} else {
					require.Equal(t, j.id, <-e.jobsOutForRescheduling)
				}
				next := internalJob{id: uuid.New(), ctx: context.Background()}
				ran := make(chan struct{})
				next.function = func() { close(ran) }
				select {
				case in <- jobIn{id: next.id}:
				case <-exited:
					t.Fatal("canceling one job retired the shared runner")
				case <-time.After(time.Second):
					t.Fatal("runner did not accept another job")
				}
				require.Empty(t, limiter, "skipped job retained its limiter slot")
				limiter <- struct{}{}
				request = <-e.jobOutRequest
				request.outChan <- next
				select {
				case <-ran:
				case <-time.After(time.Second):
					t.Fatal("runner did not execute another job")
				}
				cancel()
			}
			<-exited
			waited := make(chan struct{})
			go func() {
				wg.Wait()
				close(waited)
			}()
			select {
			case <-waited:
			case <-time.After(time.Second):
				t.Fatal("runner exited without completing its wait group")
			}
			require.Empty(t, limiter, "runner exited without releasing its limiter slot")
		})
	}
}

type singletonStartLogger struct {
	noOpLogger

	starts atomic.Int32
}

func (l *singletonStartLogger) Debug(msg string, _ ...any) {
	if msg == "gocron: singletonModeRunner starting" {
		l.starts.Add(1)
	}
}

func TestExecutor_SingletonRunnerConcurrentInit(t *testing.T) {
	defer verifyNoGoroutineLeaks(t)

	tests := []struct {
		name      string
		limitMode LimitMode
	}{
		{"reschedule", LimitModeReschedule},
		{"wait", LimitModeWait},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			const (
				rounds     = 10
				dispatches = 16
			)

			for range rounds {
				runSingletonConcurrentInitRound(t, tt.limitMode, dispatches)
			}
		})
	}
}

func runSingletonConcurrentInitRound(t *testing.T, limitMode LimitMode, dispatches int) {
	t.Helper()

	jobCtx, cancelJob := context.WithCancel(context.Background())
	defer cancelJob()

	var (
		inFlight    atomic.Int32
		maxInFlight atomic.Int32
		runs        atomic.Int32
	)
	entered := make(chan struct{}, dispatches)
	release := make(chan struct{})
	finished := make(chan struct{}, dispatches)
	logger := &singletonStartLogger{}

	j := internalJob{
		id:                 uuid.New(),
		ctx:                jobCtx,
		singletonMode:      true,
		singletonLimitMode: limitMode,
		function: func() {
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			runs.Add(1)
			entered <- struct{}{}
			<-release
			inFlight.Add(-1)
			finished <- struct{}{}
		},
	}

	e := executor{
		clock:                  clockwork.NewRealClock(),
		logger:                 logger,
		jobsIn:                 make(chan jobIn, dispatches),
		jobsOutForRescheduling: make(chan uuid.UUID, dispatches),
		jobsOutCompleted:       make(chan jobOutCompleted, dispatches),
		jobOutRequest:          make(chan *jobOutRequest),
		jobUpdateNextRuns:      make(chan uuid.UUID, dispatches),
		jobTimingUpdateCh:      make(chan jobTimingUpdate, dispatches*2),
		stopCh:                 make(chan struct{}, 1),
		stopTimeout:            5 * time.Second,
		done:                   make(chan error, 1),
	}

	responderDone := make(chan struct{})
	stopResponder := make(chan struct{})
	go func() {
		defer close(responderDone)
		// Hold the initial dispatch requests until all goroutines are queued,
		// then release them together so they race into singleton runner init.
		initial := make([]*jobOutRequest, 0, dispatches)
		for len(initial) < dispatches {
			select {
			case req := <-e.jobOutRequest:
				initial = append(initial, req)
			case <-stopResponder:
				return
			}
		}
		var sendWg sync.WaitGroup
		unblock := make(chan struct{})
		for _, req := range initial {
			sendWg.Add(1)
			go func(req *jobOutRequest) {
				defer sendWg.Done()
				<-unblock
				select {
				case req.outChan <- j:
				case <-stopResponder:
				}
			}(req)
		}
		close(unblock)
		defer sendWg.Wait()

		for {
			select {
			case req := <-e.jobOutRequest:
				select {
				case req.outChan <- j:
				case <-stopResponder:
					return
				}
			case <-stopResponder:
				return
			}
		}
	}()

	go e.start()
	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			select {
			case <-release:
			default:
				close(release)
			}
			e.stopCh <- struct{}{}
			require.NoError(t, <-e.done)
			close(stopResponder)
			<-responderDone
		})
	}
	defer stop()

	for range dispatches {
		e.jobsIn <- jobIn{id: j.id, shouldSendOut: true}
	}

	for range dispatches {
		select {
		case <-e.jobsOutForRescheduling:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for dispatches to be processed")
		}
	}

	if limitMode == LimitModeReschedule {
		enteredCount := 0
		skippedCount := 0
		for enteredCount+skippedCount < dispatches {
			select {
			case <-entered:
				enteredCount++
			case <-e.jobUpdateNextRuns:
				skippedCount++
			case <-time.After(5 * time.Second):
				t.Fatalf("timed out waiting for reschedule outcomes (entered=%d skipped=%d)", enteredCount, skippedCount)
			}
		}
		close(release)
		for range enteredCount {
			select {
			case <-finished:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for job run to finish")
			}
		}
		stop()
		require.Equal(t, int32(1), maxInFlight.Load(), "singleton job ran concurrently")
		require.Equal(t, 1, enteredCount, "expected only one run in reschedule mode")
		require.Equal(t, dispatches-1, skippedCount, "expected remaining dispatches to be rescheduled")
		require.Equal(t, int32(1), logger.starts.Load(), "expected a single singleton runner goroutine")
		return
	}

	// Wait for the first run to enter before releasing so any duplicate
	// runner would also enter concurrently.
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first wait-mode run to enter")
	}
	select {
	case <-entered:
		close(release)
		t.Fatal("singleton job ran concurrently in wait mode")
	case <-time.After(5 * time.Millisecond):
	}
	close(release)
	for range dispatches {
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for queued wait-mode runs to finish")
		}
	}
	stop()
	require.Equal(t, int32(1), maxInFlight.Load(), "singleton job ran concurrently")
	require.Equal(t, int32(dispatches), runs.Load(), "expected all queued runs to execute")
	require.Equal(t, int32(1), logger.starts.Load(), "expected a single singleton runner goroutine")
}
