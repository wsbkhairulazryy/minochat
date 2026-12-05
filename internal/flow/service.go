package flow

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wsbkhairulazryy/minochat/internal/audit"
	"github.com/wsbkhairulazryy/minochat/internal/store"
)

// ErrNotFound means the flow doesn't exist (or belongs to another company).
var ErrNotFound = errors.New("flow: not found")

// ErrLimit means the company has as many flows as allowed.
var ErrLimit = errors.New("flow: too many")

// Stats count how flows ended.
type Stats struct {
	Started, Finished, HandedOver int64
}

// Stored is a flow with its counts.
type Stored struct {
	Flow
	Stats Stats
}

// FromStore reads a stored flow.
func FromStore(r store.ChatFlow) Stored {
	f := Flow{ID: r.ID, Name: r.Name, Enabled: r.Enabled, Trigger: r.Trigger, Keywords: r.Keywords, Channel: r.Channel}
	_ = json.Unmarshal(r.Steps, &f.Steps)
	return Stored{Flow: f, Stats: Stats{Started: r.StartedCount, Finished: r.FinishedCount, HandedOver: r.HandoverCount}}
}

// Service stores flows.
type Service struct {
	pool *pgxpool.Pool
}

// NewService creates a Service.
func NewService(pool *pgxpool.Pool) *Service { return &Service{pool: pool} }

// List returns the company's flows in order.
func (s *Service) List(ctx context.Context, orgID uuid.UUID) ([]Stored, error) {
	rows, err := store.New(s.pool).ListChatFlows(ctx, orgID)
	if err != nil {
		return nil, err
	}
	out := make([]Stored, 0, len(rows))
	for _, r := range rows {
		out = append(out, FromStore(r))
	}
	return out, nil
}

// Get returns one flow.
func (s *Service) Get(ctx context.Context, orgID, id uuid.UUID) (Stored, error) {
	r, err := store.New(s.pool).GetChatFlow(ctx, store.GetChatFlowParams{ID: id, OrganizationID: orgID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Stored{}, ErrNotFound
	}
	if err != nil {
		return Stored{}, err
	}
	return FromStore(r), nil
}

// Teams returns the company's teams, to check handover steps.
func (s *Service) Teams(ctx context.Context, orgID uuid.UUID) (map[uuid.UUID]string, error) {
	rows, err := store.New(s.pool).ListTeams(ctx, orgID)
	if err != nil {
		return nil, err
	}
	out := map[uuid.UUID]string{}
	for _, t := range rows {
		out[t.ID] = t.Name
	}
	return out, nil
}

// Save checks and creates (f.ID zero) or updates a flow.
func (s *Service) Save(ctx context.Context, actor store.User, f *Flow) error {
	teams, err := s.Teams(ctx, actor.OrganizationID)
	if err != nil {
		return err
	}
	if err := f.Validate(teams); err != nil {
		return err
	}
	steps, _ := json.Marshal(f.Steps)
	kw := f.Keywords
	if kw == nil {
		kw = []string{}
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		var saved store.ChatFlow
		action := audit.FlowUpdated
		if f.ID == uuid.Nil {
			n, err := q.CountChatFlows(ctx, actor.OrganizationID)
			if err != nil {
				return err
			}
			if n >= MaxFlows {
				return ErrLimit
			}
			saved, err = q.CreateChatFlow(ctx, store.CreateChatFlowParams{
				OrganizationID: actor.OrganizationID, Name: f.Name, Enabled: f.Enabled, Trigger: f.Trigger,
				Keywords: kw, Channel: f.Channel, Steps: steps, CreatedBy: &actor.ID,
			})
			if err != nil {
				return err
			}
			action = audit.FlowCreated
		} else {
			var err error
			saved, err = q.UpdateChatFlow(ctx, store.UpdateChatFlowParams{
				ID: f.ID, OrganizationID: actor.OrganizationID, Name: f.Name, Enabled: f.Enabled, Trigger: f.Trigger,
				Keywords: kw, Channel: f.Channel, Steps: steps,
			})
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			if err != nil {
				return err
			}
		}
		f.ID = saved.ID
		return audit.Record(ctx, q, audit.Entry{OrgID: actor.OrganizationID, ActorID: &actor.ID, Action: action,
			TargetType: "chat_flow", TargetID: saved.ID.String(), Meta: map[string]any{"name": saved.Name, "enabled": saved.Enabled}})
	})
}

// SetEnabled turns a flow on or off.
func (s *Service) SetEnabled(ctx context.Context, actor store.User, id uuid.UUID, on bool) error {
	f, err := s.Get(ctx, actor.OrganizationID, id)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		if err := q.SetChatFlowEnabled(ctx, store.SetChatFlowEnabledParams{ID: id, OrganizationID: actor.OrganizationID, Enabled: on}); err != nil {
			return err
		}
		return audit.Record(ctx, q, audit.Entry{OrgID: actor.OrganizationID, ActorID: &actor.ID, Action: audit.FlowUpdated,
			TargetType: "chat_flow", TargetID: id.String(), Meta: map[string]any{"name": f.Name, "enabled": on}})
	})
}

// Delete removes a flow; customers in it carry on as usual.
func (s *Service) Delete(ctx context.Context, actor store.User, id uuid.UUID) error {
	f, err := s.Get(ctx, actor.OrganizationID, id)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		if _, err := q.DeleteChatFlow(ctx, store.DeleteChatFlowParams{ID: id, OrganizationID: actor.OrganizationID}); err != nil {
			return err
		}
		return audit.Record(ctx, q, audit.Entry{OrgID: actor.OrganizationID, ActorID: &actor.ID, Action: audit.FlowDeleted,
			TargetType: "chat_flow", TargetID: id.String(), Meta: map[string]any{"name": f.Name}})
	})
}
