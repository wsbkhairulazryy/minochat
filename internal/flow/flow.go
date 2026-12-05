// Package flow is the guided chat menu: steps that show messages, offer
// choices, ask questions and then hand the customer to a team, the AI
// assistant, or finish. Advance is a pure function, so the live chat and the
// editor's preview run exactly the same logic.
package flow

import (
	"fmt"
	"net/mail"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/wsbkhairulazryy/minochat/internal/auth"
)

// Step kinds.
const (
	KindMessage  = "message"  // say something, then go on
	KindMenu     = "menu"     // offer choices and wait
	KindQuestion = "question" // ask and wait for an answer
	KindHandover = "handover" // pass to a person (optionally a team)
	KindFinish   = "finish"   // done; the AI assistant or the queue carries on as usual
)

// Kinds in the order the editor offers them.
var Kinds = []struct{ Key, Label string }{
	{KindMenu, "Offer choices"},
	{KindQuestion, "Ask a question"},
	{KindMessage, "Send a message"},
	{KindHandover, "Pass to a person"},
	{KindFinish, "Finish"},
}

// Answer checks for questions.
var Checks = []struct{ Key, Label string }{
	{"text", "Any text"},
	{"number", "A number (like an order number)"},
	{"email", "An email address"},
	{"phone", "A phone number"},
}

// Triggers.
const (
	TriggerNew     = "new"
	TriggerKeyword = "keyword"
)

// Limits.
const (
	MaxSteps    = 30
	MaxOptions  = 10
	MaxLabelLen = 24 // WhatsApp list rows allow 24 characters
	MaxTries    = 3  // wrong answers before a person takes over
	MaxFlows    = 20
)

// Option is one choice of a menu.
type Option struct {
	Label string `json:"label"`
	Next  string `json:"next"` // step id
}

// Step is one step.
type Step struct {
	ID      string   `json:"id"`
	Kind    string   `json:"kind"`
	Text    string   `json:"text"`
	Options []Option `json:"options,omitempty"`
	Save    string   `json:"save,omitempty"`  // question: what the answer is called ("Order number")
	Check   string   `json:"check,omitempty"` // question: text, number, email, phone
	Next    string   `json:"next,omitempty"`  // message, question: "" means the following step
	Team    string   `json:"team,omitempty"`  // handover: team id, or "" for the usual routing
}

// Flow is a chat menu.
type Flow struct {
	ID       uuid.UUID
	Name     string
	Enabled  bool
	Trigger  string
	Keywords []string
	Channel  string // "", webchat or whatsapp
	Steps    []Step
}

// Answer is something the customer chose or typed.
type Answer struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// State is where a customer is in the flow.
type State struct {
	Step    string   `json:"step"`
	Answers []Answer `json:"answers"`
	Tries   int      `json:"tries"`
}

// Out is a message to send.
type Out struct {
	Text    string
	Options []string
}

// Outcomes.
const (
	Waiting  = ""         // waiting for the customer's answer
	Handover = "handover" // pass to a person
	Finished = "finish"   // done
)

// Result is what Advance decided.
type Result struct {
	State   State
	Out     []Out
	Outcome string
	Team    string // for Handover: the team id, or ""
	// Reason for a handover that wasn't a step ("couldn't understand").
	Reason string
}

// Vars fill {name} and {company} in step texts.
type Vars struct {
	Name    string
	Company string
}

func (v Vars) fill(s string) string {
	first := ""
	if f := strings.Fields(v.Name); len(f) > 0 {
		first = f[0]
	}
	if first == "" {
		s = strings.NewReplacer(" {name},", ",", " {name}!", "!", " {name}.", ".", " {name}", "").Replace(s)
	}
	return strings.NewReplacer("{name}", first, "{company}", v.Company).Replace(s)
}

func (f Flow) index(id string) int {
	for i, s := range f.Steps {
		if s.ID == id {
			return i
		}
	}
	return -1
}

// following is the step after i, or "" at the end.
func (f Flow) following(i int) string {
	if i+1 < len(f.Steps) {
		return f.Steps[i+1].ID
	}
	return ""
}

// Start begins the flow.
func (f Flow) Start(v Vars) Result {
	if len(f.Steps) == 0 {
		return Result{Outcome: Finished}
	}
	return f.run(State{}, f.Steps[0].ID, v, nil)
}

// Advance takes the customer's reply to the step they're on.
func (f Flow) Advance(st State, input string, v Vars) Result {
	i := f.index(st.Step)
	if i < 0 {
		return Result{State: st, Outcome: Finished}
	}
	cur := f.Steps[i]
	input = strings.TrimSpace(input)
	switch cur.Kind {
	case KindMenu:
		n := matchOption(cur.Options, input)
		if n < 0 {
			return f.retry(st, v, cur, fmt.Sprintf("Please choose one of the options (reply with a number from 1 to %d).\nSila pilih salah satu pilihan (balas dengan nombor 1 hingga %d).", len(cur.Options), len(cur.Options)))
		}
		name := cur.Save
		if name == "" {
			name = "Chose"
		}
		st.Answers = append(st.Answers, Answer{Name: name, Value: cur.Options[n].Label})
		st.Tries = 0
		return f.run(st, cur.Options[n].Next, v, nil)
	case KindQuestion:
		value, msg := check(cur.Check, input)
		if msg != "" {
			return f.retry(st, v, cur, msg)
		}
		st.Answers = append(st.Answers, Answer{Name: cur.Save, Value: value})
		st.Tries = 0
		next := cur.Next
		if next == "" {
			next = f.following(i)
		}
		return f.run(st, next, v, nil)
	}
	return Result{State: st, Outcome: Finished}
}

// retry asks again, or hands over after too many wrong answers.
func (f Flow) retry(st State, v Vars, cur Step, msg string) Result {
	st.Tries++
	if st.Tries >= MaxTries {
		return Result{State: st, Outcome: Handover, Reason: "the customer's answers didn't fit the chat menu",
			Out: []Out{{Text: "Let me pass you to our team. Someone will reply here.\nSaya akan sambungkan anda kepada pasukan kami."}}}
	}
	out := Out{Text: msg}
	if cur.Kind == KindMenu {
		out.Text = msg + "\n\n" + v.fill(cur.Text)
		out.Options = labels(cur.Options)
	}
	return Result{State: st, Outcome: Waiting, Out: []Out{out}}
}

// run goes through steps from id until one waits or the flow ends.
func (f Flow) run(st State, id string, v Vars, out []Out) Result {
	for guard := 0; guard < MaxSteps+1; guard++ {
		i := f.index(id)
		if i < 0 {
			return Result{State: st, Out: out, Outcome: Finished}
		}
		s := f.Steps[i]
		st.Step = s.ID
		text := strings.TrimSpace(v.fill(s.Text))
		switch s.Kind {
		case KindMessage:
			out = append(out, Out{Text: text})
			id = s.Next
			if id == "" {
				id = f.following(i)
			}
		case KindMenu:
			return Result{State: st, Out: append(out, Out{Text: text, Options: labels(s.Options)}), Outcome: Waiting}
		case KindQuestion:
			return Result{State: st, Out: append(out, Out{Text: text}), Outcome: Waiting}
		case KindHandover:
			if text != "" {
				out = append(out, Out{Text: text})
			}
			return Result{State: st, Out: out, Outcome: Handover, Team: s.Team}
		default:
			if text != "" {
				out = append(out, Out{Text: text})
			}
			return Result{State: st, Out: out, Outcome: Finished}
		}
	}
	return Result{State: st, Out: out, Outcome: Finished}
}

func labels(opts []Option) []string {
	out := make([]string, len(opts))
	for i, o := range opts {
		out[i] = o.Label
	}
	return out
}

// matchOption accepts "2", "2.", "2)" or the option's words (any case).
func matchOption(opts []Option, input string) int {
	s := strings.TrimRight(strings.TrimSpace(input), ".)")
	if n, err := strconv.Atoi(s); err == nil && n >= 1 && n <= len(opts) {
		return n - 1
	}
	low := strings.ToLower(strings.Join(strings.Fields(input), " "))
	for i, o := range opts {
		if strings.ToLower(o.Label) == low {
			return i
		}
	}
	return -1
}

var phoneJunk = strings.NewReplacer(" ", "", "-", "", "(", "", ")", "", ".", "")
var numberRe = regexp.MustCompile(`^#?[0-9][0-9 \-/]{0,39}$`)

// check validates an answer; msg says what's wrong (in English and Malay).
func check(kind, input string) (value, msg string) {
	if input == "" || utf8.RuneCountInString(input) > 500 {
		return "", "Please type your answer.\nSila taip jawapan anda."
	}
	switch kind {
	case "number":
		if !numberRe.MatchString(input) {
			return "", "That doesn't look like a number. Please type just the number.\nItu bukan nombor. Sila taip nombornya sahaja."
		}
	case "email":
		a, err := mail.ParseAddress(input)
		if err != nil || !strings.Contains(a.Address, ".") || a.Address != input {
			return "", "That doesn't look like an email address. Please check it.\nItu bukan alamat emel yang sah. Sila semak."
		}
	case "phone":
		p := phoneJunk.Replace(input)
		p = strings.TrimPrefix(p, "+")
		if _, err := strconv.ParseUint(p, 10, 64); err != nil || len(p) < 7 || len(p) > 15 {
			return "", "That doesn't look like a phone number. Please include the area or country code.\nItu bukan nombor telefon yang sah."
		}
	}
	return input, ""
}

// ---- checking a flow ---------------------------------------------------------------

// NormalizeKeyword makes "  MENU " into "menu".
func NormalizeKeyword(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), " ")) }

// MatchesKeyword reports whether a customer message is one of the flow's keywords.
func (f Flow) MatchesKeyword(body string) bool {
	b := NormalizeKeyword(body)
	for _, k := range f.Keywords {
		if k == b {
			return true
		}
	}
	return false
}

// ForChannel reports whether the flow runs on a channel.
func (f Flow) ForChannel(ch string) bool { return f.Channel == "" || f.Channel == ch }

func fieldErr(field, msg string) error { return &auth.FieldError{Field: field, Message: msg} }

// Validate checks the flow and tidies it. teams are the company's team ids.
func (f *Flow) Validate(teams map[uuid.UUID]string) error {
	f.Name = strings.Join(strings.Fields(f.Name), " ")
	if f.Name == "" || utf8.RuneCountInString(f.Name) > 60 {
		return fieldErr("name", "Give the menu a name of up to 60 characters.")
	}
	if f.Trigger != TriggerNew && f.Trigger != TriggerKeyword {
		return fieldErr("trigger", "Choose when the menu starts.")
	}
	var kw []string
	seenKW := map[string]bool{}
	for _, k := range f.Keywords {
		for _, part := range strings.Split(k, ",") {
			if part = NormalizeKeyword(part); part != "" && !seenKW[part] {
				seenKW[part] = true
				kw = append(kw, part)
			}
		}
	}
	if len(kw) > 10 || (f.Trigger == TriggerKeyword && len(kw) == 0) {
		return fieldErr("keywords", "Give from 1 to 10 words that start the menu, like menu or help.")
	}
	for _, k := range kw {
		if utf8.RuneCountInString(k) > 30 {
			return fieldErr("keywords", "Keep each word to 30 characters.")
		}
	}
	f.Keywords = kw
	if f.Channel != "" && f.Channel != "webchat" && f.Channel != "whatsapp" {
		return fieldErr("channel", "Choose a channel.")
	}
	if len(f.Steps) == 0 {
		return fieldErr("steps", "Add at least one step.")
	}
	if len(f.Steps) > MaxSteps {
		return fieldErr("steps", fmt.Sprintf("Use at most %d steps.", MaxSteps))
	}
	ids := map[string]bool{}
	for _, s := range f.Steps {
		ids[s.ID] = true
	}
	stepErr := func(i int, msg string) error { return fieldErr("steps", fmt.Sprintf("Step %d: %s", i+1, msg)) }
	for i := range f.Steps {
		s := &f.Steps[i]
		s.Text = strings.TrimSpace(s.Text)
		if utf8.RuneCountInString(s.Text) > 1000 {
			return stepErr(i, "use at most 1000 characters.")
		}
		nextOK := func(n string) bool { return n == "" || ids[n] }
		switch s.Kind {
		case KindMessage:
			if s.Text == "" {
				return stepErr(i, "write the message.")
			}
			if !nextOK(s.Next) {
				return stepErr(i, "choose what comes next.")
			}
			s.Options, s.Save, s.Check, s.Team = nil, "", "", ""
		case KindMenu:
			if s.Text == "" {
				return stepErr(i, "write the question above the choices.")
			}
			var opts []Option
			seen := map[string]bool{}
			for _, o := range s.Options {
				o.Label = strings.Join(strings.Fields(o.Label), " ")
				if o.Label == "" {
					continue
				}
				if utf8.RuneCountInString(o.Label) > MaxLabelLen {
					return stepErr(i, fmt.Sprintf("keep each choice to %d characters (WhatsApp's limit): “%s”.", MaxLabelLen, o.Label))
				}
				if seen[strings.ToLower(o.Label)] {
					return stepErr(i, "two choices have the same words.")
				}
				seen[strings.ToLower(o.Label)] = true
				if !ids[o.Next] {
					return stepErr(i, "choose where “"+o.Label+"” leads.")
				}
				opts = append(opts, o)
			}
			if len(opts) < 2 || len(opts) > MaxOptions {
				return stepErr(i, fmt.Sprintf("give from 2 to %d choices.", MaxOptions))
			}
			s.Options = opts
			s.Save = strings.TrimSpace(s.Save)
			s.Check, s.Next, s.Team = "", "", ""
		case KindQuestion:
			if s.Text == "" {
				return stepErr(i, "write the question.")
			}
			s.Save = strings.Join(strings.Fields(s.Save), " ")
			if s.Save == "" || utf8.RuneCountInString(s.Save) > 40 {
				return stepErr(i, "name the answer, like Order number (up to 40 characters).")
			}
			ok := false
			for _, c := range Checks {
				ok = ok || c.Key == s.Check
			}
			if !ok {
				s.Check = "text"
			}
			if !nextOK(s.Next) {
				return stepErr(i, "choose what comes next.")
			}
			s.Options, s.Team = nil, ""
		case KindHandover:
			if s.Team != "" {
				id, err := uuid.Parse(s.Team)
				if _, ok := teams[id]; err != nil || !ok {
					return stepErr(i, "choose a team.")
				}
			}
			s.Options, s.Save, s.Check, s.Next = nil, "", "", ""
		case KindFinish:
			s.Options, s.Save, s.Check, s.Next, s.Team = nil, "", "", "", ""
		default:
			return stepErr(i, "choose what the step does.")
		}
	}
	// Messages that lead to each other in a circle would never stop.
	for i, s := range f.Steps {
		seen := map[string]bool{}
		cur, j := s, i
		for cur.Kind == KindMessage {
			if seen[cur.ID] {
				return stepErr(i, "these messages lead back to each other without waiting for the customer.")
			}
			seen[cur.ID] = true
			next := cur.Next
			if next == "" {
				next = f.following(j)
			}
			j = f.index(next)
			if j < 0 {
				break
			}
			cur = f.Steps[j]
		}
	}
	return nil
}

// NewStepID returns an id not used yet ("s7").
func (f Flow) NewStepID() string {
	for n := len(f.Steps) + 1; ; n++ {
		id := "s" + strconv.Itoa(n)
		if f.index(id) < 0 {
			return id
		}
	}
}

// Summary is "4 steps · starts on every new conversation".
func (f Flow) Summary() string {
	when := "Starts on every new conversation"
	if f.Trigger == TriggerKeyword {
		when = "Starts when a customer sends “" + strings.Join(f.Keywords, "”, “") + "”"
	} else if len(f.Keywords) > 0 {
		when += " and when a customer sends “" + strings.Join(f.Keywords, "”, “") + "”"
	}
	switch f.Channel {
	case "webchat":
		when += " on website chat"
	case "whatsapp":
		when += " on WhatsApp"
	}
	n := len(f.Steps)
	steps := "1 step"
	if n != 1 {
		steps = strconv.Itoa(n) + " steps"
	}
	return when + " · " + steps
}

// MainMenu is a ready-made menu to start from.
func MainMenu() Flow {
	return Flow{
		Name: "Main menu", Enabled: true, Trigger: TriggerNew, Keywords: []string{"menu"},
		Steps: []Step{
			{ID: "s1", Kind: KindMenu, Text: "Hi {name}! How can we help you today?\nApa yang boleh kami bantu?", Save: "Topic", Options: []Option{
				{Label: "Check my order", Next: "s2"},
				{Label: "Warranty", Next: "s4"},
				{Label: "Talk to a person", Next: "s5"},
				{Label: "Something else", Next: "s6"},
			}},
			{ID: "s2", Kind: KindQuestion, Text: "What's your order number?\nApakah nombor pesanan anda?", Save: "Order number", Check: "number"},
			{ID: "s3", Kind: KindHandover, Text: "Thank you! Our team will check your order and reply here.\nTerima kasih! Pasukan kami akan menyemak pesanan anda dan membalas di sini."},
			{ID: "s4", Kind: KindFinish, Text: "Our products come with a 12-month warranty. Ask me anything about it, or send menu to see the options again."},
			{ID: "s5", Kind: KindHandover, Text: "Sure, I'll pass you to our team. Someone will reply here soon."},
			{ID: "s6", Kind: KindFinish, Text: "Sure, ask away. Send menu any time to see the options again."},
		},
	}
}
