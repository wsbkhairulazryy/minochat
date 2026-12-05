// Package team manages teams (queues of agents for groups of topics) and the
// company's routing settings.
package team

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

// ErrNotFound means there's no such team in the organization.
var ErrNotFound = errors.New("team: not found")

// MaxTeams keeps the routing prompt short and the choice meaningful.
const MaxTeams = 20

// Service manages teams.
type Service struct {
	pool *pgxpool.Pool
}

// NewService creates a Service.
func NewService(pool *pgxpool.Pool) *Service { return &Service{pool: pool} }

// Team is a team and its members.
type Team struct {
	store.Team
	Members []store.ListTeamMembershipsRow
}

// List returns every team with its members.
func (s *Service) List(ctx context.Context, orgID uuid.UUID) ([]Team, error) {
	q := store.New(s.pool)
	rows, err := q.ListTeams(ctx, orgID)
	if err != nil {
		return nil, err
	}
	members, err := q.ListTeamMemberships(ctx, orgID)
	if err != nil {
		return nil, err
	}
	out := make([]Team, len(rows))
	for i, r := range rows {
		out[i].Team = store.Team{ID: r.ID, OrganizationID: r.OrganizationID, Name: r.Name, Description: r.Description,
			CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}
		for _, m := range members {
			if m.TeamID == r.ID {
				out[i].Members = append(out[i].Members, m)
			}
		}
	}
	return out, nil
}

// Get returns one team with its members.
func (s *Service) Get(ctx context.Context, orgID, id uuid.UUID) (Team, error) {
	all, err := s.List(ctx, orgID)
	if err != nil {
		return Team{}, err
	}
	for _, t := range all {
		if t.ID == id {
			return t, nil
		}
	}
	return Team{}, ErrNotFound
}

// Input is the team form.
type Input struct {
	Name        string
	Description string
	Members     []uuid.UUID
}

func (in *Input) clean() error {
	in.Name = strings.TrimSpace(in.Name)
	in.Description = strings.TrimSpace(in.Description)
	switch {
	case in.Name == "" || utf8.RuneCountInString(in.Name) > 60:
		return &auth.FieldError{Field: "name", Message: "Give the team a name of up to 60 characters."}
	case utf8.RuneCountInString(in.Description) < 10:
		return &auth.FieldError{Field: "description", Message: "Describe what customers ask this team about. The AI assistant uses it to send them conversations."}
	case utf8.RuneCountInString(in.Description) > 500:
		return &auth.FieldError{Field: "description", Message: "Keep it under 500 characters."}
	}
	return nil
}

// Save creates a team (id nil) or updates one, with its members.
func (s *Service) Save(ctx context.Context, actor store.User, id *uuid.UUID, in Input) (store.Team, error) {
	if err := in.clean(); err != nil {
		return store.Team{}, err
	}
	var t store.Team
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		var err error
		action := audit.TeamUpdated
		if id == nil {
			teams, err := q.ListTeams(ctx, actor.OrganizationID)
			if err != nil {
				return err
			}
			if len(teams) >= MaxTeams {
				return &auth.FieldError{Field: "name", Message: "You already have the most teams allowed (20)."}
			}
			t, err = q.CreateTeam(ctx, store.CreateTeamParams{OrganizationID: actor.OrganizationID, Name: in.Name, Description: in.Description})
			if err != nil {
				return err
			}
			action = audit.TeamCreated
		} else {
			t, err = q.UpdateTeam(ctx, store.UpdateTeamParams{ID: *id, OrganizationID: actor.OrganizationID, Name: in.Name, Description: in.Description})
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			if err != nil {
				return err
			}
		}
		if err := q.ClearTeamMembers(ctx, t.ID); err != nil {
			return err
		}
		var names []string
		for _, uid := range in.Members {
			u, err := q.GetUserInOrganization(ctx, store.GetUserInOrganizationParams{ID: uid, OrganizationID: actor.OrganizationID})
			if err != nil {
				continue // not ours; ignore
			}
			if err := q.AddTeamMember(ctx, store.AddTeamMemberParams{TeamID: t.ID, UserID: uid}); err != nil {
				return err
			}
			names = append(names, u.Name)
		}
		return audit.Record(ctx, q, audit.Entry{
			OrgID: actor.OrganizationID, ActorID: &actor.ID, Action: action, TargetType: "team", TargetID: t.ID.String(),
			Meta: map[string]any{"name": t.Name, "members": strings.Join(names, ", ")},
		})
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return t, &auth.FieldError{Field: "name", Message: "There's already a team with that name."}
	}
	return t, err
}

// Delete removes a team. Its conversations move to the general queue.
func (s *Service) Delete(ctx context.Context, actor store.User, id uuid.UUID) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		t, err := q.GetTeam(ctx, store.GetTeamParams{ID: id, OrganizationID: actor.OrganizationID})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if _, err := q.DeleteTeam(ctx, store.DeleteTeamParams{ID: id, OrganizationID: actor.OrganizationID}); err != nil {
			return err
		}
		return audit.Record(ctx, q, audit.Entry{
			OrgID: actor.OrganizationID, ActorID: &actor.ID, Action: audit.TeamDeleted, TargetType: "team", TargetID: id.String(),
			Meta: map[string]any{"name": t.Name},
		})
	})
}

// SaveRouting changes automatic assignment.
func (s *Service) SaveRouting(ctx context.Context, actor store.User, autoAssign bool, maxChats int) (store.Organization, error) {
	if maxChats < 1 || maxChats > 50 {
		return store.Organization{}, &auth.FieldError{Field: "max_chats", Message: "Choose a number from 1 to 50."}
	}
	var o store.Organization
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		var err error
		o, err = q.UpdateRoutingSettings(ctx, store.UpdateRoutingSettingsParams{
			ID: actor.OrganizationID, AutoAssign: autoAssign, MaxChatsPerAgent: int32(maxChats),
		})
		if err != nil {
			return err
		}
		on := "off"
		if autoAssign {
			on = "on"
		}
		return audit.Record(ctx, q, audit.Entry{
			OrgID: actor.OrganizationID, ActorID: &actor.ID, Action: audit.RoutingUpdated, TargetType: "organization",
			TargetID: actor.OrganizationID.String(), Meta: map[string]any{"automatic assignment": on, "most open per agent": maxChats},
		})
	})
	return o, err
}
