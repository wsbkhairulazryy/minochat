package server

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"
)

// online opens the person's live-update stream, which is what makes them
// count as online for automatic assignment, until the test ends.
func (e *env) online(b *browser) {
	e.t.Helper()
	res, _ := openStream(e.t, b.client, e.url+"/live", nil)
	if res.StatusCode != 200 {
		e.t.Fatalf("/live: %d", res.StatusCode)
	}
}

// assigneeOf returns the name of whoever has the conversation, or "".
func (e *env) assigneeOf(convID string) string {
	var name string
	_ = e.pool.QueryRow(context.Background(),
		"SELECT coalesce(u.name, '') FROM conversations c LEFT JOIN users u ON u.id = c.assignee_id WHERE c.id = $1", convID).Scan(&name)
	return name
}

// latestConversation is the newest conversation's id.
func (e *env) latestConversation() string {
	var id string
	if err := e.pool.QueryRow(context.Background(), "SELECT id::text FROM conversations ORDER BY created_at DESC LIMIT 1").Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	return id
}

var teamLink = regexp.MustCompile(`href="/settings/teams/([0-9a-f-]{36})"[^>]*>([^<]+)<`)

func teamIDs(t *testing.T, admin *browser) map[string]string {
	t.Helper()
	ids := map[string]string{}
	for _, m := range teamLink.FindAllStringSubmatch(admin.get("/settings/teams").body, -1) {
		ids[m[2]] = m[1]
	}
	return ids
}

func TestTeamsRoutingAndAutoAssign(t *testing.T) {
	e := newEnv(t)
	admin, _ := e.newAdmin()
	alwaysOpen(t, admin)
	fake := newFakeGemini(t)
	e.connectGemini(admin, fake)
	ben, benID := e.invite(admin, "Ben Tan", "ben@mino.test", "agent")
	chen, chenID := e.invite(admin, "Chen Li", "chen@mino.test", "agent")

	// Teams need a name and a description the assistant can route by.
	expect(t, admin.post("/settings/teams", "name", "Billing", "description", "short"), 422, "", "Describe what customers ask this team about")
	expect(t, admin.post("/settings/teams", "name", "Billing", "description", "Payments, invoices, refunds and failed card payments", "members", benID),
		200, "/settings/teams", "Saved the Billing team")
	expect(t, admin.post("/settings/teams", "name", "Billing", "description", "Something else entirely here"), 422, "", "already a team with that name")
	expect(t, admin.post("/settings/teams", "name", "Technical support", "description", "Wifi setup, connection faults and pairing the app", "members", chenID),
		200, "/settings/teams", "Technical support")
	expect(t, ben.get("/settings/teams"), 403, "", "")
	teams := teamIDs(t, admin)
	if teams["Billing"] == "" || teams["Technical support"] == "" {
		t.Fatalf("teams: %v", teams)
	}

	// Nobody is online yet: a billing question is routed to Billing and waits.
	e.online(ben)
	e.online(chen)
	v1 := e.visitor()
	v1.send("Hi, my card payment failed and I need a refund")
	eventually(t, "routed to Billing and given to Ben", func() bool {
		return e.assigneeOf(e.latestConversation()) == "Ben Tan"
	})
	billingConv := e.latestConversation()
	th := admin.get("/inbox/" + billingConv + "/thread")
	if !th.has("Sent to the Billing team.") || !th.has("Assigned to Ben Tan automatically.") {
		t.Errorf("notes after routing:\n%s", th.body)
	}
	if strings.Contains(v1.thread(), "Billing") {
		t.Error("the customer can see routing notes")
	}
	expect(t, ben.get("/inbox?view=mine"), 200, "", "Billing")
	expect(t, admin.get("/inbox?view=team:"+teams["Billing"]), 200, "", "card payment failed")
	if admin.get("/inbox?view=team:" + teams["Technical support"]).has("card payment failed") {
		t.Error("team view shows another team's conversation")
	}

	v2 := e.visitor()
	v2.send("The wifi setup keeps failing on my plug")
	eventually(t, "routed to Technical support and given to Chen", func() bool {
		return e.assigneeOf(e.latestConversation()) == "Chen Li"
	})

	// A greeting alone isn't routed to a team; someone free can still take it.
	expect(t, chen.post("/account/availability", "available", "0"), 200, "", "You&#39;re away")
	expect(t, ben.post("/account/availability", "available", "0"), 200, "", "You&#39;re away")
	v3 := e.visitor()
	v3.send("Hello")
	greet := ""
	eventually(t, "greeting stored", func() bool {
		greet = e.latestConversation()
		return admin.get("/inbox/" + greet + "/thread").has("Hello")
	})
	eventually(t, "greeting classified", func() bool {
		var summary string
		_ = e.pool.QueryRow(context.Background(), "SELECT summary FROM conversations WHERE id = $1", greet).Scan(&summary)
		return summary != ""
	})
	if e.assigneeOf(greet) != "" {
		t.Error("an away agent was given a conversation")
	}
	// The next message makes the topic clear.
	v3.send("My card was charged twice, can I get a refund?")
	eventually(t, "routed after the second message", func() bool {
		return admin.get("/inbox/" + greet + "/thread").has("Sent to the Billing team.")
	})

	// Limits: with at most one open conversation each, Ben (available again)
	// gets the waiting one only after closing his first.
	expect(t, admin.post("/settings/routing", "auto_assign", "1", "max_chats", "0"), 422, "", "from 1 to 50")
	expect(t, admin.post("/settings/routing", "auto_assign", "1", "max_chats", "1"), 200, "/settings/teams", "Automatic assignment saved")
	expect(t, ben.post("/account/availability", "available", "1"), 200, "", "You&#39;re available")
	time.Sleep(400 * time.Millisecond)
	if e.assigneeOf(greet) != "" {
		t.Error("assigned beyond the limit")
	}
	expect(t, ben.post("/inbox/"+billingConv+"/close", "view", "mine"), 200, "", "Conversation closed")
	eventually(t, "the waiting conversation goes to Ben", func() bool { return e.assigneeOf(greet) == "Ben Tan" })

	// Moving to another team leaves a note; the list shows the team.
	expect(t, admin.post("/inbox/"+greet+"/assign", "view", "all", "team", teams["Technical support"], "assignee", benID), 200, "", "")
	expect(t, admin.get("/inbox/"+greet+"/thread"), 200, "", "Moved this conversation to the Technical support team.")
	expect(t, admin.get("/inbox?view=all"), 200, "", "Technical support")

	// The team page shows who's taking conversations.
	p := admin.get("/settings/teams")
	if !p.has("Ben Tan") || !p.has("Available") || !p.has("Away") {
		t.Errorf("agents on the teams page:\n%s", p.body)
	}

	// Deleting a team moves its conversations to the general queue.
	expect(t, admin.post("/settings/teams/"+teams["Technical support"]+"/delete"), 200, "/settings/teams", "general queue")
	if !admin.get("/inbox?view=team:none").has("charged twice") {
		t.Error("conversation not in the general queue after deleting its team")
	}
	expect(t, admin.get("/audit"), 200, "", "Deleted a team")

	// With automatic assignment off, nothing is handed out.
	expect(t, admin.post("/settings/routing", "max_chats", "5"), 200, "/settings/teams", "")
	v4 := e.visitor()
	v4.send("Another refund question please")
	time.Sleep(500 * time.Millisecond)
	if e.assigneeOf(e.latestConversation()) != "" {
		t.Error("assigned with automatic assignment off")
	}
}

func TestAgentTools(t *testing.T) {
	e := newEnv(t)
	admin, _ := e.newAdmin()
	alwaysOpen(t, admin)
	fake := newFakeGemini(t)
	e.connectGemini(admin, fake)
	e.addFAQ(admin, "How long does delivery take?", "Delivery takes 1 to 3 working days in Peninsular Malaysia.")
	e.waitIndexed(admin)
	ben, _ := e.invite(admin, "Ben Tan", "ben@mino.test", "agent")

	v := e.visitor()
	v.send("How long is delivery to Shah Alam?", "name", "Siti Aminah")
	id := firstConversation(t, admin, "unassigned")

	// Notes stay inside the team and don't count as a reply.
	expect(t, ben.post("/inbox/"+id+"/messages", "mode", "note", "body", "Checking with the warehouse"), 204, "", "")
	th := admin.get("/inbox/" + id + "/thread")
	if !th.has("Checking with the warehouse") || !th.has("the customer can't see this") {
		t.Errorf("note in the thread:\n%s", th.body)
	}
	if strings.Contains(v.thread(), "warehouse") {
		t.Error("the customer can see a note")
	}
	if !admin.get("/inbox?view=unassigned").has("Siti Aminah") {
		t.Error("a note took the conversation out of Unassigned")
	}

	// Saved replies: supervisors and admins manage them; everyone uses them.
	expect(t, admin.post("/replies", "shortcut", "Bad Shortcut!", "body", "x"), 422, "", "lowercase letters")
	expect(t, admin.post("/replies", "shortcut", "/hours", "body", "Hi {name}, we're open 10am to 5pm. – {agent}, {company}"), 200, "/replies", "Saved /hours")
	expect(t, admin.post("/replies", "shortcut", "hours", "body", "again"), 422, "", "already uses that shortcut")
	expect(t, ben.post("/replies", "shortcut", "mine", "body", "x"), 403, "", "")
	expect(t, ben.get("/replies"), 200, "", "/hours")
	pick := ben.get("/inbox/" + id + "/replies?q=hou")
	if !pick.has("Hi Siti, we&#39;re open 10am to 5pm. – Ben, Mino.AI") {
		t.Errorf("picker:\n%s", pick.body)
	}
	if ben.get("/inbox/" + id + "/replies?q=zzz").has("data-insert") {
		t.Error("search didn't filter")
	}
	anon := e.visitor()
	anon.send("hello")
	anonID := e.latestConversation()
	if p := ben.get("/inbox/" + anonID + "/replies"); !p.has("Hi, we&#39;re open") {
		t.Errorf("reply for an unnamed visitor:\n%s", p.body)
	}

	// Suggested replies come from the knowledge base and land in the box.
	p := ben.post("/inbox/"+id+"/suggest", "body", "")
	if !p.has(`id="reply"`) || !p.has("Draft: Delivery takes 1 to 3 working days") || !p.has("based on: How long does delivery take?") {
		t.Errorf("suggestion:\n%s", p.body)
	}
	// Summaries are kept on the conversation.
	p = ben.post("/inbox/" + id + "/summary")
	if !p.has("The customer asked: How long is delivery to Shah Alam?") {
		t.Errorf("summary:\n%s", p.body)
	}
	expect(t, admin.get("/inbox/"+id), 200, "", "The customer asked: How long is delivery to Shah Alam?")

	// When Gemini is down, agents get a clear message instead of an error page.
	fake.down.Store(true)
	p = ben.post("/inbox/"+id+"/suggest", "body", "")
	if p.status != 200 || !p.has("Couldn&#39;t write a draft") {
		t.Errorf("suggest while Gemini is down: %d\n%s", p.status, p.body)
	}
	fake.down.Store(false)

	// Handing back to the assistant: only when it's on for the channel.
	expect(t, ben.post("/inbox/"+id+"/handback", "view", "all"), 200, "", "isn&#39;t on for this channel")
	enableBot(t, admin, "webchat")
	expect(t, ben.post("/inbox/"+id+"/assign", "view", "all", "assignee", "me"), 200, "", "")
	expect(t, ben.post("/inbox/"+id+"/handback", "view", "all"), 200, "", "will answer the customer")
	expect(t, admin.get("/inbox/"+id+"/thread"), 200, "", "Ben Tan gave the conversation back to Mino.")
	if e.assigneeOf(id) != "" {
		t.Error("still assigned after handing back")
	}
	calls := fake.calls.Load()
	v.send("And to Penang?")
	eventually(t, "the assistant answers again", func() bool { return fake.calls.Load() > calls })
	eventually(t, "answer in the widget", func() bool { return strings.Contains(v.thread(), "Mino · AI assistant") })
}

func TestAvailabilityMenu(t *testing.T) {
	e := newEnv(t)
	admin, _ := e.newAdmin()
	p := admin.get("/inbox")
	if !p.has("Set yourself as away") || !p.has("(available for chats)") {
		t.Errorf("menu while available:\n%s", p.body)
	}
	req, _ := http.NewRequest(http.MethodPost, e.url+"/account/availability", strings.NewReader("available=0"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", e.url+"/contacts")
	p = admin.do(req)
	if p.path != "/contacts" || !p.has("You&#39;re away") || !p.has("Set yourself as available") {
		t.Errorf("after going away: %s\n%s", p.path, p.body)
	}
	// A Referer from elsewhere can't send people off the site.
	req, _ = http.NewRequest(http.MethodPost, e.url+"/account/availability", strings.NewReader("available=1"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", "https://evil.example//evil.example/x")
	if p = admin.do(req); p.path != "/inbox" && p.path != "/" {
		t.Errorf("redirected to %s", p.path)
	}
}
