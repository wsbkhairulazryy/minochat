package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/wsbkhairulazryy/minochat/internal/assistant"
	"github.com/wsbkhairulazryy/minochat/internal/auth"
	"github.com/wsbkhairulazryy/minochat/internal/conversation"
	"github.com/wsbkhairulazryy/minochat/internal/gemini"
	"github.com/wsbkhairulazryy/minochat/internal/integration"
	"github.com/wsbkhairulazryy/minochat/internal/knowledge"
	"github.com/wsbkhairulazryy/minochat/internal/org"
	"github.com/wsbkhairulazryy/minochat/internal/store"
	"github.com/wsbkhairulazryy/minochat/web/templates"
)

// ---- Settings → AI assistant -------------------------------------------------------

func (s *Server) aiSettingsView(r *http.Request, gf, bf *templates.Form) (templates.AISettingsView, error) {
	ctx := r.Context()
	o := currentOrg(ctx)
	v := templates.AISettingsView{Webchat: o.AiWebchat, WhatsApp: o.AiWhatsapp}
	g, err := s.Integrations.GeminiFor(ctx, o.ID)
	switch {
	case err == nil:
		v.Connected, v.KeyMask, v.Status, v.LastError = true, integration.Mask(g.APIKey), string(g.Status), g.LastError
		row, _ := s.Queries.GetGeminiIntegration(ctx, o.ID)
		if row.LastCheckedAt != nil {
			v.LastChecked = displayTime(r, *row.LastCheckedAt)
		}
	case !errors.Is(err, integration.ErrNotFound):
		return v, err
	}
	if gf != nil {
		v.GeminiForm = *gf
	} else {
		v.GeminiForm = templates.Form{Values: map[string]string{
			"chat_model":  firstNonEmpty(g.Config.ChatModel, gemini.DefaultChatModel),
			"embed_model": firstNonEmpty(g.Config.EmbedModel, gemini.DefaultEmbedModel),
		}}
	}
	if bf != nil {
		v.BotForm = *bf
	} else {
		v.BotForm = templates.Form{Values: map[string]string{"ai_name": o.AiName, "ai_instructions": o.AiInstructions}}
	}
	counts, err := s.Queries.CountKBDocuments(ctx, o.ID)
	if err != nil {
		return v, err
	}
	v.KBReady, v.KBTotal = counts.Ready, counts.Total
	wa, err := s.Integrations.List(ctx, o.ID)
	if err != nil {
		return v, err
	}
	for _, i := range wa {
		if i.Kind == store.IntegrationKindWhatsapp {
			v.HasWhatsApp = true
		}
	}
	return v, nil
}

func (s *Server) renderAISettings(w http.ResponseWriter, r *http.Request, status int, gf, bf *templates.Form) {
	v, err := s.aiSettingsView(r, gf, bf)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, status, templates.AISettingsPage(v))
}

func (s *Server) handleAISettings(w http.ResponseWriter, r *http.Request) {
	s.renderAISettings(w, r, http.StatusOK, nil, nil)
}

// testGemini makes one small embedding and one short answer, and records
// whether they worked.
func (s *Server) testGemini(ctx context.Context, orgID uuid.UUID, id uuid.UUID) error {
	client, err := s.Knowledge.Client(ctx, orgID)
	if err == nil {
		ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
		defer cancel()
		if _, err = client.Embed(ctx, []string{"test"}, gemini.TaskQuery); err == nil {
			_, err = client.Generate(ctx, gemini.Request{Turns: []gemini.Turn{{Role: "user", Text: "Reply with OK."}}, MaxTokens: 10})
		}
	}
	status, msg := store.IntegrationStatusActive, ""
	if err != nil {
		status, msg = store.IntegrationStatusError, err.Error()
	}
	if serr := s.Integrations.SetStatus(ctx, id, status, msg); serr != nil && err == nil {
		err = serr
	}
	return err
}

func (s *Server) handleGeminiSave(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	gf := formFrom(r, "chat_model", "embed_model")
	g, err := s.Integrations.SaveGemini(ctx, currentUser(ctx), integration.GeminiConfig{
		ChatModel: gf.Value("chat_model"), EmbedModel: gf.Value("embed_model"),
	}, r.PostFormValue("api_key"))
	var fe *auth.FieldError
	if errors.As(err, &fe) {
		gf.SetError(fe.Field, fe.Message)
		s.renderAISettings(w, r, http.StatusUnprocessableEntity, &gf, nil)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if err := s.testGemini(ctx, currentOrg(ctx).ID, g.ID); err != nil {
		s.flash(ctx, "Saved, but Gemini didn't answer. See the message below.")
	} else {
		s.flash(ctx, "Gemini is connected.")
	}
	s.redirect(w, r, "/settings/ai")
}

func (s *Server) handleAIBotSave(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	bf := formFrom(r, "ai_name", "ai_instructions")
	bf.Values["ai_instructions"] = r.PostFormValue("ai_instructions")
	_, err := s.Org.UpdateAI(ctx, currentUser(ctx), currentOrg(ctx), org.AISettings{
		Webchat: r.PostFormValue("webchat") == "1", WhatsApp: r.PostFormValue("whatsapp") == "1",
		Name: bf.Value("ai_name"), Instructions: bf.Value("ai_instructions"),
	})
	var fe *auth.FieldError
	if errors.As(err, &fe) {
		bf.SetError(fe.Field, fe.Message)
		s.renderAISettings(w, r, http.StatusUnprocessableEntity, nil, &bf)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.flash(ctx, "Assistant settings saved. They apply to new conversations.")
	s.redirect(w, r, "/settings/ai")
}

// ---- knowledge base ------------------------------------------------------------------

var sourceLabels = map[store.KbSource]string{
	store.KbSourceFaq: "Question & answer", store.KbSourceText: "Text", store.KbSourcePdf: "PDF", store.KbSourceDocx: "Word document",
}

func (s *Server) knowledgeView(r *http.Request, tab string) (templates.KnowledgeView, error) {
	ctx := r.Context()
	o := currentOrg(ctx)
	if tab != "text" && tab != "file" {
		tab = "faq"
	}
	v := templates.KnowledgeView{Tab: tab}
	docs, err := s.Queries.ListKBDocuments(ctx, o.ID)
	if err != nil {
		return v, err
	}
	for _, d := range docs {
		v.Docs = append(v.Docs, templates.KBDocRow{
			ID: d.ID.String(), Title: d.Title, Source: sourceLabels[d.Source], Status: string(d.Status),
			Error: d.Error, Chunks: d.ChunkCount, Chars: int32(d.Characters), Added: displayTime(r, d.CreatedAt),
		})
		if d.Status == store.KbStatusProcessing {
			v.Processing = true
		}
	}
	_, err = s.Integrations.GeminiFor(ctx, o.ID)
	v.Connected = err == nil
	return v, nil
}

func (s *Server) renderKnowledge(w http.ResponseWriter, r *http.Request, status int, tab string, set func(*templates.KnowledgeView)) {
	v, err := s.knowledgeView(r, tab)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if set != nil {
		set(&v)
	}
	s.render(w, r, status, templates.KnowledgePage(v))
}

func (s *Server) handleKnowledge(w http.ResponseWriter, r *http.Request) {
	s.renderKnowledge(w, r, http.StatusOK, r.URL.Query().Get("tab"), nil)
}

// knowledgeAdded handles the result of adding knowledge in any form.
func (s *Server) knowledgeAdded(w http.ResponseWriter, r *http.Request, tab string, f templates.Form, err error) {
	ctx := r.Context()
	var fe *auth.FieldError
	if errors.As(err, &fe) {
		f.SetError(fe.Field, fe.Message)
		s.renderKnowledge(w, r, http.StatusUnprocessableEntity, tab, func(v *templates.KnowledgeView) {
			switch tab {
			case "text":
				v.TextForm = f
			case "file":
				v.FileForm = f
			default:
				v.FAQForm = f
			}
		})
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.flash(ctx, "Added. It's being indexed and will be ready in a few seconds.")
	s.redirect(w, r, "/knowledge?tab="+tab)
}

func (s *Server) handleKnowledgeFAQ(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	f := formFrom(r, "question")
	f.Values["answer"] = r.PostFormValue("answer")
	_, err := s.Knowledge.AddFAQ(ctx, currentUser(ctx), f.Value("question"), f.Value("answer"))
	s.knowledgeAdded(w, r, "faq", f, err)
}

func (s *Server) handleKnowledgeText(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	f := formFrom(r, "title")
	f.Values["content"] = r.PostFormValue("content")
	_, err := s.Knowledge.Add(ctx, currentUser(ctx), f.Value("title"), f.Value("content"), store.KbSourceText, "")
	s.knowledgeAdded(w, r, "text", f, err)
}

func (s *Server) handleKnowledgeUpload(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	r.Body = http.MaxBytesReader(w, r.Body, knowledge.MaxUploadBytes+1<<20)
	f := templates.Form{Values: map[string]string{}}
	if err := r.ParseMultipartForm(4 << 20); err != nil {
		f.SetError("file", "That file is larger than 10 MB.")
		s.knowledgeAdded(w, r, "file", f, &auth.FieldError{Field: "file", Message: "That file is larger than 10 MB."})
		return
	}
	f.Values["title"] = strings.TrimSpace(r.PostFormValue("title"))
	file, header, err := r.FormFile("file")
	if err != nil {
		s.knowledgeAdded(w, r, "file", f, &auth.FieldError{Field: "file", Message: "Choose a file."})
		return
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, knowledge.MaxUploadBytes+1))
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	_, err = s.Knowledge.Upload(ctx, currentUser(ctx), header.Filename, data, f.Value("title"))
	s.knowledgeAdded(w, r, "file", f, err)
}

func (s *Server) handleKnowledgeSamples(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	n, err := s.Knowledge.AddSamples(ctx, currentUser(ctx))
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.flash(ctx, fmt.Sprintf("Added %d sample documents about Mino.AI, a made-up company. Remove them before going live.", n))
	s.redirect(w, r, "/knowledge")
}

func (s *Server) handleKnowledgeReindex(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	n, err := s.Knowledge.Reindex(ctx, currentUser(ctx))
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.flash(ctx, fmt.Sprintf("Indexing %d documents again.", n))
	s.redirect(w, r, "/knowledge")
}

func (s *Server) loadKBDoc(w http.ResponseWriter, r *http.Request) (store.KbDocument, bool) {
	ctx := r.Context()
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	var d store.KbDocument
	if err == nil {
		d, err = s.Queries.GetKBDocument(ctx, store.GetKBDocumentParams{ID: id, OrganizationID: currentUser(ctx).OrganizationID})
	}
	if err != nil {
		s.renderError(w, r, http.StatusNotFound, "Document not found", "It may have been removed.")
		return d, false
	}
	return d, true
}

func (s *Server) handleKnowledgeDoc(w http.ResponseWriter, r *http.Request) {
	d, ok := s.loadKBDoc(w, r)
	if !ok {
		return
	}
	s.render(w, r, http.StatusOK, templates.KBDocPage(templates.KBDocView{
		Row: templates.KBDocRow{
			ID: d.ID.String(), Title: d.Title, Source: sourceLabels[d.Source], Status: string(d.Status),
			Chunks: d.ChunkCount, Added: displayTime(r, d.CreatedAt),
		},
		Content: d.Content,
	}))
}

func (s *Server) handleKnowledgeDelete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	d, ok := s.loadKBDoc(w, r)
	if !ok {
		return
	}
	if err := s.Knowledge.Delete(ctx, currentUser(ctx), d.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.flash(ctx, "Removed \""+d.Title+"\".")
	s.redirect(w, r, "/knowledge")
}

// ---- playground --------------------------------------------------------------------

func (s *Server) handlePlayground(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	counts, err := s.Queries.CountKBDocuments(ctx, currentOrg(ctx).ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, templates.PlaygroundPage(currentOrg(ctx).AiName, counts.Ready))
}

func (s *Server) handlePlaygroundAsk(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := strings.TrimSpace(r.PostFormValue("question"))
	res := templates.PlaygroundResult{Question: q}
	if q == "" || len([]rune(q)) > 1000 {
		res.Error = "Write a question of up to 1,000 characters."
		s.render(w, r, http.StatusOK, templates.PlaygroundAnswer(res))
		return
	}
	if !s.allow(ctx, "playground:"+currentUser(ctx).ID.String(), 20, time.Minute) {
		res.Error = "That's a lot of questions in a minute. The free Gemini tier has per-minute limits; wait a moment."
		s.render(w, r, http.StatusOK, templates.PlaygroundAnswer(res))
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	out, err := s.Assistant.Answer(ctx, currentOrg(ctx), "webchat", []assistant.Turn{{FromCustomer: true, Text: q}})
	if err != nil {
		res.Error = "The assistant couldn't answer: " + err.Error()
	} else {
		res.Answer, res.Handoff = out.Answer, out.Handoff
		res.Reason = conversation.HandoffReasons[out.Reason]
	}
	used := map[string]bool{}
	for _, h := range out.Used {
		used[h.Title+h.Content] = true
	}
	for _, h := range out.Found {
		snippet := h.Content
		if len([]rune(snippet)) > 280 {
			snippet = string([]rune(snippet)[:280]) + "…"
		}
		res.Sources = append(res.Sources, templates.SourceView{
			Title: h.Title, Snippet: snippet, Score: fmt.Sprintf("%.0f%% match", h.Similarity*100),
			Used: used[h.Title+h.Content], Below: h.Similarity < assistant.MinSimilarity,
		})
	}
	s.render(w, r, http.StatusOK, templates.PlaygroundAnswer(res))
}
