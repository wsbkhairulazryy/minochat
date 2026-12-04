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
	"github.com/alexedwards/scs/v2"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/wsbkhairulazryy/minochat/internal/auth"
	"github.com/wsbkhairulazryy/minochat/internal/conversation"
	"github.com/wsbkhairulazryy/minochat/internal/org"
	"github.com/wsbkhairulazryy/minochat/internal/platform/ratelimit"
	"github.com/wsbkhairulazryy/minochat/internal/realtime"
	"github.com/wsbkhairulazryy/minochat/internal/store"
	"github.com/wsbkhairulazryy/minochat/internal/user"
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
	// TrustProxyHeaders takes the client IP from X-Forwarded-For.
	TrustProxyHeaders bool
}

// Deps are everything the handlers use.
type Deps struct {
	Log      *slog.Logger
	Version  string
	Options  Options
	Checks   []Check
	Sessions *scs.SessionManager
	Queries  store.Querier
	Auth     *auth.Service
	Users    *user.Service
	Org      *org.Service

	Conversations *conversation.Service
	Hub           realtime.Hub
	Limiter       ratelimit.Limiter
	// BaseURL is this app's public address, used in the widget embed code.
	BaseURL string
}

// Server serves the web app.
type Server struct {
	Deps
}

// New creates a Server.
func New(d Deps) *Server {
	return &Server{Deps: d}
}

// Routes returns the app's HTTP handler.
func (s *Server) Routes() http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	if s.Options.TrustProxyHeaders {
		r.Use(middleware.RealIP)
	}
	r.Use(s.logRequests)
	r.Use(middleware.Recoverer)
	r.Use(securityHeaders)
	// Rejects form posts from other websites (CSRF), using the browser's
	// Sec-Fetch-Site and Origin headers.
	r.Use(http.NewCrossOriginProtection().Handler)

	r.Get("/healthz", s.handleHealthz)
	r.Get("/readyz", s.handleReadyz)
	r.Handle("/static/*", http.StripPrefix("/static/", staticHandler()))

	if s.Options.Styleguide {
		r.Get("/styleguide", func(w http.ResponseWriter, r *http.Request) {
			s.render(w, r, http.StatusOK, templates.Styleguide())
		})
	}

	if s.Sessions == nil {
		return r // health checks and assets only (used in unit tests)
	}

	// Website chat: no login; recognised by a visitor token.
	r.Get("/widget.js", handleWidgetScript)
	r.Route("/widget/{company}", func(r chi.Router) {
		r.Use(s.widgetPages)
		r.Get("/chat", s.handleWidgetPage)
		r.Get("/thread", s.handleWidgetThread)
		r.Post("/messages", s.handleWidgetMessage)
		r.Get("/live", s.handleWidgetLive)
	})

	r.Group(func(r chi.Router) {
		r.Use(s.Sessions.LoadAndSave)
		r.Use(s.loadUser)
		r.NotFound(func(w http.ResponseWriter, r *http.Request) {
			s.renderError(w, r, http.StatusNotFound, "Page not found", "We couldn't find that page. It may have moved, or the link may be wrong.")
		})
		r.MethodNotAllowed(func(w http.ResponseWriter, r *http.Request) {
			s.renderError(w, r, http.StatusMethodNotAllowed, "Page not found", "We couldn't find that page.")
		})

		// Logged-out pages.
		r.Get("/login", s.handleLoginForm)
		r.Post("/login", s.handleLogin)
		r.Get("/login/2fa", s.handleTwoFactorForm)
		r.Post("/login/2fa", s.handleTwoFactor)
		r.Post("/logout", s.handleLogout)
		r.Get("/forgot-password", s.handleForgotForm)
		r.Post("/forgot-password", s.handleForgot)
		r.Get("/reset-password", s.handleSetPasswordForm)
		r.Post("/reset-password", s.handleSetPassword)

		// Logged-in pages.
		r.Group(func(r chi.Router) {
			r.Use(s.requireUser)

			r.Get("/", s.handleHome)
			r.Get("/live", s.handleLive)

			r.Get("/inbox", s.handleInbox)
			r.Get("/inbox/list", s.handleInboxList)
			r.Get("/inbox/badge", s.handleInboxBadge)
			r.Get("/inbox/{id}", s.handleConversation)
			r.Get("/inbox/{id}/header", s.handleConversationHeader)
			r.Get("/inbox/{id}/thread", s.handleThread)
			r.Post("/inbox/{id}/messages", s.handleReply)
			r.Post("/inbox/{id}/assign", s.handleAssign)
			r.Post("/inbox/{id}/close", s.handleCloseConversation(true))
			r.Post("/inbox/{id}/reopen", s.handleCloseConversation(false))

			r.Get("/contacts", s.handleContacts)
			r.Get("/contacts/{id}", s.handleContact)
			r.Post("/contacts/{id}", s.handleContactUpdate)

			r.Get("/account", s.handleAccount)
			r.Post("/account/profile", s.handleAccountProfile)
			r.Post("/account/password", s.handleAccountPassword)
			r.Get("/account/2fa/setup", s.handleTwoFactorSetupForm)
			r.Post("/account/2fa/setup", s.handleTwoFactorSetup)
			r.Post("/account/sessions/revoke-others", s.handleRevokeOtherSessions)
			r.Post("/account/sessions/{id}/revoke", s.handleRevokeSession)
			r.Get("/account/recovery-codes", s.handleRecoveryCodes)
			r.Post("/account/recovery-codes", s.handleRenewRecoveryCodes)

			r.With(s.require(auth.PermUsersView)).Get("/users", s.handleUsers)
			r.With(s.require(auth.PermUsersManage)).Get("/users/new", s.handleUserNewForm)
			r.With(s.require(auth.PermUsersManage)).Post("/users", s.handleUserInvite)
			r.With(s.require(auth.PermUsersView)).Get("/users/{id}", s.handleUserEditForm)
			r.With(s.require(auth.PermUsersManage)).Post("/users/{id}", s.handleUserUpdate)
			r.With(s.require(auth.PermUsersManage)).Post("/users/{id}/{action}", s.handleUserAction)

			r.With(s.require(auth.PermAuditView)).Get("/audit", s.handleAudit)

			r.With(s.require(auth.PermSettingsManage)).Get("/settings", s.handleSettingsForm)
			r.With(s.require(auth.PermSettingsManage)).Post("/settings", s.handleSettings)
			r.With(s.require(auth.PermSettingsManage)).Post("/settings/widget", s.handleWidgetSettings)

			r.With(s.require(auth.PermSystemView)).Get("/status", s.handleStatusPage)
			r.With(s.require(auth.PermSystemView)).Get("/partials/status", s.handleStatus)
		})
	})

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

func (s *Server) handleStatusPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusOK, templates.StatusPage(s.Version))
}

// handleStatus returns the HTML fragment HTMX swaps into the status page.
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusOK, templates.StatusList(s.runChecks(r.Context())))
}

// runChecks runs every check at the same time, each with a short timeout.
func (s *Server) runChecks(ctx context.Context) []templates.DependencyStatus {
	results := make([]templates.DependencyStatus, len(s.Checks))
	var wg sync.WaitGroup
	for i, c := range s.Checks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			start := time.Now()
			err := c.Run(ctx)
			res := templates.DependencyStatus{Name: c.Name, OK: err == nil, Latency: time.Since(start)}
			if err != nil {
				s.Log.Warn("dependency check failed", "dependency", c.Name, "err", err)
				res.Detail = "not reachable"
			}
			results[i] = res
		}()
	}
	wg.Wait()
	return results
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, status int, c templ.Component) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := c.Render(r.Context(), w); err != nil {
		s.Log.Error("render failed", "path", r.URL.Path, "err", err)
	}
}

func (s *Server) renderError(w http.ResponseWriter, r *http.Request, status int, title, message string) {
	s.render(w, r, status, templates.ErrorPage(title, message))
}

// serverError logs err and shows a generic error page.
func (s *Server) serverError(w http.ResponseWriter, r *http.Request, err error) {
	s.Log.Error("request failed", "path", r.URL.Path, "err", err, "request_id", middleware.GetReqID(r.Context()))
	s.renderError(w, r, http.StatusInternalServerError, "Something went wrong",
		"We couldn't finish that. Please try again in a moment; if it keeps happening, tell your admin.")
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
		s.Log.Info("http request",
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
		// style-src-attr allows only an empty style="" (its SHA-256 hash):
		// htmx copies attributes between elements while swapping, including
		// empty ones the browser leaves on inputs. Any real inline style
		// stays blocked.
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; "+
			"style-src-attr 'unsafe-hashes' 'sha256-47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU='; "+
			"frame-ancestors 'none'; base-uri 'self'; form-action 'self'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("X-Frame-Options", "DENY")
		next.ServeHTTP(w, r)
	})
}
