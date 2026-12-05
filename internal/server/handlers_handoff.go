package server

// Phase 5: teams, availability, saved replies and the agent's AI helpers.

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/wsbkhairulazryy/minochat/internal/auth"
	"github.com/wsbkhairulazryy/minochat/internal/conversation"
	"github.com/wsbkhairulazryy/minochat/internal/store"
	"github.com/wsbkhairulazryy/minochat/internal/team"
	"github.com/wsbkhairulazryy/minochat/web/templates"
)

// ---- availability ------------------------------------------------------------------

func (s *Server) handleAvailability(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	available := r.PostFormValue("available") == "1"
	if err := s.Conversations.SetAvailability(ctx, currentUser(ctx), available); err != nil {
		s.serverError(w, r, err)
		return
	}
	if available {
		s.flash(ctx, "You're available. New conversations are given to you while MinoChat is open.")
	} else {
		s.flash(ctx, "You're away. You won't get new conversations automatically.")
	}
	// Back to the page they were on (only on this site).
	back := "/inbox"
	if ref := r.Referer(); ref != "" {
		if i := strings.Index(ref, "://"); i >= 0 {
			if j := strings.IndexByte(ref[i+3:], '/'); j >= 0 {
				if p := safeNext(ref[i+3+j:]); p != "/" {
					back = p
				}
			}
		}
	}
	s.redirect(w, r, back)
}

// agentState is available, away or offline.
func agentState(availability store.UserAvailability, online bool) string {
	switch {
	case !online:
		return "offline"
	case availability == store.UserAvailabilityAvailable:
		return "available"
	}
	return "away"
}

// ---- Settings → Teams ----------------------------------------------------------------

func (s *Server) teamsView(r *http.Request, routing templates.Form) (templates.TeamsView, error) {
	ctx := r.Context()
	o := currentOrg(ctx)
	teams, err := s.Teams.List(ctx, o.ID)
	if err != nil {
		return templates.TeamsView{}, err
	}
	v := templates.TeamsView{AutoAssign: o.AutoAssign, RoutingForm: routing}
	if v.RoutingForm.Values == nil {
		v.RoutingForm = templates.Form{Values: map[string]string{"max_chats": strconv.Itoa(int(o.MaxChatsPerAgent))}}
	}
	for _, t := range teams {
		row := templates.TeamRow{ID: t.ID.String(), Name: t.Name, Description: t.Description}
		for _, m := range t.Members {
			row.Members = append(row.Members, m.UserName)
		}
		v.Teams = append(v.Teams, row)
	}
	load, err := s.Queries.ListAgentLoad(ctx, o.ID)
	if err != nil {
		return v, err
	}
	now := time.Now()
	for _, a := range load {
		v.Agents = append(v.Agents, templates.AgentRow{
			Name: a.Name, Role: auth.RoleLabel(a.Role), OpenCount: a.OpenCount,
			State: agentState(a.Availability, conversation.Online(a.LastActiveAt, now)),
		})
	}
	_, gerr := s.Knowledge.Client(ctx, o.ID)
	v.AIReady = gerr == nil
	return v, nil
}

func (s *Server) handleTeams(w http.ResponseWriter, r *http.Request) {
	v, err := s.teamsView(r, templates.Form{})
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, templates.TeamsPage(v))
}

func (s *Server) handleRoutingSave(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	f := formFrom(r, "max_chats")
	n, err := strconv.Atoi(f.Value("max_chats"))
	if err != nil {
		n = 0
	}
	_, err = s.Teams.SaveRouting(ctx, currentUser(ctx), r.PostFormValue("auto_assign") == "1", n)
	var fe *auth.FieldError
	if errors.As(err, &fe) {
		f.SetError(fe.Field, fe.Message)
		v, verr := s.teamsView(r, f)
		if verr != nil {
			s.serverError(w, r, verr)
			return
		}
		s.render(w, r, http.StatusUnprocessableEntity, templates.TeamsPage(v))
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if err := s.queueAssign(r); err != nil {
		s.Log.Warn("queueing assignment failed", "err", err)
	}
	s.flash(ctx, "Automatic assignment saved.")
	s.redirect(w, r, "/settings/teams")
}

func (s *Server) queueAssign(r *http.Request) error {
	_, err := s.Conversations.AssignWaiting(r.Context(), currentOrg(r.Context()).ID)
	return err
}

func (s *Server) teamFormView(r *http.Request, id string, f templates.Form, members map[string]bool) (templates.TeamFormView, error) {
	ctx := r.Context()
	v := templates.TeamFormView{ID: id, Form: f, Members: members}
	users, err := s.Users.List(ctx, currentOrg(ctx).ID)
	if err != nil {
		return v, err
	}
	for _, u := range users {
		if u.Status == store.UserStatusActive {
			v.People = append(v.People, templates.Option{Value: u.ID.String(), Label: u.Name + " · " + auth.RoleLabel(u.Role)})
		}
	}
	return v, nil
}

func (s *Server) handleTeamNew(w http.ResponseWriter, r *http.Request) {
	v, err := s.teamFormView(r, "", templates.Form{}, map[string]bool{})
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, templates.TeamFormPage(v))
}

func (s *Server) loadTeam(w http.ResponseWriter, r *http.Request) (team.Team, bool) {
	ctx := r.Context()
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	var t team.Team
	if err == nil {
		t, err = s.Teams.Get(ctx, currentOrg(ctx).ID, id)
	}
	if err != nil {
		if errors.Is(err, team.ErrNotFound) || id == uuid.Nil {
			s.renderError(w, r, http.StatusNotFound, "Team not found", "It may have been deleted.")
		} else {
			s.serverError(w, r, err)
		}
		return t, false
	}
	return t, true
}

func (s *Server) handleTeamEdit(w http.ResponseWriter, r *http.Request) {
	t, ok := s.loadTeam(w, r)
	if !ok {
		return
	}
	members := map[string]bool{}
	for _, m := range t.Members {
		members[m.UserID.String()] = true
	}
	f := templates.Form{Values: map[string]string{"name": t.Name, "description": t.Description}}
	v, err := s.teamFormView(r, t.ID.String(), f, members)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, templates.TeamFormPage(v))
}

func (s *Server) handleTeamSave(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var id *uuid.UUID
	if chi.URLParam(r, "id") != "" {
		t, ok := s.loadTeam(w, r)
		if !ok {
			return
		}
		id = &t.ID
	}
	_ = r.ParseForm()
	f := formFrom(r, "name", "description")
	in := team.Input{Name: f.Value("name"), Description: f.Value("description")}
	members := map[string]bool{}
	for _, m := range r.PostForm["members"] {
		if uid, err := uuid.Parse(m); err == nil {
			in.Members = append(in.Members, uid)
			members[m] = true
		}
	}
	t, err := s.Teams.Save(ctx, currentUser(ctx), id, in)
	var fe *auth.FieldError
	if errors.As(err, &fe) {
		f.SetError(fe.Field, fe.Message)
		idStr := ""
		if id != nil {
			idStr = id.String()
		}
		v, verr := s.teamFormView(r, idStr, f, members)
		if verr != nil {
			s.serverError(w, r, verr)
			return
		}
		s.render(w, r, http.StatusUnprocessableEntity, templates.TeamFormPage(v))
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	_ = s.queueAssign(r)
	s.flash(ctx, "Saved the "+t.Name+" team.")
	s.redirect(w, r, "/settings/teams")
}

func (s *Server) handleTeamDelete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	t, ok := s.loadTeam(w, r)
	if !ok {
		return
	}
	if err := s.Teams.Delete(ctx, currentUser(ctx), t.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.flash(ctx, "Deleted the "+t.Name+" team. Its conversations are in the general queue.")
	s.redirect(w, r, "/settings/teams")
}

// ---- saved replies ---------------------------------------------------------------------

func (s *Server) handleSavedReplies(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	list, err := s.Conversations.ListReplies(ctx, currentOrg(ctx).ID, q)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	v := templates.SavedRepliesView{Search: q, CanManage: auth.Can(currentUser(ctx).Role, auth.PermRepliesManage)}
	for _, x := range list {
		v.Rows = append(v.Rows, templates.SavedReplyRow{ID: x.ID.String(), Shortcut: x.Shortcut, Body: x.Body})
	}
	s.render(w, r, http.StatusOK, templates.SavedRepliesPage(v))
}

func (s *Server) handleSavedReplyNew(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusOK, templates.SavedReplyFormPage(templates.SavedReplyFormView{}))
}

func (s *Server) loadSavedReply(w http.ResponseWriter, r *http.Request) (store.SavedReply, bool) {
	ctx := r.Context()
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	var x store.SavedReply
	if err == nil {
		x, err = s.Queries.GetSavedReply(ctx, store.GetSavedReplyParams{ID: id, OrganizationID: currentOrg(ctx).ID})
	}
	if err != nil {
		s.renderError(w, r, http.StatusNotFound, "Saved reply not found", "It may have been deleted.")
		return x, false
	}
	return x, true
}

func (s *Server) handleSavedReplyEdit(w http.ResponseWriter, r *http.Request) {
	x, ok := s.loadSavedReply(w, r)
	if !ok {
		return
	}
	s.render(w, r, http.StatusOK, templates.SavedReplyFormPage(templates.SavedReplyFormView{
		ID: x.ID.String(), Form: templates.Form{Values: map[string]string{"shortcut": x.Shortcut, "body": x.Body}},
	}))
}

func (s *Server) handleSavedReplySave(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var id *uuid.UUID
	if chi.URLParam(r, "id") != "" {
		x, ok := s.loadSavedReply(w, r)
		if !ok {
			return
		}
		id = &x.ID
	}
	f := formFrom(r, "shortcut", "body")
	x, err := s.Conversations.SaveReply(ctx, currentUser(ctx), id, conversation.SavedReplyInput{Shortcut: f.Value("shortcut"), Body: r.PostFormValue("body")})
	var fe *auth.FieldError
	if errors.As(err, &fe) {
		f.SetError(fe.Field, fe.Message)
		idStr := ""
		if id != nil {
			idStr = id.String()
		}
		s.render(w, r, http.StatusUnprocessableEntity, templates.SavedReplyFormPage(templates.SavedReplyFormView{ID: idStr, Form: f}))
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.flash(ctx, "Saved /"+x.Shortcut+".")
	s.redirect(w, r, "/replies")
}

func (s *Server) handleSavedReplyDelete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	x, ok := s.loadSavedReply(w, r)
	if !ok {
		return
	}
	if err := s.Conversations.DeleteReply(ctx, currentUser(ctx), x.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.flash(ctx, "Deleted /"+x.Shortcut+".")
	s.redirect(w, r, "/replies")
}

// handleRepliesPicker lists saved replies inside a conversation's composer,
// filled in for this customer.
func (s *Server) handleRepliesPicker(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, ok := s.convID(w, r)
	if !ok {
		return
	}
	u := currentUser(ctx)
	c, err := s.Conversations.Get(ctx, u, id)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	list, err := s.Conversations.ListReplies(ctx, u.OrganizationID, q)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	opts := make([]templates.SavedReplyOption, len(list))
	for i, x := range list {
		opts[i] = templates.SavedReplyOption{
			Shortcut: x.Shortcut,
			Text:     conversation.FillReply(x.Body, c.ContactName, u.Name, currentOrg(ctx).Name),
		}
	}
	s.render(w, r, http.StatusOK, templates.SavedReplyOptions(opts, auth.Can(u.Role, auth.PermRepliesManage), q != ""))
}

// ---- the agent's AI helpers --------------------------------------------------------------

// handleSuggest drafts a reply into the message box.
func (s *Server) handleSuggest(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, ok := s.convID(w, r)
	if !ok {
		return
	}
	cv, err := s.conversationView(r, id)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	sug, err := s.Assistant.Suggest(ctx, currentUser(ctx), id)
	if err != nil {
		s.Log.Warn("suggesting a reply failed", "conversation", id, "err", err)
		msg := "Couldn't write a draft just now. Try again in a moment."
		if strings.Contains(err.Error(), "hasn't written") {
			msg = "The customer hasn't written anything to answer yet."
		}
		w.Header().Set("HX-Retarget", "#suggest-note")
		w.Header().Set("HX-Reswap", "outerHTML")
		s.render(w, r, http.StatusOK, templates.SuggestNote(msg, true))
		return
	}
	note := "A draft from " + cv.BotName + " (AI). Check it, edit it, then send."
	if len(sug.Sources) > 0 {
		note = "A draft from " + cv.BotName + " (AI), based on: " + strings.Join(sug.Sources, ", ") + ". Check it before sending."
	}
	s.render(w, r, http.StatusOK, templates.SuggestResult(cv, sug.Draft, note))
}

// handleSummary writes a fresh AI summary of the conversation.
func (s *Server) handleSummary(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, ok := s.convID(w, r)
	if !ok {
		return
	}
	_, sumErr := s.Assistant.Summarize(ctx, currentUser(ctx), id)
	cv, err := s.conversationView(r, id)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	msg := ""
	if sumErr != nil {
		s.Log.Warn("summarising failed", "conversation", id, "err", sumErr)
		msg = "Couldn't summarise just now. Try again in a moment."
	}
	s.render(w, r, http.StatusOK, templates.SummaryBox(cv, msg))
}

// handleHandBack gives the conversation back to the AI assistant.
func (s *Server) handleHandBack(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, ok := s.convID(w, r)
	if !ok {
		return
	}
	err := s.Conversations.HandBack(ctx, currentUser(ctx), currentOrg(ctx), id)
	switch {
	case errors.Is(err, conversation.ErrBotUnavailable):
		s.flash(ctx, "The AI assistant isn't on for this channel. Turn it on under Settings → AI assistant.")
	case err != nil:
		s.serverError(w, r, err)
		return
	default:
		s.flash(ctx, "The AI assistant will answer the customer's next message.")
	}
	s.redirect(w, r, inboxURL(r, id))
}
