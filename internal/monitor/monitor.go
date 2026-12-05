// Package monitor watches the running system: Prometheus metrics for
// outside monitoring, and checks that warn admins inside MinoChat when
// backups stop or background jobs fail.
package monitor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"github.com/wsbkhairulazryy/minochat/internal/notify"
	"github.com/wsbkhairulazryy/minochat/internal/store"
)

// ---- metrics -----------------------------------------------------------------------

// Metrics are the app's Prometheus metrics.
type Metrics struct {
	Registry *prometheus.Registry
	Requests *prometheus.CounterVec
	Duration *prometheus.HistogramVec
	Streams  prometheus.Gauge
}

// NewMetrics registers the metrics. pool may be nil (no database gauges).
func NewMetrics(pool *pgxpool.Pool) *Metrics {
	reg := prometheus.NewRegistry()
	m := &Metrics{
		Registry: reg,
		Requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "minochat_http_requests_total", Help: "HTTP requests by route and status class.",
		}, []string{"method", "route", "code"}),
		Duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "minochat_http_request_duration_seconds", Help: "HTTP request time by route (live streams excluded).",
			Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5},
		}, []string{"method", "route"}),
		Streams: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "minochat_live_streams", Help: "Open live-update connections (agents and website visitors).",
		}),
	}
	reg.MustRegister(m.Requests, m.Duration, m.Streams,
		collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	if pool != nil {
		reg.MustRegister(&dbCollector{pool: pool})
	}
	return m
}

// dbCollector reads job queue and backup state when Prometheus scrapes.
type dbCollector struct{ pool *pgxpool.Pool }

var (
	descJobs       = prometheus.NewDesc("minochat_jobs", "Background jobs by state.", []string{"state"}, nil)
	descBackupAge  = prometheus.NewDesc("minochat_backup_age_seconds", "Time since the last successful database backup (-1: none yet).", nil, nil)
	descOpenConvos = prometheus.NewDesc("minochat_open_conversations", "Open conversations, waiting or not.", []string{"waiting"}, nil)
)

func (c *dbCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- descJobs
	ch <- descBackupAge
	ch <- descOpenConvos
}

func (c *dbCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	counts := map[string]float64{"available": 0, "scheduled": 0, "running": 0, "retryable": 0, "completed": 0, "discarded": 0, "cancelled": 0}
	rows, err := c.pool.Query(ctx, "SELECT state::text, count(*) FROM river_job GROUP BY 1")
	if err == nil {
		for rows.Next() {
			var state string
			var n float64
			if rows.Scan(&state, &n) == nil {
				counts[state] = n
			}
		}
		rows.Close()
	}
	for state, n := range counts {
		ch <- prometheus.MustNewConstMetric(descJobs, prometheus.GaugeValue, n, state)
	}
	age := -1.0
	if b, err := store.New(c.pool).LastGoodBackup(ctx); err == nil {
		age = time.Since(b.FinishedAt).Seconds()
	}
	ch <- prometheus.MustNewConstMetric(descBackupAge, prometheus.GaugeValue, age)
	var waiting, other float64
	if err := c.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE waiting_since IS NOT NULL), count(*) FILTER (WHERE waiting_since IS NULL)
		FROM conversations WHERE status = 'open'`).Scan(&waiting, &other); err == nil {
		ch <- prometheus.MustNewConstMetric(descOpenConvos, prometheus.GaugeValue, waiting, "yes")
		ch <- prometheus.MustNewConstMetric(descOpenConvos, prometheus.GaugeValue, other, "no")
	}
}

// ---- health checks that warn admins -------------------------------------------------------

// Health is the state shown on the System status page.
type Health struct {
	LastBackup    *store.BackupRun
	BackupStale   bool
	FailedJobs    int64         // gave up in the last day
	OldestWaiting time.Duration // oldest job waiting to run
}

// Watcher checks health and tells admins about problems, once a day each.
type Watcher struct {
	pool   *pgxpool.Pool
	notify *notify.Service
	log    *slog.Logger
	// BackupMaxAge is how old the last good backup may be (0: backups aren't
	// expected, as in development).
	BackupMaxAge time.Duration
}

// NewWatcher creates a Watcher.
func NewWatcher(pool *pgxpool.Pool, n *notify.Service, log *slog.Logger, backupMaxAge time.Duration) *Watcher {
	return &Watcher{pool: pool, notify: n, log: log, BackupMaxAge: backupMaxAge}
}

// Health reads the current state.
func (w *Watcher) Health(ctx context.Context) (Health, error) {
	var h Health
	b, err := store.New(w.pool).LastBackup(ctx)
	switch {
	case err == nil:
		h.LastBackup = &b
	case !errors.Is(err, pgx.ErrNoRows):
		return h, err
	}
	if w.BackupMaxAge > 0 {
		good, err := store.New(w.pool).LastGoodBackup(ctx)
		h.BackupStale = errors.Is(err, pgx.ErrNoRows) || (err == nil && time.Since(good.FinishedAt) > w.BackupMaxAge)
	}
	var oldest float64
	err = w.pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM river_job WHERE state = 'discarded' AND finalized_at > now() - interval '1 day'),
		coalesce((SELECT extract(epoch FROM now() - min(scheduled_at)) FROM river_job WHERE state = 'available'), 0)::float8`).Scan(&h.FailedJobs, &oldest)
	h.OldestWaiting = time.Duration(oldest * float64(time.Second))
	return h, err
}

// Check runs every few minutes from the job queue.
func (w *Watcher) Check(ctx context.Context) error {
	h, err := w.Health(ctx)
	if err != nil {
		return err
	}
	if h.BackupStale {
		what := "No successful database backup has been recorded yet."
		if h.LastBackup != nil {
			what = fmt.Sprintf("The last successful database backup is older than %d hours.", int(w.BackupMaxAge.Hours()))
		}
		if err := w.alert(ctx, "backup", what+" Check the backup service (see docs/RUNBOOK.md).", "Database backups have stopped"); err != nil {
			return err
		}
	} else {
		_ = store.New(w.pool).ClearAlert(ctx, "backup")
	}
	if h.FailedJobs > 0 {
		if err := w.alert(ctx, "jobs", fmt.Sprintf("%d background jobs failed in the last day (for example WhatsApp messages or knowledge indexing). Check the worker's logs.", h.FailedJobs), "Background jobs failed"); err != nil {
			return err
		}
	}
	if h.OldestWaiting > 10*time.Minute {
		if err := w.alert(ctx, "queue", fmt.Sprintf("Background jobs have waited %d minutes to run. Is the worker running?", int(h.OldestWaiting.Minutes())), "Background jobs are stuck"); err != nil {
			return err
		}
	}
	return nil
}

// alert tells every admin, at most once a day per kind.
func (w *Watcher) alert(ctx context.Context, kind, body, subject string) error {
	q := store.New(w.pool)
	if _, err := q.AlertDue(ctx, kind); errors.Is(err, pgx.ErrNoRows) {
		return nil // already told today
	} else if err != nil {
		return err
	}
	w.log.Warn("system alert", "kind", kind, "message", body)
	orgs, err := q.ListOrganizationIDs(ctx)
	if err != nil {
		return err
	}
	batch := &notify.Batch{}
	err = pgx.BeginFunc(ctx, w.pool, func(tx pgx.Tx) error {
		for _, id := range orgs {
			admins, err := store.New(tx).ListAdmins(ctx, id)
			if err != nil {
				return err
			}
			if err := w.notify.Send(ctx, tx, batch, id, admins, nil, notify.Note{Body: body, URL: "/status", Email: true, Subject: "MinoChat: " + subject}); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		w.notify.Publish(ctx, batch)
	}
	return err
}
