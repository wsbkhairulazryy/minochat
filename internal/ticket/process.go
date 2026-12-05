package ticket

// Ticket processes: the stages a ticket of a category goes through, such as
// Request → Agent check → Supervisor approval → Processing → Done. Each stage
// can have a checklist, a target in business hours and need a supervisor's
// approval before the ticket moves on.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/wsbkhairulazryy/minochat/internal/audit"
	"github.com/wsbkhairulazryy/minochat/internal/auth"
	"github.com/wsbkhairulazryy/minochat/internal/notify"
	"github.com/wsbkhairulazryy/minochat/internal/org"
	"github.com/wsbkhairulazryy/minochat/internal/store"
)

// Process limits.
const (
	MaxStages    = 12
	MaxChecklist = 10
)

// Stage is one step of a process.
type Stage struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Approval  bool     `json:"approval,omitempty"`
	Checklist []string `json:"checklist,omitempty"`
	Hours     float64  `json:"hours,omitempty"` // target in business hours; 0 for none
}

// Process is a category's stages.
type Process struct {
	ID         uuid.UUID `json:"-"`
	Name       string    `json:"name"`
	CategoryID uuid.UUID `json:"-"`
	Category   string    `json:"-"`
	Stages     []Stage   `json:"stages"`
}

// Errors for process actions.
var (
	ErrChecklist     = errors.New("ticket: tick every item on the checklist first")
	ErrNotApprover   = errors.New("ticket: only supervisors and admins approve")
	ErrOwnApproval   = errors.New("ticket: someone else must approve your own request")
	ErrNoApproval    = errors.New("ticket: nothing is waiting for approval")
	ErrAwaiting      = errors.New("ticket: waiting for approval")
	ErrNoProcess     = errors.New("ticket: no process")
	ErrProcessExists = errors.New("ticket: that category already has a process")
)

// Validate checks the process and tidies it.
func (p *Process) Validate() error {
	p.Name = strings.Join(strings.Fields(p.Name), " ")
	if p.Name == "" || utf8.RuneCountInString(p.Name) > 60 {
		return &auth.FieldError{Field: "name", Message: "Give the process a name of up to 60 characters."}
	}
	var stages []Stage
	for _, s := range p.Stages {
		s.Name = strings.Join(strings.Fields(s.Name), " ")
		var items []string
		for _, it := range s.Checklist {
			if it = strings.Join(strings.Fields(it), " "); it != "" {
				items = append(items, it)
			}
		}
		s.Checklist = items
		if s.Name == "" && len(items) == 0 && !s.Approval && s.Hours == 0 {
			continue // an empty line
		}
		n := len(stages) + 1
		switch {
		case s.Name == "" || utf8.RuneCountInString(s.Name) > 60:
			return &auth.FieldError{Field: "stages", Message: fmt.Sprintf("Stage %d: give it a name of up to 60 characters.", n)}
		case len(items) > MaxChecklist:
			return &auth.FieldError{Field: "stages", Message: fmt.Sprintf("Stage %d: use at most %d checklist items.", n, MaxChecklist)}
		case s.Hours < 0 || s.Hours > 720:
			return &auth.FieldError{Field: "stages", Message: fmt.Sprintf("Stage %d: the target is from 0 (none) to 720 business hours.", n)}
		}
		for _, it := range items {
			if utf8.RuneCountInString(it) > 120 {
				return &auth.FieldError{Field: "stages", Message: fmt.Sprintf("Stage %d: keep checklist items to 120 characters.", n)}
			}
		}
		if s.ID == "" {
			s.ID = "st" + strconv.Itoa(n)
		}
		stages = append(stages, s)
	}
	if len(stages) < 2 || len(stages) > MaxStages {
		return &auth.FieldError{Field: "stages", Message: fmt.Sprintf("Use from 2 to %d stages.", MaxStages)}
	}
	seen := map[string]bool{}
	for i := range stages {
		for seen[stages[i].ID] {
			stages[i].ID += "x"
		}
		seen[stages[i].ID] = true
	}
	p.Stages = stages
	return nil
}

func processFromStore(r store.TicketProcess) Process {
	p := Process{ID: r.ID, Name: r.Name, CategoryID: r.CategoryID}
	_ = json.Unmarshal(r.Stages, &p.Stages)
	return p
}

// TicketProcess reads the copy of the process a ticket carries (nil if none).
func TicketProcess(raw []byte) *Process {
	if len(raw) == 0 {
		return nil
	}
	var p Process
	if json.Unmarshal(raw, &p) != nil || len(p.Stages) == 0 {
		return nil
	}
	return &p
}

// Processes lists the company's processes.
func (s *Service) Processes(ctx context.Context, orgID uuid.UUID) ([]Process, error) {
	rows, err := store.New(s.pool).ListTicketProcesses(ctx, orgID)
	if err != nil {
		return nil, err
	}
	var out []Process
	for _, r := range rows {
		p := processFromStore(store.TicketProcess{ID: r.ID, Name: r.Name, CategoryID: r.CategoryID, Stages: r.Stages})
		p.Category = r.CategoryName
		out = append(out, p)
	}
	return out, nil
}

// GetProcess returns one process.
func (s *Service) GetProcess(ctx context.Context, orgID, id uuid.UUID) (Process, error) {
	r, err := store.New(s.pool).GetTicketProcess(ctx, store.GetTicketProcessParams{ID: id, OrganizationID: orgID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Process{}, ErrNotFound
	}
	if err != nil {
		return Process{}, err
	}
	return processFromStore(r), nil
}

// SaveProcess creates (p.ID zero) or changes a process. Tickets already
// on their way keep the stages they started with.
func (s *Service) SaveProcess(ctx context.Context, actor store.User, p *Process) error {
	if err := p.Validate(); err != nil {
		return err
	}
	q := store.New(s.pool)
	if _, err := q.GetTicketCategory(ctx, store.GetTicketCategoryParams{ID: p.CategoryID, OrganizationID: actor.OrganizationID}); err != nil {
		return &auth.FieldError{Field: "category", Message: "Choose a category."}
	}
	if other, err := q.GetProcessForCategory(ctx, p.CategoryID); err == nil && other.ID != p.ID {
		return &auth.FieldError{Field: "category", Message: "That category already has a process. Choose another, or change that one."}
	}
	stages, _ := json.Marshal(p.Stages)
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		var saved store.TicketProcess
		var err error
		if p.ID == uuid.Nil {
			saved, err = q.CreateTicketProcess(ctx, store.CreateTicketProcessParams{OrganizationID: actor.OrganizationID, CategoryID: p.CategoryID, Name: p.Name, Stages: stages})
		} else {
			saved, err = q.UpdateTicketProcess(ctx, store.UpdateTicketProcessParams{ID: p.ID, OrganizationID: actor.OrganizationID, CategoryID: p.CategoryID, Name: p.Name, Stages: stages})
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
		}
		if err != nil {
			return err
		}
		p.ID = saved.ID
		return audit.Record(ctx, q, audit.Entry{OrgID: actor.OrganizationID, ActorID: &actor.ID, Action: audit.ProcessSaved,
			TargetType: "ticket_process", TargetID: saved.ID.String(), Meta: map[string]any{"name": saved.Name, "stages": len(p.Stages)}})
	})
}

// DeleteProcess removes a process; tickets on their way keep their copy.
func (s *Service) DeleteProcess(ctx context.Context, actor store.User, id uuid.UUID) error {
	p, err := s.GetProcess(ctx, actor.OrganizationID, id)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		if _, err := q.DeleteTicketProcess(ctx, store.DeleteTicketProcessParams{ID: id, OrganizationID: actor.OrganizationID}); err != nil {
			return err
		}
		return audit.Record(ctx, q, audit.Entry{OrgID: actor.OrganizationID, ActorID: &actor.ID, Action: audit.ProcessDeleted,
			TargetType: "ticket_process", TargetID: id.String(), Meta: map[string]any{"name": p.Name}})
	})
}

// stageDue is when a stage started now is due (nil without a target).
func stageDue(o store.Organization, st Stage, now time.Time) *time.Time {
	if st.Hours <= 0 {
		return nil
	}
	due := org.AddBusinessMinutes(o, now, int(st.Hours*60+0.5))
	return &due
}

// startProcess gives a ticket its category's process, if it has one and
// the ticket has none yet. Part of tx.
func (s *Service) startProcess(ctx context.Context, q *store.Queries, o store.Organization, t store.Ticket, actorID *uuid.UUID) (store.Ticket, error) {
	if t.CategoryID == nil || t.Process != nil {
		return t, nil
	}
	row, err := q.GetProcessForCategory(ctx, *t.CategoryID)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, nil
	}
	if err != nil {
		return t, err
	}
	p := processFromStore(row)
	snapshot, _ := json.Marshal(p)
	t, err = q.StartTicketProcess(ctx, store.StartTicketProcessParams{ID: t.ID, Process: snapshot, StageDueAt: stageDue(o, p.Stages[0], s.now())})
	if err != nil {
		return t, err
	}
	return t, ticketEvent(ctx, q, t, store.TicketEventKindChange, actorID, "Follows the “"+p.Name+"” process. Stage: "+p.Stages[0].Name+".")
}

// processTicket loads a ticket with a process.
func (s *Service) processTicket(ctx context.Context, q *store.Queries, orgID uuid.UUID, number int64) (store.GetTicketByNumberRow, *Process, error) {
	t, err := q.GetTicketByNumber(ctx, store.GetTicketByNumberParams{OrganizationID: orgID, Number: number})
	if errors.Is(err, pgx.ErrNoRows) {
		return t, nil, ErrNotFound
	}
	if err != nil {
		return t, nil, err
	}
	p := TicketProcess(t.Process)
	if p == nil || t.Status == store.TicketStatusResolved || t.Status == store.TicketStatusClosed {
		return t, nil, ErrNoProcess
	}
	return t, p, nil
}

// SetChecklistItem ticks or unticks an item of the current stage.
func (s *Service) SetChecklistItem(ctx context.Context, actor store.User, number int64, item int, done bool) error {
	q := store.New(s.pool)
	t, p, err := s.processTicket(ctx, q, actor.OrganizationID, number)
	if err != nil {
		return err
	}
	st := p.Stages[min(int(t.Stage), len(p.Stages)-1)]
	if item < 0 || item >= len(st.Checklist) {
		return ErrNotFound
	}
	if t.Approval == "pending" {
		return ErrAwaiting
	}
	name := st.Checklist[item]
	var list []string
	for _, x := range t.ChecklistDone {
		if x != name {
			list = append(list, x)
		}
	}
	if done {
		list = append(list, name)
	}
	if list == nil {
		list = []string{}
	}
	if err := q.SetTicketChecklist(ctx, store.SetTicketChecklistParams{ID: t.ID, ChecklistDone: list}); err != nil {
		return err
	}
	s.publish(ctx, store.Ticket{ID: t.ID, OrganizationID: t.OrganizationID})
	return nil
}

func checklistDone(st Stage, done []string) bool {
	have := map[string]bool{}
	for _, d := range done {
		have[d] = true
	}
	for _, it := range st.Checklist {
		if !have[it] {
			return false
		}
	}
	return true
}

// CompleteStage finishes the current stage: it asks for approval if the
// stage needs it, else moves to the next stage (the last one resolves the
// ticket).
func (s *Service) CompleteStage(ctx context.Context, actor store.User, number int64) error {
	q := store.New(s.pool)
	t, p, err := s.processTicket(ctx, q, actor.OrganizationID, number)
	if err != nil {
		return err
	}
	st := p.Stages[min(int(t.Stage), len(p.Stages)-1)]
	if t.Approval == "pending" {
		return ErrAwaiting
	}
	if !checklistDone(st, t.ChecklistDone) {
		return ErrChecklist
	}
	if st.Approval {
		return s.requestApproval(ctx, actor, t, st)
	}
	return s.advance(ctx, actor, t, p, "Completed “"+st.Name+"”.")
}

func (s *Service) requestApproval(ctx context.Context, actor store.User, t store.GetTicketByNumberRow, st Stage) error {
	batch := &notify.Batch{}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		saved, err := q.SetTicketApproval(ctx, store.SetTicketApprovalParams{ID: t.ID, Approval: "pending", ApprovalBy: &actor.ID})
		if err != nil {
			return err
		}
		if err := ticketEvent(ctx, q, saved, store.TicketEventKindChange, &actor.ID, "Asked for approval of “"+st.Name+"”."); err != nil {
			return err
		}
		approvers, err := q.ListSupervisors(ctx, t.OrganizationID)
		if err != nil {
			return err
		}
		return s.notify.Send(ctx, tx, batch, t.OrganizationID, approvers, &actor.ID, notify.Note{
			Body: fmt.Sprintf("%s asks you to approve “%s” on ticket #%d: %s", actor.Name, st.Name, t.Number, t.Subject),
			URL:  TicketURL(t.Number), Email: true,
			Subject: fmt.Sprintf("Approval needed: ticket #%d", t.Number),
		})
	})
	if err != nil {
		return err
	}
	s.notify.Publish(ctx, batch)
	s.publish(ctx, store.Ticket{ID: t.ID, OrganizationID: t.OrganizationID})
	return nil
}

// canApprove: supervisors and admins, but not the person who asked unless
// nobody else can.
func (s *Service) canApprove(ctx context.Context, q *store.Queries, actor store.User, t store.GetTicketByNumberRow) error {
	if !auth.Can(actor.Role, auth.PermTicketApprove) {
		return ErrNotApprover
	}
	if t.ApprovalBy != nil && *t.ApprovalBy == actor.ID {
		others, err := q.ListSupervisors(ctx, t.OrganizationID)
		if err != nil {
			return err
		}
		for _, o := range others {
			if o.ID != actor.ID {
				return ErrOwnApproval
			}
		}
	}
	return nil
}

// Approve approves the stage waiting for approval and moves on.
func (s *Service) Approve(ctx context.Context, actor store.User, number int64) error {
	q := store.New(s.pool)
	t, p, err := s.processTicket(ctx, q, actor.OrganizationID, number)
	if err != nil {
		return err
	}
	if t.Approval != "pending" {
		return ErrNoApproval
	}
	if err := s.canApprove(ctx, q, actor, t); err != nil {
		return err
	}
	st := p.Stages[min(int(t.Stage), len(p.Stages)-1)]
	return s.advance(ctx, actor, t, p, "Approved “"+st.Name+"”.")
}

// SendBack refuses the approval, with the reason, for the team to fix.
func (s *Service) SendBack(ctx context.Context, actor store.User, number int64, reason string) error {
	reason = strings.TrimSpace(reason)
	if reason == "" || utf8.RuneCountInString(reason) > 1000 {
		return &auth.FieldError{Field: "reason", Message: "Say what needs to change (up to 1000 characters)."}
	}
	q := store.New(s.pool)
	t, p, err := s.processTicket(ctx, q, actor.OrganizationID, number)
	if err != nil {
		return err
	}
	if t.Approval != "pending" {
		return ErrNoApproval
	}
	if err := s.canApprove(ctx, q, actor, t); err != nil {
		return err
	}
	st := p.Stages[min(int(t.Stage), len(p.Stages)-1)]
	requester := t.ApprovalBy
	batch := &notify.Batch{}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		saved, err := q.SetTicketApproval(ctx, store.SetTicketApprovalParams{ID: t.ID, Approval: "rejected", ApprovalBy: &actor.ID})
		if err != nil {
			return err
		}
		if err := ticketEvent(ctx, q, saved, store.TicketEventKindChange, &actor.ID, "Sent “"+st.Name+"” back: "+reason); err != nil {
			return err
		}
		var to []store.User
		for _, id := range []*uuid.UUID{requester, t.AssigneeID} {
			if id != nil {
				if u, err := q.GetUserByID(ctx, *id); err == nil {
					to = append(to, u)
				}
			}
		}
		return s.notify.Send(ctx, tx, batch, t.OrganizationID, to, &actor.ID, notify.Note{
			Body: fmt.Sprintf("%s sent “%s” on ticket #%d back: %s", actor.Name, st.Name, t.Number, reason),
			URL:  TicketURL(t.Number),
		})
	})
	if err != nil {
		return err
	}
	s.notify.Publish(ctx, batch)
	s.publish(ctx, store.Ticket{ID: t.ID, OrganizationID: t.OrganizationID})
	return nil
}

// advance moves to the next stage, or resolves the ticket after the last.
func (s *Service) advance(ctx context.Context, actor store.User, t store.GetTicketByNumberRow, p *Process, what string) error {
	cur := min(int(t.Stage), len(p.Stages)-1)
	last := cur == len(p.Stages)-1
	q := store.New(s.pool)
	o, err := q.GetOrganization(ctx, t.OrganizationID)
	if err != nil {
		return err
	}
	batch := &notify.Batch{}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		body := what
		saved := store.Ticket{ID: t.ID, OrganizationID: t.OrganizationID, Number: t.Number}
		if !last {
			next := p.Stages[cur+1]
			var err error
			saved, err = q.SetTicketStage(ctx, store.SetTicketStageParams{ID: t.ID, Stage: int32(cur + 1), StageDueAt: stageDue(o, next, s.now())})
			if err != nil {
				return err
			}
			body += " Stage: " + next.Name + "."
			// Tell whoever has the ticket, if someone else moved it on.
			if t.AssigneeID != nil && *t.AssigneeID != actor.ID {
				u, err := q.GetUserByID(ctx, *t.AssigneeID)
				if err == nil {
					if err := s.notify.Send(ctx, tx, batch, t.OrganizationID, []store.User{u}, &actor.ID, notify.Note{
						Body: fmt.Sprintf("Ticket #%d moved to “%s”: %s", t.Number, next.Name, t.Subject), URL: TicketURL(t.Number),
					}); err != nil {
						return err
					}
				}
			}
		} else {
			body += " All stages are done."
		}
		return ticketEvent(ctx, q, saved, store.TicketEventKindChange, &actor.ID, body)
	})
	if err != nil {
		return err
	}
	s.notify.Publish(ctx, batch)
	if last {
		// Resolving tells the customer, as usual.
		return s.Update(ctx, actor, t.Number, Change{
			Subject: t.Subject, Priority: t.Priority, Status: store.TicketStatusResolved,
			CategoryID: t.CategoryID, TeamID: t.TeamID, AssigneeID: t.AssigneeID,
		})
	}
	s.publish(ctx, store.Ticket{ID: t.ID, OrganizationID: t.OrganizationID})
	return nil
}

// checkStages warns owners once when a stage passes its target.
func (s *Service) checkStages(ctx context.Context, now time.Time) error {
	q := store.New(s.pool)
	list, err := q.ListStageOverdue(ctx, &now)
	if err != nil {
		return err
	}
	for _, t := range list {
		p := TicketProcess(t.Process)
		if p == nil {
			continue
		}
		st := p.Stages[min(int(t.Stage), len(p.Stages)-1)]
		batch := &notify.Batch{}
		err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
			q := store.New(tx)
			if err := q.MarkStageWarned(ctx, t.ID); err != nil {
				return err
			}
			owners, err := s.owners(ctx, q, t)
			if err != nil {
				return err
			}
			if err := ticketEvent(ctx, q, t, store.TicketEventKindSla, nil, "Stage “"+st.Name+"” passed its target."); err != nil {
				return err
			}
			return s.notify.Send(ctx, tx, batch, t.OrganizationID, owners, nil, notify.Note{
				Body: fmt.Sprintf("Ticket #%d is past its target for “%s”: %s", t.Number, st.Name, t.Subject),
				URL:  TicketURL(t.Number),
			})
		})
		if err != nil {
			return err
		}
		s.notify.Publish(ctx, batch)
		s.publish(ctx, t)
	}
	return nil
}
