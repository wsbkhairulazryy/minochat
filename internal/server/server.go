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

	"github.com/wsbkhairulazryy/minochat/internal/assistant"
	"github.com/wsbkhairulazryy/minochat/internal/auth"
	"github.com/wsbkhairulazryy/minochat/internal/automation"
	"github.com/wsbkhairulazryy/minochat/internal/conversation"
	"github.com/wsbkhairulazryy/minochat/internal/flow"
	"github.com/wsbkhairulazryy/minochat/internal/integration"
	"github.com/wsbkhairulazryy/minochat/internal/knowledge"
	"github.com/wsbkhairulazryy/minochat/internal/monitor"
	"github.com/wsbkhairulazryy/minochat/internal/org"
	"github.com/wsbkhairulazryy/minochat/internal/platform/ratelimit"
	"github.com/wsbkhairulazryy/minochat/internal/platform/storage"
	"github.com/wsbkhairulazryy/minochat/internal/privacy"
	"github.com/wsbkhairulazryy/minochat/internal/realtime"
	"github.com/wsbkhairulazryy/minochat/internal/store"
	"github.com/wsbkhairulazryy/minochat/internal/team"
	"github.com/wsbkhairulazryy/minochat/internal/ticket"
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
	// Simulator serves the WhatsApp simulator at /dev/whatsapp.
	// Development only.
	Simulator bool
	// SimulatorDelay is how long the simulator waits before reporting
	// delivered and read (tests make it short).
	SimulatorDelay time.Duration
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
	Integrations  *integration.Service
	Files         storage.Store
	Knowledge     *knowledge.Service
	Assistant     *assistant.Service
	Teams         *team.Service
	Tickets       *ticket.Service
	Automation    *automation.Service
	Flows         *flow.Service
	Privacy       *privacy.Service
	Watcher       *monitor.Watcher
	// Metrics are served at /metrics to callers with MetricsToken.
	Metrics      *monitor.Metrics
	MetricsToken string
	Hub          realtime.Hub
	Limiter      ratelimit.Limiter
	// BaseURL is this app's public address, used in the widget embed code.
	BaseURL string
}

// Server serves the web app.
type Server struct {
	Deps
	sim *simulator
}

// New creates a Server.
func New(d Deps) *Server {
	return &Server{Deps: d, sim: newSimulator(d.Options.SimulatorDelay)}
}

// Routes returns the app's HTTP handler.
func (s *Server) Routes() http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	// HEAD works wherever GET does (uptime monitors use it).
	r.Use(middleware.GetHead)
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
	r.Handle("/metrics", s.handleMetrics())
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

	// WhatsApp webhooks from Meta: no login; checked by signature.
	r.Get("/webhooks/whatsapp/{id}", s.handleWhatsAppVerify)
	r.Post("/webhooks/whatsapp/{id}", s.handleWhatsAppWebhook)
	if s.Options.Simulator {
		s.mountSimulatorAPI(r)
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
			r.Post("/inbox/{id}/labels", s.handleConversationLabels)
			r.Post("/inbox/{id}/close", s.handleCloseConversation(true))
			r.Post("/inbox/{id}/reopen", s.handleCloseConversation(false))
			r.Post("/inbox/{id}/takeover", s.handleTakeOver)
			r.Post("/inbox/{id}/handback", s.handleHandBack)
			r.Post("/inbox/{id}/suggest", s.handleSuggest)
			r.Post("/inbox/{id}/summary", s.handleSummary)
			r.Get("/inbox/{id}/replies", s.handleRepliesPicker)
			r.Post("/account/availability", s.handleAvailability)

			r.Get("/tickets", s.handleTickets)
			r.Get("/tickets/new", s.handleTicketNew)
			r.Post("/tickets", s.handleTicketCreate)
			r.Get("/tickets/{number}", s.handleTicket)
			r.Post("/tickets/{number}", s.handleTicketUpdate)
			r.Post("/tickets/{number}/comments", s.handleTicketComment)
			r.Post("/tickets/{number}/checklist", s.handleChecklistItem)
			r.Post("/tickets/{number}/stage/complete", s.handleStageComplete)
			r.Post("/tickets/{number}/stage/approve", s.handleStageApprove)
			r.Post("/tickets/{number}/stage/send-back", s.handleStageSendBack)
			r.With(s.require(auth.PermReportsView)).Get("/reports", s.handleReports)
			r.With(s.require(auth.PermReportsView)).Get("/reports/export", s.handleReportExport)
			r.Get("/notifications", s.handleNotifications)
			r.Get("/notifications/badge", s.handleNotificationBadge)

			r.Get("/replies", s.handleSavedReplies)
			r.Group(func(r chi.Router) {
				r.Use(s.require(auth.PermRepliesManage))
				r.Get("/replies/new", s.handleSavedReplyNew)
				r.Post("/replies", s.handleSavedReplySave)
				r.Get("/replies/{id}", s.handleSavedReplyEdit)
				r.Post("/replies/{id}", s.handleSavedReplySave)
				r.Post("/replies/{id}/delete", s.handleSavedReplyDelete)
			})
			r.Get("/inbox/{id}/composer", s.handleComposer)
			r.Get("/inbox/{id}/composer/templates", s.handleComposer)
			r.Get("/inbox/{id}/template-fields", s.handleTemplateFields)
			r.Post("/inbox/{id}/template", s.handleSendTemplate)
			r.Post("/inbox/{id}/messages/{msg}/retry", s.handleRetryMessage)
			r.Get("/media/{id}", s.handleMedia)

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

			r.Group(func(r chi.Router) {
				r.Use(s.require(auth.PermKnowledge))
				r.Get("/knowledge", s.handleKnowledge)
				r.Get("/knowledge/list", s.handleKnowledge)
				r.Post("/knowledge/faq", s.handleKnowledgeFAQ)
				r.Post("/knowledge/text", s.handleKnowledgeText)
				r.Post("/knowledge/upload", s.handleKnowledgeUpload)
				r.Post("/knowledge/samples", s.handleKnowledgeSamples)
				r.Post("/knowledge/reindex", s.handleKnowledgeReindex)
				r.Get("/knowledge/playground", s.handlePlayground)
				r.Post("/knowledge/playground", s.handlePlaygroundAsk)
				r.Get("/knowledge/{id}", s.handleKnowledgeDoc)
				r.Post("/knowledge/{id}/delete", s.handleKnowledgeDelete)
			})

			r.With(s.require(auth.PermSettingsManage)).Get("/settings", s.handleSettingsForm)
			r.With(s.require(auth.PermSettingsManage)).Post("/settings", s.handleSettings)
			r.With(s.require(auth.PermSettingsManage)).Get("/settings/website-chat", s.handleWebsiteChatForm)
			r.With(s.require(auth.PermSettingsManage)).Post("/settings/csat", s.handleCSATSetting)
			r.With(s.require(auth.PermPrivacy)).Get("/settings/privacy", s.handlePrivacySettings)
			r.With(s.require(auth.PermPrivacy)).Post("/settings/privacy", s.handlePrivacySave)
			r.With(s.require(auth.PermPrivacy)).Get("/contacts/{id}/export", s.handleContactExport)
			r.With(s.require(auth.PermPrivacy)).Post("/contacts/{id}/delete", s.handleContactDelete)
			r.With(s.require(auth.PermSettingsManage)).Post("/settings/widget", s.handleWidgetSettings)
			r.Group(func(r chi.Router) {
				r.Use(s.require(auth.PermSettingsManage))
				r.Get("/settings/ai", s.handleAISettings)
				r.Get("/settings/teams", s.handleTeams)
				r.Get("/settings/teams/new", s.handleTeamNew)
				r.Post("/settings/teams", s.handleTeamSave)
				r.Get("/settings/teams/{id}", s.handleTeamEdit)
				r.Post("/settings/teams/{id}", s.handleTeamSave)
				r.Post("/settings/teams/{id}/delete", s.handleTeamDelete)
				r.Post("/settings/routing", s.handleRoutingSave)
				r.Get("/settings/tickets", s.handleTicketSettings)
				r.Get("/settings/automation", s.handleAutomation)
				r.Get("/settings/flows", s.handleFlows)
				r.Get("/settings/flows/new", s.handleFlowNew)
				r.Post("/settings/flows", s.handleFlowSave)
				r.Post("/settings/flows/editor", s.handleFlowRedraw)
				r.Get("/settings/flows/{id}", s.handleFlowEdit)
				r.Post("/settings/flows/{id}", s.handleFlowSave)
				r.Post("/settings/flows/{id}/toggle", s.handleFlowToggle)
				r.Post("/settings/flows/{id}/delete", s.handleFlowDelete)
				r.Get("/settings/automation/new", s.handleRuleNew)
				r.Post("/settings/automation", s.handleRuleSave)
				r.Post("/settings/automation/editor", s.handleRuleRedraw)
				r.Get("/settings/automation/{id}", s.handleRuleEdit)
				r.Post("/settings/automation/{id}", s.handleRuleSave)
				r.Post("/settings/automation/{id}/toggle", s.handleRuleToggle)
				r.Post("/settings/automation/{id}/delete", s.handleRuleDelete)
				r.Post("/settings/tickets/targets", s.handleTicketTargets)
				r.Get("/settings/tickets/processes/new", s.handleProcessNew)
				r.Post("/settings/tickets/processes", s.handleProcessSave)
				r.Post("/settings/tickets/processes/editor", s.handleProcessRedraw)
				r.Get("/settings/tickets/processes/{id}", s.handleProcessEdit)
				r.Post("/settings/tickets/processes/{id}", s.handleProcessSave)
				r.Post("/settings/tickets/processes/{id}/delete", s.handleProcessDelete)
				r.Post("/settings/tickets/categories", s.handleTicketCategoryAdd)
				r.Post("/settings/tickets/categories/suggested", s.handleTicketCategoriesSuggested)
				r.Post("/settings/tickets/categories/{id}/delete", s.handleTicketCategoryDelete)
				r.Post("/settings/ai/gemini", s.handleGeminiSave)
				r.Post("/settings/ai/bot", s.handleAIBotSave)
				r.Get("/settings/integrations", s.handleIntegrations)
				r.Get("/settings/integrations/whatsapp/new", s.handleWhatsAppNew)
				r.Post("/settings/integrations/whatsapp", s.handleWhatsAppSave)
				r.Get("/settings/integrations/{id}", s.handleWhatsAppEdit)
				r.Post("/settings/integrations/{id}", s.handleWhatsAppSave)
				r.Post("/settings/integrations/{id}/test", s.handleWhatsAppTest)
				r.Post("/settings/integrations/{id}/enable", s.handleWhatsAppToggle(true))
				r.Post("/settings/integrations/{id}/disable", s.handleWhatsAppToggle(false))
				if s.Options.Simulator {
					s.mountSimulatorUI(r)
				}
			})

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
	h, err := s.healthView(r)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, templates.StatusPage(s.Version, h))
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
		s.observe(r, ww.Status(), time.Since(start))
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
