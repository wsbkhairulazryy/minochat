package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/wsbkhairulazryy/minochat/internal/auth"
	"github.com/wsbkhairulazryy/minochat/internal/conversation"
	"github.com/wsbkhairulazryy/minochat/internal/org"
	"github.com/wsbkhairulazryy/minochat/internal/store"
	"github.com/wsbkhairulazryy/minochat/internal/ticket"
	"github.com/wsbkhairulazryy/minochat/web/templates"
)

var inboxViews = map[string]bool{"unassigned": true, "mine": true, "bot": true, "all": true, "closed": true}

// validView accepts the fixed views and team views ("team:<id>", "team:none").
func validView(v string) bool {
	if inboxViews[v] || v == "team:none" {
		return true
	}
	if id, ok := strings.CutPrefix(v, "team:"); ok {
		_, err := uuid.Parse(id)
		return err == nil
	}
	return false
}

func inboxView(r *http.Request) string {
	if v := r.URL.Query().Get("view"); validView(v) {
		return v
	}
	if v := r.PostFormValue("view"); validView(v) {
		return v
	}
	return "unassigned"
}

// shortTime is "14:05" today, "Mon 14:05" this week, otherwise "4 Dec".
func shortTime(r *http.Request, t time.Time) string {
	loc := org.Location(currentOrg(r.Context()).Timezone)
	t, now := t.In(loc), time.Now().In(loc)
	switch {
	case t.YearDay() == now.YearDay() && t.Year() == now.Year():
		return t.Format("15:04")
	case now.Sub(t) < 6*24*time.Hour:
		return t.Format("Mon 15:04")
	case t.Year() == now.Year():
		return t.Format("2 Jan")
	}
	return t.Format("2 Jan 2006")
}

// waitedFor is "just now", "12 min", "3 h" or "2 d".
// LongWait is how long a customer can wait before the inbox shows it in red.
const LongWait = 15 * time.Minute

func waitedFor(since time.Time) string {
	d := time.Since(since)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h", int(d.Hours()))
	}
	return fmt.Sprintf("%d d", int(d.Hours()/24))
}

func channelLabel(c store.ChannelType) string {
	switch c {
	case store.ChannelTypeWebchat:
		return "Website chat"
	case store.ChannelTypeWhatsapp:
		return "WhatsApp"
	}
	return string(c)
}

func (s *Server) inboxView(r *http.Request, view string, selected *uuid.UUID) (templates.InboxView, error) {
	ctx := r.Context()
	u := currentUser(ctx)
	v := templates.InboxView{View: view}
	counts, err := s.Conversations.Counts(ctx, u)
	if err != nil {
		return v, err
	}
	v.Counts = templates.InboxCounts{Unassigned: counts.Unassigned, Mine: counts.Mine, Bot: counts.Bot, AllOpen: counts.AllOpen}
	teams, err := s.Queries.ListTeams(ctx, u.OrganizationID)
	if err != nil {
		return v, err
	}
	for _, t := range teams {
		v.Teams = append(v.Teams, templates.Option{Value: t.ID.String(), Label: t.Name})
	}
	list, err := s.Conversations.List(ctx, u, view)
	if err != nil {
		return v, err
	}
	for _, c := range list {
		row := templates.ConvRow{
			ID: c.ID.String(), Name: conversation.DisplayName(c.ContactName, c.ContactID),
			Preview: c.LastMessagePreview, When: shortTime(r, c.LastMessageAt),
			Assignee: c.AssigneeName, Channel: channelLabel(c.Channel),
			Selected: selected != nil && *selected == c.ID, Team: c.TeamName, Labels: c.Labels,
		}
		if c.WaitingSince != nil && c.Status == store.ConversationStatusOpen {
			row.Waiting, row.WaitingFor = true, waitedFor(*c.WaitingSince)
			row.LongWait = time.Since(*c.WaitingSince) >= LongWait
		}
		row.Bot = c.BotActive && c.Status == store.ConversationStatusOpen
		row.Menu = c.FlowID != nil
		if !row.Bot && row.Waiting && c.HandoffReason != "" && c.HandoffReason != "agent_took_over" {
			row.HandedOver = conversation.HandoffReasons[c.HandoffReason]
		}
		v.List = append(v.List, row)
	}
	return v, nil
}

func messageViews(r *http.Request, msgs []store.ListMessagesRow, contactName string, forCustomer bool, company string) []templates.MessageView {
	botName := firstNonEmpty(currentOrg(r.Context()).AiName, "Assistant")
	out := make([]templates.MessageView, 0, len(msgs))
	for _, m := range msgs {
		if m.Internal && forCustomer {
			continue // notes for agents never reach customers
		}
		author := contactName
		switch m.Sender {
		case store.MessageSenderBot:
			author = botName + " (AI)"
			if forCustomer {
				author = botName + " · AI assistant"
			}
		case store.MessageSenderAgent:
			author = m.SenderName
			if forCustomer {
				author = firstWord(m.SenderName) + " from " + company
			}
		case store.MessageSenderSystem:
			author = company
		case store.MessageSenderContact:
			if forCustomer {
				author = "You"
			}
		}
		v := templates.MessageView{
			ID: m.ID, Sender: string(m.Sender), Author: author, Body: m.Body, Time: shortTime(r, m.CreatedAt),
			Template: m.TemplateName, MediaKind: m.MediaKind, MediaName: m.MediaFilename,
			ConvID: m.ConversationID.String(), Options: m.Options,
		}
		if m.Delivery.Valid && !forCustomer {
			v.Delivery = string(m.Delivery.DeliveryStatus)
			v.DeliveryError = m.DeliveryError
			v.CanRetry = v.Delivery == "failed" && m.TemplateName == ""
		}
		if m.MediaKey != "" && !forCustomer {
			v.MediaURL = "/media/" + strconv.FormatInt(m.ID, 10)
		}
		v.Bot = m.Sender == store.MessageSenderBot
		v.Internal = m.Internal
		if v.Bot && !forCustomer {
			var titles []string
			if json.Unmarshal(m.AiSources, &titles) == nil && len(titles) > 0 {
				v.Sources = "Based on: " + strings.Join(titles, ", ")
			}
		}
		out = append(out, v)
	}
	return out
}

func firstWord(s string) string {
	if i := strings.IndexByte(s, ' '); i > 0 {
		return s[:i]
	}
	if s == "" {
		return "Our team"
	}
	return s
}

// conversationView loads everything the conversation pane shows.
func (s *Server) conversationView(r *http.Request, id uuid.UUID) (templates.ConversationView, error) {
	ctx := r.Context()
	u := currentUser(ctx)
	c, err := s.Conversations.Get(ctx, u, id)
	if err != nil {
		return templates.ConversationView{}, err
	}
	name := conversation.DisplayName(c.ContactName, c.ContactID)
	v := templates.ConversationView{
		ID: c.ID.String(), ContactID: c.ContactID.String(), Name: name, Email: c.ContactEmail,
		Channel: channelLabel(c.Channel), Closed: c.Status == store.ConversationStatusClosed,
		Started: displayTime(r, c.CreatedAt), AssigneeName: c.AssigneeName,
		CanAssignOthers: u.Role != store.UserRoleAgent,
		BotActive:       c.BotActive,
		BotName:         firstNonEmpty(currentOrg(ctx).AiName, "Assistant"),
		IsMine:          c.AssigneeID != nil && *c.AssigneeID == u.ID,
		ContactForm:     templates.Form{Values: map[string]string{"name": c.ContactName, "email": c.ContactEmail}},
		Labels:          c.Labels,
		LabelsForm:      templates.Form{Values: map[string]string{"conv_labels": strings.Join(c.Labels, ", ")}},
		TeamName:        c.TeamName,
		Summary:         c.Summary,
		ContactName:     c.ContactName,
		CanHandBack:     s.Conversations.CanHandBack(ctx, currentOrg(ctx), c),
	}
	if ct, err := s.Queries.GetContact(ctx, store.GetContactParams{ID: c.ContactID, OrganizationID: u.OrganizationID}); err == nil {
		v.ContactLabels = ct.Labels
		v.ContactForm.Values["labels"] = strings.Join(ct.Labels, ", ")
	}
	if c.TeamID != nil {
		v.TeamID = c.TeamID.String()
	}
	if c.SummaryAt != nil {
		v.SummaryAt = ", " + shortTime(r, *c.SummaryAt)
	}
	if _, err := s.Knowledge.Client(ctx, u.OrganizationID); err == nil {
		v.AIReady = true
	}
	teams, err := s.Queries.ListTeams(ctx, u.OrganizationID)
	if err != nil {
		return v, err
	}
	for _, t := range teams {
		v.Teams = append(v.Teams, templates.Option{Value: t.ID.String(), Label: t.Name})
	}
	if c.AssigneeID != nil {
		v.AssigneeID = c.AssigneeID.String()
	}
	if c.Channel == store.ChannelTypeWhatsapp {
		v.WhatsApp, v.Phone = true, c.ContactPhone
		open, left := s.Conversations.ReplyWindow(c)
		v.WindowOpen = open
		if open {
			v.WindowLeft = durationLabel(left)
		} else if c.Status == store.ConversationStatusOpen {
			s.loadTemplates(r, &v, id)
		}
	}
	if v.CanAssignOthers {
		users, err := s.Users.List(ctx, u.OrganizationID)
		if err != nil {
			return v, err
		}
		for _, au := range users {
			if au.Status == store.UserStatusActive && au.PasswordHash != nil {
				v.Assignees = append(v.Assignees, templates.Option{Value: au.ID.String(), Label: au.Name})
			}
		}
	}
	msgs, err := s.Conversations.Messages(ctx, id)
	if err != nil {
		return v, err
	}
	v.Messages = messageViews(r, msgs, name, false, currentOrg(ctx).Name)
	tickets, err := s.Queries.ListTicketsForContact(ctx, &c.ContactID)
	if err != nil {
		return v, err
	}
	for _, t := range tickets {
		v.Tickets = append(v.Tickets, templates.TicketLink{Number: strconv.FormatInt(t.Number, 10), Subject: t.Subject, Status: ticket.StatusLabel(t.Status)})
	}
	convs, err := s.Queries.ListContactConversations(ctx, c.ContactID)
	if err != nil {
		return v, err
	}
	for _, p := range convs {
		v.Previous = append(v.Previous, templates.PrevConversation{
			ID: p.ID.String(), When: shortTime(r, p.CreatedAt), Closed: p.Status == store.ConversationStatusClosed,
			Preview: p.LastMessagePreview, Current: p.ID == c.ID,
		})
	}
	return v, nil
}

func (s *Server) handleInbox(w http.ResponseWriter, r *http.Request) {
	v, err := s.inboxView(r, inboxView(r), nil)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, templates.InboxPage(v))
}

// convID reads the conversation in the URL; it writes a 404 and returns
// false if there's no such conversation in the user's organization.
func (s *Server) convID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err == nil {
		_, err = s.Conversations.Get(r.Context(), currentUser(r.Context()), id)
	}
	if err != nil && (errors.Is(err, conversation.ErrNotFound) || id == uuid.Nil) {
		s.renderError(w, r, http.StatusNotFound, "Conversation not found", "It may belong to another company, or the link may be wrong.")
		return id, false
	}
	if err != nil {
		s.serverError(w, r, err)
		return id, false
	}
	return id, true
}

func (s *Server) handleConversation(w http.ResponseWriter, r *http.Request) {
	id, ok := s.convID(w, r)
	if !ok {
		return
	}
	v, err := s.inboxView(r, inboxView(r), &id)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	cv, err := s.conversationView(r, id)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	v.Selected = &cv
	ctx := templates.WithLiveURL(r.Context(), "/live?conversation="+id.String())
	s.render(w, r.WithContext(ctx), http.StatusOK, templates.InboxPage(v))
}

func (s *Server) handleInboxList(w http.ResponseWriter, r *http.Request) {
	var selected *uuid.UUID
	if id, err := uuid.Parse(r.URL.Query().Get("selected")); err == nil {
		selected = &id
	}
	v, err := s.inboxView(r, inboxView(r), selected)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, templates.ConversationList(v))
}

func (s *Server) handleInboxBadge(w http.ResponseWriter, r *http.Request) {
	counts, err := s.Conversations.Counts(r.Context(), currentUser(r.Context()))
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, templates.InboxBadge(counts.Unassigned))
}

func (s *Server) handleConversationHeader(w http.ResponseWriter, r *http.Request) {
	id, ok := s.convID(w, r)
	if !ok {
		return
	}
	cv, err := s.conversationView(r, id)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, templates.ConversationHeader(inboxView(r), cv))
}

func (s *Server) handleThread(w http.ResponseWriter, r *http.Request) {
	id, ok := s.convID(w, r)
	if !ok {
		return
	}
	cv, err := s.conversationView(r, id)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, templates.Thread(cv.Messages, false))
}

// handleReply sends an agent's message. It answers 204 and asks the page to
// refresh the thread; problems come back as a short message for the form.
func (s *Server) handleReply(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, ok := s.convID(w, r)
	if !ok {
		return
	}
	var err error
	if r.PostFormValue("mode") == "note" {
		err = s.Conversations.AddNote(ctx, currentUser(ctx), id, r.PostFormValue("body"))
	} else {
		err = s.Conversations.Reply(ctx, currentUser(ctx), id, r.PostFormValue("body"))
	}
	var fe *auth.FieldError
	switch {
	case errors.As(err, &fe):
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(templateEscape(fe.Message)))
		return
	case errors.Is(err, conversation.ErrClosed):
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte("This conversation was closed. Reopen it to reply."))
		return
	case errors.Is(err, conversation.ErrWindowClosed):
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte("WhatsApp's 24-hour window has closed. Reload the page to send a template."))
		return
	case err != nil:
		s.Log.Error("reply failed", "err", err)
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte("Your message wasn't sent. Please try again."))
		return
	}
	w.Header().Set("HX-Trigger", "live:message")
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleAssign(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := currentUser(ctx)
	id, ok := s.convID(w, r)
	if !ok {
		return
	}
	_ = r.ParseForm()
	if _, ok := r.PostForm["team"]; ok {
		var teamID *uuid.UUID
		if t, err := uuid.Parse(r.PostFormValue("team")); err == nil {
			teamID = &t
		}
		if err := s.Conversations.SetTeam(ctx, u, id, teamID); err != nil && !errors.Is(err, conversation.ErrForbidden) {
			s.serverError(w, r, err)
			return
		}
	}
	if _, ok := r.PostForm["assignee"]; !ok {
		s.redirect(w, r, inboxURL(r, id))
		return
	}
	c, err := s.Conversations.Get(ctx, u, id)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	var assignee *uuid.UUID
	switch v := r.PostFormValue("assignee"); v {
	case "":
	case "me":
		assignee = &u.ID
	default:
		a, err := uuid.Parse(v)
		if err != nil {
			s.flash(ctx, "Choose someone to assign it to.")
			s.redirect(w, r, inboxURL(r, id))
			return
		}
		assignee = &a
	}
	if sameAssignee(c.AssigneeID, assignee) {
		s.redirect(w, r, inboxURL(r, id))
		return
	}
	err = s.Conversations.Assign(ctx, u, id, assignee)
	switch {
	case errors.Is(err, conversation.ErrForbidden):
		s.flash(ctx, "You can take unassigned conversations or let go of your own. A supervisor can reassign others.")
	case err != nil:
		s.serverError(w, r, err)
		return
	}
	s.redirect(w, r, inboxURL(r, id))
}

func (s *Server) handleCloseConversation(closed bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		id, ok := s.convID(w, r)
		if !ok {
			return
		}
		if err := s.Conversations.SetClosed(ctx, currentUser(ctx), id, closed); err != nil {
			s.serverError(w, r, err)
			return
		}
		if closed {
			s.flash(ctx, "Conversation closed.")
		} else {
			s.flash(ctx, "Conversation reopened.")
		}
		s.redirect(w, r, inboxURL(r, id))
	}
}

func inboxURL(r *http.Request, id uuid.UUID) string {
	return "/inbox/" + id.String() + "?view=" + inboxView(r)
}

// templateEscape escapes text written straight into an HTML response.
func templateEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&#34;", "'", "&#39;").Replace(s)
}

// ---- contacts -----------------------------------------------------------------

func (s *Server) handleContacts(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	list, err := s.Queries.ListContacts(ctx, store.ListContactsParams{OrganizationID: currentUser(ctx).OrganizationID, Search: q})
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	rows := make([]templates.ContactRow, len(list))
	for i, c := range list {
		email := ""
		if c.Email != nil {
			email = *c.Email
		}
		rows[i] = templates.ContactRow{
			ID: c.ID.String(), Name: conversation.DisplayName(c.Name, c.ID), Email: email,
			LastSeen: displayTime(r, c.LastSeenAt), Conversations: c.ConversationCount,
		}
	}
	s.render(w, r, http.StatusOK, templates.ContactsPage(rows, q))
}

func (s *Server) loadContact(w http.ResponseWriter, r *http.Request) (store.Contact, bool) {
	ctx := r.Context()
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	var c store.Contact
	if err == nil {
		c, err = s.Queries.GetContact(ctx, store.GetContactParams{ID: id, OrganizationID: currentUser(ctx).OrganizationID})
	}
	if err != nil {
		s.renderError(w, r, http.StatusNotFound, "Contact not found", "It may belong to another company, or the link may be wrong.")
		return c, false
	}
	return c, true
}

func (s *Server) renderContact(w http.ResponseWriter, r *http.Request, status int, c store.Contact, f templates.Form) {
	convs, err := s.Queries.ListContactConversations(r.Context(), c.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	var prev []templates.PrevConversation
	for _, p := range convs {
		prev = append(prev, templates.PrevConversation{
			ID: p.ID.String(), When: displayTime(r, p.CreatedAt), Closed: p.Status == store.ConversationStatusClosed, Preview: p.LastMessagePreview,
		})
	}
	privacy := auth.Can(currentUser(r.Context()).Role, auth.PermPrivacy)
	s.render(w, r, status, templates.ContactPage(c.ID.String(), conversation.DisplayName(c.Name, c.ID), f, prev, displayTime(r, c.CreatedAt), privacy))
}

func (s *Server) handleContact(w http.ResponseWriter, r *http.Request) {
	c, ok := s.loadContact(w, r)
	if !ok {
		return
	}
	email := ""
	if c.Email != nil {
		email = *c.Email
	}
	s.renderContact(w, r, http.StatusOK, c, templates.Form{Values: map[string]string{"name": c.Name, "email": email, "labels": strings.Join(c.Labels, ", ")}})
}

func (s *Server) handleContactUpdate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, ok := s.loadContact(w, r)
	if !ok {
		return
	}
	f := formFrom(r, "name", "email", "labels")
	back := safeNext(r.PostFormValue("back"))
	_, err := s.Conversations.UpdateContact(ctx, currentUser(ctx), c.ID, f.Value("name"), f.Value("email"))
	if _, ok := r.PostForm["labels"]; ok && err == nil {
		err = s.Conversations.SetContactLabels(ctx, currentUser(ctx), c.ID, f.Value("labels"))
	}
	var fe *auth.FieldError
	if errors.As(err, &fe) {
		if strings.HasPrefix(back, "/inbox/") {
			s.flash(ctx, "Contact not saved: "+fe.Message)
			s.redirect(w, r, back)
			return
		}
		f.SetError(fe.Field, fe.Message)
		s.renderContact(w, r, http.StatusUnprocessableEntity, c, f)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.flash(ctx, "Contact saved.")
	s.redirect(w, r, back)
}

// durationLabel is "23 h" or "45 min".
func durationLabel(d time.Duration) string {
	if d >= time.Hour {
		return fmt.Sprintf("%d h", int(d.Hours()))
	}
	return fmt.Sprintf("%d min", max(1, int(d.Minutes())))
}

// handleComposer returns the reply area; /composer/templates opens the
// template form even while free-form replies are allowed.
func (s *Server) handleComposer(w http.ResponseWriter, r *http.Request) {
	id, ok := s.convID(w, r)
	if !ok {
		return
	}
	cv, err := s.conversationView(r, id)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if strings.HasSuffix(r.URL.Path, "/templates") && cv.WhatsApp && cv.WindowOpen {
		cv.ChoseTemplates = true
		s.loadTemplates(r, &cv, id)
	}
	s.render(w, r, http.StatusOK, templates.Composer(cv))
}

// loadTemplates fills in the template list, or why it couldn't be loaded.
func (s *Server) loadTemplates(r *http.Request, v *templates.ConversationView, id uuid.UUID) {
	ctx := r.Context()
	list, err := s.Conversations.Templates(ctx, currentUser(ctx), id)
	if err != nil {
		v.TemplatesError = err.Error()
		return
	}
	for _, t := range list {
		v.Templates = append(v.Templates, templates.TemplateOption{Name: t.Name, Language: t.Language, Body: t.Body, Params: t.Params})
	}
}

func (s *Server) handleTemplateFields(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, ok := s.convID(w, r)
	if !ok {
		return
	}
	list, err := s.Conversations.Templates(ctx, currentUser(ctx), id)
	loadErr := ""
	if err != nil {
		loadErr = err.Error()
	}
	opts := make([]templates.TemplateOption, len(list))
	for i, t := range list {
		opts[i] = templates.TemplateOption{Name: t.Name, Language: t.Language, Body: t.Body, Params: t.Params}
	}
	s.render(w, r, http.StatusOK, templates.TemplateFields(id.String(), opts, r.URL.Query().Get("template"), loadErr))
}

func (s *Server) handleSendTemplate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, ok := s.convID(w, r)
	if !ok {
		return
	}
	_ = r.ParseForm()
	err := s.Conversations.SendTemplate(ctx, currentUser(ctx), id, r.PostFormValue("template"), r.PostForm["param"])
	var fe *auth.FieldError
	switch {
	case errors.As(err, &fe):
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(templateEscape(fe.Message)))
		return
	case errors.Is(err, conversation.ErrClosed):
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte("This conversation was closed. Reopen it first."))
		return
	case err != nil:
		s.Log.Error("send template failed", "err", err)
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte("The template wasn't sent: " + templateEscape(err.Error())))
		return
	}
	w.Header().Set("HX-Trigger", "live:message")
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleRetryMessage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, ok := s.convID(w, r)
	if !ok {
		return
	}
	msgID, _ := strconv.ParseInt(chi.URLParam(r, "msg"), 10, 64)
	err := s.Conversations.RetryMessage(ctx, currentUser(ctx), id, msgID)
	switch {
	case errors.Is(err, conversation.ErrWindowClosed):
		s.flash(ctx, "The 24-hour window has closed, so this can't be sent again. Send a template instead.")
	case err != nil && !errors.Is(err, conversation.ErrNotFound):
		s.serverError(w, r, err)
		return
	default:
		s.flash(ctx, "Sending again.")
	}
	s.redirect(w, r, inboxURL(r, id))
}

// handleTakeOver lets an agent answer instead of the AI assistant.
func (s *Server) handleTakeOver(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, ok := s.convID(w, r)
	if !ok {
		return
	}
	if err := s.Conversations.TakeOver(ctx, currentUser(ctx), id); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.flash(ctx, "You've taken over. The assistant won't reply in this conversation any more.")
	s.redirect(w, r, inboxURL(r, id))
}

func sameAssignee(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// handleConversationLabels saves the conversation's labels.
func (s *Server) handleConversationLabels(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, ok := s.convID(w, r)
	if !ok {
		return
	}
	if _, err := s.Conversations.Get(ctx, currentUser(ctx), id); err != nil {
		s.renderError(w, r, http.StatusNotFound, "Conversation not found", "It may have been deleted.")
		return
	}
	err := s.Conversations.SetLabels(ctx, currentUser(ctx), id, r.PostFormValue("conv_labels"))
	var fe *auth.FieldError
	switch {
	case errors.As(err, &fe):
		s.flash(ctx, "Labels not saved: "+fe.Message)
	case errors.Is(err, conversation.ErrNotFound):
		s.renderError(w, r, http.StatusNotFound, "Conversation not found", "It may have been deleted.")
		return
	case err != nil:
		s.serverError(w, r, err)
		return
	default:
		s.flash(ctx, "Labels saved.")
	}
	s.redirect(w, r, inboxURL(r, id))
}
