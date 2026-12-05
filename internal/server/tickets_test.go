package server

import (
	"context"
	"strings"
	"testing"
	"time"
)

// advance moves the test clock forward.
func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func (e *env) checkSLA() {
	e.t.Helper()
	if err := e.tickets.CheckSLA(context.Background()); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) ticketTime(number, column string) time.Time {
	e.t.Helper()
	var t *time.Time
	if err := e.pool.QueryRow(context.Background(), "SELECT "+column+" FROM tickets WHERE number = $1", number).Scan(&t); err != nil {
		e.t.Fatal(err)
	}
	if t == nil {
		return time.Time{}
	}
	return *t
}

func TestTickets(t *testing.T) {
	e := newEnv(t)
	admin, _ := e.newAdmin()
	alwaysOpen(t, admin)
	ben, benID := e.invite(admin, "Ben Tan", "ben@mino.test", "agent")

	// Settings → Tickets: admins only.
	expect(t, ben.get("/settings/tickets"), 403, "", "")
	expect(t, admin.post("/settings/tickets/categories/suggested"), 200, "/settings/tickets", "Order and delivery")
	expect(t, admin.post("/settings/tickets/targets", "first_urgent", "abc"), 422, "", "enter both targets in hours")
	fields := []string{}
	for _, p := range []string{"urgent", "high", "normal", "low"} {
		fields = append(fields, "first_"+p, "1", "solve_"+p, "4")
	}
	fields[3] = "0.5" // urgent solve below first reply
	expect(t, admin.post("/settings/tickets/targets", fields...), 422, "", "at least the first-response target")
	fields[3] = "4"
	expect(t, admin.post("/settings/tickets/targets", fields...), 200, "/settings/tickets", "Targets saved")

	// A customer's problem becomes a ticket from the conversation.
	v := e.visitor()
	v.send("My order #555 never arrived", "name", "Siti Aminah")
	conv := firstConversation(t, admin, "unassigned")
	p := admin.get("/tickets/new?conversation=" + conv)
	if !p.has(`value="My order #555 never arrived"`) || !p.has("For Siti Aminah") || !p.has(`name="tell_customer" value="1" class="mt-0.5 h-4 w-4 shrink-0 accent-midnight-wine" checked`) {
		t.Errorf("new ticket from a conversation:\n%s", p.body)
	}
	expect(t, admin.post("/tickets", "subject", "x", "priority", "urgent", "conversation", conv), 422, "", "Write a short subject")
	emails := e.outbox.count("ben@mino.test")
	expect(t, admin.post("/tickets", "subject", "Order never arrived", "description", "Order #555, paid on Monday.", "priority", "urgent",
		"assignee", benID, "conversation", conv, "tell_customer", "1"), 200, "/tickets/1001", "Opened ticket #1001")
	if e.outbox.count("ben@mino.test") != emails+1 {
		t.Error("the assignee wasn't emailed")
	}
	expect(t, ben.get("/notifications/badge"), 200, "", ">1<")
	if th := v.thread(); !strings.Contains(th, "opened ticket #1001") || !strings.Contains(th, "Kami telah membuka tiket #1001") {
		t.Errorf("customer wasn't told:\n%s", th)
	}
	p = ben.get("/tickets/1001")
	if !p.has("Order never arrived") || !p.has("Due in 1 h") || !p.has("Siti Aminah") || !p.has("Told the customer") {
		t.Errorf("ticket page:\n%s", p.body)
	}
	expect(t, ben.get("/tickets"), 200, "", "#1001")
	expect(t, ben.get("/tickets?view=mine"), 200, "", "Order never arrived")
	expect(t, admin.get("/inbox/"+conv), 200, "", "#1001")

	// The customer checks on it with "#1001"; others can't see it.
	v.send("#1001")
	eventually(t, "lookup answered", func() bool {
		th := v.thread()
		return strings.Contains(th, "Ticket #1001 (Order never arrived) is open") && strings.Contains(th, "Tiket #1001")
	})
	v.send("semak tiket #1001")
	eventually(t, "Malay lookup", func() bool { return strings.Count(v.thread(), "sedang diuruskan") == 2 })
	other := e.visitor()
	other.send("#1001")
	eventually(t, "other customer refused", func() bool {
		th := other.thread()
		return strings.Contains(th, "couldn&#39;t find ticket #1001") && !strings.Contains(th, "Order never arrived")
	})

	// SLA: warned 30 minutes before, then missed.
	e.clock.advance(35 * time.Minute)
	e.checkSLA()
	expect(t, ben.get("/notifications"), 200, "", "needs a first response within")
	e.clock.advance(30 * time.Minute)
	adminMails := e.outbox.count(adminEmail)
	e.checkSLA()
	expect(t, ben.get("/tickets/1001"), 200, "", "Missed the first-response target.")
	if e.outbox.count(adminEmail) != adminMails+1 {
		t.Error("supervisors weren't emailed about the missed target")
	}
	e.checkSLA() // only once
	if e.outbox.count(adminEmail) != adminMails+1 {
		t.Error("emailed twice for one missed target")
	}
	expect(t, admin.get("/tickets?view=breached"), 200, "", "Order never arrived")

	// Ben replies in the conversation: that's the first response.
	expect(t, ben.post("/inbox/"+conv+"/messages", "body", "Sorry Siti, checking with the courier now."), 204, "", "")
	expect(t, ben.get("/tickets/1001"), 200, "", "(late)")

	// Comments: the owner hears about other people's.
	expect(t, admin.post("/tickets/1001/comments", "body", ""), 422, "", "Write a comment first")
	expect(t, admin.post("/tickets/1001/comments", "body", "Courier says it's in Shah Alam hub."), 200, "/tickets/1001", "Courier says")
	expect(t, ben.get("/notifications"), 200, "", "Amina Rahman commented on ticket #1001")
	if ben.get("/notifications/badge").has("unread") {
		t.Error("opening notifications didn't mark them read")
	}

	// Waiting on the customer pauses the solve target.
	before := e.ticketTime("1001", "resolution_due_at")
	update := func(status string) page {
		return ben.post("/tickets/1001", "subject", "Order never arrived", "status", status, "priority", "urgent", "assignee", benID)
	}
	expect(t, update("pending"), 200, "/tickets/1001", "Paused: waiting on the customer")
	e.clock.advance(2 * time.Hour)
	expect(t, update("open"), 200, "/tickets/1001", "Status: Waiting on customer → Open")
	if got := e.ticketTime("1001", "resolution_due_at").Sub(before); got < 119*time.Minute || got > 121*time.Minute {
		t.Errorf("solve target moved by %s, want 2 h", got)
	}

	// Resolving tells the customer; resolved tickets close by themselves.
	expect(t, update("resolved"), 200, "/tickets/1001", "Status: Open → Resolved")
	if th := v.thread(); !strings.Contains(th, "Your ticket #1001 (Order never arrived) is resolved") {
		t.Errorf("customer not told about the resolution:\n%s", th)
	}
	expect(t, ben.get("/tickets?view=done"), 200, "", "Order never arrived")
	e.clock.advance(4 * 24 * time.Hour)
	time.Sleep(10 * time.Millisecond)
	if _, err := e.pool.Exec(context.Background(), "UPDATE tickets SET resolved_at = now() - interval '4 days' WHERE number = 1001"); err != nil {
		t.Fatal(err)
	}
	e.checkSLA()
	expect(t, ben.get("/tickets/1001"), 200, "", `<span class="badge">Closed</span>`)

	// A ticket without a conversation; reassigning notifies the new owner.
	expect(t, ben.post("/tickets", "subject", "Supplier invoice query", "priority", "low"), 200, "/tickets/1002", "Opened ticket #1002")
	expect(t, ben.get("/tickets/9999"), 404, "", "Ticket not found")
}
