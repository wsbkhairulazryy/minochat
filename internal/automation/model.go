// Package automation runs the company's rules: "when this happens, if these
// are true, do that". Rules react to events (a conversation starts, a
// customer writes, waits too long, rates the conversation...) and change
// conversations and tickets the way a person would.
package automation

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/wsbkhairulazryy/minochat/internal/auth"
	"github.com/wsbkhairulazryy/minochat/internal/conversation"
	"github.com/wsbkhairulazryy/minochat/internal/event"
	"github.com/wsbkhairulazryy/minochat/internal/store"
)

// Limits.
const (
	MaxRules      = 50
	MaxConditions = 10
	MaxActions    = 10
	maxKeywords   = 30
	maxLabelLen   = 30
)

// Condition is one "if" line.
type Condition struct {
	Field string `json:"field"`
	Op    string `json:"op"`
	Value string `json:"value"`
}

// Action is one "then" line.
type Action struct {
	Type  string `json:"type"`
	Value string `json:"value"`
}

// Rule is a rule as the editor and the engine see it.
type Rule struct {
	ID         uuid.UUID
	Name       string
	Enabled    bool
	Trigger    string
	After      int // minutes (customer_waiting) or hours (customer_silent)
	Conditions []Condition
	Actions    []Action
	RunCount   int64
	LastRun    *time.Time
}

// ---- what can be chosen ---------------------------------------------------------

// Trigger describes a "when".
type Trigger struct {
	Key   string
	Label string
	// Unit is "minutes" or "hours" for timed triggers, else "".
	Unit     string
	MinAfter int
	MaxAfter int
	Ticket   bool // about a ticket rather than a conversation
}

// Triggers in the order the editor offers them.
var Triggers = []Trigger{
	{Key: event.ConversationStarted, Label: "A customer starts a conversation"},
	{Key: event.MessageReceived, Label: "A customer sends a message"},
	{Key: event.CustomerWaiting, Label: "A customer has waited for a person", Unit: "minutes", MinAfter: 5, MaxAfter: 1440},
	{Key: event.CustomerSilent, Label: "The customer hasn't replied to the team", Unit: "hours", MinAfter: 1, MaxAfter: 168},
	{Key: event.ConversationClosed, Label: "A conversation is closed"},
	{Key: event.RatingReceived, Label: "A customer rates a conversation"},
	{Key: event.TicketCreated, Label: "A ticket is opened", Ticket: true},
	{Key: event.TicketSLA, Label: "A ticket is about to miss its target", Ticket: true},
}

// TriggerByKey finds a trigger.
func TriggerByKey(key string) (Trigger, bool) {
	for _, t := range Triggers {
		if t.Key == key {
			return t, true
		}
	}
	return Trigger{}, false
}

// Value kinds decide which input the editor shows.
const (
	KindChannel  = "channel"
	KindKeywords = "keywords"
	KindHours    = "hours"
	KindTeam     = "team"
	KindUser     = "user"
	KindLabel    = "label"
	KindYesNo    = "yesno"
	KindPriority = "priority"
	KindCategory = "category"
	KindNumber   = "number"
	KindReply    = "reply"
	KindText     = "text"
	KindWho      = "who"
	KindNone     = "none"
	KindURL      = "url"
	KindFlow     = "flow"
)

// Field describes an "if" subject.
type Field struct {
	Key   string
	Label string
	Ops   []Op
	Kind  string
	// Triggers it applies to; empty means every conversation trigger.
	Only []string
	// Ticket: only for ticket triggers.
	Ticket bool
}

// Op is an operator with its label.
type Op struct {
	Key   string
	Label string
}

var (
	opIs       = Op{"is", "is"}
	opIsNot    = Op{"is_not", "is not"}
	opContains = Op{"contains", "mentions any of"}
	opHas      = Op{"has", "has"}
	opNotHas   = Op{"not_has", "doesn't have"}
	opAtMost   = Op{"at_most", "is at most"}
	opAtLeast  = Op{"at_least", "is at least"}
)

// Fields in the order the editor offers them.
var Fields = []Field{
	{Key: "message", Label: "The customer's message", Ops: []Op{opContains}, Kind: KindKeywords,
		Only: []string{event.ConversationStarted, event.MessageReceived, event.CustomerWaiting}},
	{Key: "channel", Label: "Channel", Ops: []Op{opIs, opIsNot}, Kind: KindChannel},
	{Key: "hours", Label: "Business hours", Ops: []Op{opIs}, Kind: KindHours},
	{Key: "team", Label: "Team", Ops: []Op{opIs, opIsNot}, Kind: KindTeam},
	{Key: "assignee", Label: "Assigned to", Ops: []Op{opIs, opIsNot}, Kind: KindUser},
	{Key: "contact_label", Label: "Customer label", Ops: []Op{opHas, opNotHas}, Kind: KindLabel},
	{Key: "conversation_label", Label: "Conversation label", Ops: []Op{opHas, opNotHas}, Kind: KindLabel},
	{Key: "ai", Label: "The AI assistant is answering", Ops: []Op{opIs}, Kind: KindYesNo},
	{Key: "rating", Label: "The rating (1 to 5)", Ops: []Op{opAtMost, opAtLeast}, Kind: KindNumber, Only: []string{event.RatingReceived}},
	{Key: "ticket_priority", Label: "Ticket priority", Ops: []Op{opIs, opIsNot}, Kind: KindPriority, Ticket: true},
	{Key: "ticket_category", Label: "Ticket category", Ops: []Op{opIs, opIsNot}, Kind: KindCategory, Ticket: true},
}

// FieldByKey finds a field.
func FieldByKey(key string) (Field, bool) {
	for _, f := range Fields {
		if f.Key == key {
			return f, true
		}
	}
	return Field{}, false
}

// FieldsFor lists the fields that make sense for a trigger.
func FieldsFor(trigger string) []Field {
	t, _ := TriggerByKey(trigger)
	var out []Field
	for _, f := range Fields {
		if t.Ticket != f.Ticket {
			// Ticket rules can still look at the ticket's conversation channel and labels.
			if !(t.Ticket && (f.Key == "channel" || f.Key == "contact_label")) {
				continue
			}
		}
		if len(f.Only) > 0 && !contains(f.Only, trigger) {
			continue
		}
		out = append(out, f)
	}
	return out
}

// ActionType describes a "then".
type ActionType struct {
	Key    string
	Label  string
	Kind   string
	Ticket bool // for ticket rules
}

// Actions in the order the editor offers them.
var Actions = []ActionType{
	{Key: "set_team", Label: "Send to team", Kind: KindTeam},
	{Key: "assign", Label: "Assign to", Kind: KindUser},
	{Key: "add_label", Label: "Add conversation label", Kind: KindLabel},
	{Key: "send_reply", Label: "Send the customer a saved reply", Kind: KindReply},
	{Key: "add_note", Label: "Leave a note for the team", Kind: KindText},
	{Key: "create_ticket", Label: "Open a ticket with priority", Kind: KindPriority},
	{Key: "notify", Label: "Notify", Kind: KindWho},
	{Key: "stop_ai", Label: "Hand over from the AI assistant to a person", Kind: KindNone},
	{Key: "hand_back_ai", Label: "Give back to the AI assistant", Kind: KindNone},
	{Key: "start_flow", Label: "Start the chat menu", Kind: KindFlow},
	{Key: "webhook", Label: "Send to another system (webhook)", Kind: KindURL},
	{Key: "close", Label: "Close the conversation", Kind: KindNone},
	{Key: "ticket_priority", Label: "Set ticket priority", Kind: KindPriority, Ticket: true},
	{Key: "ticket_team", Label: "Set ticket team", Kind: KindTeam, Ticket: true},
	{Key: "ticket_assign", Label: "Assign ticket to", Kind: KindUser, Ticket: true},
	{Key: "notify", Label: "Notify", Kind: KindWho, Ticket: true},
	{Key: "webhook", Label: "Send to another system (webhook)", Kind: KindURL, Ticket: true},
}

// ActionsFor lists the actions that make sense for a trigger.
func ActionsFor(trigger string) []ActionType {
	t, _ := TriggerByKey(trigger)
	var out []ActionType
	for _, a := range Actions {
		if a.Ticket == t.Ticket {
			out = append(out, a)
		}
	}
	return out
}

func actionByKey(trigger, key string) (ActionType, bool) {
	for _, a := range ActionsFor(trigger) {
		if a.Key == key {
			return a, true
		}
	}
	return ActionType{}, false
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// ---- validating ----------------------------------------------------------------

// Refs are the company's teams, people, categories and saved replies, to
// check and describe rules.
type Refs struct {
	Teams      map[uuid.UUID]string
	Users      map[uuid.UUID]string
	Categories map[uuid.UUID]string
	Replies    map[uuid.UUID]string // shortcut
	Flows      map[uuid.UUID]string
	// HTTPSOnly: webhooks must use https (production).
	HTTPSOnly bool
}

// Keywords splits "refund, pulang duit" into its parts.
func Keywords(v string) []string {
	var out []string
	for _, k := range strings.Split(v, ",") {
		if k = strings.ToLower(strings.TrimSpace(k)); k != "" {
			out = append(out, k)
		}
	}
	return out
}

// NormalizeLabel trims a label and limits its length.
func NormalizeLabel(s string) string { return conversation.NormalizeLabel(s) }

func checkID(v string, m map[uuid.UUID]string, allowNone bool) bool {
	if allowNone && v == "none" {
		return true
	}
	id, err := uuid.Parse(v)
	if err != nil {
		return false
	}
	_, ok := m[id]
	return ok
}

// Validate checks a rule and tidies its values. The error names the first
// problem, in the editor's words.
func (r *Rule) Validate(refs Refs) error {
	r.Name = strings.Join(strings.Fields(r.Name), " ")
	if r.Name == "" || utf8.RuneCountInString(r.Name) > 80 {
		return &auth.FieldError{Field: "name", Message: "Give the rule a name of up to 80 characters."}
	}
	t, ok := TriggerByKey(r.Trigger)
	if !ok {
		return &auth.FieldError{Field: "trigger", Message: "Choose when the rule runs."}
	}
	if t.Unit != "" {
		if r.After < t.MinAfter || r.After > t.MaxAfter {
			return &auth.FieldError{Field: "after", Message: fmt.Sprintf("Choose from %d to %d %s.", t.MinAfter, t.MaxAfter, t.Unit)}
		}
	} else {
		r.After = 0
	}
	if len(r.Conditions) > MaxConditions {
		return &auth.FieldError{Field: "conditions", Message: fmt.Sprintf("Use at most %d conditions.", MaxConditions)}
	}
	allowed := FieldsFor(r.Trigger)
	for i := range r.Conditions {
		c := &r.Conditions[i]
		c.Value = strings.TrimSpace(c.Value)
		var f Field
		for _, x := range allowed {
			if x.Key == c.Field {
				f = x
			}
		}
		if f.Key == "" {
			return &auth.FieldError{Field: "conditions", Message: fmt.Sprintf("Condition %d doesn't apply to this trigger; choose another.", i+1)}
		}
		okOp := false
		for _, o := range f.Ops {
			okOp = okOp || o.Key == c.Op
		}
		if !okOp {
			c.Op = f.Ops[0].Key
		}
		bad := false
		switch f.Kind {
		case KindKeywords:
			kw := Keywords(c.Value)
			bad = len(kw) == 0 || len(kw) > maxKeywords
			c.Value = strings.Join(kw, ", ")
		case KindChannel:
			bad = c.Value != string(store.ChannelTypeWebchat) && c.Value != string(store.ChannelTypeWhatsapp)
		case KindHours:
			bad = c.Value != "open" && c.Value != "closed"
		case KindYesNo:
			bad = c.Value != "yes" && c.Value != "no"
		case KindTeam:
			bad = !checkID(c.Value, refs.Teams, true)
		case KindUser:
			bad = !checkID(c.Value, refs.Users, true)
		case KindCategory:
			bad = !checkID(c.Value, refs.Categories, true)
		case KindLabel:
			c.Value = NormalizeLabel(c.Value)
			bad = c.Value == ""
		case KindPriority:
			bad = !validPriority(c.Value)
		case KindNumber:
			n, err := strconv.Atoi(c.Value)
			bad = err != nil || n < 1 || n > 5
		}
		if bad {
			return &auth.FieldError{Field: "conditions", Message: fmt.Sprintf("Condition %d (%s) needs a value.", i+1, f.Label)}
		}
	}
	if len(r.Actions) == 0 {
		return &auth.FieldError{Field: "actions", Message: "Add at least one thing for the rule to do."}
	}
	if len(r.Actions) > MaxActions {
		return &auth.FieldError{Field: "actions", Message: fmt.Sprintf("Use at most %d actions.", MaxActions)}
	}
	for i := range r.Actions {
		a := &r.Actions[i]
		a.Value = strings.TrimSpace(a.Value)
		at, ok := actionByKey(r.Trigger, a.Type)
		if !ok {
			return &auth.FieldError{Field: "actions", Message: fmt.Sprintf("Action %d doesn't apply to this trigger; choose another.", i+1)}
		}
		bad := false
		switch at.Kind {
		case KindTeam:
			bad = !checkID(a.Value, refs.Teams, false)
		case KindUser:
			bad = !checkID(a.Value, refs.Users, false)
		case KindReply:
			bad = !checkID(a.Value, refs.Replies, false)
		case KindLabel:
			a.Value = NormalizeLabel(a.Value)
			bad = a.Value == ""
		case KindText:
			bad = a.Value == "" || utf8.RuneCountInString(a.Value) > 500
		case KindPriority:
			bad = !validPriority(a.Value)
		case KindWho:
			bad = !(a.Value == "supervisors" || a.Value == "assignee" || a.Value == "team" || checkID(a.Value, refs.Users, false))
		case KindNone:
			a.Value = ""
		case KindFlow:
			bad = !checkID(a.Value, refs.Flows, false)
		case KindURL:
			bad = !validURL(a.Value, refs.HTTPSOnly)
		}
		if bad {
			return &auth.FieldError{Field: "actions", Message: fmt.Sprintf("Action %d (%s) needs a value.", i+1, at.Label)}
		}
	}
	return nil
}

func validURL(v string, httpsOnly bool) bool {
	u, err := url.Parse(v)
	if err != nil || u.Host == "" || len(v) > 500 || u.User != nil {
		return false
	}
	return u.Scheme == "https" || (u.Scheme == "http" && !httpsOnly)
}

func validPriority(p string) bool {
	switch store.TicketPriority(p) {
	case store.TicketPriorityLow, store.TicketPriorityNormal, store.TicketPriorityHigh, store.TicketPriorityUrgent:
		return true
	}
	return false
}

// ---- describing -------------------------------------------------------------------

// Describe is the rule in one sentence, for the list.
func (r Rule) Describe(refs Refs) (when, ifs, then string) {
	t, _ := TriggerByKey(r.Trigger)
	when = t.Label
	if t.Unit != "" {
		when += fmt.Sprintf(" for %d %s", r.After, t.Unit)
	}
	var parts []string
	for _, c := range r.Conditions {
		f, _ := FieldByKey(c.Field)
		op := c.Op
		for _, o := range f.Ops {
			if o.Key == c.Op {
				op = o.Label
			}
		}
		parts = append(parts, f.Label+" "+op+" "+refs.valueLabel(f.Kind, c.Value))
	}
	ifs = strings.Join(parts, "; ")
	parts = nil
	for _, a := range r.Actions {
		at, _ := actionByKey(r.Trigger, a.Type)
		s := at.Label
		if at.Kind != KindNone {
			s += " " + refs.valueLabel(at.Kind, a.Value)
		}
		parts = append(parts, s)
	}
	then = strings.Join(parts, "; ")
	return when, ifs, then
}

func (refs Refs) valueLabel(kind, v string) string {
	name := func(m map[uuid.UUID]string) string {
		if v == "none" {
			return "nobody"
		}
		if id, err := uuid.Parse(v); err == nil {
			if n, ok := m[id]; ok {
				return n
			}
		}
		return "(deleted)"
	}
	switch kind {
	case KindKeywords:
		return "“" + strings.ReplaceAll(v, ", ", "”, “") + "”"
	case KindChannel:
		if v == string(store.ChannelTypeWhatsapp) {
			return "WhatsApp"
		}
		return "website chat"
	case KindHours:
		if v == "open" {
			return "open"
		}
		return "closed (out of hours)"
	case KindTeam:
		if v == "none" {
			return "general queue"
		}
		return name(refs.Teams)
	case KindUser:
		return name(refs.Users)
	case KindCategory:
		if v == "none" {
			return "no category"
		}
		return name(refs.Categories)
	case KindReply:
		return "/" + name(refs.Replies)
	case KindFlow:
		return "“" + name(refs.Flows) + "”"
	case KindURL:
		if u, err := url.Parse(v); err == nil {
			return u.Host
		}
		return v
	case KindLabel:
		return "“" + v + "”"
	case KindText:
		return "“" + v + "”"
	case KindPriority:
		return strings.ToUpper(v[:1]) + v[1:]
	case KindWho:
		switch v {
		case "supervisors":
			return "supervisors and admins"
		case "assignee":
			return "whoever has it"
		case "team":
			return "its team"
		}
		return name(refs.Users)
	}
	return v
}
