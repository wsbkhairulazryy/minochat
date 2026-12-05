package conversation

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/wsbkhairulazryy/minochat/internal/audit"
	"github.com/wsbkhairulazryy/minochat/internal/auth"
	"github.com/wsbkhairulazryy/minochat/internal/realtime"
	"github.com/wsbkhairulazryy/minochat/internal/store"
)

// ---- internal notes --------------------------------------------------------------

// AddNote leaves a note on the conversation for other agents. The customer
// never sees it, and it doesn't count as a reply.
func (s *Service) AddNote(ctx context.Context, agent store.User, id uuid.UUID, body string) error {
	body, err := CleanBody(body)
	if err != nil {
		return err
	}
	c, err := s.Get(ctx, agent, id)
	if err != nil {
		return err
	}
	if err := note(ctx, store.New(s.pool), agent.OrganizationID, id, &agent.ID, body); err != nil {
		return err
	}
	s.hub.Publish(ctx, realtime.EventMessage, realtime.ConvTopic(c.ID.String()))
	return nil
}

// ---- giving the conversation back to the assistant --------------------------------

// ErrBotUnavailable means the assistant is off for this channel or Gemini
// isn't connected.
var ErrBotUnavailable = errors.New("conversation: the AI assistant isn't on for this channel")

// CanHandBack reports whether the assistant could take the conversation back.
func (s *Service) CanHandBack(ctx context.Context, o store.Organization, c store.GetConversationRow) bool {
	return c.Status == store.ConversationStatusOpen && !c.BotActive && s.botEnabled(ctx, o, c.Channel)
}

// HandBack gives the conversation back to the AI assistant, which answers the
// customer's next message. It leaves the agent's queue.
func (s *Service) HandBack(ctx context.Context, agent store.User, o store.Organization, id uuid.UUID) error {
	c, err := s.Get(ctx, agent, id)
	if err != nil {
		return err
	}
	if c.BotActive {
		return nil
	}
	if !s.CanHandBack(ctx, o, c) {
		return ErrBotUnavailable
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		if err := q.HandBackToBot(ctx, id); err != nil {
			return err
		}
		name := o.AiName
		if name == "" {
			name = "the AI assistant"
		}
		return note(ctx, q, agent.OrganizationID, id, nil, agent.Name+" gave the conversation back to "+name+".")
	})
	if err != nil {
		return err
	}
	s.publishChange(ctx, c, realtime.EventConversation)
	s.publishChange(ctx, c, realtime.EventMessage)
	if c.AssigneeID != nil && s.queue != nil {
		return s.queue.AssignWaiting(ctx, agent.OrganizationID) // the agent has room again
	}
	return nil
}

// ---- saved replies ---------------------------------------------------------------

var shortcutRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,29}$`)

// SavedReplyInput is the saved-reply form.
type SavedReplyInput struct {
	Shortcut string
	Body     string
}

// SaveReply creates (id nil) or changes a saved reply.
func (s *Service) SaveReply(ctx context.Context, actor store.User, id *uuid.UUID, in SavedReplyInput) (store.SavedReply, error) {
	in.Shortcut = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(in.Shortcut), "/"))
	in.Body = strings.TrimSpace(strings.ReplaceAll(in.Body, "\r\n", "\n"))
	switch {
	case !shortcutRe.MatchString(in.Shortcut):
		return store.SavedReply{}, &auth.FieldError{Field: "shortcut", Message: "Use up to 30 lowercase letters, numbers and hyphens, like hours or refund-policy."}
	case in.Body == "":
		return store.SavedReply{}, &auth.FieldError{Field: "body", Message: "Write the reply."}
	case utf8.RuneCountInString(in.Body) > MaxMessageLength:
		return store.SavedReply{}, &auth.FieldError{Field: "body", Message: "That reply is too long."}
	}
	var r store.SavedReply
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		var err error
		if id == nil {
			r, err = q.CreateSavedReply(ctx, store.CreateSavedReplyParams{
				OrganizationID: actor.OrganizationID, Shortcut: in.Shortcut, Body: in.Body, CreatedBy: &actor.ID,
			})
		} else {
			r, err = q.UpdateSavedReply(ctx, store.UpdateSavedReplyParams{
				ID: *id, OrganizationID: actor.OrganizationID, Shortcut: in.Shortcut, Body: in.Body,
			})
		}
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		return audit.Record(ctx, q, audit.Entry{
			OrgID: actor.OrganizationID, ActorID: &actor.ID, Action: audit.SavedReplyChanged,
			TargetType: "saved_reply", TargetID: r.ID.String(), Meta: map[string]any{"name": "/" + r.Shortcut},
		})
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return r, &auth.FieldError{Field: "shortcut", Message: "Another saved reply already uses that shortcut."}
	}
	return r, err
}

// DeleteReply removes a saved reply.
func (s *Service) DeleteReply(ctx context.Context, actor store.User, id uuid.UUID) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		r, err := q.GetSavedReply(ctx, store.GetSavedReplyParams{ID: id, OrganizationID: actor.OrganizationID})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if _, err := q.DeleteSavedReply(ctx, store.DeleteSavedReplyParams{ID: id, OrganizationID: actor.OrganizationID}); err != nil {
			return err
		}
		return audit.Record(ctx, q, audit.Entry{
			OrgID: actor.OrganizationID, ActorID: &actor.ID, Action: audit.SavedReplyDeleted,
			TargetType: "saved_reply", TargetID: id.String(), Meta: map[string]any{"name": "/" + r.Shortcut},
		})
	})
}

// ListReplies returns saved replies, filtered by shortcut or text.
func (s *Service) ListReplies(ctx context.Context, orgID uuid.UUID, search string) ([]store.SavedReply, error) {
	return store.New(s.pool).ListSavedReplies(ctx, store.ListSavedRepliesParams{
		OrganizationID: orgID, Search: strings.TrimPrefix(strings.TrimSpace(search), "/"),
	})
}

// FillReply fills in {name}, {agent} and {company}. Names are first names;
// an unknown customer name is left out neatly ("Hi {name}," becomes "Hi,").
func FillReply(body, customer, agent, company string) string {
	first := func(s string) string {
		if f := strings.Fields(s); len(f) > 0 {
			return f[0]
		}
		return ""
	}
	c := first(customer)
	if c == "" {
		body = strings.NewReplacer(" {name},", ",", " {name}!", "!", " {name}.", ".", " {name}", "", "{name} ", "", "{name}", "").Replace(body)
	}
	return strings.NewReplacer("{name}", c, "{agent}", first(agent), "{company}", company).Replace(body)
}
