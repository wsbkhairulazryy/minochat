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

	"github.com/wsbkhairulazryy/minochat/internal/platform/mail"
	"github.com/wsbkhairulazryy/minochat/internal/store"
)

// Client is the River client type used across the app.
type Client = river.Client[pgx.Tx]

// Deps are what the workers need.
type Deps struct {
	Log     *slog.Logger
	Mailer  mail.Sender
	Queries store.Querier
}

// NewClient builds a River client. With work set it also processes jobs;
// otherwise it only adds them (the web server in production).
func NewClient(pool *pgxpool.Pool, deps Deps, work bool) (*Client, error) {
	workers := river.NewWorkers()
	river.AddWorker(workers, &HeartbeatWorker{Log: deps.Log})
	river.AddWorker(workers, &SendEmailWorker{Mailer: deps.Mailer, Log: deps.Log})
	river.AddWorker(workers, &CleanupSessionsWorker{Queries: deps.Queries, Log: deps.Log})

	cfg := &river.Config{Logger: deps.Log, Workers: workers}
	if work {
		cfg.Queues = map[string]river.QueueConfig{
			river.QueueDefault: {MaxWorkers: 20},
		}
		cfg.PeriodicJobs = []*river.PeriodicJob{
			river.NewPeriodicJob(
				river.PeriodicInterval(5*time.Minute),
				func() (river.JobArgs, *river.InsertOpts) { return HeartbeatArgs{}, nil },
				&river.PeriodicJobOpts{RunOnStart: true},
			),
			river.NewPeriodicJob(
				river.PeriodicInterval(24*time.Hour),
				func() (river.JobArgs, *river.InsertOpts) { return CleanupSessionsArgs{}, nil },
				&river.PeriodicJobOpts{RunOnStart: true},
			),
		}
	}
	return river.NewClient(riverpgxv5.New(pool), cfg)
}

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
	w.Log.Debug("heartbeat job ran", "job_id", job.ID)
	return nil
}

// SendEmailArgs is one email waiting to be sent.
type SendEmailArgs struct {
	Message mail.Message `json:"message"`
}

// Kind names the job in the queue.
func (SendEmailArgs) Kind() string { return "send_email" }

// InsertOpts limits retries; River backs off exponentially between them.
func (SendEmailArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{MaxAttempts: 10}
}

// SendEmailWorker sends queued email.
type SendEmailWorker struct {
	river.WorkerDefaults[SendEmailArgs]
	Mailer mail.Sender
	Log    *slog.Logger
}

// Work sends the email. An error makes River retry with backoff.
func (w *SendEmailWorker) Work(_ context.Context, job *river.Job[SendEmailArgs]) error {
	if err := w.Mailer.Send(job.Args.Message); err != nil {
		return err
	}
	w.Log.Info("email sent", "job_id", job.ID, "subject", job.Args.Message.Subject)
	return nil
}

// Outbox queues email inside the caller's database transaction, so an
// email is sent only if the change that triggered it is saved.
type Outbox struct {
	Client *Client
}

// Enqueue adds an email to the queue as part of tx.
func (o Outbox) Enqueue(ctx context.Context, tx pgx.Tx, m mail.Message) error {
	if err := m.Validate(); err != nil {
		return err
	}
	_, err := o.Client.InsertTx(ctx, tx, SendEmailArgs{Message: m}, nil)
	return err
}

// CleanupSessionsArgs removes login records more than 30 days past expiry.
type CleanupSessionsArgs struct{}

// Kind names the job in the queue.
func (CleanupSessionsArgs) Kind() string { return "cleanup_sessions" }

// CleanupSessionsWorker runs the cleanup.
type CleanupSessionsWorker struct {
	river.WorkerDefaults[CleanupSessionsArgs]
	Queries store.Querier
	Log     *slog.Logger
}

// Work deletes the old rows.
func (w *CleanupSessionsWorker) Work(ctx context.Context, _ *river.Job[CleanupSessionsArgs]) error {
	n, err := w.Queries.DeleteOldUserSessions(ctx)
	if err != nil {
		return err
	}
	if n > 0 {
		w.Log.Info("old login records removed", "count", n)
	}
	return nil
}
