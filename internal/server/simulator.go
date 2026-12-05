package server

// The WhatsApp simulator (development only) stands in for Meta:
//
//   - /dev/whatsapp/graph/... answers like the Graph API: sending messages,
//     phone number details, templates and media downloads.
//   - /dev/whatsapp is a pretend customer phone. What you type there is sent
//     to MinoChat as a signed webhook, exactly as Meta would send it, and
//     replies from the inbox appear on the phone, followed by "delivered"
//     and "read" status webhooks.
//
// So the real code paths (signature checks, background jobs, retries) are
// exercised without a Meta account. Numbers ending in 000 fail delivery.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/wsbkhairulazryy/minochat/internal/integration"
	"github.com/wsbkhairulazryy/minochat/internal/org"
	"github.com/wsbkhairulazryy/minochat/internal/store"
	"github.com/wsbkhairulazryy/minochat/internal/whatsapp"
	"github.com/wsbkhairulazryy/minochat/web/templates"
)

const (
	simPhoneID = "100000000000001"
	simWABAID  = "200000000000002"
	simDisplay = "+60 3-0000 0000"
)

// simTemplates are the "approved" templates the simulator offers.
var simTemplates = []struct{ Name, Body string }{
	{"order_update", "Hi {{1}}, your order {{2}} has been updated. Reply to this message if you have any questions."},
	{"follow_up", "Hi {{1}}, we're following up on your earlier question. Reply here and our team will help."},
}

type simMessage struct {
	ID      string
	FromUs  bool // false: the customer sent it
	Text    string
	Status  string
	Time    time.Time
	Options []string
}

type simulator struct {
	mu     sync.Mutex
	chats  map[string][]*simMessage // by customer number
	seq    int
	delay  time.Duration
	client *http.Client
}

func newSimulator(delay time.Duration) *simulator {
	if delay == 0 {
		delay = 800 * time.Millisecond
	}
	return &simulator{chats: map[string][]*simMessage{}, delay: delay, client: &http.Client{Timeout: 10 * time.Second}}
}

func (sim *simulator) nextID(prefix string) string {
	sim.mu.Lock()
	defer sim.mu.Unlock()
	sim.seq++
	return fmt.Sprintf("%s%d", prefix, sim.seq)
}

func (sim *simulator) add(number string, m *simMessage) {
	sim.mu.Lock()
	defer sim.mu.Unlock()
	sim.chats[number] = append(sim.chats[number], m)
}

func (sim *simulator) setStatus(id, status string) {
	sim.mu.Lock()
	defer sim.mu.Unlock()
	for _, msgs := range sim.chats {
		for _, m := range msgs {
			if m.ID == id {
				m.Status = status
			}
		}
	}
}

func (sim *simulator) chat(number string) []simMessage {
	sim.mu.Lock()
	defer sim.mu.Unlock()
	out := make([]simMessage, len(sim.chats[number]))
	for i, m := range sim.chats[number] {
		out[i] = *m
	}
	return out
}

// ---- the fake Graph API -------------------------------------------------------

func (s *Server) mountSimulatorAPI(r chi.Router) {
	r.Get("/dev/whatsapp/graph/files/{media}", s.simFile)
	r.Get("/dev/whatsapp/graph/{version}/{id}", s.simGraphGet)
	r.Post("/dev/whatsapp/graph/{version}/{id}/messages", s.simGraphSend)
	r.Get("/dev/whatsapp/graph/{version}/{id}/message_templates", s.simGraphTemplates)
}

func graphError(w http.ResponseWriter, status, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": msg, "code": code, "type": "OAuthException"}})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// simAuth finds the connection whose access token the request carries.
func (s *Server) simAuth(w http.ResponseWriter, r *http.Request) (integration.WhatsApp, bool) {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	rows, err := s.Queries.FindWhatsAppIntegrationsByPhoneID(r.Context(), simPhoneID)
	if err == nil {
		for _, row := range rows {
			wa, err := s.Integrations.WhatsAppByID(r.Context(), row.OrganizationID, row.ID)
			if err == nil && token != "" && wa.Secrets.AccessToken == token {
				return wa, true
			}
		}
	}
	graphError(w, http.StatusUnauthorized, 190, "Invalid OAuth access token - Cannot parse access token")
	return integration.WhatsApp{}, false
}

func (s *Server) simGraphGet(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.simAuth(w, r); !ok {
		return
	}
	id := chi.URLParam(r, "id")
	switch {
	case id == simPhoneID:
		writeJSON(w, map[string]any{"id": simPhoneID, "display_phone_number": simDisplay, "verified_name": "Mino.AI (simulator)", "quality_rating": "GREEN"})
	case strings.HasPrefix(id, "sim-media-"):
		data, mime := simMedia(id)
		writeJSON(w, map[string]any{
			"id": id, "mime_type": mime, "file_size": len(data), "messaging_product": "whatsapp",
			"url": strings.TrimRight(s.BaseURL, "/") + "/dev/whatsapp/graph/files/" + id,
		})
	default:
		graphError(w, http.StatusBadRequest, 100, "Unsupported get request.")
	}
}

func (s *Server) simFile(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.simAuth(w, r); !ok {
		return
	}
	data, mime := simMedia(chi.URLParam(r, "media"))
	w.Header().Set("Content-Type", mime)
	_, _ = w.Write(data)
}

// simMedia makes the sample photo and document customers "send".
func simMedia(id string) ([]byte, string) {
	if strings.Contains(id, "-doc-") {
		return []byte("%PDF-1.4\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj 2 0 obj<</Type/Pages/Count 0/Kids[]>>endobj\ntrailer<</Root 1 0 R>>\n%%EOF\n"), "application/pdf"
	}
	img := image.NewRGBA(image.Rect(0, 0, 320, 200))
	for y := 0; y < 200; y++ {
		for x := 0; x < 320; x++ {
			img.Set(x, y, color.RGBA{uint8(66 + x/3), uint8(29 + y/3), 36 + uint8((x+y)/8), 255})
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes(), "image/png"
}

func (s *Server) simGraphTemplates(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.simAuth(w, r); !ok {
		return
	}
	var data []map[string]any
	for _, t := range simTemplates {
		data = append(data, map[string]any{
			"name": t.Name, "language": "en", "status": "APPROVED", "category": "UTILITY",
			"components": []map[string]any{{"type": "BODY", "text": t.Body}},
		})
	}
	writeJSON(w, map[string]any{"data": data})
}

func (s *Server) simGraphSend(w http.ResponseWriter, r *http.Request) {
	wa, ok := s.simAuth(w, r)
	if !ok {
		return
	}
	var req struct {
		To          string                `json:"to"`
		Type        string                `json:"type"`
		Text        struct{ Body string } `json:"text"`
		Interactive struct {
			Body   struct{ Text string } `json:"body"`
			Action struct {
				Buttons []struct {
					Reply struct{ Title string } `json:"reply"`
				} `json:"buttons"`
				Sections []struct {
					Rows []struct{ Title string } `json:"rows"`
				} `json:"sections"`
			} `json:"action"`
		} `json:"interactive"`
		Template struct {
			Name       string `json:"name"`
			Components []struct {
				Parameters []struct{ Text string } `json:"parameters"`
			} `json:"components"`
		} `json:"template"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.To == "" {
		graphError(w, http.StatusBadRequest, 100, "Invalid parameter")
		return
	}
	text := req.Text.Body
	var options []string
	if req.Type == "interactive" {
		text = req.Interactive.Body.Text
		for _, b := range req.Interactive.Action.Buttons {
			options = append(options, b.Reply.Title)
		}
		for _, sec := range req.Interactive.Action.Sections {
			for _, row := range sec.Rows {
				options = append(options, row.Title)
			}
		}
	}
	if req.Type == "template" {
		var params []string
		for _, c := range req.Template.Components {
			for _, p := range c.Parameters {
				params = append(params, p.Text)
			}
		}
		for _, t := range simTemplates {
			if t.Name == req.Template.Name {
				text = whatsapp.FillTemplate(t.Body, params)
			}
		}
	}
	id := s.sim.nextID("wamid.SIMOUT")
	s.sim.add(req.To, &simMessage{ID: id, FromUs: true, Text: text, Options: options, Status: "sent", Time: time.Now()})
	writeJSON(w, map[string]any{
		"messaging_product": "whatsapp",
		"contacts":          []map[string]any{{"input": req.To, "wa_id": req.To}},
		"messages":          []map[string]any{{"id": id}},
	})

	// Then the phone reports back, like Meta does.
	go func() {
		ctx := context.Background()
		time.Sleep(s.sim.delay)
		if strings.HasSuffix(req.To, "000") {
			s.sim.setStatus(id, "failed")
			s.simDeliver(ctx, wa, simStatus(id, req.To, "failed"))
			return
		}
		s.sim.setStatus(id, "delivered")
		s.simDeliver(ctx, wa, simStatus(id, req.To, "delivered"))
		time.Sleep(s.sim.delay)
		s.sim.setStatus(id, "read")
		s.simDeliver(ctx, wa, simStatus(id, req.To, "read"))
	}()
}

func simStatus(id, to, status string) map[string]any {
	st := map[string]any{"id": id, "status": status, "recipient_id": to, "timestamp": fmt.Sprint(time.Now().Unix())}
	if status == "failed" {
		st["errors"] = []map[string]any{{"code": 131026, "title": "Message undeliverable",
			"error_data": map[string]any{"details": "The number isn't on WhatsApp, or can't receive this message."}}}
	}
	return map[string]any{"statuses": []any{st}}
}

// simDeliver sends a webhook to MinoChat, signed with the app secret.
func (s *Server) simDeliver(ctx context.Context, wa integration.WhatsApp, value map[string]any) error {
	value["messaging_product"] = "whatsapp"
	value["metadata"] = map[string]any{"display_phone_number": "60300000000", "phone_number_id": simPhoneID}
	body, _ := json.Marshal(map[string]any{
		"object": "whatsapp_business_account",
		"entry":  []any{map[string]any{"id": simWABAID, "changes": []any{map[string]any{"field": "messages", "value": value}}}},
	})
	u := strings.TrimRight(s.BaseURL, "/") + "/webhooks/whatsapp/" + wa.ID.String()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Hub-Signature-256", whatsapp.Sign(wa.Secrets.AppSecret, body))
	res, err := s.sim.client.Do(req)
	if err != nil {
		s.Log.Warn("simulator: webhook failed", "err", err)
		return err
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("webhook answered %d", res.StatusCode)
	}
	return nil
}

// ---- the pretend phone ----------------------------------------------------------

func (s *Server) mountSimulatorUI(r chi.Router) {
	r.Get("/dev/whatsapp", s.simPage)
	r.Post("/dev/whatsapp/connect", s.simConnect)
	r.Get("/dev/whatsapp/phone", s.simPhone)
	r.Post("/dev/whatsapp/send", s.simSend)
}

// simConnection is this organization's simulator connection, if any.
func (s *Server) simConnection(ctx context.Context, orgID store.Organization) (integration.WhatsApp, bool) {
	rows, err := s.Queries.FindWhatsAppIntegrationsByPhoneID(ctx, simPhoneID)
	if err != nil {
		return integration.WhatsApp{}, false
	}
	for _, row := range rows {
		if row.OrganizationID == orgID.ID {
			wa, err := s.Integrations.WhatsAppByID(ctx, row.OrganizationID, row.ID)
			return wa, err == nil
		}
	}
	return integration.WhatsApp{}, false
}

var simNumber = regexp.MustCompile(`^[0-9]{8,15}$`)

func simCustomer(r *http.Request) (string, string) {
	number := strings.TrimPrefix(strings.ReplaceAll(firstNonEmpty(r.FormValue("number"), "60123456789"), " ", ""), "+")
	if !simNumber.MatchString(number) {
		number = "60123456789"
	}
	return number, firstNonEmpty(strings.TrimSpace(r.FormValue("name")), "Siti Aminah")
}

func (s *Server) simPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	wa, connected := s.simConnection(ctx, currentOrg(ctx))
	number, name := simCustomer(r)
	v := templates.SimulatorView{Connected: connected, Number: number, Name: name, Messages: s.simMessages(r, number)}
	if connected {
		v.IntegrationURL = "/settings/integrations/" + wa.ID.String()
	}
	s.render(w, r, http.StatusOK, templates.SimulatorPage(v))
}

func (s *Server) simMessages(r *http.Request, number string) []templates.SimMessage {
	loc := org.Location(currentOrg(r.Context()).Timezone)
	var out []templates.SimMessage
	for _, m := range s.sim.chat(number) {
		out = append(out, templates.SimMessage{FromUs: m.FromUs, Text: m.Text, Options: m.Options, Status: m.Status, Time: m.Time.In(loc).Format("15:04")})
	}
	return out
}

func (s *Server) simPhone(w http.ResponseWriter, r *http.Request) {
	number, name := simCustomer(r)
	s.render(w, r, http.StatusOK, templates.SimPhoneMessages(s.simMessages(r, number), number, name))
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// simConnect creates (or repairs) the organization's simulator connection.
func (s *Server) simConnect(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	existing, ok := s.simConnection(ctx, currentOrg(ctx))
	in := integration.WhatsAppInput{
		Name: "WhatsApp simulator",
		Config: integration.WhatsAppConfig{
			PhoneNumberID: simPhoneID, WABAID: simWABAID, DisplayNumber: simDisplay,
			APIBase: strings.TrimRight(s.BaseURL, "/") + "/dev/whatsapp/graph", APIVersion: integration.DefaultGraphVersion,
		},
		AccessToken: "SIM" + randomHex(24), AppSecret: randomHex(16),
	}
	id := existing.ID
	if !ok {
		id = [16]byte{}
	}
	wa, err := s.Integrations.SaveWhatsApp(ctx, currentUser(ctx), id, in)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if _, err := s.Conversations.TestWhatsApp(ctx, wa); err != nil {
		s.flash(ctx, "The simulator connection was saved, but its test failed: "+err.Error())
	} else {
		s.flash(ctx, "Simulator connected. Messages you send from the phone appear in the inbox.")
	}
	s.redirect(w, r, "/dev/whatsapp")
}

// simSend sends what the "customer" typed to MinoChat as a webhook.
func (s *Server) simSend(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	wa, ok := s.simConnection(ctx, currentOrg(ctx))
	if !ok {
		http.Error(w, "Connect the simulator first.", http.StatusUnprocessableEntity)
		return
	}
	number, name := simCustomer(r)
	text := strings.TrimSpace(r.FormValue("text"))
	kind := r.FormValue("kind")
	id := s.sim.nextID("wamid.SIMIN")
	msg := map[string]any{"from": number, "id": id, "timestamp": fmt.Sprint(time.Now().Unix())}
	shown := text
	switch kind {
	case "image":
		msg["type"] = "image"
		msg["image"] = map[string]any{"id": s.sim.nextID("sim-media-image-"), "mime_type": "image/png", "caption": text}
		shown = "📷 Photo " + text
	case "document":
		msg["type"] = "document"
		msg["document"] = map[string]any{"id": s.sim.nextID("sim-media-doc-"), "mime_type": "application/pdf", "filename": "invoice-1042.pdf", "caption": text}
		shown = "📄 invoice-1042.pdf " + text
	case "choice":
		// The customer tapped a reply button.
		msg["type"] = "interactive"
		msg["interactive"] = map[string]any{"type": "button_reply", "button_reply": map[string]any{"id": "opt", "title": text}}
	case "location":
		msg["type"] = "location"
		msg["location"] = map[string]any{"latitude": 3.1579, "longitude": 101.7116, "name": "Petronas Twin Towers", "address": "Kuala Lumpur City Centre"}
		shown = "📍 Petronas Twin Towers"
	default:
		if text == "" {
			s.render(w, r, http.StatusOK, templates.SimPhoneMessages(s.simMessages(r, number), number, name))
			return
		}
		msg["type"] = "text"
		msg["text"] = map[string]any{"body": text}
	}
	s.sim.add(number, &simMessage{ID: id, Text: strings.TrimSpace(shown), Time: time.Now()})
	value := map[string]any{
		"contacts": []any{map[string]any{"profile": map[string]any{"name": name}, "wa_id": number}},
		"messages": []any{msg},
	}
	if err := s.simDeliver(ctx, wa, value); err != nil {
		http.Error(w, "MinoChat didn't accept the webhook: "+err.Error(), http.StatusBadGateway)
		return
	}
	s.render(w, r, http.StatusOK, templates.SimPhoneMessages(s.simMessages(r, number), number, name))
}
