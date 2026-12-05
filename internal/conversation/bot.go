package conversation

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/wsbkhairulazryy/minochat/internal/realtime"
	"github.com/wsbkhairulazryy/minochat/internal/store"
)

// Handoff reasons, shown to agents.
var HandoffReasons = map[string]string{
	"no_answer":       "the assistant didn't know the answer",
	"customer_asked":  "the customer asked for a person",
	"complaint":       "the customer is unhappy",
	"needs_staff":     "it needs someone from the team",
	"attachment":      "the customer sent an attachment",
	"error":           "the assistant couldn't reach Gemini",
	"agent_took_over": "an agent took over",
	"turned_off":      "the assistant was turned off",
	"automation":      "an automation rule asked for a person",
}

// botEnabled reports whether the assistant answers new conversations on
// this channel: it's switched on and Gemini is connected.
func (s *Service) botEnabled(ctx context.Context, o store.Organization, ch store.ChannelType) bool {
	on := (ch == store.ChannelTypeWebchat && o.AiWebchat) || (ch == store.ChannelTypeWhatsapp && o.AiWhatsapp)
	if !on || s.integrations == nil {
		return false
	}
	g, err := s.integrations.GeminiFor(ctx, o.ID)
	return err == nil && g.Status != store.IntegrationStatusDisabled
}

// BotReplyInput is what the assistant decided to say.
type BotReplyInput struct {
	Text    string
	Sources []string // titles of the knowledge used
	Handoff bool
	Reason  string
	// AwayNote is added for the customer when handing over outside business hours.
	AwayNote string
}

// PostBotReply stores the assistant's answer and sends it on WhatsApp. On a
// handoff it also leaves an internal note for agents and ends bot mode, so
// the conversation joins the Unassigned queue.
func (s *Service) PostBotReply(ctx context.Context, orgID, convID uuid.UUID, in BotReplyInput) error {
	q := store.New(s.pool)
	c, err := q.GetConversation(ctx, store.GetConversationParams{ID: convID, OrganizationID: orgID})
	if err != nil {
		return err
	}
	if !c.BotActive || c.Status == store.ConversationStatusClosed {
		return nil // an agent took over meanwhile
	}
	whatsApp := c.Channel == store.ChannelTypeWhatsapp
	sources, _ := json.Marshal(in.Sources)
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		text := in.Text
		if in.Handoff && in.AwayNote != "" {
			text += "\n\n" + in.AwayNote
		}
		params := store.CreateMessageParams{
			OrganizationID: orgID, ConversationID: convID, Sender: store.MessageSenderBot, Body: text,
			AiSources: sources,
		}
		if whatsApp {
			params.Delivery = store.NullDeliveryStatus{DeliveryStatus: store.DeliveryStatusPending, Valid: true}
		}
		msg, err := q.CreateMessage(ctx, params)
		if err != nil {
			return err
		}
		if whatsApp {
			if err := s.queue.SendWhatsApp(ctx, tx, orgID, msg.ID, nil); err != nil {
				return err
			}
		}
		if !in.Handoff {
			return q.RecordBotMessage(ctx, store.RecordBotMessageParams{ID: convID, LastMessagePreview: preview(text)})
		}
		reason := HandoffReasons[in.Reason]
		if reason == "" {
			reason = "the assistant handed over"
		}
		if _, err := q.CreateMessage(ctx, store.CreateMessageParams{
			OrganizationID: orgID, ConversationID: convID, Sender: store.MessageSenderSystem, Internal: true,
			Body: "Handed over to the team: " + reason + ".",
		}); err != nil {
			return err
		}
		if err := q.SetBotActive(ctx, store.SetBotActiveParams{ID: convID, HandoffReason: in.Reason}); err != nil {
			return err
		}
		if err := q.MarkHandedOver(ctx, convID); err != nil {
			return err
		}
		return s.queue.RouteConversation(ctx, tx, orgID, convID, 0)
	})
	if err != nil {
		return err
	}
	s.publishChange(ctx, c, realtime.EventMessage)
	if in.Handoff {
		s.publishChange(ctx, c, realtime.EventConversation)
	}
	return nil
}

// TakeOver ends bot mode so a person handles the conversation.
func (s *Service) TakeOver(ctx context.Context, agent store.User, convID uuid.UUID) error {
	c, err := s.Get(ctx, agent, convID)
	if err != nil {
		return err
	}
	if !c.BotActive {
		return nil
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		if err := q.SetBotActive(ctx, store.SetBotActiveParams{ID: convID, HandoffReason: "agent_took_over"}); err != nil {
			return err
		}
		if err := q.MarkHandedOver(ctx, convID); err != nil {
			return err
		}
		if c.AssigneeID == nil {
			if err := q.SetConversationAssignee(ctx, store.SetConversationAssigneeParams{ID: convID, AssigneeID: &agent.ID}); err != nil {
				return err
			}
		}
		_, err := q.CreateMessage(ctx, store.CreateMessageParams{
			OrganizationID: agent.OrganizationID, ConversationID: convID, Sender: store.MessageSenderSystem, Internal: true,
			Body: agent.Name + " took over from the assistant.",
		})
		return err
	})
	if err == nil {
		s.publishChange(ctx, c, realtime.EventConversation)
		s.publishChange(ctx, c, realtime.EventMessage)
	}
	return err
}

// ErrNoBot means the conversation isn't in bot mode.
var ErrNoBot = errors.New("conversation: the assistant isn't answering this conversation")
