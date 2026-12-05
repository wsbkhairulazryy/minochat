package conversation

// Changes made by automation rules. They leave a note saying which rule did
// it, and never raise automation events themselves, so rules can't set each
// other off in a loop.

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/wsbkhairulazryy/minochat/internal/auth"
	"github.com/wsbkhairulazryy/minochat/internal/notify"
	"github.com/wsbkhairulazryy/minochat/internal/realtime"
	"github.com/wsbkhairulazryy/minochat/internal/store"
)

// ErrNoChange means the action had nothing to do (for the activity log).
var ErrNoChange = errors.New("conversation: nothing to change")

func (s *Service) autoConv(ctx context.Context, orgID, convID uuid.UUID) (store.GetConversationRow, error) {
	c, err := store.New(s.pool).GetConversation(ctx, store.GetConversationParams{ID: convID, OrganizationID: orgID})
	if errors.Is(err, pgx.ErrNoRows) {
		return c, ErrNotFound
	}
	return c, err
}

func (s *Service) changed(ctx context.Context, c store.GetConversationRow) {
	s.publishChange(ctx, c, realtime.EventConversation)
	s.publishChange(ctx, c, realtime.EventMessage)
}

// AutoSetTeam moves the conversation to a team's queue.
func (s *Service) AutoSetTeam(ctx context.Context, orgID, convID, teamID uuid.UUID, rule string) error {
	c, err := s.autoConv(ctx, orgID, convID)
	if err != nil {
		return err
	}
	if c.TeamID != nil && *c.TeamID == teamID {
		return ErrNoChange
	}
	t, err := store.New(s.pool).GetTeam(ctx, store.GetTeamParams{ID: teamID, OrganizationID: orgID})
	if err != nil {
		return errors.New("the team no longer exists")
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		if err := q.SetConversationTeam(ctx, store.SetConversationTeamParams{ID: convID, TeamID: &teamID}); err != nil {
			return err
		}
		if err := q.MarkConversationRouted(ctx, convID); err != nil {
			return err
		}
		return note(ctx, q, orgID, convID, nil, "Automation ("+rule+"): sent to the "+t.Name+" team.")
	})
	if err != nil {
		return err
	}
	s.changed(ctx, c)
	if c.AssigneeID == nil && s.queue != nil {
		return s.queue.AssignWaiting(ctx, orgID)
	}
	return nil
}

// AutoAssign gives the conversation to someone.
func (s *Service) AutoAssign(ctx context.Context, orgID, convID, userID uuid.UUID, rule string) error {
	c, err := s.autoConv(ctx, orgID, convID)
	if err != nil {
		return err
	}
	if c.AssigneeID != nil && *c.AssigneeID == userID {
		return ErrNoChange
	}
	u, err := store.New(s.pool).GetUserInOrganization(ctx, store.GetUserInOrganizationParams{ID: userID, OrganizationID: orgID})
	if err != nil || u.Status != store.UserStatusActive {
		return errors.New("that person can't be given conversations")
	}
	batch := &notify.Batch{}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		if err := q.SetConversationAssignee(ctx, store.SetConversationAssigneeParams{ID: convID, AssigneeID: &userID}); err != nil {
			return err
		}
		if err := q.TouchUserAssigned(ctx, userID); err != nil {
			return err
		}
		if err := note(ctx, q, orgID, convID, nil, "Automation ("+rule+"): assigned to "+u.Name+"."); err != nil {
			return err
		}
		return s.notifyAssigned(ctx, tx, batch, orgID, userID, nil, convID, DisplayName(c.ContactName, c.ContactID))
	})
	if err != nil {
		return err
	}
	if s.notify != nil {
		s.notify.Publish(ctx, batch)
	}
	s.changed(ctx, c)
	return nil
}

// AutoAddLabel tags the conversation.
func (s *Service) AutoAddLabel(ctx context.Context, orgID, convID uuid.UUID, label string) error {
	c, err := s.autoConv(ctx, orgID, convID)
	if err != nil {
		return err
	}
	for _, l := range c.Labels {
		if l == label {
			return ErrNoChange
		}
	}
	if err := store.New(s.pool).AddConversationLabel(ctx, store.AddConversationLabelParams{ID: convID, Label: label}); err != nil {
		return err
	}
	s.changed(ctx, c)
	return nil
}

// AutoNote leaves a note for the team.
func (s *Service) AutoNote(ctx context.Context, orgID, convID uuid.UUID, rule, body string) error {
	c, err := s.autoConv(ctx, orgID, convID)
	if err != nil {
		return err
	}
	if err := note(ctx, store.New(s.pool), orgID, convID, nil, "Automation ("+rule+"): "+body); err != nil {
		return err
	}
	s.hub.Publish(ctx, realtime.EventMessage, realtime.ConvTopic(c.ID.String()))
	return nil
}

// AutoClose closes the conversation (asking for a rating, as usual).
func (s *Service) AutoClose(ctx context.Context, orgID, convID uuid.UUID, rule string) error {
	c, err := s.autoConv(ctx, orgID, convID)
	if err != nil {
		return err
	}
	if c.Status == store.ConversationStatusClosed {
		return ErrNoChange
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		if err := q.CloseConversation(ctx, convID); err != nil {
			return err
		}
		return note(ctx, q, orgID, convID, nil, "Automation ("+rule+"): closed the conversation.")
	})
	if err != nil {
		return err
	}
	s.changed(ctx, c)
	s.askForRating(ctx, c)
	if c.AssigneeID != nil && s.queue != nil {
		return s.queue.AssignWaiting(ctx, orgID)
	}
	return nil
}

// AutoStopBot takes the conversation from the AI assistant and puts it in
// the queue for a person.
func (s *Service) AutoStopBot(ctx context.Context, orgID, convID uuid.UUID, rule string) error {
	c, err := s.autoConv(ctx, orgID, convID)
	if err != nil {
		return err
	}
	if !c.BotActive {
		return ErrNoChange
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		if err := q.StopBot(ctx, convID); err != nil {
			return err
		}
		if err := note(ctx, q, orgID, convID, nil, "Automation ("+rule+"): a person will answer instead of the AI assistant."); err != nil {
			return err
		}
		return s.queue.RouteConversation(ctx, tx, orgID, convID, 0)
	})
	if err != nil {
		return err
	}
	s.changed(ctx, c)
	return nil
}

// AutoSend sends the customer an automatic message (WhatsApp: only within
// the 24-hour window).
func (s *Service) AutoSend(ctx context.Context, orgID, convID uuid.UUID, body string) error {
	return s.PostNotice(ctx, orgID, convID, body)
}

// MaxLabels is how many labels a customer or conversation can have.
const MaxLabels = 10

// NormalizeLabel makes "  VIP Customer " into "vip-customer" (at most 30 characters).
func NormalizeLabel(s string) string {
	s = strings.ToLower(strings.Join(strings.Fields(s), "-"))
	s = strings.Trim(s, ",")
	if utf8.RuneCountInString(s) > 30 {
		s = string([]rune(s)[:30])
	}
	return s
}

// ParseLabels reads "vip, wholesale" into tidy labels, without repeats.
func ParseLabels(text string) ([]string, error) {
	out := []string{}
	seen := map[string]bool{}
	for _, part := range strings.Split(text, ",") {
		l := NormalizeLabel(part)
		if l == "" || seen[l] {
			continue
		}
		seen[l] = true
		out = append(out, l)
	}
	if len(out) > MaxLabels {
		return nil, &auth.FieldError{Field: "labels", Message: "Use at most 10 labels."}
	}
	return out, nil
}

// SetLabels replaces a conversation's labels.
func (s *Service) SetLabels(ctx context.Context, agent store.User, convID uuid.UUID, text string) error {
	labels, err := ParseLabels(text)
	if err != nil {
		return err
	}
	c, err := s.autoConv(ctx, agent.OrganizationID, convID)
	if err != nil {
		return err
	}
	if err := store.New(s.pool).SetConversationLabels(ctx, store.SetConversationLabelsParams{ID: convID, OrganizationID: agent.OrganizationID, Labels: labels}); err != nil {
		return err
	}
	s.changed(ctx, c)
	return nil
}

// SetContactLabels replaces a customer's labels.
func (s *Service) SetContactLabels(ctx context.Context, agent store.User, contactID uuid.UUID, text string) error {
	labels, err := ParseLabels(text)
	if err != nil {
		return err
	}
	if err := store.New(s.pool).SetContactLabels(ctx, store.SetContactLabelsParams{ID: contactID, OrganizationID: agent.OrganizationID, Labels: labels}); err != nil {
		return err
	}
	s.hub.Publish(ctx, realtime.EventInbox, realtime.OrgTopic(agent.OrganizationID.String()))
	return nil
}

// AutoHandBack gives the conversation back to the AI assistant.
func (s *Service) AutoHandBack(ctx context.Context, orgID, convID uuid.UUID, rule string) error {
	c, err := s.autoConv(ctx, orgID, convID)
	if err != nil {
		return err
	}
	if c.BotActive {
		return ErrNoChange
	}
	o, err := store.New(s.pool).GetOrganization(ctx, orgID)
	if err != nil {
		return err
	}
	if c.Status != store.ConversationStatusOpen || !s.botEnabled(ctx, o, c.Channel) {
		return ErrBotUnavailable
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		if err := q.HandBackToBot(ctx, convID); err != nil {
			return err
		}
		return note(ctx, q, orgID, convID, nil, "Automation ("+rule+"): gave the conversation back to the AI assistant.")
	})
	if err != nil {
		return err
	}
	s.changed(ctx, c)
	if c.AssigneeID != nil && s.queue != nil {
		return s.queue.AssignWaiting(ctx, orgID)
	}
	return nil
}
