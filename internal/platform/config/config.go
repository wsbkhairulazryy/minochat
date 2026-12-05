// Package config loads application settings from environment variables.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"
)

// Config holds every setting the app reads at startup.
type Config struct {
	Env             string // "development" or "production"
	HTTPAddr        string
	BaseURL         string
	DatabaseURL     string
	RedisURL        string
	LogLevel        slog.Level
	ShutdownTimeout time.Duration

	// SecretKey (base64, 32 bytes) encrypts 2FA secrets. Changing it
	// disables every user's 2FA, so keep it safe and stable.
	SecretKey string

	// TrustProxyHeaders uses X-Forwarded-For / X-Real-IP as the client IP.
	// Only turn on behind a proxy you control, or clients can fake their IP
	// and dodge login rate limits.
	TrustProxyHeaders bool

	// EmbeddedWorker runs background jobs inside `serve`, so development
	// needs one process. Production runs `worker` separately.
	EmbeddedWorker bool

	// BreachedPasswordCheck refuses new passwords found in data breaches
	// (Have I Been Pwned). Needs outbound access to api.pwnedpasswords.com.
	BreachedPasswordCheck bool

	// S3-compatible file storage for WhatsApp attachments.
	S3Endpoint  string
	S3AccessKey string
	S3SecretKey string
	S3Bucket    string

	// MetricsToken protects /metrics (Prometheus). Empty turns it off.
	MetricsToken string
	// BackupMaxAge: admins are warned when the last good backup is older
	// (0: backups aren't expected, as in development).
	BackupMaxAge time.Duration

	SMTPHost     string
	SMTPPort     string
	SMTPUsername string
	SMTPPassword string
	MailFrom     string // address only
	MailFromName string
}

// IsProduction reports whether the app runs in production mode.
func (c Config) IsProduction() bool { return c.Env == "production" }

// Load reads the configuration from the environment and validates it.
func Load() (Config, error) {
	cfg := Config{
		Env:         get("APP_ENV", "development"),
		HTTPAddr:    get("HTTP_ADDR", ":8080"),
		BaseURL:     get("BASE_URL", "http://localhost:8080"),
		DatabaseURL: os.Getenv("DATABASE_URL"),
		RedisURL:    get("REDIS_URL", "redis://localhost:6379/0"),
		SecretKey:   os.Getenv("APP_SECRET_KEY"),

		S3Endpoint:  get("S3_ENDPOINT", "http://localhost:8333"),
		S3AccessKey: os.Getenv("S3_ACCESS_KEY"),
		S3SecretKey: os.Getenv("S3_SECRET_KEY"),
		S3Bucket:    get("S3_BUCKET", "minochat"),

		SMTPHost:     get("SMTP_HOST", "localhost"),
		SMTPPort:     get("SMTP_PORT", "1025"),
		SMTPUsername: os.Getenv("SMTP_USERNAME"),
		SMTPPassword: os.Getenv("SMTP_PASSWORD"),
		MailFrom:     get("MAIL_FROM", "no-reply@minochat.local"),
		MailFromName: get("MAIL_FROM_NAME", "MinoChat"),
		MetricsToken: os.Getenv("METRICS_TOKEN"),
	}

	var errs []error

	if cfg.Env != "development" && cfg.Env != "production" {
		errs = append(errs, fmt.Errorf("APP_ENV must be development or production, got %q", cfg.Env))
	}
	if cfg.DatabaseURL == "" {
		errs = append(errs, errors.New("DATABASE_URL is required"))
	}

	if cfg.SecretKey == "" {
		errs = append(errs, errors.New("APP_SECRET_KEY is required (generate one with: openssl rand -base64 32)"))
	}

	var err error
	if cfg.TrustProxyHeaders, err = getBool("TRUST_PROXY_HEADERS", false); err != nil {
		errs = append(errs, err)
	}
	if cfg.EmbeddedWorker, err = getBool("EMBEDDED_WORKER", false); err != nil {
		errs = append(errs, err)
	}

	if cfg.BreachedPasswordCheck, err = getBool("BREACHED_PASSWORD_CHECK", true); err != nil {
		errs = append(errs, err)
	}

	if err := cfg.LogLevel.UnmarshalText([]byte(get("LOG_LEVEL", "info"))); err != nil {
		errs = append(errs, fmt.Errorf("LOG_LEVEL: %w", err))
	}

	timeout, err := time.ParseDuration(get("SHUTDOWN_TIMEOUT", "15s"))
	if err != nil {
		errs = append(errs, fmt.Errorf("SHUTDOWN_TIMEOUT: %w", err))
	}
	cfg.ShutdownTimeout = timeout

	if cfg.BackupMaxAge, err = time.ParseDuration(get("BACKUP_MAX_AGE", "0s")); err != nil {
		errs = append(errs, fmt.Errorf("BACKUP_MAX_AGE: %w", err))
	}
	if cfg.MetricsToken != "" && len(cfg.MetricsToken) < 24 {
		errs = append(errs, errors.New("METRICS_TOKEN must be at least 24 characters (openssl rand -hex 24)"))
	}

	// Production safety: settings that are fine on a laptop but not live.
	if cfg.IsProduction() {
		if !strings.HasPrefix(cfg.BaseURL, "https://") {
			errs = append(errs, errors.New("BASE_URL must start with https:// in production"))
		}
		if cfg.SMTPHost == "localhost" || cfg.SMTPHost == "mailpit" {
			errs = append(errs, errors.New("SMTP_HOST points at a development mail catcher; set real SMTP settings (Mailgun) for production"))
		}
		if strings.Contains(cfg.SecretKey, "Tdx2JIDE") {
			errs = append(errs, errors.New("APP_SECRET_KEY is the development example; generate a new one with: openssl rand -base64 32"))
		}
	}

	return cfg, errors.Join(errs...)
}

func getBool(key string, fallback bool) (bool, error) {
	switch strings.ToLower(get(key, "")) {
	case "":
		return fallback, nil
	case "1", "true", "yes":
		return true, nil
	case "0", "false", "no":
		return false, nil
	}
	return false, fmt.Errorf("%s must be true or false", key)
}

func get(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
