// Package conversation holds contacts, conversations and messages: what
// customers send, what agents reply, and who is handling what.
package conversation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wsbkhairulazryy/minochat/internal/auth"
	"github.com/wsbkhairulazryy/minochat/internal/org"
	"github.com/wsbkhairulazryy/minochat/internal/realtime"
	"github.com/wsbkhairulazryy/minochat/internal/store"
)

// Limits.
const (
	MaxMessageLength = 4000
	previewLength    = 140
	// autoReplyGap stops the away message repeating on every message.
	autoReplyGap = 12 * time.Hour
)

// Errors returned to handlers.
var (
	ErrNotFound  = errors.New("conversation: not found")
	ErrClosed    = errors.New("conversation: closed")
	ErrForbidden = errors.New("conversation: not allowed")
)

// Service implements the rules.
type Service struct {
	pool *pgxpool.Pool
	hub  realtime.Hub
	now  func() time.Time
}

// NewService creates a Service. now may be nil.
func NewService(pool *pgxpool.Pool, hub realtime.Hub, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	return &Service{pool: pool, hub: hub, now: now}
}

// ---- helpers -----------------------------------------------------------------

// CleanBody trims a message and checks its length.
func CleanBody(body string) (string, error) {
	body = strings.TrimSpace(strings.ReplaceAll(body, "\r\n", "\n"))
	switch n := utf8.RuneCountInString(body); {
	case n == 0:
		return "", &auth.FieldError{Field: "body", Message: "Write a message first."}
	case n > MaxMessageLength:
		return "", &auth.FieldError{Field: "body", Message: "That message is too long. Split it into shorter ones."}
	}
	return body, nil
}

func preview(body string) string {
	body = strings.Join(strings.Fields(body), " ")
	if utf8.RuneCountInString(body) <= previewLength {
		return body
	}
	r := []rune(body)
	return string(r[:previewLength-1]) + "…"
}

// VisitorID turns a widget visitor token into the identity we store. Only
// the hash is kept, so a database leak doesn't let anyone impersonate visitors.
func VisitorID(token string) string {
	sum := sha256.Sum256([]byte("webchat:" + token))
	return hex.EncodeToString(sum[:])
}

// ValidVisitorToken checks the shape of a widget visitor token: 43
// characters of URL-safe base64 (256 random bits, made in the browser).
func ValidVisitorToken(token string) bool {
	if len(token) != 43 {
		return false
	}
	for _, r := range token {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// ---- the customer's side -------------------------------------------------------

// VisitorMessage is what someone types into the website widget.
type VisitorMessage struct {
	Name  string
	Email string
	Body  string
}

// Thread is a conversation and its messages, as the widget shows it.
type Thread struct {
	Contact      *store.Contact
	Conversation *store.Conversation
	Messages     []store.ListMessagesRow
}

// VisitorThread returns the visitor's latest conversation, if any.
func (s *Service) VisitorThread(ctx context.Context, o store.Organization, token string) (Thread, error) {
	q := store.New(s.pool)
	c, err := q.FindContactByIdentity(ctx, store.FindContactByIdentityParams{
		OrganizationID: o.ID, Channel: store.ChannelTypeWebchat, ExternalID: VisitorID(token),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return Thread{}, nil
	}
	if err != nil {
		return Thread{}, err
	}
	th := Thread{Contact: &c}
	conv, err := q.GetLatestConversationForContact(ctx, store.GetLatestConversationForContactParams{ContactID: c.ID, Channel: store.ChannelTypeWebchat})
	if errors.Is(err, pgx.ErrNoRows) {
		return th, nil
	}
	if err != nil {
		return th, err
	}
	th.Conversation = &conv
	th.Messages, err = q.ListMessages(ctx, conv.ID)
	return th, err
}

// ReceiveWebchat stores a message from the website widget. It creates the
// contact and conversation the first time, starts a new conversation if the
// last one was closed, and sends the away message outside business hours.
func (s *Service) ReceiveWebchat(ctx context.Context, o store.Organization, token string, in VisitorMessage) (store.Contact, error) {
	body, err := CleanBody(in.Body)
	if err != nil {
		return store.Contact{}, err
	}
	name := strings.TrimSpace(in.Name)
	if utf8.RuneCountInString(name) > 100 {
		return store.Contact{}, &auth.FieldError{Field: "name", Message: "Use at most 100 characters."}
	}
	email := auth.NormalizeEmail(in.Email)
	if email != "" {
		if msg := auth.ValidateEmail(email); msg != "" {
			return store.Contact{}, &auth.FieldError{Field: "email", Message: msg}
		}
	}

	var contact store.Contact
	var conv store.Conversation
	newConversation := false
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		var err error
		contact, err = q.FindContactByIdentity(ctx, store.FindContactByIdentityParams{
			OrganizationID: o.ID, Channel: store.ChannelTypeWebchat, ExternalID: VisitorID(token),
		})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			var emailPtr *string
			if email != "" {
				emailPtr = &email
			}
			if contact, err = q.CreateContact(ctx, store.CreateContactParams{OrganizationID: o.ID, Name: name, Email: emailPtr}); err != nil {
				return err
			}
			if err := q.CreateContactIdentity(ctx, store.CreateContactIdentityParams{
				OrganizationID: o.ID, ContactID: contact.ID, Channel: store.ChannelTypeWebchat, ExternalID: VisitorID(token),
			}); err != nil {
				return err
			}
		case err != nil:
			return err
		default:
			// Fill in details the visitor gives later, without overwriting an
			// agent's corrections.
			if (contact.Name == "" && name != "") || (contact.Email == nil && email != "") {
				newName, newEmail := contact.Name, contact.Email
				if newName == "" {
					newName = name
				}
				if newEmail == nil && email != "" {
					newEmail = &email
				}
				if contact, err = q.UpdateContactDetails(ctx, store.UpdateContactDetailsParams{
					ID: contact.ID, OrganizationID: o.ID, Name: newName, Email: newEmail,
				}); err != nil {
					return err
				}
			}
			if err := q.TouchContact(ctx, contact.ID); err != nil {
				return err
			}
		}

		conv, err = q.GetLatestConversationForContact(ctx, store.GetLatestConversationForContactParams{ContactID: contact.ID, Channel: store.ChannelTypeWebchat})
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && conv.Status == store.ConversationStatusClosed) {
			newConversation = true
			conv, err = q.CreateConversation(ctx, store.CreateConversationParams{
				OrganizationID: o.ID, ContactID: contact.ID, Channel: store.ChannelTypeWebchat,
			})
		}
		if err != nil {
			return err
		}

		if _, err := q.CreateMessage(ctx, store.CreateMessageParams{
			OrganizationID: o.ID, ConversationID: conv.ID, Sender: store.MessageSenderContact, Body: body,
		}); err != nil {
			return err
		}
		if err := q.RecordContactMessage(ctx, store.RecordContactMessageParams{ID: conv.ID, LastMessagePreview: preview(body)}); err != nil {
			return err
		}

		now := s.now()
		if !org.IsOpen(o, now) && (conv.LastAutoReplyAt == nil || now.Sub(*conv.LastAutoReplyAt) > autoReplyGap) {
			away := org.AwayMessage(o)
			if _, err := q.CreateMessage(ctx, store.CreateMessageParams{
				OrganizationID: o.ID, ConversationID: conv.ID, Sender: store.MessageSenderSystem, Body: away,
			}); err != nil {
				return err
			}
			if err := q.RecordAutoReply(ctx, store.RecordAutoReplyParams{ID: conv.ID, SentAt: &now}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return contact, err
	}

	topics := []string{realtime.OrgTopic(o.ID.String()), realtime.ConvTopic(conv.ID.String()), realtime.ContactTopic(contact.ID.String())}
	s.hub.Publish(ctx, realtime.EventMessage, topics...)
	s.hub.Publish(ctx, realtime.EventInbox, realtime.OrgTopic(o.ID.String()))
	if newConversation {
		s.hub.Publish(ctx, realtime.EventConversation, realtime.OrgTopic(o.ID.String()))
	}
	return contact, nil
}

// ---- the agent's side ----------------------------------------------------------

// Get returns a conversation in the agent's organization.
func (s *Service) Get(ctx context.Context, agent store.User, id uuid.UUID) (store.GetConversationRow, error) {
	c, err := store.New(s.pool).GetConversation(ctx, store.GetConversationParams{ID: id, OrganizationID: agent.OrganizationID})
	if errors.Is(err, pgx.ErrNoRows) {
		return c, ErrNotFound
	}
	return c, err
}

// Reply sends an agent's message. Replying to an unassigned conversation
// assigns it to the agent.
func (s *Service) Reply(ctx context.Context, agent store.User, id uuid.UUID, body string) error {
	body, err := CleanBody(body)
	if err != nil {
		return err
	}
	c, err := s.Get(ctx, agent, id)
	if err != nil {
		return err
	}
	if c.Status == store.ConversationStatusClosed {
		return ErrClosed
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		if _, err := q.CreateMessage(ctx, store.CreateMessageParams{
			OrganizationID: agent.OrganizationID, ConversationID: id, Sender: store.MessageSenderAgent,
			SenderUserID: &agent.ID, Body: body,
		}); err != nil {
			return err
		}
		return q.RecordAgentMessage(ctx, store.RecordAgentMessageParams{ID: id, LastMessagePreview: preview(body), UserID: agent.ID})
	})
	if err != nil {
		return err
	}
	s.publishChange(ctx, c, realtime.EventMessage)
	if c.AssigneeID == nil {
		// Replying assigned it to this agent.
		s.publishChange(ctx, c, realtime.EventConversation)
	}
	return nil
}

// CanAssign reports whether the agent may give the conversation to target
// (nil means unassigned). Agents can take an unassigned conversation or let
// go of their own; supervisors and admins can assign anyone.
func CanAssign(agent store.User, current *uuid.UUID, target *uuid.UUID) bool {
	if agent.Role != store.UserRoleAgent {
		return true
	}
	takingIt := target != nil && *target == agent.ID && (current == nil || *current == agent.ID)
	lettingGo := target == nil && current != nil && *current == agent.ID
	return takingIt || lettingGo
}

// Assign gives the conversation to someone, or to nobody.
func (s *Service) Assign(ctx context.Context, agent store.User, id uuid.UUID, assignee *uuid.UUID) error {
	c, err := s.Get(ctx, agent, id)
	if err != nil {
		return err
	}
	if !CanAssign(agent, c.AssigneeID, assignee) {
		return ErrForbidden
	}
	q := store.New(s.pool)
	if assignee != nil {
		u, err := q.GetUserInOrganization(ctx, store.GetUserInOrganizationParams{ID: *assignee, OrganizationID: agent.OrganizationID})
		if err != nil || u.Status != store.UserStatusActive {
			return ErrForbidden
		}
	}
	if err := q.SetConversationAssignee(ctx, store.SetConversationAssigneeParams{ID: id, AssigneeID: assignee}); err != nil {
		return err
	}
	s.publishChange(ctx, c, realtime.EventConversation)
	return nil
}

// SetClosed closes or reopens a conversation.
func (s *Service) SetClosed(ctx context.Context, agent store.User, id uuid.UUID, closed bool) error {
	c, err := s.Get(ctx, agent, id)
	if err != nil {
		return err
	}
	q := store.New(s.pool)
	if closed {
		err = q.CloseConversation(ctx, id)
	} else {
		err = q.ReopenConversation(ctx, id)
	}
	if err != nil {
		return err
	}
	s.publishChange(ctx, c, realtime.EventConversation)
	return nil
}

// publishChange tells the inbox, anyone viewing the conversation, and the
// customer's widget.
func (s *Service) publishChange(ctx context.Context, c store.GetConversationRow, event string) {
	orgT, convT, contactT := realtime.OrgTopic(c.OrganizationID.String()), realtime.ConvTopic(c.ID.String()), realtime.ContactTopic(c.ContactID.String())
	s.hub.Publish(ctx, event, convT, contactT)
	if event != realtime.EventInbox {
		s.hub.Publish(ctx, realtime.EventInbox, orgT)
	}
}

// List returns the conversations in one inbox view.
func (s *Service) List(ctx context.Context, agent store.User, view string) ([]store.ListConversationsRow, error) {
	status, v := store.ConversationStatusOpen, view
	switch view {
	case "unassigned", "mine", "all":
	case "closed":
		status, v = store.ConversationStatusClosed, "all"
	default:
		return nil, ErrNotFound
	}
	return store.New(s.pool).ListConversations(ctx, store.ListConversationsParams{
		OrganizationID: agent.OrganizationID, Status: status, View: v, UserID: agent.ID,
	})
}

// Counts returns how many open conversations are in each view.
func (s *Service) Counts(ctx context.Context, agent store.User) (store.CountInboxRow, error) {
	return store.New(s.pool).CountInbox(ctx, store.CountInboxParams{OrganizationID: agent.OrganizationID, UserID: agent.ID})
}

// Messages returns the newest messages of a conversation, oldest first.
func (s *Service) Messages(ctx context.Context, id uuid.UUID) ([]store.ListMessagesRow, error) {
	return store.New(s.pool).ListMessages(ctx, id)
}

// ---- contacts ------------------------------------------------------------------

// UpdateContact lets an agent correct a contact's name and email.
func (s *Service) UpdateContact(ctx context.Context, agent store.User, id uuid.UUID, name, email string) (store.Contact, error) {
	name = strings.TrimSpace(name)
	if utf8.RuneCountInString(name) > 100 {
		return store.Contact{}, &auth.FieldError{Field: "name", Message: "Use at most 100 characters."}
	}
	email = auth.NormalizeEmail(email)
	var emailPtr *string
	if email != "" {
		if msg := auth.ValidateEmail(email); msg != "" {
			return store.Contact{}, &auth.FieldError{Field: "email", Message: msg}
		}
		emailPtr = &email
	}
	c, err := store.New(s.pool).UpdateContactDetails(ctx, store.UpdateContactDetailsParams{
		ID: id, OrganizationID: agent.OrganizationID, Name: name, Email: emailPtr,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return c, ErrNotFound
	}
	if err == nil {
		s.hub.Publish(ctx, realtime.EventInbox, realtime.OrgTopic(agent.OrganizationID.String()))
	}
	return c, err
}

// DisplayName is the contact's name, or "Visitor 3f2a" if they gave none.
func DisplayName(name string, id uuid.UUID) string {
	if strings.TrimSpace(name) != "" {
		return name
	}
	return "Visitor " + id.String()[:4]
}
