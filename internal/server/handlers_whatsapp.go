package server

import (
	"crypto/subtle"
	"errors"
	"io"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/wsbkhairulazryy/minochat/internal/integration"
	"github.com/wsbkhairulazryy/minochat/internal/platform/storage"
	"github.com/wsbkhairulazryy/minochat/internal/store"
	"github.com/wsbkhairulazryy/minochat/internal/whatsapp"
)

// maxWebhookBody is far more than Meta sends (batches are small).
const maxWebhookBody = 5 << 20

func (s *Server) webhookIntegration(w http.ResponseWriter, r *http.Request) (integration.WhatsApp, bool) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	var wa integration.WhatsApp
	if err == nil {
		wa, err = s.Integrations.WhatsAppByID(r.Context(), uuid.Nil, id)
	}
	if errors.Is(err, integration.ErrNotFound) || id == uuid.Nil {
		http.Error(w, "unknown webhook", http.StatusNotFound)
		return wa, false
	}
	if err != nil {
		s.Log.Error("webhook: load integration", "err", err)
		http.Error(w, "temporary problem", http.StatusInternalServerError)
		return wa, false
	}
	return wa, true
}

// handleWhatsAppVerify answers Meta's check when the webhook is set up:
// echo hub.challenge if hub.verify_token matches.
func (s *Server) handleWhatsAppVerify(w http.ResponseWriter, r *http.Request) {
	wa, ok := s.webhookIntegration(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	token := q.Get("hub.verify_token")
	if q.Get("hub.mode") != "subscribe" || wa.Secrets.VerifyToken == "" ||
		subtle.ConstantTimeCompare([]byte(token), []byte(wa.Secrets.VerifyToken)) != 1 {
		http.Error(w, "verification failed", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "text/plain")
	_, _ = io.WriteString(w, q.Get("hub.challenge"))
}

// handleWhatsAppWebhook receives messages and delivery statuses. It checks
// Meta's signature, stores the delivery for background processing, and
// answers 200 straight away (Meta retries if it doesn't get one quickly).
func (s *Server) handleWhatsAppWebhook(w http.ResponseWriter, r *http.Request) {
	wa, ok := s.webhookIntegration(w, r)
	if !ok {
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBody+1))
	if err != nil || len(body) > maxWebhookBody {
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		return
	}
	if !whatsapp.VerifySignature(wa.Secrets.AppSecret, body, r.Header.Get("X-Hub-Signature-256")) {
		s.Log.Warn("webhook: bad signature", "integration", wa.ID, "ip", clientIP(r))
		http.Error(w, "bad signature", http.StatusUnauthorized)
		return
	}
	if err := s.Conversations.QueueWebhook(r.Context(), wa.ID, body); err != nil {
		s.Log.Error("webhook: queue", "err", err)
		http.Error(w, "temporary problem", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// inlineTypes may be shown in the page; anything else is downloaded, so an
// uploaded HTML or SVG file can never run in our site.
var inlineTypes = map[string]bool{
	"image/jpeg": true, "image/png": true, "image/webp": true, "image/gif": true,
	"audio/ogg": true, "audio/mpeg": true, "audio/mp4": true, "audio/aac": true, "audio/amr": true,
	"video/mp4": true, "video/3gpp": true,
}

// handleMedia serves an attachment to agents of the same organization.
func (s *Server) handleMedia(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	m, err := s.Queries.GetMessage(ctx, store.GetMessageParams{ID: id, OrganizationID: currentUser(ctx).OrganizationID})
	if err != nil || m.MediaKey == "" {
		http.NotFound(w, r)
		return
	}
	f, size, err := s.Files.Get(ctx, m.MediaKey)
	if errors.Is(err, storage.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	defer f.Close()

	ctype, _, _ := mime.ParseMediaType(m.MediaMime)
	h := w.Header()
	h.Set("Content-Length", strconv.FormatInt(size, 10))
	h.Set("Cache-Control", "private, max-age=86400")
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	if inlineTypes[ctype] {
		h.Set("Content-Type", ctype)
	} else {
		name := path.Base(strings.ReplaceAll(m.MediaFilename, "\\", "/"))
		if name == "" || name == "." || name == "/" {
			name = "attachment"
		}
		h.Set("Content-Type", "application/octet-stream")
		h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	}
	_, _ = io.Copy(w, f)
}
