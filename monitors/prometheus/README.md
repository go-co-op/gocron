# gocron Prometheus monitor

A [Prometheus](https://prometheus.io) `client_golang` implementation of
[gocron](https://github.com/go-co-op/gocron)'s `SchedulerMonitor`
interface. It exports scheduler lifecycle, job execution, scheduling
delay, and concurrency-limit metrics.

## Install

```sh
go get github.com/go-co-op/gocron/monitors/prometheus/v2
```

## Usage

```go
package main

import (
    "net/http"
    "time"

    gocron "github.com/go-co-op/gocron/v2"
    prommon "github.com/go-co-op/gocron/monitors/prometheus/v2"
    "github.com/prometheus/client_golang/prometheus"
    "github.com/prometheus/client_golang/prometheus/promhttp"
)

func main() {
    reg := prometheus.NewRegistry()
    monitor := prommon.New(reg)

    s, err := gocron.NewScheduler(
        gocron.WithSchedulerMonitor(monitor),
    )
    if err != nil {
        panic(err)
    }

    _, err = s.NewJob(
        gocron.DurationJob(time.Second),
        gocron.NewTask(func() { /* do work */ }),
        gocron.WithName("example"),
    )
    if err != nil {
        panic(err)
    }

    s.Start()
    defer func() { _ = s.Shutdown() }()

    http.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
    _ = http.ListenAndServe(":2112", nil)
}
```

Pass `nil` to `New` to register with `prometheus.DefaultRegisterer`.
Registration panics (via `MustRegister`) if any of the metric names are
already registered on the registry; use a dedicated registry, or share a
single `Monitor`. One `Monitor` per scheduler (with its own registry) is
the cleanest setup. **Do not share one `Monitor` across scheduler
instances if you rely on `gocron_scheduler_running`.** Shared per-job
and scheduler-lifecycle series are aggregated across emitters; but
`gocron_scheduler_running` reports whether *this* scheduler is running,
and `SchedulerMonitor` events don't identify which scheduler emitted
them.

## Metrics

All metrics are in the `gocron` namespace. The `job` label is the job's
registered name (or, when unset, the default function name).

### Scheduler

| Metric | Type | Notes |
|---|---|---|
| `gocron_scheduler_started_total` | counter | `SchedulerStarted` calls |
| `gocron_scheduler_stopped_total` | counter | scheduler main loop stopped |
| `gocron_scheduler_shutdowns_total` | counter | successful shutdowns |
| `gocron_scheduler_running` | gauge | 1 while running, 0 otherwise; per-monitor, not an aggregate across schedulers |

### Jobs

| Metric | Type | Notes |
|---|---|---|
| `gocron_jobs_registered_total{job}` | counter | jobs registered |
| `gocron_jobs_unregistered_total{job}` | counter | jobs removed |
| `gocron_job_starts_total{job}` | counter | runs started |
| `gocron_job_running_events_total{job}` | counter | `JobRunning` notifications; a run that failed `BeforeJobRunsSkipIfBeforeFuncErrors` starts but never reaches this |
| `gocron_job_completed_total{job}` | counter | runs completed successfully |
| `gocron_job_failed_total{job}` | counter | runs failed (task error or recovered panic; note gocron does not emit `JobFailed` for distributed-lock acquisition failures) |
| `gocron_jobs_running{job}` | gauge | runs currently in progress; inc on `JobStarted`, dec on `JobCompleted` / `JobFailed` |
| `gocron_job_execution_seconds{job}` | histogram | duration of completed runs (success or failure); negative durations clamped to 0 |
| `gocron_job_scheduling_delay_seconds{job}` | histogram | `actualStart - scheduled`; only positive delays are recorded |
| `gocron_concurrency_limit_reached_total{limit_type}` | counter | runs that could not start immediately; `limit_type` is `singleton` or `limit` |

### Derived (query-time)

- Error rate: `rate(gocron_job_failed_total[5m]) / (rate(gocron_job_completed_total[5m]) + rate(gocron_job_failed_total[5m]))`
- Average execution time: `rate(gocron_job_execution_seconds_sum[5m]) / rate(gocron_job_execution_seconds_count[5m])`
- Active jobs: `gocron_jobs_registered_total - gocron_jobs_unregistered_total` (per `job`)
- Currently running: `gocron_jobs_running`. `gocron_job_starts_total - (gocron_job_completed_total + gocron_job_failed_total)` measures *in-progress* runs too, but `gocron_jobs_running` is simpler; **`JobStarted` fires when a run starts, not when it is queued, so this cannot measure backlog.**
- Queue depth (runs waiting for a slot in `WithLimitConcurrentJobs(..., LimitModeWait)`): not exposed by `SchedulerMonitor`; poll `Scheduler.JobsWaitingInQueue()` separately.

## Cardinality note

The `job` label comes from `Job.Name()`. Applications that register
jobs with per-instance unique names can produce unbounded series. Bound
or strip this label (e.g. with `metric_relabel_configs`) in that case.
Error values are never used as label values.

## Development

```sh
go test -race ./...
```

The module can be tested against a local gocron checkout with
`go mod edit -replace github.com/go-co-op/gocron/v2=../..`.