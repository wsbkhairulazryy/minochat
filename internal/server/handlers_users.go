package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/wsbkhairulazryy/minochat/internal/audit"
	"github.com/wsbkhairulazryy/minochat/internal/auth"
	"github.com/wsbkhairulazryy/minochat/internal/store"
	"github.com/wsbkhairulazryy/minochat/internal/user"
	"github.com/wsbkhairulazryy/minochat/web/templates"
)

func userRow(r *http.Request, u store.User, self store.User) templates.UserRow {
	state := string(u.Status)
	if u.Status == store.UserStatusActive && u.PasswordHash == nil {
		state = "invited"
	}
	last := "Never"
	if u.LastLoginAt != nil {
		last = displayTime(r, *u.LastLoginAt)
	}
	return templates.UserRow{
		ID: u.ID.String(), Name: u.Name, Email: u.Email, RoleLabel: auth.RoleLabel(u.Role),
		State: state, TwoFactor: u.TotpEnabledAt != nil, LastLogin: last, IsSelf: u.ID == self.ID,
	}
}

func roleOptions() []templates.RoleOption {
	opts := make([]templates.RoleOption, len(auth.Roles))
	for i, r := range auth.Roles {
		opts[i] = templates.RoleOption{Value: string(r), Label: auth.RoleLabel(r), Description: auth.RoleDescription(r)}
	}
	return opts
}

func (s *Server) handleUsers(w http.ResponseWriter, r *http.Request) {
	me := currentUser(r.Context())
	users, err := s.Users.List(r.Context(), me.OrganizationID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	rows := make([]templates.UserRow, len(users))
	for i, u := range users {
		rows[i] = userRow(r, u, me)
	}
	s.render(w, r, http.StatusOK, templates.UsersPage(rows, auth.Can(me.Role, auth.PermUsersManage)))
}

func (s *Server) handleUserNewForm(w http.ResponseWriter, r *http.Request) {
	f := templates.Form{Values: map[string]string{"role": string(store.UserRoleAgent)}}
	s.render(w, r, http.StatusOK, templates.UserFormPage(templates.UserFormView{CanManage: true, Form: f, Roles: roleOptions()}))
}

func (s *Server) handleUserInvite(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	f := formFrom(r, "name", "email", "role")
	u, err := s.Users.Invite(ctx, currentUser(ctx), user.Input{
		Name: f.Value("name"), Email: f.Value("email"), Role: store.UserRole(f.Value("role")),
	})
	var fe *auth.FieldError
	if errors.As(err, &fe) {
		f.SetError(fe.Field, fe.Message)
		s.render(w, r, http.StatusUnprocessableEntity, templates.UserFormPage(templates.UserFormView{CanManage: true, Form: f, Roles: roleOptions()}))
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.flash(ctx, fmt.Sprintf("Invitation sent to %s.", u.Email))
	s.redirect(w, r, "/users")
}

// loadTarget finds the user named in the URL, within the actor's organization.
func (s *Server) loadTarget(w http.ResponseWriter, r *http.Request) (store.User, bool) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		s.renderError(w, r, http.StatusNotFound, "User not found", "There's no user at this address.")
		return store.User{}, false
	}
	u, err := s.Users.Get(r.Context(), currentUser(r.Context()).OrganizationID, id)
	if errors.Is(err, user.ErrNotFound) {
		s.renderError(w, r, http.StatusNotFound, "User not found", "There's no user at this address.")
		return u, false
	}
	if err != nil {
		s.serverError(w, r, err)
		return u, false
	}
	return u, true
}

func (s *Server) handleUserEditForm(w http.ResponseWriter, r *http.Request) {
	me := currentUser(r.Context())
	u, ok := s.loadTarget(w, r)
	if !ok {
		return
	}
	f := templates.Form{Values: map[string]string{"name": u.Name, "role": string(u.Role)}}
	s.render(w, r, http.StatusOK, templates.UserFormPage(templates.UserFormView{
		Editing: true, CanManage: auth.Can(me.Role, auth.PermUsersManage),
		Row: userRow(r, u, me), Form: f, Roles: roleOptions(),
	}))
}

func (s *Server) handleUserUpdate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	me := currentUser(ctx)
	target, ok := s.loadTarget(w, r)
	if !ok {
		return
	}
	f := formFrom(r, "name", "role")
	_, err := s.Users.Update(ctx, me, target.ID, user.Input{Name: f.Value("name"), Role: store.UserRole(f.Value("role"))})

	var fe *auth.FieldError
	switch {
	case errors.As(err, &fe):
		f.SetError(fe.Field, fe.Message)
	case errors.Is(err, user.ErrSelf):
		f.SetError("role", "You can't change your own role.")
	case errors.Is(err, user.ErrLastAdmin):
		f.SetError("role", "This is the only active admin. Make someone else an admin first.")
	case err != nil:
		s.serverError(w, r, err)
		return
	default:
		s.flash(ctx, "Changes saved.")
		s.redirect(w, r, "/users/"+target.ID.String())
		return
	}
	s.render(w, r, http.StatusUnprocessableEntity, templates.UserFormPage(templates.UserFormView{
		Editing: true, CanManage: true, Row: userRow(r, target, me), Form: f, Roles: roleOptions(),
	}))
}

func (s *Server) handleUserAction(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	me := currentUser(ctx)
	target, ok := s.loadTarget(w, r)
	if !ok {
		return
	}

	var err error
	var done string
	switch chi.URLParam(r, "action") {
	case "disable":
		err, done = s.Users.SetDisabled(ctx, me, target.ID, true), target.Name+" can no longer log in."
	case "enable":
		err, done = s.Users.SetDisabled(ctx, me, target.ID, false), target.Name+" can log in again."
	case "reset-2fa":
		err, done = s.Users.ResetTwoFactor(ctx, me, target.ID), "Two-step login is off for "+target.Name+"."
	case "resend-invite":
		err, done = s.Users.ResendInvite(ctx, me, target.ID), "New invitation sent to "+target.Email+"."
	default:
		s.renderError(w, r, http.StatusNotFound, "Page not found", "We couldn't find that page.")
		return
	}

	switch {
	case errors.Is(err, user.ErrSelf):
		s.flash(ctx, "You can't do that to your own account.")
	case errors.Is(err, user.ErrLastAdmin):
		s.flash(ctx, "This is the only active admin. Make someone else an admin first.")
	case errors.Is(err, user.ErrNotInvited):
		s.flash(ctx, target.Name+" has already set a password.")
	case err != nil:
		s.serverError(w, r, err)
		return
	default:
		s.flash(ctx, done)
	}
	s.redirect(w, r, "/users/"+target.ID.String())
}

// ---- audit log -------------------------------------------------------------

const auditPageSize = 50

func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request) {
	me := currentUser(r.Context())
	before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	entries, err := s.Queries.ListAuditLogs(r.Context(), store.ListAuditLogsParams{
		OrganizationID: me.OrganizationID, BeforeID: before, PageSize: auditPageSize,
	})
	if err != nil {
		s.serverError(w, r, err)
		return
	}

	rows := make([]templates.AuditRow, len(entries))
	for i, e := range entries {
		rows[i] = auditRow(r, e)
	}
	var next int64
	if len(entries) == auditPageSize {
		next = entries[len(entries)-1].ID
	}

	if before > 0 && r.Header.Get("HX-Request") != "" {
		s.render(w, r, http.StatusOK, templates.AuditRows(rows, next))
		return
	}
	s.render(w, r, http.StatusOK, templates.AuditPage(rows, next))
}

func auditRow(r *http.Request, e store.ListAuditLogsRow) templates.AuditRow {
	label := audit.Labels[e.Action]
	if label == "" {
		label = e.Action
	}
	actor := e.ActorName
	if actor == "" {
		actor = "System"
	}
	target := ""
	if e.TargetType == "user" && e.TargetUserName != "" && e.TargetUserName != e.ActorName {
		target = e.TargetUserName
	}
	return templates.AuditRow{
		When: displayTime(r, e.CreatedAt), ISO: e.CreatedAt.UTC().Format(time.RFC3339),
		Actor: actor, Action: label, Target: target, Details: auditDetails(e.Metadata),
		IP: e.Ip, Failed: e.Action == audit.LoginFailed,
	}
}

var reasonLabels = map[string]string{
	"wrong_password":   "wrong password",
	"no_password_yet":  "hasn't accepted their invitation",
	"account_disabled": "account is disabled",
	"wrong_2fa_code":   "wrong two-step code",
	"reused_2fa_code":  "two-step code already used",
}

// auditDetails turns the metadata into a short readable line.
func auditDetails(raw []byte) string {
	var meta map[string]any
	if json.Unmarshal(raw, &meta) != nil || len(meta) == 0 {
		return ""
	}
	var parts []string
	if v, ok := meta["reason"].(string); ok {
		if l := reasonLabels[v]; l != "" {
			v = l
		}
		parts = append(parts, "Reason: "+v)
	}
	if v, ok := meta["method"].(string); ok && v != "password" {
		parts = append(parts, "With "+strings.ReplaceAll(v, "_", " "))
	}
	if v, ok := meta["role"].(string); ok {
		parts = append(parts, "Role: "+auth.RoleLabel(store.UserRole(v)))
	}
	if v, ok := meta["count"].(float64); ok {
		parts = append(parts, fmt.Sprintf("%d devices", int(v)))
	}
	if v, ok := meta["name"].(string); ok {
		parts = append(parts, v)
	}
	if v, ok := meta["secrets_changed"].(string); ok {
		parts = append(parts, "New "+v)
	}
	for _, field := range []string{"name", "role", "timezone", "hours", "welcome", "websites"} {
		if ch, ok := meta[field].(map[string]any); ok {
			from, _ := ch["from"].(string)
			to, _ := ch["to"].(string)
			if field == "role" {
				from, to = auth.RoleLabel(store.UserRole(from)), auth.RoleLabel(store.UserRole(to))
			}
			label := map[string]string{
				"name": "Name", "role": "Role", "timezone": "Time zone", "hours": "Hours",
				"welcome": "Chat welcome", "websites": "Chat websites",
			}[field]
			parts = append(parts, fmt.Sprintf("%s: %s → %s", label, from, to))
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, " · ")
}
