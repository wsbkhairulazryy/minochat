package server

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/wsbkhairulazryy/minochat/internal/auth"
	"github.com/wsbkhairulazryy/minochat/internal/store"
	"github.com/wsbkhairulazryy/minochat/internal/ticket"
	"github.com/wsbkhairulazryy/minochat/web/templates"
)

// ---- on a ticket --------------------------------------------------------------------

// processView builds the process panel, or nil when the ticket has none.
func (s *Server) processView(r *http.Request, t store.GetTicketByNumberRow, errMsg string) *templates.TicketProcessView {
	p := ticket.TicketProcess(t.Process)
	if p == nil {
		return nil
	}
	ctx := r.Context()
	u := currentUser(ctx)
	cur := min(int(t.Stage), len(p.Stages)-1)
	finished := t.Status == store.TicketStatusResolved || t.Status == store.TicketStatusClosed
	v := &templates.TicketProcessView{
		Number: strconv.FormatInt(t.Number, 10), Name: p.Name, StageNo: cur + 1, StageCount: len(p.Stages),
		Current: p.Stages[cur].Name, Approval: t.Approval, NeedsOK: p.Stages[cur].Approval, Finished: finished, Error: errMsg,
	}
	for i, st := range p.Stages {
		state := "next"
		switch {
		case finished || i < cur:
			state = "done"
		case i == cur:
			state = "current"
		}
		v.Stages = append(v.Stages, templates.ProcessStageView{Name: st.Name, Approval: st.Approval, State: state})
	}
	done := map[string]bool{}
	for _, d := range t.ChecklistDone {
		done[d] = true
	}
	v.AllTicked = true
	for i, it := range p.Stages[cur].Checklist {
		v.Checklist = append(v.Checklist, templates.ChecklistItemView{Index: i, Text: it, Done: done[it]})
		v.AllTicked = v.AllTicked && done[it]
	}
	if t.StageDueAt != nil && !finished {
		now := time.Now()
		if !t.StageDueAt.After(now) {
			v.Due = templates.SLALabel{Text: "Past its target by " + durationText(now.Sub(*t.StageDueAt)), Missed: true}
		} else {
			left := t.StageDueAt.Sub(now)
			v.Due = templates.SLALabel{Text: "Due in " + durationText(left), Soon: left <= time.Hour}
			if left > 24*time.Hour {
				v.Due.Text = "Due by " + shortTime(r, *t.StageDueAt)
			}
		}
	}
	if t.ApprovalBy != nil {
		if who, err := s.Queries.GetUserByID(ctx, *t.ApprovalBy); err == nil {
			v.Requester = who.Name
		}
	}
	v.CanApprove = t.Approval == "pending" && auth.Can(u.Role, auth.PermTicketApprove)
	return v
}

// stageLabel is "Approval · waiting" for the ticket list.
func stageLabel(raw []byte, stage int32, approval string) string {
	p := ticket.TicketProcess(raw)
	if p == nil {
		return ""
	}
	out := p.Stages[min(int(stage), len(p.Stages)-1)].Name
	switch approval {
	case "pending":
		out += " · waiting for approval"
	case "rejected":
		out += " · sent back"
	}
	return out
}

// processAction runs a stage action and shows the ticket again.
func (s *Server) processAction(w http.ResponseWriter, r *http.Request, do func(store.User, int64) error, done string) {
	ctx := r.Context()
	t, ok := s.ticketNumber(w, r)
	if !ok {
		return
	}
	err := do(currentUser(ctx), t.Number)
	msg := ""
	var fe *auth.FieldError
	switch {
	case err == nil && done == "":
		// Ticking an item: show the ticket again, so the panel updates in place.
		t, ok = s.ticketNumber(w, r)
		if !ok {
			return
		}
		v, err := s.ticketView(r, t, templates.Form{}, templates.Form{})
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		s.render(w, r, http.StatusOK, templates.TicketPage(v))
		return
	case err == nil:
		s.flash(ctx, done)
		s.redirect(w, r, ticket.TicketURL(t.Number))
		return
	case errors.As(err, &fe):
		msg = fe.Message
	case errors.Is(err, ticket.ErrChecklist):
		msg = "Tick every item on the checklist first."
	case errors.Is(err, ticket.ErrNotApprover):
		s.renderError(w, r, http.StatusForbidden, "Only supervisors and admins approve", "Ask a supervisor to look at this ticket.")
		return
	case errors.Is(err, ticket.ErrOwnApproval):
		msg = "You asked for this approval, so another supervisor or admin must give it."
	case errors.Is(err, ticket.ErrNoApproval), errors.Is(err, ticket.ErrAwaiting):
		msg = "Someone else just changed this stage. Here's where it is now."
	case errors.Is(err, ticket.ErrNoProcess):
		msg = "This ticket isn't following a process now."
	default:
		s.serverError(w, r, err)
		return
	}
	t, ok = s.ticketNumber(w, r)
	if !ok {
		return
	}
	v, verr := s.ticketView(r, t, templates.Form{}, templates.Form{})
	if verr != nil {
		s.serverError(w, r, verr)
		return
	}
	v.Process = s.processView(r, t, msg)
	s.render(w, r, http.StatusUnprocessableEntity, templates.TicketPage(v))
}

func (s *Server) handleChecklistItem(w http.ResponseWriter, r *http.Request) {
	item, _ := strconv.Atoi(r.PostFormValue("item"))
	done := r.PostFormValue("done") == "1"
	s.processAction(w, r, func(u store.User, n int64) error {
		return s.Tickets.SetChecklistItem(r.Context(), u, n, item, done)
	}, "")
}

func (s *Server) handleStageComplete(w http.ResponseWriter, r *http.Request) {
	s.processAction(w, r, func(u store.User, n int64) error {
		return s.Tickets.CompleteStage(r.Context(), u, n)
	}, "Done. The ticket moved on.")
}

func (s *Server) handleStageApprove(w http.ResponseWriter, r *http.Request) {
	s.processAction(w, r, func(u store.User, n int64) error {
		return s.Tickets.Approve(r.Context(), u, n)
	}, "Approved.")
}

func (s *Server) handleStageSendBack(w http.ResponseWriter, r *http.Request) {
	reason := r.PostFormValue("reason")
	s.processAction(w, r, func(u store.User, n int64) error {
		return s.Tickets.SendBack(r.Context(), u, n, reason)
	}, "Sent back with your reason.")
}

// ---- settings -----------------------------------------------------------------------

func processRows(list []ticket.Process) []templates.ProcessRow {
	var out []templates.ProcessRow
	for _, p := range list {
		var names []string
		for _, st := range p.Stages {
			n := st.Name
			if st.Approval {
				n += " (approval)"
			}
			names = append(names, n)
		}
		out = append(out, templates.ProcessRow{ID: p.ID.String(), Name: p.Name, Category: p.Category, Stages: strings.Join(names, " → ")})
	}
	return out
}

// refundProcess is the ready-made process.
func refundProcess() ticket.Process {
	return ticket.Process{Name: "Refund", Stages: []ticket.Stage{
		{ID: "st1", Name: "Check the request", Hours: 8, Checklist: []string{"Order number confirmed", "Payment found in the payment system"}},
		{ID: "st2", Name: "Supervisor approval", Approval: true, Hours: 8},
		{ID: "st3", Name: "Make the refund", Hours: 16, Checklist: []string{"Refund made in the payment system", "Customer told the amount and date"}},
	}}
}

func (s *Server) handleProcessNew(w http.ResponseWriter, r *http.Request) {
	p := ticket.Process{Stages: []ticket.Stage{{ID: "st1"}, {ID: "st2"}}}
	if r.URL.Query().Get("template") == "refund" {
		p = refundProcess()
	}
	s.renderProcessEditor(w, r, http.StatusOK, p, templates.Form{})
}

func (s *Server) loadProcess(w http.ResponseWriter, r *http.Request) (ticket.Process, bool) {
	ctx := r.Context()
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	var p ticket.Process
	if err == nil {
		p, err = s.Tickets.GetProcess(ctx, currentOrg(ctx).ID, id)
	}
	if err != nil {
		if errors.Is(err, ticket.ErrNotFound) || id == uuid.Nil {
			s.renderError(w, r, http.StatusNotFound, "Process not found", "It may have been deleted.")
		} else {
			s.serverError(w, r, err)
		}
		return p, false
	}
	return p, true
}

func (s *Server) handleProcessEdit(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProcess(w, r)
	if !ok {
		return
	}
	s.renderProcessEditor(w, r, http.StatusOK, p, templates.Form{})
}

func processFromForm(r *http.Request) ticket.Process {
	_ = r.ParseForm()
	p := ticket.Process{Name: strings.TrimSpace(r.PostFormValue("name"))}
	if id, err := uuid.Parse(r.PostFormValue("category")); err == nil {
		p.CategoryID = id
	}
	if id, err := uuid.Parse(r.PostFormValue("id")); err == nil {
		p.ID = id
	}
	pf := r.PostForm
	at := func(name string, i int) string {
		if i < len(pf[name]) {
			return pf[name][i]
		}
		return ""
	}
	for i, id := range pf["stage_id"] {
		hours, _ := strconv.ParseFloat(strings.TrimSpace(at("stage_hours", i)), 64)
		var items []string
		for _, line := range strings.Split(at("stage_checklist", i), "\n") {
			if line = strings.TrimSpace(line); line != "" {
				items = append(items, line)
			}
		}
		p.Stages = append(p.Stages, ticket.Stage{ID: id, Name: at("stage_name", i), Approval: at("stage_approval", i) == "1", Hours: hours, Checklist: items})
	}
	return p
}

func (s *Server) handleProcessRedraw(w http.ResponseWriter, r *http.Request) {
	p := processFromForm(r)
	do := r.PostFormValue("do")
	n := func(prefix string) int {
		i, err := strconv.Atoi(strings.TrimPrefix(do, prefix))
		if err != nil || i < 0 || i >= len(p.Stages) {
			return -1
		}
		return i
	}
	switch {
	case do == "add" && len(p.Stages) < ticket.MaxStages:
		id := "st" + strconv.Itoa(len(p.Stages)+1)
		for taken := true; taken; {
			taken = false
			for _, st := range p.Stages {
				if st.ID == id {
					id += "x"
					taken = true
				}
			}
		}
		p.Stages = append(p.Stages, ticket.Stage{ID: id})
	case strings.HasPrefix(do, "del:"):
		if i := n("del:"); i >= 0 && len(p.Stages) > 1 {
			p.Stages = append(p.Stages[:i], p.Stages[i+1:]...)
		}
	case strings.HasPrefix(do, "up:"):
		if i := n("up:"); i > 0 {
			p.Stages[i], p.Stages[i-1] = p.Stages[i-1], p.Stages[i]
		}
	case strings.HasPrefix(do, "down:"):
		if i := n("down:"); i >= 0 && i < len(p.Stages)-1 {
			p.Stages[i], p.Stages[i+1] = p.Stages[i+1], p.Stages[i]
		}
	}
	s.renderProcessEditor(w, r, http.StatusOK, p, templates.Form{})
}

func (s *Server) handleProcessSave(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p := processFromForm(r)
	p.ID = uuid.Nil
	if chi.URLParam(r, "id") != "" {
		cur, ok := s.loadProcess(w, r)
		if !ok {
			return
		}
		p.ID = cur.ID
	}
	err := s.Tickets.SaveProcess(ctx, currentUser(ctx), &p)
	var fe *auth.FieldError
	switch {
	case errors.As(err, &fe):
		f := templates.Form{}
		f.SetError(fe.Field, fe.Message)
		f.Error = "Check the process: " + fe.Message
		s.renderProcessEditor(w, r, http.StatusUnprocessableEntity, p, f)
		return
	case errors.Is(err, ticket.ErrNotFound):
		s.renderError(w, r, http.StatusNotFound, "Process not found", "It may have been deleted.")
		return
	case err != nil:
		s.serverError(w, r, err)
		return
	}
	s.flash(ctx, "Process “"+p.Name+"” saved.")
	s.redirect(w, r, "/settings/tickets")
}

func (s *Server) handleProcessDelete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, ok := s.loadProcess(w, r)
	if !ok {
		return
	}
	if err := s.Tickets.DeleteProcess(ctx, currentUser(ctx), p.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.flash(ctx, "Process “"+p.Name+"” deleted.")
	s.redirect(w, r, "/settings/tickets")
}

func (s *Server) renderProcessEditor(w http.ResponseWriter, r *http.Request, status int, p ticket.Process, f templates.Form) {
	ctx := r.Context()
	cats, err := s.Queries.ListTicketCategories(ctx, currentOrg(ctx).ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if f.Values == nil {
		f.Values = map[string]string{}
	}
	f.Values["name"] = p.Name
	if p.CategoryID != uuid.Nil {
		f.Values["category"] = p.CategoryID.String()
	}
	v := templates.ProcessEditorView{Form: f, CanAdd: len(p.Stages) < ticket.MaxStages}
	if p.ID != uuid.Nil {
		v.ID = p.ID.String()
	}
	for _, c := range cats {
		v.Categories = append(v.Categories, templates.Option{Value: c.ID.String(), Label: c.Name})
	}
	for _, st := range p.Stages {
		line := templates.ProcessStageLine{ID: st.ID, Name: st.Name, Approval: st.Approval, Checklist: strings.Join(st.Checklist, "\n")}
		if st.Hours > 0 {
			line.Hours = strconv.FormatFloat(st.Hours, 'f', -1, 64)
		}
		v.Stages = append(v.Stages, line)
	}
	s.render(w, r, status, templates.ProcessEditorPage(v))
}
