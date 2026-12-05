package server

import (
	"html"
	"regexp"
	"strings"
	"testing"

	"github.com/wsbkhairulazryy/minochat/internal/flow"
)

// flowFields turns a flow into the editor's form fields.
func flowFields(f flow.Flow, extra ...string) []string {
	out := []string{"name", f.Name, "trigger", f.Trigger, "channel", f.Channel, "keywords", strings.Join(f.Keywords, ", ")}
	if f.Enabled {
		out = append(out, "enabled", "1")
	}
	for _, s := range f.Steps {
		out = append(out, "step_id", s.ID, "step_kind", s.Kind, "step_text", s.Text, "step_save", s.Save,
			"step_check", s.Check, "step_next", s.Next, "step_team", s.Team)
		for _, o := range s.Options {
			out = append(out, "opt_step", s.ID, "opt_label", o.Label, "opt_next", o.Next)
		}
	}
	return append(out, extra...)
}

var hiddenValue = func(name string) *regexp.Regexp {
	return regexp.MustCompile(`name="` + name + `" value="([^"]*)"`)
}

func TestChatFlows(t *testing.T) {
	e := newEnv(t)
	admin, _ := e.newAdmin()
	alwaysOpen(t, admin)
	ben, _ := e.invite(admin, "Ben Tan", "ben@mino.test", "agent")
	expect(t, admin.post("/settings/teams", "name", "Orders", "description", "Order status and delivery"), 200, "/settings/teams", "")
	orders := teamIDs(t, admin)["Orders"]

	expect(t, ben.get("/settings/flows"), 403, "", "")
	expect(t, admin.get("/settings/flows"), 200, "", "No chat menus yet")
	expect(t, admin.get("/settings/flows/new?template=main"), 200, "", "Check my order")

	menu := flow.MainMenu()
	menu.Steps[2].Team = orders

	// The editor checks the menu and redraws as it changes.
	bad := menu
	bad.Steps = append([]flow.Step(nil), menu.Steps...)
	bad.Steps[0] = flow.Step{ID: "s1", Kind: flow.KindMenu, Text: "Hi", Options: []flow.Option{{Label: "Only one", Next: "s2"}}}
	expect(t, admin.post("/settings/flows", flowFields(bad)...), 422, "", "Step 1: give from 2 to 10 choices.")
	p := admin.post("/settings/flows/editor", flowFields(menu, "do", "add_step")...)
	if strings.Count(p.body, `name="step_id"`) != 7 {
		t.Errorf("add step: %d steps", strings.Count(p.body, `name="step_id"`))
	}

	// Try it, without saving.
	p = admin.post("/settings/flows/editor", flowFields(menu, "do", "preview_start")...)
	if !p.has("Hi Siti! How can we help you today?") || !p.has("Talk to a person") {
		t.Fatalf("preview start:\n%s", p.body)
	}
	state := html.UnescapeString(hiddenValue("preview_state").FindStringSubmatch(p.body)[1])
	log := html.UnescapeString(hiddenValue("preview_log").FindStringSubmatch(p.body)[1])
	p = admin.post("/settings/flows/editor", flowFields(menu, "do", "preview_reply", "preview_input", "1", "preview_state", state, "preview_log", log)...)
	if !p.has("What&#39;s your order number?") {
		t.Fatalf("preview reply:\n%s", p.body)
	}
	state = html.UnescapeString(hiddenValue("preview_state").FindStringSubmatch(p.body)[1])
	log = html.UnescapeString(hiddenValue("preview_log").FindStringSubmatch(p.body)[1])
	p = admin.post("/settings/flows/editor", flowFields(menu, "do", "preview_reply", "preview_input", "8812", "preview_state", state, "preview_log", log)...)
	if !p.has("Passed to the Orders team, with: Topic: Check my order · Order number: 8812.") {
		t.Fatalf("preview end:\n%s", p.body)
	}

	expect(t, admin.post("/settings/flows", flowFields(menu)...), 200, "/settings/flows", "Chat menu “Main menu” saved.")
	expect(t, admin.get("/settings/flows"), 200, "", "Starts on every new conversation and when a customer sends “menu” · 6 steps")

	// A website visitor goes through it and reaches the Orders team.
	a := e.visitor()
	a.send("Hello", "name", "Siti Aminah")
	th := a.thread()
	if !strings.Contains(th, "Hi Siti! How can we help you today?") || !strings.Contains(th, `name="body" value="Check my order"`) {
		t.Fatalf("menu in the widget:\n%s", th)
	}
	conv := e.latestConversation()
	if p := admin.get("/inbox?view=all"); !p.has("Chat menu") {
		t.Error("inbox doesn't say a chat menu is answering")
	}
	a.send("1")
	a.send("not sure")
	if th := a.thread(); !strings.Contains(th, "doesn&#39;t look like a number") {
		t.Errorf("wrong answer:\n%s", th)
	}
	a.send("8812")
	if th := a.thread(); !strings.Contains(th, "Thank you! Our team will check your order") || strings.Contains(th, `value="Check my order"`) {
		t.Errorf("after the menu:\n%s", th)
	}
	if got := e.query("SELECT coalesce(t.name, '') || '|' || c.bot_active::text || '|' || (c.flow_id IS NULL)::text || '|' || c.handoff_reason FROM conversations c LEFT JOIN teams t ON t.id = c.team_id WHERE c.id = $1", conv); got != "Orders|false|true|flow" {
		t.Errorf("after handover: %s", got)
	}
	p = admin.get("/inbox/" + conv + "?view=all")
	if !p.has("Chat menu “Main menu” passed the customer to the team.") || !p.has("Topic: Check my order · Order number: 8812") || !p.has("Choices: 1. Check my order") {
		t.Errorf("conversation:\n%s", p.body)
	}

	// Another finishes on their own; "menu" starts it again.
	b := e.visitor()
	b.send("hi")
	b.send("Something else")
	convB := e.latestConversation()
	if got := e.query("SELECT bot_active::text || '|' || (waiting_since IS NULL)::text FROM conversations WHERE id = $1", convB); got != "false|true" {
		t.Errorf("after finishing: %s", got)
	}
	b.send("Menu")
	if th := b.thread(); strings.Count(th, "Apa yang boleh kami bantu?") != 2 {
		t.Errorf("menu keyword:\n%s", th)
	}
	expect(t, admin.get("/settings/flows"), 200, "", "Started 3 · finished 1 · passed to the team 1")

	// Once an agent has the customer, "menu" doesn't take them away.
	expect(t, admin.post("/inbox/"+conv+"/messages", "body", "Hi Siti, checking now."), 204, "", "")
	before := strings.Count(a.thread(), "Apa yang boleh kami bantu?")
	a.send("menu")
	if strings.Count(a.thread(), "Apa yang boleh kami bantu?") != before {
		t.Error("the menu restarted on an agent's conversation")
	}

	// WhatsApp gets buttons (or a list) and answers by tapping.
	e.connectSimulator(admin)
	customerSends(t, admin, "60123000111", "Ali", "Hello", "text")
	eventually(t, "menu on WhatsApp", func() bool {
		return strings.Contains(phone(admin, "60123000111"), `value="Talk to a person"`)
	})
	customerSends(t, admin, "60123000111", "Ali", "Talk to a person", "choice")
	eventually(t, "handed over on WhatsApp", func() bool {
		return strings.Contains(phone(admin, "60123000111"), "pass you to our team")
	})

	// Turning off, deleting.
	id := regexp.MustCompile(`href="/settings/flows/([0-9a-f-]{36})"`).FindStringSubmatch(admin.get("/settings/flows").body)[1]
	expect(t, admin.post("/settings/flows/"+id+"/toggle", "enabled", "0"), 200, "/settings/flows", "“Main menu” is off.")
	c := e.visitor()
	c.send("Hello")
	if strings.Contains(c.thread(), "Apa yang boleh kami bantu?") {
		t.Error("a menu that's off ran")
	}
	expect(t, admin.post("/settings/flows/"+id+"/delete"), 200, "/settings/flows", "deleted")
	expect(t, admin.get("/audit"), 200, "", "Created a chat menu")
}
