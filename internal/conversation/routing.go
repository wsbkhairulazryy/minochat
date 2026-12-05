package conversation

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/wsbkhairulazryy/minochat/internal/notify"
	"github.com/wsbkhairulazryy/minochat/internal/realtime"
	"github.com/wsbkhairulazryy/minochat/internal/store"
)

// OnlineWindow is how recently someone's browser must have checked in for
// them to count as online. The live-update stream checks in every 25 s.
const OnlineWindow = 90 * time.Second

// Online reports whether someone last seen at t still counts as online.
func Online(t *time.Time, now time.Time) bool {
	return t != nil && now.Sub(*t) < OnlineWindow
}

// note adds an internal note (agents only) as part of tx.
func note(ctx context.Context, q *store.Queries, orgID, convID uuid.UUID, author *uuid.UUID, body string) error {
	sender := store.MessageSenderSystem
	if author != nil {
		sender = store.MessageSenderAgent
	}
	_, err := q.CreateMessage(ctx, store.CreateMessageParams{
		OrganizationID: orgID, ConversationID: convID, Sender: sender, SenderUserID: author,
		Body: body, Internal: true,
	})
	return err
}

// AssignWaiting gives conversations that are waiting for a person to the
// least busy available agent, if the company has automatic assignment on.
// It returns how many it assigned. Safe to run from several workers at once.
func (s *Service) AssignWaiting(ctx context.Context, orgID uuid.UUID) (int, error) {
	o, err := store.New(s.pool).GetOrganization(ctx, orgID)
	if err != nil {
		return 0, err
	}
	if !o.AutoAssign {
		return 0, nil
	}
	type done struct {
		conv uuid.UUID
	}
	var assigned []done
	batch := &notify.Batch{}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		// One assigner per company at a time, so counts stay right.
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext('assign:' || $1::text))", orgID); err != nil {
			return err
		}
		waiting, err := q.ListWaitingForAgent(ctx, orgID)
		if err != nil {
			return err
		}
		since := s.now().Add(-OnlineWindow)
		for _, w := range waiting {
			agent, err := q.PickAgent(ctx, store.PickAgentParams{
				OrganizationID: orgID, OnlineSince: &since, TeamID: w.TeamID, MaxOpen: int64(o.MaxChatsPerAgent),
			})
			if errors.Is(err, pgx.ErrNoRows) {
				continue // nobody free for this queue; the next conversation may be in another
			}
			if err != nil {
				return err
			}
			if err := q.SetConversationAssignee(ctx, store.SetConversationAssigneeParams{ID: w.ID, AssigneeID: &agent.ID}); err != nil {
				return err
			}
			if err := q.TouchUserAssigned(ctx, agent.ID); err != nil {
				return err
			}
			if err := note(ctx, q, orgID, w.ID, nil, "Assigned to "+agent.Name+" automatically."); err != nil {
				return err
			}
			name := ""
			if c, err := q.GetConversation(ctx, store.GetConversationParams{ID: w.ID, OrganizationID: orgID}); err == nil {
				name = DisplayName(c.ContactName, c.ContactID)
			}
			if err := s.notifyAssigned(ctx, tx, batch, orgID, agent.ID, nil, w.ID, name); err != nil {
				return err
			}
			assigned = append(assigned, done{w.ID})
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if s.notify != nil {
		s.notify.Publish(ctx, batch)
	}
	for _, a := range assigned {
		s.hub.Publish(ctx, realtime.EventConversation, realtime.ConvTopic(a.conv.String()))
		s.hub.Publish(ctx, realtime.EventMessage, realtime.ConvTopic(a.conv.String()))
	}
	if len(assigned) > 0 {
		s.hub.Publish(ctx, realtime.EventInbox, realtime.OrgTopic(orgID.String()))
	}
	return len(assigned), nil
}

// RoutingInput is the assistant's choice of queue for a conversation.
type RoutingInput struct {
	TeamID  *uuid.UUID // nil: the general queue
	Summary string     // for agents; may be empty
}

// ApplyRouting puts the conversation in a team's queue, leaves a note for
// agents, and then hands out waiting conversations.
func (s *Service) ApplyRouting(ctx context.Context, orgID, convID uuid.UUID, in RoutingInput) error {
	q := store.New(s.pool)
	c, err := q.GetConversation(ctx, store.GetConversationParams{ID: convID, OrganizationID: orgID})
	if err != nil {
		return err
	}
	if c.Status == store.ConversationStatusClosed || c.TeamID != nil || c.AssigneeID != nil {
		_, err := s.AssignWaiting(ctx, orgID)
		return err
	}
	teamName := ""
	if in.TeamID != nil {
		t, err := q.GetTeam(ctx, store.GetTeamParams{ID: *in.TeamID, OrganizationID: orgID})
		if err != nil {
			in.TeamID = nil
		} else {
			teamName = t.Name
		}
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		if c.TeamID == nil && in.TeamID != nil {
			if err := q.SetConversationTeam(ctx, store.SetConversationTeamParams{ID: convID, TeamID: in.TeamID}); err != nil {
				return err
			}
		}
		if err := q.MarkConversationRouted(ctx, convID); err != nil {
			return err
		}
		if in.Summary != "" {
			if err := q.SetConversationSummary(ctx, store.SetConversationSummaryParams{ID: convID, Summary: in.Summary}); err != nil {
				return err
			}
		}
		if teamName == "" {
			return nil
		}
		body := "Sent to the " + teamName + " team."
		if in.Summary != "" {
			body += " " + in.Summary
		}
		return note(ctx, q, orgID, convID, nil, body)
	})
	if err != nil {
		return err
	}
	s.publishChange(ctx, c, realtime.EventConversation)
	s.publishChange(ctx, c, realtime.EventMessage)
	_, err = s.AssignWaiting(ctx, orgID)
	return err
}

// SetTeam moves a conversation to another team's queue (nil: the general
// queue). Anyone handling conversations may do it.
func (s *Service) SetTeam(ctx context.Context, agent store.User, convID uuid.UUID, teamID *uuid.UUID) error {
	c, err := s.Get(ctx, agent, convID)
	if err != nil {
		return err
	}
	if sameUUID(c.TeamID, teamID) {
		return nil
	}
	q := store.New(s.pool)
	label := "the general queue"
	if teamID != nil {
		t, err := q.GetTeam(ctx, store.GetTeamParams{ID: *teamID, OrganizationID: agent.OrganizationID})
		if err != nil {
			return ErrForbidden
		}
		label = "the " + t.Name + " team"
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		if err := q.SetConversationTeam(ctx, store.SetConversationTeamParams{ID: convID, TeamID: teamID}); err != nil {
			return err
		}
		// A person decided, so the assistant won't route it again.
		if err := q.MarkConversationRouted(ctx, convID); err != nil {
			return err
		}
		return note(ctx, q, agent.OrganizationID, convID, &agent.ID, fmt.Sprintf("Moved this conversation to %s.", label))
	})
	if err != nil {
		return err
	}
	s.publishChange(ctx, c, realtime.EventConversation)
	s.publishChange(ctx, c, realtime.EventMessage)
	if c.AssigneeID == nil && s.queue != nil {
		return s.queue.AssignWaiting(ctx, agent.OrganizationID)
	}
	return nil
}

func sameUUID(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// ---- availability ------------------------------------------------------------

// SetAvailability switches whether someone takes new conversations.
func (s *Service) SetAvailability(ctx context.Context, u store.User, available bool) error {
	a := store.UserAvailabilityAway
	if available {
		a = store.UserAvailabilityAvailable
	}
	if err := store.New(s.pool).SetUserAvailability(ctx, store.SetUserAvailabilityParams{ID: u.ID, Availability: a}); err != nil {
		return err
	}
	s.hub.Publish(ctx, realtime.EventInbox, realtime.OrgTopic(u.OrganizationID.String()))
	if available && s.queue != nil {
		return s.queue.AssignWaiting(ctx, u.OrganizationID)
	}
	return nil
}

// CheckIn records that someone has MinoChat open. When they come back online
// and take conversations, waiting customers are handed out.
func (s *Service) CheckIn(ctx context.Context, u store.User) error {
	prev, err := store.New(s.pool).TouchUserActive(ctx, u.ID)
	if err != nil {
		return err
	}
	if !Online(prev, s.now()) && u.Availability == store.UserAvailabilityAvailable && s.queue != nil {
		return s.queue.AssignWaiting(ctx, u.OrganizationID)
	}
	return nil
}

// notifyAssigned tells someone a conversation is now theirs (the bell only).
func (s *Service) notifyAssigned(ctx context.Context, tx pgx.Tx, b *notify.Batch, orgID, userID uuid.UUID, by *uuid.UUID, convID uuid.UUID, name string) error {
	if s.notify == nil {
		return nil
	}
	u, err := store.New(tx).GetUserByID(ctx, userID)
	if err != nil {
		return err
	}
	body := "A waiting conversation was assigned to you."
	if name != "" {
		body = "The conversation with " + name + " was assigned to you."
	}
	return s.notify.Send(ctx, tx, b, orgID, []store.User{u}, by, notify.Note{Body: body, URL: "/inbox/" + convID.String() + "?view=mine"})
}
