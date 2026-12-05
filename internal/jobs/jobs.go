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

	"github.com/wsbkhairulazryy/minochat/internal/assistant"
	"github.com/wsbkhairulazryy/minochat/internal/automation"
	"github.com/wsbkhairulazryy/minochat/internal/conversation"
	"github.com/wsbkhairulazryy/minochat/internal/event"
	"github.com/wsbkhairulazryy/minochat/internal/knowledge"
	"github.com/wsbkhairulazryy/minochat/internal/monitor"
	"github.com/wsbkhairulazryy/minochat/internal/platform/mail"
	"github.com/wsbkhairulazryy/minochat/internal/privacy"
	"github.com/wsbkhairulazryy/minochat/internal/store"
	"github.com/wsbkhairulazryy/minochat/internal/ticket"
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
	Knowledge     *knowledge.Service
	Assistant     *assistant.Service
	Tickets       *ticket.Service
	Privacy       *privacy.Service
	Watcher       *monitor.Watcher
	Automation    *automation.Service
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
	river.AddWorker(workers, &IndexDocumentWorker{Knowledge: deps.Knowledge})
	river.AddWorker(workers, &BotReplyWorker{Assistant: deps.Assistant})
	river.AddWorker(workers, &RouteConversationWorker{Assistant: deps.Assistant})
	river.AddWorker(workers, &CheckSLAWorker{Tickets: deps.Tickets})
	river.AddWorker(workers, &RetentionWorker{Privacy: deps.Privacy})
	river.AddWorker(workers, &HealthCheckWorker{Watcher: deps.Watcher})
	river.AddWorker(workers, &AutomationEventWorker{Automation: deps.Automation})
	river.AddWorker(workers, &AutomationScanWorker{Automation: deps.Automation})
	river.AddWorker(workers, &AssignWaitingWorker{Conversations: deps.Conversations, Queries: deps.Queries})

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
			// A safety net: hands out conversations to agents who came
			// online or freed up without a request that triggered it.
			river.NewPeriodicJob(
				river.PeriodicInterval(time.Minute),
				func() (river.JobArgs, *river.InsertOpts) { return AssignWaitingArgs{}, nil },
				nil,
			),
			river.NewPeriodicJob(
				river.PeriodicInterval(24*time.Hour),
				func() (river.JobArgs, *river.InsertOpts) { return RetentionArgs{}, nil },
				&river.PeriodicJobOpts{RunOnStart: true},
			),
			river.NewPeriodicJob(
				river.PeriodicInterval(5*time.Minute),
				func() (river.JobArgs, *river.InsertOpts) { return HealthCheckArgs{}, nil },
				&river.PeriodicJobOpts{RunOnStart: true},
			),
			river.NewPeriodicJob(
				river.PeriodicInterval(AutomationScanEvery),
				func() (river.JobArgs, *river.InsertOpts) { return AutomationScanArgs{}, nil },
				nil,
			),
			river.NewPeriodicJob(
				river.PeriodicInterval(SLACheckEvery),
				func() (river.JobArgs, *river.InsertOpts) { return CheckSLAArgs{}, nil },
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

// ---- AI assistant ----------------------------------------------------------------

// IndexDocumentArgs is one knowledge-base document to embed.
type IndexDocumentArgs struct {
	OrganizationID uuid.UUID `json:"organization_id"`
	DocumentID     uuid.UUID `json:"document_id"`
}

// Kind names the job in the queue.
func (IndexDocumentArgs) Kind() string { return "index_document" }

// InsertOpts allows for the free tier's per-minute limits.
func (IndexDocumentArgs) InsertOpts() river.InsertOpts { return river.InsertOpts{MaxAttempts: 8} }

// IndexDocumentWorker embeds documents.
type IndexDocumentWorker struct {
	river.WorkerDefaults[IndexDocumentArgs]
	Knowledge *knowledge.Service
}

// Work embeds the document.
func (w *IndexDocumentWorker) Work(ctx context.Context, job *river.Job[IndexDocumentArgs]) error {
	return w.Knowledge.Index(ctx, job.Args.OrganizationID, job.Args.DocumentID, job.Attempt >= job.MaxAttempts)
}

// NextRetry waits 15 s, 30 s, 60 s ... (the free tier's limits are per minute).
func (w *IndexDocumentWorker) NextRetry(job *river.Job[IndexDocumentArgs]) time.Time {
	return time.Now().Add(min(15*time.Second<<min(job.Attempt-1, 5), 10*time.Minute))
}

// BotReplyArgs asks the assistant to answer a customer's message.
type BotReplyArgs struct {
	OrganizationID uuid.UUID `json:"organization_id"`
	ConversationID uuid.UUID `json:"conversation_id"`
	MessageID      int64     `json:"message_id"`
}

// Kind names the job in the queue.
func (BotReplyArgs) Kind() string { return "bot_reply" }

// InsertOpts: Gemini problems are handled inside (by handing over), so
// retries are only for database trouble.
func (BotReplyArgs) InsertOpts() river.InsertOpts { return river.InsertOpts{MaxAttempts: 3} }

// BotReplyWorker runs the assistant.
type BotReplyWorker struct {
	river.WorkerDefaults[BotReplyArgs]
	Assistant *assistant.Service
}

// Work answers the message.
func (w *BotReplyWorker) Work(ctx context.Context, job *river.Job[BotReplyArgs]) error {
	return w.Assistant.ReplyToConversation(ctx, job.Args.OrganizationID, job.Args.ConversationID, job.Args.MessageID)
}

// Timeout allows for Gemini's retries.
func (w *BotReplyWorker) Timeout(*river.Job[BotReplyArgs]) time.Duration { return 2 * time.Minute }

// BotDelay lets a customer finish typing several short messages before the
// assistant answers them together.
var BotDelay = 1500 * time.Millisecond

// BotReply queues an answer to a customer's message, as part of tx.
func (q Queue) BotReply(ctx context.Context, tx pgx.Tx, orgID, convID uuid.UUID, messageID int64) error {
	_, err := q.Client.InsertTx(ctx, tx, BotReplyArgs{OrganizationID: orgID, ConversationID: convID, MessageID: messageID},
		&river.InsertOpts{ScheduledAt: time.Now().Add(BotDelay)})
	return err
}

// IndexDocument queues a knowledge-base document for embedding, as part of tx.
func (q Queue) IndexDocument(ctx context.Context, tx pgx.Tx, orgID, docID uuid.UUID) error {
	_, err := q.Client.InsertTx(ctx, tx, IndexDocumentArgs{OrganizationID: orgID, DocumentID: docID}, nil)
	return err
}

// ---- routing ------------------------------------------------------------------

// RouteConversationArgs picks the team for a conversation waiting for a person.
type RouteConversationArgs struct {
	OrganizationID uuid.UUID `json:"organization_id"`
	ConversationID uuid.UUID `json:"conversation_id"`
	MessageID      int64     `json:"message_id,omitempty"`
}

// Kind names the job in the queue.
func (RouteConversationArgs) Kind() string { return "route_conversation" }

// InsertOpts: Gemini problems fall back to the general queue inside, so
// retries are only for database trouble.
func (RouteConversationArgs) InsertOpts() river.InsertOpts { return river.InsertOpts{MaxAttempts: 3} }

// RouteConversationWorker routes conversations.
type RouteConversationWorker struct {
	river.WorkerDefaults[RouteConversationArgs]
	Assistant *assistant.Service
}

// Work routes the conversation.
func (w *RouteConversationWorker) Work(ctx context.Context, job *river.Job[RouteConversationArgs]) error {
	return w.Assistant.Route(ctx, job.Args.OrganizationID, job.Args.ConversationID, job.Args.MessageID)
}

// Timeout allows for Gemini's retries.
func (w *RouteConversationWorker) Timeout(*river.Job[RouteConversationArgs]) time.Duration {
	return 2 * time.Minute
}

// AssignWaitingArgs hands out waiting conversations: for one company, or
// for every company when OrganizationID is zero (the periodic run).
type AssignWaitingArgs struct {
	OrganizationID uuid.UUID `json:"organization_id,omitempty"`
}

// Kind names the job in the queue.
func (AssignWaitingArgs) Kind() string { return "assign_waiting" }

// AssignWaitingWorker runs the assignment.
type AssignWaitingWorker struct {
	river.WorkerDefaults[AssignWaitingArgs]
	Conversations *conversation.Service
	Queries       store.Querier
}

// Work assigns.
func (w *AssignWaitingWorker) Work(ctx context.Context, job *river.Job[AssignWaitingArgs]) error {
	if job.Args.OrganizationID != uuid.Nil {
		_, err := w.Conversations.AssignWaiting(ctx, job.Args.OrganizationID)
		return err
	}
	ids, err := w.Queries.ListAutoAssignOrganizations(ctx)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := w.Conversations.AssignWaiting(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

// RouteConversation queues routing a moment after the customer's message
// (so several quick messages are read together), as part of tx.
func (q Queue) RouteConversation(ctx context.Context, tx pgx.Tx, orgID, convID uuid.UUID, messageID int64) error {
	_, err := q.Client.InsertTx(ctx, tx, RouteConversationArgs{OrganizationID: orgID, ConversationID: convID, MessageID: messageID},
		&river.InsertOpts{ScheduledAt: time.Now().Add(BotDelay)})
	return err
}

// AssignWaiting queues handing out waiting conversations.
func (q Queue) AssignWaiting(ctx context.Context, orgID uuid.UUID) error {
	_, err := q.Client.Insert(ctx, AssignWaitingArgs{OrganizationID: orgID}, nil)
	return err
}

// ---- tickets --------------------------------------------------------------------

// SLACheckEvery is how often ticket targets are checked (tests make it short).
var SLACheckEvery = time.Minute

// CheckSLAArgs checks every ticket's SLA targets.
type CheckSLAArgs struct{}

// Kind names the job in the queue.
func (CheckSLAArgs) Kind() string { return "check_sla" }

// CheckSLAWorker runs the check.
type CheckSLAWorker struct {
	river.WorkerDefaults[CheckSLAArgs]
	Tickets *ticket.Service
}

// Work checks.
func (w *CheckSLAWorker) Work(ctx context.Context, _ *river.Job[CheckSLAArgs]) error {
	if w.Tickets == nil {
		return nil
	}
	return w.Tickets.CheckSLA(ctx)
}

// ---- privacy and health -------------------------------------------------------------

// RetentionArgs deletes data older than each company's retention period.
type RetentionArgs struct{}

// Kind names the job in the queue.
func (RetentionArgs) Kind() string { return "apply_retention" }

// RetentionWorker applies the retention periods.
type RetentionWorker struct {
	river.WorkerDefaults[RetentionArgs]
	Privacy *privacy.Service
}

// Work deletes old data.
func (w *RetentionWorker) Work(ctx context.Context, _ *river.Job[RetentionArgs]) error {
	if w.Privacy == nil {
		return nil
	}
	return w.Privacy.ApplyRetention(ctx)
}

// Timeout allows for deleting many attachments.
func (w *RetentionWorker) Timeout(*river.Job[RetentionArgs]) time.Duration { return 30 * time.Minute }

// HealthCheckArgs checks backups and the job queue.
type HealthCheckArgs struct{}

// Kind names the job in the queue.
func (HealthCheckArgs) Kind() string { return "health_check" }

// HealthCheckWorker warns admins about problems.
type HealthCheckWorker struct {
	river.WorkerDefaults[HealthCheckArgs]
	Watcher *monitor.Watcher
}

// Work checks.
func (w *HealthCheckWorker) Work(ctx context.Context, _ *river.Job[HealthCheckArgs]) error {
	if w.Watcher == nil {
		return nil
	}
	return w.Watcher.Check(ctx)
}

// ---- automation -------------------------------------------------------------------

// AutomationEventArgs is something that happened that rules may react to.
type AutomationEventArgs struct {
	Event event.Event `json:"event"`
}

// Kind names the job in the queue.
func (AutomationEventArgs) Kind() string { return "automation_event" }

// InsertOpts limits retries: rules record what they did, so a retry only
// repeats what failed before anything was recorded.
func (AutomationEventArgs) InsertOpts() river.InsertOpts { return river.InsertOpts{MaxAttempts: 3} }

// AutomationEventWorker runs the rules for an event.
type AutomationEventWorker struct {
	river.WorkerDefaults[AutomationEventArgs]
	Automation *automation.Service
}

// Work runs the rules.
func (w *AutomationEventWorker) Work(ctx context.Context, job *river.Job[AutomationEventArgs]) error {
	if w.Automation == nil {
		return nil
	}
	return w.Automation.Handle(ctx, job.Args.Event)
}

// AutomationScanArgs runs the timed rules.
type AutomationScanArgs struct{}

// Kind names the job in the queue.
func (AutomationScanArgs) Kind() string { return "automation_scan" }

// AutomationScanWorker runs the scan.
type AutomationScanWorker struct {
	river.WorkerDefaults[AutomationScanArgs]
	Automation *automation.Service
}

// Work scans.
func (w *AutomationScanWorker) Work(ctx context.Context, _ *river.Job[AutomationScanArgs]) error {
	if w.Automation == nil {
		return nil
	}
	return w.Automation.Scan(ctx)
}

// AutomationScanEvery is how often timed rules are checked (tests make it short).
var AutomationScanEvery = time.Minute

// Automate queues running the rules for an event, as part of tx when given.
func (q Queue) Automate(ctx context.Context, tx pgx.Tx, ev event.Event) error {
	var err error
	if tx != nil {
		_, err = q.Client.InsertTx(ctx, tx, AutomationEventArgs{Event: ev}, nil)
	} else {
		_, err = q.Client.Insert(ctx, AutomationEventArgs{Event: ev}, nil)
	}
	return err
}
