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
	keyUserID        = "user_id"
	keyAuthVersion   = "auth_version"
	keyPendingUser   = "pending_2fa_user_id"
	keyPendingAt     = "pending_2fa_at"
	keyNext          = "login_next"
	keyFlash         = "flash"
	keyTOTPSetup     = "totp_setup_secret"
	keyRecoveryCodes = "recovery_codes"
)

// pendingTTL is how long someone has to enter their 2FA code.
const pendingTTL = 5 * time.Minute

// NewSessionManager stores sessions in PostgreSQL. Sessions end after 12
// hours, or after 4 hours without activity, and when the browser closes.
func NewSessionManager(pool *pgxpool.Pool, secureCookie bool) *scs.SessionManager {
	sm := scs.New()
	sm.Store = pgxstore.NewWithCleanupInterval(pool, 10*time.Minute)
	sm.Lifetime = 12 * time.Hour
	sm.IdleTimeout = 4 * time.Hour
	sm.Cookie.Name = "minochat_session"
	sm.Cookie.HttpOnly = true
	sm.Cookie.SameSite = http.SameSiteLaxMode
	sm.Cookie.Secure = secureCookie
	sm.Cookie.Persist = false
	return sm
}

type userKey struct{}

// currentUser returns the logged-in user. Only call it behind requireUser.
func currentUser(ctx context.Context) store.User {
	u, _ := ctx.Value(userKey{}).(store.User)
	return u
}

func hasUser(ctx context.Context) bool {
	_, ok := ctx.Value(userKey{}).(store.User)
	return ok
}

// loadUser finds the logged-in user, if any. A session stops counting if the
// account was disabled or its password or 2FA changed since it started.
func (s *Server) loadUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := audit.WithRequest(r.Context(), clientIP(r), r.UserAgent())

		if idStr := s.Sessions.GetString(ctx, keyUserID); idStr != "" {
			id, _ := uuid.Parse(idStr)
			u, err := s.Queries.GetUserByID(ctx, id)
			switch {
			case err == nil && u.Status == store.UserStatusActive && int(u.AuthVersion) == s.Sessions.GetInt(ctx, keyAuthVersion):
				ctx = context.WithValue(ctx, userKey{}, u)
				ctx = templates.WithViewer(ctx, viewerFor(u))
			case err == nil || errors.Is(err, pgx.ErrNoRows):
				s.Sessions.Remove(ctx, keyUserID)
				s.Sessions.Remove(ctx, keyAuthVersion)
			default:
				s.serverError(w, r, err)
				return
			}
		}
		if msg := s.Sessions.PopString(ctx, keyFlash); msg != "" {
			ctx = templates.WithFlash(ctx, msg)
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func viewerFor(u store.User) *templates.Viewer {
	return &templates.Viewer{
		Name:      u.Name,
		Email:     u.Email,
		RoleLabel: auth.RoleLabel(u.Role),
		CanUsers:  auth.Can(u.Role, auth.PermUsersView),
		CanAudit:  auth.Can(u.Role, auth.PermAuditView),
		CanSystem: auth.Can(u.Role, auth.PermSystemView),
	}
}

// requireUser sends logged-out visitors to the login page and back afterwards.
func (s *Server) requireUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hasUser(r.Context()) {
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

// startSession logs the user in on this browser. A new session token is
// issued so a token planted before login is useless afterwards.
func (s *Server) startSession(ctx context.Context, u store.User) error {
	if err := s.Sessions.RenewToken(ctx); err != nil {
		return err
	}
	s.Sessions.Remove(ctx, keyPendingUser)
	s.Sessions.Remove(ctx, keyPendingAt)
	s.Sessions.Put(ctx, keyUserID, u.ID.String())
	s.Sessions.Put(ctx, keyAuthVersion, int(u.AuthVersion))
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
