// Package ticket is the helpdesk: tickets with a status, priority,
// category, team and owner, their history and comments, and SLA targets
// counted in business hours.
package ticket

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wsbkhairulazryy/minochat/internal/auth"
	"github.com/wsbkhairulazryy/minochat/internal/conversation"
	"github.com/wsbkhairulazryy/minochat/internal/event"
	"github.com/wsbkhairulazryy/minochat/internal/notify"
	"github.com/wsbkhairulazryy/minochat/internal/org"
	"github.com/wsbkhairulazryy/minochat/internal/realtime"
	"github.com/wsbkhairulazryy/minochat/internal/store"
)

// Errors returned to handlers.
var (
	ErrNotFound  = errors.New("ticket: not found")
	ErrForbidden = errors.New("ticket: not allowed")
)

// Priorities in display order, with their labels.
var Priorities = []store.TicketPriority{store.TicketPriorityUrgent, store.TicketPriorityHigh, store.TicketPriorityNormal, store.TicketPriorityLow}

// Statuses in display order.
var Statuses = []store.TicketStatus{store.TicketStatusOpen, store.TicketStatusPending, store.TicketStatusResolved, store.TicketStatusClosed}

// PriorityLabel names a priority.
func PriorityLabel(p store.TicketPriority) string {
	switch p {
	case store.TicketPriorityUrgent:
		return "Urgent"
	case store.TicketPriorityHigh:
		return "High"
	case store.TicketPriorityLow:
		return "Low"
	}
	return "Normal"
}

// StatusLabel names a status.
func StatusLabel(s store.TicketStatus) string {
	switch s {
	case store.TicketStatusPending:
		return "Waiting on customer"
	case store.TicketStatusResolved:
		return "Resolved"
	case store.TicketStatusClosed:
		return "Closed"
	}
	return "Open"
}

// Target is an SLA target in business minutes.
type Target struct {
	FirstResponse int
	Resolution    int
}

// DefaultTargets apply until an admin changes them (business minutes).
var DefaultTargets = map[store.TicketPriority]Target{
	store.TicketPriorityUrgent: {FirstResponse: 60, Resolution: 4 * 60},
	store.TicketPriorityHigh:   {FirstResponse: 2 * 60, Resolution: 8 * 60},
	store.TicketPriorityNormal: {FirstResponse: 4 * 60, Resolution: 3 * 7 * 60},
	store.TicketPriorityLow:    {FirstResponse: 8 * 60, Resolution: 5 * 7 * 60},
}

// AutoCloseAfter is how long a resolved ticket stays open to a reply before
// it closes by itself.
const AutoCloseAfter = 3 * 24 * time.Hour

// WarnBefore is how long before a target is due its owner is warned.
const WarnBefore = 30 * time.Minute

// Service manages tickets.
type Service struct {
	pool   *pgxpool.Pool
	hub    realtime.Hub
	notify *notify.Service
	convs  *conversation.Service
	log    *slog.Logger
	now    func() time.Time
	events Emitter
}

// NewService creates a Service. now may be nil.
func NewService(pool *pgxpool.Pool, hub realtime.Hub, n *notify.Service, convs *conversation.Service, log *slog.Logger, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	return &Service{pool: pool, hub: hub, notify: n, convs: convs, log: log, now: now}
}

// Targets returns the company's SLA targets for every priority.
func (s *Service) Targets(ctx context.Context, orgID uuid.UUID) (map[store.TicketPriority]Target, error) {
	out := map[store.TicketPriority]Target{}
	for p, t := range DefaultTargets {
		out[p] = t
	}
	rows, err := store.New(s.pool).ListSLAPolicies(ctx, orgID)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		out[r.Priority] = Target{FirstResponse: int(r.FirstResponseMinutes), Resolution: int(r.ResolutionMinutes)}
	}
	return out, nil
}

// SaveTargets changes the SLA targets. New tickets use them.
func (s *Service) SaveTargets(ctx context.Context, actor store.User, targets map[store.TicketPriority]Target) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		for _, p := range Priorities {
			t, ok := targets[p]
			if !ok {
				continue
			}
			if t.FirstResponse < 1 || t.Resolution < t.FirstResponse || t.Resolution > 60*24*60 {
				return &auth.FieldError{Field: string(p), Message: PriorityLabel(p) + ": the resolution target must be at least the first-response target."}
			}
			if err := q.UpsertSLAPolicy(ctx, store.UpsertSLAPolicyParams{
				OrganizationID: actor.OrganizationID, Priority: p,
				FirstResponseMinutes: int32(t.FirstResponse), ResolutionMinutes: int32(t.Resolution),
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

func validPriority(p store.TicketPriority) bool {
	_, ok := DefaultTargets[p]
	return ok
}

// ---- creating -------------------------------------------------------------------

// Input is the new-ticket form.
type Input struct {
	Subject        string
	Description    string
	Priority       store.TicketPriority
	CategoryID     *uuid.UUID
	TeamID         *uuid.UUID
	AssigneeID     *uuid.UUID
	ConversationID *uuid.UUID
	// TellCustomer sends "We've opened ticket #1042" in the conversation.
	TellCustomer bool
}

func cleanText(subject, description string) (string, string, error) {
	subject = strings.Join(strings.Fields(subject), " ")
	description = strings.TrimSpace(strings.ReplaceAll(description, "\r\n", "\n"))
	switch n := utf8.RuneCountInString(subject); {
	case n < 3:
		return "", "", &auth.FieldError{Field: "subject", Message: "Write a short subject, like \"Order #1042 didn't arrive\"."}
	case n > 200:
		return "", "", &auth.FieldError{Field: "subject", Message: "Keep the subject under 200 characters."}
	}
	if utf8.RuneCountInString(description) > 10000 {
		return "", "", &auth.FieldError{Field: "description", Message: "That's too long."}
	}
	return subject, description, nil
}

// checkRefs makes sure the category, team and assignee are this company's.
func checkRefs(ctx context.Context, q *store.Queries, orgID uuid.UUID, cat, team, assignee *uuid.UUID) error {
	if cat != nil {
		ok := false
		cats, err := q.ListTicketCategories(ctx, orgID)
		if err != nil {
			return err
		}
		for _, c := range cats {
			ok = ok || c.ID == *cat
		}
		if !ok {
			return &auth.FieldError{Field: "category", Message: "Choose a category from the list."}
		}
	}
	if team != nil {
		if _, err := q.GetTeam(ctx, store.GetTeamParams{ID: *team, OrganizationID: orgID}); err != nil {
			return &auth.FieldError{Field: "team", Message: "Choose a team from the list."}
		}
	}
	if assignee != nil {
		u, err := q.GetUserInOrganization(ctx, store.GetUserInOrganizationParams{ID: *assignee, OrganizationID: orgID})
		if err != nil || u.Status != store.UserStatusActive {
			return &auth.FieldError{Field: "assignee", Message: "Choose someone from the list."}
		}
	}
	return nil
}

// Emitter raises automation events.
type Emitter interface {
	Automate(ctx context.Context, tx pgx.Tx, ev event.Event) error
}

// SetEmitter connects automation, created after the Service.
func (s *Service) SetEmitter(e Emitter) { s.events = e }

// Create opens a ticket, from a conversation or on its own.
func (s *Service) Create(ctx context.Context, actor store.User, in Input) (store.Ticket, error) {
	t, err := s.create(ctx, actor.OrganizationID, &actor, in)
	if err == nil && s.events != nil {
		if err := s.events.Automate(ctx, nil, event.Event{Kind: event.TicketCreated, OrganizationID: t.OrganizationID, TicketID: t.ID}); err != nil {
			s.log.Warn("ticket: queueing automation failed", "err", err)
		}
	}
	return t, err
}

// CreateAuto opens a ticket for an automation rule (no person opened it).
// It doesn't raise "ticket created", so rules can't set each other off.
func (s *Service) CreateAuto(ctx context.Context, orgID uuid.UUID, in Input) (store.Ticket, error) {
	return s.create(ctx, orgID, nil, in)
}

func (s *Service) create(ctx context.Context, orgID uuid.UUID, actor *store.User, in Input) (store.Ticket, error) {
	var actorID *uuid.UUID
	opener := "Automation"
	if actor != nil {
		actorID, opener = &actor.ID, ""
	}
	subject, description, err := cleanText(in.Subject, in.Description)
	if err != nil {
		return store.Ticket{}, err
	}
	if in.Priority == "" {
		in.Priority = store.TicketPriorityNormal
	}
	if !validPriority(in.Priority) {
		return store.Ticket{}, &auth.FieldError{Field: "priority", Message: "Choose a priority."}
	}
	q := store.New(s.pool)
	o, err := q.GetOrganization(ctx, orgID)
	if err != nil {
		return store.Ticket{}, err
	}
	var contactID *uuid.UUID
	if in.ConversationID != nil {
		c, err := q.GetConversation(ctx, store.GetConversationParams{ID: *in.ConversationID, OrganizationID: orgID})
		if err != nil {
			return store.Ticket{}, ErrNotFound
		}
		contactID = &c.ContactID
	} else {
		in.TellCustomer = false
	}
	targets, err := s.Targets(ctx, orgID)
	if err != nil {
		return store.Ticket{}, err
	}
	now := s.now()
	firstDue := org.AddBusinessMinutes(o, now, targets[in.Priority].FirstResponse)
	resDue := org.AddBusinessMinutes(o, now, targets[in.Priority].Resolution)

	var t store.Ticket
	batch := &notify.Batch{}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		if err := checkRefs(ctx, q, orgID, in.CategoryID, in.TeamID, in.AssigneeID); err != nil {
			return err
		}
		number, err := q.NextTicketNumber(ctx, orgID)
		if err != nil {
			return err
		}
		t, err = q.CreateTicket(ctx, store.CreateTicketParams{
			OrganizationID: orgID, Number: number, Subject: subject, Description: description,
			Priority: in.Priority, CategoryID: in.CategoryID, TeamID: in.TeamID, AssigneeID: in.AssigneeID,
			ContactID: contactID, ConversationID: in.ConversationID, CreatedBy: actorID,
			FirstResponseDueAt: &firstDue, ResolutionDueAt: &resDue,
		})
		if err != nil {
			return err
		}
		what := "Opened the ticket (" + PriorityLabel(t.Priority) + " priority)."
		if opener != "" {
			what = "Opened by an automation rule (" + PriorityLabel(t.Priority) + " priority)."
		}
		if err := ticketEvent(ctx, q, t, store.TicketEventKindCreated, actorID, what); err != nil {
			return err
		}
		if t, err = s.startProcess(ctx, q, o, t, actorID); err != nil {
			return err
		}
		if in.AssigneeID != nil {
			u, err := q.GetUserByID(ctx, *in.AssigneeID)
			if err != nil {
				return err
			}
			return s.notify.Send(ctx, tx, batch, orgID, []store.User{u}, actorID, assignedNote(t))
		}
		return nil
	})
	if err != nil {
		return t, err
	}
	s.notify.Publish(ctx, batch)
	s.publish(ctx, t)
	if in.TellCustomer {
		s.tellCustomer(ctx, t, fmt.Sprintf(
			"We've opened ticket #%d for this: %s. Our team will update you here. To check on it any time, send #%d.\n\n"+
				"Kami telah membuka tiket #%d untuk perkara ini. Pasukan kami akan memaklumkan anda di sini. Untuk menyemak statusnya, hantar #%d.",
			t.Number, t.Subject, t.Number, t.Number, t.Number))
	}
	return t, nil
}

func assignedNote(t store.Ticket) notify.Note {
	return notify.Note{
		Body: fmt.Sprintf("Ticket #%d was assigned to you: %s", t.Number, t.Subject),
		URL:  TicketURL(t.Number), Email: true,
		Subject: fmt.Sprintf("Ticket #%d assigned to you", t.Number),
	}
}

// TicketURL is the ticket's page.
func TicketURL(number int64) string { return fmt.Sprintf("/tickets/%d", number) }

func ticketEvent(ctx context.Context, q *store.Queries, t store.Ticket, kind store.TicketEventKind, author *uuid.UUID, body string) error {
	return q.CreateTicketEvent(ctx, store.CreateTicketEventParams{
		OrganizationID: t.OrganizationID, TicketID: t.ID, Kind: kind, AuthorID: author, Body: body,
	})
}

func (s *Service) publish(ctx context.Context, t store.Ticket) {
	s.hub.Publish(ctx, realtime.EventTicket, realtime.OrgTopic(t.OrganizationID.String()))
}

// tellCustomer posts a message about the ticket in its conversation and
// notes in the history whether it could.
func (s *Service) tellCustomer(ctx context.Context, t store.Ticket, body string) {
	if t.ConversationID == nil {
		return
	}
	note := "Told the customer in the conversation."
	if err := s.convs.PostNotice(ctx, t.OrganizationID, *t.ConversationID, body); err != nil {
		note = "Couldn't tell the customer: WhatsApp's 24-hour window has closed."
		if !errors.Is(err, conversation.ErrCantReach) {
			s.log.Warn("ticket: telling the customer failed", "ticket", t.Number, "err", err)
			note = "Couldn't tell the customer."
		}
	}
	if err := ticketEvent(ctx, store.New(s.pool), t, store.TicketEventKindCustomer, nil, note); err != nil {
		s.log.Warn("ticket: recording an event failed", "err", err)
	}
}

// ---- reading --------------------------------------------------------------------

// Get returns a ticket by its number.
func (s *Service) Get(ctx context.Context, orgID uuid.UUID, number int64) (store.GetTicketByNumberRow, error) {
	t, err := store.New(s.pool).GetTicketByNumber(ctx, store.GetTicketByNumberParams{OrganizationID: orgID, Number: number})
	if errors.Is(err, pgx.ErrNoRows) {
		return t, ErrNotFound
	}
	return t, err
}

// ---- changing -------------------------------------------------------------------

// Change is the ticket's properties form.
type Change struct {
	Subject    string
	Status     store.TicketStatus
	Priority   store.TicketPriority
	CategoryID *uuid.UUID
	TeamID     *uuid.UUID
	AssigneeID *uuid.UUID
}

// Update saves changes, records each one in the history, keeps the SLA
// targets right and tells the people concerned.
func (s *Service) Update(ctx context.Context, actor store.User, number int64, ch Change) error {
	cur, err := s.Get(ctx, actor.OrganizationID, number)
	if err != nil {
		return err
	}
	subject, _, err := cleanText(ch.Subject, "")
	if err != nil {
		return err
	}
	if !validPriority(ch.Priority) {
		return &auth.FieldError{Field: "priority", Message: "Choose a priority."}
	}
	validStatus := false
	for _, st := range Statuses {
		validStatus = validStatus || st == ch.Status
	}
	if !validStatus {
		return &auth.FieldError{Field: "status", Message: "Choose a status."}
	}
	q := store.New(s.pool)
	o, err := q.GetOrganization(ctx, actor.OrganizationID)
	if err != nil {
		return err
	}
	targets, err := s.Targets(ctx, actor.OrganizationID)
	if err != nil {
		return err
	}
	now := s.now()
	batch := &notify.Batch{}
	var changes []string
	var t store.Ticket
	resolvedNow := false
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		if err := checkRefs(ctx, q, actor.OrganizationID, ch.CategoryID, ch.TeamID, ch.AssigneeID); err != nil {
			return err
		}
		t, err = q.UpdateTicketFields(ctx, store.UpdateTicketFieldsParams{
			ID: cur.ID, Subject: subject, Priority: ch.Priority, CategoryID: ch.CategoryID, TeamID: ch.TeamID, AssigneeID: ch.AssigneeID,
		})
		if err != nil {
			return err
		}
		if subject != cur.Subject {
			changes = append(changes, "Subject: "+subject)
		}
		if ch.Priority != cur.Priority {
			changes = append(changes, "Priority: "+PriorityLabel(cur.Priority)+" → "+PriorityLabel(ch.Priority))
			// New targets, counted from when the ticket was opened.
			tg := targets[ch.Priority]
			first := org.AddBusinessMinutes(o, cur.CreatedAt, tg.FirstResponse)
			res := org.AddBusinessMinutes(o, cur.CreatedAt, tg.Resolution)
			if err := q.SetTicketDue(ctx, store.SetTicketDueParams{ID: t.ID, FirstResponseDueAt: &first, ResolutionDueAt: &res}); err != nil {
				return err
			}
			t.ResolutionDueAt = &res
		}
		if !sameID(cur.CategoryID, ch.CategoryID) {
			changes = append(changes, "Category: "+s.categoryName(ctx, q, actor.OrganizationID, ch.CategoryID))
		}
		if !sameID(cur.TeamID, ch.TeamID) {
			name := "none"
			if ch.TeamID != nil {
				tm, _ := q.GetTeam(ctx, store.GetTeamParams{ID: *ch.TeamID, OrganizationID: actor.OrganizationID})
				name = tm.Name
			}
			changes = append(changes, "Team: "+name)
		}
		if !sameID(cur.AssigneeID, ch.AssigneeID) {
			name := "nobody"
			if ch.AssigneeID != nil {
				u, err := q.GetUserByID(ctx, *ch.AssigneeID)
				if err != nil {
					return err
				}
				name = u.Name
				if err := s.notify.Send(ctx, tx, batch, actor.OrganizationID, []store.User{u}, &actor.ID, assignedNote(t)); err != nil {
					return err
				}
			}
			changes = append(changes, "Assigned to "+name)
		}
		if ch.Status != cur.Status {
			changes = append(changes, "Status: "+StatusLabel(cur.Status)+" → "+StatusLabel(ch.Status))
			p := store.SetTicketStatusParams{ID: t.ID, Status: ch.Status, ResolvedAt: cur.ResolvedAt, ClosedAt: cur.ClosedAt, ResolutionDueAt: t.ResolutionDueAt}
			// Waiting on the customer pauses the resolution target.
			if cur.Status == store.TicketStatusPending && cur.PendingSince != nil && p.ResolutionDueAt != nil {
				paused := org.BusinessMinutesBetween(o, *cur.PendingSince, now)
				due := org.AddBusinessMinutes(o, *p.ResolutionDueAt, paused)
				p.ResolutionDueAt = &due
			}
			switch ch.Status {
			case store.TicketStatusPending:
				p.PendingSince = &now
			case store.TicketStatusResolved:
				p.ResolvedAt, p.ClosedAt = &now, nil
				resolvedNow = true
			case store.TicketStatusClosed:
				p.ClosedAt = &now
				if p.ResolvedAt == nil {
					p.ResolvedAt = &now
				}
			case store.TicketStatusOpen:
				p.ResolvedAt, p.ClosedAt = nil, nil
				if cur.Status == store.TicketStatusResolved || cur.Status == store.TicketStatusClosed {
					// Reopened: a fresh resolution target from now.
					due := org.AddBusinessMinutes(o, now, targets[ch.Priority].Resolution)
					p.ResolutionDueAt = &due
				}
			}
			if t, err = q.SetTicketStatus(ctx, p); err != nil {
				return err
			}
			// Moving the ticket on counts as responding.
			if ch.Status != store.TicketStatusOpen {
				if err := q.MarkTicketResponded(ctx, t.ID); err != nil {
					return err
				}
			}
		}
		if len(changes) == 0 {
			return nil
		}
		if err := ticketEvent(ctx, q, t, store.TicketEventKindChange, &actor.ID, strings.Join(changes, " · ")); err != nil {
			return err
		}
		// A category with a process: the ticket starts following it.
		if !sameID(cur.CategoryID, ch.CategoryID) && (t.Status == store.TicketStatusOpen || t.Status == store.TicketStatusPending) {
			t, err = s.startProcess(ctx, q, o, t, &actor.ID)
		}
		return err
	})
	if err != nil {
		return err
	}
	s.notify.Publish(ctx, batch)
	s.publish(ctx, t)
	if resolvedNow {
		s.tellCustomer(ctx, t, fmt.Sprintf(
			"Your ticket #%d (%s) is resolved. If you still need help, just reply here.\n\n"+
				"Tiket anda #%d (%s) telah diselesaikan. Jika masih perlukan bantuan, balas sahaja di sini.",
			t.Number, t.Subject, t.Number, t.Subject))
	}
	return nil
}

func (s *Service) categoryName(ctx context.Context, q *store.Queries, orgID uuid.UUID, id *uuid.UUID) string {
	if id == nil {
		return "none"
	}
	cats, _ := q.ListTicketCategories(ctx, orgID)
	for _, c := range cats {
		if c.ID == *id {
			return c.Name
		}
	}
	return "none"
}

func sameID(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// Comment adds an internal comment. It counts as a response, and the owner
// hears about it if someone else wrote it.
func (s *Service) Comment(ctx context.Context, actor store.User, number int64, body string) error {
	t, err := s.Get(ctx, actor.OrganizationID, number)
	if err != nil {
		return err
	}
	body = strings.TrimSpace(strings.ReplaceAll(body, "\r\n", "\n"))
	switch n := utf8.RuneCountInString(body); {
	case n == 0:
		return &auth.FieldError{Field: "body", Message: "Write a comment first."}
	case n > 10000:
		return &auth.FieldError{Field: "body", Message: "That comment is too long."}
	}
	batch := &notify.Batch{}
	ticket := store.Ticket{ID: t.ID, OrganizationID: t.OrganizationID, Number: t.Number, Subject: t.Subject}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		if err := ticketEvent(ctx, q, ticket, store.TicketEventKindComment, &actor.ID, body); err != nil {
			return err
		}
		if err := q.MarkTicketResponded(ctx, t.ID); err != nil {
			return err
		}
		if t.AssigneeID != nil {
			u, err := q.GetUserByID(ctx, *t.AssigneeID)
			if err != nil {
				return err
			}
			return s.notify.Send(ctx, tx, batch, actor.OrganizationID, []store.User{u}, &actor.ID, notify.Note{
				Body: fmt.Sprintf("%s commented on ticket #%d: %s", actor.Name, t.Number, t.Subject), URL: TicketURL(t.Number),
			})
		}
		return nil
	})
	if err == nil {
		s.notify.Publish(ctx, batch)
		s.publish(ctx, ticket)
	}
	return err
}

// ---- SLA timers ---------------------------------------------------------------------

// CheckSLA warns owners before targets are due and records breaches,
// telling the owner (or the team) and supervisors by email too. Run every
// minute.
func (s *Service) CheckSLA(ctx context.Context) error {
	now := s.now()
	until := now.Add(WarnBefore)
	q := store.New(s.pool)
	due, err := q.ListSLADue(ctx, &until)
	if err != nil {
		return err
	}
	for _, t := range due {
		if err := s.checkOne(ctx, t, now); err != nil {
			return err
		}
	}
	if err := s.checkStages(ctx, now); err != nil {
		return err
	}
	// Resolved tickets close after a while.
	before := now.Add(-AutoCloseAfter)
	closed, err := q.CloseResolvedTickets(ctx, &before)
	if err != nil {
		return err
	}
	for _, c := range closed {
		_ = q.CreateTicketEvent(ctx, store.CreateTicketEventParams{OrganizationID: c.OrganizationID, TicketID: c.ID, Kind: store.TicketEventKindChange,
			Body: "Status: Resolved → Closed (automatically, 3 days after it was resolved)."})
	}
	return nil
}

func (s *Service) checkOne(ctx context.Context, t store.Ticket, now time.Time) error {
	firstOpen := t.FirstRespondedAt == nil && t.FirstResponseBreachedAt == nil && t.FirstResponseDueAt != nil
	resOpen := t.Status == store.TicketStatusOpen && t.ResolutionBreachedAt == nil && t.ResolutionDueAt != nil
	firstBreached := firstOpen && !t.FirstResponseDueAt.After(now)
	resBreached := resOpen && !t.ResolutionDueAt.After(now)
	warn := !firstBreached && !resBreached && t.SlaWarnedAt == nil
	if !firstBreached && !resBreached && !warn {
		return nil
	}
	batch := &notify.Batch{}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		owners, err := s.owners(ctx, q, t)
		if err != nil {
			return err
		}
		// Automation: "a ticket is about to miss its target" (once per ticket).
		if s.events != nil {
			if err := s.events.Automate(ctx, tx, event.Event{Kind: event.TicketSLA, OrganizationID: t.OrganizationID, TicketID: t.ID}); err != nil {
				return err
			}
		}
		if warn {
			if err := q.MarkSLAWarned(ctx, t.ID); err != nil {
				return err
			}
			what, when := "resolution", t.ResolutionDueAt
			if firstOpen && !t.FirstResponseDueAt.After(now.Add(WarnBefore)) {
				what, when = "a first response", t.FirstResponseDueAt
			}
			mins := int(when.Sub(now).Minutes())
			return s.notify.Send(ctx, tx, batch, t.OrganizationID, owners, nil, notify.Note{
				Body: fmt.Sprintf("Ticket #%d needs %s within %d minutes: %s", t.Number, what, max(mins, 1), t.Subject),
				URL:  TicketURL(t.Number),
			})
		}
		var what string
		if firstBreached {
			if err := q.MarkFirstResponseBreached(ctx, t.ID); err != nil {
				return err
			}
			what = "first-response"
		}
		if resBreached {
			if err := q.MarkResolutionBreached(ctx, t.ID); err != nil {
				return err
			}
			if what != "" {
				what += " and "
			}
			what += "resolution"
		}
		if err := ticketEvent(ctx, q, t, store.TicketEventKindSla, nil, "Missed the "+what+" target."); err != nil {
			return err
		}
		sups, err := q.ListSupervisors(ctx, t.OrganizationID)
		if err != nil {
			return err
		}
		return s.notify.Send(ctx, tx, batch, t.OrganizationID, append(owners, sups...), nil, notify.Note{
			Body: fmt.Sprintf("Ticket #%d missed its %s target: %s", t.Number, what, t.Subject),
			URL:  TicketURL(t.Number), Email: true,
			Subject: fmt.Sprintf("Ticket #%d missed its %s target", t.Number, what),
		})
	})
	if err == nil {
		s.notify.Publish(ctx, batch)
		s.publish(ctx, t)
	}
	return err
}

// owners are who answers for a ticket: its assignee, else its team.
func (s *Service) owners(ctx context.Context, q *store.Queries, t store.Ticket) ([]store.User, error) {
	if t.AssigneeID != nil {
		u, err := q.GetUserByID(ctx, *t.AssigneeID)
		if err != nil {
			return nil, err
		}
		return []store.User{u}, nil
	}
	if t.TeamID != nil {
		return q.ListTeamMemberUsers(ctx, *t.TeamID)
	}
	return nil, nil
}

// ---- categories ------------------------------------------------------------------------

// SuggestedCategories are offered to start with.
var SuggestedCategories = []string{"Order and delivery", "Billing and refunds", "Technical problem", "Account", "Complaint", "General question"}

// AddCategory adds a category.
func (s *Service) AddCategory(ctx context.Context, actor store.User, name string) error {
	name = strings.Join(strings.Fields(name), " ")
	if name == "" || utf8.RuneCountInString(name) > 60 {
		return &auth.FieldError{Field: "category", Message: "Give the category a name of up to 60 characters."}
	}
	_, err := store.New(s.pool).CreateTicketCategory(ctx, store.CreateTicketCategoryParams{OrganizationID: actor.OrganizationID, Name: name})
	return err
}

// DeleteCategory removes a category; its tickets keep no category.
func (s *Service) DeleteCategory(ctx context.Context, actor store.User, id uuid.UUID) error {
	_, err := store.New(s.pool).DeleteTicketCategory(ctx, store.DeleteTicketCategoryParams{ID: id, OrganizationID: actor.OrganizationID})
	return err
}

// AutoChange is a change an automation rule makes to a ticket. Nil fields
// stay as they are.
type AutoChange struct {
	Priority   *store.TicketPriority
	TeamID     *uuid.UUID
	AssigneeID *uuid.UUID
}

// ApplyAuto makes an automation rule's change, records it in the history
// and tells a new assignee. It returns ErrNoChange when nothing differs.
func (s *Service) ApplyAuto(ctx context.Context, orgID, ticketID uuid.UUID, rule string, ch AutoChange) error {
	q := store.New(s.pool)
	cur, err := q.GetTicket(ctx, ticketID)
	if err != nil || cur.OrganizationID != orgID {
		return ErrNotFound
	}
	o, err := q.GetOrganization(ctx, orgID)
	if err != nil {
		return err
	}
	targets, err := s.Targets(ctx, orgID)
	if err != nil {
		return err
	}
	priority, team, assignee := cur.Priority, cur.TeamID, cur.AssigneeID
	if ch.Priority != nil {
		if !validPriority(*ch.Priority) {
			return errors.New("unknown priority")
		}
		priority = *ch.Priority
	}
	if ch.TeamID != nil {
		team = ch.TeamID
	}
	if ch.AssigneeID != nil {
		assignee = ch.AssigneeID
	}
	if priority == cur.Priority && sameID(team, cur.TeamID) && sameID(assignee, cur.AssigneeID) {
		return ErrNoChange
	}
	batch := &notify.Batch{}
	var t store.Ticket
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		if err := checkRefs(ctx, q, orgID, cur.CategoryID, team, assignee); err != nil {
			return errors.New("the team or person in the rule is no longer available")
		}
		t, err = q.UpdateTicketFields(ctx, store.UpdateTicketFieldsParams{
			ID: cur.ID, Subject: cur.Subject, Priority: priority, CategoryID: cur.CategoryID, TeamID: team, AssigneeID: assignee,
		})
		if err != nil {
			return err
		}
		var changes []string
		if priority != cur.Priority {
			changes = append(changes, "Priority: "+PriorityLabel(cur.Priority)+" → "+PriorityLabel(priority))
			tg := targets[priority]
			first := org.AddBusinessMinutes(o, cur.CreatedAt, tg.FirstResponse)
			res := org.AddBusinessMinutes(o, cur.CreatedAt, tg.Resolution)
			if err := q.SetTicketDue(ctx, store.SetTicketDueParams{ID: t.ID, FirstResponseDueAt: &first, ResolutionDueAt: &res}); err != nil {
				return err
			}
		}
		if !sameID(team, cur.TeamID) {
			tm, _ := q.GetTeam(ctx, store.GetTeamParams{ID: *team, OrganizationID: orgID})
			changes = append(changes, "Team: "+tm.Name)
		}
		if !sameID(assignee, cur.AssigneeID) {
			u, err := q.GetUserByID(ctx, *assignee)
			if err != nil {
				return err
			}
			changes = append(changes, "Assigned to "+u.Name)
			if err := s.notify.Send(ctx, tx, batch, orgID, []store.User{u}, nil, assignedNote(t)); err != nil {
				return err
			}
		}
		return ticketEvent(ctx, q, t, store.TicketEventKindChange, nil, "Automation ("+rule+"): "+strings.Join(changes, " · "))
	})
	if err != nil {
		return err
	}
	s.notify.Publish(ctx, batch)
	s.publish(ctx, t)
	return nil
}

// ErrNoChange means an automatic change had nothing to do.
var ErrNoChange = errors.New("ticket: nothing to change")
