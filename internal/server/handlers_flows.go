package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/wsbkhairulazryy/minochat/internal/auth"
	"github.com/wsbkhairulazryy/minochat/internal/flow"
	"github.com/wsbkhairulazryy/minochat/web/templates"
)

func (s *Server) handleFlows(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	list, err := s.Flows.List(ctx, currentOrg(ctx).ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	v := templates.FlowsView{AtLimit: len(list) >= flow.MaxFlows}
	for _, f := range list {
		v.Flows = append(v.Flows, templates.FlowSummary{ID: f.ID.String(), Name: f.Name, Enabled: f.Enabled, Summary: f.Summary(),
			Started: f.Stats.Started, Finished: f.Stats.Finished, HandedOver: f.Stats.HandedOver})
	}
	s.render(w, r, http.StatusOK, templates.FlowsPage(v))
}

func (s *Server) handleFlowNew(w http.ResponseWriter, r *http.Request) {
	f := flow.Flow{Enabled: false, Trigger: flow.TriggerNew,
		Steps: []flow.Step{{ID: "s1", Kind: flow.KindMenu, Options: []flow.Option{{}, {}}}}}
	if r.URL.Query().Get("template") == "main" {
		f = flow.MainMenu()
	}
	s.renderFlowEditor(w, r, http.StatusOK, f, templates.Form{}, nil)
}

func (s *Server) loadFlow(w http.ResponseWriter, r *http.Request) (flow.Flow, bool) {
	ctx := r.Context()
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	var f flow.Stored
	if err == nil {
		f, err = s.Flows.Get(ctx, currentOrg(ctx).ID, id)
	}
	if err != nil {
		if errors.Is(err, flow.ErrNotFound) || id == uuid.Nil {
			s.renderError(w, r, http.StatusNotFound, "Chat menu not found", "It may have been deleted.")
		} else {
			s.serverError(w, r, err)
		}
		return flow.Flow{}, false
	}
	return f.Flow, true
}

func (s *Server) handleFlowEdit(w http.ResponseWriter, r *http.Request) {
	f, ok := s.loadFlow(w, r)
	if !ok {
		return
	}
	s.renderFlowEditor(w, r, http.StatusOK, f, templates.Form{}, nil)
}

// flowFromForm reads the editor without checking it.
func flowFromForm(r *http.Request) flow.Flow {
	_ = r.ParseForm()
	f := flow.Flow{
		Name:     strings.TrimSpace(r.PostFormValue("name")),
		Enabled:  r.PostFormValue("enabled") == "1",
		Trigger:  r.PostFormValue("trigger"),
		Channel:  r.PostFormValue("channel"),
		Keywords: []string{r.PostFormValue("keywords")},
	}
	if f.Trigger != flow.TriggerKeyword {
		f.Trigger = flow.TriggerNew
	}
	if id, err := uuid.Parse(r.PostFormValue("id")); err == nil {
		f.ID = id
	}
	pf := r.PostForm
	at := func(name string, i int) string {
		if i < len(pf[name]) {
			return pf[name][i]
		}
		return ""
	}
	for i, id := range pf["step_id"] {
		f.Steps = append(f.Steps, flow.Step{
			ID: id, Kind: at("step_kind", i), Text: at("step_text", i), Save: at("step_save", i),
			Check: at("step_check", i), Next: at("step_next", i), Team: at("step_team", i),
		})
	}
	for j, sid := range pf["opt_step"] {
		for i := range f.Steps {
			if f.Steps[i].ID == sid {
				f.Steps[i].Options = append(f.Steps[i].Options, flow.Option{Label: at("opt_label", j), Next: at("opt_next", j)})
			}
		}
	}
	return f
}

type previewState struct {
	State flow.State `json:"state"`
	Ended string     `json:"ended,omitempty"`
}

func (s *Server) handleFlowRedraw(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	f := flowFromForm(r)
	if f.ID != uuid.Nil {
		if _, err := s.Flows.Get(ctx, currentOrg(ctx).ID, f.ID); err != nil {
			s.renderError(w, r, http.StatusNotFound, "Chat menu not found", "It may have been deleted.")
			return
		}
	}
	do := r.PostFormValue("do")
	idx := func(prefix string) []int {
		var out []int
		for _, p := range strings.Split(strings.TrimPrefix(do, prefix), ":") {
			n, err := strconv.Atoi(p)
			if err != nil {
				return nil
			}
			out = append(out, n)
		}
		return out
	}
	var prev *preview
	switch {
	case do == "add_step" && len(f.Steps) < flow.MaxSteps:
		f.Steps = append(f.Steps, flow.Step{ID: f.NewStepID(), Kind: flow.KindMessage})
	case strings.HasPrefix(do, "del_step:"):
		if n := idx("del_step:"); len(n) == 1 && n[0] >= 0 && n[0] < len(f.Steps) && len(f.Steps) > 1 {
			gone := f.Steps[n[0]].ID
			f.Steps = append(f.Steps[:n[0]], f.Steps[n[0]+1:]...)
			for i := range f.Steps { // nothing leads to a removed step
				if f.Steps[i].Next == gone {
					f.Steps[i].Next = ""
				}
				for j := range f.Steps[i].Options {
					if f.Steps[i].Options[j].Next == gone {
						f.Steps[i].Options[j].Next = ""
					}
				}
			}
		}
	case strings.HasPrefix(do, "up:"), strings.HasPrefix(do, "down:"):
		up := strings.HasPrefix(do, "up:")
		n := idx(map[bool]string{true: "up:", false: "down:"}[up])
		if len(n) == 1 {
			i, j := n[0], n[0]+1
			if up {
				j = n[0] - 1
			}
			if i >= 0 && j >= 0 && i < len(f.Steps) && j < len(f.Steps) {
				f.Steps[i], f.Steps[j] = f.Steps[j], f.Steps[i]
			}
		}
	case strings.HasPrefix(do, "add_opt:"):
		if n := idx("add_opt:"); len(n) == 1 && n[0] >= 0 && n[0] < len(f.Steps) && len(f.Steps[n[0]].Options) < flow.MaxOptions {
			f.Steps[n[0]].Options = append(f.Steps[n[0]].Options, flow.Option{})
		}
	case strings.HasPrefix(do, "del_opt:"):
		if n := idx("del_opt:"); len(n) == 2 && n[0] >= 0 && n[0] < len(f.Steps) && n[1] >= 0 && n[1] < len(f.Steps[n[0]].Options) {
			o := f.Steps[n[0]].Options
			f.Steps[n[0]].Options = append(o[:n[1]], o[n[1]+1:]...)
		}
	case do == "preview_start", do == "preview_reply":
		p, err := s.runPreview(r, f, do == "preview_start")
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		prev = &p
	}
	s.renderFlowEditor(w, r, http.StatusOK, f, templates.Form{Values: map[string]string{"keywords": r.PostFormValue("keywords")}}, prev)
}

// preview is the "Try it" conversation.
type preview struct {
	state string
	log   string
	lines []templates.PreviewLine
	ended string
}

func (s *Server) runPreview(r *http.Request, f flow.Flow, start bool) (preview, error) {
	vars := flow.Vars{Name: "Siti Aminah", Company: currentOrg(r.Context()).Name}
	var st previewState
	var lines []templates.PreviewLine
	if !start {
		_ = json.Unmarshal([]byte(r.PostFormValue("preview_state")), &st)
		_ = json.Unmarshal([]byte(r.PostFormValue("preview_log")), &lines)
	}
	var res flow.Result
	switch {
	case start:
		lines = nil
		res = f.Start(vars)
	case st.Ended != "":
		return preview{state: r.PostFormValue("preview_state"), log: r.PostFormValue("preview_log"), lines: lines, ended: st.Ended}, nil
	default:
		input := strings.TrimSpace(r.PostFormValue("preview_input"))
		if input == "" {
			break
		}
		lines = append(lines, templates.PreviewLine{FromCustomer: true, Text: input})
		res = f.Advance(st.State, input, vars)
	}
	if start || strings.TrimSpace(r.PostFormValue("preview_input")) != "" {
		for _, o := range res.Out {
			lines = append(lines, templates.PreviewLine{Text: o.Text, Options: o.Options})
		}
		st.State = res.State
		switch res.Outcome {
		case flow.Handover:
			st.Ended = "Passed to the team"
			if res.Team != "" {
				if teams, err := s.Flows.Teams(r.Context(), currentOrg(r.Context()).ID); err == nil {
					if id, err := uuid.Parse(res.Team); err == nil && teams[id] != "" {
						st.Ended = "Passed to the " + teams[id] + " team"
					}
				}
			}
			if len(res.State.Answers) > 0 {
				var parts []string
				for _, a := range res.State.Answers {
					parts = append(parts, a.Name+": "+a.Value)
				}
				st.Ended += ", with: " + strings.Join(parts, " · ")
			}
			st.Ended += "."
		case flow.Finished:
			st.Ended = "Finished. The AI assistant (if on) answers from here."
		}
	}
	if len(lines) > 60 {
		lines = lines[len(lines)-60:]
	}
	sb, _ := json.Marshal(st)
	lb, _ := json.Marshal(lines)
	return preview{state: string(sb), log: string(lb), lines: lines, ended: st.Ended}, nil
}

func (s *Server) handleFlowSave(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	f := flowFromForm(r)
	f.ID = uuid.Nil
	if chi.URLParam(r, "id") != "" {
		cur, ok := s.loadFlow(w, r)
		if !ok {
			return
		}
		f.ID = cur.ID
	}
	err := s.Flows.Save(ctx, currentUser(ctx), &f)
	var fe *auth.FieldError
	form := templates.Form{Values: map[string]string{"keywords": r.PostFormValue("keywords")}}
	switch {
	case errors.As(err, &fe):
		form.SetError(fe.Field, fe.Message)
		form.Error = "Check the chat menu: " + fe.Message
		s.renderFlowEditor(w, r, http.StatusUnprocessableEntity, f, form, nil)
		return
	case errors.Is(err, flow.ErrLimit):
		form.Error = "A company can have up to 20 chat menus."
		s.renderFlowEditor(w, r, http.StatusUnprocessableEntity, f, form, nil)
		return
	case errors.Is(err, flow.ErrNotFound):
		s.renderError(w, r, http.StatusNotFound, "Chat menu not found", "It may have been deleted.")
		return
	case err != nil:
		s.serverError(w, r, err)
		return
	}
	s.flash(ctx, "Chat menu “"+f.Name+"” saved.")
	s.redirect(w, r, "/settings/flows")
}

func (s *Server) handleFlowToggle(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	f, ok := s.loadFlow(w, r)
	if !ok {
		return
	}
	on := r.PostFormValue("enabled") == "1"
	if err := s.Flows.SetEnabled(ctx, currentUser(ctx), f.ID, on); err != nil {
		s.serverError(w, r, err)
		return
	}
	if on {
		s.flash(ctx, "“"+f.Name+"” is on.")
	} else {
		s.flash(ctx, "“"+f.Name+"” is off.")
	}
	s.redirect(w, r, "/settings/flows")
}

func (s *Server) handleFlowDelete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	f, ok := s.loadFlow(w, r)
	if !ok {
		return
	}
	if err := s.Flows.Delete(ctx, currentUser(ctx), f.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.flash(ctx, "Chat menu “"+f.Name+"” deleted.")
	s.redirect(w, r, "/settings/flows")
}

func (s *Server) renderFlowEditor(w http.ResponseWriter, r *http.Request, status int, f flow.Flow, form templates.Form, p *preview) {
	ctx := r.Context()
	teams, err := s.Flows.Teams(ctx, currentOrg(ctx).ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if form.Values == nil {
		form.Values = map[string]string{}
	}
	form.Values["name"] = f.Name
	if _, ok := form.Values["keywords"]; !ok || form.Values["keywords"] == "" {
		form.Values["keywords"] = strings.Join(f.Keywords, ", ")
	}
	v := templates.FlowEditorView{
		Form: form, Enabled: f.Enabled, Trigger: f.Trigger, Channel: f.Channel,
		CanAdd: len(f.Steps) < flow.MaxSteps, MaxOpts: flow.MaxOptions,
		Teams: sortedOptions(teams, ""),
	}
	if f.ID != uuid.Nil {
		v.ID = f.ID.String()
	}
	for _, k := range flow.Kinds {
		v.Kinds = append(v.Kinds, templates.Option{Value: k.Key, Label: k.Label})
	}
	for _, c := range flow.Checks {
		v.Checks = append(v.Checks, templates.Option{Value: c.Key, Label: c.Label})
	}
	for i, st := range f.Steps {
		label := "step " + strconv.Itoa(i+1)
		if t := strings.TrimSpace(strings.SplitN(st.Text, "\n", 2)[0]); t != "" {
			if r := []rune(t); len(r) > 32 {
				t = string(r[:31]) + "…"
			}
			label += ": " + t
		}
		v.Targets = append(v.Targets, templates.Option{Value: st.ID, Label: label})
	}
	for _, st := range f.Steps {
		line := templates.FlowStepLine{ID: st.ID, Kind: st.Kind, Text: st.Text, Save: st.Save, Check: st.Check, Next: st.Next, Team: st.Team}
		if line.Kind == flow.KindMenu && len(st.Options) == 0 {
			st.Options = []flow.Option{{}, {}}
		}
		if line.Kind == flow.KindMenu {
			for _, o := range st.Options {
				line.Options = append(line.Options, templates.FlowOptionLine{Label: o.Label, Next: o.Next})
			}
		}
		v.Steps = append(v.Steps, line)
	}
	if p != nil {
		v.Previewing, v.Preview, v.PreviewState, v.PreviewLog, v.PreviewEnd = true, p.lines, p.state, p.log, p.ended
	}
	s.render(w, r, status, templates.FlowEditorPage(v))
}
