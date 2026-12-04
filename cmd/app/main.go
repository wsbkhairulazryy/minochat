// Command app is the single MinoChat binary.
//
//	app serve            run the web app and webhooks
//	app worker           run background jobs
//	app migrate [up|down|status]
//	app version
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/wsbkhairulazryy/minochat/internal/jobs"
	"github.com/wsbkhairulazryy/minochat/internal/platform/cache"
	"github.com/wsbkhairulazryy/minochat/internal/platform/config"
	"github.com/wsbkhairulazryy/minochat/internal/platform/database"
	"github.com/wsbkhairulazryy/minochat/internal/platform/logging"
	"github.com/wsbkhairulazryy/minochat/internal/server"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

const usage = `usage: app <command>

commands:
  serve                     run the web app and webhooks
  worker                    run background jobs
  migrate [up|down|status]  change the database schema (default: up)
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
	default:
		return fmt.Errorf("unknown command %q\n\n%s", args[0], usage)
	}
}

func serve(ctx context.Context, cfg config.Config, log *slog.Logger) error {
	pool, err := database.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	rdb, err := cache.Open(ctx, cfg.RedisURL)
	if err != nil {
		return err
	}
	defer rdb.Close()

	srv := server.New(log, version, server.Options{Styleguide: !cfg.IsProduction()},
		server.Check{Name: "PostgreSQL", Run: pool.Ping},
		server.Check{Name: "Redis", Run: func(ctx context.Context) error { return rdb.Ping(ctx).Err() }},
	)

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
	pool, err := database.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	client, err := jobs.NewWorkerClient(pool, log)
	if err != nil {
		return fmt.Errorf("job client: %w", err)
	}
	if err := client.Start(ctx); err != nil {
		return fmt.Errorf("start worker: %w", err)
	}
	log.Info("worker started")

	<-ctx.Done()
	log.Info("shutting down worker")
	stopCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	return client.Stop(stopCtx)
}
