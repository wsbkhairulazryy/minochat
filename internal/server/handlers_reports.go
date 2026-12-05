package server

// Phase 7: reports and CSV export.

import (
	"encoding/csv"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/wsbkhairulazryy/minochat/internal/auth"
	"github.com/wsbkhairulazryy/minochat/internal/conversation"
	"github.com/wsbkhairulazryy/minochat/internal/org"
	"github.com/wsbkhairulazryy/minochat/internal/report"
	"github.com/wsbkhairulazryy/minochat/internal/store"
	"github.com/wsbkhairulazryy/minochat/internal/ticket"
	"github.com/wsbkhairulazryy/minochat/web/templates"
)

// reportFilter reads the period and channel from the query string.
func reportFilter(r *http.Request) (report.Period, string, string) {
	q := r.URL.Query()
	o := currentOrg(r.Context())
	p, msg := report.ParsePeriod(q.Get("range"), q.Get("from"), q.Get("to"), time.Now(), org.Location(o.Timezone))
	ch := q.Get("channel")
	if ch != "webchat" && ch != "whatsapp" {
		ch = ""
	}
	return p, ch, msg
}

func handoffLabel(reason string) string {
	if l := conversation.HandoffReasons[reason]; l != "" {
		return strings.ToUpper(l[:1]) + l[1:]
	}
	return reason
}

// barRows turns counts into bar-list rows, longest bar for the largest.
func barRows(labels []string, values []int64) []templates.BarRow {
	var peak, total int64
	for _, v := range values {
		peak = max(peak, v)
		total += v
	}
	rows := make([]templates.BarRow, len(values))
	for i, v := range values {
		pct := 0
		if peak > 0 {
			pct = int(v * 100 / peak)
		}
		if v > 0 && pct < 1 {
			pct = 1
		}
		rows[i] = templates.BarRow{Label: labels[i], Value: v, Percent: pct, Share: report.Percent(v, total)}
	}
	return rows
}

func (s *Server) handleReports(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	o := currentOrg(ctx)
	p, ch, msg := reportFilter(r)
	v := templates.ReportsView{Period: p, Channel: ch, Error: msg, CSATEnabled: o.CsatEnabled,
		FromInput: p.From.Format("2006-01-02"), ToInput: p.To.AddDate(0, 0, -1).Format("2006-01-02")}
	from, to := p.From, p.To

	c, err := s.Queries.ReportConversations(ctx, store.ReportConversationsParams{OrganizationID: o.ID, FromAt: from, ToAt: to, Channel: ch})
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	v.Conversations = []templates.Tile{
		{Label: "New conversations", Value: i64(c.Total), Note: fmt.Sprintf("%d website chat · %d WhatsApp", c.Webchat, c.Whatsapp)},
		{Label: "Answered by AI alone", Value: report.Percent(c.BotOnly, c.BotStarted),
			Note: fmt.Sprintf("%d of %d the assistant started", c.BotOnly, c.BotStarted)},
		{Label: "Median first reply from a person", Value: report.Duration(c.MedianFirstReply),
			Note: fmt.Sprintf("From the first message or handover · %d replied", c.Replied)},
		{Label: "Median time to close", Value: report.Duration(c.MedianClose), Note: fmt.Sprintf("%d closed", c.Closed)},
	}

	daily, err := s.Queries.ReportDailyVolume(ctx, store.ReportDailyVolumeParams{Tz: o.Timezone, OrganizationID: o.ID, FromAt: from, ToAt: to, Channel: ch})
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	days := p.Days()
	web, wa := make([]int64, len(days)), make([]int64, len(days))
	index := map[string]int{}
	for i, d := range days {
		index[d.Format("2006-01-02")] = i
	}
	for _, d := range daily {
		i, ok := index[d.Day.Time.Format("2006-01-02")]
		if !ok {
			continue
		}
		if d.Channel == store.ChannelTypeWhatsapp {
			wa[i] += d.Total
		} else {
			web[i] += d.Total
		}
		v.VolumeTotal += d.Total
	}
	v.Volume = report.LayoutColumns(days, web, wa)
	v.VolumePhone = report.LayoutColumnsSized(days, web, wa, report.PhoneW, 220)
	for i, d := range days {
		v.VolumeRows = append(v.VolumeRows, templates.VolumeRow{Day: d.Format("Mon 2 Jan"), Webchat: web[i], WhatsApp: wa[i]})
	}

	reasons, err := s.Queries.ReportHandoffReasons(ctx, store.ReportHandoffReasonsParams{OrganizationID: o.ID, FromAt: from, ToAt: to, Channel: ch})
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	var rl []string
	var rv []int64
	for _, x := range reasons {
		rl, rv = append(rl, handoffLabel(x.HandoffReason)), append(rv, x.Total)
	}
	v.Handoffs = barRows(rl, rv)

	cs, err := s.Queries.ReportCSAT(ctx, store.ReportCSATParams{OrganizationID: o.ID, FromAt: from, ToAt: to, Channel: ch})
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	avg := "—"
	if cs.Total > 0 {
		avg = fmt.Sprintf("%.1f / 5", cs.Average)
	}
	v.Satisfaction = []templates.Tile{
		{Label: "Satisfied (4 or 5)", Value: report.Percent(cs.Satisfied, cs.Total), Note: fmt.Sprintf("%d of %d ratings", cs.Satisfied, cs.Total)},
		{Label: "Average rating", Value: avg},
	}
	v.Ratings = barRows([]string{"5 · Great", "4", "3", "2", "1 · Poor"}, []int64{cs.R5, cs.R4, cs.R3, cs.R2, cs.R1})
	low, err := s.Queries.ReportLowRatings(ctx, store.ReportLowRatingsParams{OrganizationID: o.ID, FromAt: from, ToAt: to, Channel: ch})
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	for _, l := range low {
		v.LowRatings = append(v.LowRatings, templates.LowRating{
			Rating: strconv.Itoa(int(l.Rating)), When: shortTime(r, l.CreatedAt), ConversationID: l.ConversationID.String(),
			Contact: conversation.DisplayName(l.ContactName, l.ContactID), Agent: l.AgentName,
		})
	}

	tk, err := s.Queries.ReportTickets(ctx, store.ReportTicketsParams{OrganizationID: o.ID, FromAt: from, ToAt: to})
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	v.Tickets = []templates.Tile{
		{Label: "Opened", Value: i64(tk.Opened)},
		{Label: "Solved", Value: i64(tk.Resolved), Note: "Median " + report.Duration(tk.MedianResolve) + " to solve"},
		{Label: "First reply on time", Value: report.Percent(tk.FirstMet, tk.FirstDue), Note: fmt.Sprintf("%d of %d targets due", tk.FirstMet, tk.FirstDue)},
		{Label: "Solved on time", Value: report.Percent(tk.SolveMet, tk.SolveDue), Note: fmt.Sprintf("%d of %d targets due", tk.SolveMet, tk.SolveDue)},
	}
	cats, err := s.Queries.ReportTicketCategories(ctx, store.ReportTicketCategoriesParams{OrganizationID: o.ID, FromAt: from, ToAt: to})
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	var cl []string
	var cv []int64
	for _, x := range cats {
		cl, cv = append(cl, firstNonEmpty(x.Category, "No category")), append(cv, x.Total)
	}
	v.Categories = barRows(cl, cv)

	agents, err := s.Queries.ReportAgents(ctx, store.ReportAgentsParams{OrganizationID: o.ID, FromAt: from, ToAt: to, Channel: ch})
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	for _, a := range agents {
		row := templates.AgentReportRow{Name: a.Name, Role: auth.RoleLabel(a.Role), Conversations: a.Conversations, Closed: a.Closed,
			Replies: a.Replies, FirstReply: report.Duration(a.MedianFirstReply), Tickets: a.TicketsResolved, CSAT: "—"}
		if a.CsatCount > 0 {
			row.CSAT = fmt.Sprintf("%.1f (%d)", a.CsatAverage, a.CsatCount)
		}
		v.Agents = append(v.Agents, row)
	}
	s.render(w, r, http.StatusOK, templates.ReportsPage(v))
}

func i64(n int64) string { return strconv.FormatInt(n, 10) }

// ---- CSV ---------------------------------------------------------------------------

// csvCell stops spreadsheet apps from running a value as a formula.
func csvCell(s string) string {
	if s != "" && strings.ContainsAny(s[:1], "=+-@\t\r") {
		return "'" + s
	}
	return s
}

func csvTime(t *time.Time, loc *time.Location) string {
	if t == nil {
		return ""
	}
	return t.In(loc).Format("2006-01-02 15:04:05")
}

func secondsBetween(a, b *time.Time) string {
	if a == nil || b == nil || b.Before(*a) {
		return ""
	}
	return strconv.Itoa(int(b.Sub(*a).Seconds()))
}

func (s *Server) handleReportExport(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	o := currentOrg(ctx)
	loc := org.Location(o.Timezone)
	p, ch, _ := reportFilter(r)
	kind := r.URL.Query().Get("kind")
	var rows [][]string
	switch kind {
	case "conversations":
		rows = append(rows, []string{"id", "started", "channel", "status", "closed", "customer", "assigned_to", "team",
			"ai_started", "handover_reason", "handed_over", "first_person_reply", "first_reply_seconds", "rating"})
		list, err := s.Queries.ExportConversations(ctx, store.ExportConversationsParams{OrganizationID: o.ID, FromAt: p.From, ToAt: p.To, Channel: ch})
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		for _, c := range list {
			start := c.CreatedAt
			from := &start
			if c.HandedOverAt != nil {
				from = c.HandedOverAt
			}
			rating := ""
			if c.Rating > 0 {
				rating = strconv.Itoa(int(c.Rating))
			}
			rows = append(rows, []string{c.ID.String(), csvTime(&start, loc), string(c.Channel), string(c.Status), csvTime(c.ClosedAt, loc),
				c.ContactName, c.AssigneeName, c.TeamName, strconv.FormatBool(c.BotStarted), c.HandoffReason,
				csvTime(c.HandedOverAt, loc), csvTime(c.FirstAgentReplyAt, loc), secondsBetween(from, c.FirstAgentReplyAt), rating})
		}
	case "tickets":
		rows = append(rows, []string{"number", "opened", "subject", "status", "priority", "category", "team", "assigned_to",
			"first_reply_due", "first_reply", "first_reply_missed", "solve_due", "solved", "solve_missed", "closed"})
		list, err := s.Queries.ExportTickets(ctx, store.ExportTicketsParams{OrganizationID: o.ID, FromAt: p.From, ToAt: p.To})
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		for _, t := range list {
			opened := t.CreatedAt
			rows = append(rows, []string{i64(t.Number), csvTime(&opened, loc), t.Subject, ticket.StatusLabel(t.Status), ticket.PriorityLabel(t.Priority),
				t.Category, t.TeamName, t.AssigneeName, csvTime(t.FirstResponseDueAt, loc), csvTime(t.FirstRespondedAt, loc),
				strconv.FormatBool(t.FirstResponseBreachedAt != nil), csvTime(t.ResolutionDueAt, loc), csvTime(t.ResolvedAt, loc),
				strconv.FormatBool(t.ResolutionBreachedAt != nil), csvTime(t.ClosedAt, loc)})
		}
	case "agents":
		rows = append(rows, []string{"name", "role", "conversations", "closed", "replies", "median_first_reply_seconds", "tickets_solved", "ratings", "average_rating"})
		list, err := s.Queries.ReportAgents(ctx, store.ReportAgentsParams{OrganizationID: o.ID, FromAt: p.From, ToAt: p.To, Channel: ch})
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		for _, a := range list {
			avg := ""
			if a.CsatCount > 0 {
				avg = strconv.FormatFloat(a.CsatAverage, 'f', 2, 64)
			}
			rows = append(rows, []string{a.Name, auth.RoleLabel(a.Role), i64(a.Conversations), i64(a.Closed), i64(a.Replies),
				strconv.Itoa(int(a.MedianFirstReply)), i64(a.TicketsResolved), i64(a.CsatCount), avg})
		}
	default:
		s.renderError(w, r, http.StatusNotFound, "Not found", "Choose conversations, tickets or agents.")
		return
	}
	name := fmt.Sprintf("minochat-%s-%s-to-%s.csv", kind, p.From.Format("2006-01-02"), p.To.AddDate(0, 0, -1).Format("2006-01-02"))
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	_, _ = w.Write([]byte{0xEF, 0xBB, 0xBF}) // so Excel reads UTF-8 (Malay names, emoji)
	cw := csv.NewWriter(w)
	for _, row := range rows {
		for i := range row {
			row[i] = csvCell(row[i])
		}
		_ = cw.Write(row)
	}
	cw.Flush()
}

// ---- CSAT setting ------------------------------------------------------------------

func (s *Server) handleCSATSetting(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	on := r.PostFormValue("csat") == "1"
	if err := s.Queries.SetCSATEnabled(ctx, store.SetCSATEnabledParams{ID: currentOrg(ctx).ID, CsatEnabled: on}); err != nil {
		s.serverError(w, r, err)
		return
	}
	if on {
		s.flash(ctx, "Customers are asked for a rating when a conversation is closed.")
	} else {
		s.flash(ctx, "The satisfaction survey is off.")
	}
	s.redirect(w, r, "/settings")
}
