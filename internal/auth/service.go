// Package auth handles logging in, passwords, two-step login (TOTP) and
// roles. HTTP handlers live in internal/server; this package has the rules.
package auth

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/mail"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wsbkhairulazryy/minochat/internal/audit"
	mailpkg "github.com/wsbkhairulazryy/minochat/internal/platform/mail"
	"github.com/wsbkhairulazryy/minochat/internal/platform/ratelimit"
	"github.com/wsbkhairulazryy/minochat/internal/platform/secretbox"
	"github.com/wsbkhairulazryy/minochat/internal/store"
)

// Errors the handlers turn into messages.
var (
	ErrInvalidCredentials = errors.New("auth: wrong email or password")
	ErrRateLimited        = errors.New("auth: too many attempts")
	ErrInvalidCode        = errors.New("auth: wrong or expired code")
	ErrInvalidToken       = errors.New("auth: link is invalid or has expired")
	ErrWrongPassword      = errors.New("auth: current password is wrong")
)

// FieldError is a problem with one form field that the user can fix.
type FieldError struct {
	Field   string
	Message string
}

func (e *FieldError) Error() string { return e.Field + ": " + e.Message }

// Outbox queues email as part of a database transaction.
type Outbox interface {
	Enqueue(ctx context.Context, tx pgx.Tx, m mailpkg.Message) error
}

// How long emailed links stay valid.
const (
	ResetLinkTTL  = time.Hour
	InviteLinkTTL = 72 * time.Hour
)

// Service implements the authentication rules.
type Service struct {
	pool    *pgxpool.Pool
	box     *secretbox.Box
	limiter ratelimit.Limiter
	outbox  Outbox
	breach  BreachChecker
	baseURL string
	log     *slog.Logger
	now     func() time.Time
}

// Deps are the Service's collaborators.
type Deps struct {
	Pool    *pgxpool.Pool
	Box     *secretbox.Box
	Limiter ratelimit.Limiter
	Outbox  Outbox
	// Breach checks new passwords against known breaches. Nil skips the check.
	Breach  BreachChecker
	BaseURL string
	Log     *slog.Logger
	// Now overrides the clock, for tests. Nil uses the real time.
	Now func() time.Time
}

// NewService creates a Service.
func NewService(d Deps) *Service {
	now := d.Now
	if now == nil {
		now = time.Now
	}
	return &Service{
		pool: d.Pool, box: d.Box, limiter: d.Limiter, outbox: d.Outbox, breach: d.Breach,
		baseURL: strings.TrimRight(d.BaseURL, "/"), log: d.Log, now: now,
	}
}

func (s *Service) q() *store.Queries { return store.New(s.pool) }

func (s *Service) inTx(ctx context.Context, fn func(tx pgx.Tx, q *store.Queries) error) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return fn(tx, store.New(tx)) })
}

// allow records an attempt and reports whether it is within the limit.
func (s *Service) allow(ctx context.Context, key string, limit int, window time.Duration) bool {
	ok, err := s.limiter.Hit(ctx, key, limit, window)
	if err != nil {
		s.log.Warn("rate limiter unavailable", "err", err)
	}
	return ok
}

// ---- email addresses -----------------------------------------------------

var emailPattern = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[^@\s]+$`)

// NormalizeEmail trims and lower-cases an address.
func NormalizeEmail(email string) string { return strings.ToLower(strings.TrimSpace(email)) }

// ValidateEmail returns a message for the user if the address is unusable.
func ValidateEmail(email string) string {
	if email == "" {
		return "Enter an email address."
	}
	addr, err := mail.ParseAddress(email)
	if err != nil || addr.Address != email || len(email) > 254 || !emailPattern.MatchString(email) {
		return "Enter a valid email address, like name@company.com."
	}
	return ""
}

// ---- logging in ------------------------------------------------------------

// LoginResult says who logged in and whether they still need their 2FA code.
type LoginResult struct {
	User     store.User
	Needs2FA bool
}

// Login checks an email and password. Every failure returns the same
// ErrInvalidCredentials, so the response doesn't reveal which accounts exist.
func (s *Service) Login(ctx context.Context, email, password, ip string) (LoginResult, error) {
	email = NormalizeEmail(email)
	pairKey := "login:pair:" + email + "|" + ip
	if !s.allow(ctx, "login:ip:"+ip, 30, 15*time.Minute) || !s.allow(ctx, pairKey, 5, 15*time.Minute) {
		return LoginResult{}, ErrRateLimited
	}

	u, err := s.q().GetUserByEmail(ctx, email)
	if errors.Is(err, pgx.ErrNoRows) {
		burnPasswordCheck(password)
		return LoginResult{}, ErrInvalidCredentials
	}
	if err != nil {
		return LoginResult{}, err
	}

	fail := func(reason string) (LoginResult, error) {
		s.recordFailure(ctx, u, reason)
		return LoginResult{}, ErrInvalidCredentials
	}
	if u.PasswordHash == nil {
		burnPasswordCheck(password)
		return fail("no_password_yet")
	}
	ok, rehash, err := CheckPassword(password, *u.PasswordHash)
	if err != nil {
		return LoginResult{}, err
	}
	if !ok {
		return fail("wrong_password")
	}
	if u.Status != store.UserStatusActive {
		return fail("account_disabled")
	}

	if rehash {
		if h, err := HashPassword(password); err == nil {
			_ = s.q().RehashUserPassword(ctx, store.RehashUserPasswordParams{ID: u.ID, PasswordHash: &h})
		}
	}
	_ = s.limiter.Reset(ctx, pairKey)

	if u.TotpEnabledAt != nil {
		return LoginResult{User: u, Needs2FA: true}, nil
	}
	if err := s.finishLogin(ctx, u, "password"); err != nil {
		return LoginResult{}, err
	}
	return LoginResult{User: u}, nil
}

// VerifySecondFactor checks an authenticator code or a recovery code for a
// user who has already given the right password.
func (s *Service) VerifySecondFactor(ctx context.Context, userID uuid.UUID, code string) (store.User, error) {
	limitKey := "2fa:" + userID.String()
	if !s.allow(ctx, limitKey, 5, 15*time.Minute) {
		return store.User{}, ErrRateLimited
	}
	u, err := s.q().GetUserByID(ctx, userID)
	if err != nil {
		return store.User{}, err
	}
	if u.Status != store.UserStatusActive || u.TotpEnabledAt == nil {
		return store.User{}, ErrInvalidCode
	}

	secret, err := s.openTOTPSecret(u)
	if err != nil {
		return store.User{}, err
	}
	if step, ok := MatchTOTP(secret, code, s.now()); ok {
		n, err := s.q().AdvanceUserTOTPStep(ctx, store.AdvanceUserTOTPStepParams{ID: u.ID, Step: step})
		if err != nil {
			return store.User{}, err
		}
		if n == 0 { // this code was already used
			s.recordFailure(ctx, u, "reused_2fa_code")
			return store.User{}, ErrInvalidCode
		}
		_ = s.limiter.Reset(ctx, limitKey) // only failures count towards the limit
		return u, s.finishLogin(ctx, u, "authenticator")
	}

	if len(NormalizeRecoveryCode(code)) == 10 {
		var used bool
		err := s.inTx(ctx, func(_ pgx.Tx, q *store.Queries) error {
			n, err := q.UseRecoveryCode(ctx, store.UseRecoveryCodeParams{UserID: u.ID, CodeHash: HashRecoveryCode(code)})
			if err != nil || n == 0 {
				return err
			}
			used = true
			return audit.Record(ctx, q, audit.Entry{OrgID: u.OrganizationID, ActorID: &u.ID, Action: audit.RecoveryCodeUsed})
		})
		if err != nil {
			return store.User{}, err
		}
		if used {
			_ = s.limiter.Reset(ctx, limitKey)
			return u, s.finishLogin(ctx, u, "recovery_code")
		}
	}

	s.recordFailure(ctx, u, "wrong_2fa_code")
	return store.User{}, ErrInvalidCode
}

func (s *Service) finishLogin(ctx context.Context, u store.User, method string) error {
	return s.inTx(ctx, func(_ pgx.Tx, q *store.Queries) error {
		if err := q.TouchUserLogin(ctx, u.ID); err != nil {
			return err
		}
		return audit.Record(ctx, q, audit.Entry{
			OrgID: u.OrganizationID, ActorID: &u.ID, Action: audit.LoginSucceeded,
			Meta: map[string]any{"method": method},
		})
	})
}

func (s *Service) recordFailure(ctx context.Context, u store.User, reason string) {
	err := audit.Record(ctx, s.q(), audit.Entry{
		OrgID: u.OrganizationID, ActorID: &u.ID, Action: audit.LoginFailed,
		Meta: map[string]any{"reason": reason},
	})
	if err != nil {
		s.log.Error("audit log write failed", "err", err)
	}
}

// RecordLogout notes a logout in the audit log.
func (s *Service) RecordLogout(ctx context.Context, u store.User) {
	if err := audit.Record(ctx, s.q(), audit.Entry{OrgID: u.OrganizationID, ActorID: &u.ID, Action: audit.Logout}); err != nil {
		s.log.Error("audit log write failed", "err", err)
	}
}

// ---- emailed password links -------------------------------------------------

// RequestPasswordReset emails a reset link if the address belongs to an
// active account. It returns nil either way, so callers can't learn which
// addresses exist.
func (s *Service) RequestPasswordReset(ctx context.Context, email, ip string) error {
	email = NormalizeEmail(email)
	if !s.allow(ctx, "reset:ip:"+ip, 10, time.Hour) || !s.allow(ctx, "reset:email:"+email, 3, time.Hour) {
		return ErrRateLimited
	}
	u, err := s.q().GetUserByEmail(ctx, email)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && u.Status != store.UserStatusActive) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.inTx(ctx, func(tx pgx.Tx, q *store.Queries) error {
		link, err := s.issueLink(ctx, q, u, store.PasswordTokenPurposeReset)
		if err != nil {
			return err
		}
		msg := mailpkg.Message{
			To:      u.Email,
			Subject: "Reset your MinoChat password",
			Text: fmt.Sprintf("Hi %s,\n\n"+
				"Someone asked to reset the password for your MinoChat account (%s). "+
				"To choose a new password, open this link within 1 hour:\n\n%s\n\n"+
				"If this wasn't you, you can ignore this email. Your password won't change.\n",
				u.Name, u.Email, link),
		}
		if err := s.outbox.Enqueue(ctx, tx, msg); err != nil {
			return err
		}
		return audit.Record(ctx, q, audit.Entry{
			OrgID: u.OrganizationID, ActorID: &u.ID, Action: audit.PasswordResetRequest,
			TargetType: "user", TargetID: u.ID.String(),
		})
	})
}

// SendInvite emails an invitation link to a user who has no password yet.
// It runs inside the caller's transaction.
func (s *Service) SendInvite(ctx context.Context, tx pgx.Tx, u store.User, inviterName string) error {
	q := store.New(tx)
	org, err := q.GetOrganization(ctx, u.OrganizationID)
	if err != nil {
		return err
	}
	link, err := s.issueLink(ctx, q, u, store.PasswordTokenPurposeInvite)
	if err != nil {
		return err
	}
	return s.outbox.Enqueue(ctx, tx, mailpkg.Message{
		To:      u.Email,
		Subject: fmt.Sprintf("You're invited to %s on MinoChat", org.Name),
		Text: fmt.Sprintf("Hi %s,\n\n"+
			"%s has invited you to %s on MinoChat. "+
			"To set your password and log in, open this link within 3 days:\n\n%s\n",
			u.Name, inviterName, org.Name, link),
	})
}

// issueLink revokes the user's earlier links and creates a new one.
func (s *Service) issueLink(ctx context.Context, q *store.Queries, u store.User, purpose store.PasswordTokenPurpose) (string, error) {
	if err := q.RevokePasswordTokens(ctx, u.ID); err != nil {
		return "", err
	}
	ttl := ResetLinkTTL
	if purpose == store.PasswordTokenPurposeInvite {
		ttl = InviteLinkTTL
	}
	token, hash := NewToken()
	if _, err := q.CreatePasswordToken(ctx, store.CreatePasswordTokenParams{
		UserID: u.ID, TokenHash: hash, Purpose: purpose, ExpiresAt: s.now().Add(ttl),
	}); err != nil {
		return "", err
	}
	return s.baseURL + "/reset-password?token=" + url.QueryEscape(token), nil
}

// LookupPasswordLink finds the user a still-valid link belongs to.
func (s *Service) LookupPasswordLink(ctx context.Context, token string) (store.PasswordToken, store.User, error) {
	if token == "" {
		return store.PasswordToken{}, store.User{}, ErrInvalidToken
	}
	t, err := s.q().GetUsablePasswordToken(ctx, HashToken(token))
	if errors.Is(err, pgx.ErrNoRows) {
		return t, store.User{}, ErrInvalidToken
	}
	if err != nil {
		return t, store.User{}, err
	}
	u, err := s.q().GetUserByID(ctx, t.UserID)
	if err != nil {
		return t, u, err
	}
	if u.Status != store.UserStatusActive {
		return t, u, ErrInvalidToken
	}
	return t, u, nil
}

// SetPasswordFromLink sets a new password using an emailed link. All of the
// user's other sessions and links stop working.
func (s *Service) SetPasswordFromLink(ctx context.Context, token, password string) (store.User, error) {
	t, u, err := s.LookupPasswordLink(ctx, token)
	if err != nil {
		return u, err
	}
	if err := s.checkNewPassword(ctx, "password", password, u.Email); err != nil {
		return u, err
	}
	hash, err := HashPassword(password)
	if err != nil {
		return u, err
	}
	err = s.inTx(ctx, func(_ pgx.Tx, q *store.Queries) error {
		n, err := q.UsePasswordToken(ctx, t.ID)
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrInvalidToken // used by a parallel request
		}
		if err := q.RevokePasswordTokens(ctx, u.ID); err != nil {
			return err
		}
		if err := q.SetUserPassword(ctx, store.SetUserPasswordParams{ID: u.ID, PasswordHash: &hash}); err != nil {
			return err
		}
		return audit.Record(ctx, q, audit.Entry{
			OrgID: u.OrganizationID, ActorID: &u.ID, Action: audit.PasswordSet,
			TargetType: "user", TargetID: u.ID.String(),
			Meta: map[string]any{"link": string(t.Purpose)},
		})
	})
	return u, err
}

// checkNewPassword applies the length rules and, if configured, refuses
// passwords seen in data breaches. If the breach service can't be reached,
// the password is allowed: an outage shouldn't stop people logging in.
func (s *Service) checkNewPassword(ctx context.Context, field, password, email string) error {
	if msg := ValidatePassword(password, email); msg != "" {
		return &FieldError{Field: field, Message: msg}
	}
	if s.breach == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	breached, err := s.breach.Breached(ctx, password)
	if err != nil {
		s.log.Warn("breached-password check unavailable; allowing password", "err", err)
		return nil
	}
	if breached {
		return &FieldError{Field: field, Message: "This password has appeared in a data breach, so attackers try it first. Choose a different one."}
	}
	return nil
}

// ---- account settings -------------------------------------------------------

// ChangePassword replaces the password after checking the current one.
// It returns the updated user: other sessions end, so the caller must
// refresh the current session with the new AuthVersion.
func (s *Service) ChangePassword(ctx context.Context, u store.User, current, next string) (store.User, error) {
	if !s.allow(ctx, "password-change:"+u.ID.String(), 10, 15*time.Minute) {
		return u, ErrRateLimited
	}
	if err := s.CheckCurrentPassword(u, current); err != nil {
		return u, err
	}
	if err := s.checkNewPassword(ctx, "new_password", next, u.Email); err != nil {
		return u, err
	}
	hash, err := HashPassword(next)
	if err != nil {
		return u, err
	}
	err = s.inTx(ctx, func(_ pgx.Tx, q *store.Queries) error {
		if err := q.SetUserPassword(ctx, store.SetUserPasswordParams{ID: u.ID, PasswordHash: &hash}); err != nil {
			return err
		}
		return audit.Record(ctx, q, audit.Entry{OrgID: u.OrganizationID, ActorID: &u.ID, Action: audit.PasswordChanged})
	})
	if err != nil {
		return u, err
	}
	return s.q().GetUserByID(ctx, u.ID)
}

// CheckCurrentPassword confirms the user's password before a sensitive change.
func (s *Service) CheckCurrentPassword(u store.User, password string) error {
	if u.PasswordHash == nil {
		return ErrWrongPassword
	}
	ok, _, err := CheckPassword(password, *u.PasswordHash)
	if err != nil {
		return err
	}
	if !ok {
		return ErrWrongPassword
	}
	return nil
}

// SealSecret encrypts an authenticator secret so it can wait in the session
// while the user confirms it.
func (s *Service) SealSecret(secret string) string {
	return base64.StdEncoding.EncodeToString(s.box.Seal([]byte(secret)))
}

// OpenSecret reverses SealSecret.
func (s *Service) OpenSecret(sealed string) (string, error) {
	b, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil {
		return "", err
	}
	plain, err := s.box.Open(b)
	return string(plain), err
}

func (s *Service) openTOTPSecret(u store.User) (string, error) {
	plain, err := s.box.Open(u.TotpSecretEnc)
	if err != nil {
		return "", fmt.Errorf("decrypt 2FA secret (was APP_SECRET_KEY changed?): %w", err)
	}
	return string(plain), nil
}

// EnableTOTP turns on two-step login once the user proves their app works,
// or moves it to a new app, and returns new recovery codes to show once.
func (s *Service) EnableTOTP(ctx context.Context, u store.User, secret, code string) ([]string, error) {
	if !s.allow(ctx, "2fa-setup:"+u.ID.String(), 10, 15*time.Minute) {
		return nil, ErrRateLimited
	}
	step, ok := MatchTOTP(secret, code, s.now())
	if !ok {
		return nil, ErrInvalidCode
	}
	var codes []string
	err := s.inTx(ctx, func(_ pgx.Tx, q *store.Queries) error {
		if err := q.EnableUserTOTP(ctx, store.EnableUserTOTPParams{
			ID: u.ID, TotpSecretEnc: s.box.Seal([]byte(secret)), TotpLastStep: step,
		}); err != nil {
			return err
		}
		var err error
		if codes, err = replaceRecoveryCodes(ctx, q, u.ID); err != nil {
			return err
		}
		action := audit.TwoFactorEnabled
		if u.TotpEnabledAt != nil {
			action = audit.TwoFactorChanged
		}
		return audit.Record(ctx, q, audit.Entry{OrgID: u.OrganizationID, ActorID: &u.ID, Action: action})
	})
	return codes, err
}

// RenewRecoveryCodes replaces the user's recovery codes.
func (s *Service) RenewRecoveryCodes(ctx context.Context, u store.User) ([]string, error) {
	if u.TotpEnabledAt == nil {
		return nil, errors.New("auth: two-step login is off")
	}
	var codes []string
	err := s.inTx(ctx, func(_ pgx.Tx, q *store.Queries) error {
		var err error
		if codes, err = replaceRecoveryCodes(ctx, q, u.ID); err != nil {
			return err
		}
		return audit.Record(ctx, q, audit.Entry{OrgID: u.OrganizationID, ActorID: &u.ID, Action: audit.RecoveryCodesRenewed})
	})
	return codes, err
}

// RecoveryCodesLeft counts the user's unused recovery codes.
func (s *Service) RecoveryCodesLeft(ctx context.Context, u store.User) (int64, error) {
	return s.q().CountUnusedRecoveryCodes(ctx, u.ID)
}

func replaceRecoveryCodes(ctx context.Context, q *store.Queries, userID uuid.UUID) ([]string, error) {
	if err := q.DeleteRecoveryCodes(ctx, userID); err != nil {
		return nil, err
	}
	codes := make([]string, RecoveryCodeCount)
	for i := range codes {
		codes[i] = NewRecoveryCode()
		if err := q.CreateRecoveryCode(ctx, store.CreateRecoveryCodeParams{
			UserID: userID, CodeHash: HashRecoveryCode(codes[i]),
		}); err != nil {
			return nil, err
		}
	}
	return codes, nil
}

// ---- first admin -----------------------------------------------------------

// CreateAdmin creates an organization (if needed) and an admin without a
// password, and returns a link where they set one. Used by `app create-admin`.
func (s *Service) CreateAdmin(ctx context.Context, orgName, name, email string) (string, error) {
	email = NormalizeEmail(email)
	name = strings.TrimSpace(name)
	orgName = strings.TrimSpace(orgName)
	if msg := ValidateEmail(email); msg != "" {
		return "", errors.New(msg)
	}
	if name == "" || orgName == "" {
		return "", errors.New("name and organization are required")
	}
	slug := Slugify(orgName)

	var link string
	err := s.inTx(ctx, func(_ pgx.Tx, q *store.Queries) error {
		if _, err := q.GetUserByEmail(ctx, email); err == nil {
			return fmt.Errorf("a user with email %s already exists", email)
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		org, err := q.GetOrganizationBySlug(ctx, slug)
		if errors.Is(err, pgx.ErrNoRows) {
			org, err = q.CreateOrganization(ctx, store.CreateOrganizationParams{
				Name: orgName, Slug: slug, Timezone: "Asia/Kuala_Lumpur",
			})
		}
		if err != nil {
			return err
		}
		u, err := q.CreateUser(ctx, store.CreateUserParams{
			OrganizationID: org.ID, Email: email, Name: name, Role: store.UserRoleAdmin,
		})
		if err != nil {
			return err
		}
		if link, err = s.issueLink(ctx, q, u, store.PasswordTokenPurposeInvite); err != nil {
			return err
		}
		return audit.Record(ctx, q, audit.Entry{
			OrgID: org.ID, Action: audit.AdminBootstrapped, TargetType: "user", TargetID: u.ID.String(),
		})
	})
	return link, err
}

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

// Slugify turns "Mino Chat Sdn. Bhd." into "mino-chat-sdn-bhd".
func Slugify(s string) string {
	return strings.Trim(nonSlug.ReplaceAllString(strings.ToLower(s), "-"), "-")
}
