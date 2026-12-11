package otel

import (
	"context"
	"fmt"

	"github.com/mirairoad/howl-go/core/jobs"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Queues is what WatchJobs needs of a job runtime. *jobs.Hound satisfies it.
type Queues interface {
	Metrics(ctx context.Context) (jobs.Metrics, error)
}

// WatchJobs exports how deep each queue is.
//
//	otel.WatchJobs(boot.Jobs())
//
// Everything about a job that ran is already on its span — howl.job.duration,
// howl.job.wait and howl.job.errors are derived from it — and a job that has
// not run has no span to say so. These are the two numbers for those:
//
//	howl.job.queue.length       jobs waiting or delayed, by queue
//	howl.job.queue.processing   jobs a worker has claimed and not finished
//
// Both are read at collection time and cost two commands a queue each time
// the reader collects — every minute, by default — and nothing per job. A
// runtime whose storage cannot be read is skipped for that collection, not
// reported as empty: zero is a number somebody will alert on.
func WatchJobs(runtimes ...Queues) error {
	if len(runtimes) == 0 {
		return nil
	}
	meter := Meter("github.com/mirairoad/howl-go/otel")
	length, err := meter.Int64ObservableGauge("howl.job.queue.length",
		metric.WithDescription("Jobs waiting or delayed in a queue."))
	if err != nil {
		return fmt.Errorf("otel: %w", err)
	}
	processing, err := meter.Int64ObservableGauge("howl.job.queue.processing",
		metric.WithDescription("Jobs claimed by a worker and not yet finished."))
	if err != nil {
		return fmt.Errorf("otel: %w", err)
	}
	watched := append([]Queues(nil), runtimes...) // the caller's slice is theirs to reuse
	_, err = meter.RegisterCallback(func(ctx context.Context, o metric.Observer) error {
		for _, r := range watched {
			m, err := r.Metrics(ctx)
			if err != nil {
				continue
			}
			for _, q := range m.Queues {
				at := metric.WithAttributes(attribute.String("howl.job.queue", q.Name))
				o.ObserveInt64(length, q.Length, at)
				o.ObserveInt64(processing, q.Processing, at)
			}
		}
		return nil
	}, length, processing)
	if err != nil {
		return fmt.Errorf("otel: %w", err)
	}
	return nil
}
