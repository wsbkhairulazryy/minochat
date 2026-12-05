package conversation

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/wsbkhairulazryy/minochat/internal/auth"
	"github.com/wsbkhairulazryy/minochat/internal/integration"
	"github.com/wsbkhairulazryy/minochat/internal/realtime"
	"github.com/wsbkhairulazryy/minochat/internal/store"
	"github.com/wsbkhairulazryy/minochat/internal/whatsapp"
)

// ReplyWindow is how long after the customer's last message WhatsApp
// allows free-form replies. After that, only approved templates.
const ReplyWindow = 24 * time.Hour

// ReplyWindow reports whether free-form replies are allowed, and for how long.
func (s *Service) ReplyWindow(c store.GetConversationRow) (open bool, left time.Duration) {
	if c.Channel != store.ChannelTypeWhatsapp {
		return true, 0
	}
	if c.LastContactMessageAt == nil {
		return false, 0
	}
	left = c.LastContactMessageAt.Add(ReplyWindow).Sub(s.now())
	return left > 0, left
}

func (s *Service) client(w integration.WhatsApp) whatsapp.Client {
	return whatsapp.Client{
		Base: w.Config.APIBase, Version: w.Config.APIVersion,
		PhoneNumberID: w.Config.PhoneNumberID, WABAID: w.Config.WABAID,
		Token: w.Secrets.AccessToken, HTTP: s.httpClient,
	}
}

// TestWhatsApp checks a connection by asking Meta about the phone number,
// and records the result.
func (s *Service) TestWhatsApp(ctx context.Context, w integration.WhatsApp) (whatsapp.PhoneNumber, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	p, err := s.client(w).GetPhoneNumber(ctx)
	status, msg := store.IntegrationStatusActive, ""
	if err != nil {
		status, msg = store.IntegrationStatusError, err.Error()
	}
	if w.Status == store.IntegrationStatusDisabled {
		status = store.IntegrationStatusDisabled
	}
	if serr := s.integrations.SetStatus(ctx, w.ID, status, msg); serr != nil && err == nil {
		err = serr
	}
	return p, err
}

// ---- incoming -------------------------------------------------------------------

// QueueWebhook stores a webhook delivery for processing in the background,
// so Meta gets its 200 response quickly and nothing is lost on a restart.
func (s *Service) QueueWebhook(ctx context.Context, integrationID uuid.UUID, payload []byte) error {
	return s.queue.ProcessWhatsAppWebhook(ctx, integrationID, payload)
}

// ProcessWhatsAppWebhook handles a webhook delivery: new messages go into
// the inbox; status updates move the ticks on messages we sent.
func (s *Service) ProcessWhatsAppWebhook(ctx context.Context, integrationID uuid.UUID, payload []byte) error {
	w, err := s.integrations.WhatsAppByID(ctx, uuid.Nil, integrationID)
	if errors.Is(err, integration.ErrNotFound) {
		return nil // deleted since; nothing to do
	}
	if err != nil {
		return err
	}
	if w.Status == store.IntegrationStatusDisabled {
		return nil
	}
	o, err := store.New(s.pool).GetOrganization(ctx, w.OrganizationID)
	if err != nil {
		return err
	}

	var p whatsapp.Payload
	if err := json.Unmarshal(payload, &p); err != nil {
		return nil // malformed; retrying won't help
	}
	for _, e := range p.Entry {
		for _, ch := range e.Changes {
			v := ch.Value
			if ch.Field != "messages" || v.Metadata.PhoneNumberID != w.Config.PhoneNumberID {
				continue // another number on the same app
			}
			names := map[string]string{}
			for _, c := range v.Contacts {
				names[c.WaID] = c.Profile.Name
			}
			for _, m := range v.Messages {
				if err := s.receiveWhatsApp(ctx, o, w, m, names[m.From]); err != nil {
					return err
				}
			}
			for _, st := range v.Statuses {
				if err := s.applyStatus(ctx, o.ID, st); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (s *Service) receiveWhatsApp(ctx context.Context, o store.Organization, w integration.WhatsApp, m whatsapp.Message, name string) error {
	in, ok := m.Read()
	if !ok || m.From == "" {
		return nil
	}
	inbound := Inbound{
		Channel: store.ChannelTypeWhatsapp, IntegrationID: &w.ID, Identity: m.From,
		Name: name, Phone: "+" + m.From, Body: in.Body, ExternalID: m.ID, MediaKind: in.MediaKind,
	}
	if in.Media != nil {
		inbound.MediaMime, inbound.MediaFilename, inbound.MediaRemote = in.Media.MimeType, in.Media.Filename, in.Media.ID
	}
	_, err := s.Receive(ctx, o, inbound)
	return err
}

func (s *Service) applyStatus(ctx context.Context, orgID uuid.UUID, st whatsapp.Status) error {
	var delivery store.DeliveryStatus
	errText := ""
	switch st.Status {
	case "sent":
		delivery = store.DeliveryStatusSent
	case "delivered":
		delivery = store.DeliveryStatusDelivered
	case "read":
		delivery = store.DeliveryStatusRead
	case "failed":
		delivery, errText = store.DeliveryStatusFailed, st.ErrorText()
	default:
		return nil
	}
	convID, err := store.New(s.pool).UpdateDeliveryByExternalID(ctx, store.UpdateDeliveryByExternalIDParams{
		OrganizationID: orgID, ExternalID: &st.ID, DeliveryError: errText,
		Delivery: store.NullDeliveryStatus{DeliveryStatus: delivery, Valid: true},
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // unknown message, or an older status arriving late
	}
	if err != nil {
		return err
	}
	s.hub.Publish(ctx, realtime.EventMessage, realtime.ConvTopic(convID.String()))
	if delivery == store.DeliveryStatusFailed {
		s.hub.Publish(ctx, realtime.EventInbox, realtime.OrgTopic(orgID.String()))
	}
	return nil
}

// DownloadMedia copies an attachment from WhatsApp into our file storage.
// WhatsApp only keeps media for a limited time, so it's done straight away.
func (s *Service) DownloadMedia(ctx context.Context, orgID uuid.UUID, messageID int64) error {
	q := store.New(s.pool)
	m, err := q.GetMessage(ctx, store.GetMessageParams{ID: messageID, OrganizationID: orgID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil || m.MediaRemote == "" {
		return err
	}
	c, err := q.GetConversation(ctx, store.GetConversationParams{ID: m.ConversationID, OrganizationID: orgID})
	if err != nil {
		return err
	}
	if c.IntegrationID == nil {
		return nil
	}
	w, err := s.integrations.WhatsAppByID(ctx, orgID, *c.IntegrationID)
	if err != nil {
		return err
	}
	data, mime, err := s.client(w).DownloadMedia(ctx, m.MediaRemote)
	if err != nil {
		return err
	}
	if mime == "" {
		mime = m.MediaMime
	}
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	key := path.Join("media", orgID.String(), fmt.Sprintf("%d-%s", m.ID, hex.EncodeToString(b)))
	if err := s.files.Put(ctx, key, data, mime); err != nil {
		return err
	}
	if err := q.SetMessageMedia(ctx, store.SetMessageMediaParams{ID: m.ID, MediaKey: key, MediaMime: mime}); err != nil {
		return err
	}
	s.hub.Publish(ctx, realtime.EventMessage, realtime.ConvTopic(m.ConversationID.String()))
	return nil
}

// ---- outgoing -------------------------------------------------------------------

// SendWhatsApp sends a stored message through WhatsApp. It's run by the
// background queue; returning an error makes the queue try again later.
// finalAttempt marks the message failed instead of leaving it pending.
func (s *Service) SendWhatsApp(ctx context.Context, orgID uuid.UUID, messageID int64, tmpl *whatsapp.TemplateSend, finalAttempt bool) error {
	q := store.New(s.pool)
	m, err := q.GetMessage(ctx, store.GetMessageParams{ID: messageID, OrganizationID: orgID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if m.Delivery.Valid && m.Delivery.DeliveryStatus != store.DeliveryStatusPending && m.Delivery.DeliveryStatus != store.DeliveryStatusFailed {
		return nil // already sent
	}
	c, err := q.GetConversation(ctx, store.GetConversationParams{ID: m.ConversationID, OrganizationID: orgID})
	if err != nil {
		return err
	}
	fail := func(msg string) error {
		if err := q.MarkMessageFailed(ctx, store.MarkMessageFailedParams{ID: m.ID, DeliveryError: msg}); err != nil {
			return err
		}
		s.publishChange(ctx, c, realtime.EventMessage)
		return nil
	}
	if c.IntegrationID == nil {
		return fail("This conversation isn't linked to a WhatsApp number.")
	}
	w, err := s.integrations.WhatsAppByID(ctx, orgID, *c.IntegrationID)
	if errors.Is(err, integration.ErrNotFound) {
		return fail("The WhatsApp connection for this conversation was removed.")
	}
	if err != nil {
		return err
	}
	if w.Status == store.IntegrationStatusDisabled {
		return fail("The WhatsApp connection is turned off in Settings → Integrations.")
	}
	to, err := q.GetContactIdentity(ctx, store.GetContactIdentityParams{ContactID: c.ContactID, Channel: store.ChannelTypeWhatsapp})
	if err != nil {
		return fail("This contact has no WhatsApp number.")
	}

	var wamid string
	if tmpl != nil {
		wamid, err = s.client(w).SendTemplate(ctx, to, *tmpl)
	} else if len(m.Options) > 0 {
		wamid, err = s.client(w).SendChoices(ctx, to, m.Body, m.Options)
	} else {
		wamid, err = s.client(w).SendText(ctx, to, m.Body)
	}
	if err != nil {
		if whatsapp.IsTemporary(err) && !finalAttempt {
			return err // the queue tries again with a growing delay
		}
		return fail(err.Error())
	}
	if err := q.MarkMessageSent(ctx, store.MarkMessageSentParams{ID: m.ID, ExternalID: &wamid}); err != nil {
		return err
	}
	s.publishChange(ctx, c, realtime.EventMessage)
	return nil
}

// RetryMessage sends a failed message again.
func (s *Service) RetryMessage(ctx context.Context, agent store.User, convID uuid.UUID, messageID int64) error {
	c, err := s.Get(ctx, agent, convID)
	if err != nil {
		return err
	}
	q := store.New(s.pool)
	m, err := q.GetMessage(ctx, store.GetMessageParams{ID: messageID, OrganizationID: agent.OrganizationID})
	if err != nil || m.ConversationID != c.ID {
		return ErrNotFound
	}
	if !m.Delivery.Valid || m.Delivery.DeliveryStatus != store.DeliveryStatusFailed {
		return nil
	}
	if m.TemplateName != "" {
		return ErrForbidden // templates need their values again; send a new one
	}
	if open, _ := s.ReplyWindow(c); !open {
		return ErrWindowClosed
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := store.New(tx).MarkMessagePending(ctx, m.ID); err != nil {
			return err
		}
		return s.queue.SendWhatsApp(ctx, tx, agent.OrganizationID, m.ID, nil)
	})
	if err == nil {
		s.publishChange(ctx, c, realtime.EventMessage)
	}
	return err
}

// ---- templates ------------------------------------------------------------------

type cachedTemplates struct {
	at   time.Time
	list []whatsapp.Template
}

type templateCache struct {
	mu      sync.Mutex
	entries map[uuid.UUID]cachedTemplates
}

// Templates lists the approved templates for the conversation's number,
// cached for five minutes.
func (s *Service) Templates(ctx context.Context, agent store.User, convID uuid.UUID) ([]whatsapp.Template, error) {
	c, err := s.Get(ctx, agent, convID)
	if err != nil {
		return nil, err
	}
	if c.IntegrationID == nil {
		return nil, nil
	}
	s.templates.mu.Lock()
	cached, ok := s.templates.entries[*c.IntegrationID]
	s.templates.mu.Unlock()
	if ok && time.Since(cached.at) < 5*time.Minute {
		return cached.list, nil
	}
	w, err := s.integrations.WhatsAppByID(ctx, agent.OrganizationID, *c.IntegrationID)
	if err != nil {
		return nil, err
	}
	list, err := s.client(w).ListTemplates(ctx)
	if err != nil {
		return nil, err
	}
	s.templates.mu.Lock()
	s.templates.entries[*c.IntegrationID] = cachedTemplates{at: time.Now(), list: list}
	s.templates.mu.Unlock()
	return list, nil
}

// SendTemplate sends an approved template, which WhatsApp allows at any time.
func (s *Service) SendTemplate(ctx context.Context, agent store.User, convID uuid.UUID, name string, params []string) error {
	c, err := s.Get(ctx, agent, convID)
	if err != nil {
		return err
	}
	if c.Status == store.ConversationStatusClosed {
		return ErrClosed
	}
	list, err := s.Templates(ctx, agent, convID)
	if err != nil {
		return err
	}
	var tpl *whatsapp.Template
	for i := range list {
		if list[i].Name == name {
			tpl = &list[i]
		}
	}
	if tpl == nil {
		return &auth.FieldError{Field: "template", Message: "Choose a template."}
	}
	if len(params) != tpl.Params {
		return &auth.FieldError{Field: "template", Message: "Fill in every value."}
	}
	for i, p := range params {
		params[i] = strings.TrimSpace(p)
		if params[i] == "" || strings.ContainsAny(params[i], "\n\t") || len([]rune(params[i])) > 500 {
			return &auth.FieldError{Field: "template", Message: "Each value must be filled in, on one line, up to 500 characters."}
		}
	}
	body := whatsapp.FillTemplate(tpl.Body, params)
	send := &whatsapp.TemplateSend{Name: tpl.Name, Language: tpl.Language, Params: params}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		msg, err := q.CreateMessage(ctx, store.CreateMessageParams{
			OrganizationID: agent.OrganizationID, ConversationID: convID, Sender: store.MessageSenderAgent,
			SenderUserID: &agent.ID, Body: body, TemplateName: tpl.Name,
			Delivery: store.NullDeliveryStatus{DeliveryStatus: store.DeliveryStatusPending, Valid: true},
		})
		if err != nil {
			return err
		}
		if err := s.queue.SendWhatsApp(ctx, tx, agent.OrganizationID, msg.ID, send); err != nil {
			return err
		}
		return q.RecordAgentMessage(ctx, store.RecordAgentMessageParams{ID: convID, LastMessagePreview: preview(body), UserID: agent.ID})
	})
	if err != nil {
		return err
	}
	s.publishChange(ctx, c, realtime.EventMessage)
	if c.AssigneeID == nil {
		s.publishChange(ctx, c, realtime.EventConversation)
	}
	return nil
}
