package server

// End-to-end tests for Phase 3: WhatsApp through the built-in simulator,
// which speaks Meta's webhook and Graph API formats.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/wsbkhairulazryy/minochat/internal/integration"
	"github.com/wsbkhairulazryy/minochat/internal/store"
	"github.com/wsbkhairulazryy/minochat/internal/whatsapp"
)

// eventually retries check until it passes or 8 seconds go by: WhatsApp
// work happens in background jobs.
func eventually(t *testing.T, what string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(60 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", what)
}

// connectSimulator creates the simulator connection and returns it.
func (e *env) connectSimulator(admin *browser) integration.WhatsApp {
	e.t.Helper()
	expect(e.t, admin.post("/dev/whatsapp/connect"), 200, "/dev/whatsapp", "Simulator connected")
	var id uuid.UUID
	var org uuid.UUID
	if err := e.pool.QueryRow(context.Background(),
		"SELECT id, organization_id FROM integrations WHERE kind = 'whatsapp'").Scan(&id, &org); err != nil {
		e.t.Fatal(err)
	}
	wa, err := e.integ.WhatsAppByID(context.Background(), org, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return wa
}

// customerSends types a message on the simulator's phone.
func customerSends(t *testing.T, admin *browser, number, name, text, kind string) {
	t.Helper()
	p := admin.post("/dev/whatsapp/send", "number", number, "name", name, "text", text, "kind", kind)
	if p.status != 200 {
		t.Fatalf("simulator send: %d %s", p.status, p.body)
	}
}

func phone(admin *browser, number string) string {
	return admin.get("/dev/whatsapp/phone?number=" + number).body
}

func (e *env) conversationWith(t *testing.T, admin *browser, name string) string {
	t.Helper()
	var id string
	eventually(t, name+" in the inbox", func() bool {
		body := admin.get("/inbox?view=all").body
		i := strings.Index(body, name)
		if i < 0 {
			return false
		}
		m := convLink.FindAllStringSubmatchIndex(body[:i], -1)
		if len(m) == 0 {
			return false
		}
		last := m[len(m)-1]
		id = body[last[2]:last[3]]
		return true
	})
	return id
}

func TestWhatsAppSetupAndSecurity(t *testing.T) {
	e := newEnv(t)
	admin, _ := e.newAdmin()

	// Validation.
	expect(t, admin.post("/settings/integrations/whatsapp", "name", "Main", "phone_number_id", "abc", "waba_id", "123456"),
		422, "", "Phone number ID")
	expect(t, admin.post("/settings/integrations/whatsapp", "name", "Main", "phone_number_id", "123456", "waba_id", "123456"),
		422, "", "Paste the access token")

	wa := e.connectSimulator(admin)
	expect(t, admin.get("/settings/integrations"), 200, "", "WhatsApp simulator")
	expect(t, admin.get("/settings/integrations"), 200, "", "Active")

	// Secrets are masked on the page and encrypted in the database.
	page := admin.get("/settings/integrations/" + wa.ID.String())
	expect(t, page, 200, "", "/webhooks/whatsapp/"+wa.ID.String())
	if page.has(wa.Secrets.AccessToken) || page.has(wa.Secrets.AppSecret) {
		t.Fatal("secret shown in full on the page")
	}
	if !page.has(wa.Secrets.VerifyToken) || !page.has("••••••••"+wa.Secrets.AccessToken[len(wa.Secrets.AccessToken)-4:]) {
		t.Error("verify token or masked token missing")
	}
	var raw []byte
	_ = e.pool.QueryRow(context.Background(), "SELECT secrets_enc FROM integrations WHERE id = $1", wa.ID).Scan(&raw)
	if bytes.Contains(raw, []byte(wa.Secrets.AccessToken)) || len(raw) == 0 {
		t.Fatal("access token stored unencrypted")
	}
	// Saving without retyping secrets keeps them.
	expect(t, admin.post("/settings/integrations/"+wa.ID.String(), "name", "Renamed", "phone_number_id", simPhoneID, "waba_id", simWABAID,
		"api_version", "v23.0", "api_base", e.url+"/dev/whatsapp/graph"), 200, "", "Saved and connected")
	kept, _ := e.integ.WhatsAppByID(context.Background(), wa.OrganizationID, wa.ID)
	if kept.Secrets.AccessToken != wa.Secrets.AccessToken || kept.Name != "Renamed" {
		t.Error("secrets not kept on save")
	}

	// Meta's verification handshake.
	hook := e.url + "/webhooks/whatsapp/" + wa.ID.String()
	get := func(q url.Values) (int, string) {
		res, err := http.Get(hook + "?" + q.Encode())
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	if code, body := get(url.Values{"hub.mode": {"subscribe"}, "hub.verify_token": {wa.Secrets.VerifyToken}, "hub.challenge": {"1158201444"}}); code != 200 || body != "1158201444" {
		t.Errorf("verify: %d %q", code, body)
	}
	if code, _ := get(url.Values{"hub.mode": {"subscribe"}, "hub.verify_token": {"wrong"}, "hub.challenge": {"x"}}); code != 403 {
		t.Errorf("wrong verify token: %d", code)
	}

	// Webhooks must be signed with the app secret.
	post := func(path, sig string, body []byte) int {
		req, _ := http.NewRequest(http.MethodPost, e.url+path, bytes.NewReader(body))
		if sig != "" {
			req.Header.Set("X-Hub-Signature-256", sig)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	body := []byte(`{"object":"whatsapp_business_account","entry":[]}`)
	if code := post("/webhooks/whatsapp/"+wa.ID.String(), "", body); code != 401 {
		t.Errorf("unsigned webhook: %d", code)
	}
	if code := post("/webhooks/whatsapp/"+wa.ID.String(), whatsapp.Sign("not-the-secret", body), body); code != 401 {
		t.Errorf("wrongly signed webhook: %d", code)
	}
	if code := post("/webhooks/whatsapp/"+uuid.NewString(), whatsapp.Sign(wa.Secrets.AppSecret, body), body); code != 404 {
		t.Errorf("unknown webhook: %d", code)
	}
	if code := post("/webhooks/whatsapp/"+wa.ID.String(), whatsapp.Sign(wa.Secrets.AppSecret, body), body); code != 200 {
		t.Errorf("signed webhook: %d", code)
	}

	expect(t, admin.get("/audit"), 200, "", "Connected an integration")
	expect(t, admin.get("/audit"), 200, "", "New access token, app secret")
}

func TestWhatsAppConversation(t *testing.T) {
	e := newEnv(t)
	admin, _ := e.newAdmin()
	alwaysOpen(t, admin)
	wa := e.connectSimulator(admin)

	const number = "60198765432"
	customerSends(t, admin, number, "Ahmad Fauzi", "Salam, saya nak tanya pasal pesanan saya", "text")
	id := e.conversationWith(t, admin, "Ahmad Fauzi")
	conv := "/inbox/" + id
	p := admin.get(conv)
	expect(t, p, 200, "", "Salam, saya nak tanya pasal pesanan saya")
	if !p.has("WhatsApp") || !p.has("+60198765432") || !p.has("Reply window: 23 h left") {
		t.Error("WhatsApp header details missing")
	}

	// The agent's reply reaches the phone, then shows delivered and read.
	if r := admin.post(conv+"/messages", "body", "Waalaikumsalam! Boleh saya dapatkan nombor pesanan?"); r.status != 200 && r.status != 204 {
		t.Fatalf("reply: %d", r.status)
	}
	eventually(t, "reply on the phone", func() bool { return strings.Contains(phone(admin, number), "Boleh saya dapatkan nombor pesanan?") })
	eventually(t, "read tick", func() bool { return admin.get(conv + "/thread").has(`aria-label="Read"`) })

	// A photo and a PDF are downloaded into our storage and shown to agents.
	customerSends(t, admin, number, "Ahmad Fauzi", "Ini resitnya", "image")
	customerSends(t, admin, number, "Ahmad Fauzi", "", "document")
	var imgURL, docURL string
	eventually(t, "attachments downloaded", func() bool {
		body := admin.get(conv + "/thread").body
		img := regexp.MustCompile(`<img src="(/media/\d+)"`).FindStringSubmatch(body)
		doc := regexp.MustCompile(`href="(/media/\d+)" class="link text-body-sm">📄 invoice-1042.pdf`).FindStringSubmatch(body)
		if img == nil || doc == nil {
			return false
		}
		imgURL, docURL = img[1], doc[1]
		return strings.Contains(body, "Ini resitnya")
	})
	res, err := admin.client.Get(e.url + imgURL)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "image/png" || !bytes.HasPrefix(data, []byte("\x89PNG")) {
		t.Errorf("image: %d %s", res.StatusCode, res.Header.Get("Content-Type"))
	}
	res, _ = admin.client.Get(e.url + docURL)
	res.Body.Close()
	if !strings.HasPrefix(res.Header.Get("Content-Disposition"), "attachment") || res.Header.Get("Content-Type") != "application/octet-stream" {
		t.Errorf("document should download, got %q %q", res.Header.Get("Content-Disposition"), res.Header.Get("Content-Type"))
	}
	if p := e.browser().get(imgURL); p.path != "/login" {
		t.Error("attachments must need a login")
	}

	// Meta sometimes sends the same webhook twice; it's stored once.
	before := countMessages(t, e, id)
	dup := map[string]any{
		"contacts": []any{map[string]any{"profile": map[string]any{"name": "Ahmad Fauzi"}, "wa_id": number}},
		"messages": []any{map[string]any{"from": number, "id": "wamid.REPEATED", "timestamp": "1", "type": "text", "text": map[string]any{"body": "sent twice"}}},
	}
	for range 2 {
		srv := &Server{Deps: Deps{BaseURL: e.url, Log: discardLog()}, sim: newSimulator(0)}
		if err := srv.simDeliver(context.Background(), wa, cloneMap(dup)); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "repeated webhook processed", func() bool { return countMessages(t, e, id) == before+1 })
	time.Sleep(300 * time.Millisecond)
	if n := countMessages(t, e, id); n != before+1 {
		t.Errorf("repeated webhook stored %d times", n-before)
	}

	// After 24 hours only templates can be sent.
	e.clock.mu.Lock()
	e.clock.t = e.clock.t.Add(25 * time.Hour)
	e.clock.mu.Unlock()
	p = admin.get(conv)
	if !p.has("Reply window closed") || !p.has(`/template-fields`) {
		t.Fatal("template form not shown after 24 hours")
	}
	if r := admin.post(conv+"/messages", "body", "too late"); r.status != 422 || !r.has("24-hour") {
		t.Errorf("free-form reply after 24 h: %d", r.status)
	}
	fields := admin.get(conv + "/template-fields?template=order_update")
	if !fields.has("order_update (en)") || strings.Count(fields.body, `name="param"`) != 2 {
		t.Fatalf("template fields: %s", fields.body)
	}
	if r := admin.post(conv+"/template", "template", "order_update", "param", "Ahmad"); r.status != 422 {
		t.Errorf("missing template value: %d", r.status)
	}
	if r := admin.post(conv+"/template", "template", "order_update", "param", "Ahmad", "param", "#1042"); r.status != 200 && r.status != 204 {
		t.Fatalf("send template: %d %s", r.status, r.body)
	}
	eventually(t, "template on the phone", func() bool {
		return strings.Contains(phone(admin, number), "Hi Ahmad, your order #1042 has been updated.")
	})
	expect(t, admin.get(conv+"/thread"), 200, "", "Template · order_update")

	// When the customer writes again, the window reopens.
	customerSends(t, admin, number, "Ahmad Fauzi", "Terima kasih!", "text")
	eventually(t, "window reopened", func() bool { return admin.get(conv).has("Reply window: 23 h left") })
}

func TestWhatsAppFailuresAndAwayMessage(t *testing.T) {
	e := newEnv(t)
	admin, _ := e.newAdmin()
	alwaysOpen(t, admin)
	wa := e.connectSimulator(admin)

	// Numbers ending in 000 can't receive messages in the simulator.
	customerSends(t, admin, "60111111000", "Unreachable", "hello", "text")
	conv := "/inbox/" + e.conversationWith(t, admin, "Unreachable")
	admin.post(conv+"/messages", "body", "Hi there")
	eventually(t, "failed delivery shown", func() bool {
		th := admin.get(conv + "/thread")
		return th.has("Not delivered") && th.has("Try again") && th.has("code 131026")
	})
	msg := regexp.MustCompile(`/messages/(\d+)/retry`).FindStringSubmatch(admin.get(conv + "/thread").body)
	expect(t, admin.post(conv+"/messages/"+msg[1]+"/retry"), 200, conv, "Sending again")

	// Turning the connection off stops replies, with a clear reason.
	expect(t, admin.post("/settings/integrations/"+wa.ID.String()+"/disable"), 200, "", "WhatsApp turned off")
	customerSends(t, admin, "60122222222", "Ignored", "are you there?", "text")
	time.Sleep(400 * time.Millisecond)
	if admin.get("/inbox?view=all").has("Ignored") {
		t.Error("messages accepted while the connection is off")
	}
	admin.post(conv+"/messages", "body", "one more")
	eventually(t, "send refused while off", func() bool { return admin.get(conv + "/thread").has("turned off in Settings") })
	expect(t, admin.post("/settings/integrations/"+wa.ID.String()+"/enable"), 200, "", "WhatsApp turned on")

	// Outside business hours the away message goes to WhatsApp too.
	settings := []string{"name", "Mino.AI", "timezone", "Asia/Kuala_Lumpur", "open", "10:00", "close", "11:00", "days", "1"}
	expect(t, admin.post("/settings", settings...), 200, "/settings", "Settings saved")
	e.clock.mu.Lock()
	e.clock.t = time.Date(2026, 12, 6, 4, 0, 0, 0, time.UTC) // Sunday
	e.clock.mu.Unlock()
	customerSends(t, admin, "60133333333", "Night Owl", "Hello at night", "text")
	eventually(t, "away message on the phone", func() bool { return strings.Contains(phone(admin, "60133333333"), "away right now") })
}

func countMessages(t *testing.T, e *env, convID string) int {
	t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), "SELECT count(*) FROM messages WHERE conversation_id = $1", convID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func cloneMap(m map[string]any) map[string]any {
	b, _ := json.Marshal(m)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}

var _ = fmt.Sprint
var _ = store.ChannelTypeWhatsapp

func discardLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }
