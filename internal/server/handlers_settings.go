package server

import (
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/wsbkhairulazryy/minochat/internal/audit"
	"github.com/wsbkhairulazryy/minochat/internal/auth"
	"github.com/wsbkhairulazryy/minochat/internal/org"
	"github.com/wsbkhairulazryy/minochat/internal/store"
	"github.com/wsbkhairulazryy/minochat/web/templates"
)

// displayTime formats a time in the organization's time zone.
func displayTime(r *http.Request, t time.Time) string {
	return t.In(org.Location(currentOrg(r.Context()).Timezone)).Format("2 Jan 2006, 15:04")
}

// ---- company settings ------------------------------------------------------

func (s *Server) settingsView(r *http.Request, f templates.Form, days []int16, wf *templates.Form) templates.SettingsView {
	o := currentOrg(r.Context())
	v := settingsView(f, days)
	if wf != nil {
		v.WidgetForm = *wf
	} else {
		v.WidgetForm = templates.Form{Values: map[string]string{
			"welcome": o.WidgetWelcome, "origins": strings.Join(o.WidgetAllowedOrigins, "\n"),
		}}
	}
	v.CSAT = o.CsatEnabled
	v.EmbedCode = `<script src="` + strings.TrimRight(s.BaseURL, "/") + `/widget.js" data-company="` + o.Slug + `" async></script>`
	return v
}

func settingsView(f templates.Form, days []int16) templates.SettingsView {
	set := map[int]bool{}
	for _, d := range days {
		set[int(d)] = true
	}
	zones := org.TimeZones
	if tz := f.Value("timezone"); tz != "" && !slices.Contains(zones, tz) {
		zones = append([]string{tz}, zones...)
	}
	return templates.SettingsView{Form: f, Days: set, Weekdays: org.Weekdays, TimeZones: zones}
}

func (s *Server) handleSettingsForm(w http.ResponseWriter, r *http.Request) {
	cur := org.FromStore(currentOrg(r.Context()))
	f := templates.Form{Values: map[string]string{
		"name": cur.Name, "timezone": cur.TimeZone, "open": cur.Open, "close": cur.Close,
	}}
	s.render(w, r, http.StatusOK, templates.SettingsPage(s.settingsView(r, f, cur.Days, nil)))
}

func (s *Server) handleWebsiteChatForm(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusOK, templates.WebsiteChatPage(s.settingsView(r, templates.Form{}, nil, nil)))
}

func (s *Server) handleWidgetSettings(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	wf := formFrom(r, "welcome", "origins")
	_, err := s.Org.UpdateWidget(ctx, currentUser(ctx), currentOrg(ctx), wf.Value("welcome"), wf.Value("origins"))
	var fe *auth.FieldError
	if errors.As(err, &fe) {
		wf.SetError(fe.Field, fe.Message)
		s.render(w, r, http.StatusUnprocessableEntity, templates.WebsiteChatPage(s.settingsView(r, templates.Form{}, nil, &wf)))
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.flash(ctx, "Website chat settings saved.")
	s.redirect(w, r, "/settings/website-chat")
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	f := formFrom(r, "name", "timezone", "open", "close")
	var days []int16
	for _, v := range r.PostForm["days"] {
		if d, err := strconv.Atoi(v); err == nil && d >= 1 && d <= 7 {
			days = append(days, int16(d))
		}
	}

	_, err := s.Org.Update(ctx, currentUser(ctx), currentOrg(ctx), org.Settings{
		Name: f.Value("name"), TimeZone: f.Value("timezone"), Days: days,
		Open: f.Value("open"), Close: f.Value("close"),
	})
	var fe *auth.FieldError
	if errors.As(err, &fe) {
		f.SetError(fe.Field, fe.Message)
		s.render(w, r, http.StatusUnprocessableEntity, templates.SettingsPage(s.settingsView(r, f, days, nil)))
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.flash(ctx, "Settings saved.")
	s.redirect(w, r, "/settings")
}

// ---- devices ---------------------------------------------------------------

func (s *Server) sessionRows(r *http.Request) ([]templates.SessionRow, error) {
	ctx := r.Context()
	list, err := s.Queries.ListLiveUserSessions(ctx, currentUser(ctx).ID)
	if err != nil {
		return nil, err
	}
	cur := currentSession(ctx).ID
	rows := make([]templates.SessionRow, len(list))
	for i, us := range list {
		rows[i] = templates.SessionRow{
			ID: us.ID.String(), Device: describeDevice(us.UserAgent), IP: us.Ip,
			LastActive: displayTime(r, us.LastSeenAt), Started: displayTime(r, us.CreatedAt),
			Current: us.ID == cur,
		}
	}
	// This device first.
	slices.SortStableFunc(rows, func(a, b templates.SessionRow) int {
		switch {
		case a.Current == b.Current:
			return 0
		case a.Current:
			return -1
		}
		return 1
	})
	return rows, nil
}

func (s *Server) handleRevokeSession(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := currentUser(ctx)
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil || id == currentSession(ctx).ID {
		s.redirect(w, r, "/account")
		return
	}
	n, err := s.Queries.RevokeUserSession(ctx, store.RevokeUserSessionParams{ID: id, UserID: u.ID})
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if n > 0 {
		if err := audit.Record(ctx, s.Queries, audit.Entry{OrgID: u.OrganizationID, ActorID: &u.ID, Action: audit.SessionRevoked}); err != nil {
			s.serverError(w, r, err)
			return
		}
		s.flash(ctx, "That device is logged out.")
	}
	s.redirect(w, r, "/account")
}

func (s *Server) handleRevokeOtherSessions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := currentUser(ctx)
	n, err := s.Queries.RevokeOtherUserSessions(ctx, store.RevokeOtherUserSessionsParams{UserID: u.ID, ID: currentSession(ctx).ID})
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if n > 0 {
		if err := audit.Record(ctx, s.Queries, audit.Entry{
			OrgID: u.OrganizationID, ActorID: &u.ID, Action: audit.SessionsRevoked,
			Meta: map[string]any{"count": n},
		}); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	s.flash(ctx, "You're logged out of all other devices.")
	s.redirect(w, r, "/account")
}

// describeDevice turns a browser's user agent into "Chrome on Windows".
func describeDevice(ua string) string {
	browser := "Unknown browser"
	switch {
	case strings.Contains(ua, "Edg/"):
		browser = "Edge"
	case strings.Contains(ua, "OPR/"):
		browser = "Opera"
	case strings.Contains(ua, "SamsungBrowser/"):
		browser = "Samsung Internet"
	case strings.Contains(ua, "Firefox/") || strings.Contains(ua, "FxiOS/"):
		browser = "Firefox"
	case strings.Contains(ua, "Chrome/") || strings.Contains(ua, "CriOS/"):
		browser = "Chrome"
	case strings.Contains(ua, "Safari/"):
		browser = "Safari"
	}
	osName := ""
	switch {
	case strings.Contains(ua, "iPhone"):
		osName = "iPhone"
	case strings.Contains(ua, "iPad"):
		osName = "iPad"
	case strings.Contains(ua, "Android"):
		osName = "Android"
	case strings.Contains(ua, "Windows"):
		osName = "Windows"
	case strings.Contains(ua, "Mac OS X") || strings.Contains(ua, "Macintosh"):
		osName = "macOS"
	case strings.Contains(ua, "CrOS"):
		osName = "ChromeOS"
	case strings.Contains(ua, "Linux"):
		osName = "Linux"
	}
	if osName == "" {
		return browser
	}
	return browser + " on " + osName
}
