// Package notify tells people about things that need them: the bell in the
// header, and email for what can't wait.
package notify

import (
	"context"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/wsbkhairulazryy/minochat/internal/platform/mail"
	"github.com/wsbkhairulazryy/minochat/internal/realtime"
	"github.com/wsbkhairulazryy/minochat/internal/store"
)

// Outbox queues email as part of a transaction.
type Outbox interface {
	Enqueue(ctx context.Context, tx pgx.Tx, m mail.Message) error
}

// Service sends notifications.
type Service struct {
	hub     realtime.Hub
	outbox  Outbox
	baseURL string
}

// NewService creates a Service. outbox may be nil (no email).
func NewService(hub realtime.Hub, outbox Outbox, baseURL string) *Service {
	return &Service{hub: hub, outbox: outbox, baseURL: strings.TrimRight(baseURL, "/")}
}

// SetOutbox connects email, which is created after the Service.
func (s *Service) SetOutbox(o Outbox) { s.outbox = o }

// Note is one notification.
type Note struct {
	Body string // "Ticket #1042 was assigned to you: Order didn't arrive"
	URL  string // a path on this site
	// Email also sends it by email, for what can't wait.
	Email   bool
	Subject string
}

// Batch collects who to tell, so browsers hear about it only after the
// transaction is saved.
type Batch struct {
	users map[uuid.UUID]bool
}

// Send stores the notification for each person (once each, skipping skip)
// as part of tx.
func (s *Service) Send(ctx context.Context, tx pgx.Tx, b *Batch, orgID uuid.UUID, to []store.User, skip *uuid.UUID, n Note) error {
	q := store.New(tx)
	seen := map[uuid.UUID]bool{}
	for _, u := range to {
		if seen[u.ID] || (skip != nil && u.ID == *skip) || u.Status != store.UserStatusActive {
			continue
		}
		seen[u.ID] = true
		if err := q.CreateNotification(ctx, store.CreateNotificationParams{OrganizationID: orgID, UserID: u.ID, Body: n.Body, Url: n.URL}); err != nil {
			return err
		}
		if b.users == nil {
			b.users = map[uuid.UUID]bool{}
		}
		b.users[u.ID] = true
		if n.Email && s.outbox != nil && u.Email != "" {
			if err := s.outbox.Enqueue(ctx, tx, mail.Message{
				To: u.Email, Subject: n.Subject,
				Text: "Hi " + firstName(u.Name) + ",\n\n" + n.Body + "\n\nOpen it: " + s.baseURL + n.URL + "\n\n— MinoChat\n",
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

// Publish tells the browsers of everyone notified.
func (s *Service) Publish(ctx context.Context, b *Batch) {
	for id := range b.users {
		s.hub.Publish(ctx, realtime.EventNotification, realtime.UserTopic(id.String()))
	}
}

func firstName(s string) string {
	if f := strings.Fields(s); len(f) > 0 {
		return f[0]
	}
	return "there"
}
