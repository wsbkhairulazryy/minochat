// Package privacy helps the company meet Malaysia's Personal Data Protection
// Act (PDPA): give customers a copy of their data, delete it on request, and
// delete old conversations automatically after a set time.
package privacy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wsbkhairulazryy/minochat/internal/audit"
	"github.com/wsbkhairulazryy/minochat/internal/auth"
	"github.com/wsbkhairulazryy/minochat/internal/platform/storage"
	"github.com/wsbkhairulazryy/minochat/internal/store"
)

// ErrNotFound means there's no such contact in the organization.
var ErrNotFound = errors.New("privacy: contact not found")

// RetentionChoices are the periods offered (days; 0 keeps everything).
var RetentionChoices = []int{0, 90, 180, 365, 730, 1095}

// Service carries out data requests.
type Service struct {
	pool  *pgxpool.Pool
	files storage.Store
	log   *slog.Logger
	now   func() time.Time
}

// NewService creates a Service. now may be nil.
func NewService(pool *pgxpool.Pool, files storage.Store, log *slog.Logger, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	return &Service{pool: pool, files: files, log: log, now: now}
}

// SaveSettings changes the retention period and the privacy notice link.
func (s *Service) SaveSettings(ctx context.Context, actor store.User, days int, privacyURL string) error {
	ok := false
	for _, d := range RetentionChoices {
		ok = ok || d == days
	}
	if !ok {
		return &auth.FieldError{Field: "retention", Message: "Choose one of the periods."}
	}
	privacyURL = strings.TrimSpace(privacyURL)
	if privacyURL != "" {
		u, err := url.Parse(privacyURL)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return &auth.FieldError{Field: "privacy_url", Message: "Use a full https:// address, like https://www.mino.ai/privacy."}
		}
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		if _, err := q.UpdatePrivacySettings(ctx, store.UpdatePrivacySettingsParams{ID: actor.OrganizationID, RetentionDays: int32(days), PrivacyUrl: privacyURL}); err != nil {
			return err
		}
		return audit.Record(ctx, q, audit.Entry{
			OrgID: actor.OrganizationID, ActorID: &actor.ID, Action: audit.PrivacyUpdated, TargetType: "organization",
			TargetID: actor.OrganizationID.String(), Meta: map[string]any{"keep conversations": RetentionLabel(days), "privacy notice": privacyURL},
		})
	})
}

// RetentionLabel describes a retention period.
func RetentionLabel(days int) string {
	switch days {
	case 0:
		return "Until deleted"
	case 365:
		return "1 year"
	case 730:
		return "2 years"
	case 1095:
		return "3 years"
	}
	return fmt.Sprintf("%d days", days)
}

// ---- access request: a copy of the customer's data -----------------------------------

// Export is everything stored about one customer.
type Export struct {
	ExportedAt    time.Time            `json:"exported_at"`
	Company       string               `json:"company"`
	Contact       ExportContact        `json:"contact"`
	Identities    []ExportIdentity     `json:"identities"`
	Conversations []ExportConversation `json:"conversations"`
	Tickets       []ExportTicket       `json:"tickets"`
}

// ExportContact is the contact's details.
type ExportContact struct {
	Name      string    `json:"name"`
	Email     string    `json:"email,omitempty"`
	Phone     string    `json:"phone,omitempty"`
	FirstSeen time.Time `json:"first_seen"`
	LastSeen  time.Time `json:"last_seen"`
}

// ExportIdentity is a way the customer reached the company.
type ExportIdentity struct {
	Channel string    `json:"channel"`
	ID      string    `json:"id"`
	Since   time.Time `json:"since"`
}

// ExportConversation is one conversation and its messages.
type ExportConversation struct {
	ID       string          `json:"id"`
	Channel  string          `json:"channel"`
	Status   string          `json:"status"`
	Started  time.Time       `json:"started"`
	Closed   *time.Time      `json:"closed,omitempty"`
	Rating   int             `json:"rating,omitempty"`
	Messages []ExportMessage `json:"messages"`
}

// ExportMessage is one message.
type ExportMessage struct {
	From       string    `json:"from"`
	ForTeam    bool      `json:"internal_note,omitempty"`
	Text       string    `json:"text,omitempty"`
	Attachment string    `json:"attachment,omitempty"`
	At         time.Time `json:"at"`
}

// ExportTicket is a ticket about the customer.
type ExportTicket struct {
	Number      int64     `json:"number"`
	Subject     string    `json:"subject"`
	Description string    `json:"description,omitempty"`
	Status      string    `json:"status"`
	Opened      time.Time `json:"opened"`
}

// ExportContact gathers a customer's data and records the request in the
// audit log.
func (s *Service) Export(ctx context.Context, actor store.User, contactID uuid.UUID) (Export, error) {
	q := store.New(s.pool)
	c, err := q.GetContact(ctx, store.GetContactParams{ID: contactID, OrganizationID: actor.OrganizationID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Export{}, ErrNotFound
	}
	if err != nil {
		return Export{}, err
	}
	o, err := q.GetOrganization(ctx, actor.OrganizationID)
	if err != nil {
		return Export{}, err
	}
	out := Export{ExportedAt: s.now().UTC(), Company: o.Name, Contact: ExportContact{Name: c.Name, FirstSeen: c.CreatedAt, LastSeen: c.LastSeenAt}}
	if c.Email != nil {
		out.Contact.Email = *c.Email
	}
	if c.Phone != nil {
		out.Contact.Phone = *c.Phone
	}
	ids, err := q.ListContactIdentities(ctx, contactID)
	if err != nil {
		return out, err
	}
	for _, i := range ids {
		id := i.ExternalID
		if i.Channel == store.ChannelTypeWebchat {
			id = "website chat visitor (stored as a one-way code)"
		}
		out.Identities = append(out.Identities, ExportIdentity{Channel: string(i.Channel), ID: id, Since: i.CreatedAt})
	}
	convs, err := q.ListContactConversations(ctx, contactID)
	if err != nil {
		return out, err
	}
	msgs, err := q.ListContactMessages(ctx, contactID)
	if err != nil {
		return out, err
	}
	ratings, err := q.ListContactRatings(ctx, contactID)
	if err != nil {
		return out, err
	}
	for _, cv := range convs {
		ec := ExportConversation{ID: cv.ID.String(), Channel: string(cv.Channel), Status: string(cv.Status), Started: cv.CreatedAt, Closed: cv.ClosedAt, Messages: []ExportMessage{}}
		for _, r := range ratings {
			if r.ConversationID == cv.ID {
				ec.Rating = int(r.Rating)
			}
		}
		for _, m := range msgs {
			if m.ConversationID != cv.ID {
				continue
			}
			from := "customer"
			switch m.Sender {
			case store.MessageSenderAgent:
				from = "staff: " + m.SenderName
			case store.MessageSenderBot:
				from = "AI assistant"
			case store.MessageSenderSystem:
				from = "automatic message"
			}
			ec.Messages = append(ec.Messages, ExportMessage{From: from, ForTeam: m.Internal, Text: m.Body, Attachment: m.MediaFilename, At: m.CreatedAt})
		}
		out.Conversations = append(out.Conversations, ec)
	}
	tickets, err := q.ListTicketsForContact(ctx, &contactID)
	if err != nil {
		return out, err
	}
	for _, t := range tickets {
		out.Tickets = append(out.Tickets, ExportTicket{Number: t.Number, Subject: t.Subject, Description: t.Description, Status: string(t.Status), Opened: t.CreatedAt})
	}
	err = audit.Record(ctx, q, audit.Entry{
		OrgID: actor.OrganizationID, ActorID: &actor.ID, Action: audit.ContactExported, TargetType: "contact", TargetID: contactID.String(),
	})
	return out, err
}

// ---- deletion request ----------------------------------------------------------------

// Deleted says what a deletion removed.
type Deleted struct {
	Conversations int
	Files         int
	Tickets       int64
}

// DeleteContact removes a customer's details, conversations, messages,
// attachments and ratings. Their tickets stay for reports, without their
// details or comments. The audit log keeps only that it happened.
func (s *Service) DeleteContact(ctx context.Context, actor store.User, contactID uuid.UUID) (Deleted, error) {
	q := store.New(s.pool)
	if _, err := q.GetContact(ctx, store.GetContactParams{ID: contactID, OrganizationID: actor.OrganizationID}); errors.Is(err, pgx.ErrNoRows) {
		return Deleted{}, ErrNotFound
	} else if err != nil {
		return Deleted{}, err
	}
	var d Deleted
	convs, err := q.ListContactConversations(ctx, contactID)
	if err != nil {
		return d, err
	}
	d.Conversations = len(convs)
	keys, err := q.ListContactMediaKeys(ctx, contactID)
	if err != nil {
		return d, err
	}
	// Files first: if the database step then fails, retrying finds no files
	// to delete, which is fine; the other way round would leave orphans.
	for _, k := range keys {
		if err := s.files.Delete(ctx, k); err != nil {
			return d, fmt.Errorf("privacy: deleting a file: %w", err)
		}
		d.Files++
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		if err := q.DeleteContactTicketEvents(ctx, &contactID); err != nil {
			return err
		}
		n, err := q.AnonymiseContactTickets(ctx, &contactID)
		if err != nil {
			return err
		}
		d.Tickets = n
		if _, err := q.DeleteContact(ctx, store.DeleteContactParams{ID: contactID, OrganizationID: actor.OrganizationID}); err != nil {
			return err
		}
		return audit.Record(ctx, q, audit.Entry{
			OrgID: actor.OrganizationID, ActorID: &actor.ID, Action: audit.ContactDeleted, TargetType: "contact", TargetID: contactID.String(),
			Meta: map[string]any{"conversations": d.Conversations, "files": d.Files, "tickets kept without details": d.Tickets},
		})
	})
	return d, err
}

// ---- retention ---------------------------------------------------------------------------

// ApplyRetention deletes closed conversations (with their attachments),
// customers left with nothing, and closed tickets older than each company's
// retention period. Run daily.
func (s *Service) ApplyRetention(ctx context.Context) error {
	q := store.New(s.pool)
	orgs, err := q.ListRetentionOrganizations(ctx)
	if err != nil {
		return err
	}
	for _, o := range orgs {
		before := s.now().AddDate(0, 0, -int(o.RetentionDays))
		var convs, contacts, tickets int64
		for {
			ids, err := q.ListExpiredConversations(ctx, store.ListExpiredConversationsParams{OrganizationID: o.ID, Before: before})
			if err != nil {
				return err
			}
			for _, id := range ids {
				keys, err := q.ListConversationMediaKeys(ctx, id)
				if err != nil {
					return err
				}
				for _, k := range keys {
					if err := s.files.Delete(ctx, k); err != nil {
						return err
					}
				}
				if err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
					q := store.New(tx)
					if err := q.AnonymiseConversationTickets(ctx, &id); err != nil {
						return err
					}
					return q.DeleteConversation(ctx, id)
				}); err != nil {
					return err
				}
				convs++
			}
			if len(ids) < 1000 {
				break
			}
		}
		if contacts, err = q.DeleteIdleContacts(ctx, store.DeleteIdleContactsParams{OrganizationID: o.ID, Before: before}); err != nil {
			return err
		}
		if tickets, err = q.DeleteOldTickets(ctx, store.DeleteOldTicketsParams{OrganizationID: o.ID, Before: &before}); err != nil {
			return err
		}
		if convs+contacts+tickets == 0 {
			continue
		}
		s.log.Info("retention: old data deleted", "organization", o.ID, "conversations", convs, "contacts", contacts, "tickets", tickets)
		if err := audit.Record(ctx, q, audit.Entry{
			OrgID: o.ID, Action: audit.RetentionApplied, TargetType: "organization", TargetID: o.ID.String(),
			Meta: map[string]any{"conversations": convs, "contacts": contacts, "tickets": tickets, "older than": before.Format("2 Jan 2006")},
		}); err != nil {
			return err
		}
	}
	return nil
}
