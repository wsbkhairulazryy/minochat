package automation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wsbkhairulazryy/minochat/internal/audit"
	"github.com/wsbkhairulazryy/minochat/internal/conversation"
	"github.com/wsbkhairulazryy/minochat/internal/event"
	"github.com/wsbkhairulazryy/minochat/internal/notify"
	"github.com/wsbkhairulazryy/minochat/internal/org"
	"github.com/wsbkhairulazryy/minochat/internal/store"
	"github.com/wsbkhairulazryy/minochat/internal/ticket"
)

// ErrNotFound means the rule doesn't exist (or belongs to another company).
var ErrNotFound = errors.New("automation: rule not found")

// Service stores and runs rules.
type Service struct {
	pool    *pgxpool.Pool
	convs   *conversation.Service
	tickets *ticket.Service
	notify  *notify.Service
	log     *slog.Logger
	now     func() time.Time
	http    *http.Client
	baseURL string
	// httpsOnly: webhooks must use https (production).
	httpsOnly bool
}

// NewService creates a Service. now may be nil.
func NewService(pool *pgxpool.Pool, convs *conversation.Service, tickets *ticket.Service, n *notify.Service, log *slog.Logger, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	return &Service{pool: pool, convs: convs, tickets: tickets, notify: n, log: log, now: now, http: webhookClient(false)}
}

// Configure sets the site address (for links in webhooks) and whether
// webhooks may reach private addresses (development and tests only).
func (s *Service) Configure(baseURL string, production, allowPrivate bool) {
	s.baseURL = strings.TrimRight(baseURL, "/")
	s.httpsOnly = production
	s.http = webhookClient(allowPrivate && !production)
}

// ---- storing ------------------------------------------------------------------------

// FromStore reads a stored rule.
func FromStore(r store.AutomationRule) Rule {
	out := Rule{ID: r.ID, Name: r.Name, Enabled: r.Enabled, Trigger: r.Trigger, After: int(r.TriggerAfter),
		RunCount: r.RunCount, LastRun: r.LastRunAt}
	_ = json.Unmarshal(r.Conditions, &out.Conditions)
	_ = json.Unmarshal(r.Actions, &out.Actions)
	return out
}

// Refs loads the company's teams, people, categories and saved replies.
func (s *Service) Refs(ctx context.Context, orgID uuid.UUID) (Refs, error) {
	q := store.New(s.pool)
	refs := Refs{Teams: map[uuid.UUID]string{}, Users: map[uuid.UUID]string{}, Categories: map[uuid.UUID]string{},
		Replies: map[uuid.UUID]string{}, Flows: map[uuid.UUID]string{}, HTTPSOnly: s.httpsOnly}
	teams, err := q.ListTeams(ctx, orgID)
	if err != nil {
		return refs, err
	}
	for _, t := range teams {
		refs.Teams[t.ID] = t.Name
	}
	users, err := q.ListUsersByOrganization(ctx, orgID)
	if err != nil {
		return refs, err
	}
	for _, u := range users {
		if u.Status == store.UserStatusActive {
			refs.Users[u.ID] = u.Name
		}
	}
	cats, err := q.ListTicketCategories(ctx, orgID)
	if err != nil {
		return refs, err
	}
	for _, c := range cats {
		refs.Categories[c.ID] = c.Name
	}
	replies, err := q.ListSavedReplies(ctx, store.ListSavedRepliesParams{OrganizationID: orgID})
	if err != nil {
		return refs, err
	}
	for _, r := range replies {
		refs.Replies[r.ID] = r.Shortcut
	}
	flows, err := q.ListChatFlows(ctx, orgID)
	if err != nil {
		return refs, err
	}
	for _, f := range flows {
		refs.Flows[f.ID] = f.Name
	}
	return refs, nil
}

// List returns the company's rules in order.
func (s *Service) List(ctx context.Context, orgID uuid.UUID) ([]Rule, error) {
	rows, err := store.New(s.pool).ListAutomationRules(ctx, orgID)
	if err != nil {
		return nil, err
	}
	out := make([]Rule, 0, len(rows))
	for _, r := range rows {
		out = append(out, FromStore(r))
	}
	return out, nil
}

// Get returns one rule.
func (s *Service) Get(ctx context.Context, orgID, id uuid.UUID) (Rule, error) {
	r, err := store.New(s.pool).GetAutomationRule(ctx, store.GetAutomationRuleParams{ID: id, OrganizationID: orgID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Rule{}, ErrNotFound
	}
	if err != nil {
		return Rule{}, err
	}
	return FromStore(r), nil
}

// Save creates (r.ID zero) or updates a rule after checking it.
func (s *Service) Save(ctx context.Context, actor store.User, r *Rule) error {
	refs, err := s.Refs(ctx, actor.OrganizationID)
	if err != nil {
		return err
	}
	if err := r.Validate(refs); err != nil {
		return err
	}
	conds, _ := json.Marshal(nonNil(r.Conditions))
	acts, _ := json.Marshal(r.Actions)
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		var saved store.AutomationRule
		var err error
		action := audit.AutomationUpdated
		if r.ID == uuid.Nil {
			n, err := q.CountAutomationRules(ctx, actor.OrganizationID)
			if err != nil {
				return err
			}
			if n >= MaxRules {
				return fmt.Errorf("%w", &limitError{})
			}
			saved, err = q.CreateAutomationRule(ctx, store.CreateAutomationRuleParams{
				OrganizationID: actor.OrganizationID, Name: r.Name, Enabled: r.Enabled, Trigger: r.Trigger,
				TriggerAfter: int32(r.After), Conditions: conds, Actions: acts, CreatedBy: &actor.ID,
			})
			if err != nil {
				return err
			}
			action = audit.AutomationCreated
		} else {
			saved, err = q.UpdateAutomationRule(ctx, store.UpdateAutomationRuleParams{
				ID: r.ID, OrganizationID: actor.OrganizationID, Name: r.Name, Enabled: r.Enabled, Trigger: r.Trigger,
				TriggerAfter: int32(r.After), Conditions: conds, Actions: acts,
			})
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			if err != nil {
				return err
			}
		}
		r.ID = saved.ID
		return audit.Record(ctx, q, audit.Entry{OrgID: actor.OrganizationID, ActorID: &actor.ID, Action: action, TargetType: "automation_rule", TargetID: saved.ID.String(), Meta: map[string]any{"name": saved.Name, "enabled": saved.Enabled}})
	})
}

type limitError struct{}

func (*limitError) Error() string { return fmt.Sprintf("A company can have up to %d rules.", MaxRules) }

// IsLimit reports whether err is the "too many rules" error.
func IsLimit(err error) bool {
	var l *limitError
	return errors.As(err, &l)
}

func nonNil(c []Condition) []Condition {
	if c == nil {
		return []Condition{}
	}
	return c
}

// SetEnabled turns a rule on or off.
func (s *Service) SetEnabled(ctx context.Context, actor store.User, id uuid.UUID, on bool) error {
	r, err := s.Get(ctx, actor.OrganizationID, id)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		if err := q.SetAutomationRuleEnabled(ctx, store.SetAutomationRuleEnabledParams{ID: id, OrganizationID: actor.OrganizationID, Enabled: on}); err != nil {
			return err
		}
		return audit.Record(ctx, q, audit.Entry{OrgID: actor.OrganizationID, ActorID: &actor.ID, Action: audit.AutomationUpdated, TargetType: "automation_rule", TargetID: id.String(), Meta: map[string]any{"name": r.Name, "enabled": on}})
	})
}

// Delete removes a rule and its activity.
func (s *Service) Delete(ctx context.Context, actor store.User, id uuid.UUID) error {
	r, err := s.Get(ctx, actor.OrganizationID, id)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		if _, err := q.DeleteAutomationRule(ctx, store.DeleteAutomationRuleParams{ID: id, OrganizationID: actor.OrganizationID}); err != nil {
			return err
		}
		return audit.Record(ctx, q, audit.Entry{OrgID: actor.OrganizationID, ActorID: &actor.ID, Action: audit.AutomationDeleted, TargetType: "automation_rule", TargetID: id.String(), Meta: map[string]any{"name": r.Name}})
	})
}

// Runs is the latest activity.
func (s *Service) Runs(ctx context.Context, orgID uuid.UUID) ([]store.ListAutomationRunsRow, error) {
	return store.New(s.pool).ListAutomationRuns(ctx, orgID)
}

// ---- facts ------------------------------------------------------------------------

// facts is what conditions look at.
type facts struct {
	org     store.Organization
	conv    *store.GetConversationRow
	contact *store.Contact
	ticket  *store.Ticket
	message string
	hasMsg  bool
	rating  int
}

func (s *Service) load(ctx context.Context, orgID uuid.UUID, ev event.Event) (facts, error) {
	q := store.New(s.pool)
	var f facts
	o, err := q.GetOrganization(ctx, orgID)
	if err != nil {
		return f, err
	}
	f.org = o
	convID := ev.ConversationID
	if ev.TicketID != uuid.Nil {
		t, err := q.GetTicket(ctx, ev.TicketID)
		if err != nil || t.OrganizationID != orgID {
			return f, ErrNotFound
		}
		f.ticket = &t
		if t.ConversationID != nil {
			convID = *t.ConversationID
		}
		if t.ContactID != nil {
			if c, err := q.GetContact(ctx, store.GetContactParams{ID: *t.ContactID, OrganizationID: orgID}); err == nil {
				f.contact = &c
			}
		}
	}
	if convID != uuid.Nil {
		c, err := q.GetConversation(ctx, store.GetConversationParams{ID: convID, OrganizationID: orgID})
		if err != nil {
			if ev.TicketID == uuid.Nil {
				return f, ErrNotFound
			}
		} else {
			f.conv = &c
			if f.contact == nil {
				if ct, err := q.GetContact(ctx, store.GetContactParams{ID: c.ContactID, OrganizationID: orgID}); err == nil {
					f.contact = &ct
				}
			}
			if ev.MessageID != 0 {
				if body, err := q.GetMessageBody(ctx, store.GetMessageBodyParams{ID: ev.MessageID, ConversationID: c.ID}); err == nil {
					f.message, f.hasMsg = body, true
				}
			}
			if !f.hasMsg {
				if body, err := q.LatestContactMessage(ctx, c.ID); err == nil {
					f.message, f.hasMsg = body, true
				}
			}
		}
	}
	f.rating = ev.Rating
	return f, nil
}

// matches reports whether every condition holds.
func (f facts) matches(now time.Time, conds []Condition) bool {
	for _, c := range conds {
		if !f.holds(now, c) {
			return false
		}
	}
	return true
}

func (f facts) holds(now time.Time, c Condition) bool {
	neg := c.Op == "is_not" || c.Op == "not_has"
	idEq := func(p *uuid.UUID) bool {
		if c.Value == "none" {
			return p == nil
		}
		return p != nil && p.String() == c.Value
	}
	var res bool
	switch c.Field {
	case "message":
		low := strings.ToLower(f.message)
		for _, k := range Keywords(c.Value) {
			if strings.Contains(low, k) {
				res = true
				break
			}
		}
		return f.hasMsg && res
	case "channel":
		if f.conv == nil {
			return neg
		}
		res = string(f.conv.Channel) == c.Value
	case "hours":
		open := org.IsOpen(f.org, now)
		return open == (c.Value == "open")
	case "team":
		if f.conv == nil {
			return false
		}
		res = idEq(f.conv.TeamID)
	case "assignee":
		if f.conv == nil {
			return false
		}
		res = idEq(f.conv.AssigneeID)
	case "contact_label":
		if f.contact != nil {
			res = has(f.contact.Labels, c.Value)
		}
	case "conversation_label":
		if f.conv != nil {
			res = has(f.conv.Labels, c.Value)
		}
	case "ai":
		if f.conv == nil {
			return false
		}
		return f.conv.BotActive == (c.Value == "yes")
	case "rating":
		n, _ := strconv.Atoi(c.Value)
		if f.rating == 0 {
			return false
		}
		if c.Op == "at_least" {
			return f.rating >= n
		}
		return f.rating <= n
	case "ticket_priority":
		if f.ticket == nil {
			return false
		}
		res = string(f.ticket.Priority) == c.Value
	case "ticket_category":
		if f.ticket == nil {
			return false
		}
		res = idEq(f.ticket.CategoryID)
	default:
		return false
	}
	if neg {
		return !res
	}
	return res
}

func has(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// ---- running ---------------------------------------------------------------------

// Handle runs the company's rules for an event. Each rule runs at most once
// per conversation (or ticket).
func (s *Service) Handle(ctx context.Context, ev event.Event) error {
	rows, err := store.New(s.pool).ListEnabledRulesForTrigger(ctx, store.ListEnabledRulesForTriggerParams{OrganizationID: ev.OrganizationID, Trigger: ev.Kind})
	if err != nil || len(rows) == 0 {
		return err
	}
	f, err := s.load(ctx, ev.OrganizationID, ev)
	if errors.Is(err, ErrNotFound) {
		return nil // deleted meanwhile
	}
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err := s.runRule(ctx, FromStore(row), f, time.Time{}); err != nil {
			return err
		}
	}
	return nil
}

// Scan runs the timed rules ("waited 10 minutes", "silent for 24 hours").
func (s *Service) Scan(ctx context.Context) error {
	rows, err := store.New(s.pool).ListEnabledTimedRules(ctx)
	if err != nil {
		return err
	}
	q := store.New(s.pool)
	now := s.now()
	for _, row := range rows {
		r := FromStore(row)
		type item struct {
			id    uuid.UUID
			since time.Time
		}
		var items []item
		if r.Trigger == event.CustomerWaiting {
			before := now.Add(-time.Duration(r.After) * time.Minute)
			list, err := q.ListWaitingSince(ctx, store.ListWaitingSinceParams{OrganizationID: row.OrganizationID, Before: &before})
			if err != nil {
				return err
			}
			for _, c := range list {
				items = append(items, item{c.ID, *c.WaitingSince})
			}
		} else {
			before := now.Add(-time.Duration(r.After) * time.Hour)
			list, err := q.ListSilentSince(ctx, store.ListSilentSinceParams{OrganizationID: row.OrganizationID, Before: before})
			if err != nil {
				return err
			}
			for _, c := range list {
				items = append(items, item{c.ID, c.LastMessageAt})
			}
		}
		for _, it := range items {
			f, err := s.load(ctx, row.OrganizationID, event.Event{Kind: r.Trigger, OrganizationID: row.OrganizationID, ConversationID: it.id})
			if err != nil {
				continue
			}
			if err := s.runRule(ctx, r, f, it.since); err != nil {
				s.log.Warn("automation: timed rule failed", "rule", r.ID, "err", err)
			}
		}
	}
	return q.DeleteOldAutomationRuns(ctx)
}

// runRule checks a rule against the facts and, if it applies and hasn't
// run yet (since the time, for timed rules), does its actions.
func (s *Service) runRule(ctx context.Context, r Rule, f facts, since time.Time) error {
	q := store.New(s.pool)
	var convID, ticketID *uuid.UUID
	if f.ticket != nil {
		ticketID = &f.ticket.ID
		ran, err := q.RuleRanForTicket(ctx, store.RuleRanForTicketParams{RuleID: r.ID, TicketID: ticketID})
		if err != nil || ran {
			return err
		}
	}
	if f.conv != nil {
		convID = &f.conv.ID
		if f.ticket == nil {
			ran, err := q.RuleRanForConversation(ctx, store.RuleRanForConversationParams{RuleID: r.ID, ConversationID: convID, Since: since})
			if err != nil || ran {
				return err
			}
		}
	}
	if !f.matches(s.now(), r.Conditions) {
		return nil
	}
	var done, failed []string
	for _, a := range r.Actions {
		what, err := s.act(ctx, r, f, a)
		switch {
		case err == nil:
			done = append(done, what)
		case errors.Is(err, conversation.ErrNoChange), errors.Is(err, ticket.ErrNoChange):
			done = append(done, what+" (already so)")
		default:
			failed = append(failed, what+": "+friendly(err))
		}
	}
	detail := strings.Join(done, " · ")
	if len(failed) > 0 {
		detail = strings.TrimPrefix(detail+" · Failed: "+strings.Join(failed, " · "), " · ")
	}
	if err := q.RecordAutomationRun(ctx, store.RecordAutomationRunParams{
		OrganizationID: f.org.ID, RuleID: r.ID, ConversationID: convID, TicketID: ticketID, Ok: len(failed) == 0, Detail: detail,
	}); err != nil {
		return err
	}
	return q.TouchAutomationRule(ctx, r.ID)
}

func friendly(err error) string {
	switch {
	case errors.Is(err, conversation.ErrCantReach):
		return "the customer can't be messaged now (WhatsApp's 24-hour window has closed)"
	case errors.Is(err, conversation.ErrBotUnavailable):
		return "the AI assistant isn't on for this channel"
	case errors.Is(err, conversation.ErrNotFound), errors.Is(err, ticket.ErrNotFound):
		return "not found"
	}
	return err.Error()
}

// act does one action and says what it did.
func (s *Service) act(ctx context.Context, r Rule, f facts, a Action) (string, error) {
	orgID := f.org.ID
	at, _ := actionByKey(r.Trigger, a.Type)
	id, _ := uuid.Parse(a.Value)
	needConv := func() error {
		if f.conv == nil {
			return errors.New("there's no conversation")
		}
		return nil
	}
	switch a.Type {
	case "set_team":
		if err := needConv(); err != nil {
			return at.Label, err
		}
		return "Sent to a team", s.convs.AutoSetTeam(ctx, orgID, f.conv.ID, id, r.Name)
	case "assign":
		if err := needConv(); err != nil {
			return at.Label, err
		}
		return "Assigned", s.convs.AutoAssign(ctx, orgID, f.conv.ID, id, r.Name)
	case "add_label":
		if err := needConv(); err != nil {
			return at.Label, err
		}
		return "Label “" + a.Value + "” added", s.convs.AutoAddLabel(ctx, orgID, f.conv.ID, a.Value)
	case "add_note":
		if err := needConv(); err != nil {
			return at.Label, err
		}
		return "Note left", s.convs.AutoNote(ctx, orgID, f.conv.ID, r.Name, a.Value)
	case "send_reply":
		if err := needConv(); err != nil {
			return at.Label, err
		}
		rep, err := store.New(s.pool).GetSavedReply(ctx, store.GetSavedReplyParams{ID: id, OrganizationID: orgID})
		if err != nil {
			return "Saved reply sent", errors.New("the saved reply was deleted")
		}
		name := ""
		if f.contact != nil {
			name = f.contact.Name
		}
		body := conversation.FillReply(rep.Body, name, "", f.org.Name)
		return "Saved reply /" + rep.Shortcut + " sent", s.convs.AutoSend(ctx, orgID, f.conv.ID, body)
	case "create_ticket":
		if err := needConv(); err != nil {
			return at.Label, err
		}
		open, err := store.New(s.pool).ListTicketsForConversation(ctx, &f.conv.ID)
		if err != nil {
			return "Ticket opened", err
		}
		for _, t := range open {
			if t.Status != store.TicketStatusClosed && t.Status != store.TicketStatusResolved {
				return fmt.Sprintf("Ticket #%d already open", t.Number), nil
			}
		}
		desc := f.message
		if desc == "" {
			desc = f.conv.LastMessagePreview
		}
		t, err := s.tickets.CreateAuto(ctx, orgID, ticket.Input{
			Subject: r.Name + " — " + conversation.DisplayName(f.conv.ContactName, f.conv.ContactID), Description: desc,
			Priority: store.TicketPriority(a.Value), ConversationID: &f.conv.ID, TeamID: f.conv.TeamID,
		})
		return fmt.Sprintf("Ticket #%d opened", t.Number), err
	case "start_flow":
		if err := needConv(); err != nil {
			return at.Label, err
		}
		return "Chat menu started", s.convs.AutoStartFlow(ctx, orgID, f.conv.ID, id, r.Name)
	case "hand_back_ai":
		if err := needConv(); err != nil {
			return at.Label, err
		}
		return "Given back to the AI assistant", s.convs.AutoHandBack(ctx, orgID, f.conv.ID, r.Name)
	case "webhook":
		return "Sent to " + refsHost(a.Value), s.callWebhook(ctx, r, f, a.Value)
	case "stop_ai":
		if err := needConv(); err != nil {
			return at.Label, err
		}
		return "Handed over to a person", s.convs.AutoStopBot(ctx, orgID, f.conv.ID, r.Name)
	case "close":
		if err := needConv(); err != nil {
			return at.Label, err
		}
		return "Conversation closed", s.convs.AutoClose(ctx, orgID, f.conv.ID, r.Name)
	case "ticket_priority":
		p := store.TicketPriority(a.Value)
		return "Priority set to " + ticket.PriorityLabel(p), s.tickets.ApplyAuto(ctx, orgID, f.ticket.ID, r.Name, ticket.AutoChange{Priority: &p})
	case "ticket_team":
		return "Ticket sent to a team", s.tickets.ApplyAuto(ctx, orgID, f.ticket.ID, r.Name, ticket.AutoChange{TeamID: &id})
	case "ticket_assign":
		return "Ticket assigned", s.tickets.ApplyAuto(ctx, orgID, f.ticket.ID, r.Name, ticket.AutoChange{AssigneeID: &id})
	case "notify":
		n, err := s.notifyPeople(ctx, r, f, a.Value)
		if n == 0 && err == nil {
			return "Nobody to notify", nil
		}
		return fmt.Sprintf("%d notified", n), err
	}
	return a.Type, errors.New("unknown action")
}

func (s *Service) notifyPeople(ctx context.Context, r Rule, f facts, who string) (int, error) {
	q := store.New(s.pool)
	orgID := f.org.ID
	var to []store.User
	var err error
	var teamID, assigneeID *uuid.UUID
	if f.ticket != nil {
		teamID, assigneeID = f.ticket.TeamID, f.ticket.AssigneeID
	} else if f.conv != nil {
		teamID, assigneeID = f.conv.TeamID, f.conv.AssigneeID
	}
	switch who {
	case "supervisors":
		to, err = q.ListSupervisors(ctx, orgID)
	case "assignee":
		if assigneeID != nil {
			u, e := q.GetUserByID(ctx, *assigneeID)
			to, err = []store.User{u}, e
		}
	case "team":
		if teamID != nil {
			to, err = q.ListTeamMemberUsers(ctx, *teamID)
		}
	default:
		id, _ := uuid.Parse(who)
		u, e := q.GetUserInOrganization(ctx, store.GetUserInOrganizationParams{ID: id, OrganizationID: orgID})
		to, err = []store.User{u}, e
	}
	if err != nil || len(to) == 0 {
		return 0, err
	}
	t, _ := TriggerByKey(r.Trigger)
	note := notify.Note{Body: "Automation “" + r.Name + "”: " + strings.ToLower(t.Label[:1]) + t.Label[1:]}
	if f.ticket != nil {
		note.Body = fmt.Sprintf("Automation “%s”: ticket #%d — %s", r.Name, f.ticket.Number, f.ticket.Subject)
		note.URL = ticket.TicketURL(f.ticket.Number)
	} else if f.conv != nil {
		note.Body += " — " + conversation.DisplayName(f.conv.ContactName, f.conv.ContactID)
		note.URL = "/inbox/" + f.conv.ID.String()
	}
	batch := &notify.Batch{}
	n := 0
	for _, u := range to {
		if u.Status == store.UserStatusActive {
			n++
		}
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		return s.notify.Send(ctx, tx, batch, orgID, to, nil, note)
	})
	if err != nil {
		return 0, err
	}
	s.notify.Publish(ctx, batch)
	return n, nil
}

// ---- testing ---------------------------------------------------------------------

// TestResult is how a rule would have treated one recent conversation or ticket.
type TestResult struct {
	Label   string // customer name or "#1042 subject"
	URL     string
	Matches bool
}

// Test checks the rule against the 20 latest conversations (or tickets),
// without doing anything.
func (s *Service) Test(ctx context.Context, orgID uuid.UUID, r Rule) ([]TestResult, error) {
	q := store.New(s.pool)
	t, _ := TriggerByKey(r.Trigger)
	var out []TestResult
	if t.Ticket {
		ids, err := q.ListRecentTicketIDs(ctx, orgID)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			f, err := s.load(ctx, orgID, event.Event{TicketID: id})
			if err != nil {
				continue
			}
			out = append(out, TestResult{
				Label: fmt.Sprintf("#%d %s", f.ticket.Number, f.ticket.Subject), URL: ticket.TicketURL(f.ticket.Number),
				Matches: f.matches(s.now(), r.Conditions),
			})
		}
		return out, nil
	}
	ids, err := q.ListRecentConversationIDs(ctx, orgID)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		f, err := s.load(ctx, orgID, event.Event{ConversationID: id})
		if err != nil {
			continue
		}
		if r.Trigger == event.RatingReceived {
			n, _ := q.GetConversationRating(ctx, id)
			f.rating = int(n)
		}
		out = append(out, TestResult{
			Label: conversation.DisplayName(f.conv.ContactName, f.conv.ContactID), URL: "/inbox/" + id.String(),
			Matches: f.matches(s.now(), r.Conditions),
		})
	}
	return out, nil
}

func refsHost(v string) string { return Refs{}.valueLabel(KindURL, v) }
