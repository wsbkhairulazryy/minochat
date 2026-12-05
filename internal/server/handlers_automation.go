package server

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/wsbkhairulazryy/minochat/internal/auth"
	"github.com/wsbkhairulazryy/minochat/internal/automation"
	"github.com/wsbkhairulazryy/minochat/internal/conversation"
	"github.com/wsbkhairulazryy/minochat/internal/event"
	"github.com/wsbkhairulazryy/minochat/internal/store"
	"github.com/wsbkhairulazryy/minochat/internal/ticket"
	"github.com/wsbkhairulazryy/minochat/web/templates"
)

// ---- list -----------------------------------------------------------------------------

func (s *Server) handleAutomation(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	orgID := currentOrg(ctx).ID
	rules, err := s.Automation.List(ctx, orgID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	refs, err := s.Automation.Refs(ctx, orgID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	runs, err := s.Automation.Runs(ctx, orgID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	v := templates.AutomationView{AtLimit: len(rules) >= automation.MaxRules, WebhookSecret: currentOrg(ctx).WebhookSecret}
	for _, rule := range rules {
		when, ifs, then := rule.Describe(refs)
		row := templates.RuleSummary{ID: rule.ID.String(), Name: rule.Name, Enabled: rule.Enabled,
			When: when, If: ifs, Then: then, RunCount: rule.RunCount}
		if rule.LastRun != nil {
			row.LastRun = shortTime(r, *rule.LastRun)
		}
		v.Rules = append(v.Rules, row)
	}
	for _, p := range automation.Presets {
		v.Presets = append(v.Presets, templates.PresetView{Key: p.Key, Name: p.Rule.Name, Why: p.Why})
	}
	for _, run := range runs {
		row := templates.RunRow{When: shortTime(r, run.CreatedAt), Rule: run.RuleName, Detail: run.Detail, OK: run.Ok, Target: "(deleted)"}
		switch {
		case run.TicketID != nil && run.TicketNumber > 0:
			row.Target, row.TargetURL = fmt.Sprintf("Ticket #%d", run.TicketNumber), ticket.TicketURL(run.TicketNumber)
		case run.ConversationID != nil && run.ContactID != nil:
			row.Target, row.TargetURL = conversation.DisplayName(run.ContactName, *run.ContactID), "/inbox/"+run.ConversationID.String()
		}
		v.Runs = append(v.Runs, row)
	}
	s.render(w, r, http.StatusOK, templates.AutomationPage(v))
}

// ---- editor -------------------------------------------------------------------------

func (s *Server) handleRuleNew(w http.ResponseWriter, r *http.Request) {
	rule := automation.Rule{Name: "", Enabled: true, Trigger: event.MessageReceived,
		Actions: []automation.Action{{Type: "set_team"}}}
	if p, ok := automation.PresetByKey(r.URL.Query().Get("preset")); ok {
		rule = p.Rule
		rule.Conditions = append([]automation.Condition(nil), p.Rule.Conditions...)
		rule.Actions = append([]automation.Action(nil), p.Rule.Actions...)
	}
	s.renderRuleEditor(w, r, http.StatusOK, rule, templates.Form{}, nil)
}

func (s *Server) loadRule(w http.ResponseWriter, r *http.Request) (automation.Rule, bool) {
	ctx := r.Context()
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	var rule automation.Rule
	if err == nil {
		rule, err = s.Automation.Get(ctx, currentOrg(ctx).ID, id)
	}
	if err != nil {
		if errors.Is(err, automation.ErrNotFound) || id == uuid.Nil {
			s.renderError(w, r, http.StatusNotFound, "Rule not found", "It may have been deleted.")
		} else {
			s.serverError(w, r, err)
		}
		return rule, false
	}
	return rule, true
}

func (s *Server) handleRuleEdit(w http.ResponseWriter, r *http.Request) {
	rule, ok := s.loadRule(w, r)
	if !ok {
		return
	}
	s.renderRuleEditor(w, r, http.StatusOK, rule, templates.Form{}, nil)
}

// ruleFromForm reads the editor without checking it.
func ruleFromForm(r *http.Request) automation.Rule {
	_ = r.ParseForm()
	rule := automation.Rule{
		Name:    strings.TrimSpace(r.PostFormValue("name")),
		Enabled: r.PostFormValue("enabled") == "1",
		Trigger: r.PostFormValue("trigger"),
	}
	rule.After, _ = strconv.Atoi(strings.TrimSpace(r.PostFormValue("after")))
	if id, err := uuid.Parse(r.PostFormValue("id")); err == nil {
		rule.ID = id
	}
	keys, ops, vals := r.PostForm["cond_key"], r.PostForm["cond_op"], r.PostForm["cond_value"]
	for i, k := range keys {
		c := automation.Condition{Field: k}
		if i < len(ops) {
			c.Op = ops[i]
		}
		if i < len(vals) {
			c.Value = vals[i]
		}
		rule.Conditions = append(rule.Conditions, c)
	}
	keys, vals = r.PostForm["act_key"], r.PostForm["act_value"]
	for i, k := range keys {
		a := automation.Action{Type: k}
		if i < len(vals) {
			a.Value = vals[i]
		}
		rule.Actions = append(rule.Actions, a)
	}
	return rule
}

// handleRuleRedraw redraws the editor after a dropdown changes or a line is
// added or removed, or tests the rule.
func (s *Server) handleRuleRedraw(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rule := ruleFromForm(r)
	if rule.ID != uuid.Nil {
		if _, err := s.Automation.Get(ctx, currentOrg(ctx).ID, rule.ID); err != nil {
			s.renderError(w, r, http.StatusNotFound, "Rule not found", "It may have been deleted.")
			return
		}
	}
	trig, ok := automation.TriggerByKey(rule.Trigger)
	if !ok {
		rule.Trigger = event.MessageReceived
	}
	var tested []automation.TestResult
	test := false
	do := r.PostFormValue("do")
	switch {
	case do == "add_cond" && len(rule.Conditions) < automation.MaxConditions:
		if fs := automation.FieldsFor(rule.Trigger); len(fs) > 0 {
			rule.Conditions = append(rule.Conditions, automation.Condition{Field: fs[0].Key})
		}
	case do == "add_act" && len(rule.Actions) < automation.MaxActions:
		rule.Actions = append(rule.Actions, automation.Action{Type: automation.ActionsFor(rule.Trigger)[0].Key})
	case strings.HasPrefix(do, "del_cond:"):
		if i, err := strconv.Atoi(strings.TrimPrefix(do, "del_cond:")); err == nil && i >= 0 && i < len(rule.Conditions) {
			rule.Conditions = append(rule.Conditions[:i], rule.Conditions[i+1:]...)
		}
	case strings.HasPrefix(do, "del_act:"):
		if i, err := strconv.Atoi(strings.TrimPrefix(do, "del_act:")); err == nil && i >= 0 && i < len(rule.Actions) {
			rule.Actions = append(rule.Actions[:i], rule.Actions[i+1:]...)
		}
	case do == "test":
		test = true
		fitRule(&rule)
		var err error
		if tested, err = s.Automation.Test(ctx, currentOrg(ctx).ID, rule); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	if trig.Unit != "" && rule.After == 0 {
		rule.After = defaultAfter(trig)
	}
	f := templates.Form{}
	if test {
		check := rule
		check.Conditions = append([]automation.Condition(nil), rule.Conditions...)
		check.Actions = append([]automation.Action(nil), rule.Actions...)
		if refs, err := s.Automation.Refs(ctx, currentOrg(ctx).ID); err == nil {
			var fe *auth.FieldError
			if err := check.Validate(refs); errors.As(err, &fe) && fe.Field == "conditions" {
				f.SetError("conditions", fe.Message+" The test treats it as not met.")
			}
		}
	}
	if test && tested == nil {
		tested = []automation.TestResult{}
	}
	s.renderRuleEditor(w, r, http.StatusOK, rule, f, tested)
}

func defaultAfter(t automation.Trigger) int {
	if t.Unit == "minutes" {
		return 15
	}
	return 24
}

// fitRule drops lines that don't apply to the rule's trigger (after it
// changed) and resets operators that don't fit their field.
func fitRule(rule *automation.Rule) {
	fields := automation.FieldsFor(rule.Trigger)
	var conds []automation.Condition
	for _, c := range rule.Conditions {
		for _, f := range fields {
			if f.Key == c.Field {
				ok := false
				for _, o := range f.Ops {
					ok = ok || o.Key == c.Op
				}
				if !ok {
					c.Op = f.Ops[0].Key
				}
				conds = append(conds, c)
			}
		}
	}
	rule.Conditions = conds
	acts := automation.ActionsFor(rule.Trigger)
	for i, a := range rule.Actions {
		ok := false
		for _, at := range acts {
			ok = ok || at.Key == a.Type
		}
		if !ok {
			rule.Actions[i] = automation.Action{Type: acts[0].Key}
		}
	}
	if len(rule.Actions) == 0 {
		rule.Actions = []automation.Action{{Type: acts[0].Key}}
	}
}

func (s *Server) handleRuleSave(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rule := ruleFromForm(r)
	rule.ID = uuid.Nil
	if chi.URLParam(r, "id") != "" {
		cur, ok := s.loadRule(w, r)
		if !ok {
			return
		}
		rule.ID = cur.ID
	}
	err := s.Automation.Save(ctx, currentUser(ctx), &rule)
	var fe *auth.FieldError
	switch {
	case errors.As(err, &fe):
		f := templates.Form{}
		f.SetError(fe.Field, fe.Message)
		f.Error = "Check the rule: " + fe.Message
		s.renderRuleEditor(w, r, http.StatusUnprocessableEntity, rule, f, nil)
		return
	case automation.IsLimit(err):
		f := templates.Form{Error: err.Error()}
		s.renderRuleEditor(w, r, http.StatusUnprocessableEntity, rule, f, nil)
		return
	case errors.Is(err, automation.ErrNotFound):
		s.renderError(w, r, http.StatusNotFound, "Rule not found", "It may have been deleted.")
		return
	case err != nil:
		s.serverError(w, r, err)
		return
	}
	s.flash(ctx, "Rule “"+rule.Name+"” saved.")
	s.redirect(w, r, "/settings/automation")
}

func (s *Server) handleRuleToggle(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rule, ok := s.loadRule(w, r)
	if !ok {
		return
	}
	on := r.PostFormValue("enabled") == "1"
	if err := s.Automation.SetEnabled(ctx, currentUser(ctx), rule.ID, on); err != nil {
		s.serverError(w, r, err)
		return
	}
	if on {
		s.flash(ctx, "“"+rule.Name+"” is on.")
	} else {
		s.flash(ctx, "“"+rule.Name+"” is off.")
	}
	s.redirect(w, r, "/settings/automation")
}

func (s *Server) handleRuleDelete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rule, ok := s.loadRule(w, r)
	if !ok {
		return
	}
	if err := s.Automation.Delete(ctx, currentUser(ctx), rule.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.flash(ctx, "Rule “"+rule.Name+"” deleted.")
	s.redirect(w, r, "/settings/automation")
}

// ---- drawing the editor ---------------------------------------------------------------

func (s *Server) renderRuleEditor(w http.ResponseWriter, r *http.Request, status int, rule automation.Rule, f templates.Form, tested []automation.TestResult) {
	ctx := r.Context()
	refs, err := s.Automation.Refs(ctx, currentOrg(ctx).ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	fitRule(&rule)
	trig, _ := automation.TriggerByKey(rule.Trigger)
	if f.Values == nil {
		f.Values = map[string]string{}
	}
	f.Values["name"] = rule.Name
	if trig.Unit != "" {
		if rule.After == 0 {
			rule.After = defaultAfter(trig)
		}
		f.Values["after"] = strconv.Itoa(rule.After)
	}
	v := templates.RuleEditorView{
		Form: f, Enabled: rule.Enabled, Trigger: rule.Trigger,
		Unit: trig.Unit, MinAfter: trig.MinAfter, MaxAfter: trig.MaxAfter,
		CanAddIf:   len(rule.Conditions) < automation.MaxConditions && len(automation.FieldsFor(rule.Trigger)) > 0,
		CanAddThen: len(rule.Actions) < automation.MaxActions,
		Tested:     tested != nil,
		TestOf:     "conversations",
	}
	if trig.Ticket {
		v.TestOf = "tickets"
	}
	if rule.ID != uuid.Nil {
		v.ID = rule.ID.String()
	}
	for _, t := range automation.Triggers {
		v.Triggers = append(v.Triggers, templates.Option{Value: t.Key, Label: t.Label})
	}
	fields := automation.FieldsFor(rule.Trigger)
	var fieldOpts []templates.Option
	for _, fd := range fields {
		fieldOpts = append(fieldOpts, templates.Option{Value: fd.Key, Label: fd.Label})
	}
	for _, c := range rule.Conditions {
		fd, _ := automation.FieldByKey(c.Field)
		line := templates.RuleLine{Key: c.Field, Keys: fieldOpts, Op: c.Op, Kind: fd.Kind, Value: c.Value}
		for _, o := range fd.Ops {
			line.Ops = append(line.Ops, templates.Option{Value: o.Key, Label: o.Label})
		}
		line.Choices, line.Hint = choices(fd.Kind, true, refs)
		line.Value = fitValue(line)
		v.Conditions = append(v.Conditions, line)
	}
	var actOpts []templates.Option
	for _, at := range automation.ActionsFor(rule.Trigger) {
		actOpts = append(actOpts, templates.Option{Value: at.Key, Label: at.Label})
	}
	for _, a := range rule.Actions {
		var at automation.ActionType
		for _, x := range automation.ActionsFor(rule.Trigger) {
			if x.Key == a.Type {
				at = x
			}
		}
		line := templates.RuleLine{Key: a.Type, Keys: actOpts, Kind: at.Kind, Value: a.Value}
		line.Choices, line.Hint = choices(at.Kind, false, refs)
		line.Value = fitValue(line)
		v.Actions = append(v.Actions, line)
	}
	for _, t := range tested {
		v.Test = append(v.Test, templates.TestRow{Label: t.Label, URL: t.URL, Matches: t.Matches})
	}
	s.render(w, r, status, templates.RuleEditorPage(v))
}

// fitValue clears a value a dropdown doesn't offer (after its field changed).
func fitValue(l templates.RuleLine) string {
	switch l.Kind {
	case automation.KindKeywords, automation.KindLabel, automation.KindText, automation.KindURL:
		return l.Value
	case automation.KindNone:
		return ""
	}
	for _, c := range l.Choices {
		if c.Value == l.Value {
			return l.Value
		}
	}
	return ""
}

func sortedOptions(m map[uuid.UUID]string, prefix string) []templates.Option {
	var out []templates.Option
	for id, name := range m {
		out = append(out, templates.Option{Value: id.String(), Label: prefix + name})
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Label) < strings.ToLower(out[j].Label) })
	return out
}

// choices lists what a value dropdown offers, and a hint when there's nothing
// to choose or what to type.
func choices(kind string, cond bool, refs automation.Refs) ([]templates.Option, string) {
	opt := func(v, l string) templates.Option { return templates.Option{Value: v, Label: l} }
	switch kind {
	case automation.KindChannel:
		return []templates.Option{opt(string(store.ChannelTypeWebchat), "Website chat"), opt(string(store.ChannelTypeWhatsapp), "WhatsApp")}, ""
	case automation.KindHours:
		return []templates.Option{opt("open", "Open"), opt("closed", "Closed (out of hours)")}, ""
	case automation.KindYesNo:
		return []templates.Option{opt("yes", "Yes"), opt("no", "No")}, ""
	case automation.KindNumber:
		return []templates.Option{opt("1", "1"), opt("2", "2"), opt("3", "3"), opt("4", "4"), opt("5", "5")}, ""
	case automation.KindPriority:
		var out []templates.Option
		for _, p := range ticket.Priorities {
			out = append(out, opt(string(p), ticket.PriorityLabel(p)))
		}
		return out, ""
	case automation.KindTeam:
		out := sortedOptions(refs.Teams, "")
		if cond {
			out = append([]templates.Option{opt("none", "General queue (no team)")}, out...)
		}
		return out, "Add a team first, under Teams."
	case automation.KindUser:
		out := sortedOptions(refs.Users, "")
		if cond {
			out = append([]templates.Option{opt("none", "Nobody")}, out...)
		}
		return out, ""
	case automation.KindCategory:
		out := sortedOptions(refs.Categories, "")
		if cond {
			out = append([]templates.Option{opt("none", "No category")}, out...)
		}
		return out, ""
	case automation.KindReply:
		return sortedOptions(refs.Replies, "/"), "Add a saved reply first, under Saved replies."
	case automation.KindWho:
		out := []templates.Option{opt("supervisors", "Supervisors and admins"), opt("assignee", "Whoever has it"), opt("team", "Its team")}
		return append(out, sortedOptions(refs.Users, "")...), ""
	case automation.KindFlow:
		return sortedOptions(refs.Flows, ""), "Make a chat menu first, under Chat menus."
	case automation.KindURL:
		return nil, "https://example.com/minochat-hook"
	case automation.KindKeywords:
		return nil, "refund, pulang duit, bayaran balik"
	case automation.KindLabel:
		return nil, "vip"
	case automation.KindText:
		return nil, "What should the team know?"
	}
	return nil, ""
}
