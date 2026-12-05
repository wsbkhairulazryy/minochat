package server

import (
	"context"
	"regexp"
	"testing"
	"time"
)

var ruleLink = regexp.MustCompile(`href="/settings/automation/([0-9a-f-]{36})"[^>]*>([^<]+)<`)

func ruleIDs(t *testing.T, admin *browser) map[string]string {
	t.Helper()
	ids := map[string]string{}
	for _, m := range ruleLink.FindAllStringSubmatch(admin.get("/settings/automation").body, -1) {
		ids[m[2]] = m[1]
	}
	return ids
}

func (e *env) query(sql string, args ...any) string {
	e.t.Helper()
	var out string
	if err := e.pool.QueryRow(context.Background(), sql, args...).Scan(&out); err != nil {
		e.t.Fatalf("%s: %v", sql, err)
	}
	return out
}

func (e *env) runs(rule string) string {
	return e.query("SELECT count(*)::text FROM automation_runs r JOIN automation_rules a ON a.id = r.rule_id WHERE a.name = $1", rule)
}

func TestAutomation(t *testing.T) {
	e := newEnv(t)
	admin, _ := e.newAdmin()
	alwaysOpen(t, admin)
	ben, benID := e.invite(admin, "Ben Tan", "ben@mino.test", "agent")
	expect(t, admin.post("/settings/teams", "name", "Billing", "description", "Payments and refunds"), 200, "/settings/teams", "")
	billing := teamIDs(t, admin)["Billing"]
	if billing == "" {
		t.Fatal("no Billing team")
	}

	// Admins only.
	expect(t, ben.get("/settings/automation"), 403, "", "")
	expect(t, admin.get("/settings/automation"), 200, "", "No rules yet")

	// The editor checks the rule.
	expect(t, admin.post("/settings/automation", "name", "", "trigger", "message_received", "act_key", "add_label", "act_value", "x"), 422, "", "Give the rule a name")
	expect(t, admin.post("/settings/automation", "name", "No team", "trigger", "message_received", "act_key", "set_team", "act_value", ""), 422, "", "Action 1 (Send to team) needs a value")
	expect(t, admin.post("/settings/automation", "name", "Wrong", "trigger", "message_received",
		"cond_key", "rating", "cond_op", "at_most", "cond_value", "2", "act_key", "add_label", "act_value", "x"), 422, "", "doesn&#39;t apply to this trigger")

	// Redrawing offers what fits the trigger.
	p := admin.post("/settings/automation/editor", "name", "R", "trigger", "rating_received", "do", "add_cond", "act_key", "add_label", "act_value", "")
	if !p.has("The rating (1 to 5)") || p.has(`value="message"`) {
		t.Errorf("rating trigger conditions:\n%s", p.body)
	}
	p = admin.post("/settings/automation/editor", "name", "R", "trigger", "customer_waiting", "act_key", "add_label", "act_value", "")
	if !p.has(`name="after"`) || !p.has(`value="15"`) {
		t.Errorf("timed trigger:\n%s", p.body)
	}

	// Refund questions go to Billing, get a label, and supervisors hear.
	expect(t, admin.post("/settings/automation",
		"name", "Refunds", "enabled", "1", "trigger", "message_received",
		"cond_key", "message", "cond_op", "contains", "cond_value", "Refund,  pulang duit ,",
		"act_key", "set_team", "act_value", billing,
		"act_key", "add_label", "act_value", "Money Back",
		"act_key", "notify", "act_value", "supervisors",
	), 200, "/settings/automation", "Rule “Refunds” saved.")
	p = admin.get("/settings/automation")
	for _, want := range []string{"A customer sends a message", "The customer&#39;s message mentions any of “refund”, “pulang duit”", "Send to team Billing", "Add conversation label “money-back”", "Hasn't run yet"} {
		if !p.has(want) {
			t.Errorf("list is missing %q:\n%s", want, p.body)
		}
	}

	a := e.visitor()
	a.send("Hi, saya nak PULANG DUIT untuk order 55", "name", "Siti Aminah")
	conv := e.latestConversation()
	eventually(t, "the rule ran", func() bool { return e.runs("Refunds") == "1" })
	if got := e.query("SELECT coalesce(t.name, '') FROM conversations c LEFT JOIN teams t ON t.id = c.team_id WHERE c.id = $1", conv); got != "Billing" {
		t.Errorf("team = %q", got)
	}
	if got := e.query("SELECT array_to_string(labels, ',') FROM conversations WHERE id = $1", conv); got != "money-back" {
		t.Errorf("labels = %q", got)
	}
	p = admin.get("/inbox/" + conv + "?view=all")
	if !p.has("Automation (Refunds): sent to the Billing team.") || !p.has("money-back") {
		t.Errorf("conversation after the rule:\n%s", p.body)
	}
	expect(t, admin.get("/notifications"), 200, "", "Automation “Refunds”: a customer sends a message — Siti Aminah")
	p = admin.get("/settings/automation")
	if !p.has("Ran once") || !p.has("Sent to a team · Label “money-back” added · 1 notified") {
		t.Errorf("activity:\n%s", p.body)
	}

	// Once per conversation; other messages don't match.
	a.send("Refund please?")
	b := e.visitor()
	b.send("Hello, what are your hours?", "name", "Lim Wei")
	convB := e.latestConversation()
	time.Sleep(600 * time.Millisecond)
	if e.runs("Refunds") != "1" {
		t.Errorf("runs = %s, want 1", e.runs("Refunds"))
	}

	// Testing on recent conversations changes nothing.
	ids := ruleIDs(t, admin)
	refunds := ids["Refunds"]
	p = admin.post("/settings/automation/editor", "id", refunds, "name", "Refunds", "trigger", "message_received", "do", "test",
		"cond_key", "message", "cond_op", "contains", "cond_value", "refund, pulang duit", "act_key", "add_label", "act_value", "x")
	if !p.has("1 of the 2 latest conversations meet the conditions now") || !p.has("Would run") {
		t.Errorf("test result:\n%s", p.body)
	}

	// Labels by hand, on the conversation and the customer.
	expect(t, admin.post("/inbox/"+convB+"/labels", "conv_labels", "Complaint, complaint, VIP Customer"), 200, "", "Labels saved")
	if got := e.query("SELECT array_to_string(labels, ',') FROM conversations WHERE id = $1", convB); got != "complaint,vip-customer" {
		t.Errorf("labels = %q", got)
	}
	contact := e.query("SELECT contact_id::text FROM conversations WHERE id = $1", conv)
	expect(t, admin.post("/contacts/"+contact, "name", "Siti Aminah", "email", "", "labels", "vip", "back", "/contacts/"+contact), 200, "/contacts/"+contact, "Contact saved")
	if !admin.get("/contacts/" + contact).has(`value="vip"`) {
		t.Error("contact label not shown")
	}

	// A timed rule: customers waiting 10 minutes for a person.
	expect(t, admin.post("/settings/automation",
		"name", "Waiting", "enabled", "1", "trigger", "customer_waiting", "after", "10",
		"cond_key", "contact_label", "cond_op", "has", "cond_value", "VIP",
		"act_key", "add_note", "act_value", "VIP waiting — please pick up.",
		"act_key", "assign", "act_value", benID,
	), 200, "/settings/automation", "saved")
	ctx := context.Background()
	if _, err := e.pool.Exec(ctx, "UPDATE conversations SET waiting_since = $1, assignee_id = NULL WHERE status = 'open'", e.clock.now().Add(-11*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := e.auto.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.auto.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if e.runs("Waiting") != "1" {
		t.Errorf("waiting runs = %s, want 1 (only the VIP)", e.runs("Waiting"))
	}
	if e.assigneeOf(conv) != "Ben Tan" {
		t.Errorf("assignee = %q", e.assigneeOf(conv))
	}
	expect(t, ben.get("/inbox/"+conv+"?view=mine"), 200, "", "Automation (Waiting): VIP waiting — please pick up.")

	// Ticket rules; tickets opened by rules don't set off other rules.
	expect(t, admin.post("/settings/automation",
		"name", "Urgent tickets", "enabled", "1", "trigger", "ticket_created",
		"cond_key", "ticket_priority", "cond_op", "is", "cond_value", "urgent",
		"act_key", "ticket_assign", "act_value", benID,
	), 200, "/settings/automation", "saved")
	expect(t, admin.post("/settings/automation",
		"name", "Urgent words", "enabled", "1", "trigger", "message_received",
		"cond_key", "message", "cond_op", "contains", "cond_value", "urgent",
		"act_key", "create_ticket", "act_value", "urgent",
	), 200, "/settings/automation", "saved")
	c := e.visitor()
	c.send("This is URGENT, my card was charged twice", "name", "Tan Mei")
	eventually(t, "ticket opened by a rule", func() bool { return e.runs("Urgent words") == "1" })
	if got := e.query("SELECT subject || '|' || priority || '|' || coalesce(assignee_id::text, '') FROM tickets ORDER BY number DESC LIMIT 1"); got != "Urgent words — Tan Mei|urgent|" {
		t.Errorf("auto ticket = %q", got)
	}
	expect(t, admin.post("/tickets", "subject", "Charged twice", "priority", "urgent"), 200, "/tickets/1002", "Opened ticket")
	eventually(t, "ticket rule ran", func() bool { return e.runs("Urgent tickets") == "1" })
	if got := e.query("SELECT coalesce(u.name, '') FROM tickets t LEFT JOIN users u ON u.id = t.assignee_id ORDER BY number DESC LIMIT 1"); got != "Ben Tan" {
		t.Errorf("ticket assignee = %q", got)
	}
	time.Sleep(300 * time.Millisecond)
	if e.runs("Urgent tickets") != "1" {
		t.Error("the rule's own ticket set off the ticket rule")
	}

	// Ratings.
	expect(t, admin.post("/settings/automation",
		"name", "Unhappy", "enabled", "1", "trigger", "rating_received",
		"cond_key", "rating", "cond_op", "at_most", "cond_value", "2",
		"act_key", "add_label", "act_value", "unhappy",
	), 200, "/settings/automation", "saved")
	convC := e.latestConversation()
	expect(t, admin.post("/inbox/"+convC+"/messages", "body", "We'll refund the second charge."), 204, "", "")
	expect(t, admin.post("/inbox/"+convC+"/close", "view", "all"), 200, "", "Conversation closed")
	c.send("1")
	eventually(t, "rating rule ran", func() bool { return e.runs("Unhappy") == "1" })
	if got := e.query("SELECT array_to_string(labels, ',') FROM conversations WHERE id = $1", convC); got != "unhappy" {
		t.Errorf("labels after rating = %q", got)
	}

	// Turning off and deleting.
	expect(t, admin.post("/settings/automation/"+refunds+"/toggle", "enabled", "0"), 200, "/settings/automation", "“Refunds” is off.")
	d := e.visitor()
	d.send("refund")
	time.Sleep(600 * time.Millisecond)
	if e.runs("Refunds") != "1" {
		t.Error("a rule that's off ran")
	}
	expect(t, ben.post("/settings/automation/"+refunds+"/delete"), 403, "", "")
	expect(t, admin.post("/settings/automation/"+refunds+"/delete"), 200, "/settings/automation", "Rule “Refunds” deleted.")
	expect(t, admin.get("/settings/automation/"+refunds), 404, "", "Rule not found")
	expect(t, admin.get("/audit"), 200, "", "Created an automation rule")

	// Presets open in the editor.
	p = admin.get("/settings/automation/new?preset=unhappy")
	if !p.has(`value="Unhappy customer"`) || !p.has("The rating (1 to 5)") {
		t.Errorf("preset:\n%s", p.body)
	}
}
