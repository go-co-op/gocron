package prometheus_test

import (
	"errors"
	"sync"
	"testing"
	"time"

	prommon "github.com/go-co-op/gocron/monitors/prometheus/v2"
	gocron "github.com/go-co-op/gocron/v2"
	"github.com/google/uuid"
	clientprometheus "github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeJob is a minimal gocron.Job for monitor tests.
type fakeJob struct {
	name string
}

func (f fakeJob) ID() uuid.UUID                          { return uuid.Nil }
func (f fakeJob) IsRunning() (bool, error)               { return false, nil }
func (f fakeJob) LastRun() (time.Time, error)            { return time.Time{}, nil }
func (f fakeJob) LastRunCompletedAt() (time.Time, error) { return time.Time{}, nil }
func (f fakeJob) LastRunStartedAt() (time.Time, error)   { return time.Time{}, nil }
func (f fakeJob) Name() string                           { return f.name }
func (f fakeJob) NextRun() (time.Time, error)            { return time.Time{}, nil }
func (f fakeJob) NextRuns(int) ([]time.Time, error)      { return nil, nil }
func (f fakeJob) RunNow() error                          { return nil }
func (f fakeJob) Schedule() gocron.JobSchedule           { return nil }
func (f fakeJob) Tags() []string                         { return nil }

// findMetric returns the metric family member with matching name and
// all provided labels set to the expected values. matchLabels may be
// empty to match any member. It fails the test if no member matches.
func findMetric(t *testing.T, reg *clientprometheus.Registry, name string, matchLabels map[string]string) *dto.Metric {
	t.Helper()

	families, err := reg.Gather()
	require.NoError(t, err)

	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := make(map[string]string, len(metric.GetLabel()))
			for _, pair := range metric.GetLabel() {
				labels[pair.GetName()] = pair.GetValue()
			}
			match := true
			for key, want := range matchLabels {
				if labels[key] != want {
					match = false
					break
				}
			}
			if match {
				return metric
			}
		}
	}

	t.Fatalf("no metric %q matching %v; families: %v", name, matchLabels, families)
	return nil
}

func counterValue(t *testing.T, reg *clientprometheus.Registry, name string, matchLabels map[string]string) float64 {
	t.Helper()
	metric := findMetric(t, reg, name, matchLabels)
	require.NotNil(t, metric.GetCounter(), "metric %q is not a counter", name)
	return metric.GetCounter().GetValue()
}

func gaugeValue(t *testing.T, reg *clientprometheus.Registry, name string, matchLabels map[string]string) float64 {
	t.Helper()
	metric := findMetric(t, reg, name, matchLabels)
	require.NotNil(t, metric.GetGauge(), "metric %q is not a gauge", name)
	return metric.GetGauge().GetValue()
}

func histogramCountAndSum(t *testing.T, reg *clientprometheus.Registry, name string, matchLabels map[string]string) (uint64, float64) {
	t.Helper()
	metric := findMetric(t, reg, name, matchLabels)
	require.NotNil(t, metric.GetHistogram(), "metric %q is not a histogram", name)
	return metric.GetHistogram().GetSampleCount(), metric.GetHistogram().GetSampleSum()
}

func metricFamilyNames(reg *clientprometheus.Registry) map[string]bool {
	families, _ := reg.Gather()
	names := make(map[string]bool, len(families))
	for _, family := range families {
		names[family.GetName()] = true
	}
	return names
}

func TestMonitor_SchedulerLifecycle(t *testing.T) {
	reg := clientprometheus.NewRegistry()
	m := prommon.New(reg)

	assert.Equal(t, float64(0), gaugeValue(t, reg, "gocron_scheduler_running", nil))

	m.SchedulerStarted()
	assert.Equal(t, float64(1), counterValue(t, reg, "gocron_scheduler_started_total", nil))
	assert.Equal(t, float64(1), gaugeValue(t, reg, "gocron_scheduler_running", nil))

	m.SchedulerStopped()
	assert.Equal(t, float64(1), counterValue(t, reg, "gocron_scheduler_stopped_total", nil))
	assert.Equal(t, float64(0), gaugeValue(t, reg, "gocron_scheduler_running", nil))

	m.SchedulerStarted()
	m.SchedulerStopped()
	m.SchedulerShutdown()
	assert.Equal(t, float64(2), counterValue(t, reg, "gocron_scheduler_started_total", nil))
	assert.Equal(t, float64(1), counterValue(t, reg, "gocron_scheduler_shutdowns_total", nil))
	assert.Equal(t, float64(0), gaugeValue(t, reg, "gocron_scheduler_running", nil))
}

func TestMonitor_JobRegistration(t *testing.T) {
	reg := clientprometheus.NewRegistry()
	m := prommon.New(reg)

	job := fakeJob{name: "cleanup"}

	m.JobRegistered(job)
	assert.Equal(t, float64(1), counterValue(t, reg, "gocron_jobs_registered_total", map[string]string{"job": "cleanup"}))

	m.JobUnregistered(job)
	assert.Equal(t, float64(1), counterValue(t, reg, "gocron_jobs_unregistered_total", map[string]string{"job": "cleanup"}))
}

func TestMonitor_JobRegisteredInitializesPerJobMetrics(t *testing.T) {
	reg := clientprometheus.NewRegistry()
	m := prommon.New(reg)

	job := fakeJob{name: "fresh"}
	m.JobRegistered(job)

	labels := map[string]string{"job": "fresh"}

	// every per-job series exists; all are zero except jobs_registered_total
	assert.Equal(t, float64(1), counterValue(t, reg, "gocron_jobs_registered_total", labels))

	for _, name := range []string{
		"gocron_jobs_unregistered_total",
		"gocron_job_starts_total",
		"gocron_job_running_events_total",
		"gocron_job_completed_total",
		"gocron_job_failed_total",
	} {
		assert.Equal(t, float64(0), counterValue(t, reg, name, labels), name)
	}

	assert.Equal(t, float64(0), gaugeValue(t, reg, "gocron_jobs_running", labels))

	for _, name := range []string{
		"gocron_job_execution_seconds",
		"gocron_job_scheduling_delay_seconds",
	} {
		count, sum := histogramCountAndSum(t, reg, name, labels)
		assert.Zero(t, count, name)
		assert.Zero(t, sum, name)
	}
}

func TestMonitor_ConcurrencyLimitSeriesInitialized(t *testing.T) {
	reg := clientprometheus.NewRegistry()
	prommon.New(reg)

	assert.Equal(t, float64(0), counterValue(t, reg, "gocron_concurrency_limit_reached_total", map[string]string{"limit_type": "singleton"}))
	assert.Equal(t, float64(0), counterValue(t, reg, "gocron_concurrency_limit_reached_total", map[string]string{"limit_type": "limit"}))
}

func TestMonitor_JobRunOutcomes(t *testing.T) {
	tests := []struct {
		name         string
		jobName      string
		finish       func(m *prommon.Monitor, job gocron.Job, err error)
		wantCounter  string
		wantFailed   float64
		wantComplete float64
	}{
		{
			name:    "successful run",
			jobName: "report",
			finish: func(m *prommon.Monitor, job gocron.Job, _ error) {
				m.JobCompleted(job)
			},
			wantCounter:  "gocron_job_completed_total",
			wantComplete: 1,
		},
		{
			name:    "failed run",
			jobName: "report",
			finish: func(m *prommon.Monitor, job gocron.Job, err error) {
				m.JobFailed(job, err)
			},
			wantCounter: "gocron_job_failed_total",
			wantFailed:  1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := clientprometheus.NewRegistry()
			m := prommon.New(reg)
			job := fakeJob{name: tt.jobName}
			labels := map[string]string{"job": tt.jobName}

			m.JobStarted(job)
			assert.Equal(t, float64(1), counterValue(t, reg, "gocron_job_starts_total", labels))
			assert.Equal(t, float64(1), gaugeValue(t, reg, "gocron_jobs_running", labels))

			m.JobRunning(job)
			assert.Equal(t, float64(1), counterValue(t, reg, "gocron_job_running_events_total", labels))

			tt.finish(m, job, errors.New("some error"))
			assert.Equal(t, float64(1), counterValue(t, reg, tt.wantCounter, labels))
			assert.Equal(t, float64(0), gaugeValue(t, reg, "gocron_jobs_running", labels))

			// the supplied error must not leak into any labels
			for _, family := range mustGather(t, reg) {
				for _, metric := range family.GetMetric() {
					for _, pair := range metric.GetLabel() {
						assert.NotEqual(t, "some error", pair.GetValue())
						assert.NotContains(t, []string{"error", "err", "message"}, pair.GetName())
					}
				}
			}
		})
	}
}

func mustGather(t *testing.T, reg *clientprometheus.Registry) []*dto.MetricFamily {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	return families
}

func TestMonitor_JobExecutionTime(t *testing.T) {
	tests := []struct {
		name     string
		duration time.Duration
		wantSum  float64
	}{
		{"positive duration", 2500 * time.Millisecond, 2.5},
		{"zero duration", 0, 0},
		{"negative duration clamped", -time.Second, 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := clientprometheus.NewRegistry()
			m := prommon.New(reg)
			job := fakeJob{name: "timed"}
			labels := map[string]string{"job": "timed"}

			m.JobExecutionTime(job, tt.duration)

			count, sum := histogramCountAndSum(t, reg, "gocron_job_execution_seconds", labels)
			assert.Equal(t, uint64(1), count)
			assert.InDelta(t, tt.wantSum, sum, 1e-9)
		})
	}
}

func TestMonitor_JobSchedulingDelay(t *testing.T) {
	scheduled := time.Date(2024, time.January, 1, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name      string
		actual    time.Time
		wantCount uint64
		wantSum   float64
	}{
		{"positive delay", scheduled.Add(3 * time.Second), 1, 3},
		{"on time", scheduled, 0, 0},
		{"early start", scheduled.Add(-time.Second), 0, 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := clientprometheus.NewRegistry()
			m := prommon.New(reg)
			job := fakeJob{name: "punctual"}
			labels := map[string]string{"job": "punctual"}

			m.JobSchedulingDelay(job, scheduled, tt.actual)

			names := metricFamilyNames(reg)
			if !names["gocron_job_scheduling_delay_seconds"] {
				assert.Zero(t, tt.wantCount)
				return
			}

			count, sum := histogramCountAndSum(t, reg, "gocron_job_scheduling_delay_seconds", labels)
			assert.Equal(t, tt.wantCount, count)
			assert.InDelta(t, tt.wantSum, sum, 1e-9)
		})
	}
}

func TestMonitor_ConcurrencyLimitReached(t *testing.T) {
	tests := []struct {
		name      string
		limitType string
	}{
		{"singleton", "singleton"},
		{"limit", "limit"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := clientprometheus.NewRegistry()
			m := prommon.New(reg)

			m.ConcurrencyLimitReached(tt.limitType, fakeJob{name: "job"})
			m.ConcurrencyLimitReached(tt.limitType, fakeJob{name: "job"})

			value := counterValue(t, reg, "gocron_concurrency_limit_reached_total", map[string]string{"limit_type": tt.limitType})
			assert.Equal(t, float64(2), value)
		})
	}
}

func TestMonitor_NilJobAndEmptyName(t *testing.T) {
	reg := clientprometheus.NewRegistry()
	m := prommon.New(reg)

	// none of these may panic
	m.JobRegistered(nil)
	m.JobUnregistered(nil)
	m.JobStarted(nil)
	m.JobRunning(nil)
	m.JobCompleted(nil)
	m.JobStarted(nil)
	m.JobFailed(nil, errors.New("x"))
	m.JobExecutionTime(nil, time.Second)
	m.JobSchedulingDelay(nil, time.Now(), time.Now())
	m.ConcurrencyLimitReached("singleton", nil)

	// started/failed for a nil job balance out on the "" series
	assert.Equal(t, float64(0), gaugeValue(t, reg, "gocron_jobs_running", map[string]string{"job": ""}))
}

func TestMonitor_ConcurrentAccess(t *testing.T) {
	reg := clientprometheus.NewRegistry()
	m := prommon.New(reg)
	job := fakeJob{name: "parallel"}

	var wg sync.WaitGroup
	for i := range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m.JobStarted(job)
			m.JobRunning(job)
			if i%2 == 0 {
				m.JobCompleted(job)
			} else {
				m.JobFailed(job, errors.New("x"))
			}
			m.JobExecutionTime(job, time.Millisecond)
		}()
	}
	wg.Wait()

	labels := map[string]string{"job": "parallel"}
	assert.Equal(t, float64(50), counterValue(t, reg, "gocron_job_starts_total", labels))
	assert.Equal(t, float64(25), counterValue(t, reg, "gocron_job_completed_total", labels))
	assert.Equal(t, float64(25), counterValue(t, reg, "gocron_job_failed_total", labels))
	assert.Equal(t, float64(0), gaugeValue(t, reg, "gocron_jobs_running", labels))
}

func TestMonitor_IntegrationWithScheduler(t *testing.T) {
	reg := clientprometheus.NewRegistry()
	m := prommon.New(reg)

	s, err := gocron.NewScheduler(gocron.WithSchedulerMonitor(m))
	require.NoError(t, err)

	jobName := "integration"
	_, err = s.NewJob(
		gocron.DurationJob(time.Hour),
		gocron.NewTask(func() {}),
		gocron.WithName(jobName),
		gocron.WithStartAt(gocron.WithStartImmediately()),
		gocron.WithLimitedRuns(1),
	)
	require.NoError(t, err)

	s.Start()
	require.Eventually(t, func() bool {
		return counterValueOrZero(reg, "gocron_job_completed_total", map[string]string{"job": jobName}) == 1
	}, time.Second, time.Millisecond)

	require.NoError(t, s.Shutdown())

	labels := map[string]string{"job": jobName}
	assert.Equal(t, float64(1), counterValue(t, reg, "gocron_job_starts_total", labels))
	assert.Equal(t, float64(1), counterValue(t, reg, "gocron_job_running_events_total", labels))
	assert.Equal(t, float64(1), counterValue(t, reg, "gocron_job_completed_total", labels))
	assert.Equal(t, float64(0), gaugeValue(t, reg, "gocron_jobs_running", labels))
	assert.Equal(t, float64(1), counterValue(t, reg, "gocron_jobs_registered_total", labels))
	assert.Equal(t, float64(1), counterValue(t, reg, "gocron_scheduler_started_total", nil))
}

func counterValueOrZero(reg *clientprometheus.Registry, name string, matchLabels map[string]string) float64 {
	families, err := reg.Gather()
	if err != nil {
		return 0
	}
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := make(map[string]string, len(metric.GetLabel()))
			for _, pair := range metric.GetLabel() {
				labels[pair.GetName()] = pair.GetValue()
			}
			match := true
			for key, want := range matchLabels {
				if labels[key] != want {
					match = false
					break
				}
			}
			if match && metric.GetCounter() != nil {
				return metric.GetCounter().GetValue()
			}
		}
	}
	return 0
}
