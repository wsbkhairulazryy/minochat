package server

// Phase 8: metrics, system health, and privacy (PDPA) tools.

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/wsbkhairulazryy/minochat/internal/auth"
	"github.com/wsbkhairulazryy/minochat/internal/privacy"
	"github.com/wsbkhairulazryy/minochat/internal/report"
	"github.com/wsbkhairulazryy/minochat/web/templates"
)

// ---- metrics -------------------------------------------------------------------------

// observe records a finished request in the metrics.
func (s *Server) observe(r *http.Request, status int, took time.Duration) {
	if s.Metrics == nil {
		return
	}
	route := "other"
	if rc := chi.RouteContext(r.Context()); rc != nil && rc.RoutePattern() != "" {
		route = rc.RoutePattern()
	}
	if status == 0 {
		status = http.StatusOK
	}
	s.Metrics.Requests.WithLabelValues(r.Method, route, strconv.Itoa(status/100)+"xx").Inc()
	if !strings.HasSuffix(route, "/live") {
		s.Metrics.Duration.WithLabelValues(r.Method, route).Observe(took.Seconds())
	}
}

// streamOpened counts open live-update connections; call the returned func
// when the stream ends.
func (s *Server) streamOpened() func() {
	if s.Metrics == nil {
		return func() {}
	}
	s.Metrics.Streams.Inc()
	return s.Metrics.Streams.Dec
}

// handleMetrics serves Prometheus metrics to callers with the token
// ("Authorization: Bearer <METRICS_TOKEN>"). Without a token set it's off.
func (s *Server) handleMetrics() http.Handler {
	if s.Metrics == nil || s.MetricsToken == "" {
		return http.NotFoundHandler()
	}
	inner := promhttp.HandlerFor(s.Metrics.Registry, promhttp.HandlerOpts{})
	want := []byte("Bearer " + s.MetricsToken)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="metrics"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		inner.ServeHTTP(w, r)
	})
}

// ---- system health -----------------------------------------------------------------------

func (s *Server) healthView(r *http.Request) (templates.HealthView, error) {
	h := templates.HealthView{Retention: privacy.RetentionLabel(int(currentOrg(r.Context()).RetentionDays))}
	if s.Watcher == nil {
		return h, nil
	}
	st, err := s.Watcher.Health(r.Context())
	if err != nil {
		return h, err
	}
	h.BackupsExpected = s.Watcher.BackupMaxAge > 0
	h.BackupStale = st.BackupStale
	h.FailedJobs = st.FailedJobs
	if st.OldestWaiting > 2*time.Minute {
		h.OldestWaiting = report.Duration(st.OldestWaiting.Seconds())
	}
	if b := st.LastBackup; b != nil {
		h.LastBackupOK = b.Ok
		h.LastBackup = displayTime(r, b.FinishedAt)
		if b.Ok {
			h.LastBackup += fmt.Sprintf(" · %.1f MB", float64(b.SizeBytes)/1e6)
		} else {
			h.LastBackup += " · failed"
		}
	}
	return h, nil
}

// ---- Settings → Privacy ------------------------------------------------------------------

func (s *Server) privacyView(f templates.Form) templates.PrivacySettingsView {
	v := templates.PrivacySettingsView{Form: f}
	for _, d := range privacy.RetentionChoices {
		v.Retention = append(v.Retention, templates.Option{Value: strconv.Itoa(d), Label: privacy.RetentionLabel(d)})
	}
	return v
}

func (s *Server) handlePrivacySettings(w http.ResponseWriter, r *http.Request) {
	o := currentOrg(r.Context())
	f := templates.Form{Values: map[string]string{"retention": strconv.Itoa(int(o.RetentionDays)), "privacy_url": o.PrivacyUrl}}
	s.render(w, r, http.StatusOK, templates.PrivacySettingsPage(s.privacyView(f)))
}

func (s *Server) handlePrivacySave(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	f := formFrom(r, "retention", "privacy_url")
	days, err := strconv.Atoi(f.Value("retention"))
	if err != nil {
		days = -1
	}
	err = s.Privacy.SaveSettings(ctx, currentUser(ctx), days, f.Value("privacy_url"))
	var fe *auth.FieldError
	if errors.As(err, &fe) {
		f.SetError(fe.Field, fe.Message)
		s.render(w, r, http.StatusUnprocessableEntity, templates.PrivacySettingsPage(s.privacyView(f)))
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.flash(ctx, "Privacy settings saved.")
	s.redirect(w, r, "/settings/privacy")
}

// ---- customer data requests ------------------------------------------------------------------

func (s *Server) handleContactExport(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, ok := s.loadContact(w, r)
	if !ok {
		return
	}
	data, err := s.Privacy.Export(ctx, currentUser(ctx), c.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	name := "customer-data-" + c.ID.String()[:8] + "-" + time.Now().Format("2006-01-02") + ".json"
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(data)
}

func (s *Server) handleContactDelete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, ok := s.loadContact(w, r)
	if !ok {
		return
	}
	if strings.TrimSpace(r.PostFormValue("confirm")) != "DELETE" {
		s.flash(ctx, "Nothing was deleted: type DELETE to confirm.")
		s.redirect(w, r, "/contacts/"+c.ID.String())
		return
	}
	d, err := s.Privacy.DeleteContact(ctx, currentUser(ctx), c.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.flash(ctx, fmt.Sprintf("Deleted the customer's data: %d conversations and %d attachments. %d tickets were kept without their details.", d.Conversations, d.Files, d.Tickets))
	s.redirect(w, r, "/contacts")
}
