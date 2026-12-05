package server

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/wsbkhairulazryy/minochat/internal/auth"
	"github.com/wsbkhairulazryy/minochat/internal/conversation"
	"github.com/wsbkhairulazryy/minochat/internal/org"
	"github.com/wsbkhairulazryy/minochat/internal/realtime"
	"github.com/wsbkhairulazryy/minochat/internal/store"
	"github.com/wsbkhairulazryy/minochat/web"
	"github.com/wsbkhairulazryy/minochat/web/templates"
)

// Widget routes have no login. Visitors are recognised by a random token
// their browser makes and sends in X-Visitor-Token.

type widgetOrgKey struct{}

func widgetOrg(ctx context.Context) store.Organization {
	o, _ := ctx.Value(widgetOrgKey{}).(store.Organization)
	return o
}

// widgetPages finds the company in the URL and lets its allowed websites
// show these pages in an iframe.
func (s *Server) widgetPages(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		o, err := s.Queries.GetOrganizationBySlug(r.Context(), chi.URLParam(r, "company"))
		if errors.Is(err, pgx.ErrNoRows) {
			http.Error(w, "Unknown company. Check data-company in the chat script.", http.StatusNotFound)
			return
		}
		if err != nil {
			http.Error(w, "Something went wrong", http.StatusInternalServerError)
			return
		}
		ancestors := "*"
		if len(o.WidgetAllowedOrigins) > 0 {
			ancestors = "'self' " + strings.Join(o.WidgetAllowedOrigins, " ")
		}
		h := w.Header()
		h.Del("X-Frame-Options")
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; "+
			"style-src-attr 'unsafe-hashes' 'sha256-47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU='; "+
			"frame-ancestors "+ancestors+"; base-uri 'self'; form-action 'self'")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), widgetOrgKey{}, o)))
	})
}

// handleWidgetScript serves the loader that websites embed.
func handleWidgetScript(w http.ResponseWriter, r *http.Request) {
	b, err := fs.ReadFile(web.Static, "static/widget.js")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/javascript; charset=utf-8")
	h.Set("Cache-Control", "public, max-age=300")
	h.Set("Cross-Origin-Resource-Policy", "cross-origin")
	_, _ = w.Write(b)
}

func (s *Server) handleWidgetPage(w http.ResponseWriter, r *http.Request) {
	o := widgetOrg(r.Context())
	s.render(w, r, http.StatusOK, templates.WidgetPage(templates.WidgetView{
		Company: o.Name,
		Base:    "/widget/" + o.Slug,
		Open:    org.IsOpen(o, time.Now()),
		Hours:   org.DescribeHours(org.FromStore(o)) + " (" + org.ZoneLabel(o.Timezone) + ")",
		AIName:  s.widgetAIName(r.Context(), o),

		PrivacyURL: o.PrivacyUrl,
	}))
}

// widgetAIName is the assistant's name if it answers website chats.
func (s *Server) widgetAIName(ctx context.Context, o store.Organization) string {
	if !o.AiWebchat {
		return ""
	}
	if _, err := s.Integrations.GeminiFor(ctx, o.ID); err != nil {
		return ""
	}
	return o.AiName
}

func visitorToken(r *http.Request) (string, bool) {
	t := r.Header.Get("X-Visitor-Token")
	if t == "" {
		t = r.URL.Query().Get("token")
	}
	return t, conversation.ValidVisitorToken(t)
}

func (s *Server) widgetThread(r *http.Request, token string) (templates.WidgetThreadView, error) {
	o := widgetOrg(r.Context())
	th, err := s.Conversations.VisitorThread(r.Context(), o, token)
	v := templates.WidgetThreadView{Welcome: o.WidgetWelcome, Company: o.Name, NewVisitor: th.Contact == nil}
	if err != nil || th.Conversation == nil {
		return v, err
	}
	v.Closed = th.Conversation.Status == store.ConversationStatusClosed
	v.Base = "/widget/" + o.Slug
	if c := th.Conversation; v.Closed && c.CsatRequestedAt != nil && time.Since(*c.CsatRequestedAt) < conversation.CSATWindow {
		rated, err := s.Queries.HasCSATResponse(r.Context(), c.ID)
		if err != nil {
			return v, err
		}
		v.AskRating = !rated
	}
	v.Messages = messageViews(r.WithContext(context.WithValue(r.Context(), orgKey{}, o)), th.Messages, "You", true, o.Name)
	if n := len(th.Messages); n > 0 && !v.Closed && th.Conversation.FlowID != nil {
		if last := th.Messages[n-1]; last.Sender == store.MessageSenderBot && len(last.Options) > 0 {
			v.Choices = last.Options
		}
	}
	return v, nil
}

func (s *Server) handleWidgetThread(w http.ResponseWriter, r *http.Request) {
	token, ok := visitorToken(r)
	if !ok {
		http.Error(w, "missing visitor token", http.StatusBadRequest)
		return
	}
	v, err := s.widgetThread(r, token)
	if err != nil {
		s.Log.Error("widget thread failed", "err", err)
		http.Error(w, "Something went wrong", http.StatusInternalServerError)
		return
	}
	s.render(w, r, http.StatusOK, templates.WidgetThread(v))
}

func (s *Server) handleWidgetMessage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	token, ok := visitorToken(r)
	if !ok {
		http.Error(w, "missing visitor token", http.StatusBadRequest)
		return
	}
	fail := func(status int, msg string) {
		v, err := s.widgetThread(r, token)
		if err != nil {
			http.Error(w, "Something went wrong", http.StatusInternalServerError)
			return
		}
		v.Error = msg
		s.render(w, r, status, templates.WidgetThread(v))
	}

	if !s.allow(ctx, "widget:ip:"+clientIP(r), 20, time.Minute) ||
		!s.allow(ctx, "widget:visitor:"+conversation.VisitorID(token), 10, time.Minute) {
		fail(http.StatusTooManyRequests, "You're sending messages very quickly. Wait a minute, then try again.")
		return
	}

	_, err := s.Conversations.ReceiveWebchat(ctx, widgetOrg(ctx), token, conversation.VisitorMessage{
		Name: r.PostFormValue("name"), Email: r.PostFormValue("email"), Body: r.PostFormValue("body"),
	})
	var fe *auth.FieldError
	switch {
	case errors.As(err, &fe):
		fail(http.StatusUnprocessableEntity, fe.Message)
		return
	case err != nil:
		s.Log.Error("widget message failed", "err", err)
		fail(http.StatusUnprocessableEntity, "Your message wasn't sent. Please try again.")
		return
	}
	v, err := s.widgetThread(r, token)
	if err != nil {
		http.Error(w, "Something went wrong", http.StatusInternalServerError)
		return
	}
	s.render(w, r, http.StatusOK, templates.WidgetThread(v))
}

// handleWidgetLive streams replies to a visitor. A visitor who hasn't
// written yet gets 204, which ends the stream until they do.
func (s *Server) handleWidgetLive(w http.ResponseWriter, r *http.Request) {
	token, ok := visitorToken(r)
	if !ok {
		http.Error(w, "missing visitor token", http.StatusBadRequest)
		return
	}
	th, err := s.Conversations.VisitorThread(r.Context(), widgetOrg(r.Context()), token)
	if err != nil {
		http.Error(w, "Something went wrong", http.StatusInternalServerError)
		return
	}
	if th.Contact == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	s.stream(w, r, []string{realtime.ContactTopic(th.Contact.ID.String())}, nil)
}

// allow counts an attempt against a rate limit.
func (s *Server) allow(ctx context.Context, key string, limit int, window time.Duration) bool {
	ok, err := s.Limiter.Hit(ctx, key, limit, window)
	if err != nil {
		s.Log.Warn("rate limiter unavailable", "err", err)
	}
	return ok
}
