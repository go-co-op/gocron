// Package prometheus provides a gocron.SchedulerMonitor implementation
// that exports scheduler and job metrics to Prometheus.
package prometheus

import (
	"time"

	gocron "github.com/go-co-op/gocron/v2"
	"github.com/prometheus/client_golang/prometheus"
)

// Compile-time check that Monitor implements gocron.SchedulerMonitor.
var _ gocron.SchedulerMonitor = (*Monitor)(nil)

// Monitor is a gocron.SchedulerMonitor that records scheduler and job
// lifecycle events as Prometheus metrics.
//
// Metrics emitted (namespace "gocron"):
//
//   - gocron_scheduler_started_total / gocron_scheduler_stopped_total /
//     gocron_scheduler_shutdowns_total (counters)
//   - gocron_scheduler_running (gauge; 1 while this scheduler is
//     running, 0 otherwise; per-Monitor, not an aggregate across
//     schedulers)
//   - gocron_jobs_registered_total{job} / gocron_jobs_unregistered_total{job}
//   - gocron_job_starts_total{job} / gocron_job_running_events_total{job} /
//     gocron_job_completed_total{job} / gocron_job_failed_total{job} (counters)
//   - gocron_jobs_running{job} (gauge; inc on JobStarted, dec on
//     JobCompleted / JobFailed)
//   - gocron_job_execution_seconds{job} (histogram; per completed run)
//   - gocron_job_scheduling_delay_seconds{job} (histogram; only positive
//     delays are recorded)
//   - gocron_concurrency_limit_reached_total{limit_type} (counter;
//     limit_type is "singleton" or "limit")
//
// Label cardinality: job is the job's registered name (or, when unset,
// the default function name); scheduler registrations using per-instance
// unique names can produce unbounded series - bound or omit the job
// label in that case. Error values are never used as labels.
//
// All methods are safe for concurrent use; Prometheus collectors are
// concurrency-safe and no mutable state outside them is kept.
type Monitor struct {
	schedulerStarted   prometheus.Counter
	schedulerStopped   prometheus.Counter
	schedulerShutdown  prometheus.Counter
	schedulerRunning   prometheus.Gauge
	jobsRegistered     *prometheus.CounterVec
	jobsUnregistered   *prometheus.CounterVec
	jobStarts          *prometheus.CounterVec
	jobRunningEvents   *prometheus.CounterVec
	jobCompleted       *prometheus.CounterVec
	jobFailed          *prometheus.CounterVec
	jobsRunning        *prometheus.GaugeVec
	jobExecutionTime   *prometheus.HistogramVec
	jobSchedulingDelay *prometheus.HistogramVec
	concurrencyLimit   *prometheus.CounterVec
}

// New creates a Monitor and registers its collectors with reg. A nil
// reg registers with prometheus.DefaultRegisterer.
//
// New panics if any collector cannot be registered (for example,
// because a collector with the same metric name is already registered
// on reg). Use a dedicated prometheus.Registry to isolate scrape
// endpoints. Register at most one Monitor per registry. Share one
// Monitor across schedulers only if aggregate metrics are acceptable;
// scheduler_running is per-monitor and cannot identify which scheduler
// emitted an event.
func New(reg prometheus.Registerer) *Monitor {
	if reg == nil {
		reg = prometheus.DefaultRegisterer
	}

	const namespace = "gocron"

	jobLabel := []string{"job"}

	m := &Monitor{
		schedulerStarted: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "scheduler_started_total",
			Help:      "Number of times the scheduler has been started.",
		}),
		schedulerStopped: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "scheduler_stopped_total",
			Help:      "Number of times the scheduler's main loop has stopped.",
		}),
		schedulerShutdown: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "scheduler_shutdowns_total",
			Help:      "Number of successful scheduler shutdowns.",
		}),
		schedulerRunning: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "scheduler_running",
			Help:      "Whether this scheduler is currently running (1) or not (0). Per-monitor; not an aggregate across schedulers.",
		}),
		jobsRegistered: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "jobs_registered_total",
			Help:      "Number of jobs registered, by job name.",
		}, jobLabel),
		jobsUnregistered: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "jobs_unregistered_total",
			Help:      "Number of jobs unregistered, by job name.",
		}, jobLabel),
		jobStarts: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "job_starts_total",
			Help:      "Number of job runs started, by job name.",
		}, jobLabel),
		jobRunningEvents: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "job_running_events_total",
			Help:      "Number of job runs about to execute, by job name.",
		}, jobLabel),
		jobCompleted: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "job_completed_total",
			Help:      "Number of job runs completed successfully, by job name.",
		}, jobLabel),
		jobFailed: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "job_failed_total",
			Help:      "Number of job runs failed, by job name.",
		}, jobLabel),
		jobsRunning: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "jobs_running",
			Help:      "Number of runs currently in progress, by job name.",
		}, jobLabel),
		jobExecutionTime: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "job_execution_seconds",
			Help:      "Duration of completed job runs in seconds, by job name.",
			Buckets:   prometheus.DefBuckets,
		}, jobLabel),
		jobSchedulingDelay: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "job_scheduling_delay_seconds",
			Help:      "Delay in seconds between scheduled and actual start time, by job name. Only positive delays are recorded.",
			Buckets:   prometheus.DefBuckets,
		}, jobLabel),
		concurrencyLimit: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "concurrency_limit_reached_total",
			Help:      "Number of runs that could not start immediately due to concurrency limits, by limit type.",
		}, []string{"limit_type"}),
	}

	for _, collector := range []prometheus.Collector{
		m.schedulerStarted,
		m.schedulerStopped,
		m.schedulerShutdown,
		m.schedulerRunning,
		m.jobsRegistered,
		m.jobsUnregistered,
		m.jobStarts,
		m.jobRunningEvents,
		m.jobCompleted,
		m.jobFailed,
		m.jobsRunning,
		m.jobExecutionTime,
		m.jobSchedulingDelay,
		m.concurrencyLimit,
	} {
		reg.MustRegister(collector)
	}

	// create zero-valued series for the concurrency limit types gocron emits,
	// so queries return series before any limit is hit
	m.concurrencyLimit.WithLabelValues("singleton")
	m.concurrencyLimit.WithLabelValues("limit")

	return m
}

func jobName(job gocron.Job) string {
	if job == nil {
		return ""
	}
	return job.Name()
}

// SchedulerStarted implements gocron.SchedulerMonitor.
func (m *Monitor) SchedulerStarted() {
	m.schedulerStarted.Inc()
	m.schedulerRunning.Set(1)
}

// SchedulerStopped implements gocron.SchedulerMonitor.
func (m *Monitor) SchedulerStopped() {
	m.schedulerStopped.Inc()
	m.schedulerRunning.Set(0)
}

// SchedulerShutdown implements gocron.SchedulerMonitor.
func (m *Monitor) SchedulerShutdown() {
	m.schedulerShutdown.Inc()
	m.schedulerRunning.Set(0)
}

// JobRegistered implements gocron.SchedulerMonitor. All per-job metrics
// are created as zero-valued series so queries return series before any
// event has occurred for the job.
func (m *Monitor) JobRegistered(job gocron.Job) {
	name := jobName(job)
	m.jobsRegistered.WithLabelValues(name).Inc()
	m.jobsUnregistered.WithLabelValues(name)
	m.jobStarts.WithLabelValues(name)
	m.jobRunningEvents.WithLabelValues(name)
	m.jobCompleted.WithLabelValues(name)
	m.jobFailed.WithLabelValues(name)
	m.jobsRunning.WithLabelValues(name)
	m.jobExecutionTime.WithLabelValues(name)
	m.jobSchedulingDelay.WithLabelValues(name)
}

// JobUnregistered implements gocron.SchedulerMonitor.
func (m *Monitor) JobUnregistered(job gocron.Job) {
	m.jobsUnregistered.WithLabelValues(jobName(job)).Inc()
}

// JobStarted implements gocron.SchedulerMonitor.
func (m *Monitor) JobStarted(job gocron.Job) {
	name := jobName(job)
	m.jobStarts.WithLabelValues(name).Inc()
	m.jobsRunning.WithLabelValues(name).Inc()
}

// JobRunning implements gocron.SchedulerMonitor.
func (m *Monitor) JobRunning(job gocron.Job) {
	m.jobRunningEvents.WithLabelValues(jobName(job)).Inc()
}

// JobCompleted implements gocron.SchedulerMonitor.
func (m *Monitor) JobCompleted(job gocron.Job) {
	name := jobName(job)
	m.jobCompleted.WithLabelValues(name).Inc()
	m.jobsRunning.WithLabelValues(name).Dec()
}

// JobFailed implements gocron.SchedulerMonitor.
func (m *Monitor) JobFailed(job gocron.Job, _ error) {
	name := jobName(job)
	m.jobFailed.WithLabelValues(name).Inc()
	m.jobsRunning.WithLabelValues(name).Dec()
}

// JobExecutionTime implements gocron.SchedulerMonitor.
func (m *Monitor) JobExecutionTime(job gocron.Job, duration time.Duration) {
	if duration < 0 {
		duration = 0
	}
	m.jobExecutionTime.WithLabelValues(jobName(job)).Observe(duration.Seconds())
}

// JobSchedulingDelay implements gocron.SchedulerMonitor. Only positive
// delays are observed; runs that started on time contribute nothing.
func (m *Monitor) JobSchedulingDelay(job gocron.Job, scheduledTime time.Time, actualStartTime time.Time) {
	if delay := actualStartTime.Sub(scheduledTime); delay > 0 {
		m.jobSchedulingDelay.WithLabelValues(jobName(job)).Observe(delay.Seconds())
	}
}

// ConcurrencyLimitReached implements gocron.SchedulerMonitor.
// limitType is "singleton" or "limit".
func (m *Monitor) ConcurrencyLimitReached(limitType string, _ gocron.Job) {
	m.concurrencyLimit.WithLabelValues(limitType).Inc()
}
