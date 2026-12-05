// Package event names the things that happen in MinoChat that automation
// rules can react to. It has no dependencies, so any package can raise one.
package event

import "github.com/google/uuid"

// Triggers.
const (
	ConversationStarted = "conversation_started" // a customer starts a conversation
	MessageReceived     = "message_received"     // any customer message
	CustomerWaiting     = "customer_waiting"     // waiting for a person for N minutes (timer)
	CustomerSilent      = "customer_silent"      // no reply from the customer for N hours (timer)
	ConversationClosed  = "conversation_closed"  // a person closed it
	TicketCreated       = "ticket_created"
	TicketSLA           = "ticket_sla"
	RatingReceived      = "rating_received"
)

// Event is one occurrence.
type Event struct {
	Kind           string    `json:"kind"`
	OrganizationID uuid.UUID `json:"organization_id"`
	ConversationID uuid.UUID `json:"conversation_id,omitempty"`
	TicketID       uuid.UUID `json:"ticket_id,omitempty"`
	MessageID      int64     `json:"message_id,omitempty"`
	Rating         int       `json:"rating,omitempty"`
}
