package server

import (
	"errors"
	"net/http"
	"strings"

	"github.com/wsbkhairulazryy/minochat/internal/auth"
	"github.com/wsbkhairulazryy/minochat/internal/store"
	"github.com/wsbkhairulazryy/minochat/web/templates"
)

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r.Context())
	first := u.Name
	if i := strings.IndexByte(first, ' '); i > 0 {
		first = first[:i]
	}
	s.render(w, r, http.StatusOK, templates.DashboardPage(first))
}

// accountView builds the account page, keeping any form that had errors.
func (s *Server) accountView(r *http.Request, set func(*templates.AccountView)) (templates.AccountView, error) {
	u := currentUser(r.Context())
	v := templates.AccountView{
		Name:        u.Name,
		Email:       u.Email,
		RoleLabel:   auth.RoleLabel(u.Role),
		TwoFactorOn: u.TotpEnabledAt != nil,
		ProfileForm: templates.Form{Values: map[string]string{"name": u.Name}},
	}
	if v.TwoFactorOn {
		n, err := s.Auth.RecoveryCodesLeft(r.Context(), u)
		if err != nil {
			return v, err
		}
		v.CodesLeft = n
	}
	if set != nil {
		set(&v)
	}
	return v, nil
}

func (s *Server) renderAccount(w http.ResponseWriter, r *http.Request, status int, set func(*templates.AccountView)) {
	v, err := s.accountView(r, set)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, status, templates.AccountPage(v))
}

func (s *Server) handleAccount(w http.ResponseWriter, r *http.Request) {
	s.renderAccount(w, r, http.StatusOK, nil)
}

func (s *Server) handleAccountProfile(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := currentUser(ctx)
	f := formFrom(r, "name")
	name := f.Value("name")
	if name == "" || len([]rune(name)) > 100 {
		f.SetError("name", "Enter a name of up to 100 characters.")
		s.renderAccount(w, r, http.StatusUnprocessableEntity, func(v *templates.AccountView) { v.ProfileForm = f })
		return
	}
	if err := s.Queries.UpdateUserName(ctx, store.UpdateUserNameParams{ID: u.ID, Name: name}); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.flash(ctx, "Your name is saved.")
	s.redirect(w, r, "/account")
}

func (s *Server) handleAccountPassword(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	f := templates.Form{}
	fail := func(status int) {
		s.renderAccount(w, r, status, func(v *templates.AccountView) { v.PasswordForm = f })
	}

	next := r.PostFormValue("new_password")
	if next != r.PostFormValue("confirm") {
		f.SetError("confirm", "The two new passwords don't match.")
		fail(http.StatusUnprocessableEntity)
		return
	}

	u, err := s.Auth.ChangePassword(ctx, currentUser(ctx), r.PostFormValue("current_password"), next)
	var fe *auth.FieldError
	switch {
	case errors.Is(err, auth.ErrWrongPassword):
		f.SetError("current_password", "That isn't your current password.")
		fail(http.StatusUnprocessableEntity)
		return
	case errors.As(err, &fe):
		f.SetError(fe.Field, fe.Message)
		fail(http.StatusUnprocessableEntity)
		return
	case errors.Is(err, auth.ErrRateLimited):
		f.Error = msgRateLimited
		fail(http.StatusTooManyRequests)
		return
	case err != nil:
		s.serverError(w, r, err)
		return
	}

	// Other sessions ended with the password change; keep this one.
	if err := s.startSession(ctx, u); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.flash(ctx, "Password changed. You've been logged out on other devices.")
	s.redirect(w, r, "/account")
}

func (s *Server) handleTwoFactorSetupForm(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := currentUser(ctx)
	if u.TotpEnabledAt != nil {
		s.redirect(w, r, "/account")
		return
	}
	enr, err := auth.NewTOTPEnrollment(u.Email)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.Sessions.Put(ctx, keyTOTPSetup, s.Auth.SealSecret(enr.Secret))
	s.render(w, r, http.StatusOK, templates.TwoFactorSetupPage(templates.Form{}, enr.QRDataURI, enr.Secret))
}

func (s *Server) handleTwoFactorSetup(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := currentUser(ctx)
	sealed := s.Sessions.GetString(ctx, keyTOTPSetup)
	secret, err := s.Auth.OpenSecret(sealed)
	if sealed == "" || err != nil {
		s.redirect(w, r, "/account/2fa/setup")
		return
	}

	codes, err := s.Auth.EnableTOTP(ctx, u, secret, r.PostFormValue("code"))
	if errors.Is(err, auth.ErrInvalidCode) || errors.Is(err, auth.ErrRateLimited) {
		f := templates.Form{}
		if errors.Is(err, auth.ErrRateLimited) {
			f.Error = msgRateLimited
		} else {
			f.SetError("code", "That code didn't work. Enter the newest code from your app.")
		}
		// Show the same QR code again so the user doesn't have to re-scan.
		enr, qerr := qrFor(u.Email, secret)
		if qerr != nil {
			s.serverError(w, r, qerr)
			return
		}
		s.render(w, r, http.StatusUnprocessableEntity, templates.TwoFactorSetupPage(f, enr, secret))
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}

	s.Sessions.Remove(ctx, keyTOTPSetup)
	s.Sessions.Put(ctx, keyRecoveryCodes, strings.Join(codes, "\n"))
	s.flash(ctx, "Two-step login is on.")
	s.redirect(w, r, "/account/recovery-codes")
}

func (s *Server) handleTwoFactorDisable(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u, err := s.Auth.DisableTOTP(ctx, currentUser(ctx), r.PostFormValue("password"))
	f := templates.Form{}
	switch {
	case errors.Is(err, auth.ErrWrongPassword):
		f.SetError("password", "That isn't your password.")
		s.renderAccount(w, r, http.StatusUnprocessableEntity, func(v *templates.AccountView) { v.TwoFactorForm = f })
		return
	case errors.Is(err, auth.ErrRateLimited):
		f.Error = msgRateLimited
		s.renderAccount(w, r, http.StatusTooManyRequests, func(v *templates.AccountView) { v.TwoFactorForm = f })
		return
	case err != nil:
		s.serverError(w, r, err)
		return
	}
	if err := s.startSession(ctx, u); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.flash(ctx, "Two-step login is off.")
	s.redirect(w, r, "/account")
}

// handleRecoveryCodes shows newly created codes once.
func (s *Server) handleRecoveryCodes(w http.ResponseWriter, r *http.Request) {
	codes := s.Sessions.PopString(r.Context(), keyRecoveryCodes)
	if codes == "" {
		s.redirect(w, r, "/account")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	s.render(w, r, http.StatusOK, templates.RecoveryCodesPage(strings.Split(codes, "\n")))
}

func (s *Server) handleRenewRecoveryCodes(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	codes, err := s.Auth.RenewRecoveryCodes(ctx, currentUser(ctx))
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.Sessions.Put(ctx, keyRecoveryCodes, strings.Join(codes, "\n"))
	s.redirect(w, r, "/account/recovery-codes")
}

// qrFor rebuilds the QR code image for an existing secret.
func qrFor(email, secret string) (string, error) {
	return auth.TOTPQRCode(email, secret)
}
