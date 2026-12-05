package server

// Phase 6: tickets, notifications and Settings → Tickets.

import (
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
	"github.com/wsbkhairulazryy/minochat/internal/store"
	"github.com/wsbkhairulazryy/minochat/internal/ticket"
	"github.com/wsbkhairulazryy/minochat/web/templates"
)

var ticketViews = map[string]bool{"mine": true, "unassigned": true, "open": true, "breached": true, "done": true, "approvals": true}

// durationText is "40 min", "3 h 10 min" or "2 d".
func durationText(d time.Duration) string {
	if d < 0 {
		d = -d
	}
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%d min", max(1, int(d.Minutes())))
	case d < 24*time.Hour:
		h, m := int(d.Hours()), int(d.Minutes())%60
		if m == 0 {
			return fmt.Sprintf("%d h", h)
		}
		return fmt.Sprintf("%d h %d min", h, m)
	}
	return fmt.Sprintf("%d d", int(d.Hours()/24))
}

// slaLabels describe a ticket against its first-reply and solve targets.
func slaLabels(r *http.Request, t store.Ticket, now time.Time) (first, solve templates.SLALabel) {
	due := func(at *time.Time, breached *time.Time, verb string) templates.SLALabel {
		switch {
		case at == nil:
			return templates.SLALabel{Text: "No target"}
		case breached != nil || !at.After(now):
			return templates.SLALabel{Text: "Missed by " + durationText(now.Sub(*at)), Missed: true}
		}
		left := at.Sub(now)
		text := verb + " in " + durationText(left)
		if left > 24*time.Hour {
			text = verb + " by " + shortTime(r, *at)
		}
		return templates.SLALabel{Text: text, Soon: left <= time.Hour}
	}
	switch {
	case t.FirstRespondedAt != nil:
		first = templates.SLALabel{Text: "Replied " + shortTime(r, *t.FirstRespondedAt)}
		if t.FirstResponseBreachedAt != nil {
			first.Text += " (late)"
		}
	case t.Status == store.TicketStatusResolved || t.Status == store.TicketStatusClosed:
		first = templates.SLALabel{Text: "—"}
	default:
		first = due(t.FirstResponseDueAt, t.FirstResponseBreachedAt, "Due")
	}
	switch t.Status {
	case store.TicketStatusResolved, store.TicketStatusClosed:
		when := t.ResolvedAt
		if when == nil {
			when = t.ClosedAt
		}
		solve = templates.SLALabel{Text: "Solved"}
		if when != nil {
			solve.Text += " " + shortTime(r, *when)
		}
		if t.ResolutionBreachedAt != nil {
			solve.Text += " (late)"
		}
	case store.TicketStatusPending:
		solve = templates.SLALabel{Text: "Paused: waiting on the customer"}
	default:
		solve = due(t.ResolutionDueAt, t.ResolutionBreachedAt, "Due")
	}
	return first, solve
}

// listTarget is the one target that matters most in the list.
func listTarget(first, solve templates.SLALabel, t store.Ticket) templates.SLALabel {
	switch {
	case first.Missed:
		return templates.SLALabel{Text: "Reply " + lowerFirst(first.Text), Missed: true}
	case t.FirstRespondedAt == nil && t.Status == store.TicketStatusOpen:
		return templates.SLALabel{Text: "Reply " + lowerFirst(first.Text), Soon: first.Soon}
	case solve.Missed:
		return templates.SLALabel{Text: "Solve " + lowerFirst(solve.Text), Missed: true}
	case t.Status == store.TicketStatusOpen:
		return templates.SLALabel{Text: "Solve " + lowerFirst(solve.Text), Soon: solve.Soon}
	}
	return solve
}

// lowerFirst lowercases the first letter only, so "Due by Mon 11:00"
// becomes "due by Mon 11:00" after "Reply".
func lowerFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToLower(s[:1]) + s[1:]
}

func (s *Server) handleTickets(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := currentUser(ctx)
	view := r.URL.Query().Get("view")
	if !ticketViews[view] {
		view = "mine"
	}
	search := strings.TrimSpace(r.URL.Query().Get("q"))
	counts, err := s.Queries.CountTickets(ctx, store.CountTicketsParams{OrganizationID: u.OrganizationID, UserID: u.ID})
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	// With nothing of your own, start on everything open.
	if r.URL.Query().Get("view") == "" && counts.Mine == 0 {
		view = "open"
	}
	rows, err := s.Queries.ListTickets(ctx, store.ListTicketsParams{OrganizationID: u.OrganizationID, View: view, UserID: u.ID, Search: search})
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	v := templates.TicketListView{View: view, Search: search, Counts: templates.TicketCounts{
		Mine: counts.Mine, Unassigned: counts.Unassigned, Open: counts.Open, Breached: counts.Breached, Approvals: counts.Approvals}}
	now := time.Now()
	for _, t := range rows {
		tk := ticketFromList(t)
		first, solve := slaLabels(r, tk, now)
		v.Rows = append(v.Rows, templates.TicketRow{
			Number: strconv.FormatInt(t.Number, 10), Subject: t.Subject, Contact: ticketContact(t.ContactName, t.ContactID), Category: t.CategoryName,
			Status: ticket.StatusLabel(t.Status), Priority: ticket.PriorityLabel(t.Priority),
			Urgent:   t.Priority == store.TicketPriorityUrgent || t.Priority == store.TicketPriorityHigh,
			Assignee: t.AssigneeName, Target: listTarget(first, solve, tk),
			Stage: stageLabel(t.Process, t.Stage, t.Approval),
		})
	}
	s.render(w, r, http.StatusOK, templates.TicketsPage(v))
}

func ticketFromList(t store.ListTicketsRow) store.Ticket {
	return store.Ticket{ID: t.ID, Number: t.Number, Status: t.Status, Priority: t.Priority,
		FirstResponseDueAt: t.FirstResponseDueAt, ResolutionDueAt: t.ResolutionDueAt, FirstRespondedAt: t.FirstRespondedAt,
		FirstResponseBreachedAt: t.FirstResponseBreachedAt, ResolutionBreachedAt: t.ResolutionBreachedAt,
		ResolvedAt: t.ResolvedAt, ClosedAt: t.ClosedAt}
}

func ticketFromRow(t store.GetTicketByNumberRow) store.Ticket {
	return store.Ticket{ID: t.ID, Number: t.Number, Status: t.Status, Priority: t.Priority,
		FirstResponseDueAt: t.FirstResponseDueAt, ResolutionDueAt: t.ResolutionDueAt, FirstRespondedAt: t.FirstRespondedAt,
		FirstResponseBreachedAt: t.FirstResponseBreachedAt, ResolutionBreachedAt: t.ResolutionBreachedAt,
		ResolvedAt: t.ResolvedAt, ClosedAt: t.ClosedAt}
}

// ticketOptions are the choices on ticket forms.
func (s *Server) ticketOptions(r *http.Request) (pri, cats, teams, people []templates.Option, err error) {
	ctx := r.Context()
	orgID := currentOrg(ctx).ID
	for _, p := range ticket.Priorities {
		pri = append(pri, templates.Option{Value: string(p), Label: ticket.PriorityLabel(p)})
	}
	cs, err := s.Queries.ListTicketCategories(ctx, orgID)
	if err != nil {
		return
	}
	for _, c := range cs {
		cats = append(cats, templates.Option{Value: c.ID.String(), Label: c.Name})
	}
	ts, err := s.Queries.ListTeams(ctx, orgID)
	if err != nil {
		return
	}
	for _, t := range ts {
		teams = append(teams, templates.Option{Value: t.ID.String(), Label: t.Name})
	}
	us, err := s.Users.List(ctx, orgID)
	if err != nil {
		return
	}
	for _, u := range us {
		if u.Status == store.UserStatusActive && u.PasswordHash != nil {
			people = append(people, templates.Option{Value: u.ID.String(), Label: u.Name})
		}
	}
	return
}

func optUUID(v string) *uuid.UUID {
	if id, err := uuid.Parse(v); err == nil {
		return &id
	}
	return nil
}

func uuidStr(id *uuid.UUID) string {
	if id == nil {
		return ""
	}
	return id.String()
}

func (s *Server) renderTicketForm(w http.ResponseWriter, r *http.Request, status int, f templates.Form, convID, contact string) {
	pri, cats, teams, people, err := s.ticketOptions(r)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, status, templates.TicketNewPage(templates.TicketFormView{
		Form: f, Priorities: pri, Categories: cats, Teams: teams, People: people, ConversationID: convID, ContactName: contact,
	}))
}

// handleTicketNew shows the form, filled in from a conversation if one is given.
func (s *Server) handleTicketNew(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := currentUser(ctx)
	f := templates.Form{Values: map[string]string{"priority": string(store.TicketPriorityNormal), "assignee": u.ID.String()}}
	convID, contact := "", ""
	if id := optUUID(r.URL.Query().Get("conversation")); id != nil {
		c, err := s.Conversations.Get(ctx, u, *id)
		if err != nil {
			s.renderError(w, r, http.StatusNotFound, "Conversation not found", "It may belong to another company, or the link may be wrong.")
			return
		}
		convID, contact = c.ID.String(), conversation.DisplayName(c.ContactName, c.ContactID)
		subject := c.LastMessagePreview
		if c.Summary != "" {
			subject = strings.SplitN(c.Summary, ". ", 2)[0]
			f.Values["description"] = c.Summary
		}
		if r := []rune(subject); len(r) > 120 {
			subject = string(r[:119]) + "…"
		}
		f.Values["subject"] = strings.TrimSuffix(subject, ".")
		f.Values["team"] = uuidStr(c.TeamID)
		if c.AssigneeID != nil {
			f.Values["assignee"] = c.AssigneeID.String()
		}
		f.Values["tell_customer"] = "1"
	}
	s.renderTicketForm(w, r, http.StatusOK, f, convID, contact)
}

func (s *Server) handleTicketCreate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := currentUser(ctx)
	f := formFrom(r, "subject", "priority", "category", "team", "assignee", "tell_customer", "conversation")
	f.Values["description"] = r.PostFormValue("description")
	in := ticket.Input{
		Subject: f.Value("subject"), Description: f.Value("description"), Priority: store.TicketPriority(f.Value("priority")),
		CategoryID: optUUID(f.Value("category")), TeamID: optUUID(f.Value("team")), AssigneeID: optUUID(f.Value("assignee")),
		ConversationID: optUUID(f.Value("conversation")), TellCustomer: f.Value("tell_customer") == "1",
	}
	t, err := s.Tickets.Create(ctx, u, in)
	var fe *auth.FieldError
	switch {
	case errors.As(err, &fe):
		f.SetError(fe.Field, fe.Message)
		contact := ""
		if in.ConversationID != nil {
			if c, err := s.Conversations.Get(ctx, u, *in.ConversationID); err == nil {
				contact = conversation.DisplayName(c.ContactName, c.ContactID)
			}
		}
		s.renderTicketForm(w, r, http.StatusUnprocessableEntity, f, f.Value("conversation"), contact)
		return
	case errors.Is(err, ticket.ErrNotFound):
		s.renderError(w, r, http.StatusNotFound, "Conversation not found", "It may belong to another company, or the link may be wrong.")
		return
	case err != nil:
		s.serverError(w, r, err)
		return
	}
	s.flash(ctx, fmt.Sprintf("Opened ticket #%d.", t.Number))
	s.redirect(w, r, ticket.TicketURL(t.Number))
}

func (s *Server) ticketNumber(w http.ResponseWriter, r *http.Request) (store.GetTicketByNumberRow, bool) {
	ctx := r.Context()
	n, err := strconv.ParseInt(chi.URLParam(r, "number"), 10, 64)
	var t store.GetTicketByNumberRow
	if err == nil {
		t, err = s.Tickets.Get(ctx, currentOrg(ctx).ID, n)
	}
	if err != nil {
		if errors.Is(err, ticket.ErrNotFound) || n == 0 {
			s.renderError(w, r, http.StatusNotFound, "Ticket not found", "Check the number. It may belong to another company.")
		} else {
			s.serverError(w, r, err)
		}
		return t, false
	}
	return t, true
}

func (s *Server) ticketView(r *http.Request, t store.GetTicketByNumberRow, f, cf templates.Form) (templates.TicketView, error) {
	ctx := r.Context()
	pri, cats, teams, people, err := s.ticketOptions(r)
	if err != nil {
		return templates.TicketView{}, err
	}
	v := templates.TicketView{
		Number: strconv.FormatInt(t.Number, 10), Subject: t.Subject, Description: t.Description,
		Status: ticket.StatusLabel(t.Status), Contact: t.ContactName, ContactID: uuidStr(t.ContactID),
		Priority: ticket.PriorityLabel(t.Priority), Urgent: t.Priority == store.TicketPriorityUrgent || t.Priority == store.TicketPriorityHigh,
		Conversation: uuidStr(t.ConversationID), CreatedBy: t.CreatedByName, Created: displayTime(r, t.CreatedAt),
		Form: f, CommentForm: cf, Priorities: pri, Categories: cats, Teams: teams, People: people,
	}
	if t.ContactID != nil && v.Contact == "" {
		v.Contact = conversation.DisplayName("", *t.ContactID)
	}
	for _, st := range ticket.Statuses {
		v.Statuses = append(v.Statuses, templates.Option{Value: string(st), Label: ticket.StatusLabel(st)})
	}
	if v.Form.Values == nil {
		v.Form = templates.Form{Values: map[string]string{
			"subject": t.Subject, "status": string(t.Status), "priority": string(t.Priority),
			"category": uuidStr(t.CategoryID), "team": uuidStr(t.TeamID), "assignee": uuidStr(t.AssigneeID),
		}}
	}
	v.FirstReply, v.Resolution = slaLabels(r, ticketFromRow(t), time.Now())
	events, err := s.Queries.ListTicketEvents(ctx, t.ID)
	if err != nil {
		return v, err
	}
	for _, e := range events {
		v.Events = append(v.Events, templates.TicketEventView{Kind: string(e.Kind), Author: e.AuthorName, Body: e.Body, Time: displayTime(r, e.CreatedAt)})
	}
	v.Process = s.processView(r, t, "")
	return v, nil
}

func (s *Server) handleTicket(w http.ResponseWriter, r *http.Request) {
	t, ok := s.ticketNumber(w, r)
	if !ok {
		return
	}
	v, err := s.ticketView(r, t, templates.Form{}, templates.Form{})
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, templates.TicketPage(v))
}

func (s *Server) handleTicketUpdate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	t, ok := s.ticketNumber(w, r)
	if !ok {
		return
	}
	f := formFrom(r, "subject", "status", "priority", "category", "team", "assignee")
	err := s.Tickets.Update(ctx, currentUser(ctx), t.Number, ticket.Change{
		Subject: f.Value("subject"), Status: store.TicketStatus(f.Value("status")), Priority: store.TicketPriority(f.Value("priority")),
		CategoryID: optUUID(f.Value("category")), TeamID: optUUID(f.Value("team")), AssigneeID: optUUID(f.Value("assignee")),
	})
	var fe *auth.FieldError
	if errors.As(err, &fe) {
		f.SetError(fe.Field, fe.Message)
		v, verr := s.ticketView(r, t, f, templates.Form{})
		if verr != nil {
			s.serverError(w, r, verr)
			return
		}
		s.render(w, r, http.StatusUnprocessableEntity, templates.TicketPage(v))
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.flash(ctx, "Ticket saved.")
	s.redirect(w, r, ticket.TicketURL(t.Number))
}

func (s *Server) handleTicketComment(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	t, ok := s.ticketNumber(w, r)
	if !ok {
		return
	}
	err := s.Tickets.Comment(ctx, currentUser(ctx), t.Number, r.PostFormValue("body"))
	var fe *auth.FieldError
	if errors.As(err, &fe) {
		cf := templates.Form{Values: map[string]string{"body": r.PostFormValue("body")}}
		cf.SetError("body", fe.Message)
		v, verr := s.ticketView(r, t, templates.Form{}, cf)
		if verr != nil {
			s.serverError(w, r, verr)
			return
		}
		s.render(w, r, http.StatusUnprocessableEntity, templates.TicketPage(v))
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.redirect(w, r, ticket.TicketURL(t.Number)+"#ticket-activity")
}

// ---- notifications ---------------------------------------------------------------

func (s *Server) handleNotifications(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := currentUser(ctx)
	list, err := s.Queries.ListNotifications(ctx, u.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	views := make([]templates.NotificationView, len(list))
	for i, n := range list {
		views[i] = templates.NotificationView{Body: n.Body, URL: safeNext(n.Url), Time: shortTime(r, n.CreatedAt), Unread: n.ReadAt == nil}
	}
	// Seeing them counts as reading them.
	if err := s.Queries.MarkNotificationsRead(ctx, u.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, templates.NotificationsPage(views))
}

func (s *Server) handleNotificationBadge(w http.ResponseWriter, r *http.Request) {
	n, err := s.Queries.CountUnreadNotifications(r.Context(), currentUser(r.Context()).ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, templates.NotificationBadge(n))
}

// ---- Settings → Tickets ---------------------------------------------------------------

func hoursText(minutes int) string {
	return strconv.FormatFloat(float64(minutes)/60, 'f', -1, 64)
}

func (s *Server) ticketSettingsView(r *http.Request, catForm templates.Form, targetErr string) (templates.TicketSettingsView, error) {
	ctx := r.Context()
	orgID := currentOrg(ctx).ID
	v := templates.TicketSettingsView{CategoryForm: catForm, TargetError: targetErr}
	cats, err := s.Queries.ListTicketCategories(ctx, orgID)
	if err != nil {
		return v, err
	}
	for _, c := range cats {
		v.Categories = append(v.Categories, templates.Option{Value: c.ID.String(), Label: c.Name})
	}
	procs, err := s.Tickets.Processes(ctx, orgID)
	if err != nil {
		return v, err
	}
	v.Processes = processRows(procs)
	targets, err := s.Tickets.Targets(ctx, orgID)
	if err != nil {
		return v, err
	}
	for _, p := range ticket.Priorities {
		v.Targets = append(v.Targets, templates.TargetRow{
			Priority: string(p), Label: ticket.PriorityLabel(p),
			FirstResponse: hoursText(targets[p].FirstResponse), Resolution: hoursText(targets[p].Resolution),
		})
	}
	return v, nil
}

func (s *Server) handleTicketSettings(w http.ResponseWriter, r *http.Request) {
	v, err := s.ticketSettingsView(r, templates.Form{}, "")
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, templates.TicketSettingsPage(v))
}

func (s *Server) handleTicketTargets(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	targets := map[store.TicketPriority]ticket.Target{}
	msg := ""
	for _, p := range ticket.Priorities {
		first, err1 := strconv.ParseFloat(r.PostFormValue("first_"+string(p)), 64)
		solve, err2 := strconv.ParseFloat(r.PostFormValue("solve_"+string(p)), 64)
		if err1 != nil || err2 != nil || first <= 0 || solve <= 0 {
			msg = ticket.PriorityLabel(p) + ": enter both targets in hours, like 4 or 0.5."
			break
		}
		targets[p] = ticket.Target{FirstResponse: int(first*60 + 0.5), Resolution: int(solve*60 + 0.5)}
	}
	if msg == "" {
		err := s.Tickets.SaveTargets(ctx, currentUser(ctx), targets)
		var fe *auth.FieldError
		switch {
		case errors.As(err, &fe):
			msg = fe.Message
		case err != nil:
			s.serverError(w, r, err)
			return
		}
	}
	if msg != "" {
		v, err := s.ticketSettingsView(r, templates.Form{}, msg)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		s.render(w, r, http.StatusUnprocessableEntity, templates.TicketSettingsPage(v))
		return
	}
	s.flash(ctx, "Targets saved. New tickets and priority changes use them.")
	s.redirect(w, r, "/settings/tickets")
}

func (s *Server) handleTicketCategoryAdd(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	f := formFrom(r, "category")
	err := s.Tickets.AddCategory(ctx, currentUser(ctx), f.Value("category"))
	var fe *auth.FieldError
	if errors.As(err, &fe) {
		f.SetError("category", fe.Message)
		v, verr := s.ticketSettingsView(r, f, "")
		if verr != nil {
			s.serverError(w, r, verr)
			return
		}
		s.render(w, r, http.StatusUnprocessableEntity, templates.TicketSettingsPage(v))
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.flash(ctx, "Category added.")
	s.redirect(w, r, "/settings/tickets")
}

func (s *Server) handleTicketCategoriesSuggested(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	for _, name := range ticket.SuggestedCategories {
		if err := s.Tickets.AddCategory(ctx, currentUser(ctx), name); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	s.flash(ctx, "Added the suggested categories. Rename them by adding new ones and removing these.")
	s.redirect(w, r, "/settings/tickets")
}

func (s *Server) handleTicketCategoryDelete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if id := optUUID(chi.URLParam(r, "id")); id != nil {
		if err := s.Tickets.DeleteCategory(ctx, currentUser(ctx), *id); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	s.flash(ctx, "Category removed.")
	s.redirect(w, r, "/settings/tickets")
}

// ticketContact names the ticket's customer ("" when it has none).
func ticketContact(name string, id *uuid.UUID) string {
	if id == nil {
		return ""
	}
	return conversation.DisplayName(name, *id)
}
