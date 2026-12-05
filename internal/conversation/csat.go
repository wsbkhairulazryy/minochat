package conversation

import (
	"context"
	"regexp"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/wsbkhairulazryy/minochat/internal/event"
	"github.com/wsbkhairulazryy/minochat/internal/realtime"
	"github.com/wsbkhairulazryy/minochat/internal/store"
)

// Customer satisfaction (CSAT): when a conversation is closed the customer
// is asked for a rating from 1 to 5; a reply of just that number is recorded
// against the conversation and the agent who had it.

const (
	csatQuestion = "Thanks for chatting with us! How did we do? Reply with a number from 1 (poor) to 5 (great).\n\n" +
		"Terima kasih kerana menghubungi kami! Bagaimana layanan kami? Balas dengan nombor 1 (teruk) hingga 5 (cemerlang)."
	csatThanks = "Thank you for your rating! / Terima kasih atas penilaian anda!"
	// CSATWindow is how long after the question a rating is accepted.
	CSATWindow = 3 * 24 * time.Hour
)

var ratingRe = regexp.MustCompile(`^\s*([1-5])\s*(?:/\s*5)?\s*[.!]*\s*$`)

// CSATQuestion is the survey text, for the widget's buttons to recognise.
func CSATQuestion() string { return csatQuestion }

// rating reads "4", "5/5" or " 3 ".
func rating(body string) (int16, bool) {
	m := ratingRe.FindStringSubmatch(body)
	if m == nil {
		return 0, false
	}
	n, _ := strconv.Atoi(m[1])
	return int16(n), true
}

// awaitingRating reports whether a closed conversation is waiting for the
// customer's rating.
func (s *Service) awaitingRating(ctx context.Context, q *store.Queries, conv store.Conversation) bool {
	if conv.Status != store.ConversationStatusClosed || conv.CsatRequestedAt == nil || s.now().Sub(*conv.CsatRequestedAt) > CSATWindow {
		return false
	}
	rated, err := q.HasCSATResponse(ctx, conv.ID)
	return err == nil && !rated
}

// recordRating stores the customer's rating and thanks them, inside the
// closed conversation (no new conversation is started).
func (s *Service) recordRating(ctx context.Context, tx pgx.Tx, o store.Organization, conv store.Conversation, in Inbound, n int16) error {
	q := store.New(tx)
	if _, err := q.CreateMessage(ctx, store.CreateMessageParams{
		OrganizationID: o.ID, ConversationID: conv.ID, Sender: store.MessageSenderContact, Body: in.Body,
		ExternalID: optional(in.ExternalID),
	}); err != nil {
		return err
	}
	if err := q.CreateCSATResponse(ctx, store.CreateCSATResponseParams{
		OrganizationID: o.ID, ConversationID: conv.ID, AgentID: conv.AssigneeID, Rating: n,
	}); err != nil {
		return err
	}
	params := store.CreateMessageParams{OrganizationID: o.ID, ConversationID: conv.ID, Sender: store.MessageSenderSystem, Body: csatThanks}
	if conv.Channel == store.ChannelTypeWhatsapp {
		params.Delivery = store.NullDeliveryStatus{DeliveryStatus: store.DeliveryStatusPending, Valid: true}
	}
	msg, err := q.CreateMessage(ctx, params)
	if err != nil {
		return err
	}
	if conv.Channel == store.ChannelTypeWhatsapp {
		if err := s.queue.SendWhatsApp(ctx, tx, o.ID, msg.ID, nil); err != nil {
			return err
		}
	}
	return s.queue.Automate(ctx, tx, event.Event{Kind: event.RatingReceived, OrganizationID: o.ID, ConversationID: conv.ID, Rating: int(n)})
}

// askForRating sends the satisfaction question after a conversation is
// closed, if the company asks and someone (or the assistant) answered.
func (s *Service) askForRating(ctx context.Context, c store.GetConversationRow) {
	if c.CsatRequestedAt != nil || (c.FirstAgentReplyAt == nil && !c.BotStarted) {
		return
	}
	q := store.New(s.pool)
	o, err := q.GetOrganization(ctx, c.OrganizationID)
	if err != nil || !o.CsatEnabled {
		return
	}
	if err := s.PostNotice(ctx, c.OrganizationID, c.ID, csatQuestion); err != nil {
		return // e.g. WhatsApp's window has closed
	}
	_ = q.MarkCSATRequested(ctx, c.ID)
	s.hub.Publish(ctx, realtime.EventMessage, realtime.ConvTopic(c.ID.String()), realtime.ContactTopic(c.ContactID.String()))
}
