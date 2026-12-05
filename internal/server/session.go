package server

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/alexedwards/scs/pgxstore"
	"github.com/alexedwards/scs/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wsbkhairulazryy/minochat/internal/audit"
	"github.com/wsbkhairulazryy/minochat/internal/auth"
	"github.com/wsbkhairulazryy/minochat/internal/store"
	"github.com/wsbkhairulazryy/minochat/web/templates"
)

// Session keys.
const (
	keySessionID     = "user_session_id"
	keyPendingUser   = "pending_2fa_user_id"
	keyPendingAt     = "pending_2fa_at"
	keyNext          = "login_next"
	keyFlash         = "flash"
	keyTOTPSetup     = "totp_setup_secret"
	keyRecoveryCodes = "recovery_codes"
)

// pendingTTL is how long someone has to enter their 2FA code.
const pendingTTL = 5 * time.Minute

// sessionLifetime is how long a login lasts, whatever the activity.
const sessionLifetime = 12 * time.Hour

// NewSessionManager stores cookie sessions in PostgreSQL. A login lasts 12
// hours, including across browser restarts.
func NewSessionManager(pool *pgxpool.Pool, secureCookie bool) *scs.SessionManager {
	sm := scs.New()
	sm.Store = pgxstore.NewWithCleanupInterval(pool, 10*time.Minute)
	sm.Lifetime = sessionLifetime
	sm.Cookie.Name = "minochat_session"
	sm.Cookie.HttpOnly = true
	sm.Cookie.SameSite = http.SameSiteLaxMode
	sm.Cookie.Secure = secureCookie
	sm.Cookie.Persist = true
	return sm
}

type userKey struct{}
type orgKey struct{}
type sessionKey struct{}

// currentUser returns the logged-in user. Only call it behind requireUser.
func currentUser(ctx context.Context) store.User {
	u, _ := ctx.Value(userKey{}).(store.User)
	return u
}

// currentOrg returns the logged-in user's organization.
func currentOrg(ctx context.Context) store.Organization {
	o, _ := ctx.Value(orgKey{}).(store.Organization)
	return o
}

// currentSession returns the logged-in browser's session record.
func currentSession(ctx context.Context) store.UserSession {
	us, _ := ctx.Value(sessionKey{}).(store.UserSession)
	return us
}

func hasUser(ctx context.Context) bool {
	_, ok := ctx.Value(userKey{}).(store.User)
	return ok
}

// loadUser finds the logged-in user, if any. A session stops counting once
// it expires or is logged out from another device, or when the account is
// disabled or its password or 2FA is reset.
func (s *Server) loadUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := audit.WithRequest(r.Context(), clientIP(r), r.UserAgent())

		if idStr := s.Sessions.GetString(ctx, keySessionID); idStr != "" {
			id, _ := uuid.Parse(idStr)
			row, err := s.Queries.GetSessionUser(ctx, id)
			switch {
			case err == nil:
				ctx = context.WithValue(ctx, userKey{}, row.User)
				ctx = context.WithValue(ctx, orgKey{}, row.Organization)
				ctx = context.WithValue(ctx, sessionKey{}, row.UserSession)
				ctx = templates.WithViewer(ctx, viewerFor(row.User))
				if err := s.Queries.TouchUserSession(ctx, store.TouchUserSessionParams{ID: id, Ip: clientIP(r)}); err != nil {
					s.Log.Warn("session touch failed", "err", err)
				}
			case errors.Is(err, pgx.ErrNoRows):
				s.Sessions.Remove(ctx, keySessionID)
			default:
				s.serverError(w, r, err)
				return
			}
		}
		// Only full pages show (and so use up) the one-time message. Streams
		// and partial updates must never change the session: a long-lived
		// stream would save its stale copy when it ends, which could undo a
		// logout that happened meanwhile.
		if showsFlash(r) {
			if msg := s.Sessions.PopString(ctx, keyFlash); msg != "" {
				ctx = templates.WithFlash(ctx, msg)
			}
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func showsFlash(r *http.Request) bool {
	if r.URL.Path == "/live" {
		return false
	}
	return r.Header.Get("HX-Request") == "" || r.Header.Get("HX-Boosted") != ""
}

func viewerFor(u store.User) *templates.Viewer {
	return &templates.Viewer{
		Name:         u.Name,
		Email:        u.Email,
		RoleLabel:    auth.RoleLabel(u.Role),
		CanUsers:     auth.Can(u.Role, auth.PermUsersView),
		CanAudit:     auth.Can(u.Role, auth.PermAuditView),
		CanSystem:    auth.Can(u.Role, auth.PermSystemView),
		CanSettings:  auth.Can(u.Role, auth.PermSettingsManage),
		CanKnowledge: auth.Can(u.Role, auth.PermKnowledge),
		CanReplies:   auth.Can(u.Role, auth.PermRepliesManage),
		CanReports:   auth.Can(u.Role, auth.PermReportsView),
		Available:    u.Availability == store.UserAvailabilityAvailable,
		Must2FA:      u.TotpEnabledAt == nil,
	}
}

// twoFactorSetupPaths are the only pages someone without two-step login can
// open; everything else sends them to set it up first.
var twoFactorSetupPaths = map[string]bool{
	"/account/2fa/setup":      true,
	"/account/recovery-codes": true,
}

// requireUser sends logged-out visitors to the login page and back
// afterwards. Two-step login is required for everyone, so people who haven't
// set it up are sent to do that first.
func (s *Server) requireUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hasUser(r.Context()) {
			if currentUser(r.Context()).TotpEnabledAt == nil && !twoFactorSetupPaths[r.URL.Path] {
				s.redirect(w, r, "/account/2fa/setup")
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		target := "/login"
		if r.Method == http.MethodGet && r.URL.Path != "/" && r.Header.Get("HX-Request") == "" {
			target += "?next=" + url.QueryEscape(r.URL.RequestURI())
		}
		s.redirect(w, r, target)
	})
}

// require allows only roles with the permission.
func (s *Server) require(p auth.Permission) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !auth.Can(currentUser(r.Context()).Role, p) {
				s.renderError(w, r, http.StatusForbidden, "You don't have access to this page",
					"Your role doesn't include this. If you need it, ask an admin.")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// startSession logs the user in on this browser and records the device.
// A new cookie token is issued so a token planted before login is useless
// afterwards. Call it again after the user's auth_version changes (password
// or 2FA change) to keep this browser logged in.
func (s *Server) startSession(ctx context.Context, r *http.Request, u store.User) error {
	if err := s.Sessions.RenewToken(ctx); err != nil {
		return err
	}
	ua := r.UserAgent()
	if len(ua) > 255 {
		ua = ua[:255]
	}
	row, err := s.Queries.CreateUserSession(ctx, store.CreateUserSessionParams{
		UserID: u.ID, AuthVersion: u.AuthVersion, Ip: clientIP(r), UserAgent: ua,
		ExpiresAt: time.Now().Add(sessionLifetime),
	})
	if err != nil {
		return err
	}
	// The record of the previous login on this browser, if any, is replaced.
	if old := currentSession(ctx); old.ID != uuid.Nil {
		_, _ = s.Queries.RevokeUserSession(ctx, store.RevokeUserSessionParams{ID: old.ID, UserID: old.UserID})
	}
	s.Sessions.Remove(ctx, keyPendingUser)
	s.Sessions.Remove(ctx, keyPendingAt)
	s.Sessions.Put(ctx, keySessionID, row.ID.String())
	return nil
}

// flash shows a one-time message on the next page.
func (s *Server) flash(ctx context.Context, msg string) {
	s.Sessions.Put(ctx, keyFlash, msg)
}

// redirect works for normal requests and HTMX requests alike.
func (s *Server) redirect(w http.ResponseWriter, r *http.Request, target string) {
	if r.Header.Get("HX-Request") != "" && r.Header.Get("HX-Boosted") == "" {
		w.Header().Set("HX-Redirect", target)
		w.WriteHeader(http.StatusOK)
		return
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// safeNext only allows paths on this site, so the login page can't be used
// to send people to another website.
func safeNext(next string) string {
	if next == "" || !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.HasPrefix(next, "/\\") {
		return "/"
	}
	u, err := url.Parse(next)
	if err != nil || u.Host != "" || u.Scheme != "" {
		return "/"
	}
	return next
}

// clientIP is the address the request came from. With TrustProxyHeaders,
// chi's RealIP middleware has already replaced RemoteAddr.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
