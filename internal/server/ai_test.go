package server

// End-to-end tests for Phase 4: the knowledge base and the AI assistant,
// against the fake Gemini in fakegemini_test.go.

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/wsbkhairulazryy/minochat/internal/gemini"
	"github.com/wsbkhairulazryy/minochat/internal/integration"
	"github.com/wsbkhairulazryy/minochat/internal/store"
)

// connectGemini saves a Gemini connection that points at the fake.
func (e *env) connectGemini(admin *browser, fake *fakeGemini) {
	e.t.Helper()
	var u store.User
	row := e.pool.QueryRow(context.Background(), "SELECT id, organization_id, name FROM users WHERE email = $1", adminEmail)
	if err := row.Scan(&u.ID, &u.OrganizationID, &u.Name); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.integ.SaveGemini(context.Background(), u, integration.GeminiConfig{
		ChatModel: gemini.DefaultChatModel, EmbedModel: gemini.DefaultEmbedModel, APIBase: fake.srv.URL,
	}, "AIza-test-key"); err != nil {
		e.t.Fatal(err)
	}
	// Re-saving from the page keeps the key and the test address, and tests it.
	expect(e.t, admin.post("/settings/ai/gemini", "chat_model", gemini.DefaultChatModel, "embed_model", gemini.DefaultEmbedModel),
		200, "/settings/ai", "Gemini is connected")
}

func (e *env) addFAQ(admin *browser, q, a string) {
	e.t.Helper()
	expect(e.t, admin.post("/knowledge/faq", "question", q, "answer", a), 200, "/knowledge", "being indexed")
}

func (e *env) waitIndexed(admin *browser) {
	e.t.Helper()
	eventually(e.t, "documents indexed", func() bool {
		p := admin.get("/knowledge")
		return !p.has("Indexing…") && p.has("Ready")
	})
}

func enableBot(t *testing.T, admin *browser, channels ...string) {
	t.Helper()
	fields := []string{"ai_name", "Mino", "ai_instructions", ""}
	for _, c := range channels {
		fields = append(fields, c, "1")
	}
	expect(t, admin.post("/settings/ai/bot", fields...), 200, "/settings/ai", "Assistant settings saved")
}

func docxFile(text string) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("word/document.xml")
	_, _ = w.Write([]byte(`<w:document xmlns:w="x"><w:body><w:p><w:r><w:t>` + text + `</w:t></w:r></w:p></w:body></w:document>`))
	_ = zw.Close()
	return buf.Bytes()
}

func (b *browser) upload(path, field, filename string, data []byte, fields ...string) page {
	b.t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile(field, filename)
	_, _ = fw.Write(data)
	for i := 0; i+1 < len(fields); i += 2 {
		_ = mw.WriteField(fields[i], fields[i+1])
	}
	_ = mw.Close()
	req, _ := http.NewRequest(http.MethodPost, b.env.url+path, &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return b.do(req)
}

func TestKnowledgeBaseAndPlayground(t *testing.T) {
	e := newEnv(t)
	admin, _ := e.newAdmin()
	fake := newFakeGemini(t)

	// Before Gemini: the page says what to do; the bot can't be switched on.
	expect(t, admin.get("/knowledge"), 200, "", "Connect Gemini to use the knowledge base")
	expect(t, admin.post("/settings/ai/gemini", "chat_model", "x!", "embed_model", "gemini-embedding-001"), 422, "", "model name")
	expect(t, admin.post("/settings/ai/gemini", "chat_model", gemini.DefaultChatModel, "embed_model", gemini.DefaultEmbedModel), 422, "", "Paste your Gemini API key")
	e.connectGemini(admin, fake)
	page := admin.get("/settings/ai")
	if page.has("AIza-test-key") || !page.has("••••••••") {
		t.Error("API key shown in full")
	}

	// Adding knowledge three ways.
	expect(t, admin.post("/knowledge/faq", "question", "", "answer", "x"), 422, "", "Write the question")
	e.addFAQ(admin, "How long does delivery take?", "Delivery takes 1 to 3 working days in Peninsular Malaysia.")
	expect(t, admin.post("/knowledge/text", "title", "Warranty", "content", "Every device has a 2-year warranty."), 200, "/knowledge", "")
	expect(t, admin.upload("/knowledge/upload", "file", "returns.docx", docxFile("Return within 14 days for a refund.")), 200, "/knowledge", "")
	expect(t, admin.upload("/knowledge/upload", "file", "photo.png", []byte("x")), 422, "", "Only PDF, Word")
	e.waitIndexed(admin)
	kb := admin.get("/knowledge")
	for _, want := range []string{"How long does delivery take?", "Warranty", "returns", "Word document"} {
		if !kb.has(want) {
			t.Errorf("knowledge page missing %q", want)
		}
	}

	// The playground answers from the knowledge base, in either language,
	// shows what it used, and hands over when it doesn't know.
	p := admin.post("/knowledge/playground", "question", "Berapa lama penghantaran?")
	if !p.has("Answers by itself") || !p.has("Delivery takes 1 to 3 working days") || !p.has("· used") {
		t.Errorf("playground answer:\n%s", p.body)
	}
	p = admin.post("/knowledge/playground", "question", "Do you sell bicycles?")
	if !p.has("Hands over to a person") || !p.has("didn&#39;t know the answer") {
		t.Errorf("unknown question:\n%s", p.body)
	}
	p = admin.post("/knowledge/playground", "question", "Can I talk to a person?")
	if !p.has("the customer asked for a person") {
		t.Errorf("person request:\n%s", p.body)
	}

	// Sample content, removal, re-indexing.
	expect(t, admin.post("/knowledge/samples"), 200, "/knowledge", "Added 4 sample documents")
	e.waitIndexed(admin)
	expect(t, admin.get("/knowledge"), 200, "", "Products and prices (sample)")
	var id string
	_ = e.pool.QueryRow(context.Background(), "SELECT id FROM kb_documents WHERE title = 'Warranty'").Scan(&id)
	expect(t, admin.get("/knowledge/"+id), 200, "", "2-year warranty")
	expect(t, admin.post("/knowledge/"+id+"/delete"), 200, "/knowledge", "Removed")
	expect(t, admin.post("/knowledge/reindex"), 200, "/knowledge", "Indexing 6 documents again")
	e.waitIndexed(admin)
	var chunks int
	_ = e.pool.QueryRow(context.Background(), "SELECT count(*) FROM kb_chunks").Scan(&chunks)
	if chunks < 6 {
		t.Errorf("%d chunks after re-indexing", chunks)
	}
	expect(t, admin.get("/audit"), 200, "", "Added to the knowledge base")
	expect(t, admin.get("/audit"), 200, "", "Removed from the knowledge base")

	// Agents can't manage knowledge; supervisors can.
	agent, _ := e.invite(admin, "Ben Tan", "ben@minochat.test", "agent")
	expect(t, agent.get("/knowledge"), 403, "", "")
	expect(t, agent.get("/settings/ai"), 403, "", "")
}

func TestKnowledgeIndexFailure(t *testing.T) {
	e := newEnv(t)
	admin, _ := e.newAdmin()
	fake := newFakeGemini(t)
	e.connectGemini(admin, fake)
	fake.down.Store(true)
	e.addFAQ(admin, "Delivery?", "1 to 3 days.")
	// Gemini keeps saying it's busy: the job retries (status stays
	// "Indexing…"); it doesn't fail on the first try.
	time.Sleep(500 * time.Millisecond)
	expect(t, admin.get("/knowledge"), 200, "", "Indexing…")
	fake.down.Store(false)
	// The retry is scheduled 15 s later; run it now instead of waiting.
	if _, err := e.pool.Exec(context.Background(), "UPDATE river_job SET scheduled_at = now() WHERE state IN ('retryable','scheduled')"); err != nil {
		t.Fatal(err)
	}
	e.waitIndexed(admin)
}

func TestAssistantOnWebchat(t *testing.T) {
	e := newEnv(t)
	admin, _ := e.newAdmin()
	alwaysOpen(t, admin)
	fake := newFakeGemini(t)
	e.connectGemini(admin, fake)
	e.addFAQ(admin, "How long does delivery take?", "Delivery takes 1 to 3 working days in Peninsular Malaysia.")
	e.waitIndexed(admin)
	enableBot(t, admin, "webchat")

	// The widget says an AI assistant answers first.
	v := e.visitor()
	_, page := v.do(http.MethodGet, "/widget/"+company+"/chat", nil)
	if !strings.Contains(page, "Mino, our AI assistant, replies first") {
		t.Error("widget doesn't disclose the AI assistant")
	}

	v.send("Hi, how long does delivery take to KL?")
	eventually(t, "assistant answers in the widget", func() bool {
		th := v.thread()
		return strings.Contains(th, "Delivery takes 1 to 3 working days") && strings.Contains(th, "Mino · AI assistant")
	})
	// Agents see it under the AI tab, with what it was based on; it isn't
	// waiting in Unassigned.
	expect(t, admin.get("/inbox?view=bot"), 200, "", "AI answering")
	if admin.get("/inbox?view=unassigned").has("Visitor ") {
		t.Error("a conversation the assistant is handling shows as unassigned")
	}
	id := firstConversation(t, admin, "bot")
	th := admin.get("/inbox/" + id + "/thread")
	if !th.has("Mino (AI)") || !th.has("Based on: How long does delivery take?") {
		t.Errorf("agent view of the bot answer:\n%s", th.body)
	}
	expect(t, admin.get("/inbox/"+id), 200, "", "Mino (AI) is answering")

	// Asking for a person hands over: the customer is told, agents get a
	// note (which the customer never sees), and it joins Unassigned.
	v.send("Boleh saya cakap dengan orang?")
	eventually(t, "handover", func() bool {
		return admin.get("/inbox?view=unassigned").has("Handed over: the customer asked for a person")
	})
	if th := v.thread(); !strings.Contains(th, "connect you with our team") || strings.Contains(th, "Note for agents") || strings.Contains(th, "Handed over") {
		t.Errorf("widget after handover:\n%s", th)
	}
	expect(t, admin.get("/inbox/"+id+"/thread"), 200, "", "Note for agents:")

	// After the handover, the assistant stays quiet.
	calls := fake.calls.Load()
	v.send("Hello?")
	time.Sleep(600 * time.Millisecond)
	if fake.calls.Load() != calls {
		t.Error("the assistant answered after handing over")
	}
}

func TestAssistantTakeOverDebounceAndOutage(t *testing.T) {
	e := newEnv(t)
	admin, _ := e.newAdmin()
	alwaysOpen(t, admin)
	fake := newFakeGemini(t)
	e.connectGemini(admin, fake)
	e.addFAQ(admin, "What is the price of the smart plug?", "The Mino Smart Plug costs RM59.")
	e.waitIndexed(admin)
	enableBot(t, admin, "webchat")

	// Several quick messages get one answer.
	v := e.visitor()
	v.send("hi")
	v.send("what's the price")
	v.send("of the plug?")
	eventually(t, "one answer", func() bool { return strings.Count(v.thread(), "Mino · AI assistant") == 1 })
	time.Sleep(400 * time.Millisecond)
	if n := strings.Count(v.thread(), "Mino · AI assistant"); n != 1 {
		t.Errorf("%d answers to three quick messages", n)
	}

	// An agent takes over; the assistant stops.
	id := firstConversation(t, admin, "bot")
	expect(t, admin.post("/inbox/"+id+"/takeover", "view", "bot"), 200, "/inbox/"+id, "You&#39;ve taken over")
	expect(t, admin.get("/inbox?view=mine"), 200, "", "Visitor ")
	calls := fake.calls.Load()
	v.send("thanks, and the price of the hub?")
	time.Sleep(600 * time.Millisecond)
	if fake.calls.Load() != calls {
		t.Error("the assistant answered after an agent took over")
	}

	// When Gemini is down, the customer is told in both languages and the
	// conversation goes to the team.
	fake.down.Store(true)
	w := e.visitor()
	w.send("how much is shipping?")
	eventually(t, "fallback handover", func() bool {
		return strings.Contains(w.thread(), "Maaf, saya akan sambungkan anda dengan pasukan kami.")
	})
	expect(t, admin.get("/inbox?view=unassigned"), 200, "", "the assistant couldn&#39;t reach Gemini")
}

func TestAssistantOnWhatsApp(t *testing.T) {
	e := newEnv(t)
	admin, _ := e.newAdmin()
	alwaysOpen(t, admin)
	e.connectSimulator(admin)
	fake := newFakeGemini(t)
	e.connectGemini(admin, fake)
	e.addFAQ(admin, "Which Wi-Fi do devices support?", "Mino devices support 2.4 GHz Wi-Fi only.")
	e.waitIndexed(admin)
	enableBot(t, admin, "webchat", "whatsapp")

	customerSends(t, admin, "60177777777", "Lim", "Does it work with 5 GHz wifi?", "text")
	eventually(t, "assistant answers on WhatsApp", func() bool {
		return strings.Contains(phone(admin, "60177777777"), "Mino devices support 2.4 GHz Wi-Fi only.")
	})
	// A photo can't be read by the assistant, so it hands over.
	customerSends(t, admin, "60177777777", "Lim", "", "image")
	eventually(t, "handover for the photo", func() bool {
		return admin.get("/inbox?view=unassigned").has("the customer sent an attachment")
	})
	_ = io.EOF
}
