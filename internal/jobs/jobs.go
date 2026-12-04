// Package jobs sets up the background job queue (River, stored in PostgreSQL).
//
// Later phases add workers here: AI replies, outgoing WhatsApp messages,
// knowledge-base embeddings and SLA timers.
package jobs

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"

	"github.com/google/uuid"

	"github.com/wsbkhairulazryy/minochat/internal/conversation"
	"github.com/wsbkhairulazryy/minochat/internal/platform/mail"
	"github.com/wsbkhairulazryy/minochat/internal/store"
	"github.com/wsbkhairulazryy/minochat/internal/whatsapp"
)

// Client is the River client type used across the app.
type Client = river.Client[pgx.Tx]

// Deps are what the workers need.
type Deps struct {
	Log           *slog.Logger
	Mailer        mail.Sender
	Queries       store.Querier
	Conversations *conversation.Service
	// FastPoll checks for new jobs every 50 ms instead of every second (tests).
	FastPoll bool
}

// NewClient builds a River client. With work set it also processes jobs;
// otherwise it only adds them (the web server in production).
func NewClient(pool *pgxpool.Pool, deps Deps, work bool) (*Client, error) {
	workers := river.NewWorkers()
	river.AddWorker(workers, &HeartbeatWorker{Log: deps.Log})
	river.AddWorker(workers, &SendEmailWorker{Mailer: deps.Mailer, Log: deps.Log})
	river.AddWorker(workers, &CleanupSessionsWorker{Queries: deps.Queries, Log: deps.Log})
	river.AddWorker(workers, &WhatsAppWebhookWorker{Conversations: deps.Conversations})
	river.AddWorker(workers, &SendWhatsAppWorker{Conversations: deps.Conversations})
	river.AddWorker(workers, &DownloadMediaWorker{Conversations: deps.Conversations})

	cfg := &river.Config{Logger: deps.Log, Workers: workers}
	if deps.FastPoll {
		cfg.FetchPollInterval = 50 * time.Millisecond
		cfg.FetchCooldown = 10 * time.Millisecond
	}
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

// ---- WhatsApp -------------------------------------------------------------------

// WhatsAppWebhookArgs is one webhook delivery from Meta, kept as it arrived.
type WhatsAppWebhookArgs struct {
	IntegrationID uuid.UUID       `json:"integration_id"`
	Payload       json.RawMessage `json:"payload"`
}

// Kind names the job in the queue.
func (WhatsAppWebhookArgs) Kind() string { return "whatsapp_webhook" }

// WhatsAppWebhookWorker processes webhook deliveries.
type WhatsAppWebhookWorker struct {
	river.WorkerDefaults[WhatsAppWebhookArgs]
	Conversations *conversation.Service
}

// Work processes the delivery.
func (w *WhatsAppWebhookWorker) Work(ctx context.Context, job *river.Job[WhatsAppWebhookArgs]) error {
	return w.Conversations.ProcessWhatsAppWebhook(ctx, job.Args.IntegrationID, job.Args.Payload)
}

// SendWhatsAppArgs is one message to send.
type SendWhatsAppArgs struct {
	OrganizationID uuid.UUID              `json:"organization_id"`
	MessageID      int64                  `json:"message_id"`
	Template       *whatsapp.TemplateSend `json:"template,omitempty"`
}

// Kind names the job in the queue.
func (SendWhatsAppArgs) Kind() string { return "send_whatsapp" }

// InsertOpts gives temporary problems (rate limits, Meta outages) about
// eight minutes of retries before the message is marked failed.
func (SendWhatsAppArgs) InsertOpts() river.InsertOpts { return river.InsertOpts{MaxAttempts: 8} }

// SendWhatsAppWorker sends messages.
type SendWhatsAppWorker struct {
	river.WorkerDefaults[SendWhatsAppArgs]
	Conversations *conversation.Service
}

// Work sends the message.
func (w *SendWhatsAppWorker) Work(ctx context.Context, job *river.Job[SendWhatsAppArgs]) error {
	final := job.Attempt >= job.MaxAttempts
	return w.Conversations.SendWhatsApp(ctx, job.Args.OrganizationID, job.Args.MessageID, job.Args.Template, final)
}

// NextRetry retries quickly at first: 2 s, 4 s, 8 s ... up to 10 minutes.
func (w *SendWhatsAppWorker) NextRetry(job *river.Job[SendWhatsAppArgs]) time.Time {
	d := time.Duration(1<<min(job.Attempt, 9)) * time.Second
	return time.Now().Add(min(d, 10*time.Minute))
}

// DownloadMediaArgs is one attachment to copy into our storage.
type DownloadMediaArgs struct {
	OrganizationID uuid.UUID `json:"organization_id"`
	MessageID      int64     `json:"message_id"`
}

// Kind names the job in the queue.
func (DownloadMediaArgs) Kind() string { return "download_media" }

// DownloadMediaWorker downloads attachments.
type DownloadMediaWorker struct {
	river.WorkerDefaults[DownloadMediaArgs]
	Conversations *conversation.Service
}

// Work downloads the attachment.
func (w *DownloadMediaWorker) Work(ctx context.Context, job *river.Job[DownloadMediaArgs]) error {
	return w.Conversations.DownloadMedia(ctx, job.Args.OrganizationID, job.Args.MessageID)
}

// Queue implements conversation.Queue with River jobs.
type Queue struct {
	Client *Client
}

// SendWhatsApp queues a message to send, as part of tx.
func (q Queue) SendWhatsApp(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, messageID int64, tmpl *whatsapp.TemplateSend) error {
	_, err := q.Client.InsertTx(ctx, tx, SendWhatsAppArgs{OrganizationID: orgID, MessageID: messageID, Template: tmpl}, nil)
	return err
}

// DownloadMedia queues an attachment download, as part of tx.
func (q Queue) DownloadMedia(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, messageID int64) error {
	_, err := q.Client.InsertTx(ctx, tx, DownloadMediaArgs{OrganizationID: orgID, MessageID: messageID}, nil)
	return err
}

// ProcessWhatsAppWebhook queues a webhook delivery.
func (q Queue) ProcessWhatsAppWebhook(ctx context.Context, integrationID uuid.UUID, payload []byte) error {
	_, err := q.Client.Insert(ctx, WhatsAppWebhookArgs{IntegrationID: integrationID, Payload: payload}, nil)
	return err
}
