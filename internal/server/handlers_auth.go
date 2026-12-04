package server

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/wsbkhairulazryy/minochat/internal/auth"
	"github.com/wsbkhairulazryy/minochat/internal/store"
	"github.com/wsbkhairulazryy/minochat/web/templates"
)

const (
	msgRateLimited = "Too many attempts. Wait 15 minutes, then try again."
	msgBadLogin    = "That email and password don't match an account."
)

func formFrom(r *http.Request, fields ...string) templates.Form {
	f := templates.Form{Values: map[string]string{}}
	for _, name := range fields {
		f.Values[name] = strings.TrimSpace(r.PostFormValue(name))
	}
	return f
}

func (s *Server) handleLoginForm(w http.ResponseWriter, r *http.Request) {
	if hasUser(r.Context()) {
		s.redirect(w, r, "/")
		return
	}
	s.render(w, r, http.StatusOK, templates.LoginPage(templates.Form{}, safeNext(r.URL.Query().Get("next"))))
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	f := formFrom(r, "email")
	next := safeNext(r.PostFormValue("next"))
	password := r.PostFormValue("password")

	if f.Value("email") == "" || password == "" {
		f.Error = "Enter your email and password."
		s.render(w, r, http.StatusUnprocessableEntity, templates.LoginPage(f, next))
		return
	}

	res, err := s.Auth.Login(ctx, f.Value("email"), password, clientIP(r))
	switch {
	case errors.Is(err, auth.ErrInvalidCredentials):
		f.Error = msgBadLogin
		s.render(w, r, http.StatusUnprocessableEntity, templates.LoginPage(f, next))
		return
	case errors.Is(err, auth.ErrRateLimited):
		f.Error = msgRateLimited
		s.render(w, r, http.StatusTooManyRequests, templates.LoginPage(f, next))
		return
	case err != nil:
		s.serverError(w, r, err)
		return
	}

	if res.Needs2FA {
		if err := s.Sessions.RenewToken(ctx); err != nil {
			s.serverError(w, r, err)
			return
		}
		s.Sessions.Put(ctx, keyPendingUser, res.User.ID.String())
		s.Sessions.Put(ctx, keyPendingAt, time.Now().Unix())
		s.Sessions.Put(ctx, keyNext, next)
		s.redirect(w, r, "/login/2fa")
		return
	}
	if err := s.startSession(ctx, r, res.User); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.redirect(w, r, next)
}

// pendingUser returns who has given their password but not yet their code.
func (s *Server) pendingUser(r *http.Request) (uuid.UUID, bool) {
	ctx := r.Context()
	at := s.Sessions.GetInt64(ctx, keyPendingAt)
	id, err := uuid.Parse(s.Sessions.GetString(ctx, keyPendingUser))
	if err != nil || time.Since(time.Unix(at, 0)) > pendingTTL {
		return uuid.Nil, false
	}
	return id, true
}

func (s *Server) handleTwoFactorForm(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.pendingUser(r); !ok {
		s.redirect(w, r, "/login")
		return
	}
	s.render(w, r, http.StatusOK, templates.TwoFactorPage(templates.Form{}))
}

func (s *Server) handleTwoFactor(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, ok := s.pendingUser(r)
	if !ok {
		s.flash(ctx, "That took too long. Log in again.")
		s.redirect(w, r, "/login")
		return
	}

	f := templates.Form{}
	u, err := s.Auth.VerifySecondFactor(ctx, id, r.PostFormValue("code"))
	switch {
	case errors.Is(err, auth.ErrInvalidCode):
		f.SetError("code", "That code didn't work. Check the time on your phone is correct, and use the newest code.")
		s.render(w, r, http.StatusUnprocessableEntity, templates.TwoFactorPage(f))
		return
	case errors.Is(err, auth.ErrRateLimited):
		f.Error = msgRateLimited
		s.render(w, r, http.StatusTooManyRequests, templates.TwoFactorPage(f))
		return
	case err != nil:
		s.serverError(w, r, err)
		return
	}

	next := safeNext(s.Sessions.PopString(ctx, keyNext))
	if err := s.startSession(ctx, r, u); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.redirect(w, r, next)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if hasUser(ctx) {
		us := currentSession(ctx)
		if _, err := s.Queries.RevokeUserSession(ctx, store.RevokeUserSessionParams{ID: us.ID, UserID: us.UserID}); err != nil {
			s.serverError(w, r, err)
			return
		}
		s.Auth.RecordLogout(ctx, currentUser(ctx))
	}
	if err := s.Sessions.Destroy(ctx); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.flash(ctx, "You've logged out.")
	s.redirect(w, r, "/login")
}

func (s *Server) handleForgotForm(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusOK, templates.ForgotPasswordPage(templates.Form{}, ""))
}

func (s *Server) handleForgot(w http.ResponseWriter, r *http.Request) {
	f := formFrom(r, "email")
	email := auth.NormalizeEmail(f.Value("email"))
	if msg := auth.ValidateEmail(email); msg != "" {
		f.SetError("email", msg)
		s.render(w, r, http.StatusUnprocessableEntity, templates.ForgotPasswordPage(f, ""))
		return
	}
	err := s.Auth.RequestPasswordReset(r.Context(), email, clientIP(r))
	if errors.Is(err, auth.ErrRateLimited) {
		f.Error = "We've sent several links already. Wait an hour, then try again."
		s.render(w, r, http.StatusTooManyRequests, templates.ForgotPasswordPage(f, ""))
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, templates.ForgotPasswordPage(f, email))
}

func (s *Server) handleSetPasswordForm(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")
	t, u, err := s.Auth.LookupPasswordLink(r.Context(), token)
	if errors.Is(err, auth.ErrInvalidToken) {
		s.render(w, r, http.StatusGone, templates.LinkInvalidPage())
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	invite := t.Purpose == "invite"
	s.render(w, r, http.StatusOK, templates.SetPasswordPage(templates.Form{}, token, invite, u.Name, u.Email))
}

func (s *Server) handleSetPassword(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	token := r.PostFormValue("token")
	password := r.PostFormValue("password")

	t, u, err := s.Auth.LookupPasswordLink(ctx, token)
	if errors.Is(err, auth.ErrInvalidToken) {
		s.render(w, r, http.StatusGone, templates.LinkInvalidPage())
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	invite := t.Purpose == "invite"

	f := templates.Form{}
	if password != r.PostFormValue("confirm") {
		f.SetError("confirm", "The two passwords don't match.")
		s.render(w, r, http.StatusUnprocessableEntity, templates.SetPasswordPage(f, token, invite, u.Name, u.Email))
		return
	}

	_, err = s.Auth.SetPasswordFromLink(ctx, token, password)
	var fe *auth.FieldError
	switch {
	case errors.As(err, &fe):
		f.SetError("password", fe.Message)
		s.render(w, r, http.StatusUnprocessableEntity, templates.SetPasswordPage(f, token, invite, u.Name, u.Email))
		return
	case errors.Is(err, auth.ErrInvalidToken):
		s.render(w, r, http.StatusGone, templates.LinkInvalidPage())
		return
	case err != nil:
		s.serverError(w, r, err)
		return
	}

	// Any session in this browser belonged to the old password.
	if err := s.Sessions.Destroy(ctx); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.flash(ctx, "Your password is set. Log in with it now.")
	s.redirect(w, r, "/login")
}
