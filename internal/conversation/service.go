// Package conversation holds contacts, conversations and messages: what
// customers send, what agents reply, and who is handling what.
package conversation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wsbkhairulazryy/minochat/internal/auth"
	"github.com/wsbkhairulazryy/minochat/internal/event"
	"github.com/wsbkhairulazryy/minochat/internal/integration"
	"github.com/wsbkhairulazryy/minochat/internal/notify"
	"github.com/wsbkhairulazryy/minochat/internal/org"
	"github.com/wsbkhairulazryy/minochat/internal/platform/storage"
	"github.com/wsbkhairulazryy/minochat/internal/realtime"
	"github.com/wsbkhairulazryy/minochat/internal/store"
	"github.com/wsbkhairulazryy/minochat/internal/whatsapp"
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
	ErrNotFound     = errors.New("conversation: not found")
	ErrClosed       = errors.New("conversation: closed")
	ErrForbidden    = errors.New("conversation: not allowed")
	ErrWindowClosed = errors.New("conversation: WhatsApp's 24-hour reply window has closed")
)

// Queue runs work in the background (River jobs), as part of the caller's
// database transaction where one is given.
type Queue interface {
	SendWhatsApp(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, messageID int64, tmpl *whatsapp.TemplateSend) error
	DownloadMedia(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, messageID int64) error
	ProcessWhatsAppWebhook(ctx context.Context, integrationID uuid.UUID, payload []byte) error
	BotReply(ctx context.Context, tx pgx.Tx, orgID, convID uuid.UUID, messageID int64) error
	// RouteConversation picks a team for a conversation waiting for a person,
	// then hands out waiting conversations.
	RouteConversation(ctx context.Context, tx pgx.Tx, orgID, convID uuid.UUID, messageID int64) error
	// AssignWaiting hands out waiting conversations to available agents.
	AssignWaiting(ctx context.Context, orgID uuid.UUID) error
	// Automate runs the automation rules for an event, as part of tx (nil:
	// on its own).
	Automate(ctx context.Context, tx pgx.Tx, ev event.Event) error
}

// Service implements the rules.
type Service struct {
	pool         *pgxpool.Pool
	hub          realtime.Hub
	now          func() time.Time
	queue        Queue
	integrations *integration.Service
	files        storage.Store
	httpClient   *http.Client
	templates    templateCache
	notify       *notify.Service
}

// SetNotifier connects notifications (the bell), created after the Service.
func (s *Service) SetNotifier(n *notify.Service) { s.notify = n }

// Options are the Service's collaborators. Queue, Integrations and Files
// are needed for WhatsApp; Now and HTTPClient are for tests.
type Options struct {
	Hub          realtime.Hub
	Queue        Queue
	Integrations *integration.Service
	Files        storage.Store
	Now          func() time.Time
	HTTPClient   *http.Client
}

// NewService creates a Service.
func NewService(pool *pgxpool.Pool, o Options) *Service {
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Service{
		pool: pool, hub: o.Hub, now: o.Now, queue: o.Queue,
		integrations: o.Integrations, files: o.Files, httpClient: o.HTTPClient,
		templates: templateCache{entries: map[uuid.UUID]cachedTemplates{}},
	}
}

// SetQueue connects the background queue, which is created after the Service.
func (s *Service) SetQueue(q Queue) { s.queue = q }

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
	r, err := s.Receive(ctx, o, Inbound{
		Channel: store.ChannelTypeWebchat, Identity: VisitorID(token),
		Name: name, Email: email, Body: body,
	})
	return r.Contact, err
}

// Inbound is a message from a customer on any channel.
type Inbound struct {
	Channel       store.ChannelType
	IntegrationID *uuid.UUID
	Identity      string // visitor token hash, or WhatsApp number
	Name          string
	Email         string
	Phone         string
	Body          string
	ExternalID    string // the channel's message id, to ignore repeats
	MediaKind     string
	MediaMime     string
	MediaFilename string
	MediaRemote   string // the channel's media id, downloaded in the background
}

// Received says what Receive stored.
type Received struct {
	Contact        store.Contact
	ConversationID uuid.UUID
	Duplicate      bool // the channel sent this message before
}

// Receive stores a customer's message: it finds or creates the contact and
// the open conversation, records the message, and sends the away message
// outside business hours.
func (s *Service) Receive(ctx context.Context, o store.Organization, in Inbound) (Received, error) {
	var res Received
	var conv store.Conversation
	newConversation := false
	flowAssign := false
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		var err error
		contact, err := q.FindContactByIdentity(ctx, store.FindContactByIdentityParams{
			OrganizationID: o.ID, Channel: in.Channel, ExternalID: in.Identity,
		})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			if contact, err = q.CreateContact(ctx, store.CreateContactParams{
				OrganizationID: o.ID, Name: in.Name, Email: optional(in.Email), Phone: optional(in.Phone),
			}); err != nil {
				return err
			}
			if err := q.CreateContactIdentity(ctx, store.CreateContactIdentityParams{
				OrganizationID: o.ID, ContactID: contact.ID, Channel: in.Channel, ExternalID: in.Identity,
			}); err != nil {
				return err
			}
		case err != nil:
			return err
		default:
			// Fill in details given later, without overwriting an agent's corrections.
			if (contact.Name == "" && in.Name != "") || (contact.Email == nil && in.Email != "") {
				newName, newEmail := contact.Name, contact.Email
				if newName == "" {
					newName = in.Name
				}
				if newEmail == nil {
					newEmail = optional(in.Email)
				}
				if contact, err = q.UpdateContactDetails(ctx, store.UpdateContactDetailsParams{
					ID: contact.ID, OrganizationID: o.ID, Name: newName, Email: newEmail,
				}); err != nil {
					return err
				}
			}
			if in.Phone != "" && contact.Phone == nil {
				if err := q.SetContactPhone(ctx, store.SetContactPhoneParams{ID: contact.ID, Phone: &in.Phone}); err != nil {
					return err
				}
			}
			if err := q.TouchContact(ctx, contact.ID); err != nil {
				return err
			}
		}
		res.Contact = contact

		conv, err = q.GetLatestConversationForContact(ctx, store.GetLatestConversationForContactParams{ContactID: contact.ID, Channel: in.Channel})
		// A rating ("5") for the conversation that was just closed.
		if n, ok := rating(in.Body); err == nil && ok && in.MediaKind == "" && s.awaitingRating(ctx, q, conv) {
			res.ConversationID = conv.ID
			return s.recordRating(ctx, tx, o, conv, in, n)
		}
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && conv.Status == store.ConversationStatusClosed) {
			newConversation = true
			conv, err = q.CreateConversation(ctx, store.CreateConversationParams{
				OrganizationID: o.ID, ContactID: contact.ID, Channel: in.Channel, IntegrationID: in.IntegrationID,
			})
			// The AI assistant answers new conversations first, if it's on.
			if err == nil && s.botEnabled(ctx, o, in.Channel) {
				if err = q.SetBotActive(ctx, store.SetBotActiveParams{ID: conv.ID, BotActive: true}); err == nil {
					conv.BotActive = true
					err = q.MarkBotStarted(ctx, conv.ID)
				}
			}
		}
		if err != nil {
			return err
		}
		res.ConversationID = conv.ID

		msg, err := q.CreateMessage(ctx, store.CreateMessageParams{
			OrganizationID: o.ID, ConversationID: conv.ID, Sender: store.MessageSenderContact, Body: in.Body,
			ExternalID: optional(in.ExternalID), MediaKind: in.MediaKind, MediaMime: in.MediaMime,
			MediaFilename: in.MediaFilename, MediaRemote: in.MediaRemote,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			res.Duplicate = true // a webhook retry; roll back so nothing changes
			return errDuplicate
		}
		if err != nil {
			return err
		}
		if in.MediaRemote != "" {
			if err := s.queue.DownloadMedia(ctx, tx, o.ID, msg.ID); err != nil {
				return err
			}
		}
		now := s.now()
		if err := q.RecordContactMessage(ctx, store.RecordContactMessageParams{
			ID: conv.ID, LastMessagePreview: previewOf(in.Body, in.MediaKind), SentAt: &now,
		}); err != nil {
			return err
		}
		// Automation rules: "a conversation starts" and "a customer writes".
		if newConversation {
			if err := s.queue.Automate(ctx, tx, event.Event{Kind: event.ConversationStarted, OrganizationID: o.ID, ConversationID: conv.ID, MessageID: msg.ID}); err != nil {
				return err
			}
		}
		if err := s.queue.Automate(ctx, tx, event.Event{Kind: event.MessageReceived, OrganizationID: o.ID, ConversationID: conv.ID, MessageID: msg.ID}); err != nil {
			return err
		}

		// "#1042": the customer checks on their ticket; answer straight away.
		if n, ok := ticketLookup(in.Body); ok && in.MediaKind == "" {
			return s.answerLookup(ctx, tx, o, conv, res.Contact.ID, n, in.Body)
		}
		// A chat menu answers first, if one is running or starts now.
		done, err := s.runFlow(ctx, tx, o, conv, res.Contact, in, newConversation, msg.ID)
		if err != nil || done.handled {
			flowAssign = done.assign
			return err
		}
		if conv.BotActive {
			// The assistant answers; it mentions business hours itself if
			// it hands over to a person.
			return s.queue.BotReply(ctx, tx, o.ID, conv.ID, msg.ID)
		}
		if conv.AssigneeID == nil {
			// Waiting for a person: choose the team's queue and hand it out.
			if err := s.queue.RouteConversation(ctx, tx, o.ID, conv.ID, msg.ID); err != nil {
				return err
			}
		}
		if !org.IsOpen(o, now) && (conv.LastAutoReplyAt == nil || now.Sub(*conv.LastAutoReplyAt) > autoReplyGap) {
			if err := s.sendAway(ctx, tx, o, conv, now); err != nil {
				return err
			}
		}
		return nil
	})
	if errors.Is(err, errDuplicate) {
		return res, nil
	}
	if err != nil {
		return res, err
	}

	topics := []string{realtime.OrgTopic(o.ID.String()), realtime.ConvTopic(conv.ID.String()), realtime.ContactTopic(res.Contact.ID.String())}
	s.hub.Publish(ctx, realtime.EventMessage, topics...)
	s.hub.Publish(ctx, realtime.EventInbox, realtime.OrgTopic(o.ID.String()))
	if newConversation {
		s.hub.Publish(ctx, realtime.EventConversation, realtime.OrgTopic(o.ID.String()))
	}
	if flowAssign && s.queue != nil {
		if err := s.queue.AssignWaiting(ctx, o.ID); err != nil {
			return res, err
		}
	}
	return res, nil
}

var errDuplicate = errors.New("duplicate message")

// sendAway stores the out-of-hours reply and, on WhatsApp, queues it to send.
func (s *Service) sendAway(ctx context.Context, tx pgx.Tx, o store.Organization, conv store.Conversation, now time.Time) error {
	q := store.New(tx)
	away := org.AwayMessage(o)
	params := store.CreateMessageParams{
		OrganizationID: o.ID, ConversationID: conv.ID, Sender: store.MessageSenderSystem, Body: away,
	}
	if conv.Channel == store.ChannelTypeWhatsapp {
		params.Delivery = store.NullDeliveryStatus{DeliveryStatus: store.DeliveryStatusPending, Valid: true}
	}
	msg, err := q.CreateMessage(ctx, params)
	if err != nil {
		return err
	}
	if err := q.RecordAutoReply(ctx, store.RecordAutoReplyParams{ID: conv.ID, SentAt: &now}); err != nil {
		return err
	}
	if conv.Channel == store.ChannelTypeWhatsapp {
		return s.queue.SendWhatsApp(ctx, tx, o.ID, msg.ID, nil)
	}
	return nil
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// previewOf describes a message in the inbox list.
func previewOf(body, mediaKind string) string {
	if body != "" {
		return preview(body)
	}
	switch mediaKind {
	case "image":
		return "📷 Photo"
	case "video":
		return "🎬 Video"
	case "audio":
		return "🎤 Voice message"
	case "document":
		return "📄 Document"
	case "sticker":
		return "Sticker"
	}
	return ""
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
	whatsApp := c.Channel == store.ChannelTypeWhatsapp
	if whatsApp {
		if open, _ := s.ReplyWindow(c); !open {
			return ErrWindowClosed
		}
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		params := store.CreateMessageParams{
			OrganizationID: agent.OrganizationID, ConversationID: id, Sender: store.MessageSenderAgent,
			SenderUserID: &agent.ID, Body: body,
		}
		if whatsApp {
			params.Delivery = store.NullDeliveryStatus{DeliveryStatus: store.DeliveryStatusPending, Valid: true}
		}
		msg, err := q.CreateMessage(ctx, params)
		if err != nil {
			return err
		}
		if whatsApp {
			if err := s.queue.SendWhatsApp(ctx, tx, agent.OrganizationID, msg.ID, nil); err != nil {
				return err
			}
		}
		// Replying to the customer is the first response on their tickets.
		if _, err := q.MarkConversationTicketsResponded(ctx, &id); err != nil {
			return err
		}
		if c.BotActive { // a person replied, so the assistant steps back
			if err := q.SetBotActive(ctx, store.SetBotActiveParams{ID: id, HandoffReason: "agent_took_over"}); err != nil {
				return err
			}
		}
		return q.RecordAgentMessage(ctx, store.RecordAgentMessageParams{ID: id, LastMessagePreview: preview(body), UserID: agent.ID})
	})
	if err != nil {
		return err
	}
	s.publishChange(ctx, c, realtime.EventMessage)
	if c.AssigneeID == nil || c.BotActive {
		// Replying assigned it to this agent, or took it over from the assistant.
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
	batch := &notify.Batch{}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		if err := q.SetConversationAssignee(ctx, store.SetConversationAssigneeParams{ID: id, AssigneeID: assignee}); err != nil {
			return err
		}
		if assignee == nil {
			return nil
		}
		if err := q.TouchUserAssigned(ctx, *assignee); err != nil {
			return err
		}
		return s.notifyAssigned(ctx, tx, batch, agent.OrganizationID, *assignee, &agent.ID, id, DisplayName(c.ContactName, c.ContactID))
	})
	if err != nil {
		return err
	}
	if s.notify != nil {
		s.notify.Publish(ctx, batch)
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
	if closed {
		s.askForRating(ctx, c)
		if s.queue != nil {
			_ = s.queue.Automate(ctx, nil, event.Event{Kind: event.ConversationClosed, OrganizationID: c.OrganizationID, ConversationID: c.ID})
		}
	}
	if closed && c.AssigneeID != nil && s.queue != nil {
		// The agent has room for another conversation.
		return s.queue.AssignWaiting(ctx, agent.OrganizationID)
	}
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

// List returns the conversations in one inbox view: unassigned, mine, bot,
// all, closed, or a team's open conversations ("team:<id>", or "team:none"
// for the general queue).
func (s *Service) List(ctx context.Context, agent store.User, view string) ([]store.ListConversationsRow, error) {
	status, v, team := store.ConversationStatusOpen, view, ""
	switch {
	case view == "unassigned", view == "mine", view == "all", view == "bot":
	case view == "closed":
		status, v = store.ConversationStatusClosed, "all"
	case strings.HasPrefix(view, "team:"):
		v, team = "all", strings.TrimPrefix(view, "team:")
	default:
		return nil, ErrNotFound
	}
	return store.New(s.pool).ListConversations(ctx, store.ListConversationsParams{
		OrganizationID: agent.OrganizationID, Status: status, View: v, UserID: agent.ID, Team: team,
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
