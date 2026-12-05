package server

import (
	"context"
	"encoding/csv"
	"net/http"
	"strings"
	"testing"
)

func (e *env) conversationCount() int {
	var n int
	_ = e.pool.QueryRow(context.Background(), "SELECT count(*) FROM conversations").Scan(&n)
	return n
}

func TestReportsAndCSAT(t *testing.T) {
	e := newEnv(t)
	admin, _ := e.newAdmin()
	alwaysOpen(t, admin)
	fake := newFakeGemini(t)
	e.connectGemini(admin, fake)
	e.addFAQ(admin, "How long does delivery take?", "Delivery takes 1 to 3 working days in Peninsular Malaysia.")
	e.waitIndexed(admin)
	enableBot(t, admin, "webchat")
	ben, _ := e.invite(admin, "Ben Tan", "ben@mino.test", "agent")
	expect(t, ben.get("/reports"), 403, "", "")

	// A: the assistant answers on its own.
	a := e.visitor()
	a.send("How long does delivery take?")
	eventually(t, "A answered", func() bool { return strings.Contains(a.thread(), "Delivery takes") })

	// B: asks for a person, gets a reply, then rates 5 when it's closed.
	b := e.visitor()
	b.send("Can I talk to a person please?", "name", "=HYPERLINK(\"http://evil\")")
	eventually(t, "B handed over", func() bool { return admin.get("/inbox?view=unassigned").has("HYPERLINK") })
	convB := firstConversation(t, admin, "unassigned")
	expect(t, admin.post("/inbox/"+convB+"/messages", "body", "Hi, how can I help?"), 204, "", "")
	expect(t, admin.post("/inbox/"+convB+"/close", "view", "all"), 200, "", "Conversation closed")
	th := b.thread()
	if !strings.Contains(th, "How did we do?") || !strings.Contains(th, "Bagaimana layanan kami?") || !strings.Contains(th, `aria-label="5 out of 5"`) {
		t.Errorf("survey in the widget:\n%s", th)
	}
	before := e.conversationCount()
	b.send("5")
	if th := b.thread(); !strings.Contains(th, "Thank you for your rating") || strings.Contains(th, "out of 5\"") {
		t.Errorf("after rating:\n%s", th)
	}
	if e.conversationCount() != before {
		t.Error("a rating started a new conversation")
	}

	// C: the assistant doesn't know; rated 2.
	c := e.visitor()
	c.send("Do you sell electric bicycles?", "name", "Lim Wei")
	eventually(t, "C handed over", func() bool { return admin.get("/inbox?view=unassigned").has("Lim Wei") })
	convC := firstConversation(t, admin, "unassigned")
	expect(t, admin.post("/inbox/"+convC+"/messages", "body", "Sorry, we don't."), 204, "", "")
	expect(t, admin.post("/inbox/"+convC+"/close", "view", "all"), 200, "", "")
	c.send("2")

	p := admin.get("/reports?range=7d")
	for _, want := range []string{
		"New conversations", ">3<", "1 of 3 the assistant started", "33%",
		"The customer asked for a person", "The assistant didn&#39;t know the answer",
		"1 of 2 ratings", "50%", "Lim Wei", "2 out of 5",
		"New conversations per day", "website chat, 0 WhatsApp", "Amina Rahman",
	} {
		if !p.has(want) {
			t.Errorf("reports page is missing %q", want)
		}
	}
	if !admin.get("/reports?range=7d&channel=whatsapp").has("No conversations in this period.") {
		t.Error("channel filter")
	}
	expect(t, admin.get("/reports?range=custom&from=2026-12-10&to=2026-12-01"), 200, "", "The end date is before the start date.")

	// CSV: conversations, with spreadsheet formulas defused.
	res, err := admin.client.Get(e.url + "/reports/export?range=7d&kind=conversations")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/csv") || !strings.Contains(res.Header.Get("Content-Disposition"), "minochat-conversations-") {
		t.Errorf("export headers: %s / %s", ct, res.Header.Get("Content-Disposition"))
	}
	rows, err := csv.NewReader(res.Body).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 4 {
		t.Fatalf("csv rows: %d\n%v", len(rows), rows)
	}
	var sawFormula, sawRating bool
	for _, r := range rows[1:] {
		sawFormula = sawFormula || strings.HasPrefix(r[5], "'=HYPERLINK")
		sawRating = sawRating || r[13] == "5"
	}
	if !sawFormula || !sawRating {
		t.Errorf("csv content: %v", rows)
	}
	for _, kind := range []string{"tickets", "agents"} {
		res, err := admin.client.Get(e.url + "/reports/export?range=30d&kind=" + kind)
		if err != nil || res.StatusCode != http.StatusOK {
			t.Errorf("%s export: %v %v", kind, err, res.StatusCode)
		}
		res.Body.Close()
	}

	// A rating only counts once; another "5" starts a new conversation.
	b.send("5")
	if e.conversationCount() != before+2 { // C, and B's new one
		t.Errorf("conversations: %d, want %d", e.conversationCount(), before+2)
	}

	// The survey can be turned off.
	expect(t, admin.post("/settings/csat"), 200, "/settings", "survey is off")
	d := e.visitor()
	d.send("Can I talk to a person?")
	eventually(t, "D handed over", func() bool {
		return e.conversationCount() == before+3 && admin.get("/inbox?view=unassigned").has("Visitor ")
	})
	convD := firstConversation(t, admin, "unassigned")
	expect(t, admin.post("/inbox/"+convD+"/messages", "body", "Hello!"), 204, "", "")
	expect(t, admin.post("/inbox/"+convD+"/close", "view", "all"), 200, "", "")
	if strings.Contains(d.thread(), "How did we do?") {
		t.Error("survey sent while it's off")
	}
}
