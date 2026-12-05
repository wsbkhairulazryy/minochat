package server

import (
	"regexp"
	"strings"
	"testing"
	"time"
)

var categoryOption = regexp.MustCompile(`<option value="([0-9a-f-]{36})"[^>]*>Refund and return</option>`)

func TestTicketProcesses(t *testing.T) {
	e := newEnv(t)
	admin, _ := e.newAdmin()
	alwaysOpen(t, admin)
	ben, benID := e.invite(admin, "Ben Tan", "ben@mino.test", "agent")
	sue, _ := e.invite(admin, "Sue Lim", "sue@mino.test", "supervisor")
	expect(t, admin.post("/settings/tickets/categories", "category", "Refund and return"), 200, "/settings/tickets", "")
	refund := categoryOption.FindStringSubmatch(admin.get("/tickets/new").body)[1]

	// Settings → Tickets → Processes (admins only).
	expect(t, ben.get("/settings/tickets/processes/new"), 403, "", "")
	expect(t, admin.get("/settings/tickets/processes/new?template=refund"), 200, "", "Supervisor approval")
	stage := func(id, name, approval, hours, list string) []string {
		return []string{"stage_id", id, "stage_name", name, "stage_approval", approval, "stage_hours", hours, "stage_checklist", list}
	}
	fields := []string{"name", "Refund", "category", refund}
	fields = append(fields, stage("st1", "Check the request", "0", "8", "Order number confirmed\nPayment found")...)
	fields = append(fields, stage("st2", "Supervisor approval", "1", "", "")...)
	fields = append(fields, stage("st3", "Make the refund", "0", "16", "Refund made")...)
	expect(t, admin.post("/settings/tickets/processes", "name", "Refund", "category", refund, "stage_id", "st1", "stage_name", "Only", "stage_approval", "0", "stage_hours", "", "stage_checklist", ""), 422, "", "Use from 2 to 12 stages.")
	p := admin.post("/settings/tickets/processes/editor", append(fields, "do", "add")...)
	if strings.Count(p.body, `name="stage_id"`) != 4 {
		t.Errorf("add stage: %d", strings.Count(p.body, `name="stage_id"`))
	}
	expect(t, admin.post("/settings/tickets/processes", fields...), 200, "/settings/tickets", "Process “Refund” saved.")
	expect(t, admin.get("/settings/tickets"), 200, "", "Check the request → Supervisor approval (approval) → Make the refund")
	expect(t, admin.post("/settings/tickets/processes", fields...), 422, "", "That category already has a process")

	// A refund ticket follows it.
	expect(t, admin.post("/tickets", "subject", "Refund order 8812", "priority", "normal", "category", refund, "assignee", benID), 200, "/tickets/1001", "Opened ticket #1001")
	p = ben.get("/tickets/1001")
	if !p.has("Stage 1 of 3") || !p.has("Now: Check the request") || !p.has("Due in 8 h") || !p.has(`aria-checked="false"`) || !p.has("Tick every item first.") {
		t.Fatalf("ticket with a process:\n%s", p.body)
	}
	expect(t, ben.post("/tickets/1001/stage/complete"), 422, "", "Tick every item on the checklist first.")
	expect(t, ben.post("/tickets/1001/checklist", "item", "0", "done", "1"), 200, "", `aria-checked="true"`)
	expect(t, ben.post("/tickets/1001/checklist", "item", "1", "done", "1"), 200, "", "Complete this stage")
	expect(t, ben.post("/tickets/1001/stage/complete"), 200, "/tickets/1001", "Now: Supervisor approval")

	// Approval: Ben asks; agents can't approve; Sue (a supervisor) sends it back, then approves.
	expect(t, ben.post("/tickets/1001/stage/complete"), 200, "/tickets/1001", "Waiting for approval.")
	expect(t, ben.get("/tickets/1001"), 200, "", "Ben Tan asked a supervisor")
	expect(t, sue.get("/notifications"), 200, "", "Ben Tan asks you to approve “Supervisor approval” on ticket #1001")
	expect(t, sue.get("/tickets?view=approvals"), 200, "", "Supervisor approval · waiting for approval")
	expect(t, ben.post("/tickets/1001/stage/approve"), 403, "", "Only supervisors and admins approve")
	expect(t, sue.post("/tickets/1001/stage/send-back", "reason", ""), 422, "", "Say what needs to change")
	expect(t, sue.post("/tickets/1001/stage/send-back", "reason", "Attach the receipt first."), 200, "/tickets/1001", "Sent back")
	expect(t, ben.get("/tickets/1001"), 200, "", "Sent “Supervisor approval” back: Attach the receipt first.")
	expect(t, ben.get("/notifications"), 200, "", "Sue Lim sent “Supervisor approval” on ticket #1001 back")
	expect(t, ben.post("/tickets/1001/stage/complete"), 200, "/tickets/1001", "Waiting for approval.")
	expect(t, sue.post("/tickets/1001/stage/approve"), 200, "/tickets/1001", "Now: Make the refund")
	expect(t, ben.get("/notifications"), 200, "", "Ticket #1001 moved to “Make the refund”")

	// A stage past its target warns the owner once.
	e.clock.advance(17 * time.Hour)
	e.checkSLA()
	e.checkSLA()
	if n := strings.Count(ben.get("/notifications").body, "past its target for “Make the refund”"); n != 1 {
		t.Errorf("stage warnings = %d", n)
	}

	// The last stage solves the ticket.
	expect(t, ben.post("/tickets/1001/checklist", "item", "0", "done", "1"), 200, "", "Complete and solve the ticket")
	expect(t, ben.post("/tickets/1001/stage/complete"), 200, "/tickets/1001", "All stages are done.")
	if got := e.query("SELECT status::text FROM tickets WHERE number = 1001"); got != "resolved" {
		t.Errorf("status = %s", got)
	}
	expect(t, ben.get("/tickets/1001"), 200, "", "The ticket is solved; the stages are kept as a record.")

	// Changing the process doesn't change tickets on their way; moving an
	// open ticket into the category starts it.
	expect(t, admin.post("/tickets", "subject", "Other", "priority", "low"), 200, "/tickets/1002", "")
	expect(t, admin.post("/tickets/1002", "subject", "Other", "status", "open", "priority", "low", "category", refund, "team", "", "assignee", ""), 200, "/tickets/1002", "Follows the “Refund” process.")
	expect(t, admin.get("/audit"), 200, "", "Saved a ticket process")
}
