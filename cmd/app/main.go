// Command app is the single MinoChat binary.
//
//	app serve            run the web app and webhooks
//	app worker           run background jobs
//	app migrate [up|down|status]
//	app create-admin -org NAME -name NAME -email EMAIL
//	app version
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // time zones work even where the OS has none (distroless)

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/wsbkhairulazryy/minochat/internal/assistant"
	"github.com/wsbkhairulazryy/minochat/internal/auth"
	"github.com/wsbkhairulazryy/minochat/internal/automation"
	"github.com/wsbkhairulazryy/minochat/internal/conversation"
	"github.com/wsbkhairulazryy/minochat/internal/flow"
	"github.com/wsbkhairulazryy/minochat/internal/integration"
	"github.com/wsbkhairulazryy/minochat/internal/jobs"
	"github.com/wsbkhairulazryy/minochat/internal/knowledge"
	"github.com/wsbkhairulazryy/minochat/internal/monitor"
	"github.com/wsbkhairulazryy/minochat/internal/notify"
	"github.com/wsbkhairulazryy/minochat/internal/org"
	"github.com/wsbkhairulazryy/minochat/internal/platform/cache"
	"github.com/wsbkhairulazryy/minochat/internal/platform/config"
	"github.com/wsbkhairulazryy/minochat/internal/platform/database"
	"github.com/wsbkhairulazryy/minochat/internal/platform/logging"
	"github.com/wsbkhairulazryy/minochat/internal/platform/mail"
	"github.com/wsbkhairulazryy/minochat/internal/platform/ratelimit"
	"github.com/wsbkhairulazryy/minochat/internal/platform/secretbox"
	"github.com/wsbkhairulazryy/minochat/internal/platform/storage"
	"github.com/wsbkhairulazryy/minochat/internal/privacy"
	"github.com/wsbkhairulazryy/minochat/internal/realtime"
	"github.com/wsbkhairulazryy/minochat/internal/server"
	"github.com/wsbkhairulazryy/minochat/internal/store"
	"github.com/wsbkhairulazryy/minochat/internal/team"
	"github.com/wsbkhairulazryy/minochat/internal/ticket"
	"github.com/wsbkhairulazryy/minochat/internal/user"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

const usage = `usage: app <command>

commands:
  serve                     run the web app and webhooks
  worker                    run background jobs
  migrate [up|down|status]  change the database schema (default: up)
  create-admin              create an admin and print a link to set their password
                            flags: -org "Company name" -name "Full name" -email address
  healthcheck               exit 0 if the web app on this machine answers /healthz
  version                   print the version`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	if args[0] == "version" {
		fmt.Println(version)
		return nil
	}
	if args[0] == "healthcheck" { // for Docker; the image has no curl
		addr := os.Getenv("HTTP_ADDR")
		if addr == "" || strings.HasPrefix(addr, ":") {
			addr = "127.0.0.1" + addr
		}
		if addr == "127.0.0.1" {
			addr += ":8080"
		}
		c := http.Client{Timeout: 3 * time.Second}
		res, err := c.Get("http://" + addr + "/healthz")
		if err != nil {
			return err
		}
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return fmt.Errorf("healthz: %d", res.StatusCode)
		}
		return nil
	}

	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	log := logging.New(os.Stdout, cfg).With("version", version)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	switch args[0] {
	case "serve":
		return serve(ctx, cfg, log)
	case "worker":
		return worker(ctx, cfg, log)
	case "migrate":
		direction := "up"
		if len(args) > 1 {
			direction = args[1]
		}
		pool, err := database.Open(ctx, cfg.DatabaseURL)
		if err != nil {
			return err
		}
		defer pool.Close()
		return database.Migrate(ctx, pool, log, direction)
	case "create-admin":
		return createAdmin(ctx, cfg, log, args[1:])
	default:
		return fmt.Errorf("unknown command %q\n\n%s", args[0], usage)
	}
}

// app holds the shared services.
type app struct {
	pool  *pgxpool.Pool
	rdb   *redis.Client
	jobs  *jobs.Client
	auth  *auth.Service
	users *user.Service
	org   *org.Service
	hub   *realtime.Redis
	convs *conversation.Service
	limit ratelimit.Limiter
	integ *integration.Service
	files *storage.S3
	kb    *knowledge.Service
	bot   *assistant.Service

	notify  *notify.Service
	tickets *ticket.Service
	auto    *automation.Service
	privacy *privacy.Service
	watcher *monitor.Watcher
}

func (a *app) close() {
	if a.rdb != nil {
		a.rdb.Close()
	}
	a.pool.Close()
}

// build connects to everything and creates the services. With work set,
// the job client also processes jobs.
func build(ctx context.Context, cfg config.Config, log *slog.Logger, work bool) (*app, error) {
	pool, err := database.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return nil, err
	}
	a := &app{pool: pool}

	if a.rdb, err = cache.Open(ctx, cfg.RedisURL); err != nil {
		a.close()
		return nil, err
	}
	box, err := secretbox.New(cfg.SecretKey)
	if err != nil {
		a.close()
		return nil, fmt.Errorf("APP_SECRET_KEY: %w", err)
	}
	if a.files, err = storage.NewS3(ctx, cfg.S3Endpoint, cfg.S3AccessKey, cfg.S3SecretKey, cfg.S3Bucket); err != nil {
		a.close()
		return nil, fmt.Errorf("file storage: %w", err)
	}
	a.integ = integration.NewService(pool, box)
	a.hub = realtime.NewRedis(a.rdb, log)
	a.convs = conversation.NewService(pool, conversation.Options{Hub: a.hub, Integrations: a.integ, Files: a.files})
	a.kb = knowledge.NewService(pool, a.integ, nil)
	a.bot = assistant.NewService(pool, a.kb, a.convs, log, nil)
	a.notify = notify.NewService(a.hub, nil, cfg.BaseURL)
	a.tickets = ticket.NewService(pool, a.hub, a.notify, a.convs, log, nil)
	a.auto = automation.NewService(pool, a.convs, a.tickets, a.notify, log, nil)
	a.auto.Configure(cfg.BaseURL, cfg.IsProduction(), !cfg.IsProduction())
	a.privacy = privacy.NewService(pool, a.files, log, nil)
	a.watcher = monitor.NewWatcher(pool, a.notify, log, cfg.BackupMaxAge)

	mailer := mail.SMTP{
		Host: cfg.SMTPHost, Port: cfg.SMTPPort,
		Username: cfg.SMTPUsername, Password: cfg.SMTPPassword,
		From: cfg.MailFrom, FromName: cfg.MailFromName,
	}
	if a.jobs, err = jobs.NewClient(pool, jobs.Deps{Log: log, Mailer: mailer, Queries: store.New(pool), Conversations: a.convs,
		Knowledge: a.kb, Assistant: a.bot, Tickets: a.tickets, Privacy: a.privacy, Watcher: a.watcher, Automation: a.auto}, work); err != nil {
		a.close()
		return nil, fmt.Errorf("job client: %w", err)
	}
	a.convs.SetQueue(jobs.Queue{Client: a.jobs})
	a.kb.SetQueue(jobs.Queue{Client: a.jobs})
	a.tickets.SetEmitter(jobs.Queue{Client: a.jobs})
	a.notify.SetOutbox(jobs.Outbox{Client: a.jobs})
	a.convs.SetNotifier(a.notify)
	a.limit = ratelimit.NewRedis(a.rdb)

	var breach auth.BreachChecker
	if cfg.BreachedPasswordCheck {
		breach = auth.PwnedPasswords{}
	}
	a.auth = auth.NewService(auth.Deps{
		Pool: pool, Box: box, Limiter: a.limit,
		Outbox: jobs.Outbox{Client: a.jobs}, Breach: breach, BaseURL: cfg.BaseURL, Log: log,
	})
	a.users = user.NewService(pool, a.auth)
	a.org = org.NewService(pool)
	return a, nil
}

func serve(ctx context.Context, cfg config.Config, log *slog.Logger) error {
	a, err := build(ctx, cfg, log, cfg.EmbeddedWorker)
	if err != nil {
		return err
	}
	defer a.close()

	if cfg.EmbeddedWorker {
		if err := a.jobs.Start(ctx); err != nil {
			return fmt.Errorf("start embedded worker: %w", err)
		}
		log.Info("background jobs run inside this process (EMBEDDED_WORKER=true)")
		defer func() {
			stopCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
			defer cancel()
			_ = a.jobs.Stop(stopCtx)
		}()
	}

	// Receive live events from other app servers through Redis.
	go a.hub.Run(ctx)

	srv := server.New(server.Deps{
		Log:     log,
		Version: version,
		Options: server.Options{
			Styleguide: !cfg.IsProduction(), Simulator: !cfg.IsProduction(),
			TrustProxyHeaders: cfg.TrustProxyHeaders,
		},
		Checks: []server.Check{
			{Name: "PostgreSQL", Run: a.pool.Ping},
			{Name: "Redis", Run: func(ctx context.Context) error { return a.rdb.Ping(ctx).Err() }},
			{Name: "File storage", Run: a.files.Ping},
		},
		Sessions: server.NewSessionManager(a.pool, cfg.IsProduction()),
		Queries:  store.New(a.pool),
		Auth:     a.auth,
		Users:    a.users,
		Org:      a.org,

		Conversations: a.convs,
		Integrations:  a.integ,
		Files:         a.files,
		Knowledge:     a.kb,
		Assistant:     a.bot,
		Teams:         team.NewService(a.pool),
		Tickets:       a.tickets,
		Automation:    a.auto,
		Flows:         flow.NewService(a.pool),
		Privacy:       a.privacy,
		Watcher:       a.watcher,
		Metrics:       monitor.NewMetrics(a.pool),
		MetricsToken:  cfg.MetricsToken,
		Hub:           a.hub,
		Limiter:       a.limit,
		BaseURL:       cfg.BaseURL,
	})

	httpSrv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           srv.Routes(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
		// No WriteTimeout: live updates (SSE) keep responses open.
	}

	errCh := make(chan error, 1)
	go func() {
		log.Info("web server listening", "addr", cfg.HTTPAddr, "env", cfg.Env)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}

	log.Info("shutting down web server")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	return httpSrv.Shutdown(shutdownCtx)
}

func worker(ctx context.Context, cfg config.Config, log *slog.Logger) error {
	a, err := build(ctx, cfg, log, true)
	if err != nil {
		return err
	}
	defer a.close()

	if err := a.jobs.Start(ctx); err != nil {
		return fmt.Errorf("start worker: %w", err)
	}
	log.Info("worker started")

	<-ctx.Done()
	log.Info("shutting down worker")
	stopCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	return a.jobs.Stop(stopCtx)
}

func createAdmin(ctx context.Context, cfg config.Config, log *slog.Logger, args []string) error {
	fs := flag.NewFlagSet("create-admin", flag.ContinueOnError)
	org := fs.String("org", "", "organization (company) name")
	name := fs.String("name", "", "the admin's full name")
	email := fs.String("email", "", "the admin's work email")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *org == "" || *name == "" || *email == "" {
		return errors.New(`all flags are required: app create-admin -org "Company" -name "Full Name" -email you@company.com`)
	}

	a, err := build(ctx, cfg, log, false)
	if err != nil {
		return err
	}
	defer a.close()

	link, err := a.auth.CreateAdmin(ctx, *org, *name, *email)
	if err != nil {
		return err
	}
	fmt.Printf("\nAdmin created. Open this link within 3 days to set the password:\n\n  %s\n\n", link)
	return nil
}
