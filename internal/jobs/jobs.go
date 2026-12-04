// Package jobs sets up the background job queue (River, stored in PostgreSQL).
//
// Later phases add workers here: AI replies, outgoing WhatsApp messages,
// knowledge-base embeddings and SLA timers.
package jobs

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
)

// HeartbeatArgs is a periodic job that proves the worker is processing jobs.
type HeartbeatArgs struct{}

// Kind names the job in the queue.
func (HeartbeatArgs) Kind() string { return "heartbeat" }

// HeartbeatWorker logs once per run.
type HeartbeatWorker struct {
	river.WorkerDefaults[HeartbeatArgs]
	Log *slog.Logger
}

// Work runs the job.
func (w *HeartbeatWorker) Work(_ context.Context, job *river.Job[HeartbeatArgs]) error {
	w.Log.Info("heartbeat job ran", "job_id", job.ID)
	return nil
}

// NewWorkerClient builds a River client that processes jobs.
func NewWorkerClient(pool *pgxpool.Pool, log *slog.Logger) (*river.Client[pgx.Tx], error) {
	workers := river.NewWorkers()
	river.AddWorker(workers, &HeartbeatWorker{Log: log})

	return river.NewClient(riverpgxv5.New(pool), &river.Config{
		Logger: log,
		Queues: map[string]river.QueueConfig{
			river.QueueDefault: {MaxWorkers: 20},
		},
		Workers: workers,
		PeriodicJobs: []*river.PeriodicJob{
			river.NewPeriodicJob(
				river.PeriodicInterval(5*time.Minute),
				func() (river.JobArgs, *river.InsertOpts) { return HeartbeatArgs{}, nil },
				&river.PeriodicJobOpts{RunOnStart: true},
			),
		},
	})
}
