package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wsbkhairulazryy/minochat/internal/automation"
)

func TestAutomationWebhookOnSLA(t *testing.T) {
	e := newEnv(t)
	admin, _ := e.newAdmin()
	alwaysOpen(t, admin)

	var mu sync.Mutex
	var bodies [][]byte
	var sigs []string
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies, sigs = append(bodies, b), append(sigs, r.Header.Get("X-MinoChat-Signature"))
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer hook.Close()

	expect(t, admin.post("/settings/automation", "name", "SLA to Slack", "enabled", "1", "trigger", "ticket_sla",
		"cond_key", "ticket_priority", "cond_op", "is", "cond_value", "urgent",
		"act_key", "webhook", "act_value", hook.URL+"/hook"), 200, "/settings/automation", "saved")
	expect(t, admin.post("/settings/automation", "name", "Bad hook", "enabled", "1", "trigger", "ticket_created",
		"act_key", "webhook", "act_value", "ftp://nope"), 422, "", "Action 1 (Send to another system (webhook)) needs a value")
	secret := e.query("SELECT webhook_secret FROM organizations LIMIT 1")
	if len(secret) != 64 || !admin.get("/settings/automation").has(secret) {
		t.Fatalf("secret %q not shown", secret)
	}

	expect(t, admin.post("/tickets", "subject", "Payment failed", "priority", "urgent"), 200, "/tickets/1001", "")
	expect(t, admin.post("/tickets", "subject", "Question", "priority", "low"), 200, "/tickets/1002", "")
	e.clock.advance(31 * time.Minute) // 30 minutes before the first-reply target
	e.checkSLA()
	eventually(t, "webhook called", func() bool { mu.Lock(); defer mu.Unlock(); return len(bodies) == 1 })
	e.clock.advance(time.Hour)
	e.checkSLA() // missed now; the rule already ran for this ticket
	time.Sleep(400 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 1 {
		t.Fatalf("calls = %d", len(bodies))
	}
	var p automation.WebhookPayload
	if err := json.Unmarshal(bodies[0], &p); err != nil || p.Event != "ticket_sla" || p.Rule != "SLA to Slack" || p.Ticket == nil ||
		p.Ticket.Number != 1001 || !strings.HasSuffix(p.Ticket.URL, "/tickets/1001") {
		t.Fatalf("payload %s (%v)", bodies[0], err)
	}
	parts := strings.Split(sigs[0], ",")
	ts, _ := strconv.ParseInt(strings.TrimPrefix(parts[0], "t="), 10, 64)
	if sigs[0] != automation.WebhookSignature(secret, ts, bodies[0]) {
		t.Errorf("signature %s doesn't check out", sigs[0])
	}
	expect(t, admin.get("/settings/automation"), 200, "", "Sent to 127.0.0.1")
}
