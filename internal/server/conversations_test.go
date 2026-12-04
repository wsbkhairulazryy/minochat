package server

// End-to-end tests for Phase 2: the website chat widget, the agent inbox,
// contacts and live updates. They use the helpers in integration_test.go.

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/wsbkhairulazryy/minochat/internal/org"
)

const company = "mino-ai" // the slug of "Mino.AI"

// visitor is someone on the company's website using the chat widget.
type visitor struct {
	t     *testing.T
	env   *env
	token string
}

func (e *env) visitor() *visitor {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return &visitor{t: e.t, env: e, token: base64.RawURLEncoding.EncodeToString(b)}
}

func (v *visitor) do(method, path string, form url.Values) (*http.Response, string) {
	v.t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, _ := http.NewRequest(method, v.env.url+path, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if v.token != "" {
		req.Header.Set("X-Visitor-Token", v.token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		v.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res, string(b)
}

func (v *visitor) thread() string {
	v.t.Helper()
	res, body := v.do(http.MethodGet, "/widget/"+company+"/thread", nil)
	if res.StatusCode != 200 {
		v.t.Fatalf("thread: status %d", res.StatusCode)
	}
	return body
}

func (v *visitor) send(body string, extra ...string) (int, string) {
	v.t.Helper()
	form := url.Values{"body": {body}}
	for i := 0; i+1 < len(extra); i += 2 {
		form.Set(extra[i], extra[i+1])
	}
	res, b := v.do(http.MethodPost, "/widget/"+company+"/messages", form)
	return res.StatusCode, b
}

// alwaysOpen sets business hours to every day, all day.
func alwaysOpen(t *testing.T, admin *browser) {
	t.Helper()
	fields := []string{"name", "Mino.AI", "timezone", "Asia/Kuala_Lumpur", "open", "00:00", "close", "24:00"}
	for d := 1; d <= 7; d++ {
		fields = append(fields, "days", string(rune('0'+d)))
	}
	expect(t, admin.post("/settings", fields...), 200, "/settings", "Settings saved")
}

var convLink = regexp.MustCompile(`href="/inbox/([0-9a-f-]{36})\?view=`)

// firstConversation returns the first conversation listed in a view.
func firstConversation(t *testing.T, b *browser, view string) string {
	t.Helper()
	m := convLink.FindStringSubmatch(b.get("/inbox?view=" + view).body)
	if m == nil {
		t.Fatalf("no conversation in %s", view)
	}
	return m[1]
}

// invite adds a user with the given role who has logged in and set up 2FA.
func (e *env) invite(admin *browser, name, email, role string) (*browser, string) {
	e.t.Helper()
	expect(e.t, admin.post("/users", "name", name, "email", email, "role", role), 200, "/users", "")
	b := e.browser()
	token := e.outbox.token(e.t, email)
	pw := "a long passphrase for " + name
	expect(e.t, b.post("/reset-password", "token", token, "password", pw, "confirm", pw), 200, "/login", "")
	expect(e.t, b.login(email, pw), 200, "/account/2fa/setup", "")
	b.setup2FA("")
	var id string
	if err := e.pool.QueryRow(context.Background(), "SELECT id::text FROM users WHERE email = $1", email).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	return b, id
}

func TestWidgetToInbox(t *testing.T) {
	e := newEnv(t)
	admin, _ := e.newAdmin()
	alwaysOpen(t, admin)

	// The chat page can be shown in an iframe on any site until websites are listed.
	v := e.visitor()
	res, page := v.do(http.MethodGet, "/widget/"+company+"/chat", nil)
	if res.StatusCode != 200 || !strings.Contains(page, "Chat with Mino.AI") {
		t.Fatalf("widget page: %d", res.StatusCode)
	}
	if csp := res.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "frame-ancestors *") {
		t.Errorf("CSP = %q", csp)
	}
	if res.Header.Get("X-Frame-Options") != "" {
		t.Error("X-Frame-Options would stop the widget loading in an iframe")
	}
	if !strings.Contains(page, "Online now") {
		t.Error("widget should say the team is online during business hours")
	}

	// A first-time visitor sees the welcome and the optional details fields.
	th := v.thread()
	if !strings.Contains(th, "How can we help") || !strings.Contains(th, `name="email"`) {
		t.Fatal("new visitor thread missing welcome or details fields")
	}

	status, th := v.send("Hi, has my order shipped?", "name", "Siti Aminah", "email", "Siti@Example.com")
	if status != 200 || !strings.Contains(th, "Hi, has my order shipped?") || strings.Contains(th, `name="email"`) {
		t.Fatalf("send: %d\n%s", status, th)
	}

	// It's waiting in the inbox, unassigned.
	inbox := admin.get("/inbox?view=unassigned")
	expect(t, inbox, 200, "/inbox", "Siti Aminah")
	if !inbox.has("Waiting") {
		t.Error("conversation not marked as waiting")
	}
	expect(t, admin.get("/inbox/badge"), 200, "", ">1<")
	id := firstConversation(t, admin, "unassigned")
	conv := admin.get("/inbox/" + id + "?view=unassigned")
	expect(t, conv, 200, "", "Hi, has my order shipped?")
	if !conv.has(`value="siti@example.com"`) || !conv.has(`data-live-src="/live?conversation=`+id) {
		t.Error("contact panel or live stream missing")
	}

	// Empty replies are refused; a real reply goes to the widget.
	if p := admin.post("/inbox/"+id+"/messages", "body", "   "); p.status != 422 || !p.has("Write a message first") {
		t.Errorf("empty reply: %d %s", p.status, p.body)
	}
	req, _ := http.NewRequest(http.MethodPost, e.url+"/inbox/"+id+"/messages", strings.NewReader("body=Yes%2C+it+ships+today."))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := admin.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 204 || resp.Header.Get("HX-Trigger") != "live:message" {
		t.Errorf("reply: %d, HX-Trigger %q", resp.StatusCode, resp.Header.Get("HX-Trigger"))
	}
	th = v.thread()
	if !strings.Contains(th, "Yes, it ships today.") || !strings.Contains(th, "Amina from Mino.AI") {
		t.Errorf("reply not shown to the visitor:\n%s", th)
	}

	// Replying assigned it to the agent and ended the wait.
	mine := admin.get("/inbox?view=mine")
	if !mine.has("Siti Aminah") || mine.has("Waiting") {
		t.Error("reply should assign the conversation and clear waiting")
	}
	expect(t, admin.get("/inbox/badge"), 200, "", "")

	// Closing: no more replies; the visitor's next message starts a new conversation.
	expect(t, admin.post("/inbox/"+id+"/close", "view", "mine"), 200, "/inbox/"+id, "Conversation closed")
	if p := admin.post("/inbox/"+id+"/messages", "body", "one more thing"); p.status != 422 || !p.has("closed") {
		t.Errorf("reply to closed: %d", p.status)
	}
	expect(t, admin.get("/inbox?view=closed"), 200, "", "Siti Aminah")
	if !strings.Contains(v.thread(), "This conversation has ended") {
		t.Error("visitor not told the conversation ended")
	}
	v.send("Actually, one more question")
	newID := firstConversation(t, admin, "unassigned")
	if newID == id {
		t.Error("writing after close should start a new conversation")
	}

	// Contacts.
	expect(t, admin.get("/contacts"), 200, "/contacts", "siti@example.com")
	expect(t, admin.get("/contacts?q=siti"), 200, "", "Siti Aminah")
	expect(t, admin.get("/contacts?q=zzz"), 200, "", "No contacts match")
	m := regexp.MustCompile(`href="/contacts/([0-9a-f-]{36})"`).FindStringSubmatch(admin.get("/contacts").body)
	contact := "/contacts/" + m[1]
	expect(t, admin.get(contact), 200, "", "Actually, one more question")
	expect(t, admin.post(contact, "name", "Siti", "email", "not an email", "back", contact), 422, "", "valid email")
	expect(t, admin.post(contact, "name", "Siti A.", "email", "siti@example.com", "back", contact), 200, contact, "Contact saved")
	expect(t, admin.get("/inbox?view=unassigned"), 200, "", "Siti A.")
}

func TestWidgetAwayMessage(t *testing.T) {
	e := newEnv(t)
	admin, _ := e.newAdmin()

	// Sunday noon in Malaysia: outside the default Mon–Fri 10:00–17:00.
	sunday, _ := time.ParseInLocation("2006-01-02 15:04", "2026-12-06 12:00", org.Location("Asia/Kuala_Lumpur"))
	e.clock.mu.Lock()
	e.clock.t = sunday
	e.clock.mu.Unlock()

	v := e.visitor()
	_, th := v.send("Hello? Anyone there?")
	if !strings.Contains(th, "We&#39;re away right now") || !strings.Contains(th, "Mon–Fri, 10:00–17:00 (Malaysia time)") {
		t.Fatalf("no away message:\n%s", th)
	}
	_, th = v.send("Second message")
	if n := strings.Count(th, "away right now"); n != 1 {
		t.Errorf("away message sent %d times, want once", n)
	}
	// The inbox preview shows the customer's words, not the automatic reply.
	if p := admin.get("/inbox?view=unassigned"); !p.has("Second message") || p.has("away right now") {
		t.Error("inbox preview should show the customer's latest message")
	}
	// The customer is still waiting for a person.
	expect(t, admin.get("/inbox?view=unassigned"), 200, "", "Waiting")
}

func TestAssignmentRules(t *testing.T) {
	e := newEnv(t)
	admin, _ := e.newAdmin()
	alwaysOpen(t, admin)
	agent, agentID := e.invite(admin, "Ben Tan", "ben@minochat.test", "agent")
	_, chongID := e.invite(admin, "Chong Wei", "chong@minochat.test", "agent")

	e.visitor().send("I need help")
	id := firstConversation(t, admin, "unassigned")
	conv := "/inbox/" + id

	// Agents see take/let-go buttons, not a picker.
	p := agent.get(conv)
	if p.has(`name="assignee" class`) || !p.has("Assign to me") {
		t.Error("agent should see 'Assign to me', not the assignee picker")
	}
	// An agent can't hand it to someone else...
	expect(t, agent.post(conv+"/assign", "assignee", chongID), 200, conv, "A supervisor can reassign")
	// ...but can take it, and let it go.
	expect(t, agent.post(conv+"/assign", "assignee", "me"), 200, conv, "Assigned to you")
	expect(t, agent.get("/inbox?view=mine"), 200, "", "Visitor ")
	expect(t, agent.post(conv+"/assign", "assignee", ""), 200, conv, "Assign to me")

	// An admin can assign anyone, and agents can't take it from them.
	expect(t, admin.post(conv+"/assign", "assignee", chongID), 200, conv, "")
	expect(t, agent.post(conv+"/assign", "assignee", "me"), 200, conv, "A supervisor can reassign")
	expect(t, agent.get(conv), 200, "", "Assigned to Chong Wei")
	expect(t, admin.post(conv+"/assign", "assignee", agentID), 200, conv, "")
	expect(t, agent.get("/inbox?view=mine"), 200, "", "I need help")

	// Unknown and foreign conversations are 404.
	expect(t, agent.get("/inbox/00000000-0000-0000-0000-000000000000"), 404, "", "Conversation not found")
	expect(t, agent.get("/inbox/not-a-uuid"), 404, "", "")
}

func TestWidgetSecurity(t *testing.T) {
	e := newEnv(t)
	admin, _ := e.newAdmin()
	alwaysOpen(t, admin)

	// Unknown company, missing or malformed tokens.
	v := e.visitor()
	if res, _ := v.do(http.MethodGet, "/widget/nobody/chat", nil); res.StatusCode != 404 {
		t.Errorf("unknown company: %d", res.StatusCode)
	}
	bad := &visitor{t: t, env: e, token: "too-short"}
	if res, _ := bad.do(http.MethodGet, "/widget/"+company+"/thread", nil); res.StatusCode != 400 {
		t.Errorf("bad token: %d", res.StatusCode)
	}

	// Visitors only see their own conversation.
	v.send("my private question")
	if other := e.visitor().thread(); strings.Contains(other, "my private question") {
		t.Fatal("another visitor can read this conversation")
	}

	// Message validation.
	if status, body := v.send(strings.Repeat("x", 4001)); status != 422 || !strings.Contains(body, "too long") {
		t.Errorf("long message: %d", status)
	}
	if status, _ := e.visitor().send("hi", "email", "not-an-email"); status != 422 {
		t.Errorf("bad email: %d", status)
	}

	// Rate limit: 10 messages a minute per visitor.
	flood := e.visitor()
	for i := range 10 {
		if status, _ := flood.send("spam"); status != 200 {
			t.Fatalf("message %d: %d", i, status)
		}
	}
	if status, body := flood.send("spam"); status != 429 || !strings.Contains(body, "very quickly") {
		t.Errorf("11th message: %d", status)
	}

	// Listing websites restricts where the chat can be embedded.
	expect(t, admin.post("/settings/widget", "welcome", "Hello!", "origins", "www.mino.ai"), 422, "", "website address")
	expect(t, admin.post("/settings/widget", "welcome", "Hello!", "origins", "https://www.mino.ai\nhttps://shop.mino.ai/"),
		200, "/settings/website-chat", "Website chat settings saved")
	res, _ := v.do(http.MethodGet, "/widget/"+company+"/chat", nil)
	if csp := res.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "frame-ancestors 'self' https://www.mino.ai https://shop.mino.ai;") {
		t.Errorf("CSP = %q", csp)
	}
	if !strings.Contains(e.visitor().thread(), "Hello!") {
		t.Error("welcome message not updated")
	}
	expect(t, admin.get("/settings/website-chat"), 200, "", `data-company=&#34;mino-ai&#34;`)
	// Every settings page shares the tabs; phones and tablets get the menu.
	for _, path := range []string{"/settings", "/settings/website-chat", "/settings/ai", "/settings/integrations"} {
		p := admin.get(path)
		if !p.has(`aria-label="Settings"`) || !p.has(`aria-current="page"`) || !p.has("data-menu") {
			t.Errorf("%s: settings tabs or menu missing", path)
		}
	}
	expect(t, admin.get("/audit"), 200, "", "Changed company settings")
	expect(t, admin.get("/audit"), 200, "", "Chat websites: any website → https://www.mino.ai, https://shop.mino.ai")

	// Regression: templ printed a literal "else" attribute in form fields.
	for _, path := range []string{"/settings", "/account", "/users/new", "/contacts"} {
		if p := admin.get(path); strings.Contains(p.body, `" else `) {
			t.Errorf("%s contains a stray else attribute", path)
		}
	}

	// The loader script can be embedded anywhere.
	res, js := v.do(http.MethodGet, "/widget.js", nil)
	if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/javascript") || !strings.Contains(js, "minochat:close") {
		t.Errorf("widget.js: %d %s", res.StatusCode, res.Header.Get("Content-Type"))
	}
}

// readEvent waits for a named server-sent event on an open stream.
func readEvent(t *testing.T, r *bufio.Reader, want string) {
	t.Helper()
	got := make(chan bool, 1)
	go func() {
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				got <- false
				return
			}
			if strings.TrimSpace(line) == "event: "+want {
				got <- true
				return
			}
		}
	}()
	select {
	case ok := <-got:
		if !ok {
			t.Fatalf("stream ended before %q", want)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("no %q event", want)
	}
}

func openStream(t *testing.T, c *http.Client, url string, header http.Header) (*http.Response, *bufio.Reader) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	for k, v := range header {
		req.Header[k] = v
	}
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { res.Body.Close() })
	return res, bufio.NewReader(res.Body)
}

func TestLiveUpdates(t *testing.T) {
	e := newEnv(t)
	admin, _ := e.newAdmin()
	alwaysOpen(t, admin)

	// The agent's stream hears about new conversations.
	res, agentStream := openStream(t, admin.client, e.url+"/live", nil)
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("/live: %d %s", res.StatusCode, res.Header.Get("Content-Type"))
	}
	v := e.visitor()

	// A visitor who hasn't written yet has nothing to listen to.
	wres, _ := v.do(http.MethodGet, "/widget/"+company+"/live?token="+v.token, nil)
	if wres.StatusCode != 204 {
		t.Errorf("widget stream before first message: %d", wres.StatusCode)
	}

	v.send("Hello from the website")
	readEvent(t, agentStream, "inbox")

	// The visitor's stream hears the agent's reply.
	id := firstConversation(t, admin, "unassigned")
	res, visitorStream := openStream(t, http.DefaultClient, e.url+"/widget/"+company+"/live?token="+v.token, nil)
	if res.StatusCode != 200 {
		t.Fatalf("widget stream: %d", res.StatusCode)
	}
	_, convStream := openStream(t, admin.client, e.url+"/live?conversation="+id, nil)
	admin.post("/inbox/"+id+"/messages", "body", "Hi! How can I help?")
	readEvent(t, visitorStream, "message")
	readEvent(t, convStream, "message")
	// The reply assigned the conversation, so open headers refresh too.
	readEvent(t, convStream, "conversation")

	// Streams are only for logged-in agents, and only for their own conversations.
	stranger := e.browser()
	if p := stranger.get("/live"); p.path != "/login" {
		t.Errorf("logged-out /live ended at %s", p.path)
	}
	sres, _ := openStream(t, admin.client, e.url+"/live?conversation=00000000-0000-0000-0000-000000000000", nil)
	if sres.StatusCode != 404 {
		t.Errorf("stream for unknown conversation: %d", sres.StatusCode)
	}
}
