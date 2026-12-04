// Package user manages the people who use MinoChat: inviting, editing,
// disabling, and resetting their two-step login.
package user

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wsbkhairulazryy/minochat/internal/audit"
	"github.com/wsbkhairulazryy/minochat/internal/auth"
	"github.com/wsbkhairulazryy/minochat/internal/store"
)

// Errors returned to handlers.
var (
	ErrNotFound   = errors.New("user: not found")
	ErrSelf       = errors.New("user: you can't do this to your own account")
	ErrLastAdmin  = errors.New("user: the organization needs at least one active admin")
	ErrNotInvited = errors.New("user: this person has already set a password")
)

// Input is the editable part of a user.
type Input struct {
	Name  string
	Email string // only used when inviting
	Role  store.UserRole
}

// Service implements the rules.
type Service struct {
	pool *pgxpool.Pool
	auth *auth.Service
}

// NewService creates a Service.
func NewService(pool *pgxpool.Pool, a *auth.Service) *Service {
	return &Service{pool: pool, auth: a}
}

// List returns everyone in the organization.
func (s *Service) List(ctx context.Context, orgID uuid.UUID) ([]store.User, error) {
	return store.New(s.pool).ListUsersByOrganization(ctx, orgID)
}

// Get returns one user from the organization.
func (s *Service) Get(ctx context.Context, orgID, id uuid.UUID) (store.User, error) {
	u, err := store.New(s.pool).GetUserInOrganization(ctx, store.GetUserInOrganizationParams{ID: id, OrganizationID: orgID})
	if errors.Is(err, pgx.ErrNoRows) {
		return u, ErrNotFound
	}
	return u, err
}

func validRole(r store.UserRole) bool {
	for _, role := range auth.Roles {
		if r == role {
			return true
		}
	}
	return false
}

func validateName(name string) error {
	switch n := utf8.RuneCountInString(name); {
	case n == 0:
		return &auth.FieldError{Field: "name", Message: "Enter a name."}
	case n > 100:
		return &auth.FieldError{Field: "name", Message: "Use at most 100 characters."}
	}
	return nil
}

// Invite creates a user without a password and emails them a link to set one.
func (s *Service) Invite(ctx context.Context, actor store.User, in Input) (store.User, error) {
	in.Name = strings.TrimSpace(in.Name)
	in.Email = auth.NormalizeEmail(in.Email)
	if err := validateName(in.Name); err != nil {
		return store.User{}, err
	}
	if msg := auth.ValidateEmail(in.Email); msg != "" {
		return store.User{}, &auth.FieldError{Field: "email", Message: msg}
	}
	if !validRole(in.Role) {
		return store.User{}, &auth.FieldError{Field: "role", Message: "Choose a role."}
	}

	var created store.User
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		u, err := q.CreateUser(ctx, store.CreateUserParams{
			OrganizationID: actor.OrganizationID, Email: in.Email, Name: in.Name, Role: in.Role,
		})
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return &auth.FieldError{Field: "email", Message: "Someone already has an account with this email."}
		}
		if err != nil {
			return err
		}
		if err := s.auth.SendInvite(ctx, tx, u, actor.Name); err != nil {
			return err
		}
		created = u
		return audit.Record(ctx, q, audit.Entry{
			OrgID: actor.OrganizationID, ActorID: &actor.ID, Action: audit.UserInvited,
			TargetType: "user", TargetID: u.ID.String(),
			Meta: map[string]any{"email": u.Email, "role": string(u.Role)},
		})
	})
	return created, err
}

// Update changes a user's name and role.
func (s *Service) Update(ctx context.Context, actor store.User, id uuid.UUID, in Input) (store.User, error) {
	in.Name = strings.TrimSpace(in.Name)
	if err := validateName(in.Name); err != nil {
		return store.User{}, err
	}
	if !validRole(in.Role) {
		return store.User{}, &auth.FieldError{Field: "role", Message: "Choose a role."}
	}

	var updated store.User
	err := s.withOrgLock(ctx, actor.OrganizationID, func(q *store.Queries) error {
		u, err := s.getForUpdate(ctx, q, actor, id)
		if err != nil {
			return err
		}
		if u.Role != in.Role {
			if u.ID == actor.ID {
				return ErrSelf
			}
			if u.Role == store.UserRoleAdmin && u.Status == store.UserStatusActive {
				if err := s.ensureAnotherAdmin(ctx, q, actor.OrganizationID); err != nil {
					return err
				}
			}
		}
		updated, err = q.UpdateUserProfile(ctx, store.UpdateUserProfileParams{ID: u.ID, Name: in.Name, Role: in.Role})
		if err != nil {
			return err
		}
		changes := map[string]any{}
		if u.Name != in.Name {
			changes["name"] = map[string]string{"from": u.Name, "to": in.Name}
		}
		if u.Role != in.Role {
			changes["role"] = map[string]string{"from": string(u.Role), "to": string(in.Role)}
		}
		if len(changes) == 0 {
			return nil
		}
		return audit.Record(ctx, q, audit.Entry{
			OrgID: actor.OrganizationID, ActorID: &actor.ID, Action: audit.UserUpdated,
			TargetType: "user", TargetID: u.ID.String(), Meta: changes,
		})
	})
	return updated, err
}

// SetDisabled disables or re-enables a user. Disabling ends their sessions.
func (s *Service) SetDisabled(ctx context.Context, actor store.User, id uuid.UUID, disabled bool) error {
	return s.withOrgLock(ctx, actor.OrganizationID, func(q *store.Queries) error {
		u, err := s.getForUpdate(ctx, q, actor, id)
		if err != nil {
			return err
		}
		status, action := store.UserStatusActive, audit.UserEnabled
		if disabled {
			status, action = store.UserStatusDisabled, audit.UserDisabled
			if u.ID == actor.ID {
				return ErrSelf
			}
			if u.Role == store.UserRoleAdmin && u.Status == store.UserStatusActive {
				if err := s.ensureAnotherAdmin(ctx, q, actor.OrganizationID); err != nil {
					return err
				}
			}
		}
		if u.Status == status {
			return nil
		}
		if err := q.SetUserStatus(ctx, store.SetUserStatusParams{ID: u.ID, Status: status}); err != nil {
			return err
		}
		if disabled {
			if err := q.RevokePasswordTokens(ctx, u.ID); err != nil {
				return err
			}
		}
		return audit.Record(ctx, q, audit.Entry{
			OrgID: actor.OrganizationID, ActorID: &actor.ID, Action: action,
			TargetType: "user", TargetID: u.ID.String(),
		})
	})
}

// ResetTwoFactor turns off someone's two-step login, for when they lose
// their phone and recovery codes. Their sessions end.
func (s *Service) ResetTwoFactor(ctx context.Context, actor store.User, id uuid.UUID) error {
	return s.withOrgLock(ctx, actor.OrganizationID, func(q *store.Queries) error {
		u, err := s.getForUpdate(ctx, q, actor, id)
		if err != nil {
			return err
		}
		if u.TotpEnabledAt == nil {
			return nil
		}
		if err := q.DisableUserTOTP(ctx, u.ID); err != nil {
			return err
		}
		if err := q.DeleteRecoveryCodes(ctx, u.ID); err != nil {
			return err
		}
		return audit.Record(ctx, q, audit.Entry{
			OrgID: actor.OrganizationID, ActorID: &actor.ID, Action: audit.UserTwoFactorReset,
			TargetType: "user", TargetID: u.ID.String(),
		})
	})
}

// ResendInvite sends a fresh invitation link. Older links stop working.
func (s *Service) ResendInvite(ctx context.Context, actor store.User, id uuid.UUID) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		u, err := s.getForUpdate(ctx, q, actor, id)
		if err != nil {
			return err
		}
		if u.PasswordHash != nil || u.Status != store.UserStatusActive {
			return ErrNotInvited
		}
		if err := s.auth.SendInvite(ctx, tx, u, actor.Name); err != nil {
			return err
		}
		return audit.Record(ctx, q, audit.Entry{
			OrgID: actor.OrganizationID, ActorID: &actor.ID, Action: audit.UserInviteResent,
			TargetType: "user", TargetID: u.ID.String(),
		})
	})
}

// withOrgLock runs fn in a transaction that holds a lock on the
// organization's user list, so two admins can't demote each other at once
// and leave nobody in charge.
func (s *Service) withOrgLock(ctx context.Context, orgID uuid.UUID, fn func(q *store.Queries) error) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "users:"+orgID.String()); err != nil {
			return err
		}
		return fn(store.New(tx))
	})
}

func (s *Service) getForUpdate(ctx context.Context, q *store.Queries, actor store.User, id uuid.UUID) (store.User, error) {
	u, err := q.GetUserInOrganization(ctx, store.GetUserInOrganizationParams{ID: id, OrganizationID: actor.OrganizationID})
	if errors.Is(err, pgx.ErrNoRows) {
		return u, ErrNotFound
	}
	return u, err
}

func (s *Service) ensureAnotherAdmin(ctx context.Context, q *store.Queries, orgID uuid.UUID) error {
	n, err := q.CountActiveAdmins(ctx, orgID)
	if err != nil {
		return err
	}
	if n <= 1 {
		return ErrLastAdmin
	}
	return nil
}
