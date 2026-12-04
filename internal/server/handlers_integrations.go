package server

import (
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/wsbkhairulazryy/minochat/internal/audit"
	"github.com/wsbkhairulazryy/minochat/internal/auth"
	"github.com/wsbkhairulazryy/minochat/internal/integration"
	"github.com/wsbkhairulazryy/minochat/internal/store"
	"github.com/wsbkhairulazryy/minochat/web/templates"
)

func (s *Server) handleIntegrations(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	list, err := s.Integrations.List(ctx, currentUser(ctx).OrganizationID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	var rows []templates.IntegrationRow
	for _, row := range list {
		if row.Kind != store.IntegrationKindWhatsapp {
			continue
		}
		wa, err := s.Integrations.WhatsAppByID(ctx, row.OrganizationID, row.ID)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		ir := templates.IntegrationRow{
			ID: row.ID.String(), Kind: "WhatsApp", Name: row.Name, Status: string(row.Status), LastError: row.LastError,
			Detail: firstNonEmpty(wa.Config.DisplayNumber, "Phone number ID "+wa.Config.PhoneNumberID),
		}
		if row.LastCheckedAt != nil {
			ir.LastChecked = displayTime(r, *row.LastCheckedAt)
		}
		rows = append(rows, ir)
	}
	s.render(w, r, http.StatusOK, templates.IntegrationsPage(rows, s.Options.Simulator))
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func (s *Server) whatsAppFormView(r *http.Request, wa integration.WhatsApp, f templates.Form) templates.WhatsAppFormView {
	v := templates.WhatsAppFormView{Form: f}
	if wa.ID == uuid.Nil {
		return v
	}
	row, _ := s.Queries.GetIntegration(r.Context(), store.GetIntegrationParams{ID: wa.ID, OrganizationID: wa.OrganizationID})
	v.ID = wa.ID.String()
	v.TokenMask = integration.Mask(wa.Secrets.AccessToken)
	v.SecretMask = integration.Mask(wa.Secrets.AppSecret)
	v.WebhookURL = strings.TrimRight(s.BaseURL, "/") + "/webhooks/whatsapp/" + wa.ID.String()
	v.VerifyToken = wa.Secrets.VerifyToken
	v.Status = string(row.Status)
	v.LastError = row.LastError
	v.DisplayNumber = wa.Config.DisplayNumber
	if row.LastCheckedAt != nil {
		v.LastChecked = displayTime(r, *row.LastCheckedAt)
	}
	return v
}

func formFromWhatsApp(wa integration.WhatsApp) templates.Form {
	return templates.Form{Values: map[string]string{
		"name": wa.Name, "phone_number_id": wa.Config.PhoneNumberID, "waba_id": wa.Config.WABAID,
		"api_version": wa.Config.APIVersion, "api_base": wa.Config.APIBase,
	}}
}

func (s *Server) handleWhatsAppNew(w http.ResponseWriter, r *http.Request) {
	f := templates.Form{Values: map[string]string{
		"name": "WhatsApp", "api_version": integration.DefaultGraphVersion, "api_base": integration.DefaultGraphBase,
	}}
	s.render(w, r, http.StatusOK, templates.WhatsAppFormPage(s.whatsAppFormView(r, integration.WhatsApp{}, f)))
}

func (s *Server) loadWhatsApp(w http.ResponseWriter, r *http.Request) (integration.WhatsApp, bool) {
	ctx := r.Context()
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	var wa integration.WhatsApp
	if err == nil {
		wa, err = s.Integrations.WhatsAppByID(ctx, currentUser(ctx).OrganizationID, id)
	}
	if err != nil {
		if errors.Is(err, integration.ErrNotFound) || id == uuid.Nil {
			s.renderError(w, r, http.StatusNotFound, "Integration not found", "It may have been removed.")
		} else {
			s.serverError(w, r, err)
		}
		return wa, false
	}
	return wa, true
}

func (s *Server) handleWhatsAppEdit(w http.ResponseWriter, r *http.Request) {
	wa, ok := s.loadWhatsApp(w, r)
	if !ok {
		return
	}
	s.render(w, r, http.StatusOK, templates.WhatsAppFormPage(s.whatsAppFormView(r, wa, formFromWhatsApp(wa))))
}

// handleWhatsAppSave creates (no id in the URL) or updates a connection.
func (s *Server) handleWhatsAppSave(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var existing integration.WhatsApp
	id := uuid.Nil
	if chi.URLParam(r, "id") != "" {
		var ok bool
		if existing, ok = s.loadWhatsApp(w, r); !ok {
			return
		}
		id = existing.ID
	}
	f := formFrom(r, "name", "phone_number_id", "waba_id", "api_version", "api_base")
	wa, err := s.Integrations.SaveWhatsApp(ctx, currentUser(ctx), id, integration.WhatsAppInput{
		Name: f.Value("name"),
		Config: integration.WhatsAppConfig{
			PhoneNumberID: f.Value("phone_number_id"), WABAID: f.Value("waba_id"),
			APIVersion: f.Value("api_version"), APIBase: f.Value("api_base"),
		},
		AccessToken: r.PostFormValue("access_token"), AppSecret: r.PostFormValue("app_secret"),
	})
	var fe *auth.FieldError
	if errors.As(err, &fe) {
		f.SetError(fe.Field, fe.Message)
		s.render(w, r, http.StatusUnprocessableEntity, templates.WhatsAppFormPage(s.whatsAppFormView(r, existing, f)))
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	// Check the details straight away, so mistakes show up now.
	if _, terr := s.Conversations.TestWhatsApp(ctx, wa); terr != nil {
		s.flash(ctx, "Saved, but the connection test failed. See the message below.")
	} else {
		s.flash(ctx, "Saved and connected. Now paste the webhook details into your Meta app.")
	}
	s.redirect(w, r, "/settings/integrations/"+wa.ID.String())
}

func (s *Server) handleWhatsAppTest(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	wa, ok := s.loadWhatsApp(w, r)
	if !ok {
		return
	}
	p, err := s.Conversations.TestWhatsApp(ctx, wa)
	if err != nil {
		s.flash(ctx, "The connection test failed. See the message below.")
	} else {
		s.flash(ctx, "Connected to "+firstNonEmpty(p.VerifiedName, "WhatsApp")+" ("+p.DisplayPhoneNumber+").")
		if p.DisplayPhoneNumber != "" && p.DisplayPhoneNumber != wa.Config.DisplayNumber {
			wa.Config.DisplayNumber = p.DisplayPhoneNumber
			if _, err := s.Integrations.SaveWhatsApp(ctx, currentUser(ctx), wa.ID, integration.WhatsAppInput{Name: wa.Name, Config: wa.Config}); err != nil {
				s.Log.Warn("saving display number failed", "err", err)
			}
		}
	}
	s.redirect(w, r, "/settings/integrations/"+wa.ID.String())
}

func (s *Server) handleWhatsAppToggle(enable bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		u := currentUser(ctx)
		wa, ok := s.loadWhatsApp(w, r)
		if !ok {
			return
		}
		status, action, msg := store.IntegrationStatusDisabled, "integration.disabled", "WhatsApp turned off. New messages are ignored and replies can't be sent."
		if enable {
			status, action, msg = store.IntegrationStatusActive, "integration.enabled", "WhatsApp turned on."
		}
		if err := s.Integrations.SetStatus(ctx, wa.ID, status, ""); err != nil {
			s.serverError(w, r, err)
			return
		}
		if err := audit.Record(ctx, s.Queries, audit.Entry{
			OrgID: u.OrganizationID, ActorID: &u.ID, Action: action, TargetType: "integration", TargetID: wa.ID.String(),
			Meta: map[string]any{"name": wa.Name},
		}); err != nil {
			s.serverError(w, r, err)
			return
		}
		s.flash(ctx, msg)
		s.redirect(w, r, "/settings/integrations/"+wa.ID.String())
	}
}
