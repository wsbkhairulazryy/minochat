// Package server holds the HTTP router, middleware and handlers.
package server

import (
	"context"
	"io/fs"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/a-h/templ"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/wsbkhairulazryy/minochat/web"
	"github.com/wsbkhairulazryy/minochat/web/templates"
)

// Check is a named dependency check, such as "PostgreSQL" or "Redis".
type Check struct {
	Name string
	Run  func(ctx context.Context) error
}

// Options switches optional parts of the server on or off.
type Options struct {
	// Styleguide serves /styleguide, a page showing every UI component.
	// Meant for development only.
	Styleguide bool
}

// Server serves the web app.
type Server struct {
	log     *slog.Logger
	version string
	opts    Options
	checks  []Check
}

// New creates a Server.
func New(log *slog.Logger, version string, opts Options, checks ...Check) *Server {
	return &Server{log: log, version: version, opts: opts, checks: checks}
}

// Routes returns the app's HTTP handler.
func (s *Server) Routes() http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	r.Use(s.logRequests)
	r.Use(middleware.Recoverer)
	r.Use(securityHeaders)

	r.Get("/healthz", s.handleHealthz)
	r.Get("/readyz", s.handleReadyz)
	r.Handle("/static/*", http.StripPrefix("/static/", staticHandler()))

	r.Get("/", s.handleHome)
	r.Get("/partials/status", s.handleStatus)

	if s.opts.Styleguide {
		r.Get("/styleguide", func(w http.ResponseWriter, r *http.Request) {
			s.render(w, r, templates.Styleguide())
		})
	}

	return r
}

// handleHealthz says the process is alive. It never checks dependencies.
func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

// handleReadyz says whether every dependency answers, for load balancers.
func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	for _, res := range s.runChecks(r.Context()) {
		if !res.OK {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status":"unavailable"}`))
			return
		}
	}
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

func (s *Server) handleHome(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, templates.Home(s.version))
}

// handleStatus returns the HTML fragment HTMX swaps into the home page.
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, templates.StatusList(s.runChecks(r.Context())))
}

// runChecks runs every check at the same time, each with a short timeout.
func (s *Server) runChecks(ctx context.Context) []templates.DependencyStatus {
	results := make([]templates.DependencyStatus, len(s.checks))
	var wg sync.WaitGroup
	for i, c := range s.checks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			start := time.Now()
			err := c.Run(ctx)
			res := templates.DependencyStatus{Name: c.Name, OK: err == nil, Latency: time.Since(start)}
			if err != nil {
				s.log.Warn("dependency check failed", "dependency", c.Name, "err", err)
				res.Detail = "not reachable"
			}
			results[i] = res
		}()
	}
	wg.Wait()
	return results
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, c templ.Component) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := c.Render(r.Context(), w); err != nil {
		s.log.Error("render failed", "path", r.URL.Path, "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
	}
}

func staticHandler() http.Handler {
	sub, err := fs.Sub(web.Static, "static")
	if err != nil {
		panic(err) // the embedded folder is fixed at build time
	}
	files := http.FileServerFS(sub)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=3600")
		files.ServeHTTP(w, r)
	})
}

func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		next.ServeHTTP(ww, r)
		s.log.Info("http request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", ww.Status(),
			"bytes", ww.BytesWritten(),
			"duration", time.Since(start),
			"request_id", middleware.GetReqID(r.Context()),
		)
	})
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'self'; form-action 'self'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		h.Set("X-Frame-Options", "DENY")
		next.ServeHTTP(w, r)
	})
}
