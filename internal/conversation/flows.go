package conversation

// Guided chat menus (internal/flow) inside a live conversation. A menu
// answers like the AI assistant does: while it runs, the conversation is
// "answered automatically" and nobody's queue fills up.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/wsbkhairulazryy/minochat/internal/flow"
	"github.com/wsbkhairulazryy/minochat/internal/org"
	"github.com/wsbkhairulazryy/minochat/internal/realtime"
	"github.com/wsbkhairulazryy/minochat/internal/store"
)

// FlowIdle is how long a menu waits for the customer before it lapses and
// their next message is handled as usual.
const FlowIdle = 30 * time.Minute

// flowDone says what to do after the transaction is saved.
type flowDone struct {
	handled bool
	assign  bool // hand out waiting conversations (a team was chosen)
}

// runFlow starts or continues a chat menu for the customer's message.
func (s *Service) runFlow(ctx context.Context, tx pgx.Tx, o store.Organization, conv store.Conversation,
	contact store.Contact, in Inbound, newConversation bool, msgID int64) (flowDone, error) {
	q := store.New(tx)
	if conv.Status != store.ConversationStatusOpen {
		return flowDone{}, nil
	}
	now := s.now()
	active := conv.FlowID != nil && conv.FlowAt != nil && now.Sub(*conv.FlowAt) < FlowIdle && conv.BotActive
	if conv.FlowID != nil && !active {
		// It lapsed, or a person took over.
		if err := q.ClearConversationFlow(ctx, conv.ID); err != nil {
			return flowDone{}, err
		}
	}
	var enabled []store.ChatFlow
	load := func() error {
		if enabled != nil {
			return nil
		}
		var err error
		enabled, err = q.ListEnabledChatFlows(ctx, o.ID)
		if enabled == nil {
			enabled = []store.ChatFlow{}
		}
		return err
	}
	vars := flow.Vars{Name: contact.Name, Company: o.Name}
	var f flow.Flow
	var res flow.Result
	started := false

	// A keyword ("menu") starts its flow at any time, even in another one,
	// unless an agent is looking after the customer.
	if in.MediaKind == "" && strings.TrimSpace(in.Body) != "" && (conv.BotActive || conv.AssigneeID == nil) {
		if err := load(); err != nil {
			return flowDone{}, err
		}
		for _, row := range enabled {
			cand := flow.FromStore(row).Flow
			if cand.ForChannel(string(conv.Channel)) && cand.MatchesKeyword(in.Body) {
				f, res, started = cand, cand.Start(vars), true
				break
			}
		}
	}
	switch {
	case started:
	case active:
		row, err := q.GetChatFlow(ctx, store.GetChatFlowParams{ID: *conv.FlowID, OrganizationID: o.ID})
		if err != nil {
			// Deleted meanwhile: carry on as usual.
			return flowDone{}, q.ClearConversationFlow(ctx, conv.ID)
		}
		f = flow.FromStore(row).Flow
		st := flow.State{Step: conv.FlowStep, Tries: int(conv.FlowTries)}
		_ = json.Unmarshal(conv.FlowVars, &st.Answers)
		res = f.Advance(st, in.Body, vars)
	case newConversation:
		if err := load(); err != nil {
			return flowDone{}, err
		}
		for _, row := range enabled {
			cand := flow.FromStore(row).Flow
			if cand.Trigger == flow.TriggerNew && cand.ForChannel(string(conv.Channel)) {
				f, res, started = cand, cand.Start(vars), true
				break
			}
		}
		if !started {
			return flowDone{}, nil
		}
	default:
		return flowDone{}, nil
	}
	return s.applyFlow(ctx, tx, o, conv, f, res, started, msgID)
}

// applyFlow sends the flow's messages and records where the customer is.
func (s *Service) applyFlow(ctx context.Context, tx pgx.Tx, o store.Organization, conv store.Conversation,
	f flow.Flow, res flow.Result, started bool, msgID int64) (flowDone, error) {
	q := store.New(tx)
	now := s.now()
	if started {
		if err := q.CountChatFlowStart(ctx, f.ID); err != nil {
			return flowDone{}, err
		}
	}

	whatsApp := conv.Channel == store.ChannelTypeWhatsapp
	last := ""
	for _, out := range res.Out {
		params := store.CreateMessageParams{OrganizationID: o.ID, ConversationID: conv.ID, Sender: store.MessageSenderBot, Body: out.Text, Options: out.Options}
		if whatsApp {
			params.Delivery = store.NullDeliveryStatus{DeliveryStatus: store.DeliveryStatusPending, Valid: true}
		}
		m, err := q.CreateMessage(ctx, params)
		if err != nil {
			return flowDone{}, err
		}
		if whatsApp {
			if err := s.queue.SendWhatsApp(ctx, tx, o.ID, m.ID, nil); err != nil {
				return flowDone{}, err
			}
		}
		last = out.Text
	}
	if last != "" {
		if err := q.RecordBotMessage(ctx, store.RecordBotMessageParams{ID: conv.ID, LastMessagePreview: preview(last)}); err != nil {
			return flowDone{}, err
		}
	}

	switch res.Outcome {
	case flow.Waiting:
		answers, _ := json.Marshal(res.State.Answers)
		return flowDone{handled: true}, q.SetConversationFlow(ctx, store.SetConversationFlowParams{
			ID: conv.ID, FlowID: &f.ID, FlowStep: res.State.Step, FlowVars: answers, FlowTries: int32(res.State.Tries),
		})
	case flow.Handover:
		if err := q.HandOverFromFlow(ctx, conv.ID); err != nil {
			return flowDone{}, err
		}
		if err := q.CountChatFlowEnd(ctx, store.CountChatFlowEndParams{ID: f.ID, Handover: true}); err != nil {
			return flowDone{}, err
		}
		body := "Chat menu “" + f.Name + "” passed the customer to the team"
		if res.Reason != "" {
			body += ": " + res.Reason
		}
		body += "."
		if a := describeAnswers(res.State.Answers); a != "" {
			body += "\n" + a
		}
		if err := note(ctx, q, o.ID, conv.ID, nil, body); err != nil {
			return flowDone{}, err
		}
		done := flowDone{handled: true}
		if teamID, err := uuid.Parse(res.Team); err == nil {
			if err := q.SetConversationTeam(ctx, store.SetConversationTeamParams{ID: conv.ID, TeamID: &teamID}); err != nil {
				return done, err
			}
			if err := q.MarkConversationRouted(ctx, conv.ID); err != nil {
				return done, err
			}
			done.assign = true
		} else if err := s.queue.RouteConversation(ctx, tx, o.ID, conv.ID, msgID); err != nil {
			return done, err
		}
		if !org.IsOpen(o, now) && (conv.LastAutoReplyAt == nil || now.Sub(*conv.LastAutoReplyAt) > autoReplyGap) {
			if err := s.sendAway(ctx, tx, o, conv, now); err != nil {
				return done, err
			}
		}
		return done, nil
	default:
		if err := q.FinishConversationFlow(ctx, store.FinishConversationFlowParams{ID: conv.ID, BotActive: s.botEnabled(ctx, o, conv.Channel)}); err != nil {
			return flowDone{}, err
		}
		return flowDone{handled: true}, q.CountChatFlowEnd(ctx, store.CountChatFlowEndParams{ID: f.ID, Handover: false})
	}
}

// describeAnswers is "Order number: 8812 · Chose: Check my order".
func describeAnswers(a []flow.Answer) string {
	var parts []string
	for _, x := range a {
		parts = append(parts, x.Name+": "+x.Value)
	}
	return strings.Join(parts, " · ")
}

// AutoStartFlow starts a chat menu for an automation rule.
func (s *Service) AutoStartFlow(ctx context.Context, orgID, convID, flowID uuid.UUID, rule string) error {
	q := store.New(s.pool)
	o, err := q.GetOrganization(ctx, orgID)
	if err != nil {
		return err
	}
	row, err := q.GetChatFlow(ctx, store.GetChatFlowParams{ID: flowID, OrganizationID: orgID})
	if err != nil {
		return errors.New("the chat menu was deleted")
	}
	f := flow.FromStore(row).Flow
	var conv store.Conversation
	var done flowDone
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		c, err := q.GetConversationForUpdate(ctx, convID)
		if err != nil || c.OrganizationID != orgID {
			return ErrNotFound
		}
		conv = c
		if c.Status != store.ConversationStatusOpen || (c.AssigneeID != nil && !c.BotActive) {
			return ErrNoChange // a person is looking after the customer
		}
		if c.FlowID != nil && *c.FlowID == flowID {
			return ErrNoChange
		}
		contact, err := q.GetContact(ctx, store.GetContactParams{ID: c.ContactID, OrganizationID: orgID})
		if err != nil {
			return err
		}
		if err := note(ctx, q, orgID, convID, nil, "Automation ("+rule+"): started the chat menu “"+f.Name+"”."); err != nil {
			return err
		}
		done, err = s.applyFlow(ctx, tx, o, c, f, f.Start(flow.Vars{Name: contact.Name, Company: o.Name}), true, 0)
		return err
	})
	if err != nil {
		return err
	}
	topics := []string{realtime.OrgTopic(orgID.String()), realtime.ConvTopic(convID.String()), realtime.ContactTopic(conv.ContactID.String())}
	s.hub.Publish(ctx, realtime.EventMessage, topics...)
	s.hub.Publish(ctx, realtime.EventConversation, realtime.OrgTopic(orgID.String()))
	if done.assign && s.queue != nil {
		return s.queue.AssignWaiting(ctx, orgID)
	}
	return nil
}
