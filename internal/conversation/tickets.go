package conversation

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/wsbkhairulazryy/minochat/internal/realtime"
	"github.com/wsbkhairulazryy/minochat/internal/store"
)

// ---- the customer checks on a ticket ("#1042") ----------------------------------

var (
	lookupRe  = regexp.MustCompile(`(?i)^\s*(?:(?:ticket|tiket|status|semak|check)\s*(?:no\.?\s*)?)*#\s*(\d{4,9})\s*[?.!]*\s*$|^\s*(?:(?:status|semak|check)\s+)?(?:ticket|tiket)\s+(?:no\.?\s*)?(\d{4,9})\s*[?.!]*\s*$`)
	malayRe   = regexp.MustCompile(`(?i)\b(tiket|semak)\b`)
	englishRe = regexp.MustCompile(`(?i)\b(ticket|status)\b`)
)

// ticketLookup reads "#1042", "ticket 1042" or "semak tiket #1042".
func ticketLookup(body string) (int64, bool) {
	m := lookupRe.FindStringSubmatch(body)
	if m == nil {
		return 0, false
	}
	s := m[1]
	if s == "" {
		s = m[2]
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil
}

// ticketStatusReply answers a lookup, in Malay, English or both.
func ticketStatusReply(t *store.Ticket, number int64, body string) string {
	malay, english := malayRe.MatchString(body), englishRe.MatchString(body)
	if !malay && !english {
		malay, english = true, true
	}
	var en, bm string
	if t == nil {
		en = fmt.Sprintf("We couldn't find ticket #%d for you. Please check the number.", number)
		bm = fmt.Sprintf("Kami tidak menjumpai tiket #%d untuk anda. Sila semak nombornya.", number)
	} else {
		var enState, bmState string
		switch t.Status {
		case store.TicketStatusOpen:
			enState, bmState = "is open: our team is working on it.", "sedang diuruskan oleh pasukan kami."
		case store.TicketStatusPending:
			enState, bmState = "is waiting for your reply. Please answer our last message here.", "menunggu jawapan anda. Sila balas mesej terakhir kami di sini."
		case store.TicketStatusResolved:
			enState, bmState = "is resolved. If you still need help, just reply here.", "telah diselesaikan. Jika masih perlukan bantuan, balas sahaja di sini."
		default:
			enState, bmState = "is closed. If you still need help, just reply here.", "telah ditutup. Jika masih perlukan bantuan, balas sahaja di sini."
		}
		en = fmt.Sprintf("Ticket #%d (%s) %s", t.Number, t.Subject, enState)
		bm = fmt.Sprintf("Tiket #%d (%s) %s", t.Number, t.Subject, bmState)
	}
	switch {
	case malay && english:
		return en + "\n\n" + bm
	case malay:
		return bm
	}
	return en
}

// answerLookup replies to a ticket lookup as part of tx. Only the
// customer's own tickets are found.
func (s *Service) answerLookup(ctx context.Context, tx pgx.Tx, o store.Organization, conv store.Conversation, contactID uuid.UUID, number int64, body string) error {
	q := store.New(tx)
	var found *store.Ticket
	t, err := q.FindContactTicket(ctx, store.FindContactTicketParams{OrganizationID: o.ID, Number: number, ContactID: &contactID})
	switch {
	case err == nil:
		found = &t
	case !errors.Is(err, pgx.ErrNoRows):
		return err
	}
	reply := ticketStatusReply(found, number, body)
	params := store.CreateMessageParams{OrganizationID: o.ID, ConversationID: conv.ID, Sender: store.MessageSenderSystem, Body: reply}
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
	// Answered, so nobody needs to reply.
	return q.RecordBotMessage(ctx, store.RecordBotMessageParams{ID: conv.ID, LastMessagePreview: preview(reply)})
}

// ---- messages to the customer about their ticket ----------------------------------

// ErrCantReach means the customer can't be messaged now (WhatsApp's 24-hour
// window has closed).
var ErrCantReach = errors.New("conversation: the customer can't be messaged right now")

// PostNotice sends the customer an automatic message in a conversation, such
// as "We've opened ticket #1042". On WhatsApp it needs the reply window open.
func (s *Service) PostNotice(ctx context.Context, orgID, convID uuid.UUID, body string) error {
	q := store.New(s.pool)
	c, err := q.GetConversation(ctx, store.GetConversationParams{ID: convID, OrganizationID: orgID})
	if err != nil {
		return err
	}
	whatsApp := c.Channel == store.ChannelTypeWhatsapp
	if whatsApp {
		if open, _ := s.ReplyWindow(c); !open {
			return ErrCantReach
		}
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		params := store.CreateMessageParams{OrganizationID: orgID, ConversationID: convID, Sender: store.MessageSenderSystem, Body: body}
		if whatsApp {
			params.Delivery = store.NullDeliveryStatus{DeliveryStatus: store.DeliveryStatusPending, Valid: true}
		}
		msg, err := q.CreateMessage(ctx, params)
		if err != nil {
			return err
		}
		if whatsApp {
			return s.queue.SendWhatsApp(ctx, tx, orgID, msg.ID, nil)
		}
		return nil
	})
	if err == nil {
		s.publishChange(ctx, c, realtime.EventMessage)
	}
	return err
}
