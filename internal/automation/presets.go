package automation

import "github.com/wsbkhairulazryy/minochat/internal/event"

// Preset is a ready-made rule to start from.
type Preset struct {
	Key  string
	Rule Rule
	// Why says what it's for, in the list of presets.
	Why string
}

// Presets are offered on the empty list and in "New rule".
var Presets = []Preset{
	{Key: "urgent", Why: "Customers who say it's urgent get a ticket and a supervisor straight away.", Rule: Rule{
		Name: "Urgent messages", Enabled: true, Trigger: event.MessageReceived,
		Conditions: []Condition{{Field: "message", Op: "contains", Value: "urgent, segera, kecemasan, emergency"}},
		Actions:    []Action{{Type: "create_ticket", Value: "urgent"}, {Type: "add_label", Value: "urgent"}, {Type: "notify", Value: "supervisors"}},
	}},
	{Key: "waiting", Why: "Supervisors hear about customers left waiting too long for a person.", Rule: Rule{
		Name: "Waiting too long", Enabled: true, Trigger: event.CustomerWaiting, After: 15,
		Actions: []Action{{Type: "add_label", Value: "waited-long"}, {Type: "notify", Value: "supervisors"}},
	}},
	{Key: "unhappy", Why: "Low ratings are flagged so someone follows up.", Rule: Rule{
		Name: "Unhappy customer", Enabled: true, Trigger: event.RatingReceived,
		Conditions: []Condition{{Field: "rating", Op: "at_most", Value: "2"}},
		Actions:    []Action{{Type: "add_label", Value: "unhappy"}, {Type: "add_note", Value: "The customer rated this conversation low. Please follow up."}, {Type: "notify", Value: "supervisors"}},
	}},
	{Key: "vip", Why: "Customers labelled VIP go straight to a person instead of the AI assistant.", Rule: Rule{
		Name: "VIP customers", Enabled: true, Trigger: event.ConversationStarted,
		Conditions: []Condition{{Field: "contact_label", Op: "has", Value: "vip"}},
		Actions:    []Action{{Type: "stop_ai"}, {Type: "add_label", Value: "vip"}, {Type: "notify", Value: "supervisors"}},
	}},
	{Key: "quiet", Why: "Conversations the customer stopped answering are closed after two days.", Rule: Rule{
		Name: "Close quiet conversations", Enabled: true, Trigger: event.CustomerSilent, After: 48,
		Actions: []Action{{Type: "close"}},
	}},
	{Key: "refund", Why: "Refund questions are labelled and noted for the team (add your billing team).", Rule: Rule{
		Name: "Refund questions", Enabled: true, Trigger: event.MessageReceived,
		Conditions: []Condition{{Field: "message", Op: "contains", Value: "refund, pulang duit, bayaran balik, money back"}},
		Actions:    []Action{{Type: "add_label", Value: "refund"}, {Type: "add_note", Value: "Refund question — check the order before replying."}},
	}},
}

// PresetByKey finds a preset.
func PresetByKey(key string) (Preset, bool) {
	for _, p := range Presets {
		if p.Key == key {
			return p, true
		}
	}
	return Preset{}, false
}
